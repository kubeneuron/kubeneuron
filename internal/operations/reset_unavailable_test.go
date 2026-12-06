// SPDX-License-Identifier: Apache-2.0

package operations

import (
	"context"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// On a node whose GPUs cannot be reset, because the guest has no PCI reset for
// the device, a Quick health check is queued, a reset is still refused, and the node's
// readiness is observed only, in the fleet and in a candidate preview.
func TestHealthCheckRunsWhereTheGPUCannotBeReset(t *testing.T) {
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	now := time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)
	mgr := New(Options{
		Resources: st,
		Workflow:  st,
		Now:       func() time.Time { return now },
		BuildSnapshot: func(_ context.Context, _ string, request decision.Request) (decision.Snapshot, error) {
			s := operationSnapshot(now, request)
			report := *s.Report
			report.Readiness = types.AcceleratorReadinessDegraded
			report.ReadinessReasons = []string{types.ReasonPrefixResetUnavailable + "the kernel exposes no PCI reset for device 0000:00:1e.0"}
			report.Capabilities = nil
			s.Report = &report
			return s, nil
		},
		ListNodes: func(context.Context) ([]*types.Node, error) { return []*types.Node{{Name: "gpu-a"}}, nil },
	})
	ctx := context.Background()
	run, _, err := mgr.CreateHealthCheck(ctx, "alice", HealthCheckRequest{
		Node: "gpu-a", Profile: HealthCheckQuick, Reason: "check a cloud VM", IdempotencyKey: "resetless-quick",
	})
	if err != nil || run.State != "queued" || run.ActionID == "" {
		t.Fatalf("Quick health check = %#v err=%v, want queued", run, err)
	}
	simulation, _, err := mgr.CreateSimulation(ctx, "alice", SimulationRequest{
		Node: "gpu-a", DeviceID: "GPU-a", Action: types.AcceleratorActionResetDevice,
		Scope: types.AcceleratorScopePhysicalDevice, Class: types.ClassECCDBE,
		Rationale: "a reset on a cloud VM", IdempotencyKey: "resetless-reset",
	})
	if err != nil {
		t.Fatal(err)
	}
	if simulation.Decision.Permitted() || len(simulation.Decision.ReasonCodes) != 1 ||
		simulation.Decision.ReasonCodes[0] != decision.ReasonResetUnavailable {
		t.Fatalf("reset simulation = %s %v, want Blocked [ResetUnavailable]", simulation.Decision.State, simulation.Decision.ReasonCodes)
	}
	// Its readiness is observed only, with the reason, and the fleet lists
	// it there rather than among the blocked nodes.
	readiness, err := mgr.NodeReadiness(ctx, "gpu-a")
	if err != nil {
		t.Fatal(err)
	}
	if readiness.Decision.State != decision.StateObservedOnly || len(readiness.Decision.ReasonCodes) != 1 ||
		readiness.Decision.ReasonCodes[0] != decision.ReasonResetUnavailable {
		t.Fatalf("readiness = %s %v, want ObservedOnly [ResetUnavailable]", readiness.Decision.State, readiness.Decision.ReasonCodes)
	}
	for state, want := range map[decision.State]int{decision.StateObservedOnly: 1, decision.StateBlocked: 0} {
		page, _, err := mgr.FleetReadinessPage(ctx, ReadinessFilter{State: state, Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		if len(page) != want {
			t.Fatalf("fleet readiness in %s lists %d nodes, want %d", state, len(page), want)
		}
	}
	// A candidate preview counts it neither as newly blocked nor as newly
	// eligible: a policy leaves it as it is, and a profile, which needs a fresh
	// report, changes a decision that was observed only.
	for _, tc := range []struct {
		key, content, bucket string
	}{
		{"resetless-policy", `
apiVersion: kubeneuron.io/v1alpha1
kind: GPURemediationPolicy
metadata:
  name: ecc-dbe-reset
spec:
  match:
    class: ecc-dbe
  playbookRef: reset-device
`, "unchanged"},
		{"resetless-profile", previewProfileHeader + previewProfileYAML("nvidia-a100", "a100", liveProfileDigest, "550.54.15", "profile-uid", 1), "changed_observed_only"},
	} {
		candidate := uploadPreviewCandidate(t, mgr, tc.key, tc.content)
		preview, _, err := mgr.CreatePreview(ctx, "alice", candidate.ID, tc.key+"-preview")
		if err != nil {
			t.Fatal(err)
		}
		bucket, delta := singleDelta(t, preview)
		if bucket != tc.bucket || delta.Before.State != decision.StateObservedOnly {
			t.Fatalf("%s: preview puts the node in %s: %s -> %s, want %s from ObservedOnly", tc.key, bucket, delta.Before.State, delta.After.State, tc.bucket)
		}
	}
}
