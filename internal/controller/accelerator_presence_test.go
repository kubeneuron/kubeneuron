// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/internal/inventory"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/operations"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	storesqlite "github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/internal/topology"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// signPlatform stands in for a Kubernetes platform that reads a node's
// labels and what on the node shows an accelerator.
type signPlatform struct {
	labelingPlatform
	signs      []string
	signsFound bool
	signsErr   error
	signCalls  int
}

func (p *signPlatform) NodeAcceleratorSigns(_ context.Context, _ string) ([]string, bool, error) {
	p.signCalls++
	if p.signsErr != nil {
		return nil, false, p.signsErr
	}
	if !p.signsFound {
		return nil, false, nil
	}
	return p.signs, true, nil
}

var _ platform.AcceleratorSignObserver = (*signPlatform)(nil)

func signsPlatform(found bool, err error, signs ...string) *signPlatform {
	return &signPlatform{labelingPlatform: labelingPlatform{labels: map[string]string{"pool": "cpu"}, found: true},
		signs: signs, signsFound: found, signsErr: err}
}

// A node from which no accelerator report was ever stored, whose agent
// registered no GPU and which shows no accelerator on the platform, is
// captured for readiness as one with no accelerator detected, and so is it
// for a Quick or Extended health check, which readiness decides. Every other
// request is captured as before, without reading the platform.
func TestTheReadinessSnapshotOfANodeWithNoAcceleratorDetected(t *testing.T) {
	ctx := context.Background()
	plat := signsPlatform(true, nil)
	c, st := newLabeledRuntimeContractController(t, plat)
	if err := st.UpsertNode(ctx, &types.Node{Name: "cpu-a", UID: "cpu-a-uid", AgentLastSeen: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := c.BuildDecisionSnapshot(ctx, "cpu-a", decision.Request{Class: decision.ActionObserve})
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.AcceleratorPresence != decision.AcceleratorPresenceNone || snapshot.Report != nil || plat.signCalls != 1 {
		t.Fatalf("presence %q, report %v, %d reads", snapshot.AcceleratorPresence, snapshot.Report, plat.signCalls)
	}
	if got := decision.Evaluate(snapshot); got.State != decision.StateNotApplicable {
		t.Fatalf("readiness = %s %v", got.State, got.ReasonCodes)
	}
	quick, err := c.BuildDecisionSnapshot(ctx, "cpu-a", decision.Request{Class: decision.ActionDiagnostic})
	if err != nil {
		t.Fatal(err)
	}
	if quick.AcceleratorPresence != decision.AcceleratorPresenceNone || plat.signCalls != 2 {
		t.Fatalf("health check: presence %q, %d reads", quick.AcceleratorPresence, plat.signCalls)
	}
	sameDecision(t, "health check", decision.Evaluate(quick), decision.Evaluate(snapshot))

	for _, class := range []decision.ActionClass{"", diagnosticWithAction, decision.ActionSimulate, decision.ActionRemediate, decision.ActionAutonomous} {
		snapshot, err := c.BuildDecisionSnapshot(ctx, "cpu-a", classRequest(class))
		if err != nil {
			t.Fatal(err)
		}
		blob, err := json.Marshal(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		if snapshot.AcceleratorPresence != "" || strings.Contains(string(blob), "accelerator_presence") || plat.signCalls != 2 {
			t.Errorf("%q: presence %q, %d reads", class, snapshot.AcceleratorPresence, plat.signCalls)
		}
		if got := decision.Evaluate(snapshot); got.State != decision.StateUnknown {
			t.Errorf("%q: %s %v, want Unknown", class, got.State, got.ReasonCodes)
		}
	}
}

// A node that shows an accelerator other than an NVIDIA GPU, or that reported
// before and that a profile selects, and a node the platform cannot tell
// about, keep their evidence missing, as before. A failed read does not fail the capture. A node that
// the agent registered a GPU on is captured as such (see
// TestTheReadinessSnapshotOfAGPUNodeThatNeverReported), and one that shows
// NVIDIA GPUs as one whose agent does not see them (see
// TestTheReadinessSnapshotOfANodeWhoseAgentSeesNoNVIDIAGPUs).
func TestTheReadinessSnapshotOfANodeThatMayHaveAccelerators(t *testing.T) {
	ctx := context.Background()
	// The node's report is stale; a node that no profile selects would be
	// observed only (see TestTheReadinessSnapshotOfAGPUNodeThatNeverReported).
	a100 := func(p *signPlatform) *signPlatform { p.labels = map[string]string{"pool": "a100"}; return p }
	cases := []struct {
		name   string
		plat   platform.Platform
		report bool
	}{
		{"advertises a device resource", signsPlatform(true, nil, "amd.com/gpu"), false},
		{"carries a GPU label", signsPlatform(true, nil, "cloud.google.com/gke-accelerator"), false},
		{"reported before, shows NVIDIA GPUs", a100(signsPlatform(true, nil, "nvidia.com/gpu")), true},
		{"read fails", signsPlatform(false, errors.New("apiserver unavailable")), false},
		{"not found", signsPlatform(false, nil), false},
		{"platform cannot tell", &labelingPlatform{labels: map[string]string{"pool": "cpu"}, found: true}, false},
		{"reported before", a100(signsPlatform(true, nil)), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, st := newLabeledRuntimeContractController(t, tc.plat)
			now := time.Now().UTC()
			if err := st.UpsertNode(ctx, &types.Node{Name: "node-a", UID: "node-a-uid", AgentLastSeen: now}); err != nil {
				t.Fatal(err)
			}
			if tc.report {
				if err := st.UpsertAcceleratorReport(ctx, &types.AgentAcceleratorReport{
					Node: "node-a", NodeUID: "node-a-uid", Vendor: types.AcceleratorVendorNVIDIA, Readiness: types.AcceleratorReadinessReady,
					ObservedAt: now.Add(-time.Hour), TopologySafety: types.AcceleratorTopologyVerifiedUnpartitioned,
					DriverVersion: "550.54.15", RuntimeVersion: "dcgm-3.3.5",
				}); err != nil {
					t.Fatal(err)
				}
			}
			snapshot, err := c.BuildDecisionSnapshot(ctx, "node-a", decision.Request{Class: decision.ActionObserve})
			if err != nil {
				t.Fatal(err)
			}
			if snapshot.AcceleratorPresence != "" {
				t.Fatalf("presence = %q, want none captured", snapshot.AcceleratorPresence)
			}
			if got := decision.Evaluate(snapshot); got.State != decision.StateUnknown || len(got.ReasonCodes) != 1 || got.ReasonCodes[0] != decision.ReasonEvidenceStale {
				t.Fatalf("readiness = %s %v, want Unknown EvidenceStale", got.State, got.ReasonCodes)
			}
		})
	}
}

// A node that shows NVIDIA GPUs, with an nvidia.com/ resource or label, whose
// agent reports and registered none, is captured for readiness as one whose
// agent does not see them, with what the agent DaemonSet says about why, read
// once per inventory interval for the fleet. Its readiness stays Unknown with
// EvidenceStale, and says that and why; it asks to check how the agent reads
// the GPUs, not for fresh evidence. Without a reading it says what to check.
// A Quick or Extended health check is captured and decided as readiness is;
// every other request is captured as before.
func TestTheReadinessSnapshotOfANodeWhoseAgentSeesNoNVIDIAGPUs(t *testing.T) {
	ctx := context.Background()
	const unseen = "this node shows NVIDIA GPUs, but its agent registered none and has sent no accelerator report. "
	for _, sign := range []string{"nvidia.com/gpu", "nvidia.com/gpu.present", "nvidia.com/mig-1g.10gb"} {
		t.Run(sign, func(t *testing.T) {
			plat := signsPlatform(true, nil, "cloud.google.com/gke-accelerator", sign)
			c, st := newLabeledRuntimeContractController(t, plat)
			for _, node := range []string{"gpu-a", "gpu-b"} {
				if err := st.UpsertNode(ctx, &types.Node{Name: node, UID: node + "-uid", AgentLastSeen: time.Now().UTC()}); err != nil {
					t.Fatal(err)
				}
			}
			// Without the DaemonSet's reading.
			snapshot, err := c.BuildDecisionSnapshot(ctx, "gpu-a", decision.Request{Class: decision.ActionObserve})
			if err != nil {
				t.Fatal(err)
			}
			got := decision.Evaluate(snapshot)
			if snapshot.AcceleratorPresence != decision.AcceleratorPresenceUnseen || snapshot.GPUVisibilityReason != "" ||
				got.State != decision.StateUnknown || len(got.ReasonCodes) != 1 || got.ReasonCodes[0] != decision.ReasonEvidenceStale ||
				len(got.RequiredActions) != 1 || got.RequiredActions[0] != "check_agent_gpu_access" ||
				!strings.HasPrefix(got.Explanation, unseen+"Check how the agent reads the GPUs") {
				t.Fatalf("presence %q, reason %q: %s %v %v %q", snapshot.AcceleratorPresence, snapshot.GPUVisibilityReason,
					got.State, got.ReasonCodes, got.RequiredActions, got.Explanation)
			}

			reads := 0
			c.agentGPUAccess = func(context.Context) (string, error) {
				reads++
				return "HostToolingNotConfigured", nil
			}
			want := unseen + strings.TrimSuffix(inventory.DiagnosticMessage("HostToolingNotConfigured"), ".")
			for _, node := range []string{"gpu-a", "gpu-b"} {
				snapshot, err := c.BuildDecisionSnapshot(ctx, node, decision.Request{Class: decision.ActionObserve})
				if err != nil {
					t.Fatal(err)
				}
				blob, err := json.Marshal(snapshot)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(blob), `"accelerator_presence":"unseen","gpu_visibility_reason":"HostToolingNotConfigured"`) {
					t.Errorf("%s: snapshot JSON %s", node, blob)
				}
				got := decision.Evaluate(snapshot)
				if got.State != decision.StateUnknown || len(got.ReasonCodes) != 1 || got.ReasonCodes[0] != decision.ReasonEvidenceStale ||
					len(got.RequiredActions) != 1 || got.RequiredActions[0] != "check_agent_gpu_access" || got.Explanation != want {
					t.Fatalf("%s: %s %v %v %q", node, got.State, got.ReasonCodes, got.RequiredActions, got.Explanation)
				}
			}
			if reads != 1 {
				t.Errorf("the agent DaemonSet was read %d times, want once", reads)
			}
			quick, err := c.BuildDecisionSnapshot(ctx, "gpu-a", decision.Request{Class: decision.ActionDiagnostic})
			if err != nil {
				t.Fatal(err)
			}
			if got := decision.Evaluate(quick); quick.AcceleratorPresence != decision.AcceleratorPresenceUnseen ||
				quick.GPUVisibilityReason != "HostToolingNotConfigured" || got.State != decision.StateUnknown ||
				len(got.RequiredActions) != 1 || got.RequiredActions[0] != "check_agent_gpu_access" || got.Explanation != want || got.Permitted() {
				t.Fatalf("health check: presence %q, reason %q: %s %v %v %q", quick.AcceleratorPresence, quick.GPUVisibilityReason,
					got.State, got.ReasonCodes, got.RequiredActions, got.Explanation)
			}

			for _, class := range []decision.ActionClass{"", diagnosticWithAction, decision.ActionSimulate, decision.ActionRemediate, decision.ActionAutonomous} {
				snapshot, err := c.BuildDecisionSnapshot(ctx, "gpu-a", classRequest(class))
				if err != nil {
					t.Fatal(err)
				}
				if snapshot.AcceleratorPresence != "" || snapshot.GPUVisibilityReason != "" {
					t.Errorf("%q: presence %q, reason %q", class, snapshot.AcceleratorPresence, snapshot.GPUVisibilityReason)
				}
			}
		})
	}
}

// A node whose agent does not see the NVIDIA GPUs it shows names the profile
// that alone selects it for NVIDIA, as runtime-contract coverage does, and
// readiness for that profile lists it. Its readiness stays that of an agent
// that does not see the GPUs: no first report is due. Where no profile, or
// more than one, selects it, it names none and its readiness is the same.
func TestTheReadinessSnapshotOfANodeWhoseAgentSeesNoNVIDIAGPUsNamesItsProfile(t *testing.T) {
	other := runtimeContractProfile()
	other.Name, other.NodeSelector, other.ProfileUID = "nvidia-any", map[string]string{"gpu": "nvidia"}, "profile-uid-any"
	for _, tc := range []struct {
		name    string
		labels  map[string]string
		profile string
	}{
		{"one profile selects the node", map[string]string{"pool": "a100"}, "nvidia-a100"},
		{"no profile selects the node", map[string]string{"pool": "h100"}, ""},
		{"two profiles select the node", map[string]string{"pool": "a100", "gpu": "nvidia"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plat := &signPlatform{labelingPlatform: labelingPlatform{labels: tc.labels, found: true}, signs: []string{"nvidia.com/gpu"}, signsFound: true}
			c, st := newLabeledRuntimeContractController(t, plat)
			if err := c.SetAcceleratorRuntimeProfiles([]config.AcceleratorRuntimeProfile{runtimeContractProfile(), other}); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if err := st.UpsertNode(ctx, &types.Node{Name: "node-a", UID: "node-a-uid", AgentLastSeen: time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
			snapshot, err := c.BuildDecisionSnapshot(ctx, "node-a", decision.Request{Class: decision.ActionObserve})
			if err != nil {
				t.Fatal(err)
			}
			if snapshot.AcceleratorPresence != decision.AcceleratorPresenceUnseen || profileName(snapshot.Profile) != tc.profile ||
				snapshot.ProfileSelection != "" || snapshot.FirstReportDue {
				t.Fatalf("presence %q, profile %q, selection %q, first report due %v",
					snapshot.AcceleratorPresence, profileName(snapshot.Profile), snapshot.ProfileSelection, snapshot.FirstReportDue)
			}
			got := decision.Evaluate(snapshot)
			if got.State != decision.StateUnknown || len(got.ReasonCodes) != 1 || got.ReasonCodes[0] != decision.ReasonEvidenceStale ||
				len(got.RequiredActions) != 1 || got.RequiredActions[0] != "check_agent_gpu_access" ||
				!strings.HasPrefix(got.Explanation, "this node shows NVIDIA GPUs, but its agent registered none") {
				t.Fatalf("readiness = %s %v %v %q", got.State, got.ReasonCodes, got.RequiredActions, got.Explanation)
			}
			page, _, err := c.Operations().FleetReadinessPage(ctx, operations.ReadinessFilter{Profile: "nvidia-a100"})
			if err != nil {
				t.Fatal(err)
			}
			if (len(page) == 1 && page[0].Node == "node-a") != (tc.profile == "nvidia-a100") {
				t.Fatalf("readiness for profile=nvidia-a100 = %d nodes", len(page))
			}
		})
	}
}

// A node with no accelerator detected whose agent no longer reports, as a
// CPU node from which the agent was removed, is captured for readiness as
// one with no accelerator detected, with the time of the agent's last
// registration as agent_silent_since, and is NotApplicable: the explanation
// says when the agent last reported. A node whose agent reports carries no
// agent_silent_since. Every other request is captured as before, without
// reading the platform, and finds no healthy agent.
func TestTheReadinessSnapshotOfANodeWithNoAcceleratorDetectedWhoseAgentIsSilent(t *testing.T) {
	ctx := context.Background()
	plat := signsPlatform(true, nil)
	c, st := newLabeledRuntimeContractController(t, plat)
	seen := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	if err := st.UpsertNode(ctx, &types.Node{Name: "cpu-a", UID: "cpu-a-uid", AgentLastSeen: seen}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := c.BuildDecisionSnapshot(ctx, "cpu-a", decision.Request{Class: decision.ActionObserve})
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.AcceleratorPresence != decision.AcceleratorPresenceNone || !snapshot.AgentSilentSince.Equal(seen) || snapshot.Report != nil || plat.signCalls != 1 {
		t.Fatalf("presence %q, agent silent since %v, report %v, %d reads", snapshot.AcceleratorPresence, snapshot.AgentSilentSince, snapshot.Report, plat.signCalls)
	}
	blob, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(blob), `"agent_silent_since":"`+seen.Format(time.RFC3339)+`"`) {
		t.Errorf("snapshot JSON has no agent_silent_since: %s", blob)
	}
	got := decision.Evaluate(snapshot)
	if got.State != decision.StateNotApplicable || len(got.ReasonCodes) != 1 || got.ReasonCodes[0] != decision.ReasonNoAccelerators ||
		!strings.HasPrefix(got.Explanation, "no GPUs detected on this node: when its agent last reported, at "+seen.Format(time.RFC3339)+", it found none") {
		t.Fatalf("readiness = %s %v %q", got.State, got.ReasonCodes, got.Explanation)
	}
	quick, err := c.BuildDecisionSnapshot(ctx, "cpu-a", decision.Request{Class: decision.ActionDiagnostic})
	if err != nil {
		t.Fatal(err)
	}
	if quick.AcceleratorPresence != decision.AcceleratorPresenceNone || !quick.AgentSilentSince.Equal(seen) || plat.signCalls != 2 {
		t.Fatalf("health check: presence %q, agent silent since %v, %d reads", quick.AcceleratorPresence, quick.AgentSilentSince, plat.signCalls)
	}
	sameDecision(t, "health check", decision.Evaluate(quick), got)

	for _, class := range []decision.ActionClass{"", diagnosticWithAction, decision.ActionSimulate, decision.ActionRemediate, decision.ActionAutonomous} {
		snapshot, err := c.BuildDecisionSnapshot(ctx, "cpu-a", classRequest(class))
		if err != nil {
			t.Fatal(err)
		}
		blob, err := json.Marshal(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		if snapshot.AcceleratorPresence != "" || !snapshot.AgentSilentSince.IsZero() || plat.signCalls != 2 ||
			strings.Contains(string(blob), "accelerator_presence") || strings.Contains(string(blob), "agent_silent_since") {
			t.Errorf("%q: presence %q, agent silent since %v, %d reads", class, snapshot.AcceleratorPresence, snapshot.AgentSilentSince, plat.signCalls)
		}
		if got := decision.Evaluate(snapshot); got.State != decision.StateUnknown || len(got.ReasonCodes) != 1 || got.ReasonCodes[0] != decision.ReasonNoHealthyAgent {
			t.Errorf("%q: %s %v, want Unknown NoHealthyAgent", class, got.State, got.ReasonCodes)
		}
	}

	if err := st.UpsertNode(ctx, &types.Node{Name: "cpu-b", UID: "cpu-b-uid", AgentLastSeen: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	snapshot, err = c.BuildDecisionSnapshot(ctx, "cpu-b", decision.Request{Class: decision.ActionObserve})
	if err != nil {
		t.Fatal(err)
	}
	if blob, err = json.Marshal(snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.AcceleratorPresence != decision.AcceleratorPresenceNone || !snapshot.AgentSilentSince.IsZero() || strings.Contains(string(blob), "agent_silent_since") {
		t.Errorf("a node whose agent reports: presence %q, agent silent since %v", snapshot.AcceleratorPresence, snapshot.AgentSilentSince)
	}
}

// A node whose agent no longer reports and that may have an accelerator
// finds no healthy agent, as before, and is never taken for a node without
// GPUs: one that reported before, one on which its agent registered a GPU,
// one that advertises an accelerator resource or carries a GPU label, one
// the platform cannot tell about, does not find or fails to read, and one
// on which no agent ever registered. None of them carries
// agent_silent_since or an accelerator presence.
func TestTheReadinessSnapshotOfANodeThatMayHaveAcceleratorsWhoseAgentIsSilent(t *testing.T) {
	ctx := context.Background()
	gpus := []types.GPUInfo{{Index: 0, UUID: "GPU-a", Model: "NVIDIA A100-SXM4-80GB"}}
	cases := []struct {
		name       string
		plat       platform.Platform
		gpus       []types.GPUInfo
		report     bool
		registered bool
	}{
		{"reported before", signsPlatform(true, nil), nil, true, true},
		{"agent registered a GPU", signsPlatform(true, nil), gpus, false, true},
		{"advertises a device resource", signsPlatform(true, nil, "nvidia.com/gpu"), nil, false, true},
		{"carries a GPU label", signsPlatform(true, nil, "nvidia.com/gpu.present"), nil, false, true},
		{"read fails", signsPlatform(false, errors.New("apiserver unavailable")), nil, false, true},
		{"not found", signsPlatform(false, nil), nil, false, true},
		{"platform cannot tell", &labelingPlatform{labels: map[string]string{"pool": "cpu"}, found: true}, nil, false, true},
		{"no agent ever registered", signsPlatform(true, nil), nil, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, st := newLabeledRuntimeContractController(t, tc.plat)
			seen := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
			node := &types.Node{Name: "node-a", UID: "node-a-uid", GPUs: tc.gpus}
			if tc.registered {
				node.AgentLastSeen = seen
			}
			if err := st.UpsertNode(ctx, node); err != nil {
				t.Fatal(err)
			}
			if tc.report {
				report := runtimeContractReport("node-a", "node-a-uid", seen)
				if err := st.UpsertAcceleratorReport(ctx, &report); err != nil {
					t.Fatal(err)
				}
			}
			snapshot, err := c.BuildDecisionSnapshot(ctx, "node-a", decision.Request{Class: decision.ActionObserve})
			if err != nil {
				t.Fatal(err)
			}
			if snapshot.AcceleratorPresence != "" || !snapshot.AgentSilentSince.IsZero() {
				t.Fatalf("presence %q, agent silent since %v", snapshot.AcceleratorPresence, snapshot.AgentSilentSince)
			}
			if got := decision.Evaluate(snapshot); got.State != decision.StateUnknown || len(got.ReasonCodes) != 1 || got.ReasonCodes[0] != decision.ReasonNoHealthyAgent {
				t.Fatalf("readiness = %s %v, want Unknown NoHealthyAgent", got.State, got.ReasonCodes)
			}
		})
	}
}

// fleetPlatform stands in for a Kubernetes platform with each node's labels
// and what on it shows an accelerator.
type fleetPlatform struct {
	platform.Platform
	labels map[string]map[string]string
	signs  map[string][]string
}

func (fleetPlatform) Name() string { return "fleet" }

func (p fleetPlatform) NodeLabels(_ context.Context, node string) (map[string]string, bool, error) {
	labels, found := p.labels[node]
	return labels, found, nil
}

func (p fleetPlatform) NodeAcceleratorSigns(_ context.Context, node string) ([]string, bool, error) {
	_, found := p.labels[node]
	return p.signs[node], found, nil
}

// The preview of a candidate, through the controller's own snapshot builder,
// lists a node with no accelerator detected as unchanged. Before, such a
// node, as any CPU node with an agent, made every preview fail as one whose
// inventory is incomplete. A node that advertises an accelerator and has not
// reported still does.
func TestTheCandidatePreviewOfAFleetWithANodeWithNoAcceleratorDetected(t *testing.T) {
	const policy = `
apiVersion: kubeneuron.io/v1alpha1
kind: GPURemediationPolicy
metadata:
  name: ecc-dbe-reset
spec:
  match:
    class: ecc-dbe
  playbookRef: reset-device
`
	ctx := context.Background()
	c, st := newLabeledRuntimeContractController(t, fleetPlatform{
		labels: map[string]map[string]string{"gpu-a": {"pool": "a100"}, "gpu-b": {"pool": "a100"}, "cpu-a": {"pool": "cpu"}},
		signs:  map[string][]string{"gpu-b": {"nvidia.com/gpu"}},
	})
	now := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	for _, node := range []*types.Node{{Name: "gpu-a", UID: "node-uid", AgentLastSeen: now}, {Name: "cpu-a", UID: "cpu-uid", AgentLastSeen: now}} {
		if err := st.UpsertNode(ctx, node); err != nil {
			t.Fatal(err)
		}
	}
	report := runtimeContractReport("gpu-a", "node-uid", now)
	if err := st.UpsertAcceleratorReport(ctx, &report); err != nil {
		t.Fatal(err)
	}
	preview := func(key string) (*operations.PolicyImpactPreview, error) {
		t.Helper()
		candidate, _, err := c.Operations().CreateCandidate(ctx, "alice", operations.CandidateUpload{Content: []byte(policy), IdempotencyKey: key})
		if err != nil {
			t.Fatal(err)
		}
		got, _, err := c.Operations().CreatePreview(ctx, "alice", candidate.ID, key+"-preview")
		return got, err
	}

	got, err := preview("cpu")
	if err != nil {
		t.Fatalf("preview with a node with no accelerator detected: %v", err)
	}
	var cpu *operations.NodeDecisionDelta
	for i := range got.Unchanged {
		if got.Unchanged[i].Node == "cpu-a" {
			cpu = &got.Unchanged[i]
		}
	}
	if cpu == nil || cpu.Before.State != decision.StateNotApplicable || cpu.After.State != decision.StateNotApplicable {
		t.Fatalf("cpu-a is not unchanged NotApplicable: %#v", got)
	}

	if err := st.UpsertNode(ctx, &types.Node{Name: "gpu-b", UID: "gpu-b-uid", AgentLastSeen: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := preview("gpu"); !errors.Is(err, operations.ErrIncompleteInventory) || !strings.Contains(err.Error(), "node gpu-b has no current evidence, so the preview cannot say what the candidate changes on it. Readiness of the node says: Unknown: EvidenceStale") {
		t.Fatalf("preview with a GPU node that has not reported = %v, want it refused for gpu-b", err)
	}
}

// The preview of a candidate, through the controller's own snapshot builder,
// lists a node with no accelerator detected whose agent no longer reports,
// as a CPU node from which the agent was removed, as unchanged. Before, such
// a node made every preview fail as one whose inventory is incomplete. A
// node whose agent no longer reports and that may have a GPU still does,
// and the error says since when its agent has not reported: one that
// reported before, one on which its agent registered a GPU, and one that
// carries a GPU label.
func TestTheCandidatePreviewOfAFleetWithANodeWhoseAgentIsSilent(t *testing.T) {
	const policy = `
apiVersion: kubeneuron.io/v1alpha1
kind: GPURemediationPolicy
metadata:
  name: ecc-dbe-reset
spec:
  match:
    class: ecc-dbe
  playbookRef: reset-device
`
	now := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	seen := now.Add(-time.Hour)
	fleet := func(t *testing.T, dead *types.Node, report bool) (*Controller, *storesqlite.Store) {
		t.Helper()
		labels := map[string]map[string]string{"gpu-a": {"pool": "a100"}, "cpu-a": {"pool": "cpu"}}
		signs := map[string][]string{}
		if dead != nil {
			labels[dead.Name] = map[string]string{"pool": "a100"}
			if dead.Name == "gpu-label" {
				signs[dead.Name] = []string{"nvidia.com/gpu.present"}
			}
		}
		c, st := newLabeledRuntimeContractController(t, fleetPlatform{labels: labels, signs: signs})
		ctx := context.Background()
		nodes := []*types.Node{{Name: "gpu-a", UID: "node-uid", AgentLastSeen: now}, {Name: "cpu-a", UID: "cpu-uid", AgentLastSeen: seen}}
		if dead != nil {
			nodes = append(nodes, dead)
		}
		for _, node := range nodes {
			if err := st.UpsertNode(ctx, node); err != nil {
				t.Fatal(err)
			}
		}
		live := runtimeContractReport("gpu-a", "node-uid", now)
		if err := st.UpsertAcceleratorReport(ctx, &live); err != nil {
			t.Fatal(err)
		}
		if report {
			old := runtimeContractReport(dead.Name, dead.UID, seen)
			if err := st.UpsertAcceleratorReport(ctx, &old); err != nil {
				t.Fatal(err)
			}
		}
		return c, st
	}
	preview := func(t *testing.T, c *Controller) (*operations.PolicyImpactPreview, error) {
		t.Helper()
		ctx := context.Background()
		candidate, _, err := c.Operations().CreateCandidate(ctx, "alice", operations.CandidateUpload{Content: []byte(policy), IdempotencyKey: "policy"})
		if err != nil {
			t.Fatal(err)
		}
		got, _, err := c.Operations().CreatePreview(ctx, "alice", candidate.ID, "policy-preview")
		return got, err
	}

	c, _ := fleet(t, nil, false)
	got, err := preview(t, c)
	if err != nil {
		t.Fatalf("preview with a node with no accelerator detected whose agent is silent: %v", err)
	}
	var cpu *operations.NodeDecisionDelta
	for i := range got.Unchanged {
		if got.Unchanged[i].Node == "cpu-a" {
			cpu = &got.Unchanged[i]
		}
	}
	if cpu == nil || cpu.Before.State != decision.StateNotApplicable || cpu.After.State != decision.StateNotApplicable ||
		!strings.HasPrefix(cpu.Before.Explanation, "no GPUs detected on this node: when its agent last reported, at "+seen.Format(time.RFC3339)) {
		t.Fatalf("cpu-a is not unchanged NotApplicable: %#v", got)
	}

	for _, tc := range []struct {
		name   string
		node   *types.Node
		report bool
	}{
		{"reported before", &types.Node{Name: "gpu-reported", UID: "gpu-reported-uid", AgentLastSeen: seen}, true},
		{"agent registered a GPU", &types.Node{Name: "gpu-registered", UID: "gpu-registered-uid", AgentLastSeen: seen, GPUs: []types.GPUInfo{{Index: 0, UUID: "GPU-r"}}}, false},
		{"carries a GPU label", &types.Node{Name: "gpu-label", UID: "gpu-label-uid", AgentLastSeen: seen}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := fleet(t, tc.node, tc.report)
			want := "node " + tc.node.Name + " has no current evidence, so the preview cannot say what the candidate changes on it. Readiness of the node says: Unknown: NoHealthyAgent — the agent on this node has not reported since " + seen.Format(time.RFC3339)
			if _, err := preview(t, c); !errors.Is(err, operations.ErrIncompleteInventory) || !strings.Contains(err.Error(), want) {
				t.Fatalf("preview with a GPU node whose agent is silent = %v, want it refused for %s", err, tc.node.Name)
			}
		})
	}
}

// A GPU node that never reported is captured for readiness with what selects
// it for the vendor of the GPUs its agent registered, the question its agent
// asks before its first report, read from the node's live labels. No
// profile, or two, and it is observed only, as such a node that reported;
// one, and the snapshot names it and says that the node's first report is
// due: its evidence is missing, as before, and the explanation says what to
// check if it does not come. The evidence of a node with GPUs of no known
// vendor is missing as before, unexplained. A node that reported, whose
// report is old, and that no profile selects, is observed only all the same
// if the report names the profile the controller selected then; one that
// names none, as agents send that report with or without a profile, is
// stale as before. Fleet readiness returns the node for its state, and for
// stale=true only where it is Unknown. A Quick or Extended health check on a
// node that never reported is captured and decided as readiness is; every
// other request is captured as before.
func TestTheReadinessSnapshotOfAGPUNodeThatNeverReported(t *testing.T) {
	other := runtimeContractProfile()
	other.Name, other.NodeSelector, other.ProfileUID = "nvidia-any", map[string]string{"gpu": "nvidia"}, "profile-uid-any"
	nvidia := []types.GPUInfo{{Index: 0, UUID: "GPU-a", Model: "NVIDIA A100-SXM4-80GB"}}
	// An agent that takes its profile from the controller sends reports that
	// name it; other agents send reports that name none.
	const (
		noReport = iota
		namedReport
		unnamedReport
	)
	for _, tc := range []struct {
		name      string
		labels    map[string]string
		gpus      []types.GPUInfo
		report    int
		selection decision.ProfileSelection
		profile   string
		state     decision.State
		reason    decision.ReasonCode
		says      string
	}{
		{"no profile selects the node", map[string]string{"pool": "h100"}, nvidia, noReport,
			decision.ProfileSelectionNone, "", decision.StateObservedOnly, decision.ReasonProfileMismatch, "no AcceleratorRuntimeProfile selects this node"},
		{"two profiles select the node", map[string]string{"pool": "a100", "gpu": "nvidia"}, nvidia, noReport,
			decision.ProfileSelectionAmbiguous, "", decision.StateObservedOnly, decision.ReasonProfileMismatch, "more than one AcceleratorRuntimeProfile selects this node"},
		{"one profile selects the node", map[string]string{"pool": "a100"}, nvidia, noReport,
			"", "nvidia-a100", decision.StateUnknown, decision.ReasonEvidenceStale, "a runtime profile selects this node; its agent has not sent the first accelerator report yet"},
		{"GPUs of no known vendor", map[string]string{"pool": "h100"}, []types.GPUInfo{{Index: 0, UUID: "dev-0", Model: "Gaudi 3"}}, noReport,
			"", "", decision.StateUnknown, decision.ReasonEvidenceStale, ""},
		{"no profile selects a node that reported", map[string]string{"pool": "h100"}, nvidia, namedReport,
			decision.ProfileSelectionNone, "", decision.StateObservedOnly, decision.ReasonProfileMismatch, "no AcceleratorRuntimeProfile selects this node"},
		{"no profile selects a node whose report names none", map[string]string{"pool": "h100"}, nvidia, unnamedReport,
			decision.ProfileSelectionNone, "", decision.StateUnknown, decision.ReasonEvidenceStale, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The platform shows no accelerator on the node: only the
			// registered GPUs tell it from a node with none.
			plat := &signPlatform{labelingPlatform: labelingPlatform{labels: tc.labels, found: true}, signsFound: true}
			c, st := newLabeledRuntimeContractController(t, plat)
			if err := c.SetAcceleratorRuntimeProfiles([]config.AcceleratorRuntimeProfile{runtimeContractProfile(), other}); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			now := time.Now().UTC()
			if err := st.UpsertNode(ctx, &types.Node{Name: "node-a", UID: "node-a-uid", AgentLastSeen: now, GPUs: tc.gpus}); err != nil {
				t.Fatal(err)
			}
			if tc.report != noReport {
				report := runtimeContractReport("node-a", "node-a-uid", now.Add(-time.Hour))
				if tc.report == unnamedReport {
					report.ProfileUID, report.ProfileGeneration = "", 0
				}
				if err := st.UpsertAcceleratorReport(ctx, &report); err != nil {
					t.Fatal(err)
				}
			}
			snapshot, err := c.BuildDecisionSnapshot(ctx, "node-a", decision.Request{Class: decision.ActionObserve})
			if err != nil {
				t.Fatal(err)
			}
			if snapshot.ProfileSelection != tc.selection || profileName(snapshot.Profile) != tc.profile || snapshot.FirstReportDue != (tc.profile != "") ||
				snapshot.AcceleratorPresence != "" || (snapshot.Report != nil) != (tc.report != noReport) {
				t.Fatalf("selection %q, profile %q, first report due %v, presence %q, report %v",
					snapshot.ProfileSelection, profileName(snapshot.Profile), snapshot.FirstReportDue, snapshot.AcceleratorPresence, snapshot.Report)
			}
			got := decision.Evaluate(snapshot)
			if got.State != tc.state || len(got.ReasonCodes) != 1 || got.ReasonCodes[0] != tc.reason {
				t.Fatalf("readiness = %s %v, want %s %s", got.State, got.ReasonCodes, tc.state, tc.reason)
			}
			if !strings.HasPrefix(got.Explanation, tc.says) || (tc.says == "") != (got.Explanation == "") {
				t.Fatalf("readiness explains %q", got.Explanation)
			}
			page, _, err := c.Operations().FleetReadinessPage(ctx, operations.ReadinessFilter{Profile: "nvidia-a100"})
			if err != nil {
				t.Fatal(err)
			}
			if (len(page) == 1 && page[0].Node == "node-a") != (tc.profile == "nvidia-a100") {
				t.Fatalf("readiness for profile=nvidia-a100 = %d nodes", len(page))
			}
			stale, _, err := c.Operations().FleetReadinessPage(ctx, operations.ReadinessFilter{StaleOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			same, _, err := c.Operations().FleetReadinessPage(ctx, operations.ReadinessFilter{State: tc.state})
			if err != nil {
				t.Fatal(err)
			}
			if (len(stale) == 1) != (tc.state == decision.StateUnknown) || len(same) != 1 {
				t.Fatalf("readiness for stale=true = %d nodes, for state=%s %d", len(stale), tc.state, len(same))
			}
			if tc.report != noReport {
				return
			}
			quick, err := c.BuildDecisionSnapshot(ctx, "node-a", decision.Request{Class: decision.ActionDiagnostic})
			if err != nil {
				t.Fatal(err)
			}
			if quick.ProfileSelection != snapshot.ProfileSelection || profileName(quick.Profile) != profileName(snapshot.Profile) ||
				quick.FirstReportDue != snapshot.FirstReportDue {
				t.Fatalf("health check: selection %q, profile %q, first report due %v", quick.ProfileSelection, profileName(quick.Profile), quick.FirstReportDue)
			}
			sameDecision(t, "health check", decision.Evaluate(quick), got)
			for _, class := range []decision.ActionClass{diagnosticWithAction, decision.ActionSimulate, decision.ActionRemediate, decision.ActionAutonomous} {
				snapshot, err := c.BuildDecisionSnapshot(ctx, "node-a", classRequest(class))
				if err != nil {
					t.Fatal(err)
				}
				blob, err := json.Marshal(snapshot)
				if err != nil {
					t.Fatal(err)
				}
				if snapshot.ProfileSelection != "" || snapshot.Profile != nil || snapshot.FirstReportDue ||
					strings.Contains(string(blob), "profile_selection") || strings.Contains(string(blob), "first_report_due") {
					t.Errorf("%q: selection %q, profile %q, first report due %v", class, snapshot.ProfileSelection, profileName(snapshot.Profile), snapshot.FirstReportDue)
				}
				if got := decision.Evaluate(snapshot); got.State != decision.StateUnknown {
					t.Errorf("%q: %s %v, want Unknown", class, got.State, got.ReasonCodes)
				}
			}
		})
	}
}

// previewPolicy is a candidate without a profile.
const previewPolicy = `
apiVersion: kubeneuron.io/v1alpha1
kind: GPURemediationPolicy
metadata:
  name: ecc-dbe-reset
spec:
  match:
    class: ecc-dbe
  playbookRef: reset-device
`

// previewH100Profile is a candidate whose profile selects the nodes labelled
// pool=h100.
const previewH100Profile = `
apiVersion: kubeneuron.io/v1alpha1
kind: AcceleratorRuntimeProfile
metadata:
  name: nvidia-h100
spec:
  nodeSelector:
    matchLabels:
      pool: h100
  vendor: nvidia
  profileDigest: sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
  driverVersion: "550.54.15"
  runtimeVersion: dcgm-3.3.5
  maxReportAge: 5m
  allowedActions:
    - action: reset-device
      scopes: [physical-device]
      requireVerifiedUnpartitionedTopology: true
`

// findDelta is the delta of node among deltas, nil for none.
func findDelta(deltas []operations.NodeDecisionDelta, node string) *operations.NodeDecisionDelta {
	for i := range deltas {
		if deltas[i].Node == node {
			return &deltas[i]
		}
	}
	return nil
}

// observedOnly says whether a decision is that of a node that no profile
// selects: observed only, with ProfileMismatch.
func observedOnly(r decision.Result) bool {
	return r.State == decision.StateObservedOnly && len(r.ReasonCodes) == 1 && r.ReasonCodes[0] == decision.ReasonProfileMismatch
}

// The preview of a candidate, through the controller's own snapshot builder,
// takes a GPU node that never reported and that no profile selects. A
// candidate with no profile leaves it unchanged, observed only; one whose
// profile selects it shows its decision change, waiting for the first report
// that the profile asks for, as for a node that reported, and not said to
// wait for it on its own. Before, such a node made every preview fail as one
// whose inventory is incomplete. A GPU node that one profile selects and that
// has not reported still does, and the error says what to check.
func TestTheCandidatePreviewOfAGPUNodeThatNeverReported(t *testing.T) {
	ctx := context.Background()
	c, st := newLabeledRuntimeContractController(t, fleetPlatform{
		labels: map[string]map[string]string{"gpu-a": {"pool": "a100"}, "gpu-b": {"pool": "a100"}, "gpu-n": {"pool": "h100"}, "cpu-a": {"pool": "cpu"}},
		signs:  map[string][]string{"gpu-n": {"nvidia.com/gpu.present"}, "gpu-b": {"nvidia.com/gpu.present"}},
	})
	now := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	gpus := []types.GPUInfo{{Index: 0, UUID: "GPU-n"}}
	for _, node := range []*types.Node{
		{Name: "gpu-a", UID: "node-uid", AgentLastSeen: now},
		{Name: "gpu-n", UID: "gpu-n-uid", AgentLastSeen: now, GPUs: gpus},
		{Name: "cpu-a", UID: "cpu-uid", AgentLastSeen: now},
	} {
		if err := st.UpsertNode(ctx, node); err != nil {
			t.Fatal(err)
		}
	}
	report := runtimeContractReport("gpu-a", "node-uid", now)
	if err := st.UpsertAcceleratorReport(ctx, &report); err != nil {
		t.Fatal(err)
	}
	preview := func(key, content string) (*operations.PolicyImpactPreview, error) {
		t.Helper()
		candidate, _, err := c.Operations().CreateCandidate(ctx, "alice", operations.CandidateUpload{Content: []byte(content), IdempotencyKey: key})
		if err != nil {
			t.Fatal(err)
		}
		got, _, err := c.Operations().CreatePreview(ctx, "alice", candidate.ID, key+"-preview")
		return got, err
	}

	got, err := preview("policy", previewPolicy)
	if err != nil {
		t.Fatalf("policy preview with a GPU node that no profile selects: %v", err)
	}
	if n := findDelta(got.Unchanged, "gpu-n"); n == nil || !observedOnly(n.Before) || !observedOnly(n.After) {
		t.Fatalf("gpu-n is not unchanged ObservedOnly: %#v", got)
	}

	got, err = preview("profile", previewH100Profile)
	if err != nil {
		t.Fatalf("profile preview with a GPU node that no profile selects: %v", err)
	}
	n := findDelta(got.ChangedObservedOnly, "gpu-n")
	if n == nil || !observedOnly(n.Before) || n.After.State != decision.StateUnknown || n.After.HumanSummary != "Unknown: EvidenceStale" || n.RuntimeContractImpact == nil {
		t.Fatalf("gpu-n does not change from ObservedOnly to Unknown: %#v", got)
	}
	if impact := n.RuntimeContractImpact; impact.Vendor != types.AcceleratorVendorNVIDIA ||
		impact.StaticSelection != operations.RuntimeContractStaticSelectionExact || impact.CandidateProfileName != "nvidia-h100" ||
		impact.PostDeployAttestation != operations.RuntimeContractAttestationFreshRequired ||
		impact.AfterDecisionEvidence != operations.RuntimeContractAfterEvidenceCandidateProfileNoReport {
		t.Fatalf("gpu-n runtime contract impact = %#v", impact)
	}
	if cpu := findDelta(got.Unchanged, "cpu-a"); cpu == nil || cpu.Before.State != decision.StateNotApplicable || cpu.After.State != decision.StateNotApplicable {
		t.Fatalf("cpu-a is not unchanged NotApplicable: %#v", got)
	}

	if err := st.UpsertNode(ctx, &types.Node{Name: "gpu-b", UID: "gpu-b-uid", AgentLastSeen: now, GPUs: []types.GPUInfo{{Index: 0, UUID: "GPU-b"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := preview("selected", previewPolicy); !errors.Is(err, operations.ErrIncompleteInventory) ||
		!strings.Contains(err.Error(), "node gpu-b has no current evidence, so the preview cannot say what the candidate changes on it. Readiness of the node says: Unknown: EvidenceStale — a runtime profile selects this node; its agent has not sent the first accelerator report yet") {
		t.Fatalf("preview with a GPU node that a profile selects and that has not reported = %v, want it refused for gpu-b", err)
	}
}

// The preview of a candidate, through the controller's own snapshot builder,
// takes a GPU node whose profile was removed: no profile selects it any more,
// and the last report its agent sent, while one did, is old. A candidate with
// no profile leaves it unchanged, observed only; one whose profile selects it
// shows its decision change, waiting for the report that the profile asks
// for. Before, such a node made every preview fail as one whose inventory is
// incomplete once its report was old. A node that a profile selects and whose
// report is old still does.
func TestTheCandidatePreviewOfAGPUNodeWhoseProfileWasRemoved(t *testing.T) {
	ctx := context.Background()
	c, st := newLabeledRuntimeContractController(t, fleetPlatform{
		labels: map[string]map[string]string{"gpu-a": {"pool": "a100"}, "gpu-s": {"pool": "a100"}, "gpu-r": {"pool": "h100"}},
		signs:  map[string][]string{"gpu-r": {"nvidia.com/gpu.present"}},
	})
	now := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	for _, node := range []*types.Node{
		{Name: "gpu-a", UID: "node-uid", AgentLastSeen: now},
		{Name: "gpu-r", UID: "gpu-r-uid", AgentLastSeen: now, GPUs: []types.GPUInfo{{Index: 0, UUID: "GPU-r"}}},
	} {
		if err := st.UpsertNode(ctx, node); err != nil {
			t.Fatal(err)
		}
	}
	report := func(node, uid string, observed time.Time) {
		t.Helper()
		r := runtimeContractReport(node, uid, observed)
		if err := st.UpsertAcceleratorReport(ctx, &r); err != nil {
			t.Fatal(err)
		}
	}
	report("gpu-a", "node-uid", now)
	report("gpu-r", "gpu-r-uid", now.Add(-time.Hour))
	preview := func(key, content string) (*operations.PolicyImpactPreview, error) {
		t.Helper()
		candidate, _, err := c.Operations().CreateCandidate(ctx, "alice", operations.CandidateUpload{Content: []byte(content), IdempotencyKey: key})
		if err != nil {
			t.Fatal(err)
		}
		got, _, err := c.Operations().CreatePreview(ctx, "alice", candidate.ID, key+"-preview")
		return got, err
	}

	got, err := preview("policy", previewPolicy)
	if err != nil {
		t.Fatalf("policy preview with a GPU node whose profile was removed: %v", err)
	}
	if n := findDelta(got.Unchanged, "gpu-r"); n == nil || !observedOnly(n.Before) || !observedOnly(n.After) {
		t.Fatalf("gpu-r is not unchanged ObservedOnly: %#v", got)
	}

	got, err = preview("profile", previewH100Profile)
	if err != nil {
		t.Fatalf("profile preview with a GPU node whose profile was removed: %v", err)
	}
	n := findDelta(got.ChangedObservedOnly, "gpu-r")
	if n == nil || !observedOnly(n.Before) || n.After.State != decision.StateUnknown || n.RuntimeContractImpact == nil ||
		n.RuntimeContractImpact.AfterDecisionEvidence != operations.RuntimeContractAfterEvidenceCandidateProfileNoReport {
		t.Fatalf("gpu-r does not change from ObservedOnly to waiting for the candidate profile's report: %#v", got)
	}

	if err := st.UpsertNode(ctx, &types.Node{Name: "gpu-s", UID: "gpu-s-uid", AgentLastSeen: now}); err != nil {
		t.Fatal(err)
	}
	report("gpu-s", "gpu-s-uid", now.Add(-time.Hour))
	if _, err := preview("selected", previewPolicy); !errors.Is(err, operations.ErrIncompleteInventory) ||
		!strings.Contains(err.Error(), "node gpu-s has no current evidence, so the preview cannot say what the candidate changes on it. Readiness of the node says: Unknown: EvidenceStale") {
		t.Fatalf("preview with a GPU node that a profile selects and whose report is old = %v, want it refused for gpu-s", err)
	}
}

// profileName is the name of a snapshot's profile, empty for none.
func profileName(profile *config.AcceleratorRuntimeProfile) string {
	if profile == nil {
		return ""
	}
	return profile.Name
}

// cpuTopologyPlatform is a signPlatform that also reads a node's advertised
// resources.
type cpuTopologyPlatform struct {
	signPlatform
	capacity map[string]int64
}

func (p *cpuTopologyPlatform) NodeResources(context.Context, string) (topology.Resources, bool, error) {
	return topology.Resources{Source: topology.ResourceSourceNode, Capacity: p.capacity, Allocatable: p.capacity}, true, nil
}

// classificationsCounted is the sum of the topology classification counter
// over every layout and verdict.
func classificationsCounted() float64 {
	var sum float64
	for _, layout := range topology.Topologies() {
		for _, result := range []topology.DeviceActions{topology.DeviceActionsEligible, topology.DeviceActionsRefused, topology.DeviceActionsNotApplicable} {
			sum += testutil.ToFloat64(metrics.TopologyClassifications.WithLabelValues(string(layout), string(result)))
		}
	}
	return sum
}

// The device topology of a node with no accelerator detected, as readiness
// finds it NotApplicable, is none with device actions not applicable, and it
// is not counted as a classification. A node that shows a GPU its agent does
// not see is classified, refused and counted as before.
func TestTheTopologyOfANodeWithNoAcceleratorDetectedIsNone(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		signs    []string
		capacity map[string]int64
		topology topology.Topology
		actions  topology.DeviceActions
		counted  float64
	}{
		{"cpu node", nil, map[string]int64{"cpu": 4}, topology.TopologyNone, topology.DeviceActionsNotApplicable, 0},
		{"gpu node whose agent sees none", []string{"nvidia.com/gpu"}, map[string]int64{"cpu": 4, "nvidia.com/gpu": 1}, topology.TopologyUnknown, topology.DeviceActionsRefused, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plat := &cpuTopologyPlatform{signPlatform: *signsPlatform(true, nil, tc.signs...), capacity: tc.capacity}
			c, st := newLabeledRuntimeContractController(t, plat)
			if err := st.UpsertNode(ctx, &types.Node{Name: "node-a", UID: "node-a-uid", AgentLastSeen: time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
			before := classificationsCounted()
			got, err := c.BuildTopologyClassification(ctx, "node-a")
			if err != nil {
				t.Fatal(err)
			}
			if got.Topology != tc.topology || got.DeviceActions != tc.actions || got.Eligible() {
				t.Fatalf("topology = %s / %s %v", got.Topology, got.DeviceActions, got.Reasons)
			}
			if tc.topology == topology.TopologyNone && (len(got.Reasons) != 1 || got.Reasons[0] != topology.ReasonNoAccelerators) {
				t.Fatalf("reasons = %v", got.Reasons)
			}
			if counted := classificationsCounted() - before; counted != tc.counted {
				t.Fatalf("counted %v classifications, want %v", counted, tc.counted)
			}
			snapshot, err := c.BuildDecisionSnapshot(ctx, "node-a", decision.Request{Class: decision.ActionObserve})
			if err != nil {
				t.Fatal(err)
			}
			if notApplicable := decision.Evaluate(snapshot).State == decision.StateNotApplicable; notApplicable != (tc.topology == topology.TopologyNone) {
				t.Fatalf("readiness NotApplicable = %v for topology %s", notApplicable, got.Topology)
			}
		})
	}
}
