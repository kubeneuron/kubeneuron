// SPDX-License-Identifier: Apache-2.0

package decision

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/topology"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const noPCIReset = types.ReasonPrefixResetUnavailable +
	"GPU 0 cannot be reset: the kernel exposes no PCI reset for device 0000:00:1e.0"

// resetlessSnapshot is a node whose report matches the profile and is
// degraded only because the node offers no reset for its GPU, where the
// guest has no PCI reset for the device.
func resetlessSnapshot(now time.Time, request Request) Snapshot {
	s := testSnapshot(now)
	s.Report.Readiness = types.AcceleratorReadinessDegraded
	s.Report.ReadinessReasons = []string{noPCIReset}
	s.Report.Capabilities = nil
	s.Request = request
	return s
}

// resetlessCase is a change to a reset-less snapshot and the decision a
// diagnostic gets on it.
type resetlessCase struct {
	name    string
	change  func(*Snapshot)
	state   State
	reasons []ReasonCode
}

func resetlessCases(now time.Time) []resetlessCase {
	return []resetlessCase{
		{"only the reset is unavailable", func(*Snapshot) {}, StateEligible, nil},
		{"one target GPU", func(s *Snapshot) { s.Request.TargetDeviceID = "GPU-a" }, StateEligible, nil},
		{"classifier finds the topology eligible", func(s *Snapshot) { s.Topology = eligibleTopology() }, StateEligible, nil},
		{"partition topology withholds the reset", func(s *Snapshot) {
			s.Report.TopologySafety = types.AcceleratorTopologyPartitioned
			s.Report.ReadinessReasons = []string{types.ReasonPrefixResetUnavailable + `partition topology "mig" is not explicitly unpartitioned`}
		}, StateBlocked, []ReasonCode{ReasonTopologyUnqualified}},
		{"unknown topology", func(s *Snapshot) { s.Report.TopologySafety = types.AcceleratorTopologyUnknown }, StateBlocked, []ReasonCode{ReasonTopologyUnqualified}},
		{"classifier refuses the topology", func(s *Snapshot) { s.Topology = refusedTopology() }, StateBlocked, []ReasonCode{ReasonTopologyUnqualified}},
		{"DCGM does not answer", func(s *Snapshot) {
			s.Report.ReadinessReasons = append(s.Report.ReadinessReasons, types.ReasonPrefixDCGMVersionProbe+"no host engine")
		}, StateBlocked, []ReasonCode{ReasonRuntimeNotReady}},
		{"DCGM discovery fails", func(s *Snapshot) {
			s.Report.ReadinessReasons = append(s.Report.ReadinessReasons, types.ReasonPrefixDCGMDiscoveryProbe+"timed out")
		}, StateBlocked, []ReasonCode{ReasonRuntimeNotReady}},
		{"DCGM attestation unavailable", func(s *Snapshot) {
			s.Report.ReadinessReasons = append(s.Report.ReadinessReasons, types.ReasonDCGMAttestationUnavailable)
		}, StateBlocked, []ReasonCode{ReasonRuntimeNotReady}},
		{"DCGM and the driver count different GPUs", func(s *Snapshot) {
			s.Report.ReadinessReasons = append(s.Report.ReadinessReasons, "DCGM discovery found 1 GPUs, nvidia-smi inventory found 2")
		}, StateBlocked, []ReasonCode{ReasonRuntimeNotReady}},
		{"a reason worded otherwise", func(s *Snapshot) {
			s.Report.ReadinessReasons = []string{"physical device reset unavailable: no PCI reset"}
		}, StateBlocked, []ReasonCode{ReasonRuntimeNotReady}},
		{"not ready", func(s *Snapshot) { s.Report.Readiness = types.AcceleratorReadinessNotReady }, StateBlocked, []ReasonCode{ReasonRuntimeNotReady}},
		{"another driver", func(s *Snapshot) { s.Report.DriverVersion = "535.104.05" }, StateBlocked, []ReasonCode{ReasonDriverUnsupported}},
		{"another DCGM", func(s *Snapshot) { s.Report.RuntimeVersion = "dcgm-3.1.0" }, StateBlocked, []ReasonCode{ReasonDriverUnsupported}},
		{"another profile", func(s *Snapshot) { s.Report.ProfileGeneration = 2 }, StateBlocked, []ReasonCode{ReasonProfileMismatch}},
		{"stale report", func(s *Snapshot) { s.Report.ObservedAt = now.Add(-time.Hour) }, StateUnknown, []ReasonCode{ReasonEvidenceStale}},
	}
}

