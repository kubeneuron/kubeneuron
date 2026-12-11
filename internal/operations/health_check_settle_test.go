// SPDX-License-Identifier: Apache-2.0

package operations

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A check times out while its agent holds the lease, and the agent then loses
// the diagnostic: no result ever arrives. The action stays leased while the
// lease is live; once it has expired the claim issues the node's next action
// instead, and the reconciliation cancels the diagnostic, with an audit event
// on the run and a line in the log.
func TestTimedOutHealthCheckActionIsCancelledOnceItsLeaseExpires(t *testing.T) {
	for _, form := range []struct {
		name  string
		queue func(t *testing.T, mgr *Manager, st *sqlite.Store, now time.Time) *HealthCheckRun
	}{
		{"action ID is the run ID", func(t *testing.T, mgr *Manager, _ *sqlite.Store, _ time.Time) *HealthCheckRun {
			run, _, err := mgr.CreateHealthCheck(context.Background(), "alice", HealthCheckRequest{
				Node: "gpu-a", Profile: HealthCheckQuick, Reason: "verify recovery", IdempotencyKey: "health-request",
			})
			if err != nil || run.State != "queued" || run.ActionID != run.ID {
				t.Fatalf("health run = %#v err=%v", run, err)
			}
			return run
		}},
		{"action ID of an earlier controller", queueEarlierHealthCheck},
	} {
		t.Run(form.name, func(t *testing.T) {
			mgr, st, now := newOperationManager(t)
			defer func() { _ = st.Close() }()
			var logs bytes.Buffer
			mgr.log = slog.New(slog.NewTextHandler(&logs, nil))
			ctx := context.Background()
			run := form.queue(t, mgr, st, now)

			claimed, err := st.ClaimNextAction(ctx, "gpu-a", "", time.Hour)
			if err != nil || claimed.Action.ID != run.ActionID {
				t.Fatalf("agent claim = %+v err=%v; want %s", claimed, err, run.ActionID)
			}
			mgr.now = func() time.Time { return run.Deadline.Add(time.Second) }
			reconcile := func() {
				t.Helper()
				if err := mgr.ReconcileHealthChecks(ctx); err != nil {
					t.Fatalf("ReconcileHealthChecks: %v", err)
				}
			}
			reconcile()
			ended, err := mgr.GetHealthCheck(ctx, run.ID)
			if err != nil || ended.State != "timed_out" || !strings.Contains(ended.Outcome, "controller issued this check") {
				t.Fatalf("run after its deadline = %#v err=%v; want timed_out", ended, err)
			}

			// Its agent may still be running the diagnostic: under the live
			// lease nothing changes, however often the reconciliation runs.
			reconcile()
			if held, err := st.GetAction(ctx, run.ActionID); err != nil || held.Terminal() || held.LeaseToken != claimed.LeaseToken {
				t.Fatalf("action under its live lease = %+v err=%v; want it as claimed", held, err)
			}
			if events := healthCheckAudit(t, st, run.ID, "cancel-action"); len(events) != 0 || strings.Contains(logs.String(), "cancelled the action") {
				t.Fatalf("cancellation recorded under a live lease: %+v, log %q", events, logs.String())
			}

			// The lease expires without a result. The node's next action is
			// claimed, not the diagnostic again.
			expireActionLease(t, st, run.ActionID)
			if err := st.EnqueueAction(ctx, "gpu-a", types.Action{ID: "reset", IncidentID: "incident-a", Type: types.ActionGPUReset, Timeout: time.Minute}); err != nil {
				t.Fatal(err)
			}
			next, err := st.ClaimNextAction(ctx, "gpu-a", "", time.Hour)
			if err != nil || next.Action.ID != "reset" {
				t.Fatalf("claim after the lease expired = %+v err=%v; want the node's next action", next, err)
			}
			if err := st.CompleteClaimedAction(ctx, next.Action.ID, next.LeaseToken, "", types.ActionResult{ActionID: next.Action.ID, OK: true}); err != nil {
				t.Fatal(err)
			}

			reconcile()
			if settled, err := st.GetAction(ctx, run.ActionID); err != nil || !settled.Cancelled {
				t.Fatalf("action after the reconciliation = %+v err=%v; want cancelled", settled, err)
			}
			events := healthCheckAudit(t, st, run.ID, "cancel-action")
			if len(events) != 1 || events[0].Actor != "system" || events[0].Params["action_id"] != run.ActionID || events[0].Result == "" {
				t.Fatalf("cancel-action audit = %+v; want one event naming %s", events, run.ActionID)
			}
			line := fmt.Sprintf("health_check=%s action=%s node=gpu-a", run.ID, run.ActionID)
			if !strings.Contains(logs.String(), "cancelled the action of a timed-out check") || !strings.Contains(logs.String(), line) {
				t.Fatalf("log = %q; want the cancellation with %q", logs.String(), line)
			}
			if after, err := mgr.GetHealthCheck(ctx, run.ID); err != nil || after.State != "timed_out" || after.ResourceVersion != ended.ResourceVersion {
				t.Fatalf("run after the cancellation = %#v err=%v; want it unchanged", after, err)
			}

			reconcile()
			if again := healthCheckAudit(t, st, run.ID, "cancel-action"); len(again) != 1 {
				t.Fatalf("second pass recorded %d cancellations, want still 1", len(again))
			}
			if _, err := st.ClaimNextAction(ctx, "gpu-a", "", time.Hour); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("claim after the cancellation = %v, want ErrNotFound", err)
			}
		})
	}
}

