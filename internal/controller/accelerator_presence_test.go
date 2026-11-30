// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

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

// A node that shows an accelerator, that the agent registered a GPU on, or
// that reported before, and a node the platform cannot tell about, keep
// their evidence missing, as before. A failed read does not fail the
// capture.
func TestTheReadinessSnapshotOfANodeThatMayHaveAccelerators(t *testing.T) {
	ctx := context.Background()
	gpus := []types.GPUInfo{{Index: 0, UUID: "GPU-a"}}
	cases := []struct {
		name   string
		plat   platform.Platform
		gpus   []types.GPUInfo
		report bool
	}{
		{"advertises a device resource", signsPlatform(true, nil, "nvidia.com/gpu"), nil, false},
		{"carries a GPU label", signsPlatform(true, nil, "nvidia.com/gpu.present"), nil, false},
		{"read fails", signsPlatform(false, errors.New("apiserver unavailable")), nil, false},
		{"not found", signsPlatform(false, nil), nil, false},
		{"platform cannot tell", &labelingPlatform{labels: map[string]string{"pool": "cpu"}, found: true}, nil, false},
		{"agent registered a GPU", signsPlatform(true, nil), gpus, false},
		{"reported before", signsPlatform(true, nil), nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, st := newLabeledRuntimeContractController(t, tc.plat)
			now := time.Now().UTC()
			if err := st.UpsertNode(ctx, &types.Node{Name: "node-a", UID: "node-a-uid", AgentLastSeen: now, GPUs: tc.gpus}); err != nil {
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
