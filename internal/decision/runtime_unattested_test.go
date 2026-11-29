// SPDX-License-Identifier: Apache-2.0

package decision

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// An agent with no DCGM client attests no runtime version and says that DCGM
// is not available to it. Its node's runtime is then not ready, whatever is
// asked, rather than unsupported by the profile; a version the agent attested
// and the profile does not pin is still unsupported.
func TestAnUnattestedRuntimeIsNotReadyRatherThanUnsupported(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	// What an agent with no dcgmi in its container reports on a node whose
	// GPUs cannot be reset.
	noClient := func(s *Snapshot) {
		s.Report.RuntimeVersion = ""
		s.Report.ReadinessReasons = append(s.Report.ReadinessReasons, types.ReasonDCGMNotAvailable)
	}
	requests := map[string]Request{
		"observe":    {Class: ActionObserve},
		"diagnostic": {Class: ActionDiagnostic},
		"reset": {
			Class: ActionSimulate, AcceleratorAction: types.AcceleratorActionResetDevice,
			Scope: types.AcceleratorScopePhysicalDevice, TargetDeviceID: "GPU-a",
		},
	}
	for _, tc := range []struct {
		name    string
		change  func(*Snapshot)
		reasons []ReasonCode
	}{
		{"no DCGM client on a node whose GPUs cannot be reset", noClient, []ReasonCode{ReasonRuntimeNotReady}},
		{"no DCGM prober on a node whose GPUs cannot be reset", func(s *Snapshot) {
			s.Report.RuntimeVersion = ""
			s.Report.ReadinessReasons = append(s.Report.ReadinessReasons, types.ReasonDCGMAttestationUnavailable)
		}, []ReasonCode{ReasonRuntimeNotReady}},
		{"no DCGM client on a node whose GPUs can be reset", func(s *Snapshot) {
			s.Report.RuntimeVersion = ""
			s.Report.ReadinessReasons = []string{
				types.ReasonDCGMNotAvailable,
				"NVIDIA runtime is not attested by matching local DCGM version and discovery probes", types.ReasonDCGMAttestationUnavailable,
			}
		}, []ReasonCode{ReasonRuntimeNotReady}},
		{"the DCGM version probe failed", func(s *Snapshot) {
			s.Report.RuntimeVersion = ""
			s.Report.ReadinessReasons = append(s.Report.ReadinessReasons, types.ReasonPrefixDCGMVersionProbe+"timed out")
		}, []ReasonCode{ReasonRuntimeNotReady}},
		{"an attested version the profile does not pin", func(s *Snapshot) {
			s.Report.RuntimeVersion = "dcgm-3.1.0"
			s.Report.ReadinessReasons = append(s.Report.ReadinessReasons,
				`locally attested NVIDIA runtime version "dcgm-3.1.0" from /usr/bin/dcgmi does not match the controller profile "dcgm-3.3.5"`)
		}, []ReasonCode{ReasonDriverUnsupported}},
		{"no runtime version, and DCGM not named", func(s *Snapshot) { s.Report.RuntimeVersion = "" }, []ReasonCode{ReasonDriverUnsupported}},
		{"no DCGM client, and another driver version", func(s *Snapshot) {
			noClient(s)
			s.Report.DriverVersion = "535.104.05"
		}, []ReasonCode{ReasonDriverUnsupported}},
		// The runtime version is checked last: the report's age still counts.
		{"no DCGM client, and older than the profile allows", func(s *Snapshot) {
			noClient(s)
			s.EvidenceMaxAge = time.Hour
			s.Report.ObservedAt = now.Add(-10 * time.Minute)
		}, []ReasonCode{ReasonEvidenceStale}},
	} {
		for name, request := range requests {
			s := resetlessSnapshot(now, request)
			tc.change(&s)
			got := Evaluate(s)
			if got.State != StateBlocked || !reflect.DeepEqual(got.ReasonCodes, tc.reasons) {
				t.Errorf("%s, %s: %s %v, want Blocked %v", tc.name, name, got.State, got.ReasonCodes, tc.reasons)
			}
		}
	}

	s := resetlessSnapshot(now, Request{Class: ActionObserve})
	noClient(&s)
	got := Evaluate(s)
	if !reflect.DeepEqual(got.RequiredActions, []string{"check_node_runtime"}) ||
		!strings.Contains(got.HumanSummary, "RuntimeNotReady — the agent could not confirm the GPU runtime on this node") ||
		!strings.Contains(got.HumanSummary, "DCGM does not answer the agent") {
		t.Fatalf("Observe without a DCGM client explains %q / %v", got.HumanSummary, got.RequiredActions)
	}
}
