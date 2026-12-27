// SPDX-License-Identifier: Apache-2.0

package types

import (
	"slices"
	"testing"
)

// The current hold is the last hold row since the last state change or
// approval decision; a hold before either no longer describes the step.
func TestCurrentHold(t *testing.T) {
	held := func(result string) *AuditEntry {
		return &AuditEntry{FromState: StateEvaluating, ToState: StateEvaluating, Action: "recovery-held", Result: result}
	}
	moved := &AuditEntry{FromState: StateEvaluating, ToState: StateAwaitingApproval, Action: "reboot"}
	note := &AuditEntry{FromState: StateAwaitingApproval, ToState: StateAwaitingApproval, Action: "node-confirmed"}
	for _, tc := range []struct {
		name  string
		trail []*AuditEntry
		want  string
	}{
		{"none", nil, ""},
		{"last of two", []*AuditEntry{held("a"), nil, held("b"), note}, "b"},
		{"before a state change", []*AuditEntry{held("a"), moved}, ""},
		{"after a state change", []*AuditEntry{held("a"), moved, held("b")}, "b"},
		{"before an approval", []*AuditEntry{moved, held("a"), {Action: "approval-approved"}}, ""},
		{"before a rejection", []*AuditEntry{moved, held("a"), {Action: "approval-rejected"}}, ""},
		{"before a withdrawal", []*AuditEntry{moved, held("a"), {Action: "approval-withdrawn"}, note}, ""},
		{"after a withdrawal", []*AuditEntry{moved, {Action: "approval-withdrawn"}, held("a")}, "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := CurrentHold(tc.trail)
			switch {
			case tc.want == "" && got != nil:
				t.Fatalf("current hold = %q, want none", got.Result)
			case tc.want != "" && (got == nil || got.Result != tc.want):
				t.Fatalf("current hold = %+v, want %q", got, tc.want)
			}
		})
	}
}

// A same-state row that says the incident waits for something else, or has
// moved to another step, ends the hold before it; a hold recorded after it is
// current again.
func TestCurrentHoldEndsAtASupersedingRow(t *testing.T) {
	held := func(result string) *AuditEntry {
		return &AuditEntry{FromState: StateEvaluating, ToState: StateEvaluating, Action: "recovery-held", Result: result}
	}
	row := func(action string) *AuditEntry {
		return &AuditEntry{FromState: StateEvaluating, ToState: StateEvaluating, Action: action}
	}
	listed := []string{
		"wait-for-node-repair", "wait-for-repair-step", "agent-start-held", "provider-recovery-unavailable",
		"approval-request-queued", "approval-request-no-channel", "recovery-unavailable", "escalate", "quiesce-again", "start-again", "recycle-skipped", "recover-confirmed-delete",
		"recover-confirmed-replacement", "recover-restored-plan", "recover-confirmed-recycle", "recover-confirmed-replace",
	}
	if got := HoldSupersedingActions(); !slices.Equal(got, slices.Sorted(slices.Values(listed))) {
		t.Fatalf("superseding actions = %v, want a case for each: %v", got, listed)
	}
	for _, action := range listed {
		t.Run(action, func(t *testing.T) {
			if got := CurrentHold([]*AuditEntry{held("a"), row(action)}); got != nil {
				t.Fatalf("current hold after %s = %q, want none", action, got.Result)
			}
			if got := CurrentHold([]*AuditEntry{held("a"), row(action), held("b")}); got == nil || got.Result != "b" {
				t.Fatalf("current hold after %s and a new hold = %+v, want b", action, got)
			}
		})
	}
	// A trail written by an earlier release: a policy hold, then a wait for
	// the repair of another incident on the same node.
	rc := []*AuditEntry{
		{FromState: StateObserving, ToState: StateEvaluating, Action: "evaluate"},
		held("cordon held by policy p: this policy started a recovery of the node less than 6h0m0s ago"),
		{FromState: StateEvaluating, ToState: StateEvaluating, Action: "wait-for-node-repair", Params: map[string]string{"owner_id": "inc-1"}},
	}
	if got := CurrentHold(rc); got != nil {
		t.Fatalf("current hold after a wait for another repair = %q, want none", got.Result)
	}
	// The agent's list or the node's own report ends the wait for the agent's
	// report, and no other hold.
	for _, action := range []string{"alert-matched", "node-confirmed"} {
		report := held("report")
		report.Params = map[string]string{HeldForParam: HeldForAgentReport}
		if got := CurrentHold([]*AuditEntry{report, row(action)}); got != nil {
			t.Fatalf("current hold after %s = %q, want none", action, got.Result)
		}
		if got := CurrentHold([]*AuditEntry{report, held("a"), row(action)}); got == nil || got.Result != "a" {
			t.Fatalf("current hold after %s = %+v, want a", action, got)
		}
		if got := CurrentHold([]*AuditEntry{row(action), report}); got != report {
			t.Fatalf("current hold recorded after %s = %+v, want it", action, got)
		}
	}
	if got := CurrentHold([]*AuditEntry{{FromState: StateOpen, ToState: StateOpen, Action: "recovery-held",
		Params: map[string]string{HeldForParam: HeldForAgentReport}}, {FromState: StateOpen, ToState: StateOpen, Action: "evidence"}}); got == nil {
		t.Fatal("a repeated signal ended the wait for the agent's report")
	}
	// Rows that say nothing about the wait keep the hold.
	for _, action := range []string{"alert-matched", "node-confirmed", "provider-recovery-available", "recovery-available-again", "remove-first-deleting"} {
		if got := CurrentHold([]*AuditEntry{held("a"), row(action)}); got == nil || got.Result != "a" {
			t.Fatalf("current hold after %s = %+v, want a", action, got)
		}
	}
}

func TestCurrentHoldClearsPreviewOnNewRound(t *testing.T) {
	wait := StateAwaitingApproval
	held := &AuditEntry{FromState: wait, ToState: wait, Action: "recovery-held", Params: map[string]string{HeldForParam: HeldForImpactPreview}, Result: "automatic policy test held: waiting"}
	park := &AuditEntry{FromState: wait, ToState: wait, Actor: "system", Action: "approval-approved", Result: "re-parking: wait"}
	if CurrentHold([]*AuditEntry{held}) != held || CurrentHold([]*AuditEntry{held, park}) != nil {
		t.Fatal("preview wait must last until the new round")
	}
	held.Params = nil
	held.Result = "ordinary hold"
	if CurrentHold([]*AuditEntry{held, park}) != held {
		t.Fatal("a step name ended an unrelated hold")
	}
}
