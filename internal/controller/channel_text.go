// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"

	"github.com/kubeneuron/kubeneuron/internal/actuator"
	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/mutation"
	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/stepfailure"
	"github.com/kubeneuron/kubeneuron/internal/owntext"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// failure gives the channels and the audit KubeNeuron's own description.
// A cloud SDK or agent error can contain identifiers or response bodies.
// Classify it before either use. Keep the underlying diagnostic in logs.
// Build failures with ownFailure or errorFailure (TestChannelTextIsOurOwn).
type failure struct {
	signalRecurred bool
	said           string
	auditDetail    string
	// denied is the refusal behind a failed add-first step whose successor
	// the cloud refused. Where the ladder ends, the handover says what the
	// cloud refused (ladderEnd).
	denied                *deniedSuccessor
	cloudDiagnosticLogged bool
	mutationOutcome       string
}

// cause returns the classified reason saved on the handover row.
func (f failure) cause() string {
	if f.auditDetail != "" {
		return f.auditDetail
	}
	return f.said
}

// ownFailure is a reason KubeNeuron wrote itself, with nothing from a cloud or
// an agent in it.
func ownFailure(text string) failure { return failure{said: text} }

// errorFailure records the stage and error class. The channels get what and the
// sentence that names err's kind, on machine when it is not "".
func errorFailure(what string, err error, machine string) failure {
	said := what
	if machine != "" {
		said += " on machine " + machine
	}
	if why := errorKind(err); why != "" {
		said += ": " + why
	}
	f := failure{said: said, auditDetail: what + ": " + stepFailureDetail(err)}
	var outcome *mutation.Failure
	if refusal := deletePoolRefusal(err); refusal != "" {
		f.mutationOutcome = "The replacement was refused because " + refusal
	} else if errors.As(err, &outcome) {
		f.mutationOutcome = mutationReason(outcome)
	}
	var failed cloudMutationError
	if errors.As(err, &failed) && failed.logged {
		f.said += cloudLogHint
		f.cloudDiagnosticLogged = true
	}
	var denied deniedSuccessor
	if errors.As(err, &denied) {
		f.denied = &denied
	}
	return f
}

// stepFailureDetail retains guidance from the controller. An outer wrapper
// can add a dependency's text, so only display the identified error itself.
func stepFailureDetail(err error) string {
	if outcome, ok := err.(*mutation.Failure); ok {
		return mutationReason(outcome)
	}
	if owntext.Is(err) {
		return err.Error()
	}
	var denied deniedSuccessor
	var mutationErr cloudMutationError
	var provider *providerRefusal
	var health *healthRefusal
	var stays nodeStaysCordoned
	var unfinished uncordonUnfinished
	var restriction *removefirst.PoolRestriction
	var held *poolHeldError
	var stopped *platform.DrainStopped
	var eviction *platform.EvictionFailed
	switch {
	case errors.As(err, &stopped):
		return errorKind(err) + ": " + stopped.Detail
	case errors.As(err, &eviction):
		return "the eviction of " + eviction.Pod + " failed: " + failedStepResult(err)
	case errors.As(err, &denied):
		// why is the capacity guidance, prepared without the cloud's message.
		return "replacement capacity unavailable: " + denied.why
	case errors.As(err, &mutationErr):
		return mutationErr.Error()
	case errors.As(err, &provider):
		return provider.Error()
	case errors.As(err, &health):
		return health.Error()
	case errors.As(err, &stays):
		return stays.Error()
	case errors.As(err, &unfinished):
		return unfinished.Error()
	case errors.As(err, &restriction):
		return restriction.Error()
	case errors.As(err, &held):
		return held.msg
	}
	return failedStepResult(err)
}

// successorRetryReason is independent of the cloud response. The audit
// distinguishes error classes even when the notification stays the same.
const successorRetryReason = "retrying after a failed step; the controller log has the error"

