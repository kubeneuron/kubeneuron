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

// On a node whose GPUs cannot be reset, as on the cloud VMs tested so far, a Quick health
// check is queued, and a reset is still refused.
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
}
