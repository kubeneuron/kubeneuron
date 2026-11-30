// SPDX-License-Identifier: Apache-2.0

package operations

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A node with no accelerator detected is NotApplicable in the fleet, not
// Unknown and not stale, and the preview of a candidate policy or profile
// counts it as unchanged: with no report, no candidate profile can select
// it. A node whose evidence is missing still fails the preview closed.
func TestANodeWithNoAcceleratorDetectedInReadinessAndPreview(t *testing.T) {
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	gpuEvidenceMissing := false
	mgr := New(Options{
		Resources: st,
		Workflow:  st,
		Now:       func() time.Time { return now },
		BuildSnapshot: func(_ context.Context, node string, request decision.Request) (decision.Snapshot, error) {
			s := operationSnapshot(now, request)
			if node == "gpu-a" {
				if gpuEvidenceMissing {
					s.Report = nil
				}
				return s, nil
			}
			s.Node = types.Node{Name: node, UID: node + "-uid", Labels: map[string]string{"pool": "cpu"}, AgentLastSeen: now.Add(-time.Minute)}
			s.Report, s.Profile = nil, nil
			if request.Class == decision.ActionObserve {
				s.AcceleratorPresence = decision.AcceleratorPresenceNone
			}
			return s, nil
		},
		ListNodes: func(context.Context) ([]*types.Node, error) {
			return []*types.Node{{Name: "cpu-a"}, {Name: "gpu-a"}}, nil
		},
	})
	ctx := context.Background()
	for _, tc := range []struct {
		filter ReadinessFilter
		want   string
	}{
		{ReadinessFilter{Limit: 10}, "cpu-a,gpu-a"},
		{ReadinessFilter{State: decision.StateNotApplicable, Limit: 10}, "cpu-a"},
		{ReadinessFilter{State: decision.StateUnknown, Limit: 10}, ""},
		{ReadinessFilter{State: decision.StateEligible, Limit: 10}, "gpu-a"},
		{ReadinessFilter{StaleOnly: true, Limit: 10}, ""},
	} {
		page, _, err := mgr.FleetReadinessPage(ctx, tc.filter)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, item := range page {
			names = append(names, item.Node)
		}
		if got := strings.Join(names, ","); got != tc.want {
			t.Errorf("fleet readiness %+v lists %q, want %q", tc.filter, got, tc.want)
		}
	}

	for _, tc := range []struct{ key, content string }{
		{"cpu-policy", `
apiVersion: kubeneuron.io/v1alpha1
kind: GPURemediationPolicy
metadata:
  name: ecc-dbe-reset
spec:
  match:
    class: ecc-dbe
  playbookRef: reset-device
`},
		{"cpu-profile", previewProfileHeader + previewProfileYAML("nvidia-a100", "a100", liveProfileDigest, "550.54.15", "profile-uid", 1) +
			previewProfileYAML("cpu-pool", "cpu", changedProfileDigest, "550.54.15", "cpu-profile-uid", 1)},
	} {
		candidate := uploadPreviewCandidate(t, mgr, tc.key, tc.content)
		preview, _, err := mgr.CreatePreview(ctx, "alice", candidate.ID, tc.key+"-preview")
		if err != nil {
			t.Fatalf("%s: %v", tc.key, err)
		}
		var cpu *NodeDecisionDelta
		for i := range preview.Unchanged {
			if preview.Unchanged[i].Node == "cpu-a" {
				cpu = &preview.Unchanged[i]
			}
		}
		if cpu == nil || cpu.Before.State != decision.StateNotApplicable || cpu.After.State != decision.StateNotApplicable || cpu.Changed {
			t.Fatalf("%s: cpu-a is not unchanged NotApplicable: %#v", tc.key, preview)
		}
	}

	gpuEvidenceMissing = true
	candidate := uploadPreviewCandidate(t, mgr, "missing-evidence", previewProfileHeader+previewProfileYAML("nvidia-a100", "a100", liveProfileDigest, "550.54.15", "profile-uid", 1))
	if _, _, err := mgr.CreatePreview(ctx, "alice", candidate.ID, "missing-evidence-preview"); !errors.Is(err, ErrIncompleteInventory) ||
		!strings.Contains(err.Error(), "node gpu-a has no current evidence, so the preview cannot say what the candidate changes on it. Readiness of the node says: Unknown: EvidenceStale") {
		t.Fatalf("preview with missing evidence = %v, want it refused for gpu-a", err)
	}
}

