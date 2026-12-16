// SPDX-License-Identifier: Apache-2.0

package operations

import (
	"context"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// heldTimedOutOutcome is the outcome of a check that timed out while an
// agent held its action, with the end of that hold cut down to the second.
func heldTimedOutOutcome(t *testing.T, st *sqlite.Store, actionID string) string {
	t.Helper()
	action, err := st.GetAction(t.Context(), actionID)
	if err != nil || action.LeaseExpiresAt.IsZero() {
		t.Fatalf("held action = %#v, %v", action, err)
	}
	return "The controller issued this check but received no result before the deadline. See the agent's log on the node. " +
		"If the agent reports a result before " + action.LeaseExpiresAt.UTC().Truncate(time.Second).Format(time.RFC3339) +
		", it is kept with this check as late_result; the state stays timed_out"
}

// lateResultCheck queues a Quick check and lets an agent take its action.
func lateResultCheck(t *testing.T) (*Manager, *sqlite.Store, *HealthCheckRun, *types.QueuedAction) {
	t.Helper()
	mgr, st, _ := newOperationManager(t)
	t.Cleanup(func() { _ = st.Close() })
	run, _, err := mgr.CreateHealthCheck(t.Context(), "alice", HealthCheckRequest{
		Node: "gpu-a", Profile: HealthCheckQuick, Reason: "verify", IdempotencyKey: "late",
	})
	if err != nil || run.State != "queued" {
		t.Fatalf("check = %#v, %v", run, err)
	}
	claimed, err := st.ClaimNextAction(t.Context(), "gpu-a", "", time.Hour)
	if err != nil || claimed.Action.ID != run.ActionID {
		t.Fatalf("claim = %#v, %v", claimed, err)
	}
	return mgr, st, run, claimed
}

func pastDeadline(mgr *Manager, run *HealthCheckRun) time.Time {
	later := run.Deadline.Add(time.Second)
	mgr.now = func() time.Time { return later }
	return later
}

// auditCounts counts the audit events of a check by action.
func auditCounts(t *testing.T, st *sqlite.Store, id string, actions ...string) map[string]int {
	t.Helper()
	out := map[string]int{}
	for _, action := range actions {
		out[action] = len(healthCheckAudit(t, st, id, action))
	}
	return out
}

// The check times out while the agent holds its action, then the agent
// answers: the check stays timed_out and keeps the answer as late_result,
// once. A repeated call and later passes change nothing.
func TestTimedOutHealthCheckKeepsALateResultOnce(t *testing.T) {
	mgr, st, run, claimed := lateResultCheck(t)
	ctx := t.Context()
	heldOutcome := heldTimedOutOutcome(t, st, run.ActionID)
	pastDeadline(mgr, run)
	if err := mgr.ReconcileHealthChecks(ctx); err != nil {
		t.Fatal(err)
	}
	timedOut, err := mgr.getHealthCheck(ctx, run.ID)
	if err != nil || timedOut.State != "timed_out" || timedOut.Outcome != heldOutcome || timedOut.LateResult != nil {
		t.Fatalf("after the deadline = %#v, %v", timedOut, err)
	}

	result := types.ActionResult{ActionID: run.ActionID, OK: true}
	if err := st.CompleteClaimedAction(ctx, run.ActionID, claimed.LeaseToken, "", result); err != nil {
		t.Fatal(err)
	}
	received := run.Deadline.Add(time.Minute + 500*time.Millisecond)
	mgr.now = func() time.Time { return received }
	if err := mgr.RecordHealthCheckActionResult(ctx, run.ID, run.ActionID); err != nil {
		t.Fatal(err)
	}
	state, outcome, evidence, _ := diagnosticActionResultSummary(&result, func() []int { return nil })
	late, err := mgr.getHealthCheck(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := LateResult{State: state, Outcome: outcome, EvidenceDigest: evidence, ReceivedAt: received}
	if late.State != "timed_out" || late.Outcome != heldOutcome || late.LateResult == nil || *late.LateResult != want ||
		late.EvidenceDigest != "" || late.ResourceVersion != timedOut.ResourceVersion+1 {
		t.Fatalf("after the late answer = %#v (late %#v), want late %#v", late, late.LateResult, want)
	}
	if state != "completed" || evidence == "" {
		t.Fatalf("summary %q %q %q", state, outcome, evidence)
	}

	mgr.now = func() time.Time { return received.Add(time.Hour) }
	if err := mgr.RecordHealthCheckActionResult(ctx, run.ID, run.ActionID); err != nil {
		t.Fatal(err)
	}
	if err := mgr.ReconcileHealthChecks(ctx); err != nil {
		t.Fatal(err)
	}
	again, err := mgr.getHealthCheck(ctx, run.ID)
	if err != nil || again.ResourceVersion != late.ResourceVersion || again.State != "timed_out" || *again.LateResult != want {
		t.Fatalf("after a repeated call = %#v, %v", again, err)
	}
	if got := auditCounts(t, st, run.ID, "late-result", "complete", "cancel-action"); got["late-result"] != 1 || got["complete"] != 1 || got["cancel-action"] != 0 {
		t.Fatalf("audit = %v", got)
	}
}

// A check the agent did not hold at the deadline gets no T2 sentence, and a
// result recorded for another action, a check that is not found or a check
// in an end state other than timed_out writes nothing.
func TestLateResultOnlyForTheHeldTimedOutCheck(t *testing.T) {
	mgr, st, _ := newOperationManager(t)
	defer func() { _ = st.Close() }()
	ctx := t.Context()
	run, _, err := mgr.CreateHealthCheck(ctx, "alice", HealthCheckRequest{
		Node: "gpu-a", Profile: HealthCheckQuick, Reason: "verify", IdempotencyKey: "unheld",
	})
	if err != nil {
		t.Fatal(err)
	}
	pastDeadline(mgr, run)
	if err := mgr.ReconcileHealthChecks(ctx); err != nil {
		t.Fatal(err)
	}
	unheld, err := mgr.getHealthCheck(ctx, run.ID)
	if err != nil || unheld.State != "timed_out" || unheld.Outcome != "The agent was not given this check before its deadline. Run the check again once the agent on the node reports; to see whether it does: kubeneuronctl health" {
		t.Fatalf("unheld check = %#v, %v", unheld, err)
	}
	for _, call := range [][2]string{{run.ID, "another-action"}, {"health-gone", run.ActionID}, {run.ID, run.ActionID}} {
		if err := mgr.RecordHealthCheckActionResult(ctx, call[0], call[1]); err != nil {
			t.Fatalf("%v: %v", call, err)
		}
	}
	if after, err := mgr.getHealthCheck(ctx, run.ID); err != nil || after.ResourceVersion != unheld.ResourceVersion || after.LateResult != nil {
		t.Fatalf("after the calls = %#v, %v", after, err)
	}

	// An answer in time: the next pass completes the check from it, and
	// the call after that leaves the completed check as it is.
	mgr, st, run, claimed := lateResultCheck(t)
	if err := st.CompleteClaimedAction(ctx, run.ActionID, claimed.LeaseToken, "", types.ActionResult{ActionID: run.ActionID, OK: true}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.ReconcileHealthChecks(ctx); err != nil {
		t.Fatal(err)
	}
	completed, err := mgr.getHealthCheck(ctx, run.ID)
	if err != nil || completed.State != "completed" {
		t.Fatalf("answered in time = %#v, %v", completed, err)
	}
	if err := mgr.RecordHealthCheckActionResult(ctx, run.ID, run.ActionID); err != nil {
		t.Fatal(err)
	}
	if after, err := mgr.getHealthCheck(ctx, run.ID); err != nil || after.ResourceVersion != completed.ResourceVersion || after.LateResult != nil {
		t.Fatalf("completed check after the call = %#v, %v", after, err)
	}
}

// answerAfterRead is a workflow store whose first GetAction of an action
// runs answer right after the read, as an agent's answer that arrives while
// a pass is between reading the action and writing the check.
type answerAfterRead struct {
	store.Store
	actionID string
	answer   func()
}

func (s *answerAfterRead) GetAction(ctx context.Context, id string) (*types.QueuedAction, error) {
	action, err := s.Store.GetAction(ctx, id)
	if answer := s.answer; id == s.actionID && answer != nil {
		s.answer = nil
		answer()
	}
	return action, err
}

// pausedTouch is an operational store that holds the first write of a run
// outside a transaction until release is closed.
type pausedTouch struct {
	*sqlite.Store
	reached, release chan struct{}
}

func (s *pausedTouch) UpdateOperationalResource(ctx context.Context, resource *types.OperationalResource, expectedVersion int) error {
	if s.reached != nil {
		close(s.reached)
		s.reached = nil
		<-s.release
	}
	return s.Store.UpdateOperationalResource(ctx, resource, expectedVersion)
}

// The agent answers after a pass read the action and before it wrote
// timed_out, and the answer's call writes the check first: the pass's
// version-fenced write conflicts, and the next pass completes the check
// from the answer the normal way. No late_result is written.
func TestAnswerBeforeTheTimedOutWriteCompletesTheCheck(t *testing.T) {
	mgr, st, run, claimed := lateResultCheck(t)
	ctx := t.Context()
	pastDeadline(mgr, run)
	mgr.workflow = &answerAfterRead{Store: st, actionID: run.ActionID, answer: func() {
		if err := st.CompleteClaimedAction(ctx, run.ActionID, claimed.LeaseToken, "", types.ActionResult{ActionID: run.ActionID, OK: true}); err != nil {
			t.Fatal(err)
		}
		if err := mgr.RecordHealthCheckActionResult(ctx, run.ID, run.ActionID); err != nil {
			t.Fatal(err)
		}
	}}
	if err := mgr.ReconcileHealthChecks(ctx); err != nil {
		t.Fatal(err)
	}
	touched, err := mgr.getHealthCheck(ctx, run.ID)
	if err != nil || touched.State != "queued" || touched.LateResult != nil || touched.ResourceVersion != run.ResourceVersion+1 ||
		!touched.UpdatedAt.Equal(run.UpdatedAt) || touched.Outcome != "" {
		t.Fatalf("after the conflicting pass = %#v, %v", touched, err)
	}
	if err := mgr.ReconcileHealthChecks(ctx); err != nil {
		t.Fatal(err)
	}
	done, err := mgr.getHealthCheck(ctx, run.ID)
	if err != nil || done.State != "completed" || done.LateResult != nil || done.Outcome == "" {
		t.Fatalf("after the next pass = %#v, %v", done, err)
	}
	if got := auditCounts(t, st, run.ID, "late-result", "complete"); got["late-result"] != 0 || got["complete"] != 1 {
		t.Fatalf("audit = %v", got)
	}
}

// The agent answers after a pass read the action; the answer's call reads
// the check still queued, but the pass writes timed_out before the call
// writes the check: the call's write conflicts, it reads the check again
// and keeps the answer as late_result.
func TestTimedOutWriteBeforeTheAnswersWriteKeepsALateResult(t *testing.T) {
	mgr, st, run, claimed := lateResultCheck(t)
	ctx := t.Context()
	heldOutcome := heldTimedOutOutcome(t, st, run.ActionID)
	pastDeadline(mgr, run)
	paused := &pausedTouch{Store: st, reached: make(chan struct{}), release: make(chan struct{})}
	reached := paused.reached
	mgr.resources = paused
	recorded := make(chan error, 1)
	mgr.workflow = &answerAfterRead{Store: st, actionID: run.ActionID, answer: func() {
		if err := st.CompleteClaimedAction(ctx, run.ActionID, claimed.LeaseToken, "", types.ActionResult{ActionID: run.ActionID, OK: true}); err != nil {
			t.Error(err)
		}
		go func() { recorded <- mgr.RecordHealthCheckActionResult(ctx, run.ID, run.ActionID) }()
		<-reached
	}}
	if err := mgr.observeQueuedHealthChecks(ctx); err != nil {
		t.Fatal(err)
	}
	timedOut, err := mgr.getHealthCheck(ctx, run.ID)
	if err != nil || timedOut.State != "timed_out" || timedOut.Outcome != heldOutcome {
		t.Fatalf("after the pass = %#v, %v", timedOut, err)
	}
	close(paused.release)
	if err := <-recorded; err != nil {
		t.Fatal(err)
	}
	late, err := mgr.getHealthCheck(ctx, run.ID)
	if err != nil || late.State != "timed_out" || late.LateResult == nil || late.LateResult.State != "completed" {
		t.Fatalf("after the answer = %#v, %v", late, err)
	}
	if got := auditCounts(t, st, run.ID, "late-result", "complete"); got["late-result"] != 1 || got["complete"] != 1 {
		t.Fatalf("audit = %v", got)
	}
}

// The note names the end of the hold cut down to the second, in UTC, while
// that second is after now; otherwise it names the hold itself.
func TestTimedOutHeldNote(t *testing.T) {
	now := time.Date(2026, 9, 5, 12, 0, 0, 200*int(time.Millisecond), time.UTC)
	before := func(at string) string {
		return "If the agent reports a result before " + at + ", it is kept with this check as late_result; the state stays timed_out"
	}
	held := "If the agent reports a result while it still holds this check's action, it is kept with this check as late_result; the state stays timed_out"
	for _, tc := range []struct {
		heldUntil time.Time
		want      string
	}{
		{now.Add(time.Hour), before("2026-09-05T13:00:00Z")},
		{time.Date(2026, 9, 5, 15, 0, 1, 999, time.FixedZone("UTC+2", 2*60*60)), before("2026-09-05T13:00:01Z")},
		{time.Date(2026, 9, 5, 12, 0, 1, 0, time.UTC), before("2026-09-05T12:00:01Z")},
		{time.Date(2026, 9, 5, 12, 0, 0, 900*int(time.Millisecond), time.UTC), held},
		{now.Add(-time.Second), held},
		{time.Time{}, held},
	} {
		if got := timedOutHeldNote(tc.heldUntil, now); got != tc.want {
			t.Errorf("timedOutHeldNote(%s) = %q, want %q", tc.heldUntil.Format(time.RFC3339Nano), got, tc.want)
		}
	}
}
