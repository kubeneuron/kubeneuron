// SPDX-License-Identifier: Apache-2.0

package types

import (
	"maps"
	"slices"
)

// CurrentHold is the last recovery-held row recorded since the incident last
// changed state, had an approval decision recorded, or wrote a row that ends
// what a hold says (holdSupersedingActions), in audit order; nil when there
// is none. A hold recorded before any of these no longer describes the step
// the incident waits at. A hold that has ended writes no row, so the row says
// what held the step when it was recorded, not that it still holds.
func CurrentHold(trail []*AuditEntry) *AuditEntry {
	var held *AuditEntry
	for _, e := range trail {
		if e == nil {
			continue
		}
		switch {
		case e.FromState != e.ToState:
			held = nil
		case e.auditRow().StepNamed():
			continue
		case isApprovalDecision(e.Action), holdSupersedingActions[e.Action]:
			held = nil
		case e.Action == "recovery-held" && e.ToState != StateExecuting:
			held = e
		}
	}
	return held
}

// holdSupersedingActions are the rows written without a change of state that
// say the incident now waits for something other than a hold, or has moved
// to another step. The panel keeps a copy (HOLD_SUPERSEDING_ACTIONS).
var holdSupersedingActions = map[string]bool{
	// It waits for another repair, the node's agent, the provider or the
	// policy's recovery scope.
	"wait-for-node-repair":          true,
	"wait-for-repair-step":          true,
	"agent-start-held":              true,
	"provider-recovery-unavailable": true,
	"recovery-unavailable":          true,
	// It moved to another step or rung.
	"escalate":                      true,
	"quiesce-again":                 true,
	"recycle-skipped":               true,
	"recover-confirmed-delete":      true,
	"recover-confirmed-replacement": true,
	"recover-restored-plan":         true,
	"recover-confirmed-recycle":     true,
	"recover-confirmed-replace":     true,
}

// HoldSupersedingActions lists the actions after which CurrentHold returns
// no earlier hold, sorted.
func HoldSupersedingActions() []string {
	return slices.Sorted(maps.Keys(holdSupersedingActions))
}

func isApprovalDecision(action string) bool {
	switch action {
	case "approval-approved", "approval-rejected", "approval-withdrawn":
		return true
	}
	return false
}