// An operator cannot cancel a check whose action an agent has claimed: the
// agent may be running the diagnostic. The request is refused, also once the
// lease has expired, and the run stays queued with its action as claimed. So
// no check ends as cancelled with its action unfinished; it ends at its
// deadline as timed_out, and the reconciliation settles the action from there.
func TestCancellingAHealthCheckWhoseActionAnAgentClaimedIsRefused(t *testing.T) {
	mgr, st, _ := newOperationManager(t)
	defer func() { _ = st.Close() }()
	ctx := context.Background()
	run, _, err := mgr.CreateHealthCheck(ctx, "alice", HealthCheckRequest{
		Node: "gpu-a", Profile: HealthCheckQuick, Reason: "verify recovery", IdempotencyKey: "health-request",
	})
	if err != nil || run.State != "queued" {
		t.Fatalf("health run = %#v err=%v", run, err)
	}
	claimed, err := st.ClaimNextAction(ctx, "gpu-a", "", time.Hour)
	if err != nil || claimed.Action.ID != run.ActionID {
		t.Fatalf("agent claim = %+v err=%v; want %s", claimed, err, run.ActionID)
	}

	refused := func(key string) {
		t.Helper()
		got, replayed, err := mgr.CancelHealthCheckRequest(ctx, "alice", run.ID, key, run.ResourceVersion)
		if !errors.Is(err, ErrInvalidState) || got != nil || replayed {
			t.Fatalf("cancel request %s = %#v replayed=%v err=%v; want ErrInvalidState", key, got, replayed, err)
		}
		if after, err := mgr.GetHealthCheck(ctx, run.ID); err != nil || after.State != "queued" || after.ResourceVersion != run.ResourceVersion {
			t.Fatalf("run after the refused cancel = %#v err=%v; want it queued as created", after, err)
		}
		if held, err := st.GetAction(ctx, run.ActionID); err != nil || held.Terminal() || held.LeaseToken != claimed.LeaseToken || held.Attempts != claimed.Attempts {
			t.Fatalf("action after the refused cancel = %+v err=%v; want it as claimed", held, err)
		}
	}
	refused("cancel-under-the-lease")
	expireActionLease(t, st, run.ActionID)
	refused("cancel-after-the-lease")
	if events := healthCheckAudit(t, st, run.ID, "cancel"); len(events) != 0 {
		t.Fatalf("refused cancellations recorded %+v", events)
	}

	mgr.now = func() time.Time { return run.Deadline.Add(time.Second) }
	if err := mgr.ReconcileHealthChecks(ctx); err != nil {
		t.Fatalf("ReconcileHealthChecks: %v", err)
	}
	if ended, err := mgr.GetHealthCheck(ctx, run.ID); err != nil || ended.State != "timed_out" {
		t.Fatalf("run after its deadline = %#v err=%v; want timed_out", ended, err)
	}
	if next, err := st.ClaimNextAction(ctx, "gpu-a", "", time.Minute); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("claim after deadline: %+v, %v", next, err)
	}
	if settled, err := st.GetAction(ctx, run.ActionID); err != nil || !settled.Cancelled {
		t.Fatalf("action after the reconciliation = %+v err=%v; want cancelled", settled, err)
	}
	if events := healthCheckAudit(t, st, run.ID, "cancel-action"); len(events) != 1 {
		t.Fatalf("cancel-action audit = %+v; want one event", events)
	}
}

