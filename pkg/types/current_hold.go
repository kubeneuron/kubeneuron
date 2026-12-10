// SPDX-License-Identifier: Apache-2.0

package types

// CurrentHold is the last recovery-held row recorded since the incident last
// changed state or had an approval decision recorded, in audit order; nil when
// there is none. A hold recorded before either no longer describes the step
// the incident waits at. A hold that has ended writes no row, so the row says
// what held the step when it was recorded, not that it still holds.
func CurrentHold(trail []*AuditEntry) *AuditEntry {
	var held *AuditEntry
	for _, e := range trail {
		if e == nil {
			continue
		}
		switch {
		case e.FromState != e.ToState, isApprovalDecision(e.Action):
			held = nil
		case e.Action == "recovery-held":
			held = e
		}
	}
	return held
}

func isApprovalDecision(action string) bool {
	switch action {
	case "approval-approved", "approval-rejected", "approval-withdrawn":
		return true
	}
	return false
}
