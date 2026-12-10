// SPDX-License-Identifier: Apache-2.0

package types

import "testing"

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
