// SPDX-License-Identifier: Apache-2.0

package decision

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// collectDiagnostics is a diagnostic request with an accelerator action,
// which a Quick or Extended health check is not.
var collectDiagnostics = Request{Class: ActionDiagnostic, AcceleratorAction: types.AcceleratorActionCollectDiagnostics}

// On a node that has sent no accelerator report, a Quick or Extended health
// check gets the decision that readiness gets, from what the builder found
// out about the node: state, reasons, required actions and explanation. It
// permits nothing and allows no action.
func TestAHealthCheckOnANodeWithNoReportIsDecidedAsReadiness(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	gpus := []types.GPUInfo{{Index: 0, UUID: "GPU-a"}}
	for _, tc := range []struct {
		name    string
		state   State
		reason  ReasonCode
		actions []string
		set     func(*Snapshot)
	}{
		{"one profile selects the node", StateUnknown, ReasonEvidenceStale, []string{"refresh_evidence"}, func(s *Snapshot) {
			s.Node.GPUs, s.FirstReportDue = gpus, true
		}},
		{"no profile selects the node", StateObservedOnly, ReasonProfileMismatch, []string{"review_runtime_profile"}, func(s *Snapshot) {
			s.Node.GPUs, s.Profile, s.ProfileSelection = gpus, nil, ProfileSelectionNone
		}},
		{"two profiles select the node", StateObservedOnly, ReasonProfileMismatch, []string{"review_runtime_profile"}, func(s *Snapshot) {
			s.Node.GPUs, s.Profile, s.ProfileSelection = gpus, nil, ProfileSelectionAmbiguous
		}},
		{"no accelerator detected", StateNotApplicable, ReasonNoAccelerators, nil, func(s *Snapshot) {
			s.Profile, s.AcceleratorPresence = nil, AcceleratorPresenceNone
		}},
		{"no accelerator detected, agent silent", StateNotApplicable, ReasonNoAccelerators, nil, func(s *Snapshot) {
			s.Profile, s.AcceleratorPresence = nil, AcceleratorPresenceNone
			s.Node.AgentLastSeen = now.Add(-11 * time.Minute)
			s.AgentSilentSince = s.Node.AgentLastSeen
		}},
		{"NVIDIA GPUs the agent does not see", StateUnknown, ReasonEvidenceStale, []string{"check_agent_gpu_access"}, func(s *Snapshot) {
			s.Profile, s.AcceleratorPresence = nil, AcceleratorPresenceUnseen
		}},
		{"other or unreadable accelerator signs", StateUnknown, ReasonEvidenceStale, []string{"refresh_evidence"}, func(s *Snapshot) {
			s.Profile = nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testSnapshot(now)
			s.Report = nil
			tc.set(&s)
			observe, quick := s, s
			observe.Request, quick.Request = Request{Class: ActionObserve}, Request{Class: ActionDiagnostic}
			want, got := Evaluate(observe), Evaluate(quick)
			if got.State != tc.state || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{tc.reason}) ||
				!reflect.DeepEqual(got.RequiredActions, tc.actions) || len(got.AllowedActions) != 0 || got.Permitted() {
				t.Fatalf("health check = %s %v %v %v, permitted %v", got.State, got.ReasonCodes, got.RequiredActions, got.AllowedActions, got.Permitted())
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("health check:\n got %#v\nwant %#v", got, want)
			}
		})
	}
}

// A Quick or Extended health check is judged as readiness on a node with no
// report only where the node's agent is not known to refuse to start; an
// unclassified request, which observes the node, is judged so, and no other
// request is.
func TestWhichRequestsAreJudgedAsReadiness(t *testing.T) {
	reset := Request{
		Class: ActionRemediate, AcceleratorAction: types.AcceleratorActionResetDevice,
		Scope: types.AcceleratorScopePhysicalDevice, TargetDeviceID: "GPU-a",
	}
	simulate, autonomous := reset, reset
	simulate.Class, autonomous.Class = ActionSimulate, ActionAutonomous
	for _, tc := range []struct {
		request   Request
		refusal   string
		readiness bool
	}{
		{Request{}, "", true},
		{Request{Class: ActionObserve}, "", true},
		{Request{Class: ActionObserve}, "DriverUnavailable", true},
		{Request{Class: ActionDiagnostic}, "", true},
		{Request{Class: ActionDiagnostic}, "SMIMissing", false},
		{Request{Class: ActionDiagnostic}, "DriverUnavailable", false},
		{Request{Class: ActionDiagnostic}, "SomethingElse", true},
		{collectDiagnostics, "", false},
		{reset, "", false},
		{simulate, "", false},
		{autonomous, "", false},
	} {
		s := Snapshot{Request: tc.request, AgentStartRefusal: tc.refusal}
		if got := JudgedAsReadiness(s); got != tc.readiness {
			t.Errorf("%q %q, refusal %q: %v, want %v", tc.request.Class, tc.request.AcceleratorAction, tc.refusal, got, tc.readiness)
		}
	}
}

// On a node whose agent reports in and registered no GPU, has sent no
// accelerator report, and where the builder found out nothing about the
// node's accelerators, readiness and a Quick or Extended health check say
// so and where to look. Where the agent registered GPUs, is silent, or a
// profile awaits its first report, or for any other request, they do not.
func TestAnAgentThatRegisteredNoGPUAndSentNoReportIsNamed(t *testing.T) {
	const want = "the agent on this node reports in, but it registered no GPUs and has sent no accelerator report. Check the agent log on this node"
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	base := testSnapshot(now)
	base.Report, base.Profile = nil, nil
	for _, request := range []Request{{Class: ActionObserve}, {Class: ActionDiagnostic}} {
		s := base
		s.Request = request
		got := Evaluate(s)
		if got.State != StateUnknown || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonEvidenceStale}) ||
			!reflect.DeepEqual(got.RequiredActions, []string{"refresh_evidence"}) || got.Explanation != want {
			t.Errorf("%q: %s %v %v %q", request.Class, got.State, got.ReasonCodes, got.RequiredActions, got.Explanation)
		}
	}
	for _, tc := range []struct {
		name string
		set  func(*Snapshot)
	}{
		{"GPUs registered", func(s *Snapshot) { s.Node.GPUs = []types.GPUInfo{{Index: 0, UUID: "GPU-a"}} }},
		{"agent silent", func(s *Snapshot) { s.Node.AgentLastSeen = now.Add(-11 * time.Minute) }},
		{"first report due", func(s *Snapshot) { s.Profile, s.FirstReportDue = testSnapshot(now).Profile, true }},
		{"diagnostic request with an accelerator action", func(s *Snapshot) { s.Request = collectDiagnostics }},
		{"agent refuses to start", func(s *Snapshot) { s.Request, s.AgentStartRefusal = Request{Class: ActionDiagnostic}, "SMIMissing" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := base
			s.Request = Request{Class: ActionObserve}
			tc.set(&s)
			if got := Evaluate(s); strings.Contains(got.Explanation, want) {
				t.Errorf("%s %v: explanation %q names an agent that registered no GPU", got.State, got.ReasonCodes, got.Explanation)
			}
		})
	}
}
