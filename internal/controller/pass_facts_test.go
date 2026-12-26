// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// trailCounter counts the audit trails that are read, and can refuse them.
type trailCounter struct {
	*sqlite.Store
	reads int
	err   error
}

func (s *trailCounter) DecisionTrail(ctx context.Context, id string) ([]*types.AuditEntry, error) {
	s.reads++
	if s.err != nil {
		return nil, s.err
	}
	return s.Store.DecisionTrail(ctx, id)
}

// The trails that a pass reads grow with the number of open incidents, not
// with its square: each decision of an Automatic policy looks at all of them.
func TestTrailsReadInAPassGrowWithTheIncidents(t *testing.T) {
	ctx := context.Background()
	reads := func(nodes int) int {
		settings := autoSettings()
		settings.MaxConcurrentNodes, settings.MaxUnhealthyPercent = 0, 100
		c, st, _ := autoFixture(t, recoverymode.Automatic, settings, nodes)
		for i := 1; i <= nodes; i++ {
			agentReports(t, st, nodeName(i), "GPU-other")
			if err := c.ingest(ctx, alertSignal(types.ClassFellOffBus, nodeName(i))); err != nil {
				t.Fatal(err)
			}
			agentReports(t, st, nodeName(i), "GPU-"+nodeName(i))
		}
		for range 4 {
			c.reconcile(ctx)
			time.Sleep(2 * time.Millisecond)
		}
		counter := &trailCounter{Store: st}
		c.store = counter
		c.reconcile(ctx)
		if c.facts.current() != nil {
			t.Fatal("the facts of the pass are still there after it")
		}
		for i := 1; i <= nodes; i++ {
			inc := openedIncident(t, st, nodeName(i))
			if len(entriesOf(trail(t, st, inc.ID), recoveryHeldAction)) != 1 || inc.State != types.StateEvaluating {
				t.Fatalf("incident on %s is in %s, so its drain did not wait for the policy in this pass", nodeName(i), inc.State)
			}
		}
		return counter.reads
	}
	if two, eight := reads(2), reads(8); two < 2 || eight != 4*two {
		t.Fatalf("a pass read %d trails for 2 incidents and %d for 8, want four times as many", two, eight)
	}
}

// Within a pass, what was read stays, except for an incident that changed
// since and for an alert that nothing confirmed five seconds ago. A failed
// read is no answer, and nothing stays after the pass.
func TestPassFactsEndWithTheIncidentVersionAndThePass(t *testing.T) {
	ctx := context.Background()
	c, st, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 1)
	unreadable := errors.New("connection refused")
	counter := &trailCounter{Store: st, err: unreadable}
	c.store = counter
	agentReports(t, st, "n1", "GPU-other")
	if err := c.ingest(ctx, alertSignal(types.ClassFellOffBus, "n1")); err != nil {
		t.Fatal(err)
	}
	actor := policyActor(autoPolicy)
	require := func(when string, unhealthy, started bool, reads int) {
		t.Helper()
		counter.reads = 0
		inc := openedIncident(t, st, "n1")
		for range 2 {
			ok, err := c.countsAsUnhealthy(ctx, inc)
			if err != nil {
				t.Fatalf("%s: %v", when, err)
			}
			facts, err := c.trailFactsOf(ctx, inc)
			if err != nil {
				t.Fatalf("%s: %v", when, err)
			}
			if ok != unhealthy || facts.recoveries[actor].authorised != started {
				t.Fatalf("%s: unhealthy = %v, started = %v, want %v, %v", when, ok, facts.recoveries[actor].authorised, unhealthy, started)
			}
		}
		if counter.reads != reads {
			t.Fatalf("%s: %d reads of the trail, want %d", when, counter.reads, reads)
		}
	}

	c.facts.begin()
	if _, err := c.countsAsUnhealthy(ctx, openedIncident(t, st, "n1")); err == nil {
		t.Fatal("an unreadable trail gave an answer")
	}
	c.store = &unreadableIncident{Store: st, node: "n1", err: unreadable}
	if _, err := c.countsAsUnhealthy(ctx, openedIncident(t, st, "n1")); !errors.Is(err, unreadable) {
		t.Fatalf("err = %v, want that of the unreadable node", err)
	}
	c.facts.begin()
	c.store, counter.err = counter, nil
	require("after a failed read", false, false, 1)
	agentReports(t, st, "n1", "GPU-n1")
	require("later in the same pass", false, false, 0)
	age := func(by time.Duration) {
		id := openedIncident(t, st, "n1").ID
		facts := c.facts.pass.byID[id]
		facts.readAt = time.Now().Add(-by)
		c.facts.pass.byID[id] = facts
	}
	age(4 * time.Second)
	require("four seconds later in the same pass", false, false, 0)
	age(5 * time.Second)
	require("five seconds later in the same pass", true, false, 1)
	age(time.Hour)
	require("long after the agent confirmed it in the same pass", true, false, 0)
	c.facts.end()
	require("outside a pass", true, false, 4)

	c.facts.begin()
	require("in the next pass", true, false, 1)
	inc := openedIncident(t, st, "n1")
	from := inc.State
	inc.State = types.StateExecuting
	if err := st.WithTx(ctx, func(tx store.Tx) error {
		if err := tx.UpdateIncident(ctx, inc); err != nil {
			return err
		}
		return tx.AppendAudit(ctx, &types.AuditEntry{IncidentID: inc.ID, Time: time.Now(), FromState: from,
			ToState: types.StateExecuting, Actor: actor, Action: "cordon"})
	}); err != nil {
		t.Fatal(err)
	}
	require("after a step started in the same pass", true, true, 1)
}

// Only an entry into EXECUTING by a policy is a start of that policy, and only
// the row that authorised a step says in which pool it was authorised.
func TestPolicyStartsReadOnlyTheRowsThatStartAStep(t *testing.T) {
	first, second := policyActorPrefix+"first", policyActorPrefix+"second"
	starts := policyStarts([]*types.AuditEntry{
		{Actor: first, Action: policyAuthorisedAction, Params: map[string]string{"pool_label": "pool", "pool": "train"}},
		{Actor: first, FromState: types.StateExecuting, ToState: types.StateExecuting, Action: "note"},
		{Actor: first, Action: "note", Params: map[string]string{"pool_label": "pool", "pool": "other"}},
		{Actor: second, FromState: types.StateEvaluating, ToState: types.StateExecuting, Action: "cordon"},
		{Actor: "operator", FromState: types.StateEvaluating, ToState: types.StateExecuting, Action: "cordon"},
	})
	if len(starts) != 2 {
		t.Fatalf("starts = %v, want those of the two policies", starts)
	}
	if got := starts[first]; got.authorised || got.pool == nil || *got.pool != (recordedPool{label: "pool", pool: "train"}) {
		t.Fatalf("first = %+v, want no start and the pool of the authorised step", got)
	}
	if got := starts[second]; !got.authorised || got.pool != nil {
		t.Fatalf("second = %+v, want a start without a pool", got)
	}
}
