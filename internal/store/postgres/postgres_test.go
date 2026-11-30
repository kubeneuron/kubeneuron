// SPDX-License-Identifier: Apache-2.0

package postgres

// Conformance tests against a live PostgreSQL. They run when
// KUBENEURON_TEST_POSTGRES_DSN is set (CI provides a service container;
// locally: docker run -d -p 15432:5432 -e POSTGRES_PASSWORD=test
// -e POSTGRES_DB=kubeneuron postgres:16-alpine) and skip otherwise, so the
// default unit run never needs Docker.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	dsn := os.Getenv("KUBENEURON_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("KUBENEURON_TEST_POSTGRES_DSN not set")
	}
	s, err := Open(context.Background(), dsn)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	// Isolated runs: truncate everything between tests.
	for _, table := range []string{
		"event_outbox", "events", "audit_log", "approvals", "impact_previews", "actions",
		"accelerator_reports", "safety_state", "incidents", "nodes",
		"operational_audit_heads", "operational_audit", "operational_resources", "operational_idempotency",
	} {
		if _, err := s.SQL.Exec("TRUNCATE TABLE " + table + " CASCADE"); err != nil {
			t.Fatalf("truncate %s: %v", table, err)
		}
	}
	return s
}

func testIncident(id string) *types.Incident {
	now := time.Now()
	return &types.Incident{
		ID: id, Target: types.Target{Node: "node-a", GPUUUID: "GPU-1"},
		Class: types.ClassECCDBE, State: types.StateOpen, SignalSeen: 1,
		OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
	}
}

func TestIncidentLifecycleAndTxAtomicity(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	err := s.WithTx(ctx, func(tx store.Tx) error {
		if err := tx.CreateIncident(ctx, testIncident("inc-1")); err != nil {
			return err
		}
		return tx.AppendAudit(ctx, &types.AuditEntry{
			IncidentID: "inc-1", Time: time.Now(),
			FromState: types.StateOpen, ToState: types.StateOpen,
			Actor: "system", Action: "open",
		})
	})
	if err != nil {
		t.Fatalf("WithTx: %v", err)
	}
	open, err := s.GetOpenIncident(ctx, types.Target{Node: "node-a", GPUUUID: "GPU-1"}, types.ClassECCDBE)
	if err != nil || open.ID != "inc-1" {
		t.Fatalf("GetOpenIncident = %v, %v", open, err)
	}
	trail, err := s.AuditTrail(ctx, "inc-1")
	if err != nil || len(trail) != 1 {
		t.Fatalf("AuditTrail = %d entries, %v", len(trail), err)
	}

	// A failing fn rolls back both writes.
	sentinel := errors.New("boom")
	err = s.WithTx(ctx, func(tx store.Tx) error {
		other := testIncident("inc-2")
		other.Target.Node = "node-b" // distinct target: no unique-index clash
		if err := tx.CreateIncident(ctx, other); err != nil {
			return err
		}
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("WithTx error = %v", err)
	}
	if _, err := s.GetIncident(ctx, "inc-2"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("rolled-back incident visible: %v", err)
	}

	// The partial unique index allows one open incident per (target, class).
	if err := s.CreateIncident(ctx, testIncident("inc-dup")); err == nil {
		t.Fatal("second open incident for the same target/class must be rejected")
	}
}

func TestUpdateIncidentOptimisticConcurrency(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	inc := testIncident("inc-oc")
	if err := s.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}

	// Two writers snapshot the same version.
	a, err := s.GetIncident(ctx, "inc-oc")
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.GetIncident(ctx, "inc-oc")
	if err != nil {
		t.Fatal(err)
	}
	if a.Version != 0 {
		t.Fatalf("fresh incident version = %d, want 0", a.Version)
	}

	// The first writer wins and its in-memory version advances.
	a.SignalSeen = 7
	if err := s.UpdateIncident(ctx, a); err != nil {
		t.Fatalf("first update = %v", err)
	}
	if a.Version != 1 {
		t.Fatalf("version after successful update = %d, want 1", a.Version)
	}

	// The stale writer must conflict, not clobber. On READ COMMITTED this is the
	// exact case that used to regress state/StepIndex: a writer working from an
	// earlier snapshot is now rejected instead of overwriting the newer row.
	b.SignalSeen = 99
	if err := s.UpdateIncident(ctx, b); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("stale update = %v, want ErrConflict", err)
	}
	got, err := s.GetIncident(ctx, "inc-oc")
	if err != nil {
		t.Fatal(err)
	}
	if got.SignalSeen != 7 {
		t.Fatalf("SignalSeen = %d, want 7 (the winning write must survive)", got.SignalSeen)
	}

	// A genuinely absent incident is ErrNotFound, never ErrConflict.
	if err := s.UpdateIncident(ctx, testIncident("inc-ghost")); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("update of absent incident = %v, want ErrNotFound", err)
	}
}

