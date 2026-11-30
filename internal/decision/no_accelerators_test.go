// SPDX-License-Identifier: Apache-2.0

package decision

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A node with no accelerator detected has nothing to assess when it is
// observed: NotApplicable, with no required action, and it permits nothing.
// Any other request on it finds no evidence, exactly as before, and so does
// observing a node the builder found nothing out about. A stop, and an agent
// that does not report, still come first, so a node whose agent is silent is
// never taken for a node without GPUs.
func TestANodeWithNoAcceleratorDetectedIsNotApplicable(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	const explanation = "no GPUs detected on this node: its agent reports none, and the node advertises no accelerator resources or labels, " +
		"so there is nothing to assess here. If the node has a GPU, check that its driver and device plugin are installed"
	cpu := func(request Request, presence AcceleratorPresence) Snapshot {
		s := testSnapshot(now)
		s.Node.Name, s.Node.UID, s.Node.Labels = "cpu-a", "uid-cpu-a", map[string]string{"pool": "cpu"}
		s.Report, s.Profile, s.AcceleratorPresence, s.Request = nil, nil, presence, request
		return s
	}
	for _, request := range []Request{{}, {Class: ActionObserve}} {
		got := Evaluate(cpu(request, AcceleratorPresenceNone))
		if got.State != StateNotApplicable || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonNoAccelerators}) ||
			len(got.RequiredActions) != 0 || len(got.AllowedActions) != 0 || got.Permitted() {
			t.Errorf("%q: %s %v %v %v, permitted %v", request.Class, got.State, got.ReasonCodes, got.RequiredActions, got.AllowedActions, got.Permitted())
		}
		if got.Explanation != explanation || got.HumanSummary != "NotApplicable: NoAccelerators — "+explanation {
			t.Errorf("%q explains %q / %q", request.Class, got.Explanation, got.HumanSummary)
		}
	}

	reset := Request{
		Class: ActionRemediate, AcceleratorAction: types.AcceleratorActionResetDevice,
		Scope: types.AcceleratorScopePhysicalDevice, TargetDeviceID: "GPU-a",
	}
	simulate, autonomous := reset, reset
	simulate.Class, autonomous.Class = ActionSimulate, ActionAutonomous
	for _, request := range []Request{{Class: ActionDiagnostic}, reset, simulate, autonomous} {
		got, before := Evaluate(cpu(request, AcceleratorPresenceNone)), Evaluate(cpu(request, ""))
		if !reflect.DeepEqual(got, before) {
			t.Errorf("%q reads the presence:\n got %#v\nwant %#v", request.Class, got, before)
		}
		if got.State != StateUnknown || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonEvidenceStale}) {
			t.Errorf("%q: %s %v, want Unknown EvidenceStale", request.Class, got.State, got.ReasonCodes)
		}
	}

	got := Evaluate(cpu(Request{Class: ActionObserve}, ""))
	if got.State != StateUnknown || got.HumanSummary != "Unknown: EvidenceStale" || got.Explanation != "" {
		t.Errorf("observing without a presence: %s %q %q", got.State, got.HumanSummary, got.Explanation)
	}

	s := cpu(Request{Class: ActionObserve}, AcceleratorPresenceNone)
	s.Node.AgentLastSeen = now.Add(-11 * time.Minute)
	got = Evaluate(s)
	if got.State != StateUnknown || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonNoHealthyAgent}) ||
		got.Explanation != "the agent on this node has not reported since 2026-11-29T11:49:00Z. Check the agent pod on this node and its log" {
		t.Errorf("silent agent: %s %v %q", got.State, got.ReasonCodes, got.Explanation)
	}
	s.Node.AgentLastSeen = time.Time{}
	got = Evaluate(s)
	if got.State != StateUnknown || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonNoHealthyAgent}) ||
		got.Explanation != "no KubeNeuron agent runs on this node. Check that the agent DaemonSet has a pod on it: "+
			"its node selector and tolerations decide where the agent runs" {
		t.Errorf("no agent: %s %v %q", got.State, got.ReasonCodes, got.Explanation)
	}

	s = cpu(Request{Class: ActionObserve}, AcceleratorPresenceNone)
	s.GlobalPaused = true
	if got := Evaluate(s); got.State != StateBlocked || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonEmergencyStopActive}) {
		t.Errorf("paused: %s %v", got.State, got.ReasonCodes)
	}

	// A report is read as a report, whatever the presence says.
	s = testSnapshot(now)
	s.Request = Request{Class: ActionObserve}
	withReport := Evaluate(s)
	s.AcceleratorPresence = AcceleratorPresenceNone
	if got := Evaluate(s); !reflect.DeepEqual(got, withReport) || got.State != StateEligible {
		t.Errorf("a report beside the presence: %s %v, want %s", got.State, got.ReasonCodes, withReport.State)
	}
}

// What the decision says of an agent that does not report is for observing
// the node; any other request says what it said before.
func TestTheAgentIsExplainedOnlyWhenObserving(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	for _, request := range []Request{{}, {Class: ActionObserve}, {Class: ActionDiagnostic}, {Class: ActionSimulate}, {Class: ActionRemediate}, {Class: ActionAutonomous}} {
		s := testSnapshot(now)
		s.Request, s.Node.AgentLastSeen = request, now.Add(-time.Hour)
		got := Evaluate(s)
		explained := strings.HasPrefix(got.Explanation, "the agent on this node has not reported since 2026-11-29T11:00:00Z.")
		if got.State != StateUnknown || explained != observing(request) {
			t.Errorf("%q: %s %q", request.Class, got.State, got.HumanSummary)
		}
		if !observing(request) && got.HumanSummary != "Unknown: NoHealthyAgent" {
			t.Errorf("%q summary = %q, want it unchanged", request.Class, got.HumanSummary)
		}
	}
}

// Of every state, only Eligible permits the requested operation.
func TestOnlyEligibleIsPermitted(t *testing.T) {
	if want := []State{StateEligible, StateObservedOnly, StateBlocked, StateUnknown, StateNotApplicable}; !reflect.DeepEqual(States, want) {
		t.Fatalf("States = %v, want %v", States, want)
	}
	for _, state := range States {
		if got := (Result{State: state}).Permitted(); got != (state == StateEligible) {
			t.Errorf("%s permitted = %v", state, got)
		}
		if !state.Valid() {
			t.Errorf("%s is not valid", state)
		}
	}
	for _, state := range []State{"", "Bogus", "notapplicable"} {
		if (Result{State: state}).Permitted() || state.Valid() {
			t.Errorf("%q is permitted or valid", state)
		}
	}
}
