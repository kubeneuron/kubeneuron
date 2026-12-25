// SPDX-License-Identifier: Apache-2.0

package types

import (
	"encoding/json"
	"testing"
)

func TestStepNameIsNoAssessment(t *testing.T) {
	for _, name := range []string{"wait-for-node-repair", "wait-for-repair-step", "recovery-unavailable", "provider-recovery-unavailable", "recovery-available", "recovery-available-again", "provider-recovery-available"} {
		for _, e := range []*AuditEntry{
			{FromState: StateEvaluating, ToState: StateExecuting, Result: "executing platform.drain"},
			{FromState: StateExecuting, ToState: StateVerifying, Result: PlaybookCompleteNote},
			{FromState: StateExecuting, ToState: StateExecuting, Result: "FAILED: failed"},
			{FromState: StateExecuting, ToState: StateExecuting, Result: "checkpoint: waiting"},
			{FromState: StateEvaluating, ToState: StateEvaluating, Result: "step-outcome: executing platform.drain"},
			{FromState: StateAwaitingApproval, ToState: StateAwaitingApproval, Result: "step requires human approval"},
		} {
			e.Action = name
			if got := RecoveryAvailabilityFromAudit([]*AuditEntry{e}); got != nil {
				t.Errorf("%s: got %+v", name, got)
			}
		}
	}
	wait := &AuditEntry{Action: "wait-for-node-repair"}
	for _, name := range []string{"verify-owner-replacement", "node-repair-released"} {
		e := &AuditEntry{FromState: StateEvaluating, ToState: StateExecuting, Action: name}
		trail := []*AuditEntry{wait, e}
		if RecoveryAvailabilityFromAudit(trail) == nil {
			t.Errorf("%s ended wait", name)
		}
		e.ToState = StateVerifying
		if RecoveryAvailabilityFromAudit(trail) != nil {
			t.Errorf("%s did not end wait", name)
		}
	}
}

func TestWithheldAssessmentStopsLookback(t *testing.T) {
	for unavailable, available := range map[string]string{"recovery-unavailable": "recovery-available-again", "provider-recovery-unavailable": "provider-recovery-available"} {
		e := &AuditEntry{FromState: StateEvaluating, ToState: StateEvaluating, Actor: "system", Action: unavailable}
		trail := []*AuditEntry{{Action: available}, e}
		for result, want := range map[string]string{"step-outcome: executing platform.drain": "eligible", "older denial": "unavailable"} {
			e.Result = result
			data, err := json.Marshal(WithholdDetails(trail))
			if err != nil {
				t.Fatal(err)
			}
			var ordinary []*AuditEntry
			if err := json.Unmarshal(data, &ordinary); err != nil {
				t.Fatal(err)
			}
			if !ordinary[1].DetailsWithheld || ordinary[1].Result != AuditDetailsWithheld || RecoveryAvailabilityFromAudit(ordinary) != nil {
				t.Errorf("%s with %q: want unknown after withholding", unavailable, result)
			}
			if got := RecoveryAvailabilityFromAudit(trail); got == nil || got.Status != want {
				t.Errorf("full %s with %q: %+v", unavailable, result, got)
			}
		}
		e.Result = "step-outcome: policy limit"
		for _, detail := range []string{"", "private"} {
			e.Params = map[string]string{AuditDetailParam: detail}
			if got := RecoveryAvailabilityFromAudit(WithholdDetails(trail)); got == nil || got.Status != "unavailable" || got.Reason != e.Result {
				t.Errorf("lost marked reason: %+v", got)
			}
		}
	}
}

func TestStepNameDoesNotSetOrClearAHold(t *testing.T) {
	for state, result := range map[IncidentState]string{StateEvaluating: "step-outcome: executing platform.drain", StateAwaitingApproval: "re-parking: try again", StateExecuting: "checkpoint: waiting"} {
		hold := &AuditEntry{Action: "recovery-held", FromState: state, ToState: state, Result: "held"}
		step := &AuditEntry{Actor: "system", Action: "recovery-held", FromState: state, ToState: state, Result: result}
		if CurrentHold([]*AuditEntry{step}) != nil {
			t.Errorf("%s set hold", result)
		}
		if state == StateExecuting {
			step.Result = FailedStepPrefix + "error"
			if CurrentHold(WithholdDetails([]*AuditEntry{step})) != nil {
				t.Error("masked failure reported as a hold")
			}
			continue
		}
		for _, action := range append(HoldSupersedingActions(), "approval-approved", "approval-withdrawn", "approval-rejected") {
			step.Action = action
			if CurrentHold([]*AuditEntry{hold, step}) != hold {
				t.Errorf("%s/%s cleared hold", result, action)
			}
		}
	}
}
