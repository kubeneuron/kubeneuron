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

// A Quick check, an Extended check and a simulation requested while
// something holds the node. An earlier health check that an agent holds is
// named, in progress (T1b) or past its deadline (R6), also while it is still
// queued at or after its deadline because the controller has not marked it
// timed out yet; a repair step, an incident's slot, a check record that is
// not found, or a check while an incident holds the repair slot gets the
// text for a node held by an incident or an agent's action (held).
func TestHealthCheckHoldExplanationNamesOnlyAHealthCheck(t *testing.T) {
	want := strings.TrimSpace(`
nothing held           Quick       queued Eligible -
nothing held           Extended    queued Eligible -
nothing held           simulate    Eligible -
check in progress      Quick       refused: diagnostic concurrency limit reached for node "gpu-a"
check in progress      Extended    refused: diagnostic concurrency limit reached for node "gpu-a"
check in progress      simulate    Blocked SharedOwnershipConflict T1b
queued at its deadline Quick       refused: diagnostic concurrency limit reached for node "gpu-a"
queued at its deadline Extended    refused: diagnostic concurrency limit reached for node "gpu-a"
queued at its deadline simulate    Blocked SharedOwnershipConflict R6
queued past deadline   Quick       refused: diagnostic concurrency limit reached for node "gpu-a"
queued past deadline   Extended    refused: diagnostic concurrency limit reached for node "gpu-a"
queued past deadline   simulate    Blocked SharedOwnershipConflict R6
check timed out        Quick       blocked Blocked SharedOwnershipConflict R6
check timed out        Extended    blocked Blocked SharedOwnershipConflict R6
check timed out        simulate    Blocked SharedOwnershipConflict R6
repair step            Quick       blocked Blocked SharedOwnershipConflict held
repair step            Extended    blocked Blocked SharedOwnershipConflict held
repair step            simulate    Blocked SharedOwnershipConflict held
check record not found Quick       blocked Blocked SharedOwnershipConflict held
check record not found Extended    blocked Blocked SharedOwnershipConflict held
check record not found simulate    Blocked SharedOwnershipConflict held
incident slot held     Quick       blocked Blocked SharedOwnershipConflict held
incident slot held     Extended    blocked Blocked SharedOwnershipConflict held
incident slot held     simulate    Blocked SharedOwnershipConflict held
timed out, incident    Quick       blocked Blocked SharedOwnershipConflict held
timed out, incident    Extended    blocked Blocked SharedOwnershipConflict held
timed out, incident    simulate    Blocked SharedOwnershipConflict held
`)
	if got := healthCheckHoldMatrix(t, false); got != want {
		t.Fatalf("hold matrix:\n%s\nwant:\n%s", got, want)
	}
}

// A store that cannot list the leased actions decides every case the same
// way and gives the held text in place of the two health check
// explanations.
func TestHealthCheckHoldExplanationNeedsTheLeaseLister(t *testing.T) {
	with := strings.Split(healthCheckHoldMatrix(t, false), "\n")
	without := strings.Split(healthCheckHoldMatrix(t, true), "\n")
	if len(with) != len(without) {
		t.Fatalf("%d lines with the lister, %d without", len(with), len(without))
	}
	for i := range with {
		want := strings.TrimSuffix(strings.TrimSuffix(with[i], " R6"), " T1b")
		if !strings.HasSuffix(want, " -") && !strings.HasSuffix(want, " held") && !strings.Contains(want, "refused:") {
			want += " held"
		}
		if without[i] != want {
			t.Errorf("without the lister:\n%s\nwant:\n%s", without[i], want)
		}
	}
}

