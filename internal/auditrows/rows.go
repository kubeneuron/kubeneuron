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

import (
	"slices"
	"strings"
)

// Row is the part of an audit entry that tells what kind of row it is.
type Row struct {
	From, To              string // states of the incident
	Actor, Action, Result string
	Params                map[string]string
}

// The incident states that the methods below compare. This package does not
// import pkg/types, so that pkg/types can use it.
const (
	executing  = "EXECUTING"
	evaluating = "EVALUATING"
	verifying  = "VERIFYING"
	awaiting   = "AWAITING_APPROVAL"
)

const (
	controllerActor = "system"

	// ApprovalRoundParam names the round on a request or withdrawal.
	ApprovalRoundParam = "approval_round"

	// ApprovalDecisionParam names the decision on a person's vote and on the
	// row that hands a rejected step over. Releases up to v1.0.0-rc.2 wrote it
	// on no vote, and v1.0.0-rc.1 on neither.
	ApprovalDecisionParam = "approval_decision"

	// The action of a vote names its decision too.
	votePrefix = "approval-"
	approved   = "approved"
	rejected   = "rejected"

	// rejectedResult is the whole result that v1.0.0-rc.1 wrote on the row of a
	// rejected step.
	rejectedResult = "approval rejected"

	// SettledAction is the row of a person who settled an earlier successor.
	// It is written in whatever state the incident is, and its result is the
	// reason that person gave.
	SettledAction = "earlier-successor-settled"
	settledParam  = "operation"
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

	// StartAgainResult has no counterpart in the releases up to v1.0.0-rc.2:
	// they went on with the next step.
	StartAgainAction = "start-again"
	StartAgainResult = "At least one earlier step was a dry run, and KubeNeuron now runs steps for real; the playbook starts again from its first step"
)

// The controller closes an incident on an absent node with NodeGoneAction
// if it recorded the node's UID, and NodeUnknownAction otherwise.
const (
	NodeGoneAction    = "node-gone"
	NodeUnknownAction = "node-unknown"
)

// IsVanishedNodeAction recognizes the actions used for an absent node,
// including the old name that implied a replacement. Check the transition
// separately as an orphaned step can leave EXECUTING with the same action.
func IsVanishedNodeAction(action string) bool {
	return action == NodeGoneAction || action == NodeUnknownAction || action == "node-replaced"
}

// ResolveAction includes historical resolutions for which the audit did
// not record whether the health check ran. Only ResolveUncheckedAction
// explicitly says the controller skipped the check.
const (
	ResolveAction          = "resolve"
	ResolveUncheckedAction = "resolve-unchecked"
)

// VerificationResolution also recognizes historical closes without proof
// that a health check ran. These keep their original recovery credit.
func (r Row) VerificationResolution() bool {
	return r.Actor == controllerActor && r.From == verifying && r.To == "RESOLVED" && r.Action == ResolveAction
}

// UncheckedResolution excludes steps with the same name and manual closes.
func (r Row) UncheckedResolution() bool {
	return r.Actor == controllerActor && r.From == verifying && r.To == "RESOLVED" && r.Action == ResolveUncheckedAction
}

// Texts that say whether a step ran for real.
const (
	// StepOutcomePrefix starts the outcome of a step. The start of a step has
	// its own prefix. Releases that recorded no outcome wrote the words below
	// on the start itself.
	StepOutcomePrefix = "step-outcome: "
	ExecutingPrefix   = "executing "
	SimulatingPrefix  = "simulating "
	UnknownPrefix     = "unknown "

	// SimulatedPrefix starts the result of a simulated step
	// (types.DryRunPrefix).
	SimulatedPrefix = "DRY-RUN:"
)

// StartsStep reports whether r starts a step. Nothing else moves an incident to
// EXECUTING.
func (r Row) StartsStep() bool {
	return r.To == executing && r.From != executing
}

// StepRecord reports whether r is a record of a step itself: its start, or a
// note or an outcome written while the step ran or was recovered. Only then
// does the text of the result say what the step did. A person's words can
// start with the same text, but are stored on other rows: a vote while the
// incident waits, or the settlement of an earlier successor, which no step
// record looks like, since a step's outcome never names an operation.
func (r Row) StepRecord() bool {
	return r.StartsStep() || r.From == r.To && (r.To == executing || r.To == evaluating) && !r.settles()
}

