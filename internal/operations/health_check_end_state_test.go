// SPDX-License-Identifier: Apache-2.0

package operations

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
)

// A queued check whose action has left the queue for good ends failed with a
// fixed outcome: the run record is updated in place and its complete audit
// event carries the same outcome.
func TestHealthCheckEndsFailedWhenItsActionLeavesTheQueue(t *testing.T) {
	for _, tt := range []struct {
		name    string
		end     func(t *testing.T, st *sqlite.Store, actionID string)
		outcome string
	}{
		{"lease retry budget used up", exhaustActionLeases, "diagnostic action exhausted its lease retry budget"},
		{"action record gone", deleteAction, "diagnostic action record disappeared"},
		{"completed without a result", completeActionWithoutResult, "diagnostic action completed without a result"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mgr, st, _ := newOperationManager(t)
			defer func() { _ = st.Close() }()
			ctx := context.Background()
			run, _, err := mgr.CreateHealthCheck(ctx, "alice", HealthCheckRequest{
				Node: "gpu-a", Profile: HealthCheckQuick, Reason: "verify recovery", IdempotencyKey: "health-request",
			})
			if err != nil || run.State != "queued" {
				t.Fatalf("health run = %#v err=%v", run, err)
			}
			tt.end(t, st, run.ActionID)
			if err := mgr.ReconcileHealthChecks(ctx); err != nil {
				t.Fatal(err)
			}
			ended, err := mgr.GetHealthCheck(ctx, run.ID)
			if err != nil || ended.State != "failed" || ended.Outcome != tt.outcome {
				t.Fatalf("run = %q %q err=%v; want failed %q", ended.State, ended.Outcome, err, tt.outcome)
			}
			if ended.ActionID != run.ActionID || ended.ResourceVersion != run.ResourceVersion+1 || ended.CompletedAt == nil {
				t.Fatalf("run = %+v; want the queued record %+v updated once in place", ended, run)
			}
			events := healthCheckAudit(t, st, run.ID, "complete")
			if len(events) != 1 || events[0].Result != tt.outcome || events[0].Actor != "system" {
				t.Fatalf("complete audit = %+v; want one system event with result %q", events, tt.outcome)
			}
			// A second pass finds no queued run and writes nothing more.
			if err := mgr.ReconcileHealthChecks(ctx); err != nil {
				t.Fatal(err)
			}
			if events := healthCheckAudit(t, st, run.ID, "complete"); len(events) != 1 {
				t.Fatalf("complete audit after a second pass = %+v; want one", events)
			}
		})
	}
}

// exhaustActionLeases lets every lease the queue hands out expire until the
// next claim dead-letters the action.
func exhaustActionLeases(t *testing.T, st *sqlite.Store, actionID string) {
	t.Helper()
	ctx := context.Background()
	for range sqlcore.MaxActionAttempts {
		claimed, err := st.ClaimNextAction(ctx, "gpu-a", "", time.Hour)
		if err != nil || claimed.Action.ID != actionID {
			t.Fatalf("claim = %+v err=%v", claimed, err)
		}
		expireActionLease(t, st, actionID)
	}
	if claimed, err := st.ClaimNextAction(ctx, "gpu-a", "", time.Hour); claimed != nil || (err != nil && !errors.Is(err, store.ErrNotFound)) {
		t.Fatalf("claim after the budget = %+v err=%v; want none", claimed, err)
	}
	if queued, err := st.GetAction(ctx, actionID); err != nil || !queued.Dead {
		t.Fatalf("action = %+v err=%v; want dead", queued, err)
	}
}

// deleteAction removes the action's row, as retention or a wiped queue does.
func deleteAction(t *testing.T, st *sqlite.Store, actionID string) {
	t.Helper()
	res, err := st.SQL.ExecContext(context.Background(), "DELETE FROM actions WHERE id=?", actionID)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("delete action %s: %d rows, want 1", actionID, n)
	}
}

// completeActionWithoutResult marks the action done with no result body.
func completeActionWithoutResult(t *testing.T, st *sqlite.Store, actionID string) {
	t.Helper()
	res, err := st.SQL.ExecContext(context.Background(), "UPDATE actions SET state='done', result='', lease_token='', lease_expires_at_ns=0 WHERE id=?", actionID)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("complete action %s: %d rows, want 1", actionID, n)
	}
	if queued, err := st.GetAction(context.Background(), actionID); err != nil || !queued.Done || queued.Result != nil {
		t.Fatalf("action = %+v err=%v; want done with no result", queued, err)
	}
}
