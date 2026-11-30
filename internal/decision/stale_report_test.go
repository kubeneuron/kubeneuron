// SPDX-License-Identifier: Apache-2.0

package decision

import (
	"reflect"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/config"
)

// A node that a profile selects and whose agent still reports in, but whose
// last accelerator report is too old, is Unknown with EvidenceStale for every request, and the decision
// says when that report was made and what bound it is older than: the
// shorter of the evaluator's and the profile's. A report dated after the
// controller's clock says to check the node's clock. An agent that no longer
// reports in is said to be silent instead. Without a profile the agent sends
// no report, so nothing is said about its age.
func TestEvidenceStaleSaysHowOldTheReportIs(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	const tail = ". The agent still reports in, but has sent no newer accelerator report. Check the agent log on this node"
	for _, tc := range []struct {
		name        string
		edit        func(*Snapshot)
		explanation string
	}{
		{"older than the profile allows", func(s *Snapshot) { s.Report.ObservedAt = now.Add(-time.Hour) },
			"the last accelerator report from this node's agent is from 2026-11-30T11:00:00Z, older than 5 minutes" + tail},
		{"older than the evaluator allows", func(s *Snapshot) {
			s.Report.ObservedAt, s.EvidenceMaxAge = now.Add(-3*time.Minute), 2*time.Minute
		}, "the last accelerator report from this node's agent is from 2026-11-30T11:57:00Z, older than 2 minutes" + tail},
		{"older without a profile bound", func(s *Snapshot) {
			s.Report.ObservedAt, s.Profile.MaxReportAge = now.Add(-time.Hour), config.Duration(0)
		}, "the last accelerator report from this node's agent is from 2026-11-30T11:00:00Z, older than 10 minutes" + tail},
		{"dated in the future", func(s *Snapshot) { s.Report.ObservedAt = now.Add(time.Hour) },
			"the last accelerator report from this node's agent is dated 2026-11-30T13:00:00Z, later than the controller's clock. Check the clock on this node"},
	} {
		for _, request := range []Request{{Class: ActionObserve}, {Class: ActionDiagnostic}, testSnapshot(now).Request} {
			s := testSnapshot(now)
			s.Request = request
			tc.edit(&s)
			got := Evaluate(s)
			if got.State != StateUnknown || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonEvidenceStale}) ||
				!reflect.DeepEqual(got.RequiredActions, []string{"refresh_evidence"}) {
				t.Errorf("%s, %q: %s %v %v", tc.name, request.Class, got.State, got.ReasonCodes, got.RequiredActions)
			}
			if got.Explanation != tc.explanation || got.HumanSummary != "Unknown: EvidenceStale — "+tc.explanation {
				t.Errorf("%s, %q explains %q / %q", tc.name, request.Class, got.Explanation, got.HumanSummary)
			}
		}
	}

	unprofiled := testSnapshot(now)
	unprofiled.Request, unprofiled.Profile = Request{Class: ActionObserve}, nil
	unprofiled.Report.ObservedAt = now.Add(-time.Hour)
	if got := Evaluate(unprofiled); got.State != StateUnknown || got.Explanation != "" {
		t.Errorf("an old report without a profile, whose agent sends none: %s %v %q", got.State, got.ReasonCodes, got.Explanation)
	}

	s := testSnapshot(now)
	s.Request = Request{Class: ActionObserve}
	s.Report.ObservedAt, s.Node.AgentLastSeen = now.Add(-time.Hour), now.Add(-time.Hour)
	if got := Evaluate(s); got.State != StateUnknown || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonNoHealthyAgent}) {
		t.Errorf("a silent agent: %s %v %q", got.State, got.ReasonCodes, got.Explanation)
	}
}