// The exact texts, with the check's ID, the node, the deadline of a check in
// progress and the end of the agent's hold on a check past its deadline,
// whether the controller has marked it timed out or not yet.
func TestHealthCheckHoldExplanationTexts(t *testing.T) {
	for _, holderState := range []string{"in progress", "queued past deadline", "timed out"} {
		mgr, st, _ := newHoldManager(t, false)
		holder := holdHealthCheck(t, mgr, st, holderState == "timed out")
		if holderState == "queued past deadline" {
			later := holder.Deadline.Add(time.Second)
			mgr.now = func() time.Time { return later }
		}
		action, err := st.GetAction(t.Context(), holder.ActionID)
		if err != nil {
			t.Fatal(err)
		}
		simulation, _, err := mgr.CreateSimulation(t.Context(), "alice", SimulationRequest{
			Node: "gpu-a", DeviceID: "GPU-a", Action: types.AcceleratorActionResetDevice,
			Scope: types.AcceleratorScopePhysicalDevice, Class: types.ClassECCDBE,
			Rationale: "hold text", IdempotencyKey: "hold-text",
		})
		if err != nil {
			t.Fatal(err)
		}
		want := "Health check " + holder.ID + " is in progress on node gpu-a; its deadline is " + holder.Deadline.UTC().Format(time.RFC3339) +
			". Send this request again when that check has ended: kubeneuronctl health-check show " + holder.ID
		if holderState != "in progress" {
			heldUntil := action.LeaseExpiresAt.UTC()
			if whole := heldUntil.Truncate(time.Second); whole.Before(heldUntil) {
				heldUntil = whole.Add(time.Second)
			}
			want = "Health check " + holder.ID + " on node gpu-a passed its deadline without a result. The agent can still report its result until " +
				heldUntil.Format(time.RFC3339) + ", and requests like this one are blocked for the node until then. " +
				"Send this request again after that time, or sooner if kubeneuronctl health-check show " + holder.ID + " shows a result from the agent"
		}
		if simulation.Decision.Explanation != want {
			t.Errorf("%s: explanation\n%q\nwant\n%q", holderState, simulation.Decision.Explanation, want)
		}
		if !strings.HasSuffix(simulation.Decision.HumanSummary, " — "+want) {
			t.Errorf("%s: summary %q does not end with the explanation", holderState, simulation.Decision.HumanSummary)
		}
		_ = st.Close()
	}
}

