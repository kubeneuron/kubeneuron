// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/internal/operations"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// diagnosticHealthChecks are the health checks that send a diagnostic
// request with no accelerator action.
var diagnosticHealthChecks = []operations.HealthCheckProfile{operations.HealthCheckQuick, operations.HealthCheckExtended}

// diagnosticWithAction stands for a diagnostic request with an accelerator
// action, which a Quick or Extended health check is not.
const diagnosticWithAction decision.ActionClass = "diagnostic with an accelerator action"

func classRequest(class decision.ActionClass) decision.Request {
	if class == diagnosticWithAction {
		return decision.Request{Class: decision.ActionDiagnostic, AcceleratorAction: types.AcceleratorActionCollectDiagnostics}
	}
	return decision.Request{Class: class}
}

// sameDecision fails t unless got is the decision want is, apart from the
// time each was made.
func sameDecision(t *testing.T, label string, got, want decision.Result) {
	t.Helper()
	if got.State != want.State || !slices.Equal(got.ReasonCodes, want.ReasonCodes) ||
		!slices.Equal(got.RequiredActions, want.RequiredActions) || !slices.Equal(got.AllowedActions, want.AllowedActions) ||
		got.Explanation != want.Explanation || got.HumanSummary != want.HumanSummary || got.Permitted() != want.Permitted() {
		t.Fatalf("%s = %s %v %v %v permitted %v %q\nwant %s %v %v %v permitted %v %q", label,
			got.State, got.ReasonCodes, got.RequiredActions, got.AllowedActions, got.Permitted(), got.HumanSummary,
			want.State, want.ReasonCodes, want.RequiredActions, want.AllowedActions, want.Permitted(), want.HumanSummary)
	}
}

// nodeSigns is the platform of a health check node that also reads the
// accelerator resources the Kubernetes Node advertises.
type nodeSigns struct {
	*labelledNodes
	signs []string
	found bool
}

func (p *nodeSigns) NodeAcceleratorSigns(context.Context, string) ([]string, bool, error) {
	return p.signs, p.found, nil
}

// noReportNode is gpu-a of a health check node with no accelerator report,
// whose agent last reported at lastSeen with gpus registered, and whose
// Kubernetes Node advertises signs (found false: the Node was not read).
func noReportNode(t *testing.T, now, lastSeen time.Time, gpus []types.GPUInfo, labels map[string]string, signs []string, found bool) healthCheckNode {
	t.Helper()
	f := newHealthCheckNode(t, now, false)
	f.platform.set("gpu-a", labels)
	f.c.platform = &nodeSigns{labelledNodes: f.platform, signs: signs, found: found}
	if err := f.st.UpsertNode(t.Context(), &types.Node{Name: "gpu-a", UID: "gpu-a-uid", AgentLastSeen: lastSeen, GPUs: gpus}); err != nil {
		t.Fatal(err)
	}
	return f
}

// readiness is the decision readiness gives gpu-a of f.
func (f healthCheckNode) readiness(t *testing.T) decision.Result {
	t.Helper()
	snapshot, err := f.c.buildDecisionSnapshot(t.Context(), "gpu-a", decision.Request{Class: decision.ActionObserve}, false)
	if err != nil {
		t.Fatal(err)
	}
	return decision.Evaluate(snapshot)
}

// quickHealthCheck asks for a Quick health check of gpu-a, which must be
// recorded blocked with no action queued.
func (f healthCheckNode) quickHealthCheck(t *testing.T) *operations.HealthCheckRun {
	t.Helper()
	return f.quickHealthCheckOf(t, "gpu-a")
}

// quickHealthCheckOf asks for a Quick health check of node, which must be
// recorded blocked with no action queued.
func (f healthCheckNode) quickHealthCheckOf(t *testing.T, node string) *operations.HealthCheckRun {
	t.Helper()
	return f.healthCheckOf(t, node, operations.HealthCheckQuick, "quick")
}

// healthCheckOf asks for a health check of node with profile under the
// idempotency key key, an Extended one with both approvals given and inside a
// maintenance window, which must be recorded blocked with no action queued
// and no action allowed.
func (f healthCheckNode) healthCheckOf(t *testing.T, node string, profile operations.HealthCheckProfile, key string) *operations.HealthCheckRun {
	t.Helper()
	run := f.blockedHealthCheckOf(t, node, profile, key)
	if len(run.Decision.AllowedActions) != 0 {
		t.Fatalf("%s health check allows %v, want no action allowed", profile, run.Decision.AllowedActions)
	}
	return run
}

