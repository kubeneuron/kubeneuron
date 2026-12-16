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
// observed, or when a Quick or Extended health check asks: NotApplicable,
// with no required action, and it permits nothing. Any other request on it
// finds no evidence, exactly as before, and so does
// observing a node the builder found nothing out about. A stop still comes
// first, and a node on which no agent ever registered is never taken for a
// node without GPUs (for one whose agent no longer reports, see
// TestANodeWithNoAcceleratorDetectedWhoseAgentIsSilent).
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
	for _, request := range []Request{{}, {Class: ActionObserve}, {Class: ActionDiagnostic}} {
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
	for _, request := range []Request{collectDiagnostics, reset, simulate, autonomous} {
		got, before := Evaluate(cpu(request, AcceleratorPresenceNone)), Evaluate(cpu(request, ""))
		if !reflect.DeepEqual(got, before) {
			t.Errorf("%q reads the presence:\n got %#v\nwant %#v", request.Class, got, before)
		}
		if got.State != StateUnknown || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonEvidenceStale}) {
			t.Errorf("%q: %s %v, want Unknown EvidenceStale", request.Class, got.State, got.ReasonCodes)
		}
	}

	// Where the builder found nothing out, the agent that registered no GPU
	// is named.
	got := Evaluate(cpu(Request{Class: ActionObserve}, ""))
	if got.State != StateUnknown || got.Explanation != "the agent on this node reports in, but it registered no GPUs and has sent no accelerator report. Check the agent log on this node" {
		t.Errorf("observing without a presence: %s %q %q", got.State, got.HumanSummary, got.Explanation)
	}

	s := cpu(Request{Class: ActionObserve}, AcceleratorPresenceNone)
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

