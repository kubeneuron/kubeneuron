// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/poolmarker"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// endingBook is a playbook that takes the node out of service with actions and
// replaces it.
func endingBook(name string, actions ...string) *playbook.Playbook {
	book := &playbook.Playbook{Name: name, Target: "node"}
	for _, action := range append(actions, "platform.replace_node") {
		book.Steps = append(book.Steps, playbook.Step{Name: strings.TrimPrefix(action, "platform."), Action: action})
	}
	return book
}

// useEndingBooks makes the first of books the one the test's policy names.
func useEndingBooks(t *testing.T, c *Controller, strategy recoverymode.Strategy, recycle bool, books ...*playbook.Playbook) {
	t.Helper()
	byName := map[string]*playbook.Playbook{}
	for _, b := range books {
		byName[b.Name] = b
	}
	engine, err := playbook.NewEngine(byName, []playbook.Policy{{Name: autoPolicy, Class: types.ClassFellOffBus, Playbook: books[0].Name,
		Mode: recoverymode.Automatic, ReplacementStrategy: strategy, RecycleEnabled: recycle, Automatic: autoSettings()}})
	if err != nil {
		t.Fatal(err)
	}
	c.SetEngine(engine)
}

// requireHoldEnding checks the incident's last hold: the step that waits, the
// reason and the ending, with no word on the state of the node.
func requireHoldEnding(t *testing.T, st *sqlite.Store, id, step, reason, ending string) {
	t.Helper()
	entries := trail(t, st, id)
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Action != "recovery-unavailable" {
			continue
		}
		got := strings.TrimSuffix(entries[i].Result, ". See the controller log for the full provider message.")
		if !strings.HasPrefix(got, step+": recovery unavailable: ") || !strings.Contains(got, reason) || !strings.HasSuffix(got, ending) {
			t.Fatalf("the hold says %q, want step %s, %q and the ending %q", got, step, reason, ending)
		}
		if strings.Contains(got, ".;") {
			t.Fatalf("the ending follows a full stop: %q", got)
		}
		if strings.Contains(got, "cordoned") {
			t.Fatalf("the hold speaks about the state of the node: %q", got)
		}
		return
	}
	t.Fatalf("no hold is recorded%s", dump(entries))
}

// A remove-first replacement can be held at any of its steps. When an earlier
// step has cordoned the node already, the hold does not deny it: it says only
// what is true of the step that waits.
func TestRemoveFirstHoldSpeaksOnlyAboutItsStep(t *testing.T) {
	const notStarted = "; KubeNeuron does not start this step"
	for _, tc := range []struct {
		at       int
		actions  []string
		cordoned bool
		ending   string
	}{
		{0, []string{"platform.cordon", "platform.drain"}, false, notStarted},
		{1, []string{"platform.cordon", "platform.drain"}, true, notStarted},
		{1, []string{"platform.cordon", "platform.evict_gpu_workload"}, true, notStarted},
		{2, []string{"platform.cordon", "platform.drain"}, true, "; nothing is removed"},
	} {
		for _, tags := range []string{"unread", "left"} {
			book := endingBook("cloud-replace", tc.actions...)
			name := book.Steps[tc.at].Name
			t.Run(name+"/"+tags, func(t *testing.T) {
				p := newSuccessorPlatform()
				c, st, _ := successorFixture(t, recoverymode.Automatic, p, recoverymode.RemoveFirst)
				useEndingBooks(t, c, recoverymode.RemoveFirst, false, book)
				id := openOn(t, c, "n1")
				for i := 0; i < 40 && (tc.at > 0 && mustIncident(t, st, id).StepIndex < tc.at); i++ {
					step(t, c, st, id, 1)
				}
				if got := mustIncident(t, st, id).StepIndex; got != tc.at {
					t.Fatalf("step %d is reached, want %d%s", got, tc.at, dump(trail(t, st, id)))
				}
				reason := "carries the kubeneuron-successor tag"
				p.mu.Lock()
				if tags == "unread" {
					p.markerErr, reason = context.DeadlineExceeded, "could not be read"
				} else {
					p.markers = []poolmarker.Marker{leftTag(t, st, false, true)}
				}
				p.mu.Unlock()
				expireMarkerCheck(c)
				step(t, c, st, id, 4)
				if got := p.cordonedNode("n1"); got != tc.cordoned {
					t.Fatalf("cordoned=%v, want %v%s", got, tc.cordoned, dump(trail(t, st, id)))
				}
				requireHoldEnding(t, st, id, name, reason, tc.ending)
			})
		}
	}
}

// failingRecycle is a provider whose restart of the machine fails.
type failingRecycle struct{ *successorPlatform }

func (failingRecycle) RecycleNode(context.Context, string) error { return errors.New("no restart") }

