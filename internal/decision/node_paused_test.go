// SPDX-License-Identifier: Apache-2.0

package decision

import (
	"reflect"
	"testing"
	"time"
)

// A paused node and an open maintenance window each carry their own reason,
// next step and explanation; a request that needs a window when none is open
// keeps MaintenanceWindowClosed. The state stays Blocked in all three.
func TestPausedNodeAndOpenWindowReasons(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name        string
		change      func(*Snapshot)
		reason      ReasonCode
		action      string
		explanation string
	}{
		{"node paused", func(s *Snapshot) { s.ChangeFreeze = true }, ReasonNodePaused, "unpause_node",
			"A GPUNodeConfig pauses node gpu-a: while it does, KubeNeuron answers Blocked for the node and starts no simulation, repair step or autonomy plan on it. To lift the pause, set paused: false in that GPUNodeConfig or delete it"},
		{"window open", func(s *Snapshot) { s.MaintenanceActive = true }, ReasonMaintenanceWindowOpen, "wait_for_maintenance_window_to_close",
			"A maintenance window is open for node gpu-a: until it closes, this request is Blocked, and KubeNeuron starts no simulation or repair step on the node and no autonomy plan that names no maintenance window"},
		{"window required, none open", func(s *Snapshot) {
			s.Request.MaintenanceRequired, s.Request.AllowDuringMaintenance = true, true
		}, ReasonMaintenanceWindowClosed, "wait_for_maintenance_window",
			"This request names maintenance windows and runs only while one of them is open for node gpu-a; none of them is open now. An autonomy plan names its windows in spec.guardrails.maintenanceWindows"},
		{"paused in an open window", func(s *Snapshot) { s.ChangeFreeze, s.MaintenanceActive = true, true }, ReasonNodePaused, "unpause_node",
			"A GPUNodeConfig pauses node gpu-a: while it does, KubeNeuron answers Blocked for the node and starts no simulation, repair step or autonomy plan on it. To lift the pause, set paused: false in that GPUNodeConfig or delete it"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := testSnapshot(now)
			tc.change(&s)
			got := Evaluate(s)
			if got.State != StateBlocked || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{tc.reason}) ||
				!reflect.DeepEqual(got.RequiredActions, []string{tc.action}) || got.Explanation != tc.explanation {
				t.Errorf("= %s %v %v %q", got.State, got.ReasonCodes, got.RequiredActions, got.Explanation)
			}
		})
	}
}