func TestActionLeaseProtocol(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	action := types.Action{ID: "act-1", IncidentID: "inc-1", Type: types.ActionRunDiag, Timeout: time.Minute}
	if err := s.EnqueueAction(ctx, "node-a", action); err != nil {
		t.Fatal(err)
	}
	// Idempotent enqueue (ON CONFLICT DO NOTHING).
	if err := s.EnqueueAction(ctx, "node-a", action); err != nil {
		t.Fatal(err)
	}

	claimed, err := s.ClaimNextAction(ctx, "node-a", "", time.Minute)
	if err != nil || claimed == nil || claimed.Action.ID != "act-1" || claimed.LeaseToken == "" {
		t.Fatalf("ClaimNextAction = %+v, %v", claimed, err)
	}
	// One unexpired lease per node: no claimable work reports ErrNotFound.
	second, err := s.ClaimNextAction(ctx, "node-a", "", time.Minute)
	if !errors.Is(err, store.ErrNotFound) || second != nil {
		t.Fatalf("second claim = %+v, %v (want ErrNotFound)", second, err)
	}
	// A wrong lease token cannot complete the action.
	res := types.ActionResult{ActionID: "act-1", OK: true}
	if err := s.CompleteClaimedAction(ctx, "act-1", "wrong-token", "", res); !errors.Is(err, store.ErrLeaseLost) {
		t.Fatalf("wrong-token completion = %v, want ErrLeaseLost", err)
	}
	if err := s.CompleteClaimedAction(ctx, "act-1", claimed.LeaseToken, "", res); err != nil {
		t.Fatalf("completion with the held lease: %v", err)
	}
	done, err := s.GetAction(ctx, "act-1")
	if err != nil || done.Result == nil || !done.Result.OK {
		t.Fatalf("completed action = %+v, %v", done, err)
	}
}

func TestEventOutboxExactlyOnceProcessing(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	fresh, err := s.ArchiveAndEnqueueEvent(ctx, &types.AgentEvent{
		EventID: "ev-1", Node: "node-a", XID: 79, Timestamp: time.Now(),
	})
	if err != nil || !fresh {
		t.Fatalf("archive = %v, %v", fresh, err)
	}
	// Replay of the same capture ID is a clean duplicate.
	fresh, err = s.ArchiveAndEnqueueEvent(ctx, &types.AgentEvent{
		EventID: "ev-1", Node: "node-a", XID: 79, Timestamp: time.Now(),
	})
	if err != nil || fresh {
		t.Fatalf("duplicate archive = %v, %v (want false)", fresh, err)
	}

	claimed, err := s.ClaimNextEvent(ctx, "worker-1", time.Minute)
	if err != nil || claimed == nil || claimed.Event.EventID != "ev-1" {
		t.Fatalf("ClaimNextEvent = %+v, %v", claimed, err)
	}
	// Process commits the mutation and the acknowledgment together.
	err = s.ProcessClaimedEvent(ctx, claimed.OutboxID, claimed.LeaseToken, func(tx store.Tx) error {
		return tx.CreateIncident(ctx, testIncident("inc-from-event"))
	})
	if err != nil {
		t.Fatalf("ProcessClaimedEvent: %v", err)
	}
	if _, err := s.GetIncident(ctx, "inc-from-event"); err != nil {
		t.Fatalf("incident from processed event: %v", err)
	}
	// The done item cannot be claimed again: no claimable work is reported
	// as ErrNotFound (the ingest loop's idle signal).
	if next, err := s.ClaimNextEvent(ctx, "worker-1", time.Minute); !errors.Is(err, store.ErrNotFound) || next != nil {
		t.Fatalf("claim after done = %+v, %v (want ErrNotFound)", next, err)
	}
	// A stale token cannot process anything.
	err = s.ProcessClaimedEvent(ctx, claimed.OutboxID, "stale", func(store.Tx) error { return nil })
	if !errors.Is(err, store.ErrEventLeaseLost) {
		t.Fatalf("stale-token process = %v, want ErrEventLeaseLost", err)
	}
}

