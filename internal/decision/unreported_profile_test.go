// SPDX-License-Identifier: Apache-2.0

package decision

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A GPU node that never reported, and that no AcceleratorRuntimeProfile
// selects or more than one does, is observed only when it is observed or
// diagnosed: its agent sends no report until one profile selects it. It has
// the reason, required action and explanation of such a node that reported,
// and it permits nothing. Any other request on it finds no evidence, exactly
// as before, and so does observing a node that one profile selects, or that the
// builder found nothing out about: that node's first report is due. A stop,
// and an agent that does not report, still come first.
func TestAGPUNodeThatNoProfileSelectsWaitsForAProfile(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	gpu := func(request Request, selection ProfileSelection) Snapshot {
		s := testSnapshot(now)
		s.Node.GPUs = []types.GPUInfo{{Index: 0, UUID: "GPU-a"}}
		s.Report, s.Profile, s.ProfileSelection, s.Request = nil, nil, selection, request
		return s
	}
	for _, request := range []Request{{}, {Class: ActionObserve}, {Class: ActionDiagnostic}} {
		for _, selection := range []ProfileSelection{ProfileSelectionNone, ProfileSelectionAmbiguous} {
			got := Evaluate(gpu(request, selection))
			if got.State != StateObservedOnly || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonProfileMismatch}) ||
				!reflect.DeepEqual(got.RequiredActions, []string{"review_runtime_profile"}) || len(got.AllowedActions) != 0 || got.Permitted() {
				t.Errorf("%q, %q: %s %v %v %v, permitted %v", request.Class, selection, got.State, got.ReasonCodes, got.RequiredActions, got.AllowedActions, got.Permitted())
			}
			reported := testSnapshot(now)
			reported.Profile, reported.ProfileSelection, reported.Request = nil, selection, request
			if want := Evaluate(reported); got.HumanSummary != want.HumanSummary || got.Explanation != want.Explanation || got.Explanation == "" {
				t.Errorf("%q, %q explains %q, want %q as a node that reported", request.Class, selection, got.HumanSummary, want.HumanSummary)
			}
		}
	}

	reset := Request{
		Class: ActionRemediate, AcceleratorAction: types.AcceleratorActionResetDevice,
		Scope: types.AcceleratorScopePhysicalDevice, TargetDeviceID: "GPU-a",
	}
	simulate, autonomous := reset, reset
	simulate.Class, autonomous.Class = ActionSimulate, ActionAutonomous
	for _, request := range []Request{reset, simulate, autonomous} {
		before := Evaluate(gpu(request, ""))
		if before.State != StateUnknown || !reflect.DeepEqual(before.ReasonCodes, []ReasonCode{ReasonEvidenceStale}) {
			t.Errorf("%q: %s %v, want Unknown EvidenceStale", request.Class, before.State, before.ReasonCodes)
		}
		for _, selection := range []ProfileSelection{ProfileSelectionNone, ProfileSelectionAmbiguous} {
			if got := Evaluate(gpu(request, selection)); !reflect.DeepEqual(got, before) {
				t.Errorf("%q reads the selection %q:\n got %#v\nwant %#v", request.Class, selection, got, before)
			}
		}
	}

	observe := Request{Class: ActionObserve}
	if got := Evaluate(gpu(observe, "")); got.State != StateUnknown || got.HumanSummary != "Unknown: EvidenceStale" {
		t.Errorf("observing a node one profile selects: %s %q", got.State, got.HumanSummary)
	}
	s := gpu(observe, ProfileSelectionNone)
	s.Profile = testSnapshot(now).Profile
	if got := Evaluate(s); got.State != StateUnknown || got.HumanSummary != "Unknown: EvidenceStale" {
		t.Errorf("observing a node with a profile: %s %q", got.State, got.HumanSummary)
	}

	s = gpu(observe, ProfileSelectionNone)
	s.Node.AgentLastSeen = now.Add(-11 * time.Minute)
	if got := Evaluate(s); got.State != StateUnknown || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonNoHealthyAgent}) {
		t.Errorf("silent agent: %s %v", got.State, got.ReasonCodes)
	}
	s = gpu(observe, ProfileSelectionNone)
	s.GlobalPaused = true
	if got := Evaluate(s); got.State != StateBlocked || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonEmergencyStopActive}) {
		t.Errorf("paused: %s %v", got.State, got.ReasonCodes)
	}
}

