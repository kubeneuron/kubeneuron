// SPDX-License-Identifier: Apache-2.0

package operations

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/internal/owntext"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/internal/topology"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A node whose record carries the controller's "gone" mark is refused by
// every route that judges one node, before any builder reads its record; a
// node registered again under a new UID is judged again.
func TestRoutesThatJudgeOneNodeRefuseAGoneNode(t *testing.T) {
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	now := time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)
	var built []string
	var incidents int
	mgr := New(Options{
		Resources: st,
		Workflow:  st,
		Now:       func() time.Time { return now },
		BuildSnapshot: func(_ context.Context, node string, request decision.Request) (decision.Snapshot, error) {
			built = append(built, "snapshot/"+node)
			return operationSnapshot(now, request), nil
		},
		BuildTopology: func(_ context.Context, node string) (topology.Classification, error) {
			built = append(built, "topology/"+node)
			return topology.Classification{Node: node}, nil
		},
		BuildRuntimeContractCoverage: func(_ context.Context, node string, vendor types.AcceleratorVendor) (config.RuntimeContractCoverage, error) {
			built = append(built, "coverage/"+node)
			return coverageFixture(now, node, vendor, coverageReportFor(now, node)), nil
		},
		CreateIncident: func(_ context.Context, signal types.Signal) (*types.Incident, error) {
			incidents++
			return &types.Incident{ID: "incident-1", Target: signal.Target, Class: signal.Class}, nil
		},
	})
	if err := st.UpsertAgentRegistration(ctx, &types.Node{Name: "gpu-a", UID: "node-uid", AgentLastSeen: now}); err != nil {
		t.Fatal(err)
	}
	simulate := func(key string) (*RemediationSimulation, error) {
		simulation, _, err := mgr.CreateSimulation(ctx, "alice", SimulationRequest{
			Node: "gpu-a", DeviceID: "GPU-a", Action: types.AcceleratorActionResetDevice,
			Scope: types.AcceleratorScopePhysicalDevice, Class: types.ClassECCDBE,
			Rationale: "gone node", IdempotencyKey: key,
		})
		return simulation, err
	}
	// A simulation made while the node was live.
	earlier, err := simulate("before")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MarkAgentNodeDeleted(ctx, "gpu-a", "node-uid", now); err != nil {
		t.Fatal(err)
	}
	built = nil

	routes := map[string]func() error{
		"readiness": func() error { _, err := mgr.NodeReadiness(ctx, "gpu-a"); return err },
		"readiness with topology": func() error {
			_, err := mgr.NodeReadinessWithTopology(ctx, "gpu-a")
			return err
		},
		"topology": func() error { _, err := mgr.NodeTopology(ctx, "gpu-a"); return err },
		"runtime contract": func() error {
			_, err := mgr.NodeRuntimeContractCoverage(ctx, "gpu-a", types.AcceleratorVendorNVIDIA)
			return err
		},
		"health check": func() error {
			_, _, err := mgr.CreateHealthCheck(ctx, "alice", HealthCheckRequest{Node: "gpu-a", Profile: HealthCheckQuick, Reason: "verify", IdempotencyKey: "check"})
			return err
		},
		"simulation": func() error { _, err := simulate("after"); return err },
		"incident from simulation": func() error {
			_, err := mgr.CreateIncidentFromSimulation(ctx, "alice", earlier.ID, "open it", 0)
			return err
		},
	}
	for name, route := range routes {
		err := route()
		if !errors.Is(err, ErrNodeGone) || !owntext.Is(err) {
			t.Fatalf("%s on a gone node = %v, want own ErrNodeGone", name, err)
		}
		if want := `node "gpu-a" is gone: Kubernetes deleted its Node object`; err.Error() != want {
			t.Fatalf("%s refusal = %q, want %q", name, err, want)
		}
	}
	if len(built) != 0 || incidents != 0 {
		t.Fatalf("builders ran for a gone node: %v, incidents opened: %d", built, incidents)
	}

	// The same name registered again under a new UID is a live node.
	if err := st.UpsertAgentRegistration(ctx, &types.Node{Name: "gpu-a", UID: "new-uid", AgentLastSeen: now, GPUs: []types.GPUInfo{{Index: 0, UUID: "GPU-a"}}}); err != nil {
		t.Fatal(err)
	}
	for name, route := range routes {
		if err := route(); errors.Is(err, ErrNodeGone) {
			t.Fatalf("%s on a re-registered node = %v", name, err)
		}
	}
	if incidents != 1 || !strings.Contains(strings.Join(built, " "), "snapshot/gpu-a") {
		t.Fatalf("re-registered node: builders %v, incidents %d", built, incidents)
	}
}