// queueEarlierHealthCheck writes a queued run as a controller before the run
// ID became the action ID did, with its action under "healthcheck/<run ID>".
func queueEarlierHealthCheck(t *testing.T, mgr *Manager, st *sqlite.Store, now time.Time) *HealthCheckRun {
	t.Helper()
	ctx := context.Background()
	run := &HealthCheckRun{
		ID: "health-earlier", ResourceVersion: 1, Node: "gpu-a", Profile: HealthCheckQuick, State: "queued",
		Reason: "verify recovery", Actor: "alice", ActionID: "healthcheck/health-earlier",
		Deadline: now.Add(maxQuickDiagnosticTimeout), CreatedAt: now, UpdatedAt: now,
	}
	payload, err := marshalPayload(run)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateOperationalResource(ctx, &types.OperationalResource{
		Kind: types.ResourceHealthCheckRun, ID: run.ID, State: run.State, Actor: run.Actor,
		Payload: payload, CreatedAt: now, UpdatedAt: now, ExpiresAt: &run.Deadline, Version: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.EnqueueAction(ctx, "gpu-a", types.Action{
		ID: run.ActionID, Type: types.ActionRunDiag, Timeout: maxQuickDiagnosticTimeout,
		Params: map[string]string{"diag_level": "1", "health_check_id": run.ID},
	}); err != nil {
		t.Fatal(err)
	}
	return run
}

func healthCheckAudit(t *testing.T, st *sqlite.Store, runID, action string) []*types.OperationalAuditEvent {
	t.Helper()
	events, err := st.ListOperationalAudit(context.Background(), types.ResourceHealthCheckRun, runID, 100)
	if err != nil {
		t.Fatal(err)
	}
	var out []*types.OperationalAuditEvent
	for _, event := range events {
		if event.Action == action {
			out = append(out, event)
		}
	}
	return out
}

func expireActionLease(t *testing.T, st *sqlite.Store, id string) {
	t.Helper()
	res, err := st.SQL.ExecContext(context.Background(), "UPDATE actions SET lease_expires_at_ns=? WHERE id=? AND state='leased'", time.Now().Add(-time.Second).UnixNano(), id)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("expire the lease of %s: %d rows, want 1", id, n)
	}
}

func TestUnissuedHealthCheckSettlesWhenDispatchStopsOrDeadlinePasses(t *testing.T) {
	for _, stop := range []decision.ReasonCode{decision.HealthCheckDryRun, decision.HealthCheckPaused, decision.HealthCheckNodePaused, ""} {
		m, st, _ := newOperationManager(t)
		t.Cleanup(func() { _ = st.Close() })
		ctx := t.Context()
		run, _, err := m.CreateHealthCheck(ctx, "alice", HealthCheckRequest{Node: "gpu-a", Profile: HealthCheckQuick, Reason: "verify", IdempotencyKey: "check"})
		if err != nil {
			t.Fatal(err)
		}
		m.healthCheckStopReason = func(_ context.Context, node string) decision.ReasonCode {
			if node != "gpu-a" {
				return ""
			}
			return stop
		}
		state, outcome := "cancelled", decision.HealthCheckExplanation(stop, "gpu-a")
		if stop == "" {
			m.now = func() time.Time { return run.Deadline.Add(time.Second) }
			state, outcome = "timed_out", "The agent was not given this check before its deadline. Run the check again once the agent on the node reports; to see whether it does: kubeneuronctl health"
		}
		if err := m.ReconcileHealthChecks(ctx); err != nil {
			t.Fatal(err)
		}
		got, err := m.GetHealthCheck(ctx, run.ID)
		if err != nil || got.State != state || !strings.Contains(got.Outcome, outcome) {
			t.Fatalf("%s: %+v, %v", stop, got, err)
		}
		action, err := st.GetAction(ctx, run.ActionID)
		if err != nil || !action.Cancelled || action.Attempts != 0 {
			t.Fatalf("action: %+v, %v", action, err)
		}
	}
}

func TestDispatchStopLosesToFirstClaim(t *testing.T) {
	m, st, _ := newOperationManager(t)
	t.Cleanup(func() { _ = st.Close() })
	ctx := t.Context()
	run, _, err := m.CreateHealthCheck(ctx, "alice", HealthCheckRequest{Node: "gpu-a", Profile: HealthCheckQuick, Reason: "verify", IdempotencyKey: "race"})
	if err != nil {
		t.Fatal(err)
	}
	// The observer has read attempts=0. Issue a lease before its guarded update.
	m.healthCheckStopReason = func(context.Context, string) decision.ReasonCode {
		a, err := st.ClaimNextAction(ctx, "gpu-a", "", time.Hour)
		if err != nil || a.Action.ID != run.ActionID {
			t.Fatalf("claim: %+v, %v", a, err)
		}
		return decision.HealthCheckPaused
	}
	if err := m.observeQueuedHealthChecks(ctx); err != nil {
		t.Fatal(err)
	}
	if err := m.StopQueuedHealthChecks(ctx, decision.HealthCheckPaused); err != nil {
		t.Fatal(err)
	}
	got, err := m.GetHealthCheck(ctx, run.ID)
	if err != nil || got.State != "queued" {
		t.Fatalf("run: %+v, %v", got, err)
	}
	a, err := st.GetAction(ctx, run.ActionID)
	if err != nil || a.Attempts != 1 || a.Cancelled {
		t.Fatalf("action: %+v, %v", a, err)
	}
}

func TestObserverDoesNotAttributeExternalCancellationToDryRun(t *testing.T) {
	m, st, _ := newOperationManager(t)
	t.Cleanup(func() { _ = st.Close() })
	ctx := t.Context()
	run, _, err := m.CreateHealthCheck(ctx, "alice", HealthCheckRequest{Node: "gpu-a", Profile: HealthCheckQuick, Reason: "verify", IdempotencyKey: "cancel"})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := st.CancelPendingAction(ctx, run.ActionID); err != nil || !ok {
		t.Fatalf("operator cancellation: %t, %v", ok, err)
	}
	m.healthCheckStopReason = func(context.Context, string) decision.ReasonCode { return decision.HealthCheckDryRun }
	if err := m.StopQueuedHealthChecks(ctx, decision.HealthCheckDryRun); err != nil {
		t.Fatal(err)
	}
	if err := m.observeQueuedHealthChecks(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := m.GetHealthCheck(ctx, run.ID)
	if err != nil || got.Outcome != "cancelled by safety stop or operator" {
		t.Fatalf("run: %+v, %v", got, err)
	}
}

func TestStopQueuedHealthChecksPreservesTransitionReason(t *testing.T) {
	for _, reason := range []decision.ReasonCode{decision.HealthCheckDryRun, decision.HealthCheckPaused} {
		for _, profile := range []HealthCheckProfile{HealthCheckQuick, HealthCheckExtended} {
			for _, observerFirst := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/observerFirst=%t", reason, profile, observerFirst), func(t *testing.T) {
					m, st, now := newOperationManager(t)
					defer func() { _ = st.Close() }()
					ctx := t.Context()
					m.buildSnapshot = func(_ context.Context, _ string, req decision.Request) (decision.Snapshot, error) {
						s := operationSnapshot(now, req)
						s.MaintenanceActive = req.MaintenanceRequired
						return s, nil
					}
					run, _, err := m.CreateHealthCheck(ctx, "alice", HealthCheckRequest{Node: "gpu-a", Profile: profile, Reason: "verify", IdempotencyKey: "check", ElevatedAuthorizationGranted: true, DisruptionBudgetApproved: true})
					if err != nil || run.State != "queued" {
						t.Fatalf("queue: %+v, %v", run, err)
					}
					if observerFirst {
						m.healthCheckStopReason = func(context.Context, string) decision.ReasonCode { return reason }
						if err := m.observeQueuedHealthChecks(ctx); err != nil {
							t.Fatal(err)
						}
					}
					if err := m.StopQueuedHealthChecks(ctx, reason); err != nil {
						t.Fatal(err)
					}
					if _, err := st.CancelPendingActionsForSafetyStop(ctx); err != nil {
						t.Fatal(err)
					}
					m.healthCheckStopReason = nil
					if err := m.observeQueuedHealthChecks(ctx); err != nil {
						t.Fatal(err)
					}
					got, err := m.GetHealthCheck(ctx, run.ID)
					if err != nil || got.State != "cancelled" || got.Outcome != "This check was cancelled before the agent received it: "+decision.HealthCheckExplanation(reason, "gpu-a") {
						t.Fatalf("settled: %+v, %v", got, err)
					}
				})
			}
		}
	}
}
