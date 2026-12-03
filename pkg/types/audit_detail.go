// SPDX-License-Identifier: Apache-2.0

package types

import "strings"

// AuditDetailParam is the audit parameter that keeps the text behind a
// record's own sentence: an error from a cloud SDK or an agent, or a step's
// output. Such text can name a cloud account, a role, a provider ID, a node
// address or a GPU serial. A record of a kind that can carry such text has
// the parameter, empty when there was none, from this release on; a record
// of such a kind without it was written before, and its result may be that
// text itself.
const AuditDetailParam = "detail"

// AuditCauseParam is the audit parameter with the error behind a handover.
// It can carry the same text as AuditDetailParam, in records of every
// release.
const AuditCauseParam = "cause"

// AuditDetailsWithheld is the result an ordinary reader gets for a record
// written before AuditDetailParam whose result may be a cloud provider's or
// an agent's text.
const AuditDetailsWithheld = "details withheld: this record may hold text from a cloud provider or an agent; read it with kubeneuronctl incidents show --details"

// Post-step notes the controller writes as the result of a step that ended
// without output.
const (
	StepCompleteNote     = "step complete; evaluating next step"
	PlaybookCompleteNote = "playbook complete; verifying quiet window"
)

// DryRunPrefix starts the output of a simulated step: KubeNeuron's own
// sentence of what the step would have done.
const DryRunPrefix = "DRY-RUN:"

// FailedStepPrefix starts the result of a step that failed.
const FailedStepPrefix = "FAILED: "

// Prefixes of the record fields that kept an error's text before this
// release.
const (
	SuccessorRetryReasonPrefix  = "retrying after: "
	RemoveFirstUnavailableNoted = "remove-first replacement is not available for this node: "
)

// WithholdDetails is entries as an ordinary reader gets them: without the
// cause and detail parameters, and with AuditDetailsWithheld in place of a
// result that may be a cloud provider's or an agent's text. DetailsWithheld
// marks each entry that lost something. The entries are copies.
func WithholdDetails(entries []*AuditEntry) []*AuditEntry {
	if entries == nil {
		return nil
	}
	out := make([]*AuditEntry, len(entries))
	for i, e := range entries {
		if e != nil {
			kept := withholdDetails(*e)
			out[i] = &kept
		}
	}
	return out
}

func withholdDetails(e AuditEntry) AuditEntry {
	_, marked := e.Params[AuditDetailParam]
	if e.Params != nil {
		params := make(map[string]string, len(e.Params))
		for k, v := range e.Params {
			switch k {
			case AuditDetailParam, AuditCauseParam:
				if v != "" {
					e.DetailsWithheld = true
				}
			default:
				params[k] = v
			}
		}
		e.Params = params
		if len(params) == 0 {
			e.Params = nil
		}
	}
	if !marked && e.Result != "" && resultMayBeRaw(e) {
		e.Result = AuditDetailsWithheld
		e.DetailsWithheld = true
	}
	return e
}

// resultMayBeRaw reports whether e is of a kind whose result, before
// AuditDetailParam, could be a cloud provider's or an agent's text. It goes
// by the kind of record, not by what the text looks like.
func resultMayBeRaw(e AuditEntry) bool {
	switch {
	case e.Action == "escalate":
		return true
	case strings.HasPrefix(e.Result, FailedStepPrefix):
		// A failed step: the only record whose result starts so.
		return true
	case e.Actor == "system" && e.FromState == StateExecuting && (e.ToState == StateEvaluating || e.ToState == StateVerifying):
		// A step that ended, or a step held for its cloud, recorded under the
		// step's name: the result was the step's output or the hold's error,
		// unless it is one of these notes or a simulated step's own sentence. The controller's own moves out of
		// EXECUTING have their own actions.
		if ownTransitionActions[e.Action] || strings.HasPrefix(e.Result, DryRunPrefix) {
			return false
		}
		return e.Result != StepCompleteNote && e.Result != PlaybookCompleteNote
	case e.Action == "successor-retrying":
		return true
	case strings.HasPrefix(e.Action, "successor-"):
		switch strings.TrimPrefix(e.Action, "successor-") {
		case SuccessorReplaced, SuccessorReleased, SuccessorNotCreated, SuccessorHandedOver, SuccessorCapacityDenied:
			return true
		}
	case e.Action == "remove-first-"+RemoveFirstNotStarted:
		return true
	}
	return false
}

// ownTransitionActions are the actions of the controller's own moves out of
// EXECUTING, whose results are its own sentences in every release.
var ownTransitionActions = map[string]bool{
	"recover": true, "recover-confirmed-delete": true, "recover-confirmed-replacement": true,
	"recover-restored-plan": true, "recover-confirmed-recycle": true, "recover-confirmed-replace": true,
	"verify": true, "verify-owner-replacement": true, "evaluate": true, "observe-threshold": true,
	"recycle-skipped": true, "interruption-ended": true, "node-replaced": true, "node-unknown": true,
}

// WithholdRecordDetails is inc as an ordinary reader gets it: a successor
// or remove-first reason that kept an error's text is replaced by
// AuditDetailsWithheld. inc itself is not changed.
func WithholdRecordDetails(inc *Incident) *Incident {
	if inc == nil {
		return nil
	}
	out := inc
	if s := inc.Successor; s != nil && strings.HasPrefix(s.Reason, SuccessorRetryReasonPrefix) {
		out = out.Clone()
		out.Successor.Reason = AuditDetailsWithheld
	}
	if r := inc.RemoveFirst; r != nil && strings.HasPrefix(r.Reason, RemoveFirstUnavailableNoted) {
		if out == inc {
			out = out.Clone()
		}
		out.RemoveFirst.Reason = AuditDetailsWithheld
	}
	return out
}