// A node with no accelerator detected whose agent no longer reports is
// NotApplicable all the same when it is observed or a Quick or Extended
// health check asks, from what its agent registered when it last reported,
// and the explanation says when that was.
// Only the node's AgentLastSeen decides, not AgentSilentSince. A node on
// which no agent ever registered, or whose agent registered later than the
// snapshot was taken, still needs an agent that reports, and so does any
// other request on the node: it says what it said before, whatever the
// presence. A stop still comes first.
func TestANodeWithNoAcceleratorDetectedWhoseAgentIsSilent(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	const explanation = "no GPUs detected on this node: when its agent last reported, at 2026-11-29T11:49:00Z, it found none, " +
		"and the node advertises no accelerator resources or labels, so there is nothing to assess here. " +
		"No KubeNeuron agent has reported from this node since then. If you did not remove the agent on purpose, check the agent pod on this node"
	silent := func(request Request, presence AcceleratorPresence) Snapshot {
		s := testSnapshot(now)
		s.Node.Name, s.Node.UID, s.Node.Labels = "cpu-a", "uid-cpu-a", map[string]string{"pool": "cpu"}
		s.Node.AgentLastSeen = now.Add(-11 * time.Minute)
		s.Report, s.Profile, s.AcceleratorPresence, s.Request = nil, nil, presence, request
		if presence == AcceleratorPresenceNone {
			s.AgentSilentSince = s.Node.AgentLastSeen
		}
		return s
	}
	for _, request := range []Request{{}, {Class: ActionObserve}, {Class: ActionDiagnostic}} {
		got := Evaluate(silent(request, AcceleratorPresenceNone))
		if got.State != StateNotApplicable || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonNoAccelerators}) ||
			len(got.RequiredActions) != 0 || len(got.AllowedActions) != 0 || got.Permitted() {
			t.Errorf("%q: %s %v %v %v, permitted %v", request.Class, got.State, got.ReasonCodes, got.RequiredActions, got.AllowedActions, got.Permitted())
		}
		if got.Explanation != explanation || got.HumanSummary != "NotApplicable: NoAccelerators — "+explanation {
			t.Errorf("%q explains %q / %q", request.Class, got.Explanation, got.HumanSummary)
		}
	}
	s := silent(Request{Class: ActionObserve}, AcceleratorPresenceNone)
	s.AgentSilentSince = time.Time{}
	if got, want := Evaluate(s), Evaluate(silent(Request{Class: ActionObserve}, AcceleratorPresenceNone)); !reflect.DeepEqual(got, want) {
		t.Errorf("AgentSilentSince is read:\n got %#v\nwant %#v", got, want)
	}

	reset := Request{
		Class: ActionRemediate, AcceleratorAction: types.AcceleratorActionResetDevice,
		Scope: types.AcceleratorScopePhysicalDevice, TargetDeviceID: "GPU-a",
	}
	simulate, autonomous := reset, reset
	simulate.Class, autonomous.Class = ActionSimulate, ActionAutonomous
	for _, request := range []Request{collectDiagnostics, reset, simulate, autonomous} {
		got, before := Evaluate(silent(request, AcceleratorPresenceNone)), Evaluate(silent(request, ""))
		if !reflect.DeepEqual(got, before) {
			t.Errorf("%q reads the presence:\n got %#v\nwant %#v", request.Class, got, before)
		}
		want := "Unknown: NoHealthyAgent"
		if got.State != StateUnknown || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonNoHealthyAgent}) || got.HumanSummary != want {
			t.Errorf("%q: %s %v %q, want %q", request.Class, got.State, got.ReasonCodes, got.HumanSummary, want)
		}
	}

	got := Evaluate(silent(Request{Class: ActionObserve}, ""))
	if got.State != StateUnknown || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonNoHealthyAgent}) ||
		got.Explanation != "the agent on this node has not reported since 2026-11-29T11:49:00Z. "+
			"If spec.agent.nodeSelector no longer selects this node, no agent runs on it: make the selector match its labels to watch it again. "+
			"Otherwise, check the agent pod on this node and its log" {
		t.Errorf("observing without a presence: %s %v %q", got.State, got.ReasonCodes, got.Explanation)
	}
	for _, seen := range []time.Time{{}, now.Add(time.Minute)} {
		s := silent(Request{Class: ActionObserve}, AcceleratorPresenceNone)
		s.Node.AgentLastSeen = seen
		if got := Evaluate(s); got.State != StateUnknown || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonNoHealthyAgent}) {
			t.Errorf("agent last seen %v: %s %v, want Unknown NoHealthyAgent", seen, got.State, got.ReasonCodes)
		}
	}

	s = silent(Request{Class: ActionObserve}, AcceleratorPresenceNone)
	s.GlobalPaused = true
	if got := Evaluate(s); got.State != StateBlocked || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonEmergencyStopActive}) {
		t.Errorf("paused: %s %v", got.State, got.ReasonCodes)
	}

	// A report is read as a report, whatever the presence says: with one, a
	// silent agent is a silent agent.
	s = testSnapshot(now)
	s.Request, s.Node.AgentLastSeen = Request{Class: ActionObserve}, now.Add(-11*time.Minute)
	withReport := Evaluate(s)
	s.AcceleratorPresence, s.AgentSilentSince = AcceleratorPresenceNone, s.Node.AgentLastSeen
	if got := Evaluate(s); !reflect.DeepEqual(got, withReport) || got.State != StateUnknown || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonNoHealthyAgent}) {
		t.Errorf("a report beside the presence: %s %v, want Unknown NoHealthyAgent", got.State, got.ReasonCodes)
	}

	// Within the agent max age the agent reports, and the explanation says so.
	s = silent(Request{Class: ActionObserve}, AcceleratorPresenceNone)
	s.AgentMaxAge = 15 * time.Minute
	if got := Evaluate(s); got.State != StateNotApplicable || !strings.HasPrefix(got.Explanation, "no GPUs detected on this node: its agent reports none,") {
		t.Errorf("agent within its max age: %s %q", got.State, got.Explanation)
	}
}

