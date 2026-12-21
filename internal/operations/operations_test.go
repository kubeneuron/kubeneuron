// SPDX-License-Identifier: Apache-2.0

package operations

import (
	"context"
	"errors"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/internal/inventory"
	"github.com/kubeneuron/kubeneuron/internal/owntext"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func operationProfile() *config.AcceleratorRuntimeProfile {
	return &config.AcceleratorRuntimeProfile{
		Name:              "nvidia-a100",
		NodeSelector:      map[string]string{"pool": "a100"},
		Vendor:            types.AcceleratorVendorNVIDIA,
		ProfileDigest:     "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		DriverVersion:     "550.54.15",
		RuntimeVersion:    "dcgm-3.3.5",
		ProfileUID:        "profile-uid",
		ProfileGeneration: 1,
		MaxReportAge:      config.Duration(5 * time.Minute),
		AllowedActions: []config.AcceleratorActionPolicy{{
			Action:                               types.AcceleratorActionResetDevice,
			Scopes:                               []types.AcceleratorTargetScope{types.AcceleratorScopePhysicalDevice},
			RequireVerifiedUnpartitionedTopology: true,
		}},
	}
}

func operationSnapshot(now time.Time, request decision.Request) decision.Snapshot {
	profile := operationProfile()
	return decision.Snapshot{
		Version:      decision.EvaluatorVersion,
		EvaluatedAt:  now,
		ConfigDigest: "sha256:live-config",
		Node:         types.Node{Name: "gpu-a", UID: "node-uid", Labels: map[string]string{"pool": "a100"}, AgentLastSeen: now.Add(-time.Minute)},
		Report: &types.AgentAcceleratorReport{
			Node: "gpu-a", NodeUID: "node-uid", Vendor: types.AcceleratorVendorNVIDIA,
			ObservedAt: now.Add(-time.Minute), ProfileDigest: profile.ProfileDigest,
			ProfileUID: profile.ProfileUID, ProfileGeneration: profile.ProfileGeneration,
			DriverVersion: profile.DriverVersion, RuntimeVersion: profile.RuntimeVersion,
			TopologySafety: types.AcceleratorTopologyVerifiedUnpartitioned,
			Readiness:      types.AcceleratorReadinessReady,
			Devices:        []types.AgentAcceleratorDevice{{ID: "GPU-a", Kind: types.AcceleratorDevicePhysical, Family: types.AcceleratorFamilyGPU}},
			Capabilities:   []types.AgentAcceleratorCapability{{Action: types.AcceleratorActionResetDevice, Scopes: []types.AcceleratorTargetScope{types.AcceleratorScopePhysicalDevice}}},
		},
		Profile: profile,
		Request: request,
	}
}

func newOperationManager(t *testing.T) (*Manager, *sqlite.Store, time.Time) {
	t.Helper()
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)
	mgr := New(Options{
		Resources: st,
		Workflow:  st,
		Now:       func() time.Time { return now },
		BuildSnapshot: func(_ context.Context, node string, request decision.Request) (decision.Snapshot, error) {
			if node != "gpu-a" {
				t.Fatalf("unexpected node %q", node)
			}
			return operationSnapshot(now, request), nil
		},
		ListNodes: func(context.Context) ([]*types.Node, error) {
			return []*types.Node{{Name: "gpu-a"}}, nil
		},
		CreateIncident: func(_ context.Context, signal types.Signal) (*types.Incident, error) {
			return &types.Incident{ID: "incident-1", Target: signal.Target, Class: signal.Class}, nil
		},
	})
	return mgr, st, now
}

func TestCandidatePreviewIsDurableAndIdempotent(t *testing.T) {
	mgr, st, _ := newOperationManager(t)
	defer func() { _ = st.Close() }()
	content := []byte(`
apiVersion: kubeneuron.io/v1alpha1
kind: CandidateConfiguration
accelerator_profiles:
  - name: nvidia-a100
    node_selector:
      pool: a100
    vendor: nvidia
    profile_digest: sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
    driver_version: "550.54.15"
    runtime_version: dcgm-3.3.5
    profile_uid: profile-uid
    profile_generation: 1
    max_report_age: 5m
    allowed_actions:
      - action: reset-device
        scopes: [physical-device]
        require_verified_unpartitioned_topology: true
`)
	candidate, replayed, err := mgr.CreateCandidate(context.Background(), "alice", CandidateUpload{Content: content, IdempotencyKey: "candidate-request"})
	if err != nil || replayed {
		t.Fatalf("create candidate = %#v replayed=%v err=%v", candidate, replayed, err)
	}
	again, replayed, err := mgr.CreateCandidate(context.Background(), "alice", CandidateUpload{Content: content, IdempotencyKey: "candidate-request"})
	if err != nil || !replayed || again.ID != candidate.ID {
		t.Fatalf("replay candidate = %#v replayed=%v err=%v", again, replayed, err)
	}
	preview, replayed, err := mgr.CreatePreview(context.Background(), "alice", candidate.ID, "preview-request")
	if err != nil || replayed {
		t.Fatalf("create preview = %#v replayed=%v err=%v", preview, replayed, err)
	}
	// The candidate profile is byte-for-byte the live profile, but it is not
	// deployed. The captured pre-deploy report attests the live profile, not
	// the candidate, so the hypothetical After answer must fail closed instead
	// of reading as an unchanged Eligible node.
	if preview.InventorySnapshotID == "" || len(preview.NewlyBlocked) != 1 || len(preview.Unchanged) != 0 {
		t.Fatalf("preview = %#v, want one fail-closed newly-blocked delta", preview)
	}
	delta := preview.NewlyBlocked[0]
	if delta.Before.State != decision.StateEligible || delta.After.State == decision.StateEligible || !delta.Changed {
		t.Fatalf("identical candidate profile delta = %#v, want Eligible before and a non-Eligible after", delta)
	}
	if delta.RuntimeContractImpact == nil || delta.RuntimeContractImpact.PostDeployAttestation != RuntimeContractAttestationFreshRequired {
		t.Fatalf("identical candidate profile impact = %#v, want FreshRequired", delta.RuntimeContractImpact)
	}
	againPreview, replayed, err := mgr.CreatePreview(context.Background(), "alice", candidate.ID, "preview-request")
	if err != nil || !replayed || againPreview.ID != preview.ID {
		t.Fatalf("preview replay = %#v replayed=%v err=%v", againPreview, replayed, err)
	}
}

func TestCandidateCompilerAcceptsNativeRuntimeProfileCR(t *testing.T) {
	mgr, st, _ := newOperationManager(t)
	defer func() { _ = st.Close() }()
	content := []byte(`
apiVersion: kubeneuron.io/v1alpha1
kind: AcceleratorRuntimeProfile
metadata:
  name: nvidia-a100
spec:
  nodeSelector:
    matchLabels:
      pool: a100
  vendor: nvidia
  profileDigest: sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
  driverVersion: "550.54.15"
  runtimeVersion: dcgm-3.3.5
  maxReportAge: 5m
  allowedActions:
    - action: reset-device
      scopes: [physical-device]
      requireVerifiedUnpartitionedTopology: true
`)
	candidate, replayed, err := mgr.CreateCandidate(context.Background(), "alice", CandidateUpload{Content: content, IdempotencyKey: "native-cr"})
	if err != nil || replayed {
		t.Fatalf("create native CR candidate = %#v replay=%v err=%v", candidate, replayed, err)
	}
	if len(candidate.Profiles) != 1 || !strings.HasPrefix(candidate.Profiles[0].ProfileUID, "candidate-") || candidate.ResourceVersion != 1 {
		t.Fatalf("compiled native CR candidate = %#v", candidate)
	}
	if _, _, err := mgr.CreateCandidate(context.Background(), "alice", CandidateUpload{Content: []byte("apiVersion: kubeneuron.io/v1alpha1\nkind: AcceleratorRuntimeProfile\nmetadata: {name: bad}\nspec: {unknown: true}\n"), IdempotencyKey: "bad-native-cr"}); err == nil {
		t.Fatal("unknown native CR field was accepted")
	}
}

func TestCandidateRevocationIsIdempotentAndPreventsPreview(t *testing.T) {
	mgr, st, _ := newOperationManager(t)
	defer func() { _ = st.Close() }()
	content := []byte(`
apiVersion: kubeneuron.io/v1alpha1
kind: CandidateConfiguration
accelerator_profiles:
  - name: nvidia-a100
    node_selector: {pool: a100}
    vendor: nvidia
    profile_digest: sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
    driver_version: "550.54.15"
    runtime_version: dcgm-3.3.5
    profile_uid: profile-uid
    profile_generation: 1
    max_report_age: 5m
    allowed_actions:
      - action: reset-device
        scopes: [physical-device]
        require_verified_unpartitioned_topology: true
`)
	candidate, _, err := mgr.CreateCandidate(context.Background(), "alice", CandidateUpload{Content: content, IdempotencyKey: "candidate-upload"})
	if err != nil {
		t.Fatal(err)
	}
	revoked, replayed, err := mgr.RevokeCandidate(context.Background(), "alice", candidate.ID, "replacement supersedes it", "candidate-revoke", candidate.ResourceVersion)
	if err != nil || replayed || revoked.State != "revoked" || revoked.RevokedAt == nil {
		t.Fatalf("revoke = %#v replay=%v err=%v", revoked, replayed, err)
	}
	replayedCandidate, replayed, err := mgr.RevokeCandidate(context.Background(), "alice", candidate.ID, "replacement supersedes it", "candidate-revoke", candidate.ResourceVersion)
	if err != nil || !replayed || replayedCandidate.ID != candidate.ID || replayedCandidate.State != "revoked" {
		t.Fatalf("revoke replay = %#v replay=%v err=%v", replayedCandidate, replayed, err)
	}
	if _, _, err := mgr.CreatePreview(context.Background(), "alice", candidate.ID, "revoked-preview"); err == nil || !strings.Contains(err.Error(), "invalid lifecycle") {
		t.Fatalf("preview of revoked candidate error = %v", err)
	}
}

// TestHealthCheckActionIDIsOnePathSegment: the agent posts the diagnostic's
// result to a path that holds the action ID, and agents of earlier versions do
// not escape it.
func TestHealthCheckActionIDIsOnePathSegment(t *testing.T) {
	mgr, st, _ := newOperationManager(t)
	defer func() { _ = st.Close() }()
	ctx := context.Background()
	run, _, err := mgr.CreateHealthCheck(ctx, "alice", HealthCheckRequest{
		Node: "gpu-a", Profile: HealthCheckQuick, Reason: "verify recovery", IdempotencyKey: "health-request",
	})
	if err != nil || run.State != "queued" {
		t.Fatalf("health run = %#v err=%v", run, err)
	}
	if run.ActionID == "" || url.PathEscape(run.ActionID) != run.ActionID {
		t.Fatalf("action ID %q is not one path segment as it is", run.ActionID)
	}
	queued, err := st.GetAction(ctx, run.ActionID)
	if err != nil || queued.Action.Type != types.ActionRunDiag || queued.Action.Params["health_check_id"] != run.ID {
		t.Fatalf("queued action = %#v err=%v", queued, err)
	}
}

