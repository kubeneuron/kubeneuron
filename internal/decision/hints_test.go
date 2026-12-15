// SPDX-License-Identifier: Apache-2.0

package decision

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// persistenceSnapshot is a node that readiness observes, whose GPUs have the
// given persistence modes, "" for a mode the report does not give.
func persistenceSnapshot(now time.Time, modes ...string) Snapshot {
	s := testSnapshot(now)
	s.Request = Request{}
	s.Report.Devices = nil
	for i, mode := range modes {
		attributes := map[string]string{types.DeviceAttributeNVIDIAGPUIndex: string(rune('0' + i))}
		if mode != "" {
			attributes[types.DeviceAttributeNVIDIAPersistenceMode] = mode
		}
		s.Report.Devices = append(s.Report.Devices, types.AgentAcceleratorDevice{
			ID: "GPU-" + string(rune('a'+i)), Kind: types.AcceleratorDevicePhysical, Family: types.AcceleratorFamilyGPU,
			Attributes: attributes,
		})
	}
	return s
}

func hintCodes(hints []Hint) []HintCode {
	var codes []HintCode
	for _, hint := range hints {
		codes = append(codes, hint.Code)
	}
	return codes
}

// The hint is there only where DCGM answered the agent and a GPU has
// persistence mode off, and it changes nothing in the decision.
func TestPersistenceModeOffHint(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	on, off := types.PersistenceModeEnabled, types.PersistenceModeDisabled
	for _, tc := range []struct {
		name   string
		modes  []string
		change func(*Snapshot)
		gpus   string
	}{
		{name: "off", modes: []string{off}, gpus: "GPU 0"},
		{name: "on", modes: []string{on}},
		{name: "not read", modes: []string{""}},
		{name: "an agent that does not report it", modes: []string{"", ""}},
		{name: "a value the controller does not know", modes: []string{"Disabled"}},
		{name: "off on one of two", modes: []string{on, off}, gpus: "GPU 1"},
		{name: "off on two", modes: []string{off, on, off}, gpus: "GPUs 0 and 2"},
		{name: "off on three, listed out of order", modes: []string{off, off, on, off}, change: func(s *Snapshot) {
			s.Report.Devices[0], s.Report.Devices[3] = s.Report.Devices[3], s.Report.Devices[0]
		}, gpus: "GPUs 0, 1 and 3"},
		{name: "a GPU without an index is not named", modes: []string{off, off}, change: func(s *Snapshot) {
			delete(s.Report.Devices[0].Attributes, types.DeviceAttributeNVIDIAGPUIndex)
		}, gpus: "GPU 1"},
		{name: "only GPUs without an index", modes: []string{off}, change: func(s *Snapshot) {
			s.Report.Devices[0].Attributes[types.DeviceAttributeNVIDIAGPUIndex] = "GPU-a"
		}},
		{name: "a partition", modes: []string{off}, change: func(s *Snapshot) {
			s.Report.Devices[0].Kind = types.AcceleratorDevicePartition
		}},
		{name: "degraded only for the reset", modes: []string{off}, change: func(s *Snapshot) {
			s.Report.Readiness = types.AcceleratorReadinessDegraded
			s.Report.ReadinessReasons = []string{noPCIReset}
		}, gpus: "GPU 0"},
		{name: "no DCGM client", modes: []string{off}, change: func(s *Snapshot) {
			s.Report.Readiness = types.AcceleratorReadinessDegraded
			s.Report.ReadinessReasons = []string{noPCIReset, types.ReasonDCGMNotAvailable}
		}},
		{name: "DCGM attestation unavailable", modes: []string{off}, change: func(s *Snapshot) {
			s.Report.Readiness = types.AcceleratorReadinessDegraded
			s.Report.ReadinessReasons = []string{noPCIReset, types.ReasonDCGMAttestationUnavailable}
		}},
		{name: "DCGM probe failed", modes: []string{off}, change: func(s *Snapshot) {
			s.Report.Readiness = types.AcceleratorReadinessDegraded
			s.Report.ReadinessReasons = []string{types.ReasonDCGMVersionProbeFailed}
		}},
		{name: "runtime not attested", modes: []string{off}, change: func(s *Snapshot) {
			s.Report.Readiness = types.AcceleratorReadinessDegraded
			s.Report.ReadinessReasons = []string{types.ReasonRuntimeNotAttested}
		}},
		{name: "not ready", modes: []string{off}, change: func(s *Snapshot) {
			s.Report.Readiness = types.AcceleratorReadinessNotReady
			s.Report.ReadinessReasons = []string{"NVIDIA preflight did not establish a ready runtime"}
		}},
		{name: "stale report", modes: []string{off}, change: func(s *Snapshot) { s.Report.ObservedAt = now.Add(-time.Hour) }},
		{name: "agent not seen", modes: []string{off}, change: func(s *Snapshot) { s.Node.AgentLastSeen = now.Add(-time.Hour) }},
		{name: "permission for node-level actions missing", modes: []string{off}, change: func(s *Snapshot) {
			s.NodeLevelDenial, s.HostToolingDisabled = "OperatorPermissionRequired", true
		}},
		{name: "no report", modes: []string{off}, change: func(s *Snapshot) { s.Report = nil }},
		{name: "another vendor", modes: []string{off}, change: func(s *Snapshot) { s.Report.Vendor = types.AcceleratorVendorAMD }},
		{name: "no profile selects the node", modes: []string{off}, change: func(s *Snapshot) { s.Profile = nil }, gpus: "GPU 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := persistenceSnapshot(now, tc.modes...)
			if tc.change != nil {
				tc.change(&s)
			}
			before := Evaluate(s)
			hints := Hints(s)
			if tc.gpus == "" {
				if hints != nil {
					t.Fatalf("Hints() = %+v, want none", hints)
				}
				return
			}
			if !reflect.DeepEqual(hintCodes(hints), []HintCode{HintPersistenceModeOff}) {
				t.Fatalf("Hints() = %+v, want %s", hints, HintPersistenceModeOff)
			}
			if want := "persistence mode is off on " + tc.gpus + "."; !strings.HasPrefix(hints[0].Text, want) {
				t.Fatalf("hint text = %q, want it to begin %q", hints[0].Text, want)
			}
			if strings.Contains(hints[0].Text, "GPU-") {
				t.Fatalf("hint text names a GPU by UUID: %q", hints[0].Text)
			}
			if after := Evaluate(s); !reflect.DeepEqual(before, after) {
				t.Fatalf("Evaluate() changed beside a hint:\n%+v\n%+v", before, after)
			}
		})
	}
}

// The same report with and without the attribute gets the same decision: an
// agent that reports persistence mode changes no state, reason or summary.
func TestPersistenceModeLeavesTheDecisionAsItWas(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	for _, request := range []Request{{}, {Class: ActionDiagnostic}, testSnapshot(now).Request} {
		without := persistenceSnapshot(now, "")
		without.Request = request
		with := persistenceSnapshot(now, types.PersistenceModeDisabled)
		with.Request = request
		got, want := Evaluate(with), Evaluate(without)
		got.EvidenceRefs, want.EvidenceRefs = nil, nil
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("request %+v: decision with persistence mode off\n%+v\nwant\n%+v", request, got, want)
		}
	}
}

func TestHintJSON(t *testing.T) {
	raw, err := json.Marshal(Hint{Code: HintPersistenceModeOff, Text: "t"})
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"code":"PersistenceModeOff","text":"t"}` {
		t.Fatalf("hint JSON = %s", raw)
	}
}