// An agent is silent when it registered before the snapshot was taken and
// has not reported within the agent max age since. One that never
// registered, or whose registration is later than the snapshot, is not.
func TestAgentSilent(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		seen   time.Time
		maxAge time.Duration
		silent bool
	}{
		{"never registered", time.Time{}, 0, false},
		{"reports", now.Add(-time.Minute), 0, false},
		{"at the default max age", now.Add(-10 * time.Minute), 0, false},
		{"past the default max age", now.Add(-10*time.Minute - time.Second), 0, true},
		{"within its max age", now.Add(-20 * time.Minute), 30 * time.Minute, false},
		{"past its max age", now.Add(-20 * time.Minute), 5 * time.Minute, true},
		{"registered after the snapshot", now.Add(time.Minute), 0, false},
	} {
		s := testSnapshot(now)
		s.Node.AgentLastSeen, s.AgentMaxAge = tc.seen, tc.maxAge
		if got := AgentSilent(s); got != tc.silent {
			t.Errorf("%s: silent = %v, want %v", tc.name, got, tc.silent)
		}
		if tc.silent && agentHealthy(s) {
			t.Errorf("%s: a silent agent is healthy", tc.name)
		}
	}
}

// What the decision says of an agent that does not report is for observing
// the node, and a health check has its own text; any other request says
// what it said before.
func TestTheAgentIsExplainedOnlyWhenObservingOrCheckingHealth(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	for _, request := range []Request{{}, {Class: ActionObserve}, {Class: ActionDiagnostic}, {Class: ActionSimulate}, {Class: ActionRemediate}, {Class: ActionAutonomous}} {
		s := testSnapshot(now)
		s.Request, s.Node.AgentLastSeen = request, now.Add(-time.Hour)
		got := Evaluate(s)
		explained := strings.HasPrefix(got.Explanation, "the agent on this node has not reported since 2026-11-29T11:00:00Z.")
		if got.State != StateUnknown || explained != observing(request) {
			t.Errorf("%q: %s %q", request.Class, got.State, got.HumanSummary)
		}
		want := "Unknown: NoHealthyAgent"
		if diagnosing(request) {
			want += " — " + healthCheckAgentSilentText("gpu-a", "2026-11-29T11:00:00Z")
		}
		if !observing(request) && got.HumanSummary != want {
			t.Errorf("%q summary = %q, want %q", request.Class, got.HumanSummary, want)
		}
	}
}

// The snapshot does not say whether spec.agent.nodeSelector still selects
// the node, and a selector that no longer does leaves no agent pod to check.
// So where the agent on the node has not reported, the explanation names
// the selector before the agent pod: what happened, then what to check. A
// node on which no agent ever registered is explained as before.
func TestASilentAgentIsExplainedWithTheAgentSelectorFirst(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	const silent = "the agent on this node has not reported since 2026-11-29T11:00:00Z. " +
		"If spec.agent.nodeSelector no longer selects this node, no agent runs on it: make the selector match its labels to watch it again. " +
		"Otherwise, check the agent pod on this node and its log"
	s := testSnapshot(now)
	s.Request, s.Node.AgentLastSeen = Request{Class: ActionObserve}, now.Add(-time.Hour)
	got := Evaluate(s)
	if got.State != StateUnknown || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonNoHealthyAgent}) ||
		!reflect.DeepEqual(got.RequiredActions, []string{"refresh_evidence"}) {
		t.Fatalf("silent agent: %s %v %v, want Unknown NoHealthyAgent refresh_evidence", got.State, got.ReasonCodes, got.RequiredActions)
	}
	if got.Explanation != silent || got.HumanSummary != "Unknown: NoHealthyAgent — "+silent {
		t.Errorf("silent agent explains %q / %q", got.Explanation, got.HumanSummary)
	}

	s.Node.AgentLastSeen = time.Time{}
	if got := Evaluate(s); got.Explanation != "no KubeNeuron agent runs on this node. Check that the agent DaemonSet has a pod on it: "+
		"its node selector and tolerations decide where the agent runs" {
		t.Errorf("no agent ever registered: %q", got.Explanation)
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
