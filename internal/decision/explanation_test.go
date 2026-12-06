// SPDX-License-Identifier: Apache-2.0

package decision

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A decision gives its explanation on its own too: what its summary says
// after the state and codes, following " — ", and the summary stays as it
// was. A decision whose codes say it all has none, and its JSON has no field
// for it.
func TestADecisionGivesItsExplanationOnItsOwn(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	reset := Request{
		Class: ActionSimulate, AcceleratorAction: types.AcceleratorActionResetDevice,
		Scope: types.AcceleratorScopePhysicalDevice, TargetDeviceID: "GPU-a",
	}
	var snapshots []Snapshot
	for _, request := range []Request{{Class: ActionObserve}, {Class: ActionDiagnostic}, reset} {
		for _, tc := range resetlessCases(now) {
			s := resetlessSnapshot(now, request)
			tc.change(&s)
			snapshots = append(snapshots, s)
		}
		withoutClient := resetlessSnapshot(now, request)
		noClient(&withoutClient)
		snapshots = append(snapshots, withoutClient)
		for _, selection := range []ProfileSelection{ProfileSelectionNone, ProfileSelectionAmbiguous, ""} {
			s := testSnapshot(now)
			s.Profile, s.ProfileSelection, s.Request = nil, selection, request
			snapshots = append(snapshots, s)
		}
		observationProfile := observationProfileSnapshot(now)
		observationProfile.Request = request
		snapshots = append(snapshots, observationProfile)
	}
	shared := testSnapshot(now)
	shared.Request, shared.Topology = reset, refusedTopology()
	snapshots = append(snapshots, testSnapshot(now), shared, refusedSnapshot(now, "SMIMissing"), refusedSnapshot(now, "DriverUnavailable"))

	explained := map[ReasonCode]bool{}
	silent := 0
	for _, s := range snapshots {
		got := Evaluate(s)
		head, text, found := strings.Cut(got.HumanSummary, " — ")
		if head != summary(got.State, got.ReasonCodes) || text != got.Explanation || found != (got.Explanation != "") {
			t.Errorf("%s %v: summary %q, explanation %q", got.State, got.ReasonCodes, got.HumanSummary, got.Explanation)
		}
		blob, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(blob), `"explanation":`) != (got.Explanation != "") {
			t.Errorf("%s %v as JSON: %s", got.State, got.ReasonCodes, blob)
		}
		switch {
		case got.Explanation == "":
			silent++
		case len(got.ReasonCodes) == 1:
			explained[got.ReasonCodes[0]] = true
		}
	}
	for _, reason := range []ReasonCode{ReasonResetUnavailable, ReasonRuntimeNotReady, ReasonTopologyUnqualified, ReasonProfileMismatch, ReasonNoGPUActionAllowed, ReasonAgentStartRefused} {
		if !explained[reason] {
			t.Errorf("no decision with only %s explains it", reason)
		}
	}
	if silent == 0 {
		t.Error("no decision whose codes say it all")
	}

	two := testSnapshot(now)
	two.Profile, two.ProfileSelection, two.Request = nil, ProfileSelectionAmbiguous, Request{Class: ActionObserve}
	if got := Evaluate(two).Explanation; got != "more than one AcceleratorRuntimeProfile selects this node, so KubeNeuron applies none. "+
		"Change their selectors so that only one selects it" {
		t.Errorf("a node that two profiles select is explained as %q", got)
	}
}