// blockedHealthCheckOf is healthCheckOf on a node whose report may allow
// actions that the decision lists.
func (f healthCheckNode) blockedHealthCheckOf(t *testing.T, node string, profile operations.HealthCheckProfile, key string) *operations.HealthCheckRun {
	t.Helper()
	ctx := t.Context()
	extended := profile == operations.HealthCheckExtended
	if extended {
		f.c.SetMaintenanceWindows([]config.MaintenanceWindow{{Name: "service", StartsAt: time.Now().Add(-time.Hour), EndsAt: time.Now().Add(time.Hour)}})
		defer f.c.SetMaintenanceWindows(nil)
	}
	run, _, err := f.c.Operations().CreateHealthCheck(ctx, "alice", operations.HealthCheckRequest{
		Node: node, Profile: profile, Reason: "check", IdempotencyKey: key,
		ElevatedAuthorizationGranted: extended, DisruptionBudgetApproved: extended,
	})
	if err != nil {
		t.Fatalf("%s health check = %v, want a blocked run", profile, err)
	}
	if run.State != "blocked" || run.ActionID != "" || run.Decision.Permitted() {
		t.Fatalf("run = state %s action %q, decision %s %v permitted %v; want blocked with nothing permitted or queued",
			run.State, run.ActionID, run.Decision.State, run.Decision.ReasonCodes, run.Decision.Permitted())
	}
	if queued, err := f.st.ClaimNextAction(ctx, node, "boot-b", time.Minute); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("next action on the node = %+v, %v; want none queued", queued, err)
	}
	return run
}

// A Quick or Extended health check on a node whose agent has sent no
// accelerator report gets the decision readiness gives the node, whatever the controller found
// out about it: its state, reasons, next step and text. It runs nothing: the
// run is blocked, the decision permits nothing and no action is queued.
func TestAHealthCheckOnANodeWithNoReportGetsTheReadinessDecision(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	nvidia := []types.GPUInfo{{Index: 0, UUID: "GPU-a", Model: "NVIDIA A100"}}
	selected := map[string]string{"pool": "a100"}
	for _, tc := range []struct {
		name     string
		gpus     []types.GPUInfo
		labels   map[string]string
		profiles int
		silent   bool
		signs    []string
		found    bool
		state    decision.State
		codes    []decision.ReasonCode
		actions  []string
	}{
		{name: "GPUs registered, one profile selects the node", gpus: nvidia, labels: selected, profiles: 1,
			state: decision.StateUnknown, codes: []decision.ReasonCode{decision.ReasonEvidenceStale}, actions: []string{"refresh_evidence"}},
		{name: "GPUs registered, no profile selects the node", gpus: nvidia, labels: map[string]string{"pool": "other"}, profiles: 1,
			state: decision.StateObservedOnly, codes: []decision.ReasonCode{decision.ReasonProfileMismatch}, actions: []string{"review_runtime_profile"}},
		{name: "GPUs registered, two profiles select the node", gpus: nvidia, labels: selected, profiles: 2,
			state: decision.StateObservedOnly, codes: []decision.ReasonCode{decision.ReasonProfileMismatch}, actions: []string{"review_runtime_profile"}},
		{name: "no GPU registered, the Node advertises no accelerator", labels: selected, profiles: 1, found: true,
			state: decision.StateNotApplicable, codes: []decision.ReasonCode{decision.ReasonNoAccelerators}},
		{name: "no GPU registered, the Node advertises no accelerator, the agent is silent", labels: selected, profiles: 1, silent: true, found: true,
			state: decision.StateNotApplicable, codes: []decision.ReasonCode{decision.ReasonNoAccelerators}},
		{name: "no GPU registered, the Node advertises NVIDIA GPUs", labels: selected, profiles: 1, signs: []string{"nvidia.com/gpu"}, found: true,
			state: decision.StateUnknown, codes: []decision.ReasonCode{decision.ReasonEvidenceStale}, actions: []string{"check_agent_gpu_access"}},
		{name: "no GPU registered, the Node advertises another accelerator", labels: selected, profiles: 1, signs: []string{"amd.com/gpu"}, found: true,
			state: decision.StateUnknown, codes: []decision.ReasonCode{decision.ReasonEvidenceStale}, actions: []string{"refresh_evidence"}},
		{name: "no GPU registered, the Node was not read", labels: selected, profiles: 1,
			state: decision.StateUnknown, codes: []decision.ReasonCode{decision.ReasonEvidenceStale}, actions: []string{"refresh_evidence"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lastSeen := now
			if tc.silent {
				lastSeen = now.Add(-time.Hour)
			}
			f := noReportNode(t, now, lastSeen, tc.gpus, tc.labels, tc.signs, tc.found)
			if tc.profiles == 2 {
				second := runtimeContractProfile()
				second.Name, second.ProfileUID = "nvidia-a100-b", "profile-uid-b"
				if err := f.c.SetAcceleratorRuntimeProfiles([]config.AcceleratorRuntimeProfile{runtimeContractProfile(), second}); err != nil {
					t.Fatal(err)
				}
			}
			want := f.readiness(t)
			if want.State != tc.state || !slices.Equal(want.ReasonCodes, tc.codes) || !slices.Equal(want.RequiredActions, tc.actions) {
				t.Fatalf("readiness = %s %v %v, want %s %v %v", want.State, want.ReasonCodes, want.RequiredActions, tc.state, tc.codes, tc.actions)
			}
			for _, profile := range diagnosticHealthChecks {
				run := f.healthCheckOf(t, "gpu-a", profile, string(profile))
				sameDecision(t, string(profile)+" health check", run.Decision, want)
				if run.Outcome != want.HumanSummary {
					t.Fatalf("%s outcome = %q\nwant %q", profile, run.Outcome, want.HumanSummary)
				}
			}
		})
	}
}