func TestHealthCheckCancellationAndSimulationIncidentLink(t *testing.T) {
	mgr, st, now := newOperationManager(t)
	defer func() { _ = st.Close() }()
	ctx := context.Background()
	run, replayed, err := mgr.CreateHealthCheck(ctx, "alice", HealthCheckRequest{
		Node: "gpu-a", Profile: HealthCheckQuick, Reason: "verify recovery", IdempotencyKey: "health-request",
	})
	if err != nil || replayed || run.State != "queued" || run.ActionID == "" {
		t.Fatalf("health run = %#v replayed=%v err=%v", run, replayed, err)
	}
	resource, err := st.GetOperationalResource(ctx, types.ResourceHealthCheckRun, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	cancelled, err := mgr.CancelHealthCheck(ctx, "alice", run.ID, resource.Version)
	if err != nil || cancelled.State != "cancelled" {
		t.Fatalf("cancel health = %#v err=%v", cancelled, err)
	}

	simulation, replayed, err := mgr.CreateSimulation(ctx, "alice", SimulationRequest{
		Node: "gpu-a", DeviceID: "GPU-a", Action: types.AcceleratorActionResetDevice,
		Scope: types.AcceleratorScopePhysicalDevice, Class: types.ClassECCDBE,
		Rationale: "validate the frozen recovery path", IdempotencyKey: "simulation-request",
	})
	if err != nil || replayed || !simulation.Decision.Permitted() {
		t.Fatalf("simulation = %#v replayed=%v err=%v", simulation, replayed, err)
	}
	simResource, err := st.GetOperationalResource(ctx, types.ResourceRemediationSimulation, simulation.ID)
	if err != nil {
		t.Fatal(err)
	}
	// The simulation names the GPU by UUID only; the incident takes the
	// index the node's agent reported for it, not 0.
	if err := st.UpsertAgentRegistration(ctx, &types.Node{Name: "gpu-a", AgentLastSeen: now, GPUs: []types.GPUInfo{{Index: 0, UUID: "GPU-z"}, {Index: 2, UUID: "GPU-a"}}}); err != nil {
		t.Fatal(err)
	}
	incident, err := mgr.CreateIncidentFromSimulation(ctx, "alice", simulation.ID, "approved after review", simResource.Version)
	if err != nil || incident.ID != "incident-1" || incident.Target.GPUUUID != "GPU-a" || incident.Target.GPUIndex != 2 {
		t.Fatalf("incident = %#v err=%v", incident, err)
	}
	stored, err := mgr.GetSimulation(ctx, simulation.ID)
	if err != nil || stored.IncidentID != incident.ID {
		t.Fatalf("stored simulation = %#v err=%v", stored, err)
	}

	passive, _, err := mgr.CreateHealthCheck(ctx, "alice", HealthCheckRequest{
		Node: "gpu-a", Profile: HealthCheckPassive, Reason: "capture", IdempotencyKey: "passive-request",
	})
	if err != nil || passive.State != "completed" || !strings.HasPrefix(passive.EvidenceDigest, "sha256:") || !passive.Deadline.Equal(now.Add(maxQuickDiagnosticTimeout)) {
		t.Fatalf("passive = %#v err=%v", passive, err)
	}
}

func TestAutonomyPlanRequiresDistinctApprovalsAndReevaluatesCanary(t *testing.T) {
	mgr, st, now := newOperationManager(t)
	defer func() { _ = st.Close() }()
	ctx := context.Background()
	// The canary selector is part of the safety envelope, so the fixture's
	// inventory must prove the node belongs to it.
	mgr.listNodes = func(context.Context) ([]*types.Node, error) {
		return []*types.Node{{Name: "gpu-a", Labels: map[string]string{"pool": "a100"}}}, nil
	}
	simulation, _, err := mgr.CreateSimulation(ctx, "alice", SimulationRequest{
		Node: "gpu-a", DeviceID: "GPU-a", Action: types.AcceleratorActionResetDevice,
		Scope: types.AcceleratorScopePhysicalDevice, Class: types.ClassECCDBE,
		Rationale: "qualify narrow autonomy", IdempotencyKey: "autonomy-simulation",
	})
	if err != nil || !simulation.Decision.Permitted() {
		t.Fatalf("simulation = %#v err=%v", simulation, err)
	}
	plan, replayed, err := mgr.CreateAutonomyPlan(ctx, "author", AutonomyPlanRequest{
		Selector: map[string]string{"pool": "a100"}, PolicyRef: "ecc-reset@sha256:policy", ProfileRef: "nvidia-a100#1",
		AllowedActions: []types.AcceleratorAction{types.AcceleratorActionResetDevice},
		Evidence:       AutonomyEvidenceRequirements{MaxAge: 5 * time.Minute, RequiredSources: []string{"agent"}},
		Guardrails:     AutonomyGuardrails{MaxConcurrentNodes: 1, MaxActionsPerHour: 2, ErrorBudget: 0, NoActiveIncident: true},
		Rollout:        AutonomyRolloutPolicy{CanaryNodes: 1, BakeDuration: time.Minute},
		Approvals:      AutonomyApprovalRequirements{RequiredRoles: []string{"platform", "safety"}, DistinctSubjects: true},
		SimulationID:   simulation.ID, ExpiresAt: now.Add(time.Hour), IdempotencyKey: "autonomy-plan",
	})
	if err != nil || replayed || plan.State != AutonomySimulated || plan.ResourceVersion != 1 {
		t.Fatalf("plan = %#v replay=%v err=%v", plan, replayed, err)
	}
	if _, err := mgr.ApproveAutonomyPlan(ctx, "same-person", plan.ID, "platform", plan.ResourceVersion); err != nil {
		t.Fatalf("first approval: %v", err)
	}
	plan, err = mgr.GetAutonomyPlan(ctx, plan.ID)
	if err != nil || plan.State != AutonomyAwaitingApproval {
		t.Fatalf("after first approval = %#v err=%v", plan, err)
	}
	if _, err := mgr.ApproveAutonomyPlan(ctx, "same-person", plan.ID, "safety", plan.ResourceVersion); err == nil {
		t.Fatal("one actor satisfied both required roles")
	}
	plan, err = mgr.GetAutonomyPlan(ctx, plan.ID)
	if err != nil {
		t.Fatal(err)
	}
	plan, err = mgr.ApproveAutonomyPlan(ctx, "safety-person", plan.ID, "safety", plan.ResourceVersion)
	if err != nil || plan.State != AutonomyCanary || plan.RolloutID == "" {
		t.Fatalf("second approval = %#v err=%v", plan, err)
	}
	if err := mgr.ReconcileAutonomy(ctx); err != nil {
		t.Fatal(err)
	}
	plan, err = mgr.GetAutonomyPlan(ctx, plan.ID)
	if err != nil || plan.State != AutonomyBaking {
		t.Fatalf("canary reconciliation = %#v err=%v", plan, err)
	}
	rollout, err := mgr.GetAutonomyRollout(ctx, plan.ID)
	if err != nil || len(rollout.Observations) != 1 || !rollout.Observations[0].Decision.Permitted() {
		t.Fatalf("rollout = %#v err=%v", rollout, err)
	}
	staleBaking := *plan
	paused, err := mgr.PauseAutonomyPlan(ctx, "operator", plan.ID, "hold for review", plan.ResourceVersion)
	if err != nil {
		t.Fatalf("pause plan: %v", err)
	}
	if err := mgr.moveAutonomyPlanTx(ctx, &staleBaking, AutonomyEnabled, "stale bake completion"); !errors.Is(err, store.ErrOperationalConflict) {
		t.Fatalf("stale transition after pause = %v, want optimistic conflict", err)
	}
	current, err := mgr.GetAutonomyPlan(ctx, plan.ID)
	if err != nil || current.State != AutonomyPaused {
		t.Fatalf("pause must win stale reconciliation: %#v err=%v", current, err)
	}
	resumed, err := mgr.ResumeAutonomyPlan(ctx, "operator", plan.ID, "fresh review", paused.ResourceVersion)
	if err != nil {
		t.Fatalf("resume plan: %v", err)
	}
	staleCanary := *resumed
	rolledBack, err := mgr.RollbackAutonomyPlan(ctx, "operator", plan.ID, "emergency stop", resumed.ResourceVersion)
	if err != nil {
		t.Fatalf("rollback plan: %v", err)
	}
	if err := mgr.moveAutonomyPlanTx(ctx, &staleCanary, AutonomyBaking, "stale canary completion"); !errors.Is(err, store.ErrOperationalConflict) {
		t.Fatalf("stale transition after rollback = %v, want optimistic conflict", err)
	}
	if rolledBack.State != AutonomyRolledBack {
		t.Fatalf("rollback must win stale reconciliation: %#v", rolledBack)
	}
}

func TestAutonomyCanaryUsesPersistedIdempotentEffectHandOff(t *testing.T) {
	mgr, st, now := newOperationManager(t)
	defer func() { _ = st.Close() }()
	ctx := context.Background()
	current := now
	mgr.now = func() time.Time { return current }
	mgr.listNodes = func(context.Context) ([]*types.Node, error) {
		return []*types.Node{{Name: "gpu-a", Labels: map[string]string{"pool": "a100"}}}, nil
	}
	calls := 0
	mgr.autonomyExecute = func(_ context.Context, effect AutonomyEffectRequest) (AutonomyEffectResult, error) {
		calls++
		if effect.EffectID == "" || effect.DecisionSnapshotID == "" || effect.Action != types.AcceleratorActionResetDevice || effect.TargetDeviceID != "GPU-a" {
			t.Fatalf("effect request = %#v", effect)
		}
		return AutonomyEffectResult{State: "accepted", Summary: "qualified executor accepted", Reference: "effect://test/1"}, nil
	}
	simulation, _, err := mgr.CreateSimulation(ctx, "alice", SimulationRequest{
		Node: "gpu-a", DeviceID: "GPU-a", Action: types.AcceleratorActionResetDevice, Scope: types.AcceleratorScopePhysicalDevice,
		Class: types.ClassECCDBE, Rationale: "qualify executor hand-off", IdempotencyKey: "effect-simulation",
	})
	if err != nil {
		t.Fatal(err)
	}
	plan, _, err := mgr.CreateAutonomyPlan(ctx, "author", AutonomyPlanRequest{
		Selector: map[string]string{"pool": "a100"}, PolicyRef: "ecc@sha256:policy", ProfileRef: "a100#1",
		AllowedActions: []types.AcceleratorAction{types.AcceleratorActionResetDevice},
		Evidence:       AutonomyEvidenceRequirements{MaxAge: 5 * time.Minute, RequiredSources: []string{"agent"}},
		Guardrails:     AutonomyGuardrails{MaxConcurrentNodes: 1, MaxActionsPerHour: 2, ErrorBudget: 0, NoActiveIncident: true},
		Rollout:        AutonomyRolloutPolicy{CanaryNodes: 1, BakeDuration: time.Minute},
		Approvals:      AutonomyApprovalRequirements{RequiredRoles: []string{"platform", "safety"}, DistinctSubjects: true},
		SimulationID:   simulation.ID, ExpiresAt: now.Add(time.Hour), IdempotencyKey: "effect-plan",
	})
	if err != nil {
		t.Fatal(err)
	}
	plan, err = mgr.ApproveAutonomyPlan(ctx, "platform", plan.ID, "platform", plan.ResourceVersion)
	if err != nil {
		t.Fatal(err)
	}
	plan, err = mgr.ApproveAutonomyPlan(ctx, "safety", plan.ID, "safety", plan.ResourceVersion)
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.ReconcileAutonomy(ctx); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("executor calls = %d, want one", calls)
	}
	rollout, err := mgr.GetAutonomyRollout(ctx, plan.ID)
	if err != nil || rollout.ExecutionMode != "hardware-qualified" || rollout.ActionsThisHour != 1 || len(rollout.Observations) != 1 || rollout.Observations[0].EffectID == "" {
		t.Fatalf("rollout = %#v err=%v", rollout, err)
	}
	effect, err := st.GetOperationalResource(ctx, types.ResourceAutonomyEffect, rollout.Observations[0].EffectID)
	if err != nil || effect.State != "accepted" {
		t.Fatalf("effect resource = %#v err=%v", effect, err)
	}
	if effect.ExpiresAt == nil || !effect.ExpiresAt.Equal(plan.ExpiresAt) {
		t.Fatalf("effect must be retained through the plan envelope: effect=%#v plan=%#v", effect.ExpiresAt, plan.ExpiresAt)
	}
	// An executor acknowledgement is not itself a successful bake. The current
	// fixture's report predates the effect, so the first matured bake must
	// persist that missing post-effect evidence and roll back at error budget 0.
	current = current.Add(time.Minute)
	if err := mgr.ReconcileAutonomy(ctx); err != nil {
		t.Fatal(err)
	}
	plan, err = mgr.GetAutonomyPlan(ctx, plan.ID)
	if err != nil || plan.State != AutonomyRolledBack {
		t.Fatalf("stale post-effect evidence must roll back bake: %#v err=%v", plan, err)
	}
	rollout, err = mgr.GetAutonomyRollout(ctx, plan.ID)
	if err != nil || len(rollout.BakeMeasurements) != 1 || !strings.Contains(rollout.BakeMeasurements[0].Summary, "not observed after") {
		t.Fatalf("bake measurement = %#v err=%v", rollout, err)
	}
}

