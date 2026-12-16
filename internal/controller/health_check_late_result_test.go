// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/operations"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// claimedHealthCheck stores a Quick check on node-a in state, with its
// diagnostic action, and lets the agent take that action.
func claimedHealthCheck(t *testing.T, state string) (*Controller, *sqlite.Store, *operations.HealthCheckRun, *types.QueuedAction) {
	t.Helper()
	c, st := newIngestTestController(t)
	ctx := t.Context()
	now := time.Now().UTC()
	run := &operations.HealthCheckRun{
		ID: "health-late", ResourceVersion: 1, Node: "node-a", Profile: operations.HealthCheckQuick, State: state,
		Reason: "check", Actor: "alice", ActionID: "diag-late", Deadline: now.Add(-time.Minute),
		CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour),
	}
	if state == "timed_out" {
		run.Outcome, run.CompletedAt = "no result before the deadline", &run.Deadline
	}
	payload, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateOperationalResource(ctx, &types.OperationalResource{
		Kind: types.ResourceHealthCheckRun, ID: run.ID, State: state, Actor: "alice", Payload: payload,
		CreatedAt: run.CreatedAt, UpdatedAt: run.UpdatedAt, Version: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.EnqueueAction(ctx, "node-a", types.Action{
		ID: run.ActionID, Type: types.ActionRunDiag, Timeout: time.Hour, Params: map[string]string{"health_check_id": run.ID},
	}); err != nil {
		t.Fatal(err)
	}
	claimed, err := st.ClaimNextAction(ctx, "node-a", "", time.Hour)
	if err != nil || claimed.Action.ID != run.ActionID {
		t.Fatalf("claim = %#v, %v", claimed, err)
	}
	if run, err = c.Operations().GetHealthCheck(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	return c, st, run, claimed
}

func lateResultEvents(t *testing.T, st *sqlite.Store, id string) int {
	t.Helper()
	events, err := st.ListOperationalAudit(t.Context(), types.ResourceHealthCheckRun, id, 100)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, event := range events {
		if event.Action == "late-result" {
			n++
		}
	}
	return n
}

// An agent's answer for a check that already timed out, sent while it
// still holds the action, is kept as late_result; the same answer sent
// again is refused and writes nothing more.
func TestAgentAnswerAfterTheDeadlineIsKeptAsALateResult(t *testing.T) {
	c, st, run, claimed := claimedHealthCheck(t, "timed_out")
	req := httptest.NewRequest("POST", "/", nil)
	result := types.ActionResult{ActionID: run.ActionID, OK: true}
	if err := c.CompleteAction(req, "node-a", run.ActionID, claimed.LeaseToken, result); err != nil {
		t.Fatal(err)
	}
	late, err := c.Operations().GetHealthCheck(t.Context(), run.ID)
	if err != nil || late.State != "timed_out" || late.Outcome != run.Outcome || late.LateResult == nil || late.LateResult.State == "" ||
		late.ResourceVersion != run.ResourceVersion+1 {
		t.Fatalf("after the answer = %#v, %v", late, err)
	}
	if err := c.CompleteAction(req, "node-a", run.ActionID, claimed.LeaseToken, result); !errors.Is(err, store.ErrLeaseLost) {
		t.Fatalf("repeated answer = %v, want ErrLeaseLost", err)
	}
	again, err := c.Operations().GetHealthCheck(t.Context(), run.ID)
	if err != nil || again.ResourceVersion != late.ResourceVersion || *again.LateResult != *late.LateResult {
		t.Fatalf("after the repeated answer = %#v, %v", again, err)
	}
	if n := lateResultEvents(t, st, run.ID); n != 1 {
		t.Fatalf("late-result events = %d, want 1", n)
	}
}

// An answer after the agent's hold has ended is refused and not recorded.
func TestAgentAnswerAfterTheHoldEndedIsNotRecorded(t *testing.T) {
	c, st, run, claimed := claimedHealthCheck(t, "timed_out")
	if res, err := st.SQL.ExecContext(t.Context(), "UPDATE actions SET lease_expires_at_ns=? WHERE id=? AND state='leased'",
		time.Now().Add(-time.Second).UnixNano(), run.ActionID); err != nil {
		t.Fatal(err)
	} else if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("expired %d leases, want 1", n)
	}
	before, err := c.Operations().GetHealthCheck(t.Context(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	err = c.CompleteAction(httptest.NewRequest("POST", "/", nil), "node-a", run.ActionID, claimed.LeaseToken, types.ActionResult{ActionID: run.ActionID, OK: true})
	if !errors.Is(err, store.ErrLeaseLost) {
		t.Fatalf("answer after the hold = %v, want ErrLeaseLost", err)
	}
	after, err := c.Operations().GetHealthCheck(t.Context(), run.ID)
	if err != nil || after.LateResult != nil || after.ResourceVersion != before.ResourceVersion {
		t.Fatalf("after the refused answer = %#v, %v", after, err)
	}
	if n := lateResultEvents(t, st, run.ID); n != 0 {
		t.Fatalf("late-result events = %d, want 0", n)
	}
}

// An answer in time leaves the check queued for its next pass, under its
// next version, with no late_result.
func TestAgentAnswerInTimeLeavesTheCheckForItsPass(t *testing.T) {
	c, st, run, claimed := claimedHealthCheck(t, "queued")
	if err := c.CompleteAction(httptest.NewRequest("POST", "/", nil), "node-a", run.ActionID, claimed.LeaseToken, types.ActionResult{ActionID: run.ActionID, OK: true}); err != nil {
		t.Fatal(err)
	}
	after, err := c.Operations().GetHealthCheck(t.Context(), run.ID)
	if err != nil || after.State != "queued" || after.LateResult != nil || after.ResourceVersion != run.ResourceVersion+1 || !after.UpdatedAt.Equal(run.UpdatedAt) {
		t.Fatalf("after the answer = %#v, %v", after, err)
	}
	if n := lateResultEvents(t, st, run.ID); n != 0 {
		t.Fatalf("late-result events = %d, want 0", n)
	}
}
