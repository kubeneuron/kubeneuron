// SPDX-License-Identifier: Apache-2.0

package decision

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A node that no AcceleratorRuntimeProfile selects, and one that more than
// one selects, are observed only, with the same reason and required action
// for every request. Each is explained from the snapshot: a snapshot that
// does not say which, as one captured before it could, reads as before; a
// selected profile the report does not match is named.
func TestANodeWithoutASelectedProfileIsExplained(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	const (
		none = "ObservedOnly: ProfileMismatch — no AcceleratorRuntimeProfile selects this node, " +
			"so KubeNeuron runs no GPU reset and no DCGM diagnostic on it. Observation and node replacement do not need a profile. " +
			`To allow those actions, create an AcceleratorRuntimeProfile that selects the node; see "Allow actions on a GPU node" in docs/accelerator-runtime-profiles.md`
		ambiguous = "ObservedOnly: ProfileMismatch — more than one AcceleratorRuntimeProfile selects this node, " +
			"so KubeNeuron applies none. Change their selectors so that only one selects it"
	)
	requests := map[string]Request{
		"observe":    {Class: ActionObserve},
		"diagnostic": {Class: ActionDiagnostic},
		"reset": {
			Class: ActionSimulate, AcceleratorAction: types.AcceleratorActionResetDevice,
			Scope: types.AcceleratorScopePhysicalDevice, TargetDeviceID: "GPU-a",
		},
	}
	for name, request := range requests {
		for _, tc := range []struct {
			selection ProfileSelection
			summary   string
		}{
			{ProfileSelectionNone, none},
			{ProfileSelectionAmbiguous, ambiguous},
			{"", "ObservedOnly: ProfileMismatch"},
		} {
			s := testSnapshot(now)
			s.Profile, s.ProfileSelection, s.Request = nil, tc.selection, request
			got := Evaluate(s)
			if got.State != StateObservedOnly || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonProfileMismatch}) ||
				!reflect.DeepEqual(got.RequiredActions, []string{"review_runtime_profile"}) || len(got.AllowedActions) != 0 {
				t.Errorf("%s, %q: %s %v %v %v", name, tc.selection, got.State, got.ReasonCodes, got.RequiredActions, got.AllowedActions)
			}
			if got.HumanSummary != tc.summary {
				t.Errorf("%s, %q explains %q, want %q", name, tc.selection, got.HumanSummary, tc.summary)
			}
		}
	}

	for _, selection := range []ProfileSelection{ProfileSelectionNone, ProfileSelectionAmbiguous} {
		s := testSnapshot(now)
		s.ProfileSelection, s.Request = selection, Request{Class: ActionObserve}
		s.Report.ProfileGeneration = 2
		want := "Blocked: ProfileMismatch — KubeNeuron could not match the agent's accelerator report for node gpu-a to the AcceleratorRuntimeProfile nvidia-a100 that selects it. " +
			"This happens when the report was made for a different version of the profile, when it names a different vendor, or when the profile or the report is not valid. " +
			"While that is so, this request is Blocked. If the agent's next report does not match either, check the profile and the agent log on this node"
		if got := Evaluate(s); got.State != StateBlocked || got.HumanSummary != want {
			t.Errorf("a selected profile the report does not match, %q: %s %q", selection, got.State, got.HumanSummary)
		}
	}
}