func TestAcceleratorReportStalenessAndSafetyState(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	now := time.Now()

	report := &types.AgentAcceleratorReport{
		Node: "node-a", NodeUID: "uid-a", BootID: "boot-a", Vendor: types.AcceleratorVendorNVIDIA,
		ObservedAt: now, TopologySafety: types.AcceleratorTopologyVerifiedUnpartitioned,
		Readiness:      types.AcceleratorReadinessReady,
		DriverVersion:  "580.159.03",
		RuntimeVersion: "dcgm-3.3",
		Devices: []types.AgentAcceleratorDevice{{
			ID: "GPU-1", Kind: types.AcceleratorDevicePhysical, Family: types.AcceleratorFamilyGPU,
		}},
	}
	if err := s.UpsertAcceleratorReport(ctx, report); err != nil {
		t.Fatal(err)
	}
	stale := *report
	stale.ObservedAt = now.Add(-time.Minute)
	if err := s.UpsertAcceleratorReport(ctx, &stale); !errors.Is(err, store.ErrStaleAcceleratorReport) {
		t.Fatalf("out-of-order report = %v, want ErrStaleAcceleratorReport", err)
	}
	got, err := s.GetAcceleratorReport(ctx, "node-a", types.AcceleratorVendorNVIDIA)
	if err != nil || got.BootID != "boot-a" || got.Readiness != types.AcceleratorReadinessReady || len(got.Devices) != 1 {
		t.Fatalf("GetAcceleratorReport = %+v, %v", got, err)
	}

	if err := s.SaveSafetyState(ctx, "cooldowns", []byte(`{"k":"v"}`)); err != nil {
		t.Fatal(err)
	}
	payload, err := s.LoadSafetyState(ctx, "cooldowns")
	if err != nil || string(payload) != `{"k":"v"}` {
		t.Fatalf("LoadSafetyState = %q, %v", payload, err)
	}
}

func TestPruneAndSchemaCeiling(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	if err := s.EnqueueAction(ctx, "n1", types.Action{IncidentID: "inc-a", ID: "act-old", Type: types.ActionRunDiag}); err != nil {
		t.Fatal(err)
	}
	if err := s.CompleteAction(ctx, "act-old", types.ActionResult{ActionID: "act-old", OK: true}); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339Nano)
	if _, err := s.SQL.Exec(`UPDATE actions SET updated_at=$1`, old); err != nil {
		t.Fatal(err)
	}
	stats, err := s.Prune(ctx, 24*time.Hour, 0)
	if err != nil || stats.Actions != 1 {
		t.Fatalf("Prune stats = %+v, %v (want 1 action)", stats, err)
	}

	// An older binary refuses a newer schema.
	if _, err := s.SQL.Exec(`INSERT INTO schema_version (version, applied_at) VALUES (9999, 'now')`); err != nil {
		t.Fatal(err)
	}
	dsn := os.Getenv("KUBENEURON_TEST_POSTGRES_DSN")
	if _, err := Open(context.Background(), dsn); err == nil {
		t.Fatal("Open must refuse a future schema version")
	}
	if _, err := s.SQL.Exec(`DELETE FROM schema_version WHERE version = 9999`); err != nil {
		t.Fatal(err)
	}
}

