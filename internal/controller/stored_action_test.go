// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/actuator"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A step that changed in the configuration while its earlier action was
// answered, and the controller restarted before the step's end was written,
// runs again under the same action ID. The stored answer is not its own: the
// step fails with that reason, without sending anything to the node, and the
// ladder's next rung runs its own action under a new ID.
func TestAChangedStepDoesNotTakeAnEarlierActionsResult(t *testing.T) {
	next := &playbook.Playbook{Name: "next", Target: "node", Steps: []playbook.Step{
		{Name: "diag-next", Action: "agent.run_diag", Params: map[string]string{"diag_level": "2"}},
	}}
	book := &playbook.Playbook{Name: "rig", Target: "node", OnFailure: playbook.OnFailure{EscalateTo: "next"},
		Steps: []playbook.Step{{Name: "diag", Action: "agent.run_diag"}}}
	onEachStore(t, book, recoverymode.Approval, func(t *testing.T, f *resumeFixture) {
		f.next = []*playbook.Playbook{next}
		c1, _ := f.controller()
		var taken *types.QueuedAction
		started := f.startThenDie(c1, true, func(inc *types.Incident) {
			f.queued(inc)
			if taken = claim(t, c1, "boot-1"); taken == nil {
				t.Fatal("the agent was not given the action")
			}
		})
		answer(t, c1, "boot-1", taken, true)
		id := actionID(started)

		f.book = &playbook.Playbook{Name: "rig", Target: "node", OnFailure: book.OnFailure,
			Steps: []playbook.Step{{Name: "diag", Action: "agent.run_diag", Params: map[string]string{"diag_level": "3"}}}}
		c2, _ := f.controller()
		ctx := context.Background()
		c2.reconcile(ctx) // the walk back
		f.wait(func(i *types.Incident) bool { return i.State != types.StateExecuting })
		f.dead(c2)
		// The changed step runs again, fails, and the ladder goes on.
		escalated := f.drive(c2, func(i *types.Incident) bool { return i.Playbook == "next" && i.State == types.StateExecuting })

		var failed bool
		for _, e := range f.entries("diag") {
			// The audit and the notifications carry this text, so it is pinned.
			if e.Result == types.FailedStepPrefix+actuator.ErrStoredActionDiffers.Error() &&
				e.Result == "FAILED: the action ID of this step already holds a different action, so this step's action was not sent to the node" {
				failed = true
			}
			if e.ToState != e.FromState && e.FromState == types.StateExecuting && e.Result == types.StepCompleteNote {
				t.Fatalf("the changed step was recorded as done: %+v", e)
			}
		}
		if !failed {
			t.Fatalf("no failure of step diag with the mismatch reason; entries %+v", f.entries("diag"))
		}
		if a := f.action(id); !a.Done || !a.Result.OK || a.Action.Params["diag_level"] != "" || a.Cancelled {
			t.Fatalf("the stored action changed: %+v", a)
		}

		fresh := store.IncidentActionID(escalated.ID, escalated.StepIndex, escalated.Attempt)
		if fresh == id || escalated.Attempt != started.Attempt+1 {
			t.Fatalf("the next rung runs under %s (attempt %d), want a new ID", fresh, escalated.Attempt)
		}
		// EXECUTING is saved before the step goroutine queues the action.
		f.queued(escalated)
		got := claim(t, c2, "boot-1")
		if got == nil || got.Action.ID != fresh || got.Action.Params["diag_level"] != "2" {
			t.Fatalf("the agent was given %+v, want the next rung's own action %s", got, fresh)
		}
		answer(t, c2, "boot-1", got, true)
		f.wait(func(i *types.Incident) bool { return i.State == types.StateVerifying })
		if q := claim(t, c2, "boot-1"); q != nil {
			t.Fatalf("a further action was queued: %+v", q)
		}
	})
}

