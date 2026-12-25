// SPDX-License-Identifier: Apache-2.0

package types

import "testing"

// A decision ends what an earlier hold says, whatever reason the person gave.
func TestReasonDoesNotKeepAHold(t *testing.T) {
	for _, reason := range []string{"looks fine", "re-parking: wait"} {
		trail := []*AuditEntry{
			{Actor: "system", Action: "recovery-held", FromState: StateAwaitingApproval, ToState: StateAwaitingApproval, Result: "cordon held"},
			{Actor: "operator", Action: "approval-approved", FromState: StateAwaitingApproval, ToState: StateAwaitingApproval, Result: reason},
		}
		if held := CurrentHold(trail); held != nil {
			t.Errorf("reason %q: the hold still shows after the decision", reason)
		}
	}
}