// A terminal incident whose replacement is still open is not history yet: the
// successor and remove-first sweeps find the operation only through this row.
// Pruning it would leave a new instance or a pool size nobody settles. Its
// audit stays with it, and once the record ends it ages out like any other.
func TestPruneKeepsTerminalIncidentWithOpenReplacement(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, tc := range []struct {
		name      string
		open, end func(*types.Incident)
	}{
		{"successor", func(inc *types.Incident) {
			inc.Successor = &types.SuccessorRecord{Successor: cloud.Successor{Operation: "op", Instance: "i-old", Pool: "gpu",
				Phase: cloud.SuccessorCreated, RequestedAt: now, ProviderID: "aws:///z/i-new"}}
		}, func(inc *types.Incident) {
			inc.Successor.Outcome, inc.Successor.EndedAt = types.SuccessorReplaced, &now
		}},
		{"remove-first", func(inc *types.Incident) {
			inc.RemoveFirst = &types.RemoveFirstRecord{RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: "op", Instance: "p/z/i-old", Pool: "gpu",
				Phase: cloud.RemoveFirstDeleting, PlannedAt: now, Restore: "resize", State: map[string]string{"size": "3"}}}
		}, func(inc *types.Incident) {
			inc.RemoveFirst.Outcome, inc.RemoveFirst.EndedAt = types.RemoveFirstRestored, &now
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openTestStore(t)
			ctx := context.Background()

			inc := testIncident("inc-replacing")
			inc.State = types.StateResolved
			tc.open(inc)
			if err := s.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			if err := s.AppendAudit(ctx, &types.AuditEntry{IncidentID: inc.ID, Time: now, FromState: types.StateOpen, ToState: inc.State, Actor: "system", Action: "resolve"}); err != nil {
				t.Fatal(err)
			}
			old := now.Add(-48 * time.Hour).Format(time.RFC3339Nano)
			if _, err := s.SQL.Exec(`UPDATE incidents SET updated_at=$1`, old); err != nil {
				t.Fatal(err)
			}

			stats, err := s.Prune(ctx, 0, 24*time.Hour)
			if err != nil {
				t.Fatalf("Prune: %v", err)
			}
			if stats.Incidents != 0 || stats.Audit != 0 {
				t.Fatalf("prune stats = %+v, want the incident with an open %s record and its audit kept", stats, tc.name)
			}
			got, err := s.GetIncident(ctx, inc.ID)
			if err != nil {
				t.Fatalf("incident with an open %s record was pruned: %v", tc.name, err)
			}
			if !got.Successor.Open() && !got.RemoveFirst.Open() {
				t.Fatalf("kept incident lost its open record: %+v", got)
			}

			tc.end(got)
			if err := s.UpdateIncident(ctx, got); err != nil {
				t.Fatal(err)
			}
			if _, err := s.SQL.Exec(`UPDATE incidents SET updated_at=$1`, old); err != nil {
				t.Fatal(err)
			}
			if stats, err = s.Prune(ctx, 0, 24*time.Hour); err != nil {
				t.Fatalf("Prune: %v", err)
			}
			if stats.Incidents != 1 || stats.Audit != 1 {
				t.Fatalf("prune stats = %+v, want the incident and its audit row gone once the %s record ended", stats, tc.name)
			}
		})
	}
}

// A tripped circuit breaker holds its policy out of automatic until a person
// changes the policy, and nothing is appended to the policy's chain meanwhile.
// Audit retention keeps that chain whatever its age, while an old chain of
// another kind with no summary still goes.
func TestPruneKeepsCircuitBreakerTrips(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	longAgo := time.Now().Add(-72 * time.Hour).UTC()
	for _, event := range []*types.OperationalAuditEvent{
		{Kind: types.ResourceRecoveryPolicy, ResourceID: "gpu-repair", Actor: "system", Action: "circuit-breaker-tripped", Time: longAgo,
			Params: map[string]string{"revision": "generation=3 enabled_at=2026-11-01T00:00:00Z", "incident": "inc-1"}},
		{Kind: types.ResourceIncidentOperation, ResourceID: "inc-1", Actor: "alice", Action: "acknowledge", Time: longAgo},
	} {
		if err := s.AppendOperationalAudit(ctx, event); err != nil {
			t.Fatal(err)
		}
	}

	stats, err := s.Prune(ctx, 0, 24*time.Hour)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if stats.OperationalAudit != 1 || stats.OperationalAuditHeads != 1 {
		t.Fatalf("audit prune stats = %+v, want only the incident-operation chain and its head", stats)
	}
	trips, err := s.ListOperationalAudit(ctx, types.ResourceRecoveryPolicy, "gpu-repair", 0)
	if err != nil || len(trips) != 1 || trips[0].Params["revision"] != "generation=3 enabled_at=2026-11-01T00:00:00Z" {
		t.Fatalf("breaker trips after audit prune = (%#v, %v), want the trip kept", trips, err)
	}
	if others, err := s.ListOperationalAudit(ctx, types.ResourceIncidentOperation, "inc-1", 0); err != nil || len(others) != 0 {
		t.Fatalf("old incident-operation chain after audit prune = (%d, %v), want it gone", len(others), err)
	}
}