func TestAutonomyNeverExecutesAfterConfigurationBindingChanges(t *testing.T) {
	mgr, st, now := newOperationManager(t)
	defer func() { _ = st.Close() }()
	ctx := context.Background()
	mgr.listNodes = func(context.Context) ([]*types.Node, error) {
		return []*types.Node{{Name: "gpu-a", Labels: map[string]string{"pool": "a100"}}}, nil
	}
	configDigest := "sha256:live-config"
	mgr.buildSnapshot = func(_ context.Context, node string, request decision.Request) (decision.Snapshot, error) {
		snapshot := operationSnapshot(now, request)
		snapshot.Node.Name, snapshot.Report.Node = node, node
		snapshot.ConfigDigest = configDigest
		return snapshot, nil
	}
	executorCalls := 0
	mgr.autonomyExecute = func(context.Context, AutonomyEffectRequest) (AutonomyEffectResult, error) {
		executorCalls++
		return AutonomyEffectResult{State: "accepted"}, nil
	}
	simulation, _, err := mgr.CreateSimulation(ctx, "alice", SimulationRequest{
		Node: "gpu-a", DeviceID: "GPU-a", Action: types.AcceleratorActionResetDevice,
		Scope: types.AcceleratorScopePhysicalDevice, Class: types.ClassECCDBE,
		Rationale: "freeze approved revision", IdempotencyKey: "changed-config-simulation",
	})
	if err != nil || !simulation.Decision.Permitted() {
		t.Fatalf("simulation = %#v err=%v", simulation, err)
	}
	plan, _, err := mgr.CreateAutonomyPlan(ctx, "author", AutonomyPlanRequest{
		Selector: map[string]string{"pool": "a100"}, PolicyRef: "ecc@sha256:policy", ProfileRef: "a100#1",
		AllowedActions: []types.AcceleratorAction{types.AcceleratorActionResetDevice},
		Evidence:       AutonomyEvidenceRequirements{MaxAge: 5 * time.Minute, RequiredSources: []string{"agent"}},
		Guardrails:     AutonomyGuardrails{MaxConcurrentNodes: 1, MaxActionsPerHour: 1, ErrorBudget: 0, NoActiveIncident: true},
		Rollout:        AutonomyRolloutPolicy{CanaryNodes: 1, BakeDuration: time.Minute},
		Approvals:      AutonomyApprovalRequirements{RequiredRoles: []string{"platform", "safety"}, DistinctSubjects: true},
		SimulationID:   simulation.ID, ExpiresAt: now.Add(time.Hour), IdempotencyKey: "changed-config-plan",
	})
	if err != nil {
		t.Fatal(err)
	}
	plan, err = mgr.ApproveAutonomyPlan(ctx, "platform", plan.ID, "platform", plan.ResourceVersion)
	if err != nil {
		t.Fatal(err)
	}
	plan, err = mgr.ApproveAutonomyPlan(ctx, "safety", plan.ID, "safety", plan.ResourceVersion)
	if err != nil {
		t.Fatal(err)
	}

	// The live controller configuration changes after the approval/simulation
	// were frozen. The canary must retain the blocked observation rather than
	// replacing this value with the plan's historical digest.
	configDigest = "sha256:replacement-config"
	if err := mgr.ReconcileAutonomy(ctx); err != nil {
		t.Fatal(err)
	}
	if executorCalls != 0 {
		t.Fatalf("executor calls = %d, want zero after config change", executorCalls)
	}
	plan, err = mgr.GetAutonomyPlan(ctx, plan.ID)
	if err != nil || plan.State != AutonomyPaused {
		t.Fatalf("plan = %#v err=%v, want paused", plan, err)
	}
	rollout, err := mgr.GetAutonomyRollout(ctx, plan.ID)
	if err != nil || len(rollout.Observations) != 1 {
		t.Fatalf("rollout = %#v err=%v", rollout, err)
	}
	if got := rollout.Observations[0].Decision.ReasonCodes; len(got) != 1 || got[0] != decision.ReasonConfigurationChanged {
		t.Fatalf("rollout reasons = %#v, want configuration change", got)
	}
}

func TestDiagnosticResultSummaryNeverCopiesRawOutput(t *testing.T) {
	state, outcome, digest, _ := diagnosticActionResultSummary(&types.ActionResult{
		OK: true, Output: "token=top-secret\\nworkload=private-job",
	}, nil)
	if state != "completed" || !strings.HasPrefix(digest, "sha256:") {
		t.Fatalf("summary = state=%q digest=%q", state, digest)
	}
	if strings.Contains(outcome, "top-secret") || strings.Contains(outcome, "private-job") {
		t.Fatalf("raw diagnostic output leaked into summary %q", outcome)
	}
	state, outcome, digest, _ = diagnosticActionResultSummary(&types.ActionResult{OK: false, Error: "driver unsupported: token=still-secret"}, nil)
	if state != "failed" || !strings.Contains(outcome, "unsupported") || !strings.HasPrefix(digest, "sha256:") || strings.Contains(outcome, "still-secret") {
		t.Fatalf("failed summary = state=%q outcome=%q digest=%q", state, outcome, digest)
	}
}

// TestDiagnosticResultSummarySaysWhenDCGMDidNotStart: a health check whose
// diagnostic never started says so and names what to set, instead of the
// generic failure that sends the operator to the raw agent evidence.
func TestDiagnosticResultSummarySaysWhenDCGMDidNotStart(t *testing.T) {
	state, outcome, digest, _ := diagnosticActionResultSummary(&types.ActionResult{
		OK: false, Error: "agent prose: token=still-secret", Refusal: types.RefusalNoDCGMClient,
	}, nil)
	if state != "failed" || outcome != types.NoDCGMClientMessage || !strings.HasPrefix(digest, "sha256:") {
		t.Fatalf("summary = state=%q outcome=%q digest=%q", state, outcome, digest)
	}
	// Without the code the same text is the agent's prose, not a claim.
	if _, outcome, _, _ = diagnosticActionResultSummary(&types.ActionResult{OK: false, Error: types.NoDCGMClientMessage}, nil); outcome == types.NoDCGMClientMessage {
		t.Fatalf("summary without a refusal code = %q, want the generic failure", outcome)
	}
}