// changedStepFixture runs the first test's set-up with a step whose earlier
// action an agent took and still holds under its lease, or took and did not
// answer before its lease ended (leaseEnded): the step is changed during the
// restart, the new controller runs the incident until the next rung executes,
// then runs that rung to its end.
func changedStepFixture(t *testing.T, leaseEnded bool, then func(t *testing.T, f *resumeFixture, c2 *Controller, id string, held *types.QueuedAction)) {
	next := &playbook.Playbook{Name: "next", Target: "node", Steps: []playbook.Step{
		{Name: "diag-next", Action: "agent.run_diag", Params: map[string]string{"diag_level": "2"}},
	}}
	book := &playbook.Playbook{Name: "rig", Target: "node", OnFailure: playbook.OnFailure{EscalateTo: "next"},
		Steps: []playbook.Step{{Name: "diag", Action: "agent.run_diag"}}}
	onEachStore(t, book, recoverymode.Approval, func(t *testing.T, f *resumeFixture) {
		f.next = []*playbook.Playbook{next}
		c1, _ := f.controller()
		var held *types.QueuedAction
		started := f.startThenDie(c1, true, func(inc *types.Incident) {
			f.queued(inc)
			if held = claim(t, c1, "boot-1"); held == nil {
				t.Fatal("the agent was not given the action")
			}
		})
		id := actionID(started)
		if leaseEnded {
			f.endLease(id)
		}

		f.book = &playbook.Playbook{Name: "rig", Target: "node", OnFailure: book.OnFailure,
			Steps: []playbook.Step{{Name: "diag", Action: "agent.run_diag", Params: map[string]string{"diag_level": "3"}}}}
		c2, _ := f.controller()
		escalated := f.drive(c2, func(i *types.Incident) bool { return i.Playbook == "next" && i.State == types.StateExecuting })

		var failed bool
		for _, e := range f.entries("diag") {
			if e.Result == types.FailedStepPrefix+actuator.ErrStoredActionDiffers.Error() {
				failed = true
			}
			if e.ToState != e.FromState && e.FromState == types.StateExecuting && e.Result == types.StepCompleteNote {
				t.Fatalf("the changed step was recorded as done: %+v", e)
			}
		}
		if !failed {
			t.Fatalf("no failure of step diag with the mismatch reason; entries %+v", f.entries("diag"))
		}
		then(t, f, c2, id, held)

		// The next rung runs its own action under a new ID.
		fresh := store.IncidentActionID(escalated.ID, escalated.StepIndex, escalated.Attempt)
		f.queued(escalated)
		got := claim(t, c2, "boot-1")
		if got == nil || got.Action.ID != fresh || got.Action.ID == id || got.Action.Params["diag_level"] != "2" {
			t.Fatalf("the agent was given %+v, want the next rung's own action %s", got, fresh)
		}
		answer(t, c2, "boot-1", got, true)
		f.wait(func(i *types.Incident) bool { return i.State == types.StateVerifying })
	})
}

// A changed step whose earlier action is still queued and no agent took
// does not fail: the earlier action is withdrawn with its audit entry, and
// the step queues its own action again under the same action ID, so the
// agent is given the step's own params, not the earlier ones.
func TestAChangedStepTakesBackAnEarlierActionNoAgentTook(t *testing.T) {
	book := &playbook.Playbook{Name: "rig", Target: "node", Steps: []playbook.Step{{Name: "diag", Action: "agent.run_diag"}}}
	onEachStore(t, book, recoverymode.Approval, func(t *testing.T, f *resumeFixture) {
		c1, _ := f.controller()
		started := f.startThenDie(c1, true, func(inc *types.Incident) { f.queued(inc) })
		id := actionID(started)

		f.book = &playbook.Playbook{Name: "rig", Target: "node",
			Steps: []playbook.Step{{Name: "diag", Action: "agent.run_diag", Params: map[string]string{"diag_level": "3"}}}}
		c2, _ := f.controller()
		f.drive(c2, func(*types.Incident) bool {
			a := f.action(id)
			return !a.Cancelled && a.Action.Params["diag_level"] == "3"
		})
		w := f.entries("withdraw-action")
		if len(w) != 1 || w[0].Params["action_id"] != id || !strings.Contains(w[0].Result, "withdrawn before any agent took it") {
			t.Fatalf("withdraw entries = %+v, want one for %s", w, id)
		}
		got := claim(t, c2, "boot-1")
		if got == nil || got.Action.ID != id || got.Action.Params["diag_level"] != "3" {
			t.Fatalf("the agent was given %+v, want the step's own action under %s", got, id)
		}
		answer(t, c2, "boot-1", got, true)
		inc := f.wait(func(i *types.Incident) bool { return i.State == types.StateVerifying })
		if inc.Playbook != "rig" {
			t.Fatalf("playbook = %s, want the step to end in its own playbook", inc.Playbook)
		}
		for _, e := range f.entries("diag") {
			if strings.HasPrefix(e.Result, types.FailedStepPrefix) {
				t.Fatalf("the step failed: %+v", e)
			}
		}
	})
}

