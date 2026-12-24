// SPDX-License-Identifier: Apache-2.0

package types

import "strings"

// AuditDetailParam holds a successful step's output, which can include a
// node address or a GPU serial number. Output starting with DryRunPrefix
// goes in the result instead and leaves the detail empty. For a failed
// step, a hold on recovery or a handover, any detail is KubeNeuron's own
// explanation. Underlying agent and cloud errors belong in the controller log.
//
// Even an empty parameter tells WithholdDetails to keep the result.
// Without the marker, it checks the record kind because older results can
// contain the original output or error. Playbook steps cannot supply the
// marker because its name starts with ReservedParamPrefix.
const AuditDetailParam = ReservedParamPrefix + "detail"

// ReservedParamPrefix starts the names of the audit parameters only the
// controller writes. Playbook validation refuses a step parameter with it.
const ReservedParamPrefix = "kubeneuron."

// AuditCauseParam holds KubeNeuron's reason for a handover. Older records
// can contain the original error here. WithholdDetails removes the parameter
// in either case.
const AuditCauseParam = "cause"

// AuditDetailsWithheld is the result an ordinary reader gets for a record
// written before AuditDetailParam whose result may be a cloud provider's or
// an agent's text.
const AuditDetailsWithheld = "details withheld: this record may hold text from a cloud provider or an agent; read it with kubeneuronctl incidents show <id> --details"

// The controller uses these results for successful steps even when the
// detail holds output. A simulation message takes their place.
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

// WithholdDetails copies the entries for an ordinary read. It removes the
// cause and detail parameters and replaces potentially raw results from
// older records with AuditDetailsWithheld. It sets DetailsWithheld when it
// removes a nonempty value or replaces a result.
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
	case StepEndRecord(e.FromState, e.ToState, e.Actor):
		// A step that ended, or a step held for its cloud, recorded under the
		// step's name: the result was the step's output or the hold's error,
		// unless it is one of these notes or a simulated step's own sentence.
		// The controller's own moves out of EXECUTING have records of the
		// same shape, under actions a step may also be named, so theirs are
		// withheld too.
		if strings.HasPrefix(e.Result, DryRunPrefix) {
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
	case e.Action == "remove-first-"+RemoveFirstNotStarted, e.Action == "remove-first-"+RemoveFirstNeedsOperator:
		return true
	case RecoveryHeldRecord(e.Action):
		return true
	}
	return false
}

// RecoveryHeldRecord reports whether action records that a policy or the
// cloud provider holds the incident's recovery. Before AuditDetailParam, its
// reason could carry the text of the error that held it.
func RecoveryHeldRecord(action string) bool {
	return action == "recovery-unavailable" || action == "provider-recovery-unavailable"
}

// StepEndRecord reports whether a record of this shape is the controller's
// move out of EXECUTING to EVALUATING or VERIFYING: a step that ended, or one
// of the controller's own moves, such as a restart's.
func StepEndRecord(from, to IncidentState, actor string) bool {
	return actor == "system" && from == StateExecuting && (to == StateEvaluating || to == StateVerifying)
}

// reasonMayBeRaw reports whether the reason can be a cloud provider's text:
// an earlier release kept one while it retried a step, behind a prefix of its
// own, and as the reason of an operation it ended. What such a text looks
// like does not matter. The reason of a settled operation is what the
// operator found, in every release.
func (s *SuccessorRecord) reasonMayBeRaw() bool {
	if s.Reason == "" {
		return false
	}
	return strings.HasPrefix(s.Reason, SuccessorRetryReasonPrefix) || (!s.Open() && s.Outcome != SettledByOperator && !s.OwnReason)
}

// reasonMayBeRaw is SuccessorRecord.reasonMayBeRaw for a remove-first plan.
func (r *RemoveFirstRecord) reasonMayBeRaw() bool {
	if r.Reason == "" {
		return false
	}
	return strings.HasPrefix(r.Reason, RemoveFirstUnavailableNoted) || (!r.Open() && r.Outcome != SettledByOperator && !r.OwnReason)
}

// WithholdRecordDetails is inc as an ordinary reader gets it: a successor
// or remove-first reason that kept an error's text is replaced by
// AuditDetailsWithheld. Pool membership lists and the name of a
// departing successor are withheld.
// inc itself is not changed.
func WithholdRecordDetails(inc *Incident) *Incident {
	return withholdRecordDetails(inc, false)
}

// DiagnosticRecord keeps the diagnostic reason and member names
// but omits the AKS snapshot with resource IDs even for diagnostics.
func DiagnosticRecord(inc *Incident) *Incident {
	return withholdRecordDetails(inc, true)
}

func withholdRecordDetails(inc *Incident, diagnostics bool) *Incident {
	if inc == nil {
		return nil
	}
	keys := []string{"aks_members"}
	if !diagnostics {
		keys = append(keys, "members", "members_elsewhere", "leaving")
	}
	hasPrivateState := func(state map[string]string) bool {
		for _, key := range keys {
			if _, ok := state[key]; ok {
				return true
			}
		}
		return false
	}
	out := inc
	if s := inc.Successor; s != nil {
		hideReason := !diagnostics && s.reasonMayBeRaw()
		if hideReason || hasPrivateState(s.State) {
			out = inc.Clone()
			if hideReason {
				out.Successor.Reason = AuditDetailsWithheld
			}
			for _, key := range keys {
				delete(out.Successor.State, key)
			}
		}
	}
	if r := inc.RemoveFirst; r != nil {
		hideReason := !diagnostics && r.reasonMayBeRaw()
		if hideReason || hasPrivateState(r.State) {
			if out == inc {
				out = inc.Clone()
			}
			if hideReason {
				out.RemoveFirst.Reason = AuditDetailsWithheld
			}
			for _, key := range keys {
				delete(out.RemoveFirst.State, key)
			}
		}
	}
	return out
}