// TestDiagnosticResultSummaryReadsTheDCGMResult pins the outcome for each
// reading of DCGM's result: the reading picks the sentence and never the
// state, and a result without a reading reads as it did before.
func TestDiagnosticResultSummaryReadsTheDCGMResult(t *testing.T) {
	const (
		completed   = "diagnostic ended without an error, but KubeNeuron has no passing reading of its result. This outcome does not say that any DCGM test passed. No KubeNeuron command shows the raw output; the agent writes it to its action journal on the node, /var/lib/kube-neuron/actions.jsonl, in the record with this health check's ID"
		failed      = "diagnostic action failed and KubeNeuron has no reading of its result. This outcome does not say that the GPU is faulty. To learn more, look for this health check's ID in the log of the agent Pod on the node and in the agent's action journal on the node, /var/lib/kube-neuron/actions.jsonl; no KubeNeuron command shows either"
		unsupported = "diagnostic capability is unsupported by the reporting agent"
		passed      = "diagnostic completed; the DCGM tests that ran passed"
		persistence = "DCGM's software test failed: DCGM reported that persistence mode is disabled for a GPU on the node. Whether persistence mode is on depends on how the driver was installed on the node: see docs/operations.md#gpu-persistence-mode-and-dcgms-software-test"
	)
	for _, tt := range []struct {
		name   string
		result types.ActionResult
		state  string
		want   string
	}{
		{"A: completed, no reading", types.ActionResult{OK: true}, "completed", completed},
		{"A: failed, no reading", types.ActionResult{Error: "exit status 226"}, "failed", failed},
		{"A: a value this build does not read", types.ActionResult{Error: "exit status 226", Diag: "v2;result=fail;failed=software:29"}, "failed", failed},
		{"B: completed and passed", types.ActionResult{OK: true, Diag: "v1;result=pass"}, "completed", passed},
		{"C: completed, read as failed", types.ActionResult{OK: true, Diag: "v1;result=fail;failed=software:29"}, "completed", completed},
		{"D: persistence mode alone", types.ActionResult{Error: "exit status 226", Diag: "v1;result=fail;failed=software:29"}, "failed", persistence},
		// The raw output can carry a GPU serial number; the outcome is still
		// a fixed text and never quotes it.
		{"D: raw output with a serial number", types.ActionResult{Error: "exit status 226", Output: `{"entity_groups":[{"entities":[{"serial_num":"KNTEST0000000042"}]}]}`, Diag: "v1;result=fail;failed=software:29"}, "failed", persistence},
		{"B: raw output with a serial number", types.ActionResult{OK: true, Output: `{"entity_groups":[{"entities":[{"serial_num":"KNTEST0000000042"}]}]}`, Diag: "v1;result=pass"}, "completed", passed},
		{"E: persistence mode code on another test", types.ActionResult{Error: "exit status 226", Diag: "v1;result=fail;failed=memory:29"}, "failed", "DCGM's memory test failed"},
		{"E: persistence mode in two tests", types.ActionResult{Error: "exit status 226", Diag: "v1;result=fail;failed=memory:29,software:29"}, "failed", "DCGM tests failed: memory and software"},
		{"E: persistence mode and another code", types.ActionResult{Error: "exit status 226", Diag: "v1;result=fail;failed=software:29+30"}, "failed", "DCGM's software test failed"},
		{"E: persistence mode and another test", types.ActionResult{Error: "exit status 226", Diag: "v1;result=fail;failed=memory,software:29"}, "failed", "DCGM tests failed: memory and software"},
		{"E: three tests", types.ActionResult{Error: "exit status 226", Diag: "v1;result=fail;failed=eud,memory,pcie"}, "failed", "DCGM tests failed: eud, memory and pcie"},
		{"E: more than three tests", types.ActionResult{Error: "exit status 226", Diag: "v1;result=fail;failed=eud,memory,pcie,software"}, "failed", "DCGM tests failed: eud, memory, pcie and 1 more"},
		{"E and F: a test outside the list", types.ActionResult{Error: "exit status 226", Diag: "v1;result=fail;failed=memory,private_name"}, "failed", "DCGM tests failed: memory and 1 more"},
		{"E and F: more and unnamed tests", types.ActionResult{Error: "exit status 226", Diag: "v1;result=fail;failed=eud,memory,pcie,private_name,software;unnamed=2"}, "failed", "DCGM tests failed: eud, memory, pcie and 4 more"},
		{"E and F: persistence mode beside an unnamed test", types.ActionResult{Error: "exit status 226", Diag: "v1;result=fail;failed=software:29;unnamed=1"}, "failed", "DCGM tests failed: software and 1 more"},
		{"F: one test outside the list", types.ActionResult{Error: "exit status 226", Diag: "v1;result=fail;failed=private_name:29+30"}, "failed", "a DCGM test failed"},
		{"F: one unnamed test", types.ActionResult{Error: "exit status 226", Diag: "v1;result=fail;unnamed=1"}, "failed", "a DCGM test failed"},
		{"F: several tests outside the list", types.ActionResult{Error: "exit status 226", Diag: "v1;result=fail;failed=private_name;unnamed=2"}, "failed", "3 DCGM tests failed"},
		{"G: failed, read as passed", types.ActionResult{Error: "exit status 226", Diag: "v1;result=pass"}, "failed", failed},
		// DCGM's JSON can say "not supported" of a skipped test; the failed
		// tests the agent read still pick the outcome.
		{"D: not supported in the JSON evidence", types.ActionResult{Error: "exit status 226", Diag: "v1;result=fail;failed=software:29",
			Output: `{"DCGM Diagnostic":{"test_categories":[{"tests":[{"name":"pcie","results":[{"status":"Skip","info":["This test is not supported"]}]},{"name":"software","results":[{"status":"Fail","warnings":[{"error_id":29,"warning":"an example warning"}]}]}]}]}}`}, "failed", persistence},
		{"G: not supported, no reading", types.ActionResult{Error: "exit status 226", Output: "This feature is not supported"}, "failed", unsupported},
		{"G: not supported, read as passed", types.ActionResult{Error: "exit status 226", Output: "This feature is not supported", Diag: "v1;result=pass"}, "failed", unsupported},
		{"H: no client", types.ActionResult{Error: "x", Refusal: types.RefusalNoDCGMClient, Diag: "v1;result=fail;failed=software:29"}, "failed", types.NoDCGMClientMessage},
	} {
		t.Run(tt.name, func(t *testing.T) {
			state, outcome, _, reading := diagnosticActionResultSummary(&tt.result, func() []int { return nil })
			if reading != "" {
				t.Fatalf("diag_reading = %q for a result that is not unread", reading)
			}
			if state != tt.state || outcome != tt.want {
				t.Fatalf("summary = %q %q, want %q %q", state, outcome, tt.state, tt.want)
			}
			if strings.Contains(outcome, "private_name") {
				t.Fatalf("outcome %q names a test outside the list", outcome)
			}
		})
	}
}

// TestDiagnosticResultSummarySaysWhyTheResultWasNotRead pins the outcome of
// a failed diagnostic whose result the agent could not read: P when a fresh
// report says persistence mode is off, otherwise U1 or U2 by the reason.
// dcgmi's prose is never searched then, and the state stays the exit
// status's.
func TestDiagnosticResultSummarySaysWhyTheResultWasNotRead(t *testing.T) {
	notSupported := "Error: This feature is not supported"
	for _, tt := range []struct {
		name      string
		result    types.ActionResult
		off       []int
		state     string
		want      string
		reading   string
		wantAsked bool
	}{
		{"U1: no json", types.ActionResult{Error: "exit status 226", Diag: "v1;result=unread;reason=no-json"}, nil, "failed", diagUnreadNoJSONOutcome, "no-json", true},
		{"U2: empty", types.ActionResult{Error: "exit status 226", Diag: "v1;result=unread;reason=empty"}, nil, "failed", diagUnreadOutcome, "empty", true},
		{"U2: unreadable", types.ActionResult{Error: "exit status 226", Diag: "v1;result=unread;reason=unreadable"}, nil, "failed", diagUnreadOutcome, "unreadable", true},
		{"U2: a reason outside the set", types.ActionResult{Error: "exit status 226", Diag: "v1;result=unread;reason=from-a-later-agent"}, nil, "failed", diagUnreadOutcome, "unreadable", true},
		{"U2: not supported in the output", types.ActionResult{Error: "exit status 226", Output: notSupported, Diag: "v1;result=unread;reason=empty"}, nil, "failed", diagUnreadOutcome, "empty", true},
		{"U1: not supported in the output", types.ActionResult{Error: "exit status 226", Output: notSupported, Diag: "v1;result=unread;reason=no-json"}, nil, "failed", diagUnreadNoJSONOutcome, "no-json", true},
		{"P: no json", types.ActionResult{Error: "exit status 226", Diag: "v1;result=unread;reason=no-json"}, []int{0, 1}, "failed", diagUnreadPersistenceOutcome([]int{0, 1}), diagReadingPersistenceOff, true},
		{"P: unreadable, not supported in the output", types.ActionResult{Error: "exit status 226", Output: notSupported, Diag: "v1;result=unread;reason=unreadable"}, []int{0, 1}, "failed", diagUnreadPersistenceOutcome([]int{0, 1}), diagReadingPersistenceOff, true},
		{"exit 0 and unread", types.ActionResult{OK: true, Diag: "v1;result=unread;reason=empty"}, []int{0}, "completed", "diagnostic ended without an error, but KubeNeuron has no passing reading of its result. This outcome does not say that any DCGM test passed. No KubeNeuron command shows the raw output; the agent writes it to its action journal on the node, /var/lib/kube-neuron/actions.jsonl, in the record with this health check's ID", "", false},
		{"no client, unread", types.ActionResult{Error: "x", Refusal: types.RefusalNoDCGMClient, Diag: "v1;result=unread;reason=no-json"}, []int{0}, "failed", types.NoDCGMClientMessage, "", false},
		{"a read failure does not ask", types.ActionResult{Error: "exit status 226", Diag: "v1;result=fail;failed=software:29"}, []int{0}, "failed", diagPersistenceOutcome, "", false},
		// An earlier agent sends no reading: the outcome is today's.
		{"earlier agent", types.ActionResult{Error: "exit status 226", Output: notSupported}, []int{0}, "failed", "diagnostic capability is unsupported by the reporting agent", "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			asked := false
			state, outcome, _, reading := diagnosticActionResultSummary(&tt.result, func() []int { asked = true; return tt.off })
			if state != tt.state || outcome != tt.want || reading != tt.reading || asked != tt.wantAsked {
				t.Fatalf("summary = %q %q %q asked=%v, want %q %q %q asked=%v", state, outcome, reading, asked, tt.state, tt.want, tt.reading, tt.wantAsked)
			}
			if strings.Contains(outcome, "from-a-later-agent") {
				t.Fatalf("outcome %q repeats the agent's reason", outcome)
			}
		})
	}
}

// TestUnreadPersistenceOutcomeNamesTheGPUs pins product's wording of P for
// one GPU and for several.
func TestUnreadPersistenceOutcomeNamesTheGPUs(t *testing.T) {
	const tail = ". KubeNeuron could not identify the failed test. DCGM's software test can fail a GPU with persistence mode off: " +
		"see docs/operations.md#gpu-persistence-mode-and-dcgms-software-test. This outcome does not say that the GPU is faulty"
	const head = "diagnostic failed and its result could not be read; the agent's latest report shows DCGM reading persistence mode off on "
	for _, tt := range []struct {
		gpus []int
		want string
	}{
		{[]int{0}, head + "GPU 0" + tail},
		{[]int{1, 3}, head + "GPUs 1, 3" + tail},
		{[]int{0, 2, 7}, head + "GPUs 0, 2, 7" + tail},
	} {
		if got := diagUnreadPersistenceOutcome(tt.gpus); got != tt.want {
			t.Fatalf("outcome for %v = %q, want %q", tt.gpus, got, tt.want)
		}
	}
}

// TestDiagnosticResultSummaryDigestIgnoresTheReading keeps the evidence
// digest what it was: the reading is not part of the agent's evidence.
func TestDiagnosticResultSummaryDigestIgnoresTheReading(t *testing.T) {
	_, _, without, _ := diagnosticActionResultSummary(&types.ActionResult{Error: "exit status 226", Output: "x"}, nil)
	_, _, with, _ := diagnosticActionResultSummary(&types.ActionResult{Error: "exit status 226", Output: "x", Diag: "v1;result=fail;failed=software:29"}, nil)
	if without != with {
		t.Fatalf("digest = %q with the reading, %q without", with, without)
	}
}