func TestDiagnosticRunsWhereTheGPUCannotBeReset(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	for _, tc := range resetlessCases(now) {
		t.Run(tc.name, func(t *testing.T) {
			checkResetless(t, now, Request{Class: ActionDiagnostic}, tc.change, tc.state, tc.reasons)
		})
	}
}

// Observing a node whose GPUs cannot be reset needs nothing the node lacks:
// where a diagnostic runs, the node is observed only, with the reason, and
// every other case is decided as for the diagnostic.
func TestObservingAResetlessNodeIsObservedOnly(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	for _, class := range []ActionClass{"", ActionObserve} {
		for _, tc := range resetlessCases(now) {
			state, reasons := tc.state, tc.reasons
			if state == StateEligible {
				state, reasons = StateObservedOnly, []ReasonCode{ReasonResetUnavailable}
			}
			t.Run(string(class)+"/"+tc.name, func(t *testing.T) {
				checkResetless(t, now, Request{Class: class}, tc.change, state, reasons)
			})
		}
	}
}

func checkResetless(t *testing.T, now time.Time, request Request, change func(*Snapshot), state State, reasons []ReasonCode) {
	t.Helper()
	s := resetlessSnapshot(now, request)
	change(&s)
	got := Evaluate(s)
	if got.State != state || len(got.ReasonCodes)+len(reasons) != 0 && !reflect.DeepEqual(got.ReasonCodes, reasons) {
		t.Fatalf("Evaluate = %s %v, want %s %v (%s)", got.State, got.ReasonCodes, state, reasons, got.HumanSummary)
	}
}

// No accelerator action is permitted on a report that is not ready, whatever
// the class of the request and whatever the profile allows.
func TestAcceleratorActionsStayBlockedWhereTheGPUCannotBeReset(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	for name, change := range map[string]func(*Snapshot){
		"":                         func(*Snapshot) {},
		" and no DCGM client":      withoutDCGMClient,
		" and no attested version": func(s *Snapshot) { withoutDCGMClient(s); s.Report.RuntimeVersion = "" },
	} {
		blockedWhereTheGPUCannotBeReset(t, now, name, change)
	}
}

func blockedWhereTheGPUCannotBeReset(t *testing.T, now time.Time, shape string, change func(*Snapshot)) {
	t.Helper()
	actions := []types.AcceleratorAction{
		types.AcceleratorActionEvacuateWorkloads, types.AcceleratorActionQuarantineNode,
		types.AcceleratorActionResetDevice, types.AcceleratorActionRestartRuntime,
		types.AcceleratorActionRebootNode, types.AcceleratorActionCollectDiagnostics,
		types.AcceleratorActionVerifyHealth, types.AcceleratorActionReplaceNode,
	}
	scopes := []types.AcceleratorTargetScope{types.AcceleratorScopePhysicalDevice, types.AcceleratorScopeNode}
	eligibleWhenReady := 0
	for _, class := range []ActionClass{ActionRemediate, ActionSimulate, ActionAutonomous, ActionDiagnostic} {
		for _, action := range actions {
			for _, scope := range scopes {
				// The profile allows the action and the agent declares it:
				// only the report's readiness stands in the way.
				s := resetlessSnapshot(now, Request{Class: class, AcceleratorAction: action, Scope: scope, TargetDeviceID: "GPU-a"})
				s.Profile.AllowedActions = []config.AcceleratorActionPolicy{profileAllows(action, scope)}
				s.Report.Capabilities = []types.AgentAcceleratorCapability{{Action: action, Scopes: []types.AcceleratorTargetScope{scope}}}
				change(&s)
				got := Evaluate(s)
				if got.State != StateBlocked || got.Permitted() {
					t.Errorf("%s %s at %s on a reset-less report%s = %s %v, want Blocked", class, action, scope, shape, got.State, got.ReasonCodes)
				}
				readyReport := *s.Report
				readyReport.Readiness = types.AcceleratorReadinessReady
				readyReport.ReadinessReasons = nil
				readyReport.RuntimeVersion = s.Profile.RuntimeVersion
				ready := s
				ready.Report = &readyReport
				if class == ActionRemediate && Evaluate(ready).State == StateEligible {
					eligibleWhenReady++
				}
			}
		}
	}
	// The same requests are permitted on a ready report, so it is the
	// readiness that refuses them above, not the fixture.
	if eligibleWhenReady == 0 {
		t.Fatal("no accelerator action of the table is Eligible on a ready report")
	}
	ready := testSnapshot(now)
	if got := Evaluate(ready); got.State != StateEligible {
		t.Fatalf("reset-device on a ready report = %s %v, want Eligible", got.State, got.ReasonCodes)
	}
}

