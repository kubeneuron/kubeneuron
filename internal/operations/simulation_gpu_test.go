// SPDX-License-Identifier: Apache-2.0

package operations

import (
	"context"
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// TestIncidentFromSimulationOfAnUnknownGPUIsRefused: a simulation names its
// GPU by UUID only, so an incident is opened only when the node's agent
// reported that UUID, and no incident is opened otherwise.
func TestIncidentFromSimulationOfAnUnknownGPUIsRefused(t *testing.T) {
	mgr, st, now := newOperationManager(t)
	defer func() { _ = st.Close() }()
	ctx := context.Background()
	opened := 0
	mgr.createIncident = func(_ context.Context, signal types.Signal) (*types.Incident, error) {
		opened++
		return &types.Incident{ID: "incident-1", Target: signal.Target, Class: signal.Class}, nil
	}
	simulation, _, err := mgr.CreateSimulation(ctx, "alice", SimulationRequest{
		Node: "gpu-a", DeviceID: "GPU-a", Action: types.AcceleratorActionResetDevice,
		Scope: types.AcceleratorScopePhysicalDevice, Class: types.ClassECCDBE,
		Rationale: "validate the frozen recovery path", IdempotencyKey: "simulation-request",
	})
	if err != nil || !simulation.Decision.Permitted() {
		t.Fatalf("simulation = %#v err=%v", simulation, err)
	}
	create := func() error {
		resource, err := st.GetOperationalResource(ctx, types.ResourceRemediationSimulation, simulation.ID)
		if err != nil {
			t.Fatal(err)
		}
		_, err = mgr.CreateIncidentFromSimulation(ctx, "alice", simulation.ID, "approved after review", resource.Version)
		return err
	}

	if err := create(); err == nil || err.Error() != `node "gpu-a" is not in the inventory, so GPU "GPU-a" cannot be found on it` {
		t.Fatalf("unknown node: err = %v", err)
	}
	if err := st.UpsertAgentRegistration(ctx, &types.Node{Name: "gpu-a", AgentLastSeen: now, GPUs: []types.GPUInfo{{Index: 0, UUID: "GPU-z"}}}); err != nil {
		t.Fatal(err)
	}
	want := `GPU "GPU-a" is not among the GPUs that the agent of node "gpu-a" reported: simulate again with a UUID from GET /api/v1/nodes/gpu-a`
	if err := create(); err == nil || err.Error() != want {
		t.Fatalf("unreported UUID: err = %v, want %q", err, want)
	}
	if opened != 0 {
		t.Fatalf("incidents opened for a GPU the node did not report: %d", opened)
	}
	stored, err := mgr.GetSimulation(ctx, simulation.ID)
	if err != nil || stored.IncidentID != "" {
		t.Fatalf("refused simulation was linked: %#v err=%v", stored, err)
	}
}