// An agent that takes its profile from the controller sends no report while
// no AcceleratorRuntimeProfile selects its node, so once the profile that did
// is removed, the last report, which names it, ages. Observing such a node, or
// one that more than one profile selects, answers as with a fresh report,
// whatever the age of the report, and so does a diagnostic, so that a health
// check gives the reason readiness gives. A node that a profile selects, a
// snapshot that does not say why it has no profile, a report that names no
// profile, as agents send with or without one, and any other request still
// find the report stale, and an agent that does not report still comes first.
func TestAStaleReportOfANodeThatNoProfileSelectsIsObservedOnly(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	aged := func(request Request, selection ProfileSelection, age time.Duration) Snapshot {
		s := testSnapshot(now)
		s.Report.ObservedAt = now.Add(-age)
		s.Profile, s.ProfileSelection, s.Request = nil, selection, request
		return s
	}
	for _, request := range []Request{{}, {Class: ActionObserve}, {Class: ActionDiagnostic}} {
		for _, selection := range []ProfileSelection{ProfileSelectionNone, ProfileSelectionAmbiguous} {
			fresh := Evaluate(aged(request, selection, time.Minute))
			for _, age := range []time.Duration{11 * time.Minute, 30 * 24 * time.Hour} {
				got := Evaluate(aged(request, selection, age))
				if got.State != StateObservedOnly || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonProfileMismatch}) ||
					!reflect.DeepEqual(got.RequiredActions, []string{"review_runtime_profile"}) || len(got.AllowedActions) != 0 || got.Permitted() {
					t.Errorf("%q, %q, %s old: %s %v %v %v, permitted %v", request.Class, selection, age, got.State, got.ReasonCodes, got.RequiredActions, got.AllowedActions, got.Permitted())
				}
				if got.HumanSummary != fresh.HumanSummary || got.Explanation != fresh.Explanation {
					t.Errorf("%q, %q, %s old explains %q, want %q as with a fresh report", request.Class, selection, age, got.HumanSummary, fresh.HumanSummary)
				}
			}
		}
	}

	observe := Request{Class: ActionObserve}
	selected := testSnapshot(now)
	selected.Report.ObservedAt = now.Add(-11 * time.Minute)
	selected.Request = observe
	reset := Request{
		Class: ActionRemediate, AcceleratorAction: types.AcceleratorActionResetDevice,
		Scope: types.AcceleratorScopePhysicalDevice, TargetDeviceID: "GPU-a",
	}
	simulate, autonomous := reset, reset
	simulate.Class, autonomous.Class = ActionSimulate, ActionAutonomous
	unnamed := aged(observe, ProfileSelectionNone, 11*time.Minute)
	unnamed.Report.ProfileUID, unnamed.Report.ProfileGeneration = "", 0
	saidNone := selected
	saidNone.ProfileSelection = ProfileSelectionNone
	stale := map[string]Snapshot{
		"a profile selects the node":                                 selected,
		"a profile selects the node, though the selection says none": saidNone,
		"no selection said":                                          aged(observe, "", 11*time.Minute),
		"the report names no profile":                                unnamed,
	}
	for _, request := range []Request{reset, simulate, autonomous} {
		stale[string(request.Class)] = aged(request, ProfileSelectionNone, 11*time.Minute)
	}
	for name, s := range stale {
		if got := Evaluate(s); got.State != StateUnknown || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonEvidenceStale}) {
			t.Errorf("%s: %s %v, want Unknown EvidenceStale", name, got.State, got.ReasonCodes)
		}
	}

	s := aged(observe, ProfileSelectionNone, 11*time.Minute)
	s.Node.AgentLastSeen = now.Add(-11 * time.Minute)
	if got := Evaluate(s); got.State != StateUnknown || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonNoHealthyAgent}) {
		t.Errorf("silent agent: %s %v", got.State, got.ReasonCodes)
	}
}

// The explanation of a node no profile selects sends the reader to a section
// of a docs page by its heading, so that page must have the heading.
func TestTheNoProfileExplanationNamesASectionThatExists(t *testing.T) {
	text := profileExplanation(Snapshot{ProfileSelection: ProfileSelectionNone})
	pointer := regexp.MustCompile(`see "([^"]+)" in (docs/[a-z-]+\.md)$`).FindStringSubmatch(text)
	if pointer == nil {
		t.Fatalf("the explanation names no docs section: %q", text)
	}
	page, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(pointer[2])))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^#+ ` + regexp.QuoteMeta(pointer[1]) + `$`).Match(page) {
		t.Errorf("%s has no heading %q", pointer[2], pointer[1])
	}
}