func TestActionProtocolAttemptsBootAndCancellation(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	for _, a := range []struct{ id, incident string }{
		{"act-1", "inc-1"}, {"act-2", "inc-1"}, {"act-3", "inc-2"},
	} {
		if err := s.EnqueueAction(ctx, "node-a", types.Action{IncidentID: a.incident,
			ID: a.id, Type: types.ActionRunDiag,
		}); err != nil {
			t.Fatal(err)
		}
	}

	claimed, err := s.ClaimNextAction(ctx, "node-a", "boot-1", time.Minute)
	if err != nil || claimed.Action.ID != "act-1" {
		t.Fatalf("claim = %+v, %v", claimed, err)
	}
	if claimed.Attempts != 1 || claimed.ExecutorBootID != "boot-1" {
		t.Fatalf("claim attempts=%d boot=%q, want 1/boot-1", claimed.Attempts, claimed.ExecutorBootID)
	}

	// Expire the lease; the reclaim increments attempts and rebinds the boot.
	if _, err := s.SQL.Exec(
		`UPDATE actions SET lease_expires_at_ns=$1 WHERE id=$2`,
		time.Now().Add(-time.Second).UnixNano(), "act-1"); err != nil {
		t.Fatal(err)
	}
	reclaimed, err := s.ClaimNextAction(ctx, "node-a", "boot-2", time.Minute)
	if err != nil || reclaimed.Action.ID != "act-1" {
		t.Fatalf("reclaim = %+v, %v", reclaimed, err)
	}
	if reclaimed.Attempts != 2 || reclaimed.ExecutorBootID != "boot-2" {
		t.Fatalf("reclaim attempts=%d boot=%q, want 2/boot-2", reclaimed.Attempts, reclaimed.ExecutorBootID)
	}

	// A result from a different boot with the current lease is a mismatch.
	err = s.CompleteClaimedAction(ctx, "act-1", reclaimed.LeaseToken, "boot-3",
		types.ActionResult{ActionID: "act-1", OK: true})
	if !errors.Is(err, store.ErrExecutorBootMismatch) {
		t.Fatalf("cross-boot completion = %v, want ErrExecutorBootMismatch", err)
	}

	// Cancellation tombstones only this incident's pending work.
	cancelled, err := s.CancelPendingActionsForIncident(ctx, "inc-1")
	if err != nil || cancelled != 1 {
		t.Fatalf("cancelled = %d, %v (want 1: act-2 only)", cancelled, err)
	}
	tombstoned, err := s.GetAction(ctx, "act-2")
	if err != nil || !tombstoned.Cancelled {
		t.Fatalf("cancelled action = %+v, %v (want Cancelled)", tombstoned, err)
	}

	// The leased action still completes on its own boot, and the next claim
	// skips the tombstone to serve the other incident.
	if err := s.CompleteClaimedAction(ctx, "act-1", reclaimed.LeaseToken, "boot-2",
		types.ActionResult{ActionID: "act-1", OK: true}); err != nil {
		t.Fatal(err)
	}
	next, err := s.ClaimNextAction(ctx, "node-a", "boot-2", time.Minute)
	if err != nil || next.Action.ID != "act-3" {
		t.Fatalf("claim after cancel = %+v, %v (want act-3)", next, err)
	}
}

