// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

var errStackRefused = errors.New("the API server refuses the change")

// restoredStacks is a platform with quiesced nodes. It records which nodes it
// is asked to restore; the ones in refused stay down.
type restoredStacks struct {
	stackPlatform
	nodes   []string
	unread  error
	refused []string
	asked   []string
	onAsk   func(node string)
}

func (p *restoredStacks) QuiescedNodes(context.Context) ([]string, error) {
	return slices.Clone(p.nodes), p.unread
}

func (p *restoredStacks) RestoreAcceleratorStack(_ context.Context, node string) ([]string, error) {
	p.asked = append(p.asked, node)
	if p.onAsk != nil {
		p.onAsk(node)
	}
	if slices.Contains(p.refused, node) {
		return nil, errStackRefused
	}
	p.nodes = slices.DeleteFunc(p.nodes, func(n string) bool { return n == node })
	return []string{"dcgm"}, nil
}

func stackRetryFixture(t *testing.T, nodes ...string) (c *Controller, p *restoredStacks, agent *hostActuator) {
	t.Helper()
	p, agent = &restoredStacks{nodes: nodes, refused: []string{"node-a"}}, &hostActuator{}
	c, st := stackTestControllerWithActuator(t, p, agent)
	for _, node := range nodes {
		if node == "node-a" {
			continue // the fixture has it
		}
		if err := st.UpsertNode(t.Context(), &types.Node{Name: node, UID: "uid-" + node}); err != nil {
			t.Fatal(err)
		}
	}
	return c, p, agent
}

// A stack that could not be switched on again is tried a minute later, and the
// agent gets no action in the passes between. Each try counts as a failure, and
// one notice is sent. After a restart it is tried at once.
func TestAFailedStackRestoreWaitsAMinute(t *testing.T) {
	c, p, agent := stackRetryFixture(t, "node-a")
	notices := &noticedNodes{}
	c.notifier = notices
	failures := testutil.ToFloat64(metrics.StackRestoreFailures)
	passAt := sweepAt(t, c, c.restoreAbandonedAcceleratorStacks)

	minuteOfPasses(passAt)
	if len(p.asked) != 2 || len(agent.actions) != 2 {
		t.Fatalf("%d calls and %d agent actions in a minute, want 2 of each: at once and after the minute", len(p.asked), len(agent.actions))
	}
	if n := testutil.ToFloat64(metrics.StackRestoreFailures) - failures; n != 2 {
		t.Fatalf("%v failures counted, want 2", n)
	}
	if !slices.Equal(notices.nodes, []string{"node-a"}) {
		t.Fatalf("notices for %v, want one for node-a", notices.nodes)
	}

	c.janitorTurns.reset()
	p.refused = nil
	passAt(70 * time.Second)
	if len(p.asked) != 3 || len(p.nodes) != 0 {
		t.Fatalf("%d calls, still down: %v; want the stack back in the first pass after a restart", len(p.asked), p.nodes)
	}
	if n := waitsAt(c, retryStackRestore); n != 0 {
		t.Fatalf("%d waits are left after the restore", n)
	}
}

// The wait is for the platform's half alone: an agent that fails is asked in
// every pass, as before.
func TestAFailedHostRestoreDoesNotWait(t *testing.T) {
	c, p, agent := stackRetryFixture(t, "node-a")
	agent.err = errors.New("the persistence daemon does not start")
	minuteOfPasses(sweepAt(t, c, c.restoreAbandonedAcceleratorStacks))
	if len(agent.actions) != 7 || len(p.asked) != 0 {
		t.Fatalf("%d agent actions and %d platform calls in 7 passes, want 7 and 0", len(agent.actions), len(p.asked))
	}
}

// One node's wait is not another's.
func TestAStackThatWaitsHoldsNoOtherNode(t *testing.T) {
	c, p, _ := stackRetryFixture(t, "node-a")
	if err := c.store.UpsertNode(t.Context(), &types.Node{Name: "node-b", UID: "uid-node-b"}); err != nil {
		t.Fatal(err)
	}
	passAt := sweepAt(t, c, c.restoreAbandonedAcceleratorStacks)
	passAt(0)
	p.nodes = append(p.nodes, "node-b")
	passAt(10 * time.Second)
	if !slices.Equal(p.asked, []string{"node-a", "node-b"}) || !slices.Equal(p.nodes, []string{"node-a"}) {
		t.Fatalf("asked for %v, still down: %v; want node-b back at once and no second try for node-a", p.asked, p.nodes)
	}
}

// A pass that could not list the quiesced nodes, or that found an incident at
// work on the node, does not end the wait.
func TestAStackRestoreStillWaitsAfterAPassThatLeftItOut(t *testing.T) {
	for name, leaveOut := range map[string]func(*testing.T, *Controller, *restoredStacks) (back func()){
		"unread list": func(_ *testing.T, _ *Controller, p *restoredStacks) func() {
			p.unread = errNoAnswer
			return func() { p.unread = nil }
		},
		"owned node": func(t *testing.T, c *Controller, _ *restoredStacks) func() {
			inc := resetIncident()
			if err := c.store.CreateIncident(t.Context(), inc); err != nil {
				t.Fatal(err)
			}
			c.pinAcceleratorEvidence(inc.ID, pinnedAcceleratorEvidence{node: "node-a"})
			return func() {
				inc.State = types.StateNeedsHuman
				if err := c.store.UpdateIncident(t.Context(), inc); err != nil {
					t.Fatal(err)
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, p, _ := stackRetryFixture(t, "node-a")
			passAt := sweepAt(t, c, c.restoreAbandonedAcceleratorStacks)
			passAt(0)
			back := leaveOut(t, c, p)
			passAt(10 * time.Second)
			back()
			passAt(20 * time.Second)
			passAt(50 * time.Second)
			if len(p.asked) != 1 {
				t.Fatalf("%d calls within the minute, want 1", len(p.asked))
			}
			passAt(60 * time.Second)
			if len(p.asked) != 2 {
				t.Fatalf("%d calls after the minute, want 2", len(p.asked))
			}
		})
	}
}

// When a failed try used up the time of the pass, the next stack is left to the
// next pass. That is no failure of its own.
func TestAStackLeftToTheNextPassIsNoFailure(t *testing.T) {
	c, p, _ := stackRetryFixture(t, "node-a", "node-b")
	p.refused = []string{"node-a", "node-b"}
	notices := &noticedNodes{}
	c.notifier = notices
	start := time.Now().Add(2 * checkTurnAge)
	clock := &passClock{t: start}
	c.janitorTurns.now = clock.now
	p.onAsk = func(string) { clock.add(3 * time.Second) }
	pass := func() {
		c.janitorTurns.begin()
		defer c.janitorTurns.end()
		c.restoreAbandonedAcceleratorStacks(withPassTurns(t.Context(), &c.janitorTurns))
		c.janitorTurns.walkedAll()
	}
	failures := testutil.ToFloat64(metrics.StackRestoreFailures)
	pass()
	if n := testutil.ToFloat64(metrics.StackRestoreFailures) - failures; len(p.asked) != 1 || n != 1 || len(notices.nodes) != 1 {
		t.Fatalf("asked for %v, %v failures, notices for %v; want one of each", p.asked, n, notices.nodes)
	}
	clock.add(10 * time.Second)
	pass()
	if len(p.asked) != 2 || p.asked[0] == p.asked[1] {
		t.Fatalf("asked for %v, want the other node in the next pass", p.asked)
	}
}