func TestAutonomyExpansionBakesEachBoundedBatch(t *testing.T) {
	mgr, st, now := newOperationManager(t)
	defer func() { _ = st.Close() }()
	ctx := context.Background()
	current := now
	mgr.now = func() time.Time { return current }
	mgr.listNodes = func(context.Context) ([]*types.Node, error) {
		return []*types.Node{
			{Name: "gpu-a", Labels: map[string]string{"pool": "a100"}},
			{Name: "gpu-b", Labels: map[string]string{"pool": "a100"}},
			{Name: "gpu-c", Labels: map[string]string{"pool": "a100"}},
		}, nil
	}
	mgr.buildSnapshot = func(_ context.Context, node string, request decision.Request) (decision.Snapshot, error) {
		snapshot := operationSnapshot(current, request)
		snapshot.Node.Name, snapshot.Node.UID = node, "uid-"+node
		snapshot.Report.Node, snapshot.Report.NodeUID = node, snapshot.Node.UID
		if request.TargetDeviceID == "" {
			snapshot.Report.Devices[0].ID = "GPU-" + node
		}
		return snapshot, nil
	}
	simulation, _, err := mgr.CreateSimulation(ctx, "alice", SimulationRequest{
		Node: "gpu-a", DeviceID: "GPU-a", Action: types.AcceleratorActionResetDevice,
		Scope: types.AcceleratorScopePhysicalDevice, Class: types.ClassECCDBE,
		Rationale: "qualify expansion", IdempotencyKey: "expansion-simulation",
	})
	if err != nil {
		t.Fatal(err)
	}
	plan, _, err := mgr.CreateAutonomyPlan(ctx, "author", AutonomyPlanRequest{
		Selector: map[string]string{"pool": "a100"}, PolicyRef: "ecc@sha256:policy", ProfileRef: "a100#1",
		AllowedActions: []types.AcceleratorAction{types.AcceleratorActionResetDevice},
		Evidence:       AutonomyEvidenceRequirements{MaxAge: 5 * time.Minute, RequiredSources: []string{"agent"}},
		Guardrails:     AutonomyGuardrails{MaxConcurrentNodes: 1, MaxActionsPerHour: 10, ErrorBudget: 0, NoActiveIncident: true},
		Rollout:        AutonomyRolloutPolicy{CanaryNodes: 1, BakeDuration: time.Minute, ExpansionSteps: []int{2, 3}},
		Approvals:      AutonomyApprovalRequirements{RequiredRoles: []string{"platform", "safety"}, DistinctSubjects: true},
		SimulationID:   simulation.ID, ExpiresAt: current.Add(time.Hour), IdempotencyKey: "expansion-plan",
	})
	if err != nil {
		t.Fatal(err)
	}
	plan, err = mgr.ApproveAutonomyPlan(ctx, "platform", plan.ID, "platform", plan.ResourceVersion)
	if err != nil {
		t.Fatal(err)
	}
	plan, err = mgr.ApproveAutonomyPlan(ctx, "safety", plan.ID, "safety", plan.ResourceVersion)
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.ReconcileAutonomy(ctx); err != nil { // canary -> baking
		t.Fatal(err)
	}
	current = current.Add(time.Minute)
	if err := mgr.ReconcileAutonomy(ctx); err != nil { // baking -> expanding
		t.Fatal(err)
	}
	if err := mgr.ReconcileAutonomy(ctx); err != nil { // one-node expansion -> baking
		t.Fatal(err)
	}
	current = current.Add(time.Minute)
	if err := mgr.ReconcileAutonomy(ctx); err != nil { // baking -> expanding
		t.Fatal(err)
	}
	if err := mgr.ReconcileAutonomy(ctx); err != nil { // second bounded batch -> baking
		t.Fatal(err)
	}
	current = current.Add(time.Minute)
	if err := mgr.ReconcileAutonomy(ctx); err != nil { // final bake -> enabled
		t.Fatal(err)
	}
	plan, err = mgr.GetAutonomyPlan(ctx, plan.ID)
	if err != nil || plan.State != AutonomyEnabled {
		t.Fatalf("expanded plan = %#v err=%v", plan, err)
	}
	rollout, err := mgr.GetAutonomyRollout(ctx, plan.ID)
	if err != nil || len(rollout.CanaryNodes) != 1 || len(rollout.ExpandedNodes) != 2 || len(rollout.Observations) != 3 {
		t.Fatalf("expanded rollout = %#v err=%v", rollout, err)
	}
	if rollout.Observations[0].Node != "gpu-a" || rollout.Observations[1].Node != "gpu-b" || rollout.Observations[2].Node != "gpu-c" {
		t.Fatalf("expansion order = %#v", rollout.Observations)
	}
}

