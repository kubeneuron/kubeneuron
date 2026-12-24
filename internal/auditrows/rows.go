// SPDX-License-Identifier: Apache-2.0

// Package auditrows tells the controller's own audit rows from the rows of a
// playbook step.
//
// A playbook step may have any name, and the audit rows of a step have its name
// as their action. So the action alone does not tell a row the controller wrote
// about the incident from a row of a step with that name. The methods of
// Row tell them apart by the change of state and by the text, which is the same
// in this release, v1.0.0-rc.1 and v1.0.0-rc.2 where they write the row.
//
// Audit rows stay in the store over an upgrade. Whoever rewords one of these
// texts must keep the old one recognized here next to the new one.
package auditrows

import "strings"

// Row is the part of an audit entry that tells what kind of row it is.
type Row struct {
	From, To       string // states of the incident
	Action, Result string
}

// The incident states that the methods below compare. This package does not
// import pkg/types, so that pkg/types can use it.
const (
	executing  = "EXECUTING"
	evaluating = "EVALUATING"
)

// CloudRecoveryUnavailable starts the result of the row that sends a step back
// because its cloud recovery is not available.
const CloudRecoveryUnavailable = "cloud recovery unavailable"

// Actions and texts of the controller's own rows that move an incident between
// the starts of its steps.
const (
	RestartAction = "recover"
	RestartResult = "controller restarted mid-step; re-evaluating (idempotent action IDs)"

	EscalateAction = "escalate"
	EscalatingText = "; escalating "

	// QuiesceAgainResult has no counterpart in the releases up to
	// v1.0.0-rc.2: they wrote no row for the return to the quiesce step.
	QuiesceAgainAction = "quiesce-again"
	QuiesceAgainResult = "The node carries KubeNeuron's mark that it switched the accelerator stack off, and KubeNeuron holds no current record of the repair that did it; this incident goes back to its quiesce step so that KubeNeuron can restore the stack"
)

// StartsStep reports whether r starts a step. Nothing else moves an incident to
// EXECUTING.
func (r Row) StartsStep() bool {
	return r.To == executing && r.From != executing
}

// LeavesStep reports whether r moves the incident out of a step: the step
// ended, was held, or a row of the controller took the incident out of it.
func (r Row) LeavesStep() bool {
	return r.From == executing && r.To != executing
}

// RestartsStep reports whether r sent a step back after a controller restart.
func (r Row) RestartsStep() bool {
	return r.LeavesStep() && r.Action == RestartAction && r.Result == RestartResult
}

// HoldsStep reports whether r sent a step back because its cloud recovery is
// not available. The row has the name of the step.
func (r Row) HoldsStep() bool {
	return r.LeavesStep() && r.To == evaluating && strings.HasPrefix(r.Result, CloudRecoveryUnavailable)
}

// Escalates reports whether r moved the incident to the next playbook of its
// ladder.
func (r Row) Escalates() bool {
	return r.Action == EscalateAction && r.To == evaluating &&
		strings.Contains(r.Result, EscalatingText) && strings.Contains(r.Result, " (attempt ")
}

// ReturnsToQuiesce reports whether r took the incident back to its quiesce step.
func (r Row) ReturnsToQuiesce() bool {
	return r.Action == QuiesceAgainAction && r.From == r.To && strings.HasPrefix(r.Result, QuiesceAgainResult)
}
