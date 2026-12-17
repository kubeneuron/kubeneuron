// SPDX-License-Identifier: Apache-2.0

package decision

import (
	"reflect"
	"testing"
	"time"
)

// A request that is Blocked for one of these reasons carries an explanation
// that names the node; before, it carried the reason code only. The
// maintenance-window text depends on the request: an Extended health check
// is the diagnostic that needs a window, any other such request names its
// own windows.
func TestBlockedReasonsWithoutAHoldAreExplained(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name        string
		change      func(*Snapshot)
		reason      ReasonCode
		explanation string
	}{
		{"Extended check, no window open", func(s *Snapshot) {
			s.Request = Request{Class: ActionDiagnostic, MaintenanceRequired: true, ApprovalRequired: true, ApprovalGranted: true}
		}, ReasonMaintenanceWindowClosed,
			"An Extended health check runs only while a maintenance window is open for node gpu-a, and none is open now. Send it again while one is open. A Quick health check needs no maintenance window"},
		{"autonomy plan, none of its windows open", func(s *Snapshot) {
			s.Request.Class, s.Request.MaintenanceRequired = ActionAutonomous, true
		}, ReasonMaintenanceWindowClosed,
			"This request names maintenance windows and runs only while one of them is open for node gpu-a; none of them is open now. An autonomy plan names its windows in spec.guardrails.maintenanceWindows"},
		{"node held, no health check", func(s *Snapshot) { s.OwnershipConflict = true }, ReasonSharedOwnershipConflict,
			"KubeNeuron did not find node gpu-a free for this request: an incident holds the node's repair slot, or an action that the agent has taken is not finished. While that is so, this request is Blocked. To see the incidents: kubeneuronctl incidents"},
		{"incident not closed", func(s *Snapshot) { s.IncidentConflict = true }, ReasonIncidentConflict,
			"An incident for node gpu-a is not closed: its state is not RESOLVED, EXPIRED or SUPERSEDED. While that is so, this request is Blocked. To see the incidents: kubeneuronctl incidents"},
		{"plan not approved", func(s *Snapshot) {
			s.Request.Class, s.Request.ApprovalRequired = ActionAutonomous, true
		}, ReasonApprovalMissing,
			"An approval that this request needs is not recorded. For an autonomy plan, each role the plan names must approve it after its current simulation was attached; an approval given before another simulation was attached does not count"},
		{"window open, rights not granted", func(s *Snapshot) {
			s.MaintenanceActive = true
			s.Request.MaintenanceRequired, s.Request.AllowDuringMaintenance = true, true
		}, ReasonApprovalMissing,
			"An approval that this request needs is not recorded. For an autonomy plan, each role the plan names must approve it after its current simulation was attached; an approval given before another simulation was attached does not count"},
		{"report of another profile generation", func(s *Snapshot) { s.Report.ProfileGeneration = 2 }, ReasonProfileMismatch,
			"KubeNeuron could not match the agent's accelerator report for node gpu-a to the AcceleratorRuntimeProfile nvidia-a100 that selects it. This happens when the report was made for a different version of the profile, when it names a different vendor, or when the profile or the report is not valid. While that is so, this request is Blocked. If the agent's next report does not match either, check the profile and the agent log on this node"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := testSnapshot(now)
			tc.change(&s)
			got := Evaluate(s)
			if got.State != StateBlocked || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{tc.reason}) || got.Explanation != tc.explanation {
				t.Errorf("= %s %v\n%q\nwant %s\n%q", got.State, got.ReasonCodes, got.Explanation, tc.reason, tc.explanation)
			}
			if want := string(StateBlocked) + ": " + string(tc.reason) + " — " + tc.explanation; got.HumanSummary != want {
				t.Errorf("summary %q", got.HumanSummary)
			}
		})
	}
}