// A Quick or Extended health check on a node with no accelerator report whose
// agent refuses to start keeps the decision it had: readiness answers the
// refusal alone, and the health check names it before its own reason, the
// same for both.
func TestAHealthCheckOnANodeWhoseAgentRefusesToStartKeepsItsDecision(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, refusal := range []string{"SMIMissing", "DriverUnavailable"} {
		t.Run(refusal, func(t *testing.T) {
			f := noReportNode(t, now, now, nil, map[string]string{"pool": "a100"}, nil, true)
			f.c.agentStartRefusals = func(context.Context) (map[string]string, error) {
				return map[string]string{"gpu-a": refusal}, nil
			}
			if got := f.readiness(t); !slices.Equal(got.ReasonCodes, []decision.ReasonCode{decision.ReasonAgentStartRefused}) {
				t.Fatalf("readiness = %s %v, want AgentStartRefused", got.State, got.ReasonCodes)
			}
			snapshot, err := f.c.buildDecisionSnapshot(t.Context(), "gpu-a", decision.Request{Class: decision.ActionDiagnostic}, false)
			if err != nil {
				t.Fatal(err)
			}
			if snapshot.AgentStartRefusal != refusal || snapshot.AcceleratorPresence != "" || snapshot.FirstReportDue {
				t.Fatalf("health check snapshot: refusal %q, presence %q, first report due %v; want the refusal, captured as before",
					snapshot.AgentStartRefusal, snapshot.AcceleratorPresence, snapshot.FirstReportDue)
			}
			want := decision.Evaluate(snapshot)
			run := f.quickHealthCheck(t)
			sameDecision(t, "Quick health check", run.Decision, want)
			extended := f.healthCheckOf(t, "gpu-a", operations.HealthCheckExtended, "extended")
			sameDecision(t, "Extended health check", extended.Decision, want)
			if slices.Contains(want.ReasonCodes, decision.ReasonAgentStartRefused) || slices.Contains(want.ReasonCodes, decision.ReasonNoAccelerators) ||
				!strings.HasPrefix(want.Explanation, "the agent on this node does not start: ") {
				t.Fatalf("health check = %s %v %q", want.State, want.ReasonCodes, want.Explanation)
			}
		})
	}
}

// A Passive health check, which observes the node, records the decision
// readiness gives it, as before.
func TestAPassiveHealthCheckOnANodeWithNoReportRecordsTheReadinessDecision(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	f := noReportNode(t, now, now, nil, map[string]string{"pool": "a100"}, nil, true)
	run, _, err := f.c.Operations().CreateHealthCheck(t.Context(), "alice", operations.HealthCheckRequest{
		Node: "gpu-a", Profile: operations.HealthCheckPassive, Reason: "check", IdempotencyKey: "passive",
	})
	if err != nil || run.State != "completed" || run.ActionID != "" {
		t.Fatalf("Passive health check = %+v, %v; want completed with no action", run, err)
	}
	sameDecision(t, "Passive health check", run.Decision, f.readiness(t))
}