// A GPU node that one AcceleratorRuntimeProfile selects and that never
// reported still has no evidence when it is observed, and its explanation
// says that its first report is due and what to check if it does not come,
// and so does a Quick or Extended health check on it. Only such a node is
// said to wait for it: not one whose report is stale, not one whose report a
// preview withholds from a candidate profile, and not to any other request.
func TestAGPUNodeThatAProfileSelectsWaitsForItsFirstReport(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	due := func(request Request) Snapshot {
		s := testSnapshot(now)
		s.Node.GPUs = []types.GPUInfo{{Index: 0, UUID: "GPU-a"}}
		s.Report, s.FirstReportDue, s.Request = nil, true, request
		return s
	}
	const said = "a runtime profile selects this node; its agent has not sent the first accelerator report yet. " +
		"If this does not change in a few minutes, check the agent pod on this node and its log"
	for _, request := range []Request{{}, {Class: ActionObserve}, {Class: ActionDiagnostic}} {
		got := Evaluate(due(request))
		if got.State != StateUnknown || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonEvidenceStale}) ||
			!reflect.DeepEqual(got.RequiredActions, []string{"refresh_evidence"}) || len(got.AllowedActions) != 0 || got.Permitted() {
			t.Errorf("%q: %s %v %v %v, permitted %v", request.Class, got.State, got.ReasonCodes, got.RequiredActions, got.AllowedActions, got.Permitted())
		}
		if got.Explanation != said || got.HumanSummary != "Unknown: EvidenceStale — "+said {
			t.Errorf("%q explains %q", request.Class, got.HumanSummary)
		}
	}

	observe := Request{Class: ActionObserve}
	withheld := due(observe)
	withheld.FirstReportDue = false
	if got := Evaluate(withheld); got.State != StateUnknown || got.HumanSummary != "Unknown: EvidenceStale" {
		t.Errorf("a profile whose report is withheld: %s %q", got.State, got.HumanSummary)
	}
	stale := testSnapshot(now)
	stale.Report.ObservedAt = now.Add(-time.Hour)
	stale.FirstReportDue, stale.Request = true, observe
	if got := Evaluate(stale); got.State != StateUnknown || strings.Contains(got.HumanSummary, "first accelerator report") ||
		!strings.HasPrefix(got.HumanSummary, "Unknown: EvidenceStale — the last accelerator report from this node's agent is from ") {
		t.Errorf("a stale report: %s %q", got.State, got.HumanSummary)
	}

	reset := Request{
		Class: ActionRemediate, AcceleratorAction: types.AcceleratorActionResetDevice,
		Scope: types.AcceleratorScopePhysicalDevice, TargetDeviceID: "GPU-a",
	}
	simulate, autonomous := reset, reset
	simulate.Class, autonomous.Class = ActionSimulate, ActionAutonomous
	for _, request := range []Request{collectDiagnostics, reset, simulate, autonomous} {
		before := due(request)
		before.FirstReportDue = false
		if got, want := Evaluate(due(request)), Evaluate(before); !reflect.DeepEqual(got, want) || got.Explanation != "" {
			t.Errorf("%q reads FirstReportDue:\n got %#v\nwant %#v", request.Class, got, want)
		}
	}

	s := due(observe)
	s.Node.AgentLastSeen = now.Add(-11 * time.Minute)
	if got := Evaluate(s); !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonNoHealthyAgent}) ||
		!strings.HasPrefix(got.Explanation, "the agent on this node has not reported since ") {
		t.Errorf("silent agent: %v %q", got.ReasonCodes, got.Explanation)
	}
}
