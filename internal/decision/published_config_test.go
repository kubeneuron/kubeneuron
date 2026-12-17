// SPDX-License-Identifier: Apache-2.0

package decision

import (
	"reflect"
	"testing"
	"time"
)

// A request a maintenance window holds, captured while the controller has not
// yet loaded the published configuration, carries that reason, next step and
// explanation instead of the window's, in both directions. It stays Blocked.
func TestPublishedConfigNotLoadedReplacesTheWindowReason(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	for name, change := range map[string]func(*Snapshot){
		"window needed, none open": func(s *Snapshot) {
			s.Request.MaintenanceRequired, s.Request.AllowDuringMaintenance = true, true
		},
		"window open": func(s *Snapshot) { s.MaintenanceActive = true },
	} {
		t.Run(name, func(t *testing.T) {
			s := testSnapshot(now)
			change(&s)
			if !MaintenanceWindowHolds(s) {
				t.Fatal("the window does not hold the request")
			}
			s.PublishedConfigNotLoaded = true
			if !MaintenanceWindowHolds(s) {
				t.Fatal("the flag changes whether the window holds the request")
			}
			got := Evaluate(s)
			if got.State != StateBlocked || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonConfigurationNotLoaded}) ||
				!reflect.DeepEqual(got.RequiredActions, []string{"check_configuration_load"}) ||
				got.Explanation != "The controller has not yet loaded the published configuration, so the maintenance windows it applies to node gpu-a can differ from the published ones. Until it has loaded it, this request is Blocked. To check, read /api/v1/runtime-config: source_digest is what the controller loaded, published.config_digest what was published. If they stay different or source_digest is missing, look in the controller's log for a failed reload and at the Ready condition of the KubeNeuron object for a failed reconcile. Ask again when they match" {
				t.Errorf("= %s %v %v %q", got.State, got.ReasonCodes, got.RequiredActions, got.Explanation)
			}
		})
	}
}

// The flag only ever replaces the window's reason: wherever no window holds
// the request, the decision is the same with it as without it, and a window
// does not hold a request a stop, a pause or a missing record decides first.
func TestPublishedConfigNotLoadedChangesNoOtherDecision(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	for name, change := range map[string]func(*Snapshot){
		"no window":                  func(*Snapshot) {},
		"window open, allowed in it": func(s *Snapshot) { s.MaintenanceActive, s.Request.AllowDuringMaintenance = true, true },
		"window needed and open": func(s *Snapshot) {
			s.MaintenanceActive, s.Request.MaintenanceRequired, s.Request.AllowDuringMaintenance = true, true, true
		},
		"paused in an open window":     func(s *Snapshot) { s.ChangeFreeze, s.MaintenanceActive = true, true },
		"emergency stop, window open":  func(s *Snapshot) { s.EmergencyStop, s.MaintenanceActive = true, true },
		"no node UID, window open":     func(s *Snapshot) { s.Node.UID, s.MaintenanceActive = "", true },
		"selector excluded, no window": func(s *Snapshot) { s.SelectorExcluded = true },
		"approval missing, no window":  func(s *Snapshot) { s.Request.ApprovalRequired = true },
	} {
		t.Run(name, func(t *testing.T) {
			s := testSnapshot(now)
			change(&s)
			if MaintenanceWindowHolds(s) {
				t.Fatal("a window holds the request")
			}
			want := Evaluate(s)
			s.PublishedConfigNotLoaded = true
			if got := Evaluate(s); !reflect.DeepEqual(got, want) {
				t.Errorf("= %s %v, want %s %v", got.State, got.ReasonCodes, want.State, want.ReasonCodes)
			}
		})
	}
}
