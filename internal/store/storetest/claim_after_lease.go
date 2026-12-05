// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// ClaimAfterLease checks, for each incident state, whether an action of the
// incident is handed to an agent: one that no agent took yet, and one that an
// agent leased and never answered, once its lease has ended. Only an incident
// in EXECUTING runs the step that waits for the action's result. An agent that
// starts without its action journal runs any action that it is given again;
// docs/troubleshooting.md says when the journal can be moved aside: when each
// incident of the node is in a state for which such an action is not given
// again. open returns an empty store.
func ClaimAfterLease(t *testing.T, open func(t *testing.T) *sqlcore.Core) {
	for _, tc := range []struct {
		state types.IncidentState
		given bool
	}{
		{types.StateOpen, false},
		{types.StateObserving, false},
		{types.StateEvaluating, false},
		{types.StateAwaitingApproval, false},
		{types.StateExecuting, true},
		{types.StateVerifying, false},
		{types.StateNeedsHuman, false},
		{types.StateResolved, false},
		{types.StateExpired, false},
		{types.StateSuperseded, false},
	} {
		for _, leased := range []bool{false, true} {
			name := string(tc.state) + "/pending"
			if leased {
				name = string(tc.state) + "/lease-ended"
			}
			t.Run(name, func(t *testing.T) {
				c := open(t)
				ctx := context.Background()
				now := time.Now()
				inc := &types.Incident{
					ID: "incident-a", Target: types.Target{Node: "node-a", GPUUUID: "GPU-1"},
					Class: types.ClassECCDBE, State: types.StateExecuting, SignalSeen: 1,
					OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
				}
				if err := c.CreateIncident(ctx, inc); err != nil {
					t.Fatal(err)
				}
				current := store.IncidentActionID(inc.ID, inc.StepIndex, inc.Attempt)
				enqueue(t, c, "node-a", types.Action{IncidentID: inc.ID, ID: current, Type: types.ActionGPUReset, Timeout: time.Minute})
				wantAttempts := 1
				if leased {
					claim(t, c, "node-a")
					// The agent did not answer, and the lease has ended.
					expireLease(t, c, current)
					wantAttempts = 2
				}
				query := fmt.Sprintf(`UPDATE incidents SET state=%s WHERE id=%s`, lit(string(tc.state)), lit(inc.ID))
				if _, err := c.SQL.ExecContext(ctx, query); err != nil {
					t.Fatalf("%s: %v", query, err)
				}
				claimed, err := c.ClaimNextAction(ctx, "node-a", "", time.Minute)
				if !tc.given {
					if !errors.Is(err, store.ErrNotFound) {
						t.Fatalf("claim = %+v, %v; want no action", claimed, err)
					}
					return
				}
				if err != nil || claimed.Action.ID != current || claimed.Attempts != wantAttempts {
					t.Fatalf("claim = %+v, %v; want %s, as attempt %d", claimed, err, current, wantAttempts)
				}
			})
		}
	}
	t.Run("no incident row", func(t *testing.T) {
		c := open(t)
		enqueue(t, c, "node-a", types.Action{ID: "janitor-a", Type: types.ActionGPUReset, Timeout: time.Minute})
		enqueue(t, c, "node-a", types.Action{IncidentID: "incident-gone", ID: "action-gone", Type: types.ActionGPUReset, Timeout: time.Minute})
		if got := claim(t, c, "node-a"); got.Action.ID != "janitor-a" {
			t.Fatalf("claimed %s, want janitor-a", got.Action.ID)
		}
	})
}

