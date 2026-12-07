// SPDX-License-Identifier: Apache-2.0

package operations

import (
	"context"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// TestADeviceIDMustBeInTheNodesReport: a simulation, with or without an
// action, and a health check of any profile name a device of the node's
// last accelerator report or none. The ID is trimmed first; another ID is
// refused, not stored as the target.
func TestADeviceIDMustBeInTheNodesReport(t *testing.T) {
	const unknown = `device "GPU-x" is not among the devices in the last accelerator report of node "gpu-a": send a device ID from GET /api/v1/nodes/gpu-a/accelerators`
	for _, tc := range []struct {
		name, device, want, stored string
	}{
		{"reported", "GPU-a", "", "GPU-a"},
		{"reported, with spaces", " GPU-a\t", "", "GPU-a"},
		{"not reported", "GPU-x", unknown, ""},
		{"blank", "  ", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, st, _ := newOperationManager(t)
			defer func() { _ = st.Close() }()
			ctx := context.Background()
			for _, action := range []types.AcceleratorAction{types.AcceleratorActionResetDevice, ""} {
				simulation, _, err := mgr.CreateSimulation(ctx, "alice", SimulationRequest{
					Node: "gpu-a", DeviceID: tc.device, Action: action, Class: types.ClassECCDBE,
					Rationale: "check the device", IdempotencyKey: "simulation-" + string(action),
				})
				if !refusedWith(err, tc.want) {
					t.Fatalf("simulation with action %q: err = %v, want %q", action, err, tc.want)
				}
				if err == nil && simulation.DeviceID != tc.stored {
					t.Fatalf("simulation with action %q stored device %q, want %q", action, simulation.DeviceID, tc.stored)
				}
			}
			for _, profile := range []HealthCheckProfile{HealthCheckPassive, HealthCheckQuick} {
				run, _, err := mgr.CreateHealthCheck(ctx, "alice", HealthCheckRequest{
					Node: "gpu-a", DeviceID: tc.device, Profile: profile, Reason: "check the device", IdempotencyKey: "health-" + string(profile),
				})
				if !refusedWith(err, tc.want) {
					t.Fatalf("%s health check: err = %v, want %q", profile, err, tc.want)
				}
				if err == nil && run.DeviceID != tc.stored {
					t.Fatalf("%s health check stored device %q, want %q", profile, run.DeviceID, tc.stored)
				}
			}
		})
	}
}

func refusedWith(err error, want string) bool {
	if want == "" {
		return err == nil
	}
	return err != nil && err.Error() == want
}

// TestIncidentFromSimulationOfAUUIDReportedTwiceIsRefused: the shipped agent
// never reports a UUID twice, but a list that does gives the UUID no single
// index, so no incident is opened for it.
func TestIncidentFromSimulationOfAUUIDReportedTwiceIsRefused(t *testing.T) {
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
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertAgentRegistration(ctx, &types.Node{Name: "gpu-a", AgentLastSeen: now, GPUs: []types.GPUInfo{{Index: 0, UUID: "GPU-a"}, {Index: 1, UUID: " GPU-a"}}}); err != nil {
		t.Fatal(err)
	}
	resource, err := st.GetOperationalResource(ctx, types.ResourceRemediationSimulation, simulation.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = mgr.CreateIncidentFromSimulation(ctx, "alice", simulation.ID, "approved after review", resource.Version)
	want := `GPU "GPU-a" appears 2 times among the GPUs that the agent of node "gpu-a" reported, so its index is not known: no incident is opened for that GPU`
	if err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %q", err, want)
	}
	if opened != 0 {
		t.Fatalf("incidents opened: %d", opened)
	}
}

// A device on a node that has no accelerator report is refused with a text
// that says there is no report, not that the device is missing from one.
func TestADeviceIDOnANodeWithoutAReportIsRefused(t *testing.T) {
	snapshot := decision.Snapshot{Node: types.Node{Name: "gpu-a"}}
	want := `node "gpu-a" has no accelerator report, so device "GPU-a" cannot be checked: leave device_id out, or send it once the node's agent has reported`
	if err := requireReportedDevice(snapshot, nil, "GPU-a"); err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %q", err, want)
	}
	if err := requireReportedDevice(snapshot, nil, ""); err != nil {
		t.Fatalf("no device: err = %v", err)
	}
}