// A changed step whose earlier action an agent holds under an unexpired
// lease fails with the mismatch reason; the earlier action is left to
// finish, and its answer is recorded in the audit trail when it arrives.
func TestAChangedStepLeavesAHeldEarlierActionToFinish(t *testing.T) {
	changedStepFixture(t, false, func(t *testing.T, f *resumeFixture, c2 *Controller, id string, held *types.QueuedAction) {
		if a := f.action(id); a.Cancelled || a.Done {
			t.Fatalf("action = %+v, want the held action left to finish", a)
		}
		if len(f.entries("withdraw-action")) != 0 {
			t.Fatalf("the held action was withdrawn: %+v", f.entries("withdraw-action"))
		}
		answer(t, c2, "boot-1", held, true)
		late := f.entries("late-result")
		// The incident runs the next rung by then, so the entry names the
		// action as one of an earlier step.
		if len(late) != 1 || !mapsEqual(late[0].Params, map[string]string{"action_id": id, "outcome": "ok"}) ||
			late[0].Result != "The agent on node n1 answered action "+id+" of an earlier step after the step had ended: ok." {
			t.Fatalf("late-result entries = %+v, want one for %s", late, id)
		}
		if a := f.action(id); !a.Done || !a.Result.OK || a.Action.Params["diag_level"] != "" {
			t.Fatalf("action = %+v, want the earlier action's own answer", a)
		}
	})
}

// A changed step whose earlier action an agent took and did not answer before
// its lease ended fails with the mismatch reason: the earlier action is
// withdrawn as one whose agent did not answer, and it is not queued again
// with the changed step's params.
func TestAChangedStepFailsOnAnEarlierActionWhoseLeaseEnded(t *testing.T) {
	changedStepFixture(t, true, func(t *testing.T, f *resumeFixture, _ *Controller, id string, _ *types.QueuedAction) {
		if a := f.action(id); !a.Cancelled || a.Attempts == 0 || a.Action.Params["diag_level"] != "" {
			t.Fatalf("action = %+v, want the earlier action withdrawn as taken", a)
		}
		w := f.entries("withdraw-action")
		if len(w) != 1 || w[0].Params["action_id"] != id || !strings.Contains(w[0].Result, "the agent that took it did not answer before its lease ended") {
			t.Fatalf("withdraw entries = %+v, want one for %s", w, id)
		}
	})
}

// A reboot step that the agent answered before the controller restarted is
// the same step after the node came back, although the boot ID the
// controller would send with it now is the new one: it ends with its own
// answer, and the node is not rebooted again.
func TestAnUnchangedRestartedRebootKeepsItsOwnResult(t *testing.T) {
	book := &playbook.Playbook{Name: "rig", Target: "node", Steps: []playbook.Step{
		{Name: "reboot", Action: "agent.reboot"},
	}}
	onEachStore(t, book, recoverymode.Approval, func(t *testing.T, f *resumeFixture) {
		f.setBoot("boot-1")
		c1, _ := f.controller()
		var taken *types.QueuedAction
		started := f.startThenDie(c1, true, func(inc *types.Incident) {
			f.queued(inc)
			if taken = claim(t, c1, "boot-1"); taken == nil {
				t.Fatal("the agent was not given the reboot")
			}
		})
		if taken.Action.Params["boot_id"] != "boot-1" {
			t.Fatalf("reboot params = %v, want the boot ID at dispatch", taken.Action.Params)
		}
		answer(t, c1, "boot-1", taken, true)
		f.setBoot("boot-2")

		c2, _ := f.controller()
		f.drive(c2, func(i *types.Incident) bool { return i.State == types.StateVerifying })
		if len(f.entries("resume")) != 1 {
			t.Fatal("the answered reboot was not resumed")
		}
		if q := claim(t, c2, "boot-2"); q != nil {
			t.Fatalf("the node was sent another action: %+v", q)
		}
		if a := f.action(actionID(started)); a.Action.Params["boot_id"] != "boot-1" {
			t.Fatalf("the stored reboot changed: %+v", a.Action)
		}
	})
}

// drive runs reconcile passes of c, approving each step that asks, until ok.
func (f *resumeFixture) drive(c *Controller, ok func(*types.Incident) bool) *types.Incident {
	f.t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(10 * time.Second)
	for {
		inc := f.get()
		if ok(inc) {
			return inc
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("timeout driving the incident; state=%s playbook=%s step=%d", inc.State, inc.Playbook, inc.StepIndex)
		}
		if inc.State == types.StateAwaitingApproval {
			if err := c.DecideApproval(ctx, inc.ID, "alice", "cli", types.ApprovalApproved, 0, "", ""); err != nil {
				f.t.Fatal(err)
			}
		}
		if !c.isInFlight(inc.ID) {
			c.reconcile(ctx)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (f *resumeFixture) setBoot(boot string) {
	f.t.Helper()
	ctx := context.Background()
	n, err := f.st.GetNode(ctx, "n1")
	if err != nil {
		f.t.Fatal(err)
	}
	n.BootID = boot
	if err := f.st.UpsertNode(ctx, n); err != nil {
		f.t.Fatal(err)
	}
}
