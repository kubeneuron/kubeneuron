// SPDX-License-Identifier: Apache-2.0

package types

import (
	"time"

	"github.com/kubeneuron/kubeneuron/internal/auditrows"
)

// RecoveryAvailability is the last recorded eligibility assessment, not a
// current authorization or evidence that recovery succeeded.
type RecoveryAvailability struct {
	OwnerID    string    `json:"owner_id,omitempty"`
	Source     string    `json:"source"`
	Status     string    `json:"status"`
	Reason     string    `json:"reason"`
	ObservedAt time.Time `json:"observed_at"`
}

// RecoveryAvailabilityFromAudit projects persisted assessments in audit order.
// No assessment is unknown; it must never be rendered as available.
func RecoveryAvailabilityFromAudit(trail []*AuditEntry) *RecoveryAvailability {
	seen := map[string]bool{}
	var eligible *RecoveryAvailability
	for i := len(trail) - 1; i >= 0; i-- {
		e := trail[i]
		if e == nil {
			continue
		}
		// Once verification begins or the incident closes, an earlier wait
		// for another repair no longer describes its current step.
		row := e.auditRow()
		if row.Control("verify-owner-replacement", "node-repair-released") || e.ToState.Terminal() {
			seen["node-repair"] = true
		}
		if e.FromState != e.ToState {
			seen["repair-step"] = true
		}
		source, status := "", ""
		switch e.Action {
		case "wait-for-repair-step":
			source, status = "repair-step", "unavailable"
		case "wait-for-node-repair":
			source, status = "node-repair", "unavailable"
		case "provider-recovery-unavailable":
			source, status = "provider", "unavailable"
		case "provider-recovery-available":
			source, status = "provider", "eligible"
		case "recovery-unavailable":
			source, status = "policy", "unavailable"
		case "recovery-available", "recovery-available-again":
			source, status = "policy", "eligible"
		}
		if source == "" || seen[source] || row.StepNamed() {
			continue
		}
		// WithholdDetails can replace both an older denial and a step
		// outcome with the same text. Do not infer either a denial or
		// eligibility from before this row. A removed parameter alone
		// does not obscure the public result.
		if e.DetailsWithheld && e.Result == AuditDetailsWithheld && row.NeedsResult() {
			return nil
		}
		seen[source] = true
		assessment := &RecoveryAvailability{Source: source, Status: status, Reason: e.Result, ObservedAt: e.Time}
		if source == "node-repair" || source == "repair-step" {
			assessment.OwnerID = e.Params["owner_id"]
		}
		// A satisfied condition cannot clear another condition's denial.
		if status == "unavailable" {
			return assessment
		}
		if eligible == nil {
			eligible = assessment
		}
	}
	return eligible
}

func (e *AuditEntry) auditRow() auditrows.Row {
	return auditrows.Row{From: string(e.FromState), To: string(e.ToState), Actor: e.Actor, Action: e.Action, Result: e.Result, Params: e.Params}
}