// ClaimAfterStepEnded checks that an executing incident's action of a step
// the incident no longer runs is not handed to an agent: taken by an agent
// whose lease ended unanswered, or never taken, it is withdrawn in the claim,
// with a withdraw-action entry in the incident's audit trail, and the action
// of the step the incident runs is given. An earlier step's action that an
// agent still holds is left as it is. open returns an empty store.
func ClaimAfterStepEnded(t *testing.T, open func(t *testing.T) *sqlcore.Core) {
	c := open(t)
	ctx := context.Background()
	now := time.Now()
	inc := &types.Incident{
		ID: "incident-a", Target: types.Target{Node: "node-a", GPUUUID: "GPU-1"},
		Class: types.ClassECCDBE, State: types.StateExecuting, SignalSeen: 1,
		OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
	}
	if err := c.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	step0 := store.IncidentActionID(inc.ID, 0, 0)
	enqueue(t, c, "node-a", types.Action{IncidentID: inc.ID, ID: step0, Type: types.ActionCollectBundle, Timeout: time.Minute})
	claim(t, c, "node-a")

	// Step 0 timed out while its agent still held the action, and the
	// incident runs step 1 of the next playbook.
	moveTo := func(step, attempt int) {
		t.Helper()
		query := fmt.Sprintf(`UPDATE incidents SET step_index=%d, attempt=%d WHERE id=%s`, step, attempt, lit(inc.ID))
		if _, err := c.SQL.ExecContext(ctx, query); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	moveTo(1, 1)
	step1 := store.IncidentActionID(inc.ID, 1, 1)
	enqueue(t, c, "node-a", types.Action{IncidentID: inc.ID, ID: step1, Type: types.ActionDriverReinstall, Timeout: time.Minute})
	if got, err := c.ClaimNextAction(ctx, "node-a", "", time.Minute); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("claim while step 0's lease is held = %+v, %v; want no action", got, err)
	}
	if q := action(t, c, step0); actionState(q) != "leased" {
		t.Fatalf("step 0's held action is %s, want leased", actionState(q))
	}

	expireLease(t, c, step0)
	if got := claim(t, c, "node-a"); got.Action.ID != step1 {
		t.Fatalf("claimed %s after step 0's lease ended, want step 1's %s", got.Action.ID, step1)
	}
	if q := action(t, c, step0); actionState(q) != "cancelled" {
		t.Fatalf("step 0's action is %s, want cancelled", actionState(q))
	}

	// An action of an earlier step that no agent took is withdrawn as well.
	if err := c.CompleteClaimedAction(ctx, step1, action(t, c, step1).LeaseToken, "", types.ActionResult{ActionID: step1, OK: true}); err != nil {
		t.Fatal(err)
	}
	step2 := store.IncidentActionID(inc.ID, 2, 1)
	enqueue(t, c, "node-a", types.Action{IncidentID: inc.ID, ID: "untaken", Type: types.ActionGPUReset, Timeout: time.Minute})
	moveTo(2, 1)
	enqueue(t, c, "node-a", types.Action{IncidentID: inc.ID, ID: step2, Type: types.ActionReboot, Timeout: time.Minute})
	if got := claim(t, c, "node-a"); got.Action.ID != step2 {
		t.Fatalf("claimed %s, want step 2's %s", got.Action.ID, step2)
	}

	// The action of the step the incident runs is never withdrawn, also
	// after its lease ended: it is given out again.
	expireLease(t, c, step2)
	if got := claim(t, c, "node-a"); got.Action.ID != step2 || got.Attempts != 2 {
		t.Fatalf("claimed %s (attempt %d) after step 2's lease ended, want step 2's %s again", got.Action.ID, got.Attempts, step2)
	}

	trail, err := c.AuditTrail(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	var withdrawn []string
	for _, e := range trail {
		if e.Action != "withdraw-action" {
			continue
		}
		if e.FromState != types.StateExecuting || e.ToState != types.StateExecuting || e.Actor != "system" {
			t.Errorf("withdraw entry %+v, want system in EXECUTING", e)
		}
		withdrawn = append(withdrawn, e.Params["action_id"]+" "+e.Params["action"]+": "+e.Result)
	}
	want := []string{
		step0 + " collect_bundle: " + store.WithdrawnActionResult(step0, types.ActionCollectBundle, "of an earlier step", true),
		"untaken gpu_reset: " + store.WithdrawnActionResult("untaken", types.ActionGPUReset, "of an earlier step", false),
	}
	if fmt.Sprint(withdrawn) != fmt.Sprint(want) {
		t.Fatalf("withdraw entries\n %q\nwant\n %q", withdrawn, want)
	}
}

// CancelUnclaimed checks that the cancel run in a transition's transaction
// cancels exactly the incident's actions that no agent holds, returns each of
// them, and leaves a held, a finished and another incident's action as they
// were. open returns an empty store.
func CancelUnclaimed(t *testing.T, open func(t *testing.T) *sqlcore.Core) {
	c := open(t)
	ctx := context.Background()
	enqueue(t, c, "node-a", types.Action{IncidentID: "incident-a", ID: "a-done", Type: types.ActionGPUReset, Timeout: time.Minute})
	done := claim(t, c, "node-a")
	if err := c.CompleteClaimedAction(ctx, done.Action.ID, done.LeaseToken, "", types.ActionResult{ActionID: done.Action.ID, OK: true}); err != nil {
		t.Fatal(err)
	}
	enqueue(t, c, "node-a", types.Action{IncidentID: "incident-a", ID: "a-ended", Type: types.ActionReboot, Timeout: time.Minute})
	claim(t, c, "node-a")
	expireLease(t, c, "a-ended")
	enqueue(t, c, "node-b", types.Action{IncidentID: "incident-a", ID: "a-held", Type: types.ActionGPUReset, Timeout: time.Minute})
	claim(t, c, "node-b")
	enqueue(t, c, "node-a", types.Action{IncidentID: "incident-a", ID: "a-pending", Type: types.ActionGPUReset, Timeout: time.Minute})
	enqueue(t, c, "node-a", types.Action{IncidentID: "incident-b", ID: "b-pending", Type: types.ActionGPUReset, Timeout: time.Minute})

	var got []store.CancelledAction
	if err := c.WithTx(ctx, func(tx store.Tx) error {
		var err error
		got, err = tx.CancelUnclaimedActionsForIncident(ctx, "incident-a")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	want := []store.CancelledAction{{ID: "a-ended", Type: types.ActionReboot, Taken: true}, {ID: "a-pending", Type: types.ActionGPUReset}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("cancelled %+v, want %+v", got, want)
	}
	for id, wantState := range map[string]string{
		"a-done": "done", "a-ended": "cancelled", "a-held": "leased", "a-pending": "cancelled", "b-pending": "pending",
	} {
		if q := action(t, c, id); actionState(q) != wantState {
			t.Errorf("%s is %s, want %s", id, actionState(q), wantState)
		}
	}
	// A transaction that does not commit cancels nothing.
	enqueue(t, c, "node-a", types.Action{IncidentID: "incident-c", ID: "c-pending", Type: types.ActionGPUReset, Timeout: time.Minute})
	rollback := errors.New("rollback")
	if err := c.WithTx(ctx, func(tx store.Tx) error {
		if got, err := tx.CancelUnclaimedActionsForIncident(ctx, "incident-c"); err != nil || len(got) != 1 {
			t.Errorf("cancel in tx = %+v, %v; want c-pending", got, err)
		}
		return rollback
	}); !errors.Is(err, rollback) {
		t.Fatal(err)
	}
	if q := action(t, c, "c-pending"); actionState(q) != "pending" {
		t.Fatalf("c-pending is %s after a rollback, want pending", actionState(q))
	}
}

// CancelIncidentActions withdraws, in one transaction, the incident's actions
// that no agent holds, as a transition out of EXECUTING does, and returns how
// many it withdrew.
func CancelIncidentActions(t testing.TB, s interface {
	WithTx(context.Context, func(store.Tx) error) error
}, incidentID string) int {
	t.Helper()
	var n int
	if err := s.WithTx(context.Background(), func(tx store.Tx) error {
		got, err := tx.CancelUnclaimedActionsForIncident(context.Background(), incidentID)
		n = len(got)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return n
}

func actionState(q *types.QueuedAction) string {
	switch {
	case q.Cancelled:
		return "cancelled"
	case q.Dead:
		return "dead"
	case q.Done:
		return "done"
	case q.LeaseToken != "":
		return "leased"
	}
	return "pending"
}