// While node-level actions are not allowed, a Quick or Extended health check
// on a node with no accelerator report that a profile selects and whose agent
// reports is Blocked with RuntimeNotReady and allow_node_level_actions, the
// decision it gets once the node has sent a report, fresh or stale, while
// readiness stays Unknown with EvidenceStale. Where no GPUs are detected on
// the node, both are NotApplicable with NoAccelerators, where two profiles
// select it, both are ObservedOnly with ProfileMismatch, and where the agent
// no longer reports on a node with GPUs, both are Unknown with
// NoHealthyAgent.
func TestAHealthCheckOnANodeWithNoReportWhileNodeLevelActionsAreDenied(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	nvidia := []types.GPUInfo{{Index: 0, UUID: "GPU-a", Model: "NVIDIA A100"}}
	for _, tc := range []struct {
		name      string
		gpus      []types.GPUInfo
		signs     []string
		silent    bool
		profiles  int
		readiness decision.State
		codes     []decision.ReasonCode
		denied    bool
	}{
		{name: "GPUs registered", gpus: nvidia,
			readiness: decision.StateUnknown, codes: []decision.ReasonCode{decision.ReasonEvidenceStale}, denied: true},
		{name: "no GPU registered, the Node advertises NVIDIA GPUs", signs: []string{"nvidia.com/gpu"},
			readiness: decision.StateUnknown, codes: []decision.ReasonCode{decision.ReasonEvidenceStale}, denied: true},
		{name: "no GPU registered, the Node advertises no accelerator",
			readiness: decision.StateNotApplicable, codes: []decision.ReasonCode{decision.ReasonNoAccelerators}},
		{name: "GPUs registered, two profiles select the node", gpus: nvidia, profiles: 2,
			readiness: decision.StateObservedOnly, codes: []decision.ReasonCode{decision.ReasonProfileMismatch}},
		{name: "GPUs registered, the agent is silent", gpus: nvidia, silent: true,
			readiness: decision.StateUnknown, codes: []decision.ReasonCode{decision.ReasonNoHealthyAgent}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lastSeen := now
			if tc.silent {
				lastSeen = now.Add(-time.Hour)
			}
			f := noReportNode(t, now, lastSeen, tc.gpus, map[string]string{"pool": "a100"}, tc.signs, true)
			limits := safety.Limits{MaxConcurrentRemediations: 2, MaxConcurrentReboots: 1}
			if err := f.c.InstallRuntimeConfig(RuntimeConfig{SafetyLimits: &limits, NodeLevelDenial: "OperatorPermissionRequired"}); err != nil {
				t.Fatal(err)
			}
			profiles := []config.AcceleratorRuntimeProfile{runtimeContractProfile()}
			if tc.profiles == 2 {
				second := runtimeContractProfile()
				second.Name, second.ProfileUID = "nvidia-a100-b", "profile-uid-b"
				profiles = append(profiles, second)
			}
			if err := f.c.SetAcceleratorRuntimeProfiles(profiles); err != nil {
				t.Fatal(err)
			}
			want := f.readiness(t)
			if want.State != tc.readiness || !slices.Equal(want.ReasonCodes, tc.codes) {
				t.Fatalf("readiness = %s %v, want %s %v", want.State, want.ReasonCodes, tc.readiness, tc.codes)
			}
			for _, profile := range diagnosticHealthChecks {
				run := f.healthCheckOf(t, "gpu-a", profile, string(profile))
				if tc.silent {
					// A Quick or Extended health check explains a silent agent in
					// its own words: only the decision is the same.
					if run.Decision.State != want.State || !slices.Equal(run.Decision.ReasonCodes, want.ReasonCodes) ||
						!slices.Equal(run.Decision.RequiredActions, want.RequiredActions) {
						t.Fatalf("%s health check = %s %v %v, want %s %v %v", profile, run.Decision.State, run.Decision.ReasonCodes,
							run.Decision.RequiredActions, want.State, want.ReasonCodes, want.RequiredActions)
					}
					continue
				}
				if !tc.denied {
					sameDecision(t, string(profile)+" health check", run.Decision, want)
					continue
				}
				if run.Decision.State != decision.StateBlocked || !slices.Equal(run.Decision.ReasonCodes, []decision.ReasonCode{decision.ReasonRuntimeNotReady}) ||
					!slices.Equal(run.Decision.RequiredActions, []string{"allow_node_level_actions"}) {
					t.Fatalf("%s health check = %s %v %v, want Blocked RuntimeNotReady allow_node_level_actions",
						profile, run.Decision.State, run.Decision.ReasonCodes, run.Decision.RequiredActions)
				}
			}
			if !tc.denied || tc.gpus == nil {
				return
			}
			for _, age := range []time.Duration{2 * time.Hour, 0} {
				report := runtimeContractReport("gpu-a", "gpu-a-uid", now.Add(-age))
				if err := f.st.UpsertAcceleratorReport(t.Context(), &report); err != nil {
					t.Fatal(err)
				}
				for _, profile := range diagnosticHealthChecks {
					run := f.blockedHealthCheckOf(t, "gpu-a", profile, fmt.Sprintf("%s-report-%s", profile, age))
					if run.Decision.State != decision.StateBlocked || !slices.Equal(run.Decision.ReasonCodes, []decision.ReasonCode{decision.ReasonRuntimeNotReady}) ||
						!slices.Equal(run.Decision.RequiredActions, []string{"allow_node_level_actions"}) {
						t.Fatalf("%s health check with a report %s old = %s %v %v, want Blocked RuntimeNotReady allow_node_level_actions",
							profile, age, run.Decision.State, run.Decision.ReasonCodes, run.Decision.RequiredActions)
					}
				}
			}
		})
	}
}