// A node with reports from two vendors: the snapshot holds one of them, and a
// device of the other is still a device of the node, as the accelerators
// route lists it. A device of neither is refused.
func TestADeviceIDIsLookedUpInEveryReportOfTheNode(t *testing.T) {
	mgr, st, now := newOperationManager(t)
	defer func() { _ = st.Close() }()
	ctx := context.Background()
	for _, report := range []*types.AgentAcceleratorReport{
		twoVendorReport(types.AcceleratorVendorNVIDIA, "GPU-a", now),
		twoVendorReport(types.AcceleratorVendorAMD, "AMD-b", now),
	} {
		if err := st.UpsertAcceleratorReport(ctx, report); err != nil {
			t.Fatal(err)
		}
	}
	const unknown = `device "GPU-x" is not among the devices in the last accelerator report of node "gpu-a": send a device ID from GET /api/v1/nodes/gpu-a/accelerators`
	for _, tc := range []struct{ device, want string }{
		{"GPU-a", ""},
		{"AMD-b", ""},
		{"GPU-x", unknown},
	} {
		simulation, _, err := mgr.CreateSimulation(ctx, "alice", SimulationRequest{
			Node: "gpu-a", DeviceID: tc.device, Class: types.ClassECCDBE,
			Rationale: "check the device", IdempotencyKey: "simulation-" + tc.device,
		})
		if !refusedWith(err, tc.want) {
			t.Fatalf("simulation of %q: err = %v, want %q", tc.device, err, tc.want)
		}
		if err == nil && simulation.DeviceID != tc.device {
			t.Fatalf("simulation stored device %q, want %q", simulation.DeviceID, tc.device)
		}
		run, _, err := mgr.CreateHealthCheck(ctx, "alice", HealthCheckRequest{
			Node: "gpu-a", DeviceID: tc.device, Profile: HealthCheckPassive, Reason: "check the device", IdempotencyKey: "health-" + tc.device,
		})
		if !refusedWith(err, tc.want) {
			t.Fatalf("health check of %q: err = %v, want %q", tc.device, err, tc.want)
		}
		if err == nil && run.DeviceID != tc.device {
			t.Fatalf("health check stored device %q, want %q", run.DeviceID, tc.device)
		}
	}
}

// With no report in the snapshot, a report the store holds is enough; with
// none anywhere, the text says the node has no report.
func TestADeviceIDOfAStoredReportIsKnownWithoutTheSnapshotsReport(t *testing.T) {
	snapshot := decision.Snapshot{Node: types.Node{Name: "gpu-a"}}
	stored := []*types.AgentAcceleratorReport{twoVendorReport(types.AcceleratorVendorAMD, "AMD-b", time.Now())}
	if err := requireReportedDevice(snapshot, stored, "AMD-b"); err != nil {
		t.Fatalf("stored report: err = %v", err)
	}
	want := `device "GPU-a" is not among the devices in the last accelerator report of node "gpu-a": send a device ID from GET /api/v1/nodes/gpu-a/accelerators`
	if err := requireReportedDevice(snapshot, stored, "GPU-a"); err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %q", err, want)
	}
}

func twoVendorReport(vendor types.AcceleratorVendor, device string, observedAt time.Time) *types.AgentAcceleratorReport {
	return &types.AgentAcceleratorReport{
		Node: "gpu-a", NodeUID: "node-uid-gpu-a", BootID: "boot-gpu-a", Vendor: vendor,
		ObservedAt: observedAt.UTC(), DriverVersion: "1", RuntimeVersion: "1",
		TopologySafety: types.AcceleratorTopologyVerifiedUnpartitioned,
		Readiness:      types.AcceleratorReadinessReady,
		Devices:        []types.AgentAcceleratorDevice{{ID: device, Kind: types.AcceleratorDevicePhysical, Family: types.AcceleratorFamilyGPU}},
	}
}
