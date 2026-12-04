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
				enqueue(t, c, "node-a", types.Action{IncidentID: inc.ID, ID: "action-a", Type: types.ActionGPUReset, Timeout: time.Minute})
				wantAttempts := 1
				if leased {
					claim(t, c, "node-a")
					// The agent did not answer, and the lease has ended.
					expireLease(t, c, "action-a")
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
				if err != nil || claimed.Action.ID != "action-a" || claimed.Attempts != wantAttempts {
					t.Fatalf("claim = %+v, %v; want action-a, as attempt %d", claimed, err, wantAttempts)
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