func TestVerifiedStepResultsAfterReopen(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	const id = "recurring"
	if err := s.CreateIncident(ctx, testIncident(id)); err != nil {
		t.Fatal(err)
	}
	audit := func(from, to types.IncidentState, actor, action, result string) {
		t.Helper()
		if err := s.AppendAudit(ctx, &types.AuditEntry{IncidentID: id, Time: time.Now(), FromState: from, ToState: to, Actor: actor, Action: action, Result: result}); err != nil {
			t.Fatal(err)
		}
	}
	const result = "step-outcome: executed platform.cordon"
	audit(types.StateExecuting, types.StateVerifying, "system", "step", result)
	audit(types.StateVerifying, types.StateResolved, "system", "resolve", "healthy")
	results, err := s.VerifiedStepResults(ctx, []string{id})
	if err != nil || len(results[id]) != 1 || results[id][0] != result {
		t.Fatalf("verified closure: %v, %v", results, err)
	}
	audit(types.StateResolved, types.StateOpen, "operator", "reopen", "")
	audit(types.StateOpen, types.StateResolved, "operator", "manual-resolve", "")
	results, err = s.VerifiedStepResults(ctx, []string{id})
	if err != nil || len(results) != 0 {
		t.Fatalf("manual closure after reopen: %v, %v", results, err)
	}
}

func TestConcurrentRepairStepsExcludeNodeAndDevice(t *testing.T) {
	s := openTestStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, id := range []string{"drain", "reset"} {
		inc := testIncident(id)
		if id == "drain" {
			inc.Target.GPUUUID = ""
		}
		if err := s.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
	}
	start := make(chan struct{})
	type result struct {
		admitted bool
		err      error
	}
	results := make(chan result, 2)
	for _, id := range []string{"drain", "reset"} {
		go func(id string) {
			var admitted bool
			err := s.WithTx(ctx, func(tx store.Tx) error {
				<-start
				var err error
				admitted, err = tx.ClaimRepairStep(ctx, "node-a", "uid-a", id, "", id == "reset", time.Now())
				return err
			})
			results <- result{admitted, err}
		}(id)
	}
	close(start)
	a, b := <-results, <-results
	if a.err != nil || b.err != nil || a.admitted == b.admitted {
		t.Fatalf("expected exactly one committed claim, got %+v and %+v", a, b)
	}
}