// The replacement playbook can follow a restart that failed. The node is
// cordoned and drained before the first step of that playbook.
func TestHoldAfterAFailedRestartSpeaksOnlyAboutItsStep(t *testing.T) {
	p := newSuccessorPlatform()
	c, st, _ := successorFixture(t, recoverymode.Automatic, p, recoverymode.RemoveFirst)
	restart := endingBook("cloud-recycle", "platform.cordon", "platform.drain")
	restart.Steps[2] = playbook.Step{Name: "recycle", Action: "platform.recycle_node"}
	restart.OnFailure.EscalateTo = "cloud-replace"
	useEndingBooks(t, c, recoverymode.RemoveFirst, true, restart, endingBook("cloud-replace", "platform.cordon", "platform.drain"))
	c.platform = failingRecycle{p}
	id := openOn(t, c, "n1")
	for i := 0; i < 60 && mustIncident(t, st, id).StepIndex < 2; i++ {
		step(t, c, st, id, 1)
	}
	p.mu.Lock()
	p.markers = []poolmarker.Marker{leftTag(t, st, false, true)}
	p.mu.Unlock()
	expireMarkerCheck(c)
	for i := 0; i < 60 && mustIncident(t, st, id).Playbook != "cloud-replace"; i++ {
		step(t, c, st, id, 1)
	}
	step(t, c, st, id, 4)
	inc := mustIncident(t, st, id)
	if _, _, _, _, drained := p.counts(); inc.Playbook != "cloud-replace" || inc.StepIndex != 0 || !p.cordonedNode("n1") || drained != 1 {
		t.Fatalf("playbook=%s step=%d cordoned=%v drained=%d, want the first step of cloud-replace after a cordon and a drain%s",
			inc.Playbook, inc.StepIndex, p.cordonedNode("n1"), drained, dump(trail(t, st, id)))
	}
	requireHoldEnding(t, st, id, "cordon", "carries the kubeneuron-successor tag", "; KubeNeuron does not start this step")
}

// failingPlan is a provider that can add a node first and cannot plan it.
type failingPlan struct{ *successorPlatform }

func (failingPlan) PrepareSuccessor(_ context.Context, _ cloud.NodeIdentity, s cloud.Successor) (cloud.Successor, error) {
	return s, errors.New("no plan")
}

// The other holds before the first step speak only about that step too: a
// person may have cordoned the node.
func TestOtherRecoveryHoldsSpeakOnlyAboutTheirStep(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		set          func(t *testing.T, c *Controller, p *successorPlatform)
	}{
		{"tags not read", "could not be read", func(_ *testing.T, _ *Controller, p *successorPlatform) { p.markerErr = context.DeadlineExceeded }},
		{"tag left", "carries the kubeneuron-successor tag", func(t *testing.T, _ *Controller, p *successorPlatform) {
			p.markers = []poolmarker.Marker{leftTag(t, nil, false, false)}
		}},
		{"pool not eligible", "cannot add a replacement first", func(_ *testing.T, _ *Controller, p *successorPlatform) { p.unavailable = cloud.ErrAddFirstUnavailable }},
		{"pool not read", "could not be read", func(_ *testing.T, _ *Controller, p *successorPlatform) { p.unavailable = context.DeadlineExceeded }},
		{"replacement not planned", "planning the replacement: ", func(_ *testing.T, c *Controller, p *successorPlatform) { c.platform = failingPlan{p} }},
		{"restart on the way", addFirstUnavailable, func(t *testing.T, c *Controller, _ *successorPlatform) {
			book := endingBook("cloud-replace", "platform.cordon", "platform.recycle_node")
			useEndingBooks(t, c, recoverymode.AddFirst, true, book)
		}},
		{"restart not enabled", recycleNotEnabled, func(t *testing.T, c *Controller, _ *successorPlatform) {
			book := endingBook("cloud-recycle", "platform.cordon")
			book.Steps[1] = playbook.Step{Name: "recycle", Action: "platform.recycle_node"}
			useEndingBooks(t, c, recoverymode.AddFirst, false, book)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newSuccessorPlatform()
			c, st, _ := successorFixture(t, recoverymode.Automatic, p, recoverymode.AddFirst)
			tc.set(t, c, p)
			id := openOn(t, c, "n1")
			step(t, c, st, id, 4)
			requireHoldEnding(t, st, id, "cordon", tc.reason, "; KubeNeuron does not start this step")
		})
	}
}

// A first step that has started and ended before it touched the node says so
// about itself. It does not say that the node is not cordoned. The audit trail
// has this sentence for a request handed to an operator, the log for the others.
func TestStepThatPreparedNoReplacementSpeaksOnlyAboutItself(t *testing.T) {
	const ending = "his step did not cordon or drain node n1"
	for _, tc := range []struct {
		name    string
		inTrail bool
		set     func(t *testing.T, st *sqlite.Store, p *successorPlatform)
	}{
		{"no capacity", false, func(_ *testing.T, _ *sqlite.Store, p *successorPlatform) {
			p.capacity = fmt.Errorf("private: %w", cloud.ErrReplacementCapacity)
		}},
		{"handed over", true, func(_ *testing.T, _ *sqlite.Store, p *successorPlatform) { p.ambiguous = true }},
		{"timeout", false, func(_ *testing.T, _ *sqlite.Store, p *successorPlatform) { p.createAfter = 1 << 30 }},
		{"tag left at the request", false, func(t *testing.T, st *sqlite.Store, p *successorPlatform) {
			left := leftTag(t, st, false, true)
			p.leaveMarker = &left
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newSuccessorPlatform()
			c, st, _ := successorFixtureTimeout(t, recoverymode.Automatic, p, recoverymode.AddFirst, 50*time.Millisecond)
			logs := &jsonLog{}
			c.log = logs.logger()
			tc.set(t, st, p)
			id := openOn(t, c, "n1")
			step(t, c, st, id, 20)
			waitSettled(t, c, st, id, func(*types.Incident) bool { return strings.Contains(dump(trail(t, st, id))+logs.String(), ending) })
			rows := dump(trail(t, st, id))
			if got := strings.Contains(rows, ending); got != tc.inTrail {
				t.Fatalf("the trail has the sentence: %v, want %v%s", got, tc.inTrail, rows)
			}
			if p.cordonedNode("n1") || strings.Contains(rows+logs.String(), "not cordoned") {
				t.Fatalf("cordoned=%v, want the step to end before the cordon and to speak only about itself%s\n%s", p.cordonedNode("n1"), rows, logs.String())
			}
		})
	}
}
