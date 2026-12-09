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
	"github.com/kubeneuron/kubeneuron/internal/store"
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
	// The step that halted it is done once it has sent its notice.
	for !mustIncident(t, st, id).State.Halted() || c.isInFlight(id) {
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

// The cloud may confirm the removal after the hand-over named the settlement
// command and before the person runs it: the command then closes the
// incident with the person's reason and releases the node's repair, and the
// removal keeps the outcome the cloud reported.
func TestASettlementAfterTheRemovalWasConfirmedClosesTheIncident(t *testing.T) {
	p := &readbackPlatform{plannedPlatform: newPlannedPlatform(), state: removefirst.SameMachine}
	c, st, _ := successorFixture(t, recoverymode.Automatic, p.successorPlatform, recoverymode.RemoveFirst)
	c.platform = p
	c.successorPoll = time.Millisecond
	shortReplaceEngine(t, c)
	id := openOn(t, c, "n1")
	uid := repairNodeUID(untilHalted(t, c, st, id))
	owner := func() string {
		var o string
		if err := st.WithTx(t.Context(), func(tx store.Tx) (err error) {
			o, err = tx.NodeRemediationOwner(t.Context(), "n1", uid)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return o
	}
	p.set(removefirst.Deleted)
	c.sweepRemoveFirst(t.Context())
	if inc := mustIncident(t, st, id); inc.State != types.StateNeedsHuman || inc.RemoveFirst.Outcome != types.RemoveFirstDeleteConfirmed || owner() != id {
		t.Fatalf("before settlement: state=%s record=%+v owner=%q", inc.State, inc.RemoveFirst, owner())
	}
	const reason = "the instance is terminated and the pool has its size"
	got, _, err := c.ResolveSettledCloudOperation(t.Context(), id, "bob", reason, 0, "k1")
	if err != nil {
		t.Fatal(err)
	}
	if got.State != types.StateResolved {
		t.Fatalf("settlement returned state %s", got.State)
	}
	if inc := mustIncident(t, st, id); inc.State != types.StateResolved || inc.RemoveFirst.Outcome != types.RemoveFirstDeleteConfirmed || inc.RemoveFirst.Reason == reason || owner() != "" {
		t.Fatalf("after settlement: state=%s record=%+v owner=%q", inc.State, inc.RemoveFirst, owner())
	}
	entries := trail(t, st, id)
	if e := entries[len(entries)-1]; e.Action != "cloud-operation-settled" || e.FromState != types.StateNeedsHuman || e.ToState != types.StateResolved || e.Actor != "bob" || e.Result != reason {
		t.Fatalf("last audit = %+v", e)
	}
	if _, _, err := c.ResolveSettledCloudOperation(t.Context(), id, "bob", reason, 0, "k2"); err == nil || err.Error() != "Incident "+id+" has no open cloud operation to mark as settled." {
		t.Fatalf("second settlement: %v", err)
	}
}

// A settlement while the removal is still open closes the incident as before:
// the removal ends settled by the person, and a later answer from the cloud
// does not reopen or change it.
func TestASettlementWhileTheRemovalIsOpenClosesTheIncident(t *testing.T) {
	p := &readbackPlatform{plannedPlatform: newPlannedPlatform(), state: removefirst.SameMachine}
	c, st, _ := successorFixture(t, recoverymode.Automatic, p.successorPlatform, recoverymode.RemoveFirst)
	c.platform = p
	c.successorPoll = time.Millisecond
	shortReplaceEngine(t, c)
	id := openOn(t, c, "n1")
	uid := repairNodeUID(untilHalted(t, c, st, id))
	if inc := mustIncident(t, st, id); inc.State != types.StateNeedsHuman || !inc.RemoveFirst.Open() {
		t.Fatalf("before settlement: state=%s record=%+v", inc.State, inc.RemoveFirst)
	}
	const reason = "the instance is terminated and the pool has its size"
	if _, _, err := c.ResolveSettledCloudOperation(t.Context(), id, "bob", reason, 0, "k1"); err != nil {
		t.Fatal(err)
	}
	p.set(removefirst.Deleted)
	c.sweepRemoveFirst(t.Context())
	var owner string
	if err := st.WithTx(t.Context(), func(tx store.Tx) (err error) {
		owner, err = tx.NodeRemediationOwner(t.Context(), "n1", uid)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if inc := mustIncident(t, st, id); inc.State != types.StateResolved || inc.RemoveFirst.Outcome != settledByOperator || inc.RemoveFirst.Reason != reason || owner != "" {
		t.Fatalf("after settlement: state=%s record=%+v owner=%q", inc.State, inc.RemoveFirst, owner)
	}
}

// Only an incident left for a person whose removal the cloud confirmed
// accepts the settlement with nothing open; any other incident with no open
// cloud operation is refused as before.
func TestOnlyAConfirmedRemovalWaitingForAPersonIsClosedWithNothingToSettle(t *testing.T) {
	for _, tc := range []struct {
		name string
		from types.IncidentState
		inc  types.Incident
		want bool
	}{
		{"confirmed", types.StateNeedsHuman, types.Incident{RemoveFirst: &types.RemoveFirstRecord{Outcome: types.RemoveFirstDeleteConfirmed}}, true},
		{"no removal", types.StateNeedsHuman, types.Incident{}, false},
		{"not started", types.StateNeedsHuman, types.Incident{RemoveFirst: &types.RemoveFirstRecord{Outcome: types.RemoveFirstNotStarted}}, false},
		{"restored", types.StateNeedsHuman, types.Incident{RemoveFirst: &types.RemoveFirstRecord{Outcome: types.RemoveFirstRestored}}, true},
		{"settled", types.StateNeedsHuman, types.Incident{RemoveFirst: &types.RemoveFirstRecord{Outcome: settledByOperator}}, false},
		{"successor open", types.StateNeedsHuman, types.Incident{RemoveFirst: &types.RemoveFirstRecord{Outcome: types.RemoveFirstDeleteConfirmed}, Successor: &types.SuccessorRecord{}}, false},
		{"closed", types.StateResolved, types.Incident{RemoveFirst: &types.RemoveFirstRecord{Outcome: types.RemoveFirstDeleteConfirmed}}, false},
		{"still repairing", types.StateVerifying, types.Incident{RemoveFirst: &types.RemoveFirstRecord{Outcome: types.RemoveFirstDeleteConfirmed}}, false},
	} {
		if got := removalConfirmedBeforeSettlement(&tc.inc, tc.from); got != tc.want {
			t.Errorf("%s: closed with nothing to settle = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// On the planned path the removal may end restored while the incident waits
// for a person: the pool reads back at its size. The settlement command the
// hand-over gave closes the incident then too.
func TestASettlementAfterThePoolWasRestoredClosesTheIncident(t *testing.T) {
	p := newPlannedPlatform()
	p.resizeErr = errors.New("resize refused for now")
	c, st, _ := successorFixture(t, recoverymode.Automatic, p.successorPlatform, recoverymode.RemoveFirst)
	c.platform = p
	c.successorPoll = time.Millisecond
	shortReplaceEngine(t, c)
	id := openOn(t, c, "n1")
	uid := repairNodeUID(untilHalted(t, c, st, id))
	p.pmu.Lock()
	p.size, p.resizeErr = p.before, nil
	p.pmu.Unlock()
	c.sweepRemoveFirst(t.Context())
	if inc := mustIncident(t, st, id); inc.State != types.StateNeedsHuman || inc.RemoveFirst.Outcome != types.RemoveFirstRestored {
		t.Fatalf("before settlement: state=%s record=%+v", inc.State, inc.RemoveFirst)
	}
	const reason = "the instance is gone and the pool has its size"
	if _, _, err := c.ResolveSettledCloudOperation(t.Context(), id, "bob", reason, 0, "k1"); err != nil {
		t.Fatal(err)
	}
	var owner string
	if err := st.WithTx(t.Context(), func(tx store.Tx) (err error) {
		owner, err = tx.NodeRemediationOwner(t.Context(), "n1", uid)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if inc := mustIncident(t, st, id); inc.State != types.StateResolved || inc.RemoveFirst.Outcome != types.RemoveFirstRestored || owner != "" {
		t.Fatalf("after settlement: state=%s record=%+v owner=%q", inc.State, inc.RemoveFirst, owner)
	}
	if e := trail(t, st, id); e[len(e)-1].Action != "cloud-operation-settled" || e[len(e)-1].Result != reason {
		t.Fatalf("last audit = %+v", e[len(e)-1])
	}
}