func TestReadinessOfAResetlessNodeNamesTheReset(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	got := Evaluate(resetlessSnapshot(now, Request{Class: ActionObserve}))
	if got.State != StateObservedOnly || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonResetUnavailable}) {
		t.Fatalf("Observe = %s %v, want ObservedOnly [ResetUnavailable]", got.State, got.ReasonCodes)
	}
	if !reflect.DeepEqual(got.RequiredActions, []string{"replace_node_to_repair"}) ||
		!strings.HasPrefix(got.HumanSummary, "ObservedOnly: ResetUnavailable — the GPUs on this node cannot be reset") ||
		!strings.Contains(got.HumanSummary, "a health check is not refused for this reason") {
		t.Fatalf("Observe explains %q / %v", got.HumanSummary, got.RequiredActions)
	}
	s := resetlessSnapshot(now, Request{Class: ActionObserve})
	s.Report.ReadinessReasons = append(s.Report.ReadinessReasons, types.ReasonDCGMNotAvailable, "something else")
	got = Evaluate(s)
	want := " — the agent could not confirm the GPU runtime on this node: the GPUs cannot be reset; the agent has no DCGM client; " +
		"the agent gives another reason, shown by kubeneuronctl health. Check that the driver and DCGM on the node are the ones " +
		"the node's AcceleratorRuntimeProfile names, then run kubeneuronctl health gpu-a"
	if !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonRuntimeNotReady}) || !strings.HasSuffix(got.HumanSummary, want) ||
		!reflect.DeepEqual(got.RequiredActions, []string{"check_node_runtime"}) {
		t.Fatalf("Observe = %v %q %v", got.ReasonCodes, got.HumanSummary, got.RequiredActions)
	}
}

func profileAllows(action types.AcceleratorAction, scope types.AcceleratorTargetScope) config.AcceleratorActionPolicy {
	return config.AcceleratorActionPolicy{
		Action: action, Scopes: []types.AcceleratorTargetScope{scope},
		RequireVerifiedUnpartitionedTopology: action == types.AcceleratorActionResetDevice,
	}
}

// A reset of a whole GPU on such a node is refused for the reset, not for the
// topology: the classifier refuses it only because the report is not ready.
func TestAWholeDeviceResetWhereTheGPUCannotBeResetNamesTheReset(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		labels map[string]string
		want   ReasonCode
	}{
		{"whole device", nil, ReasonResetUnavailable},
		{"time-sliced", map[string]string{topology.LabelGPUReplicas: "4"}, ReasonTopologyUnqualified},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := resetlessSnapshot(now, Request{
				Class: ActionSimulate, AcceleratorAction: types.AcceleratorActionResetDevice,
				Scope: types.AcceleratorScopePhysicalDevice, TargetDeviceID: "GPU-a",
			})
			s.Profile.AllowedActions = []config.AcceleratorActionPolicy{profileAllows(types.AcceleratorActionResetDevice, types.AcceleratorScopePhysicalDevice)}
			c := topology.Classify(topology.Snapshot{
				Node: s.Node.Name, NodeUID: s.Node.UID, EvaluatedAt: now,
				Resources: topology.Resources{Source: topology.ResourceSourceNode, Capacity: map[string]int64{"nvidia.com/gpu": 1}},
				Labels:    tc.labels,
				Report:    topology.ReportFacts(s.Report),
				DRA:       topology.DRAObservation{State: topology.DRADisabled},
			})
			if c.Eligible() || !c.Has(topology.ReasonReportNotReady) {
				t.Fatalf("classification = %s %v, want refused with ReportNotReady", c.DeviceActions, c.Reasons)
			}
			s.Topology = &c
			if got := Evaluate(s); got.State != StateBlocked || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{tc.want}) {
				t.Fatalf("reset with classification %v = %s %v, want Blocked [%s]", c.Reasons, got.State, got.ReasonCodes, tc.want)
			}
		})
	}
}