func TestLateResetResultReleasesOnlyMatchingClaim(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	reset, drain := testIncident("reset"), testIncident("drain")
	drain.Target.GPUUUID = ""
	for _, inc := range []*types.Incident{reset, drain} {
		if err := s.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
	}
	claim := func(incident, action string, device, want bool) {
		t.Helper()
		err := s.WithTx(ctx, func(tx store.Tx) error {
			got, err := tx.ClaimRepairStep(ctx, "node-a", "uid-a", incident, action, device, time.Now())
			if err == nil && got != want {
				t.Errorf("claim %s = %t, want %t", incident, got, want)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	claim(reset.ID, "reset-current", true, true)
	for _, id := range []string{"reset-old", "reset-current"} {
		if err := s.EnqueueAction(ctx, "node-a", types.Action{ID: id, IncidentID: reset.ID, Type: types.ActionGPUReset}); err != nil {
			t.Fatal(err)
		}
		leased, err := s.ClaimNextAction(ctx, "node-a", "boot-a", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		res := types.ActionResult{ActionID: id, OK: true}
		if err := s.CompleteClaimedAction(ctx, id, "obsolete", "boot-a", res); !errors.Is(err, store.ErrLeaseLost) {
			t.Fatalf("obsolete lease: %v", err)
		}
		if err := s.CompleteClaimedAction(ctx, id, leased.LeaseToken, "boot-b", res); !errors.Is(err, store.ErrExecutorBootMismatch) {
			t.Fatalf("wrong boot: %v", err)
		}
		claim(drain.ID, "", false, false)
		if err := s.CompleteClaimedAction(ctx, id, leased.LeaseToken, "boot-a", res); err != nil {
			t.Fatal(err)
		}
		claim(drain.ID, "", false, id == "reset-current")
	}
}

func TestFailedNodeStepReleaseAllowsGPUReset(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	drain, reset := testIncident("drain"), testIncident("reset")
	drain.Target.GPUUUID = ""
	for _, inc := range []*types.Incident{drain, reset} {
		if err := s.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.WithTx(ctx, func(tx store.Tx) error {
		claim := func(id string, device, want bool) error {
			got, err := tx.ClaimRepairStep(ctx, "worker", "uid", id, "", device, time.Now())
			if err == nil && got != want {
				t.Errorf("claim %s = %v, want %v", id, got, want)
			}
			return err
		}
		if err := claim(drain.ID, false, true); err != nil {
			return err
		}
		if err := claim(reset.ID, true, false); err != nil {
			return err
		}
		if err := tx.ReleaseNodeRepairStep(ctx, drain.ID); err != nil {
			return err
		}
		return claim(reset.ID, true, true)
	}); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyEventOrderAndRollbackReader(t *testing.T) {
	s := openTestStore(t)
	const second = "2026-01-02T03:04:05"
	for xid, fraction := range []string{".123401", ".1234", "", ".1", ".123400000"} {
		if _, err := s.SQL.Exec("INSERT INTO events(node,xid,timestamp) VALUES ('node',$1,$2)", xid, second+fraction+"Z"); err != nil {
			t.Fatal(err)
		}
	}
	n, err := s.NormalizeTimestamps(context.Background())
	if err != nil || n != 4 {
		t.Fatalf("updated %d timestamps: %v", n, err)
	}
	rows, err := s.SQL.Query("SELECT xid,timestamp FROM events ORDER BY timestamp,id")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for _, want := range []int{2, 3, 1, 4, 0} {
		var xid int
		var stamp string
		if !rows.Next() {
			t.Fatalf("missing event %d: %v", want, rows.Err())
		}
		if err := rows.Scan(&xid, &stamp); err != nil {
			t.Fatal(err)
		}
		parsed, err := time.Parse(time.RFC3339Nano, stamp)
		if err != nil || xid != want || parsed.UTC().Format("2006-01-02T15:04:05.000000000Z") != stamp {
			t.Fatalf("expected event %d with fixed UTC time, got %d %q: %v", want, xid, stamp, err)
		}
	}
	if rows.Next() || rows.Err() != nil {
		t.Fatalf("unexpected rows or error: %v", rows.Err())
	}
}

// Concurrent decisions of one round, people's approves and rejects and the
// controller's withdrawal: exactly one is recorded, and every writer is
// answered with it.
func TestConcurrentDecisionsOfOneRoundRecordOne(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	inc := testIncident("inc-race")
	inc.State = types.StateAwaitingApproval
	inc.ApprovalEpoch = 1
	if err := s.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordApproval(ctx, &types.Approval{IncidentID: inc.ID, StepName: "drain", Decision: types.ApprovalRequested,
		Actor: "system", Channel: "system", At: time.Now(), ParkEpoch: 1}); err != nil {
		t.Fatal(err)
	}
	decisions := []types.ApprovalDecision{types.ApprovalApproved, types.ApprovalRejected, types.ApprovalWithdrawn}
	const writers = 30
	mine := make([]*types.Approval, writers)
	got := make([]*types.Approval, writers)
	won := make([]bool, writers)
	errs := make([]error, writers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range writers {
		mine[i] = &types.Approval{IncidentID: inc.ID, StepName: "drain", Decision: decisions[i%len(decisions)],
			Actor: fmt.Sprintf("writer-%d", i), Channel: "cli", At: time.Now(), ParkEpoch: 1}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			got[i], won[i], errs[i] = s.DecideApprovalRound(ctx, mine[i], nil)
		}()
	}
	close(start)
	wg.Wait()
	var winner *types.Approval
	for i := range writers {
		if errs[i] != nil {
			t.Fatalf("writer %d: %v", i, errs[i])
		}
		if won[i] {
			if winner != nil {
				t.Fatalf("two winners: %s and %s", winner.Actor, mine[i].Actor)
			}
			winner = mine[i]
		}
	}
	if winner == nil {
		t.Fatal("no winner")
	}
	for i := range writers {
		if got[i].Actor != winner.Actor || got[i].Decision != winner.Decision {
			t.Fatalf("writer %d was answered %s by %s, the winner is %s by %s", i, got[i].Decision, got[i].Actor, winner.Decision, winner.Actor)
		}
	}
	first, err := s.FirstApprovalDecision(ctx, inc.ID, 1)
	if err != nil || first.Actor != winner.Actor {
		t.Fatalf("FirstApprovalDecision = %+v, %v; want %s", first, err, winner.Actor)
	}
	var rows int
	if err := s.SQL.QueryRow("SELECT count(*) FROM approvals WHERE incident_id=$1 AND decision<>'requested'", inc.ID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("%d decision rows, want 1", rows)
	}
}
