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
// does not say which, as one captured before it could, reads as before, and
// so does a selected profile the report does not match.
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
		if got := Evaluate(s); got.State != StateBlocked || got.HumanSummary != "Blocked: ProfileMismatch" {
			t.Errorf("a selected profile the report does not match, %q: %s %q", selection, got.State, got.HumanSummary)
		}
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
