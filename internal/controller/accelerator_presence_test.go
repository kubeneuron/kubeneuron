// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/internal/operations"
	"github.com/kubeneuron/kubeneuron/internal/platform"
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
// captured for readiness as one with no accelerator detected. Every other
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

	for _, class := range []decision.ActionClass{"", decision.ActionDiagnostic, decision.ActionSimulate, decision.ActionRemediate, decision.ActionAutonomous} {
		snapshot, err := c.BuildDecisionSnapshot(ctx, "cpu-a", decision.Request{Class: class})
		if err != nil {
			t.Fatal(err)
		}
		blob, err := json.Marshal(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		if snapshot.AcceleratorPresence != "" || strings.Contains(string(blob), "accelerator_presence") || plat.signCalls != 1 {
			t.Errorf("%q: presence %q, %d reads", class, snapshot.AcceleratorPresence, plat.signCalls)
		}
		if got := decision.Evaluate(snapshot); got.State != decision.StateUnknown {
			t.Errorf("%q: %s %v, want Unknown", class, got.State, got.ReasonCodes)
		}
	}
}

// A node that shows an accelerator, or that reported before, and a node the
// platform cannot tell about, keep their evidence missing, as before. A
// failed read does not fail the capture. A node that the agent registered a
// GPU on is captured as such (see
// TestTheReadinessSnapshotOfAGPUNodeThatNeverReported).
func TestTheReadinessSnapshotOfANodeThatMayHaveAccelerators(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name   string
		plat   platform.Platform
		report bool
	}{
		{"advertises a device resource", signsPlatform(true, nil, "nvidia.com/gpu"), false},
		{"carries a GPU label", signsPlatform(true, nil, "nvidia.com/gpu.present"), false},
		{"read fails", signsPlatform(false, errors.New("apiserver unavailable")), false},
		{"not found", signsPlatform(false, nil), false},
		{"platform cannot tell", &labelingPlatform{labels: map[string]string{"pool": "cpu"}, found: true}, false},
		{"reported before", signsPlatform(true, nil), true},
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
	if _, err := preview("gpu"); !errors.Is(err, operations.ErrIncompleteInventory) || !strings.Contains(err.Error(), "node gpu-b: Unknown: EvidenceStale") {
		t.Fatalf("preview with a GPU node that has not reported = %v, want it refused for gpu-b", err)
	}
}

