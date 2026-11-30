// SPDX-License-Identifier: Apache-2.0

package decision

import (
	"reflect"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/topology"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func resetRequest() Request {
	return Request{
		Class: ActionRemediate, AcceleratorAction: types.AcceleratorActionResetDevice,
		Scope: types.AcceleratorScopePhysicalDevice, TargetDeviceID: "GPU-a",
	}
}

// ResetUnavailable is the fact a playbook with a GPU reset is refused on
// before its first step: Evaluate refuses the reset for that reason alone, on
// the agent's answer that the node offers no reset, which will not change on
// its own. Missing, stale or other evidence is not that fact, and neither is
// a reset probe that could not answer.
func TestResetUnavailableIsTheEvaluatorsReasonOnTheEvidenceAlone(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	wholeDevice := func(s *Snapshot) {
		c := topology.Classify(topology.Snapshot{
			Node: s.Node.Name, NodeUID: s.Node.UID, EvaluatedAt: now,
			Resources: topology.Resources{Source: topology.ResourceSourceNode, Capacity: map[string]int64{"nvidia.com/gpu": 1}},
			Report:    topology.ReportFacts(s.Report),
			DRA:       topology.DRAObservation{State: topology.DRADisabled},
		})
		s.Topology = &c
	}
	for _, tc := range []struct {
		name   string
		change func(*Snapshot)
		want   bool
	}{
		{"only the reset is unavailable", func(*Snapshot) {}, true},
		{"and the agent has no DCGM client", noClient, true},
		{"and no DCGM client, with a runtime version", withoutDCGMClient, true},
		{"the kernel lists no usable reset method", func(s *Snapshot) {
			s.Report.ReadinessReasons = []string{types.ReasonPrefixResetUnavailable + "GPU 3 cannot be reset: the kernel lists no usable reset method for PCI device 0000:00:1e.0"}
		}, true},
		{"whole device refused only for the readiness", wholeDevice, true},
		{"classifier finds the topology eligible", func(s *Snapshot) { s.Topology = eligibleTopology() }, true},
		// What decides whether a step may start now is not read.
		{"another incident on the node", func(s *Snapshot) { s.IncidentConflict, s.OwnershipConflict = true, true }, true},
		{"global stop", func(s *Snapshot) { s.EmergencyStop, s.GlobalPaused = true, true }, true},
		{"node paused and a window open", func(s *Snapshot) { s.ChangeFreeze, s.MaintenanceActive = true, true }, true},
		{"outside the destructive selector", func(s *Snapshot) { s.SelectorExcluded = true }, true},
		{"approval not granted", func(s *Snapshot) { s.Request.ApprovalRequired = true }, true},

		{"the reset probe could not enumerate the GPUs", func(s *Snapshot) {
			s.Report.ReadinessReasons = []string{types.ReasonPrefixResetUnavailable + "PCI reset probe could not enumerate GPUs: nvidia-smi timed out"}
		}, false},
		{"the reset probe failed for a GPU", func(s *Snapshot) {
			s.Report.ReadinessReasons = []string{noPCIReset, types.ReasonPrefixResetUnavailable + "PCI reset probe failed for GPU 1: permission denied"}
		}, false},
		{"the reset probe found no GPUs", func(s *Snapshot) {
			s.Report.ReadinessReasons = []string{types.ReasonPrefixResetUnavailable + "PCI reset probe found no GPUs"}
		}, false},
		// Only when the probe said yes once and no once in one preflight.
		{"the adapter did not declare the capability", func(s *Snapshot) {
			s.Report.ReadinessReasons = []string{types.ReasonPrefixResetUnavailable + "adapter did not declare reset capability"}
		}, false},
		{"degraded without a reason", func(s *Snapshot) { s.Report.ReadinessReasons = nil }, false},
		{"the probe's answer without a detail", func(s *Snapshot) {
			s.Report.ReadinessReasons = []string{types.ReasonPrefixResetUnavailable + "GPU 0 cannot be reset: "}
		}, false},
		{"ready report", func(s *Snapshot) {
			s.Report.Readiness, s.Report.ReadinessReasons = types.AcceleratorReadinessReady, nil
		}, false},
		{"not ready", func(s *Snapshot) { s.Report.Readiness = types.AcceleratorReadinessNotReady }, false},
		{"stale report", func(s *Snapshot) { s.Report.ObservedAt = now.Add(-time.Hour) }, false},
		{"older than the evidence age the snapshot asks for", func(s *Snapshot) {
			s.EvidenceMaxAge, s.Report.ObservedAt = time.Minute, now.Add(-2*time.Minute)
		}, false},
		{"no report", func(s *Snapshot) { s.Report = nil }, false},
		{"silent agent", func(s *Snapshot) { s.Node.AgentLastSeen = now.Add(-time.Hour) }, false},
		{"no profile selects the node", func(s *Snapshot) { s.Profile = nil }, false},
		{"another profile", func(s *Snapshot) { s.Report.ProfileGeneration = 2 }, false},
		{"another driver", func(s *Snapshot) { s.Report.DriverVersion = "535.104.05" }, false},
		{"partition topology withholds the reset", func(s *Snapshot) {
			s.Report.TopologySafety = types.AcceleratorTopologyPartitioned
			s.Report.ReadinessReasons = []string{types.ReasonPrefixResetUnavailable + `partition topology "mig" is not explicitly unpartitioned`}
		}, false},
		{"unknown topology", func(s *Snapshot) { s.Report.TopologySafety = types.AcceleratorTopologyUnknown }, false},
		{"classifier refuses the topology", func(s *Snapshot) { s.Topology = refusedTopology() }, false},
		{"DCGM does not answer", func(s *Snapshot) {
			s.Report.ReadinessReasons = append(s.Report.ReadinessReasons, types.ReasonPrefixDCGMVersionProbe+"no host engine")
		}, false},
		{"another reason", func(s *Snapshot) {
			s.Report.ReadinessReasons = append(s.Report.ReadinessReasons, "DCGM discovery found 1 GPUs, nvidia-smi inventory found 2")
		}, false},
		{"a reason worded otherwise", func(s *Snapshot) {
			s.Report.ReadinessReasons = []string{"physical device reset unavailable: no PCI reset"}
		}, false},
		{"observing the node", func(s *Snapshot) { s.Request = Request{Class: ActionObserve} }, false},
		{"a diagnostic", func(s *Snapshot) { s.Request = Request{Class: ActionDiagnostic} }, false},
		{"a node-scoped reset", func(s *Snapshot) { s.Request.Scope = types.AcceleratorScopeNode }, false},
		{"incomplete snapshot", func(s *Snapshot) { s.Node.UID = "" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := resetlessSnapshot(now, resetRequest())
			s.Profile.AllowedActions = []config.AcceleratorActionPolicy{profileAllows(types.AcceleratorActionResetDevice, types.AcceleratorScopePhysicalDevice)}
			tc.change(&s)
			if got := ResetUnavailable(s); got != tc.want {
				t.Fatalf("ResetUnavailable = %v, want %v", got, tc.want)
			}
			if !tc.want {
				return
			}
			// The same evidence with nothing else in the way is what
			// Evaluate refuses the reset for, and only for that.
			s.IncidentConflict, s.OwnershipConflict, s.EmergencyStop, s.GlobalPaused = false, false, false, false
			s.ChangeFreeze, s.MaintenanceActive, s.SelectorExcluded, s.Request.ApprovalRequired = false, false, false, false
			if got := Evaluate(s); got.State != StateBlocked || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonResetUnavailable}) {
				t.Fatalf("Evaluate = %s %v, want Blocked [ResetUnavailable]", got.State, got.ReasonCodes)
			}
		})
	}
}