// A node with no accelerator detected whose agent no longer reports is
// NotApplicable in the fleet as well: not Unknown and not stale, and the
// evaluator metrics count it as NotApplicable, not as evidence held for
// NoHealthyAgent. A GPU node whose agent no longer reports still is.
func TestANodeWithNoAcceleratorDetectedWhoseAgentIsSilentInTheFleet(t *testing.T) {
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	seen := now.Add(-time.Hour)
	gpuSilent := false
	mgr := New(Options{
		Resources: st,
		Workflow:  st,
		Now:       func() time.Time { return now },
		BuildSnapshot: func(_ context.Context, node string, request decision.Request) (decision.Snapshot, error) {
			s := operationSnapshot(now, request)
			if node == "gpu-a" {
				if gpuSilent {
					s.Node.AgentLastSeen = seen
				}
				return s, nil
			}
			s.Node = types.Node{Name: node, UID: node + "-uid", Labels: map[string]string{"pool": "cpu"}, AgentLastSeen: seen}
			s.Report, s.Profile = nil, nil
			if request.Class == decision.ActionObserve {
				s.AcceleratorPresence, s.AgentSilentSince = decision.AcceleratorPresenceNone, seen
			}
			return s, nil
		},
		ListNodes: func(context.Context) ([]*types.Node, error) {
			return []*types.Node{{Name: "cpu-a"}, {Name: "gpu-a"}}, nil
		},
	})
	ctx := context.Background()
	notApplicable := testutil.ToFloat64(metrics.DecisionEvaluations.WithLabelValues("readiness", string(decision.StateNotApplicable)))
	noAgent := testutil.ToFloat64(metrics.DecisionEvidenceStale.WithLabelValues("readiness", string(decision.ReasonNoHealthyAgent)))
	for _, tc := range []struct {
		filter ReadinessFilter
		want   string
	}{
		{ReadinessFilter{Limit: 10}, "cpu-a,gpu-a"},
		{ReadinessFilter{State: decision.StateNotApplicable, Limit: 10}, "cpu-a"},
		{ReadinessFilter{State: decision.StateUnknown, Limit: 10}, ""},
		{ReadinessFilter{StaleOnly: true, Limit: 10}, ""},
	} {
		page, _, err := mgr.FleetReadinessPage(ctx, tc.filter)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, item := range page {
			names = append(names, item.Node)
		}
		if got := strings.Join(names, ","); got != tc.want {
			t.Errorf("fleet readiness %+v lists %q, want %q", tc.filter, got, tc.want)
		}
	}
	if got := testutil.ToFloat64(metrics.DecisionEvaluations.WithLabelValues("readiness", string(decision.StateNotApplicable))) - notApplicable; got != 4 {
		t.Errorf("NotApplicable readiness evaluations grew by %v, want 4", got)
	}
	if got := testutil.ToFloat64(metrics.DecisionEvidenceStale.WithLabelValues("readiness", string(decision.ReasonNoHealthyAgent))) - noAgent; got != 0 {
		t.Errorf("NoHealthyAgent readiness evaluations grew by %v, want 0", got)
	}

	gpuSilent = true
	page, _, err := mgr.FleetReadinessPage(ctx, ReadinessFilter{State: decision.StateUnknown, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 1 || page[0].Node != "gpu-a" || page[0].Decision.ReasonCodes[0] != decision.ReasonNoHealthyAgent {
		t.Fatalf("fleet readiness state=Unknown with a silent GPU node = %#v", page)
	}
	if got := testutil.ToFloat64(metrics.DecisionEvidenceStale.WithLabelValues("readiness", string(decision.ReasonNoHealthyAgent))) - noAgent; got != 1 {
		t.Errorf("NoHealthyAgent readiness evaluations grew by %v, want 1", got)
	}
}