// A node that the cluster lists and of which KubeNeuron has no current
// record is Unknown with SnapshotIncomplete and no next step for readiness
// and for a Quick health check, which is blocked with nothing queued, and a
// Passive health check completes on it: a node from which no agent
// registered, whether or not its Kubernetes Node advertises an accelerator
// resource, and a node that left the cluster and whose name the cluster
// lists again.
func TestANodeWithNoCurrentRecord(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, tc := range []struct {
		name  string
		node  string
		signs []string
	}{
		{name: "no agent registered, no accelerator resource advertised", node: "gpu-b"},
		{name: "no agent registered, an accelerator resource advertised", node: "gpu-b", signs: []string{"nvidia.com/gpu"}},
		{name: "the node left and its name is listed again", node: "gpu-a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHealthCheckNode(t, now, false)
			ctx := t.Context()
			if tc.node == "gpu-a" {
				if err := f.st.MarkAgentNodeDeleted(ctx, "gpu-a", "gpu-a-uid", now.Add(-time.Minute)); err != nil {
					t.Fatal(err)
				}
			} else {
				f.platform.set(tc.node, map[string]string{"pool": "a100"})
			}
			f.c.platform = &nodeSigns{labelledNodes: f.platform, signs: tc.signs, found: true}
			snapshot, err := f.c.BuildOperatorDecisionSnapshot(ctx, tc.node, decision.Request{Class: decision.ActionObserve})
			if err != nil {
				t.Fatal(err)
			}
			want := decision.Evaluate(snapshot)
			if want.State != decision.StateUnknown || !slices.Equal(want.ReasonCodes, []decision.ReasonCode{decision.ReasonSnapshotIncomplete}) ||
				len(want.RequiredActions) != 0 {
				t.Fatalf("readiness = %s %v %v, want Unknown SnapshotIncomplete with no next step", want.State, want.ReasonCodes, want.RequiredActions)
			}
			if !strings.HasPrefix(want.Explanation, "KubeNeuron has no current record of node "+tc.node+": ") {
				t.Fatalf("readiness explains %q, want the node without a current record named", want.Explanation)
			}
			run := f.quickHealthCheckOf(t, tc.node)
			sameDecision(t, "Quick health check", run.Decision, want)
			passive, _, err := f.c.Operations().CreateHealthCheck(ctx, "alice", operations.HealthCheckRequest{
				Node: tc.node, Profile: operations.HealthCheckPassive, Reason: "check", IdempotencyKey: "passive",
			})
			if err != nil || passive.State != "completed" || passive.ActionID != "" {
				t.Fatalf("Passive health check = %+v, %v; want completed with no action", passive, err)
			}
		})
	}
}
