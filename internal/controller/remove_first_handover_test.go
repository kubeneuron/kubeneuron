// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// shortReplaceEngine is the installer's cloud-replace playbook, with no
// playbook after it, whose replace step times out at once.
func shortReplaceEngine(t *testing.T, c *Controller) {
	t.Helper()
	book := &playbook.Playbook{Name: "cloud-replace", Target: "node", Steps: []playbook.Step{
		{Name: "cordon", Action: "platform.cordon"},
		{Name: "drain", Action: "platform.drain"},
		{Name: "replace", Action: "platform.replace_node", Timeout: playbook.Duration(50 * time.Millisecond)},
	}}
	pol, _ := c.runtimeConfig(context.Background()).Engine.PolicyFor(types.ClassFellOffBus, "")
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{book.Name: book}, []playbook.Policy{pol})
	if err != nil {
		t.Fatal(err)
	}
	c.SetEngine(engine)
}

func untilHalted(t *testing.T, c *Controller, st *sqlite.Store, id string) *types.Incident {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !mustIncident(t, st, id).State.Halted() {
		if time.Now().After(deadline) {
			t.Fatalf("incident %s did not halt: %+v", id, mustIncident(t, st, id))
		}
		c.reconcile(context.Background())
		time.Sleep(5 * time.Millisecond)
	}
	return mustIncident(t, st, id)
}

// A replace step that fails while the removal of the node's machine is not
// settled hands over with the settlement command, not a plain resolve, on
// the path that deletes through a recorded intent and on the planned path.
func TestALadderEndWithTheRemovalOpenGivesTheSettlementCommand(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T) (*Controller, *sqlite.Store, *recordingNotifier)
	}{
		{"intent", func(t *testing.T) (*Controller, *sqlite.Store, *recordingNotifier) {
			p := &readbackPlatform{plannedPlatform: newPlannedPlatform(), state: removefirst.SameMachine}
			c, st, n := successorFixture(t, recoverymode.Automatic, p.successorPlatform, recoverymode.RemoveFirst)
			c.platform = p
			return c, st, n
		}},
		{"planned", func(t *testing.T) (*Controller, *sqlite.Store, *recordingNotifier) {
			p := newPlannedPlatform()
			p.resizeErr = errors.New("resize refused for now")
			c, st, n := successorFixture(t, recoverymode.Automatic, p.successorPlatform, recoverymode.RemoveFirst)
			c.platform = p
			return c, st, n
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, st, notifier := tc.setup(t)
			c.successorPoll = time.Millisecond
			shortReplaceEngine(t, c)
			id := openOn(t, c, "n1")
			inc := untilHalted(t, c, st, id)
			if inc.State != types.StateNeedsHuman || !inc.RemoveFirst.Open() || inc.RemoveFirst.Phase == cloud.RemoveFirstPlanned {
				t.Fatalf("state=%s record=%+v", inc.State, inc.RemoveFirst)
			}
			want := "KubeNeuron has not confirmed that the removal of node n1 from pool gpu completed: check the original machine and the size of the pool before you act on the node. " +
				"Review the last step in the incident and check whether the affected node needs further repair. Then run " + settlementCommand(id)
			var handedOver string
			for _, e := range trail(t, st, id) {
				if e.ToState == types.StateNeedsHuman && e.FromState != e.ToState {
					handedOver = e.Result
				}
			}
			if !strings.HasSuffix(handedOver, want) {
				t.Fatalf("handover = %q\nwant suffix %q", handedOver, want)
			}
			notifier.mu.Lock()
			defer notifier.mu.Unlock()
			sent := ""
			for _, ev := range notifier.events {
				if ev.Kind == notify.EventNeedsHuman {
					sent = ev.Message
				}
			}
			if !strings.Contains(sent, settlementCommand(id)) {
				t.Fatalf("needs-human notification = %q", sent)
			}
		})
	}
}

// With no removal open, the same hand-over keeps the plain resolve.
func TestALadderEndWithNoRemovalOpenGivesThePlainResolve(t *testing.T) {
	p := &readbackPlatform{plannedPlatform: newPlannedPlatform(), state: removefirst.SameMachine}
	c, _, _ := successorFixture(t, recoverymode.Automatic, p.successorPlatform, recoverymode.RemoveFirst)
	c.platform = p
	for _, rec := range []*types.RemoveFirstRecord{
		nil,
		{RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: "op", Pool: "gpu", Phase: cloud.RemoveFirstPlanned}},
		{RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: "op", Pool: "gpu", Phase: cloud.RemoveFirstDeleting}, Outcome: types.RemoveFirstDeleteConfirmed},
	} {
		inc := &types.Incident{ID: "inc-1", Target: types.Target{Node: "n1"}, RemoveFirst: rec}
		h := c.ladderEnd(t.Context(), inc, ownFailure("failed"), handover{What: "w", Check: "Then run", Command: resolveCommand(inc.ID)})
		if h.Command != resolveCommand(inc.ID) || h.Check != "Then run" {
			t.Fatalf("record %+v: %+v", rec, h)
		}
	}
}
