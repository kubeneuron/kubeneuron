// SPDX-License-Identifier: Apache-2.0

package decision

import (
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// TestSimulationOfANeuronDeviceIsNotPermitted: an AWS Neuron report names its
// devices neuron<N>, not by a GPU UUID, and declares no action, so a simulation
// of an action on one is blocked and cannot open an incident, even under a
// profile that allows the action.
func TestSimulationOfANeuronDeviceIsNotPermitted(t *testing.T) {
	now := time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)
	s := testSnapshot(now)
	s.Profile.Vendor = types.AcceleratorVendorAWS
	s.Profile.AllowedActions = []config.AcceleratorActionPolicy{{
		Action: types.AcceleratorActionResetDevice,
		Scopes: []types.AcceleratorTargetScope{types.AcceleratorScopePhysicalDevice},
	}}
	// The report as the agent sends it for AWS Neuron (internal/agent/neuron.go).
	s.Report.Vendor = types.AcceleratorVendorAWS
	s.Report.Readiness = types.AcceleratorReadinessObserved
	s.Report.TopologySafety = types.AcceleratorTopologyUnknown
	s.Report.Devices = []types.AgentAcceleratorDevice{{ID: "neuron0", Kind: types.AcceleratorDevicePhysical, Family: types.AcceleratorFamilyNeuron}}
	s.Report.Capabilities = []types.AgentAcceleratorCapability{}
	s.Request = Request{
		Class: ActionSimulate, AcceleratorAction: types.AcceleratorActionResetDevice,
		Scope: types.AcceleratorScopePhysicalDevice, TargetDeviceID: "neuron0",
	}
	if result := Evaluate(s); result.Permitted() {
		t.Fatalf("result = %#v, want a simulation that is not permitted", result)
	}
}