func (r Row) settles() bool {
	return r.Action == SettledAction && r.Params[settledParam] != ""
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

// StartsAgain reports whether r took the incident back to the first step of its
// playbook because an earlier step was only simulated.
func (r Row) StartsAgain() bool {
	return r.Action == StartAgainAction && (r.From == r.To || r.From == verifying && r.To == evaluating) &&
		strings.HasPrefix(r.Result, StartAgainResult)
}

// RunMode says whether a step ran for real.
type RunMode int

const (
	// RunNotRecorded says nothing: the record names no mode, or the step did
	// not start. It must not be read as "nothing ran for real".
	RunNotRecorded RunMode = iota
	RunSimulated
	RunLive
	// RunUnknown is a step sent for real whose result is not known. A
	// simulated step always has a known result.
	RunUnknown
)

// Real reports whether the step ran, or may have run, for real.
func (m RunMode) Real() bool { return m == RunLive || m == RunUnknown }

// StepRunMode reads the result text of a step record: an outcome, or the start
// written by a release that recorded no outcome. The caller has to know that a
// step wrote the text: a person's words can be the same (see StepRecord).
func StepRunMode(result string) RunMode {
	mode, outcome := strings.CutPrefix(result, StepOutcomePrefix)
	switch {
	case strings.HasPrefix(mode, SimulatingPrefix):
		return RunSimulated
	case strings.HasPrefix(mode, ExecutingPrefix):
		return RunLive
	case outcome && strings.HasPrefix(mode, UnknownPrefix):
		return RunUnknown
	}
	return RunNotRecorded
}

// RunMode is what r says about how its step ran. The row that ends a simulated
// step says so in every release.
func (r Row) RunMode() RunMode {
	switch {
	case r.LeavesStep():
		if (r.To == evaluating || r.To == verifying) && strings.HasPrefix(r.Result, SimulatedPrefix) {
			return RunSimulated
		}
	case r.StepRecord() && (r.StartsStep() || strings.HasPrefix(r.Result, StepOutcomePrefix)):
		return StepRunMode(r.Result)
	}
	return RunNotRecorded
}

// Runs names the steps of one attempt by how they ran, latest first.
type Runs struct {
	// Simulated are the steps whose last record of a mode is a simulation.
	Simulated []string
	// Real are the steps with any record that they ran, or may have run, for
	// real.
	Real []string
}

// AttemptRuns reads the present attempt of the incident's playbook. rows are
// all rows of the incident, oldest first.
//
// An attempt begins where the incident opened, escalated or started again. The
// return to the quiesce step does not begin one here: the steps before the
// quiesce step are not repeated after it.
func AttemptRuns(rows []Row) Runs {
	var runs Runs
	seen, ran := map[string]bool{}, map[string]bool{}
	for _, r := range slices.Backward(rows) {
		if r.Escalates() || r.StartsAgain() || r.Control("open") {
			break
		}
		mode := r.RunMode()
		if mode == RunNotRecorded {
			continue
		}
		if mode.Real() && !ran[r.Action] {
			ran[r.Action] = true
			runs.Real = append(runs.Real, r.Action)
		}
		if mode == RunSimulated && !seen[r.Action] {
			runs.Simulated = append(runs.Simulated, r.Action)
		}
		seen[r.Action] = true
	}
	return runs
}

// Control matches actions that the controller never writes as the exit from
// a step to EVALUATING or VERIFYING. For those exits use Escalates or
// RestartsStep instead.
func (r Row) Control(actions ...string) bool {
	return slices.Contains(actions, r.Action) && !r.StepNamed()
}

// StepNamed recognizes the shapes written under a playbook step's name.
// The controller can also write some of these shapes (e.g. restart).
func (r Row) StepNamed() bool {
	switch {
	case r.StartsStep():
		return true
	case r.To == awaiting && r.From != awaiting:
		return true
	case r.LeavesStep():
		return r.To == evaluating || r.To == verifying
	case r.rejectsStep():
		return true
	case r.From != r.To || r.settles() || r.vote():
		return false
	}
	return slices.ContainsFunc(stepResultPrefixes[r.To], func(prefix string) bool {
		return strings.HasPrefix(r.Result, prefix)
	})
}

// AsksForApproval reports whether r asks for approval of the step it names.
func (r Row) AsksForApproval() bool {
	return r.To == awaiting && r.StepNamed()
}

// ApprovalVote recognizes the human decision recorded while a round waits.
// The voter can give any reason, including the text of an approval request.
func (r Row) ApprovalVote(decision string) bool {
	return r.Actor != "" && r.vote() && r.Action == votePrefix+decision
}

// vote tells a person's vote from the repeated request of a step named like
// one. The controller writes the request, with no parameters or with those of
// the round. A vote names no round but its decision. Without a parameter, as an
// earlier release could store it, the vote of a person called system looks like
// the request and is taken for one.
func (r Row) vote() bool {
	if r.From != awaiting || r.To != awaiting || r.Action != votePrefix+approved && r.Action != votePrefix+rejected {
		return false
	}
	return r.Actor != controllerActor || len(r.Params) > 0 && r.Params[ApprovalRoundParam] == ""
}

// rejectsStep reports whether r hands over the step a person rejected. The row
// has the name of the step. In v1.0.0-rc.1 only its text says so when that
// person is called system.
func (r Row) rejectsStep() bool {
	return r.From == awaiting && r.To == "NEEDS_HUMAN" &&
		(r.Params[ApprovalDecisionParam] == rejected || r.Result == rejectedResult || r.Actor != "" && r.Actor != controllerActor)
}

// NeedsResult reports whether the states alone leave a step note, a
// recovered outcome or a repeated approval request possible.
func (r Row) NeedsResult() bool {
	return r.From == r.To && (r.To == executing || r.To == evaluating || r.To == awaiting)
}

// ApprovalRequestPrefixes lists the possible starts of the result of a
// repeated request. A match still needs the provenance checks in StepNamed.
func ApprovalRequestPrefixes() []string {
	return slices.Clone(stepResultPrefixes[awaiting])
}

// Same-state rows under a step name include repeated requests, step notes
// and outcomes recovered after a restart. Keep the panel's table in sync.
var stepResultPrefixes = map[string][]string{
	executing: {"checkpoint: ", "FAILED: ", "step-outcome: "},
	evaluating: {
		"step-outcome: executing ", "step-outcome: simulating ",
		"step-outcome: unknown ", "step-outcome: not started ",
	},
	awaiting: {
		"step requires human approval",
		"This step creates one temporary additional node in ",
		"not starting the step: ",
		"not executing approved step: ",
		"not executing the withdrawn round's step: ",
		"re-parking: ",
		"automatic policy ",
		"Automatic replacement did not run: ",
	},
}