// withDetails is f.said for a channel, with where to read the rest when the
// channel does not get all of it.
func (f failure) withDetails(id string) string {
	if f.auditDetail == "" {
		return f.said
	}
	return f.said + ". " + detailsHint(id)
}

func detailsHint(id string) string {
	return "Details: kubeneuronctl incidents show " + id + " --details"
}

// stepDoneMessage is the notification of a step that succeeded. Its output
// is not in it: that is the agent's or the cloud's text, kept in the audit.
func stepDoneMessage(step string, simulated, reported bool, id string) string {
	if simulated {
		return "step " + step + ": dry run"
	}
	if !reported {
		return "step " + step + " done"
	}
	return "step " + step + " done. " + detailsHint(id)
}

// errorKind is a sentence for the kind of err that the channels may carry, or
// "" when err is of no kind KubeNeuron knows.
func errorKind(err error) string {
	if refusal := deletePoolRefusal(err); refusal != "" {
		return refusal
	}
	var outcome *mutation.Failure
	var hold *cloud.RecoveryHold
	switch {
	case errors.Is(err, cloud.ErrReplacementCapacity):
		return "the cloud did not give a machine for the replacement (capacity or quota), and nothing was deleted"
	case errors.As(err, &outcome):
		return mutationReason(outcome)
	case errors.As(err, &hold) && hold.Message() != "":
		// Message, not Error: the hold's Error can carry its Cause, which is
		// the provider's text.
		return hold.Message()
	case errors.Is(err, addfirst.ErrOldInstanceGone):
		return "the old machine is gone, and its replacement serves in its place"
	case errors.Is(err, cloud.ErrNeedsOperator):
		return "the cloud left the replacement in a state that KubeNeuron does not change on its own"
	case errors.Is(err, cloud.ErrRecycleNotViable):
		return "the cloud cannot restart this machine in place"
	case errors.Is(err, cloud.ErrAddFirstUnavailable):
		return "the node's pool cannot add a replacement first"
	case errors.Is(err, cloud.ErrRemoveFirstUnavailable):
		return "the node's pool cannot replace the node by removing it first"
	case errors.Is(err, cloud.ErrIdentityChanged):
		return "the machine behind the node changed"
	case errors.Is(err, actuator.ErrStoredActionDiffers):
		return actuator.ErrStoredActionDiffers.Error()
	case errors.Is(err, errNodePausedLeaseEnded):
		return errNodePausedLeaseEnded.Error()
	case errors.Is(err, errRestartHeldLeaseEnded):
		return errRestartHeldLeaseEnded.Error()
	case errors.Is(err, errAgentStepFailed):
		return "the node's agent reported that the action failed"
	case errors.Is(err, errNodeStaysCordoned):
		return errNodeStaysCordoned.Error()
	case errors.Is(err, errUncordonUnfinished):
		return errUncordonUnfinished.Error()
	case errors.Is(err, errPoolNotAsPlanned):
		return errPoolNotAsPlanned.Error()
	case errors.Is(err, errPoolNotConfirmed):
		return errPoolNotConfirmed.Error()
	case errors.Is(err, context.DeadlineExceeded):
		return stepfailure.Timeout
	case errors.Is(err, context.Canceled):
		return "the step was cancelled"
	}
	return dependencyErrorKind(err)
}

// cloudMachine is the short name of the incident's machine for a step that
// acts on it through the cloud, or "".
func cloudMachine(inc *types.Incident, action string) string {
	if inc.CloudIdentity == nil || (action != "platform.replace_node" && action != "platform.recycle_node") {
		return ""
	}
	return machineName(inc.CloudIdentity.ProviderID)
}

// errAgentStepFailed marks a step that the node's agent ran and reported as
// failed. Its diagnostic belongs in the controller log.
var errAgentStepFailed = errors.New("the agent reported a failure")

type agentStepError struct {
	op, detail string
}

func (e agentStepError) Error() string {
	return fmt.Sprintf("agent.%s failed: %s", e.op, e.detail)
}

func (e agentStepError) Is(target error) bool { return target == errAgentStepFailed }