// A failed read behind the explanation does not fail the request: each
// request is decided and recorded with the held text, and the
// failure is logged. A corrupt check record fails that read on every request
// for the node until the agent's hold ends.
func TestHealthCheckHoldReadFailureLeavesTheBlockedRecord(t *testing.T) {
	failures := []struct {
		name  string
		setup func(t *testing.T, mgr *Manager, st *sqlite.Store, holder *HealthCheckRun)
	}{
		{"incident list", func(_ *testing.T, mgr *Manager, st *sqlite.Store, _ *HealthCheckRun) {
			mgr.workflow = &failingHoldReads{Store: st, incidents: true}
		}},
		{"lease list", func(_ *testing.T, mgr *Manager, st *sqlite.Store, _ *HealthCheckRun) {
			mgr.workflow = &failingHoldReads{Store: st, leases: true}
		}},
		{"check record read", func(_ *testing.T, mgr *Manager, st *sqlite.Store, holder *HealthCheckRun) {
			mgr.resources = &failingHoldReads{Store: st, run: holder.ID}
		}},
		{"corrupt check record", func(t *testing.T, _ *Manager, st *sqlite.Store, holder *HealthCheckRun) {
			resource, err := st.GetOperationalResource(t.Context(), types.ResourceHealthCheckRun, holder.ID)
			if err != nil {
				t.Fatal(err)
			}
			resource.Payload = []byte(`{"state":7}`)
			if err := st.UpdateOperationalResource(t.Context(), resource, resource.Version); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, failure := range failures {
		for _, request := range []string{"Quick", "Extended", "simulate"} {
			mgr, st, _ := newHoldManager(t, false)
			holder := holdHealthCheck(t, mgr, st, true)
			var logs bytes.Buffer
			mgr.log = slog.New(slog.NewTextHandler(&logs, nil))
			failure.setup(t, mgr, st, holder)
			var line string
			if request == "simulate" {
				simulation, _, err := mgr.CreateSimulation(t.Context(), "alice", SimulationRequest{
					Node: "gpu-a", DeviceID: "GPU-a", Action: types.AcceleratorActionResetDevice,
					Scope: types.AcceleratorScopePhysicalDevice, Class: types.ClassECCDBE,
					Rationale: "hold read", IdempotencyKey: "hold-read",
				})
				if err != nil {
					t.Fatalf("%s, %s: %v", failure.name, request, err)
				}
				line = decisionLine(simulation.Decision) + " [" + simulation.Decision.Explanation + "]"
			} else {
				run, _, err := mgr.CreateHealthCheck(t.Context(), "alice", HealthCheckRequest{
					Node: "gpu-a", Profile: HealthCheckProfile(request), Reason: "verify", IdempotencyKey: "hold-read",
					ElevatedAuthorizationGranted: true, DisruptionBudgetApproved: true,
				})
				if err != nil {
					t.Fatalf("%s, %s: %v", failure.name, request, err)
				}
				line = run.State + " " + decisionLine(run.Decision) + " [" + run.Decision.Explanation + "]"
			}
			want := "Blocked SharedOwnershipConflict [" + heldText + "]"
			if request != "simulate" {
				want = "blocked " + want
			}
			if line != want {
				t.Errorf("%s, %s: %s, want %s", failure.name, request, line, want)
			}
			if !strings.Contains(logs.String(), `msg="health checks: reading the check that holds the node failed" node=gpu-a err=`) {
				t.Errorf("%s, %s: logs\n%s", failure.name, request, logs.String())
			}
			_ = st.Close()
		}
	}
}

// failingHoldReads fails the reads behind a hold explanation.
type failingHoldReads struct {
	*sqlite.Store
	incidents, leases bool
	run               string
}

var errHoldRead = errors.New("hold read failed")

func (s *failingHoldReads) ListIncidents(ctx context.Context, filter store.IncidentFilter) ([]*types.Incident, error) {
	if s.incidents {
		return nil, errHoldRead
	}
	return s.Store.ListIncidents(ctx, filter)
}

func (s *failingHoldReads) ActiveActionLeases(ctx context.Context, node string) ([]*types.QueuedAction, error) {
	if s.leases {
		return nil, errHoldRead
	}
	return s.Store.ActiveActionLeases(ctx, node)
}

func (s *failingHoldReads) GetOperationalResource(ctx context.Context, kind types.OperationalResourceKind, id string) (*types.OperationalResource, error) {
	if kind == types.ResourceHealthCheckRun && id == s.run {
		return nil, errHoldRead
	}
	return s.Store.GetOperationalResource(ctx, kind, id)
}

// hideLeaseLister is a store without ActiveActionLeases.
type hideLeaseLister struct{ store.Store }

// newHoldManager is newOperationManager with a snapshot builder that fences
// ownership the way the controller's does, on an open incident's repair slot
// or any action under a live lease, and opens the maintenance window for a
// health check request (Extended runs only there; a simulation is refused in
// one).
func newHoldManager(t *testing.T, hideLister bool) (*Manager, *sqlite.Store, time.Time) {
	t.Helper()
	mgr, st, now := newOperationManager(t)
	if hideLister {
		mgr.workflow = hideLeaseLister{st}
	}
	mgr.buildSnapshot = func(ctx context.Context, node string, request decision.Request) (decision.Snapshot, error) {
		s := operationSnapshot(mgr.now(), request)
		s.MaintenanceActive = request.Class == decision.ActionDiagnostic
		incidents, err := st.ListIncidents(ctx, store.IncidentFilter{Node: node})
		if err != nil {
			return s, err
		}
		for _, incident := range incidents {
			if !incident.State.Terminal() && incident.RemediationSlotHeld {
				s.IncidentConflict, s.OwnershipConflict = true, true
			}
		}
		leased, err := st.HasActiveActionLease(ctx, node)
		s.OwnershipConflict = s.OwnershipConflict || leased
		return s, err
	}
	return mgr, st, now
}

// holdHealthCheck queues a Quick check and lets an agent take its action;
// timedOut then moves the clock past its deadline and reconciles it.
func holdHealthCheck(t *testing.T, mgr *Manager, st *sqlite.Store, timedOut bool) *HealthCheckRun {
	t.Helper()
	ctx := t.Context()
	run, _, err := mgr.CreateHealthCheck(ctx, "alice", HealthCheckRequest{
		Node: "gpu-a", Profile: HealthCheckQuick, Reason: "earlier check", IdempotencyKey: "holder",
	})
	if err != nil || run.State != "queued" {
		t.Fatalf("holder = %#v, %v", run, err)
	}
	if _, err := st.ClaimNextAction(ctx, "gpu-a", "", time.Hour); err != nil {
		t.Fatal(err)
	}
	if !timedOut {
		return run
	}
	later := run.Deadline.Add(time.Second)
	mgr.now = func() time.Time { return later }
	if err := mgr.observeQueuedHealthChecks(ctx); err != nil {
		t.Fatal(err)
	}
	if run, err = mgr.getHealthCheck(ctx, run.ID); err != nil || run.State != "timed_out" {
		t.Fatalf("holder after its deadline = %#v, %v", run, err)
	}
	return run
}

// heldText explains SharedOwnershipConflict when no health check holds node
// gpu-a.
const heldText = "KubeNeuron did not find node gpu-a free for this request: an incident holds the node's repair slot, " +
	"or an action that the agent has taken is not finished. While that is so, this request is Blocked. To see the incidents: kubeneuronctl incidents"

// healthCheckHoldMatrix is one line per holder and request: the run's state
// or the refusal, the decision with its reason codes, and which explanation
// the decision carries (R6, T1b, held, - for none, ? for any other).
func healthCheckHoldMatrix(t *testing.T, hideLister bool) string {
	t.Helper()
	enqueue := func(t *testing.T, st *sqlite.Store, action types.Action, claim bool) {
		t.Helper()
		if err := st.EnqueueAction(t.Context(), "gpu-a", action); err != nil {
			t.Fatal(err)
		}
		if !claim {
			return
		}
		if _, err := st.ClaimNextAction(t.Context(), "gpu-a", "", time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	repairStep := types.Action{ID: "repair-step", Type: types.ActionGPUReset, Timeout: time.Minute}
	slotHeld := func(t *testing.T, st *sqlite.Store, now time.Time) {
		t.Helper()
		if err := st.CreateIncident(t.Context(), &types.Incident{
			ID: "incident-held", Target: types.Target{Node: "gpu-a", GPUUUID: "GPU-a"},
			Class: types.ClassECCDBE, State: types.StateExecuting, Playbook: "ecc-dbe",
			RemediationSlotHeld: true, SignalSeen: 1, OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	holders := []struct {
		name  string
		setup func(t *testing.T, mgr *Manager, st *sqlite.Store, now time.Time)
	}{
		{"nothing held", func(*testing.T, *Manager, *sqlite.Store, time.Time) {}},
		{"check in progress", func(t *testing.T, mgr *Manager, st *sqlite.Store, _ time.Time) { holdHealthCheck(t, mgr, st, false) }},
		{"queued at its deadline", func(t *testing.T, mgr *Manager, st *sqlite.Store, _ time.Time) {
			deadline := holdHealthCheck(t, mgr, st, false).Deadline
			mgr.now = func() time.Time { return deadline }
		}},
		{"queued past deadline", func(t *testing.T, mgr *Manager, st *sqlite.Store, _ time.Time) {
			later := holdHealthCheck(t, mgr, st, false).Deadline.Add(time.Second)
			mgr.now = func() time.Time { return later }
		}},
		{"check timed out", func(t *testing.T, mgr *Manager, st *sqlite.Store, _ time.Time) { holdHealthCheck(t, mgr, st, true) }},
		{"repair step", func(t *testing.T, _ *Manager, st *sqlite.Store, _ time.Time) { enqueue(t, st, repairStep, true) }},
		{"check record not found", func(t *testing.T, _ *Manager, st *sqlite.Store, _ time.Time) {
			enqueue(t, st, types.Action{ID: "gone-check", Type: types.ActionRunDiag, Timeout: time.Minute,
				Params: map[string]string{"diag_level": "1", "health_check_id": "health-gone"}}, true)
		}},
		{"incident slot held", func(t *testing.T, _ *Manager, st *sqlite.Store, now time.Time) { slotHeld(t, st, now) }},
		{"timed out, incident", func(t *testing.T, mgr *Manager, st *sqlite.Store, now time.Time) {
			holdHealthCheck(t, mgr, st, true)
			slotHeld(t, st, now)
		}},
	}
	kind := func(explanation string) string {
		switch {
		case explanation == "":
			return "-"
		case strings.Contains(explanation, "passed its deadline without a result. The agent can still report"):
			return "R6"
		case strings.Contains(explanation, "is in progress on node"):
			return "T1b"
		case explanation == heldText:
			return "held"
		default:
			return "? " + explanation
		}
	}
	var lines []string
	for _, holder := range holders {
		for _, request := range []string{"Quick", "Extended", "simulate"} {
			mgr, st, now := newHoldManager(t, hideLister)
			holder.setup(t, mgr, st, now)
			line := fmt.Sprintf("%-22s %-11s ", holder.name, request)
			if request == "simulate" {
				simulation, _, err := mgr.CreateSimulation(t.Context(), "alice", SimulationRequest{
					Node: "gpu-a", DeviceID: "GPU-a", Action: types.AcceleratorActionResetDevice,
					Scope: types.AcceleratorScopePhysicalDevice, Class: types.ClassECCDBE,
					Rationale: "hold matrix", IdempotencyKey: "matrix",
				})
				if err != nil {
					t.Fatalf("%s, %s: %v", holder.name, request, err)
				}
				line += decisionLine(simulation.Decision) + " " + kind(simulation.Decision.Explanation)
			} else {
				run, _, err := mgr.CreateHealthCheck(t.Context(), "alice", HealthCheckRequest{
					Node: "gpu-a", Profile: HealthCheckProfile(request), Reason: "verify", IdempotencyKey: "matrix",
					ElevatedAuthorizationGranted: true, DisruptionBudgetApproved: true,
				})
				if err != nil {
					line += "refused: " + err.Error()
				} else {
					line += run.State + " " + decisionLine(run.Decision) + " " + kind(run.Decision.Explanation)
				}
			}
			_ = st.Close()
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}