func TestAutonomyPlanRejectsSimulationFromDifferentScope(t *testing.T) {
	mgr, st, now := newOperationManager(t)
	defer func() { _ = st.Close() }()
	ctx := context.Background()
	mgr.buildSnapshot = func(_ context.Context, node string, request decision.Request) (decision.Snapshot, error) {
		snapshot := operationSnapshot(now, request)
		snapshot.Node.Name, snapshot.Report.Node = node, node
		snapshot.Node.Labels["kubeneuron.io/tenant"] = "tenant-a"
		return snapshot, nil
	}
	simulation, _, err := mgr.CreateSimulation(ctx, "alice", SimulationRequest{
		Node: "gpu-a", DeviceID: "GPU-a", Action: types.AcceleratorActionResetDevice,
		Scope: types.AcceleratorScopePhysicalDevice, Class: types.ClassECCDBE,
		Rationale: "reset only", Tenant: "tenant-a", IdempotencyKey: "scope-simulation",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = mgr.CreateAutonomyPlan(ctx, "author", AutonomyPlanRequest{
		Selector: map[string]string{"pool": "a100"}, PolicyRef: "ecc@sha256:policy", ProfileRef: "a100#1",
		AllowedActions: []types.AcceleratorAction{types.AcceleratorActionRestartRuntime},
		Evidence:       AutonomyEvidenceRequirements{MaxAge: 5 * time.Minute, RequiredSources: []string{"agent"}},
		Guardrails:     AutonomyGuardrails{MaxConcurrentNodes: 1, MaxActionsPerHour: 1, ErrorBudget: 0, NoActiveIncident: true},
		Rollout:        AutonomyRolloutPolicy{CanaryNodes: 1, BakeDuration: time.Minute},
		Approvals:      AutonomyApprovalRequirements{RequiredRoles: []string{"platform", "safety"}, DistinctSubjects: true},
		SimulationID:   simulation.ID, Tenant: "tenant-a", ExpiresAt: now.Add(time.Hour), IdempotencyKey: "wrong-action-plan",
	})
	if err == nil || !strings.Contains(err.Error(), "does not match plan action") {
		t.Fatalf("different-action simulation error = %v", err)
	}
}

func TestAutonomyNamedMaintenanceWindowIsARequiredLiveGate(t *testing.T) {
	mgr, st, now := newOperationManager(t)
	defer func() { _ = st.Close() }()
	ctx := context.Background()
	plan := &GPUAutonomyPlan{
		ConfigDigest:   "sha256:live-config",
		AllowedActions: []types.AcceleratorAction{types.AcceleratorActionResetDevice},
		Guardrails:     AutonomyGuardrails{MaintenanceWindows: []string{"scheduled-maintenance"}},
		Approvals:      AutonomyApprovalRequirements{RequiredRoles: []string{"platform", "safety"}, DistinctSubjects: true},
		ApprovalRecords: []AutonomyApproval{
			{Actor: "platform-person", Role: "platform", ConfigDigest: "sha256:live-config", ApprovedAt: now},
			{Actor: "safety-person", Role: "safety", ConfigDigest: "sha256:live-config", ApprovedAt: now},
		},
	}
	if _, _, err := mgr.autonomyDecisionRequest(ctx, plan, "gpu-a", "GPU-a"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("missing maintenance resolver = %v, want unavailable", err)
	}
	fullyGranted := func(request decision.Request) bool {
		return request.MaintenanceRequired && request.AllowDuringMaintenance && request.ApprovalRequired &&
			request.ApprovalGranted && request.ElevatedAuthorizationGranted && request.DisruptionBudgetApproved
	}
	mgr.autonomyMaintenanceWindowActive = func(_ context.Context, node string, refs []string) (bool, error) {
		if node != "gpu-a" || len(refs) != 1 || refs[0] != "scheduled-maintenance" {
			t.Fatalf("maintenance resolver input = node %q refs %#v", node, refs)
		}
		return false, nil
	}
	request, active, err := mgr.autonomyDecisionRequest(ctx, plan, "gpu-a", "GPU-a")
	if err != nil || active || !fullyGranted(request) {
		t.Fatalf("closed named window request = %#v active=%v err=%v", request, active, err)
	}
	closed := operationSnapshot(now, request)
	closed.MaintenanceActive = active
	if got := decision.Evaluate(closed); got.Permitted() || len(got.ReasonCodes) != 1 || got.ReasonCodes[0] != decision.ReasonMaintenanceWindowClosed {
		t.Fatalf("closed named window decision = %#v, want MaintenanceWindowClosed", got)
	}

	mgr.autonomyMaintenanceWindowActive = func(context.Context, string, []string) (bool, error) { return true, nil }
	request, active, err = mgr.autonomyDecisionRequest(ctx, plan, "gpu-a", "GPU-a")
	if err != nil || !active || !fullyGranted(request) {
		t.Fatalf("open named window request = %#v active=%v err=%v", request, active, err)
	}
	open := operationSnapshot(now, request)
	open.MaintenanceActive = active
	if got := decision.Evaluate(open); !got.Permitted() {
		t.Fatalf("open named window decision = %#v, want eligible", got)
	}

	// The open window is necessary, never sufficient: the grants come from the
	// plan's current digest-bound approvals, so a plan missing one required
	// role must still be answered with ApprovalMissing.
	partial := *plan
	partial.ApprovalRecords = plan.ApprovalRecords[:1]
	request, active, err = mgr.autonomyDecisionRequest(ctx, &partial, "gpu-a", "GPU-a")
	if err != nil || !active || !request.MaintenanceRequired || request.ApprovalGranted ||
		request.ElevatedAuthorizationGranted || request.DisruptionBudgetApproved {
		t.Fatalf("partially approved request = %#v active=%v err=%v", request, active, err)
	}
	unapproved := operationSnapshot(now, request)
	unapproved.MaintenanceActive = active
	if got := decision.Evaluate(unapproved); got.Permitted() || len(got.ReasonCodes) != 1 || got.ReasonCodes[0] != decision.ReasonApprovalMissing {
		t.Fatalf("partially approved decision = %#v, want ApprovalMissing", got)
	}
}

func TestAutonomyNamedMaintenanceWindowAdmitsApprovedCanaryOnlyWhileOpen(t *testing.T) {
	mgr, st, now := newOperationManager(t)
	defer func() { _ = st.Close() }()
	ctx := context.Background()
	current := now
	mgr.now = func() time.Time { return current }
	mgr.listNodes = func(context.Context) ([]*types.Node, error) {
		return []*types.Node{{Name: "gpu-a", Labels: map[string]string{"pool": "a100"}}}, nil
	}
	windowOpen := false
	mgr.autonomyMaintenanceWindowActive = func(_ context.Context, node string, refs []string) (bool, error) {
		if node != "gpu-a" || len(refs) != 1 || refs[0] != "scheduled-maintenance" {
			t.Fatalf("maintenance resolver input = node %q refs %#v", node, refs)
		}
		return windowOpen, nil
	}
	simulation, _, err := mgr.CreateSimulation(ctx, "alice", SimulationRequest{
		Node: "gpu-a", DeviceID: "GPU-a", Action: types.AcceleratorActionResetDevice,
		Scope: types.AcceleratorScopePhysicalDevice, Class: types.ClassECCDBE,
		Rationale: "qualify window-bound autonomy", IdempotencyKey: "window-simulation",
	})
	if err != nil || !simulation.Decision.Permitted() {
		t.Fatalf("simulation = %#v err=%v", simulation, err)
	}
	plan, _, err := mgr.CreateAutonomyPlan(ctx, "author", AutonomyPlanRequest{
		Selector: map[string]string{"pool": "a100"}, PolicyRef: "ecc-reset@sha256:policy", ProfileRef: "nvidia-a100#1",
		AllowedActions: []types.AcceleratorAction{types.AcceleratorActionResetDevice},
		Evidence:       AutonomyEvidenceRequirements{MaxAge: 5 * time.Minute, RequiredSources: []string{"agent"}},
		Guardrails: AutonomyGuardrails{
			MaintenanceWindows: []string{"scheduled-maintenance"},
			MaxConcurrentNodes: 1, MaxActionsPerHour: 2, ErrorBudget: 0, NoActiveIncident: true,
		},
		Rollout:      AutonomyRolloutPolicy{CanaryNodes: 1, BakeDuration: time.Minute},
		Approvals:    AutonomyApprovalRequirements{RequiredRoles: []string{"platform", "safety"}, DistinctSubjects: true},
		SimulationID: simulation.ID, ExpiresAt: now.Add(time.Hour), IdempotencyKey: "window-plan",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.ApproveAutonomyPlan(ctx, "platform-person", plan.ID, "platform", plan.ResourceVersion); err != nil {
		t.Fatalf("platform approval: %v", err)
	}
	plan, err = mgr.GetAutonomyPlan(ctx, plan.ID)
	if err != nil {
		t.Fatal(err)
	}
	plan, err = mgr.ApproveAutonomyPlan(ctx, "safety-person", plan.ID, "safety", plan.ResourceVersion)
	if err != nil || plan.State != AutonomyCanary {
		t.Fatalf("approved plan = %#v err=%v", plan, err)
	}

	// Approvals alone do not open the envelope: with every referenced window
	// closed the canary is recorded as blocked and the plan pauses.
	if err := mgr.ReconcileAutonomy(ctx); err != nil {
		t.Fatal(err)
	}
	plan, err = mgr.GetAutonomyPlan(ctx, plan.ID)
	if err != nil || plan.State != AutonomyPaused {
		t.Fatalf("closed-window reconciliation = %#v err=%v", plan, err)
	}
	rollout, err := mgr.GetAutonomyRollout(ctx, plan.ID)
	if err != nil || len(rollout.Observations) != 1 {
		t.Fatalf("closed-window rollout = %#v err=%v", rollout, err)
	}
	blocked := rollout.Observations[0].Decision
	if blocked.Permitted() || len(blocked.ReasonCodes) != 1 || blocked.ReasonCodes[0] != decision.ReasonMaintenanceWindowClosed {
		t.Fatalf("closed-window observation = %#v, want MaintenanceWindowClosed", blocked)
	}

	// The same approved plan is admitted once a referenced window is open for
	// the node, and the simulation-only canary proceeds through its bake.
	plan, err = mgr.ResumeAutonomyPlan(ctx, "operator", plan.ID, "window is scheduled", plan.ResourceVersion)
	if err != nil || plan.State != AutonomyCanary {
		t.Fatalf("resumed plan = %#v err=%v", plan, err)
	}
	windowOpen = true
	if err := mgr.ReconcileAutonomy(ctx); err != nil {
		t.Fatal(err)
	}
	plan, err = mgr.GetAutonomyPlan(ctx, plan.ID)
	if err != nil || plan.State != AutonomyBaking {
		t.Fatalf("open-window reconciliation = %#v err=%v", plan, err)
	}
	rollout, err = mgr.GetAutonomyRollout(ctx, plan.ID)
	if err != nil || len(rollout.Observations) != 2 {
		t.Fatalf("open-window rollout = %#v err=%v", rollout, err)
	}
	admitted := rollout.Observations[1]
	if !admitted.Decision.Permitted() || admitted.EffectState != "simulation-only" {
		t.Fatalf("open-window observation = %#v, want permitted simulation-only canary", admitted)
	}
	current = current.Add(time.Minute)
	if err := mgr.ReconcileAutonomy(ctx); err != nil {
		t.Fatal(err)
	}
	plan, err = mgr.GetAutonomyPlan(ctx, plan.ID)
	if err != nil || plan.State != AutonomyEnabled {
		t.Fatalf("post-bake plan = %#v err=%v", plan, err)
	}
}

func TestOperationalRequestsRejectNodeOutsideDeclaredTenantScope(t *testing.T) {
	mgr, st, _ := newOperationManager(t)
	defer func() { _ = st.Close() }()
	_, _, err := mgr.CreateSimulation(context.Background(), "alice", SimulationRequest{
		Node: "gpu-a", DeviceID: "GPU-a", Action: types.AcceleratorActionResetDevice,
		Scope: types.AcceleratorScopePhysicalDevice, Class: types.ClassECCDBE,
		Rationale: "tenant fence", Tenant: "tenant-a", IdempotencyKey: "tenant-fence",
	})
	if err == nil || !strings.Contains(err.Error(), "outside requested tenant/cluster scope") {
		t.Fatalf("cross-tenant simulation error = %v", err)
	}
}

func TestPreviewRetryKeyIsNotConsumedByIncompleteInventory(t *testing.T) {
	mgr, st, now := newOperationManager(t)
	defer func() { _ = st.Close() }()
	ctx := context.Background()
	content := []byte(`
apiVersion: kubeneuron.io/v1alpha1
kind: CandidateConfiguration
accelerator_profiles:
  - name: nvidia-a100
    node_selector: {pool: a100}
    vendor: nvidia
    profile_digest: sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
    driver_version: "550.54.15"
    runtime_version: dcgm-3.3.5
    profile_uid: profile-uid
    profile_generation: 1
    max_report_age: 5m
    allowed_actions:
      - action: reset-device
        scopes: [physical-device]
        require_verified_unpartitioned_topology: true
`)
	candidate, _, err := mgr.CreateCandidate(ctx, "alice", CandidateUpload{Content: content, IdempotencyKey: "preview-candidate"})
	if err != nil {
		t.Fatal(err)
	}
	ready := false
	mgr.buildSnapshot = func(_ context.Context, node string, request decision.Request) (decision.Snapshot, error) {
		snapshot := operationSnapshot(now, request)
		snapshot.Node.Name, snapshot.Report.Node = node, node
		if !ready {
			snapshot.Report.ObservedAt = now.Add(-time.Hour)
		}
		return snapshot, nil
	}
	stale := "inventory snapshot is incomplete or stale: node gpu-a has no current evidence, so the preview cannot say what the candidate changes on it. " +
		"Readiness of the node says: Unknown: EvidenceStale — the last accelerator report from this node's agent is from " + now.Add(-time.Hour).UTC().Format(time.RFC3339) +
		", older than 5 minutes. The agent still reports in, but has sent no newer accelerator report. Check the agent log on this node"
	if _, _, err := mgr.CreatePreview(ctx, "alice", candidate.ID, "retry-after-evidence"); !errors.Is(err, ErrIncompleteInventory) || !owntext.Is(err) || err.Error() != stale {
		t.Fatalf("incomplete preview error = %v, want %s", err, stale)
	}
	ready = true
	preview, replayed, err := mgr.CreatePreview(ctx, "alice", candidate.ID, "retry-after-evidence")
	if err != nil || replayed || preview.ID == "" {
		t.Fatalf("recovered preview = %#v replayed=%v err=%v", preview, replayed, err)
	}
}

// newPreviewCandidate uploads a candidate that matches the operationSnapshot
// profile so CreatePreview reaches inventory capture. The returned builder log
// records every node CreatePreview asked BuildSnapshot about.
func newPreviewCandidate(t *testing.T, mgr *Manager, now time.Time) (*CandidateConfiguration, *[]string) {
	t.Helper()
	content := []byte(`
apiVersion: kubeneuron.io/v1alpha1
kind: CandidateConfiguration
accelerator_profiles:
  - name: nvidia-a100
    node_selector: {pool: a100}
    vendor: nvidia
    profile_digest: sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
    driver_version: "550.54.15"
    runtime_version: dcgm-3.3.5
    profile_uid: profile-uid
    profile_generation: 1
    max_report_age: 5m
    allowed_actions:
      - action: reset-device
        scopes: [physical-device]
        require_verified_unpartitioned_topology: true
`)
	candidate, _, err := mgr.CreateCandidate(context.Background(), "alice", CandidateUpload{Content: content, IdempotencyKey: "preview-candidate"})
	if err != nil {
		t.Fatal(err)
	}
	built := &[]string{}
	mgr.buildSnapshot = func(_ context.Context, node string, request decision.Request) (decision.Snapshot, error) {
		*built = append(*built, node)
		snapshot := operationSnapshot(now, request)
		snapshot.Node.Name, snapshot.Node.UID = node, "uid-"+node
		snapshot.Report.Node, snapshot.Report.NodeUID = node, snapshot.Node.UID
		return snapshot, nil
	}
	return candidate, built
}

func TestCreatePreviewRejectsIncompleteInventoryBeforeCaptureOrReservation(t *testing.T) {
	// Each inventory places the defect where the sort comparator would have
	// dereferenced it before validation: last, first, and between valid nodes.
	for name, nodes := range map[string][]*types.Node{
		"nil last":   {{Name: "gpu-a"}, nil},
		"nil first":  {nil, {Name: "gpu-b"}, {Name: "gpu-a"}},
		"blank name": {{Name: "gpu-b"}, {Name: "  "}, {Name: "gpu-a"}},
		"empty name": {{Name: "gpu-b"}, {Name: ""}, {Name: "gpu-a"}},
		"only nil":   {nil},
	} {
		t.Run(name, func(t *testing.T) {
			mgr, st, now := newOperationManager(t)
			defer func() { _ = st.Close() }()
			ctx := context.Background()
			candidate, built := newPreviewCandidate(t, mgr, now)
			mgr.listNodes = func(context.Context) ([]*types.Node, error) { return nodes, nil }

			preview, replayed, err := mgr.CreatePreview(ctx, "alice", candidate.ID, "incomplete-inventory")
			if !errors.Is(err, ErrIncompleteInventory) || preview != nil || replayed {
				t.Fatalf("incomplete inventory = (%#v, %v, %v), want ErrIncompleteInventory and no preview", preview, replayed, err)
			}
			if len(*built) != 0 {
				t.Fatalf("built snapshots for %v before rejecting the inventory; an incomplete inventory must not be evaluated at all", *built)
			}
			if _, lookupErr := st.GetOperationalIdempotency(ctx, types.ResourcePolicyImpactPreview, "alice", scopedIdempotencyKey("preview", "incomplete-inventory")); !errors.Is(lookupErr, store.ErrNotFound) {
				t.Fatalf("idempotency lookup after rejection = %v, want ErrNotFound: the retry key must not be reserved", lookupErr)
			}
			previews, err := mgr.ListPreviews(ctx, OperationalListOptions{})
			if err != nil || len(previews) != 0 {
				t.Fatalf("durable previews after rejection = (%v, %v), want none", previews, err)
			}

			// The same key remains usable once the inventory is complete.
			mgr.listNodes = func(context.Context) ([]*types.Node, error) {
				return []*types.Node{{Name: "gpu-a", Labels: map[string]string{"pool": "a100"}}}, nil
			}
			preview, replayed, err = mgr.CreatePreview(ctx, "alice", candidate.ID, "incomplete-inventory")
			if err != nil || replayed || preview == nil || preview.ID == "" {
				t.Fatalf("recovered preview = (%#v, %v, %v)", preview, replayed, err)
			}
		})
	}
}

func TestCreatePreviewDoesNotReorderListerInventory(t *testing.T) {
	mgr, st, now := newOperationManager(t)
	defer func() { _ = st.Close() }()
	ctx := context.Background()
	candidate, built := newPreviewCandidate(t, mgr, now)
	nodes := []*types.Node{
		{Name: "gpu-c", Labels: map[string]string{"pool": "a100"}},
		{Name: "gpu-a", Labels: map[string]string{"pool": "a100"}},
		{Name: "gpu-b", Labels: map[string]string{"pool": "a100"}},
	}
	mgr.listNodes = func(context.Context) ([]*types.Node, error) { return nodes, nil }

	preview, replayed, err := mgr.CreatePreview(ctx, "alice", candidate.ID, "ordered-inventory")
	if err != nil || replayed || preview == nil {
		t.Fatalf("preview = (%#v, %v, %v)", preview, replayed, err)
	}
	if got := strings.Join(*built, ","); got != "gpu-a,gpu-b,gpu-c" {
		t.Fatalf("preview captured nodes in order %q, want stable name order gpu-a,gpu-b,gpu-c", got)
	}
	if nodes[0].Name != "gpu-c" || nodes[1].Name != "gpu-a" || nodes[2].Name != "gpu-b" {
		t.Fatalf("lister inventory was reordered in place: %v %v %v", nodes[0].Name, nodes[1].Name, nodes[2].Name)
	}
	total := len(preview.NewlyEligible) + len(preview.NewlyBlocked) + len(preview.ChangedObservedOnly) + len(preview.Unchanged)
	if total != 3 {
		t.Fatalf("preview covered %d nodes, want all 3: %#v", total, preview)
	}
}

func TestHealthCheckDefaultDeadlineAndCapacityRejectionRemainRetryable(t *testing.T) {
	mgr, st, now := newOperationManager(t)
	defer func() { _ = st.Close() }()
	ctx := context.Background()
	current := now
	mgr.now = func() time.Time { return current }
	first, replayed, err := mgr.CreateHealthCheck(ctx, "alice", HealthCheckRequest{
		Node: "gpu-a", Profile: HealthCheckQuick, Reason: "first", IdempotencyKey: "same-default-deadline",
	})
	if err != nil || replayed || first.State != "queued" {
		t.Fatalf("first health check = %#v replayed=%v err=%v", first, replayed, err)
	}
	current = current.Add(time.Minute)
	again, replayed, err := mgr.CreateHealthCheck(ctx, "alice", HealthCheckRequest{
		Node: "gpu-a", Profile: HealthCheckQuick, Reason: "first", IdempotencyKey: "same-default-deadline",
	})
	if err != nil || !replayed || again.ID != first.ID || !again.Deadline.Equal(first.Deadline) {
		t.Fatalf("default-deadline replay = %#v replayed=%v err=%v", again, replayed, err)
	}
	if _, _, err := mgr.CreateHealthCheck(ctx, "alice", HealthCheckRequest{
		Node: "gpu-a", Profile: HealthCheckQuick, Reason: "second", IdempotencyKey: "capacity-retry",
	}); err == nil || !strings.Contains(err.Error(), "concurrency limit") {
		t.Fatalf("capacity rejection = %v", err)
	}
	resource, err := st.GetOperationalResource(ctx, types.ResourceHealthCheckRun, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.CancelHealthCheck(ctx, "alice", first.ID, resource.Version); err != nil {
		t.Fatal(err)
	}
	second, replayed, err := mgr.CreateHealthCheck(ctx, "alice", HealthCheckRequest{
		Node: "gpu-a", Profile: HealthCheckQuick, Reason: "second", IdempotencyKey: "capacity-retry",
	})
	if err != nil || replayed || second.State != "queued" {
		t.Fatalf("capacity retry = %#v replayed=%v err=%v", second, replayed, err)
	}
}

func TestAutonomyDefaultExpiryRetryAndEffectDispatchClaim(t *testing.T) {
	mgr, st, now := newOperationManager(t)
	defer func() { _ = st.Close() }()
	ctx := context.Background()
	current := now
	mgr.now = func() time.Time { return current }
	planRequest := AutonomyPlanRequest{
		Selector: map[string]string{"pool": "a100"}, PolicyRef: "ecc@sha256:policy", ProfileRef: "a100#1",
		AllowedActions: []types.AcceleratorAction{types.AcceleratorActionResetDevice},
		Evidence:       AutonomyEvidenceRequirements{MaxAge: 5 * time.Minute, RequiredSources: []string{"agent"}},
		Guardrails:     AutonomyGuardrails{MaxConcurrentNodes: 1, MaxActionsPerHour: 2, ErrorBudget: 0, NoActiveIncident: true},
		Rollout:        AutonomyRolloutPolicy{CanaryNodes: 1, BakeDuration: time.Minute},
		Approvals:      AutonomyApprovalRequirements{RequiredRoles: []string{"platform", "safety"}, DistinctSubjects: true},
		IdempotencyKey: "default-expiry-plan",
	}
	plan, replayed, err := mgr.CreateAutonomyPlan(ctx, "author", planRequest)
	if err != nil || replayed || !plan.ExpiresAt.Equal(now.Add(defaultAutonomyPlanTTL)) {
		t.Fatalf("default-expiry plan = %#v replayed=%v err=%v", plan, replayed, err)
	}
	current = current.Add(time.Minute)
	again, replayed, err := mgr.CreateAutonomyPlan(ctx, "author", planRequest)
	if err != nil || !replayed || again.ID != plan.ID || !again.ExpiresAt.Equal(plan.ExpiresAt) {
		t.Fatalf("default-expiry replay = %#v replayed=%v err=%v", again, replayed, err)
	}

	// Build a fully approved plan and exercise the effect hand-off directly:
	// a second reconciler must observe the persisted dispatch claim rather than
	// invoking the external executor with the same effect ID.
	simulation, _, err := mgr.CreateSimulation(ctx, "alice", SimulationRequest{
		Node: "gpu-a", DeviceID: "GPU-a", Action: types.AcceleratorActionResetDevice,
		Scope: types.AcceleratorScopePhysicalDevice, Class: types.ClassECCDBE,
		Rationale: "qualify one dispatch", IdempotencyKey: "dispatch-simulation",
	})
	if err != nil {
		t.Fatal(err)
	}
	active, _, err := mgr.CreateAutonomyPlan(ctx, "author", AutonomyPlanRequest{
		Selector: map[string]string{"pool": "a100"}, PolicyRef: "ecc@sha256:policy", ProfileRef: "a100#1",
		AllowedActions: []types.AcceleratorAction{types.AcceleratorActionResetDevice},
		Evidence:       AutonomyEvidenceRequirements{MaxAge: 5 * time.Minute, RequiredSources: []string{"agent"}},
		Guardrails:     AutonomyGuardrails{MaxConcurrentNodes: 1, MaxActionsPerHour: 2, ErrorBudget: 0, NoActiveIncident: true},
		Rollout:        AutonomyRolloutPolicy{CanaryNodes: 1, BakeDuration: time.Minute},
		Approvals:      AutonomyApprovalRequirements{RequiredRoles: []string{"platform", "safety"}, DistinctSubjects: true},
		SimulationID:   simulation.ID, ExpiresAt: current.Add(time.Hour), IdempotencyKey: "dispatch-plan",
	})
	if err != nil {
		t.Fatal(err)
	}
	active, err = mgr.ApproveAutonomyPlan(ctx, "platform", active.ID, "platform", active.ResourceVersion)
	if err != nil {
		t.Fatal(err)
	}
	active, err = mgr.ApproveAutonomyPlan(ctx, "safety", active.ID, "safety", active.ResourceVersion)
	if err != nil {
		t.Fatal(err)
	}
	rollout, err := mgr.GetAutonomyRollout(ctx, active.ID)
	if err != nil {
		t.Fatal(err)
	}
	captured, err := mgr.captureDecision(ctx, mgr.resources, "system", operationSnapshot(current, decision.Request{
		Class: decision.ActionAutonomous, AcceleratorAction: types.AcceleratorActionResetDevice,
		Scope: types.AcceleratorScopePhysicalDevice, TargetDeviceID: "GPU-a", ApprovalRequired: true, ApprovalGranted: true,
	}), "dispatch-capture")
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	calls := 0
	mgr.autonomyExecute = func(context.Context, AutonomyEffectRequest) (AutonomyEffectResult, error) {
		calls++
		close(started)
		<-release
		return AutonomyEffectResult{State: "accepted"}, nil
	}
	firstResult := make(chan error, 1)
	go func() {
		_, callErr := mgr.executeAutonomyEffect(ctx, active, rollout, captured)
		firstResult <- callErr
	}()
	<-started
	if _, err := mgr.executeAutonomyEffect(ctx, active, rollout, captured); err == nil || !regexp.MustCompile(`uncertain since \d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z$`).MatchString(err.Error()) {
		t.Fatalf("second dispatch error = %v, want persisted uncertain claim since a time in UTC to the second", err)
	}
	close(release)
	if err := <-firstResult; err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("executor calls = %d, want one", calls)
	}
}

// Where the operator reports a permission missing for node-level actions, a
// Quick or Extended health check is blocked at once with the permission text,
// whether the report the agent sent before is fresh or stale, and nothing is
// queued; a Passive check still completes. Without a denial the same Quick is
// queued.
func TestHealthChecksAreBlockedAtOnceWhenNodeLevelActionsAreDenied(t *testing.T) {
	mgr, st, now := newOperationManager(t)
	defer func() { _ = st.Close() }()
	denial, age := "", time.Minute
	mgr.buildSnapshot = func(_ context.Context, _ string, request decision.Request) (decision.Snapshot, error) {
		s := operationSnapshot(now, request)
		s.Report.ObservedAt = now.Add(-age)
		s.NodeLevelDenial, s.HostToolingDisabled = denial, denial != ""
		s.MaintenanceActive = request.MaintenanceRequired
		return s, nil
	}
	for _, denial = range []string{"OperatorPermissionRequired", "InstallationOptInRequired"} {
		permission := inventory.DiagnosticMessage(denial)
		for _, age = range []time.Duration{time.Minute, time.Hour} {
			for _, profile := range []HealthCheckProfile{HealthCheckQuick, HealthCheckExtended, HealthCheckPassive} {
				req := HealthCheckRequest{
					Node: "gpu-a", Profile: profile, Reason: "verify", IdempotencyKey: denial + age.String() + string(profile),
					ElevatedAuthorizationGranted: true, DisruptionBudgetApproved: true,
				}
				run, _, err := mgr.CreateHealthCheck(t.Context(), "alice", req)
				if err != nil {
					t.Fatal(err)
				}
				if run.ActionID != "" {
					t.Fatalf("%s, %s, %s: queued %s", denial, age, profile, run.ActionID)
				}
				if profile == HealthCheckPassive {
					if run.State != "completed" {
						t.Fatalf("%s, %s: passive %s", denial, age, run.State)
					}
					continue
				}
				if permission == "" || run.State != "blocked" || run.Outcome != "Blocked: RuntimeNotReady — "+permission {
					t.Fatalf("%s, %s, %s: %s %q", denial, age, profile, run.State, run.Outcome)
				}
			}
		}
	}
	denial, age = "", time.Minute
	run, _, err := mgr.CreateHealthCheck(t.Context(), "alice", HealthCheckRequest{Node: "gpu-a", Profile: HealthCheckQuick, Reason: "verify", IdempotencyKey: "no-denial"})
	if err != nil || run.State != "queued" || run.ActionID == "" {
		t.Fatalf("without a denial: %+v, %v", run, err)
	}
}

// A Passive check is judged as observing the node: whatever the node's
// state, also where the node's agent never reported or stopped reporting, it
// completes with the evidence digest and deadline of the report it
// read, and its run carries the decision readiness gives for that node rather
// than the Blocked a Quick check gets.
func TestPassiveHealthCheckCarriesTheReadinessDecision(t *testing.T) {
	mgr, st, now := newOperationManager(t)
	defer func() { _ = st.Close() }()
	var shape func(*decision.Snapshot)
	mgr.buildSnapshot = func(_ context.Context, _ string, request decision.Request) (decision.Snapshot, error) {
		s := operationSnapshot(now, request)
		s.MaintenanceActive = request.MaintenanceRequired
		shape(&s)
		return s, nil
	}
	cases := []struct {
		name  string
		stop  decision.ReasonCode
		shape func(*decision.Snapshot)
	}{
		{"denied", "", func(s *decision.Snapshot) {
			s.NodeLevelDenial, s.HostToolingDisabled = "OperatorPermissionRequired", true
		}},
		{"no DCGM client", "", func(s *decision.Snapshot) {
			s.Report.Readiness, s.Report.RuntimeVersion = types.AcceleratorReadinessDegraded, ""
			s.Report.ReadinessReasons = []string{types.ReasonDCGMNotAvailable, types.ReasonRuntimeNotAttested, types.ReasonDCGMAttestationUnavailable}
		}},
		{"stale", "", func(s *decision.Snapshot) { s.Report.ObservedAt = now.Add(-time.Hour) }},
		// The controller reads the incidents of the node for every request
		// but one that observes it.
		{"open incident", "", func(s *decision.Snapshot) { s.IncidentConflict = s.Request.Class != decision.ActionObserve }},
		{"paused", decision.HealthCheckPaused, func(s *decision.Snapshot) { s.GlobalPaused = true }},
		{"dry run", decision.HealthCheckDryRun, func(*decision.Snapshot) {}},
		{"node paused", decision.HealthCheckNodePaused, func(s *decision.Snapshot) { s.ChangeFreeze = true }},
		{"agent never reported", "", func(s *decision.Snapshot) { s.Node.AgentLastSeen = time.Time{} }},
		{"agent stopped reporting", "", func(s *decision.Snapshot) { s.Node.AgentLastSeen = now.Add(-time.Hour) }},
		{"agent last report ahead of the clock", "", func(s *decision.Snapshot) { s.Node.AgentLastSeen = now.Add(time.Hour) }},
	}
	// The explanation of a Quick check on a node whose agent does not report
	// says a Passive check still completes; these rows hold it to that.
	agentOutcomes := map[string]string{
		"agent never reported": "Unknown: NoHealthyAgent — No agent has reported from node gpu-a, so a Quick or Extended health check cannot run there. " +
			"A Passive check still completes: it records what KubeNeuron already knows about the node. " +
			"To see when the node's agent last reported: kubeneuronctl nodes, column AGENT LAST SEEN",
		"agent stopped reporting": "Unknown: NoHealthyAgent — The agent on node gpu-a has not reported since " + now.Add(-time.Hour).UTC().Format(time.RFC3339) +
			", so a Quick or Extended health check cannot run there. " +
			"A Passive check still completes: it records what KubeNeuron already knows about the node. " +
			"To see whether the agent reports again: kubeneuronctl nodes, column AGENT LAST SEEN",
		// A last report later than the controller's clock names no time.
		"agent last report ahead of the clock": "Unknown: NoHealthyAgent",
	}
	for _, tc := range cases {
		shape = tc.shape
		mgr.healthCheckStopReason = func(context.Context, string) decision.ReasonCode { return tc.stop }
		quick, _, err := mgr.CreateHealthCheck(t.Context(), "alice", HealthCheckRequest{Node: "gpu-a", Profile: HealthCheckQuick, Reason: "verify", IdempotencyKey: tc.name + "quick"})
		if err != nil {
			t.Fatal(err)
		}
		if quick.State != "blocked" || quick.ActionID != "" {
			t.Fatalf("%s: quick %s %s", tc.name, quick.State, quick.ActionID)
		}
		if want, ok := agentOutcomes[tc.name]; ok && quick.Outcome != want {
			t.Fatalf("%s: quick outcome = %q\nwant %q", tc.name, quick.Outcome, want)
		}
		run, _, err := mgr.CreateHealthCheck(t.Context(), "alice", HealthCheckRequest{Node: "gpu-a", DeviceID: "GPU-a", Profile: HealthCheckPassive, Reason: "verify", IdempotencyKey: tc.name + "passive"})
		if err != nil {
			t.Fatal(err)
		}
		readiness, err := mgr.NodeReadiness(t.Context(), "gpu-a")
		if err != nil {
			t.Fatal(err)
		}
		if run.State != "completed" || run.ActionID != "" || run.EvidenceDigest == "" || !run.Deadline.After(now) {
			t.Fatalf("%s: passive %+v", tc.name, run)
		}
		got, want := run.Decision, readiness.Decision
		if got.State != want.State || !reflect.DeepEqual(got.ReasonCodes, want.ReasonCodes) || got.HumanSummary != want.HumanSummary ||
			!reflect.DeepEqual(got.RequiredActions, want.RequiredActions) {
			t.Fatalf("%s: passive %s %v, readiness %s %v", tc.name, got.HumanSummary, got.RequiredActions, want.HumanSummary, want.RequiredActions)
		}
	}
}

func TestStoppedHealthChecksPersistWithoutAction(t *testing.T) {
	mgr, st, _ := newOperationManager(t)
	defer func() { _ = st.Close() }()
	for _, mode := range []decision.ReasonCode{decision.HealthCheckDryRun, decision.HealthCheckPaused, decision.HealthCheckNodePaused} {
		for _, profile := range []HealthCheckProfile{HealthCheckQuick, HealthCheckExtended, HealthCheckPassive} {
			mgr.healthCheckStopReason = func(context.Context, string) decision.ReasonCode { return mode }
			req := HealthCheckRequest{Node: "gpu-a", Profile: profile, Reason: "verify", IdempotencyKey: string(mode) + string(profile)}
			run, _, err := mgr.CreateHealthCheck(t.Context(), "alice", req)
			if err != nil {
				t.Fatal(err)
			}
			if run.ActionID != "" {
				t.Fatalf("queued %s", run.ActionID)
			}
			if profile == HealthCheckPassive {
				if run.State != "completed" {
					t.Fatal(run.State)
				}
				continue
			}
			if run.State != "blocked" || len(run.Decision.ReasonCodes) != 1 || run.Decision.ReasonCodes[0] != mode || !strings.Contains(run.Outcome, decision.HealthCheckExplanation(mode, "gpu-a")) {
				t.Fatalf("run: %+v", run)
			}
			mgr.healthCheckStopReason = nil
			replay, reused, err := mgr.CreateHealthCheck(t.Context(), "alice", req)
			if err != nil || !reused || replay.ID != run.ID || replay.Outcome != run.Outcome {
				t.Fatalf("retry: %+v, %v", replay, err)
			}
		}
	}
}

func TestHealthCheckAndSimulationTakeTheirScopeFromTheNodeWhenLeftOut(t *testing.T) {
	mgr, st, now := newOperationManager(t)
	defer func() { _ = st.Close() }()
	ctx := context.Background()
	mgr.buildSnapshot = func(_ context.Context, node string, request decision.Request) (decision.Snapshot, error) {
		snapshot := operationSnapshot(now, request)
		snapshot.Node.Name, snapshot.Report.Node = node, node
		snapshot.Node.Labels["kubeneuron.io/tenant"] = "tenant-a"
		snapshot.Node.Labels["kubeneuron.io/cluster"] = "east"
		return snapshot, nil
	}
	healthRequest := HealthCheckRequest{Node: "gpu-a", Profile: HealthCheckPassive, Reason: "check", IdempotencyKey: "scope-health"}
	run, _, err := mgr.CreateHealthCheck(ctx, "alice", healthRequest)
	if err != nil || run.Tenant != "tenant-a" || run.Cluster != "east" {
		t.Fatalf("health check = %#v err=%v, want the node's tenant and cluster", run, err)
	}
	if replay, replayed, err := mgr.CreateHealthCheck(ctx, "alice", healthRequest); err != nil || !replayed || replay.ID != run.ID {
		t.Fatalf("health check retry = %#v replayed=%v err=%v", replay, replayed, err)
	}
	runs, err := mgr.ListHealthChecks(ctx, OperationalListOptions{Tenant: "tenant-a", Cluster: "east", IncludeExpired: true})
	if err != nil || len(runs) != 1 {
		t.Fatalf("health checks of tenant-a/east = %d err=%v, want 1", len(runs), err)
	}
	simulationRequest := SimulationRequest{
		Node: "gpu-a", DeviceID: "GPU-a", Action: types.AcceleratorActionResetDevice,
		Scope: types.AcceleratorScopePhysicalDevice, Class: types.ClassECCDBE,
		Rationale: "reset only", Cluster: "east", IdempotencyKey: "scope-simulation",
	}
	simulation, _, err := mgr.CreateSimulation(ctx, "alice", simulationRequest)
	if err != nil || simulation.Tenant != "tenant-a" || simulation.Cluster != "east" {
		t.Fatalf("simulation = %#v err=%v, want the node's tenant and cluster", simulation, err)
	}
	if replay, replayed, err := mgr.CreateSimulation(ctx, "alice", simulationRequest); err != nil || !replayed || replay.ID != simulation.ID {
		t.Fatalf("simulation retry = %#v replayed=%v err=%v", replay, replayed, err)
	}
	simulations, err := mgr.ListSimulations(ctx, OperationalListOptions{Tenant: "tenant-a", IncludeExpired: true})
	if err != nil || len(simulations) != 1 {
		t.Fatalf("simulations of tenant-a = %d err=%v, want 1", len(simulations), err)
	}
}