// A GPU node that never reported is captured for readiness with what selects
// it for the vendor of the GPUs its agent registered, the question its agent
// asks before its first report, read from the node's live labels. No
// profile, or two, and it is observed only, as such a node that reported;
// one, and the snapshot names it and says that the node's first report is
// due: its evidence is missing, as before, and the explanation says what to
// check if it does not come. The evidence of a node with GPUs of no known
// vendor, and of a node that reported, is missing as before, unexplained.
// Every other request is captured as before.
func TestTheReadinessSnapshotOfAGPUNodeThatNeverReported(t *testing.T) {
	other := runtimeContractProfile()
	other.Name, other.NodeSelector, other.ProfileUID = "nvidia-any", map[string]string{"gpu": "nvidia"}, "profile-uid-any"
	nvidia := []types.GPUInfo{{Index: 0, UUID: "GPU-a", Model: "NVIDIA A100-SXM4-80GB"}}
	for _, tc := range []struct {
		name      string
		labels    map[string]string
		gpus      []types.GPUInfo
		report    bool
		selection decision.ProfileSelection
		profile   string
		state     decision.State
		reason    decision.ReasonCode
		says      string
	}{
		{"no profile selects the node", map[string]string{"pool": "h100"}, nvidia, false,
			decision.ProfileSelectionNone, "", decision.StateObservedOnly, decision.ReasonProfileMismatch, "no AcceleratorRuntimeProfile selects this node"},
		{"two profiles select the node", map[string]string{"pool": "a100", "gpu": "nvidia"}, nvidia, false,
			decision.ProfileSelectionAmbiguous, "", decision.StateObservedOnly, decision.ReasonProfileMismatch, "more than one AcceleratorRuntimeProfile selects this node"},
		{"one profile selects the node", map[string]string{"pool": "a100"}, nvidia, false,
			"", "nvidia-a100", decision.StateUnknown, decision.ReasonEvidenceStale, "a runtime profile selects this node; its agent has not sent the first accelerator report yet"},
		{"GPUs of no known vendor", map[string]string{"pool": "h100"}, []types.GPUInfo{{Index: 0, UUID: "dev-0", Model: "Gaudi 3"}}, false,
			"", "", decision.StateUnknown, decision.ReasonEvidenceStale, ""},
		{"no profile selects a node that reported", map[string]string{"pool": "h100"}, nvidia, true,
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
			if tc.report {
				report := runtimeContractReport("node-a", "node-a-uid", now.Add(-time.Hour))
				if err := st.UpsertAcceleratorReport(ctx, &report); err != nil {
					t.Fatal(err)
				}
			}
			snapshot, err := c.BuildDecisionSnapshot(ctx, "node-a", decision.Request{Class: decision.ActionObserve})
			if err != nil {
				t.Fatal(err)
			}
			if snapshot.ProfileSelection != tc.selection || profileName(snapshot.Profile) != tc.profile || snapshot.FirstReportDue != (tc.profile != "") ||
				snapshot.AcceleratorPresence != "" || (snapshot.Report != nil) != tc.report {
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
			if tc.report {
				return
			}
			for _, class := range []decision.ActionClass{decision.ActionDiagnostic, decision.ActionSimulate, decision.ActionRemediate, decision.ActionAutonomous} {
				snapshot, err := c.BuildDecisionSnapshot(ctx, "node-a", decision.Request{Class: class})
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

// The preview of a candidate, through the controller's own snapshot builder,
// takes a GPU node that never reported and that no profile selects. A
// candidate with no profile leaves it unchanged, observed only; one whose
// profile selects it shows its decision change, waiting for the first report
// that the profile asks for, as for a node that reported, and not said to
// wait for it on its own. Before, such a node made every preview fail as one
// whose inventory is incomplete. A GPU node that one profile selects and that
// has not reported still does, and the error says what to check.
func TestTheCandidatePreviewOfAGPUNodeThatNeverReported(t *testing.T) {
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
	const profile = `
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
	find := func(deltas []operations.NodeDecisionDelta, node string) *operations.NodeDecisionDelta {
		for i := range deltas {
			if deltas[i].Node == node {
				return &deltas[i]
			}
		}
		return nil
	}
	observedOnly := func(r decision.Result) bool {
		return r.State == decision.StateObservedOnly && len(r.ReasonCodes) == 1 && r.ReasonCodes[0] == decision.ReasonProfileMismatch
	}

	got, err := preview("policy", policy)
	if err != nil {
		t.Fatalf("policy preview with a GPU node that no profile selects: %v", err)
	}
	if n := find(got.Unchanged, "gpu-n"); n == nil || !observedOnly(n.Before) || !observedOnly(n.After) {
		t.Fatalf("gpu-n is not unchanged ObservedOnly: %#v", got)
	}

	got, err = preview("profile", profile)
	if err != nil {
		t.Fatalf("profile preview with a GPU node that no profile selects: %v", err)
	}
	n := find(got.ChangedObservedOnly, "gpu-n")
	if n == nil || !observedOnly(n.Before) || n.After.State != decision.StateUnknown || n.After.HumanSummary != "Unknown: EvidenceStale" || n.RuntimeContractImpact == nil {
		t.Fatalf("gpu-n does not change from ObservedOnly to Unknown: %#v", got)
	}
	if impact := n.RuntimeContractImpact; impact.Vendor != types.AcceleratorVendorNVIDIA ||
		impact.StaticSelection != operations.RuntimeContractStaticSelectionExact || impact.CandidateProfileName != "nvidia-h100" ||
		impact.PostDeployAttestation != operations.RuntimeContractAttestationFreshRequired ||
		impact.AfterDecisionEvidence != operations.RuntimeContractAfterEvidenceCandidateProfileNoReport {
		t.Fatalf("gpu-n runtime contract impact = %#v", impact)
	}
	if cpu := find(got.Unchanged, "cpu-a"); cpu == nil || cpu.Before.State != decision.StateNotApplicable || cpu.After.State != decision.StateNotApplicable {
		t.Fatalf("cpu-a is not unchanged NotApplicable: %#v", got)
	}

	if err := st.UpsertNode(ctx, &types.Node{Name: "gpu-b", UID: "gpu-b-uid", AgentLastSeen: now, GPUs: []types.GPUInfo{{Index: 0, UUID: "GPU-b"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := preview("selected", policy); !errors.Is(err, operations.ErrIncompleteInventory) ||
		!strings.Contains(err.Error(), "node gpu-b: Unknown: EvidenceStale — a runtime profile selects this node; its agent has not sent the first accelerator report yet") {
		t.Fatalf("preview with a GPU node that a profile selects and that has not reported = %v, want it refused for gpu-b", err)
	}
}

// profileName is the name of a snapshot's profile, empty for none.
func profileName(profile *config.AcceleratorRuntimeProfile) string {
	if profile == nil {
		return ""
	}
	return profile.Name
}
