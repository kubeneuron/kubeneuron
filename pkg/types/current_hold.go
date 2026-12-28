// SPDX-License-Identifier: Apache-2.0

package types

import (
	"maps"
	"slices"
)

// CurrentHold is the last recovery-held row recorded since the incident last
// changed state, had an approval decision recorded, or wrote a row that ends
// what a hold says (holdSupersedingActions, agentReportWaitEnds), in audit
// order; nil when there is none. A hold recorded before any of these no longer
// describes the step the incident waits at. Any other hold that has ended
// writes no row, so the row says what held the step when it was recorded, not
// that it still holds.
func CurrentHold(trail []*AuditEntry) *AuditEntry {
	var held *AuditEntry
	for _, e := range trail {
		if e == nil {
			continue
		}
		switch {
		case repeatHold(held) && e.auditRow().RestartsStep():
			// The sweep may have checked a repeat before the walk
			// recovered the interrupted step in the same pass.
			continue
		case e.FromState != e.ToState:
			held = nil
		case e.Action == "recovery-held" && e.Params[HeldForParam] == HeldForImpactPreview:
			// A step name at the start of the text can look like a park.
			held = e
		case e.auditRow().StepNamed():
			// A fresh park may leave the state unchanged.
			if e.ToState == StateAwaitingApproval && held != nil && held.Params[HeldForParam] == HeldForImpactPreview {
				held = nil
			}
			continue
		case isApprovalDecision(e.Action), holdSupersedingActions[e.Action]:
			held = nil
		case repeatHold(held) && repeatRecorded[e.Action]:
			held = nil
		case agentReportWaitEnds[e.Action]:
			if held != nil && held.Params[HeldForParam] == HeldForAgentReport {
				held = nil
			}
		case e.Action == "recovery-held" && (e.ToState != StateExecuting || repeatHold(e)):
			held = e
		}
	}
	return held
}

func repeatHold(e *AuditEntry) bool {
	return e != nil && (e.Params[HeldForParam] == HeldForRepeatReadiness ||
		e.Params[HeldForParam] == HeldForReplacementRepeat)
}

// These rows can follow the repeat check without a change of state.
var repeatRecorded = map[string]bool{
	"add-first-delete-intent": true, "remove-first-delete-repeated": true,
	"remove-first-resizing": true, "remove-first-done": true,
}

const (
	// HeldForRepeatReadiness marks a check of a recorded replacement,
	// which can still be in EXECUTING after a controller restart.
	HeldForRepeatReadiness = "repeat-readiness"
	// HeldForReplacementRepeat marks a change to a shown repeat hold.
	// Another check held the delete or resize, the delete request could
	// not be recorded, or the resize has no recorded result.
	HeldForReplacementRepeat = "replacement-repeat"
	// HeldForParam, on a recovery-held row, names what the hold waits for.
	HeldForParam = "held_for"
	// HeldForAgentReport: only a metric alert reported the fault, and the
	// incident waits for the next report of the node's agent.
	HeldForAgentReport = "alert-node-report"
	// HeldForImpactPreview marks the wait before a new approval round.
	HeldForImpactPreview = "impact-preview"
)

// agentReportWaitEnds are the rows that end a HeldForAgentReport hold and no
// other: the agent lists the GPU of the alert, or the node itself reported the
// fault. The panel keeps a copy (AGENT_REPORT_WAIT_ENDS).
var agentReportWaitEnds = map[string]bool{"alert-matched": true, "node-confirmed": true}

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
	// It waits for a decision and not for room in a queue any more: a channel
	// took the approval request, or no channel is configured.
	"approval-request-queued":     true,
	"approval-request-no-channel": true,
	// It moved to another step or rung.
	"escalate":                      true,
	"quiesce-again":                 true,
	"start-again":                   true,
	"recycle-skipped":               true,
	"recover-confirmed-delete":      true,
	"recover-confirmed-replacement": true,
	"recover-restored-plan":         true,
	"recover-confirmed-recycle":     true,
	"recover-confirmed-replace":     true,
}

// RepeatHoldEndActions lists the actions that end only repeat holds.
func RepeatHoldEndActions() []string {
	return slices.Sorted(maps.Keys(repeatRecorded))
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
