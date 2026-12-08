// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"

	"github.com/kubeneuron/kubeneuron/internal/actuator"
	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/mutation"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// failure is why the ladder moves on, in two texts. said is KubeNeuron's own
// sentence and the only one the notification channels get: the error behind
// it comes from a cloud SDK or an agent and can name a cloud account, a role,
// a full provider ID or a GPU serial. full adds that error and is kept in the
// audit's detail, where kubeneuronctl incidents show --details reads it. Build one with
// ownFailure or errorFailure, never as a literal: TestChannelTextIsOurOwn
// checks that.
type failure struct {
	said string
	full string
	// denied is the refusal behind a failed add-first step whose successor
	// the cloud refused. Where the ladder ends, the handover says what the
	// cloud refused (ladderEnd).
	denied                *deniedSuccessor
	cloudDiagnosticLogged bool
	mutationOutcome       string
}

// ownFailure is a reason KubeNeuron wrote itself, with nothing from a cloud or
// an agent in it.
func ownFailure(text string) failure { return failure{said: text, full: text} }

// errorFailure is what, followed by err. The channels get what and the
// sentence that names err's kind, on machine when it is not "".
func errorFailure(what string, err error, machine string) failure {
	said := what
	if machine != "" {
		said += " on machine " + machine
	}
	if why := errorKind(err); why != "" {
		said += ": " + why
	}
	f := failure{said: said, full: what + ": " + err.Error()}
	var outcome *mutation.Failure
	if errors.As(err, &outcome) {
		f.mutationOutcome = outcome.Reason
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

// detail is what f.full adds to f.said, for types.AuditDetailParam: "" when
// f is KubeNeuron's own sentence.
func (f failure) detail() string {
	if f.full == f.said {
		return ""
	}
	return f.full
}

// successorRetryReason is the reason an open replacement records while a
// failed step of it is retried. The error stays in the audit's detail and
// the controller log.
const successorRetryReason = "retrying after a failed step; the error is in the incident's details"

// withDetails is f.said for a channel, with where to read the rest when the
// channel does not get all of it.
func (f failure) withDetails(id string) string {
	if f.said == f.full {
		return f.said
	}
	return f.said + ". " + detailsHint(id)
}

func detailsHint(id string) string {
	return "Details: kubeneuronctl incidents show " + id + " --details"
}

// stepDoneMessage is the notification of a step that succeeded. Its output
// is not in it: that is the agent's or the cloud's text, kept in the audit.
func stepDoneMessage(step string, reported bool, id string) string {
	if !reported {
		return "step " + step + " done"
	}
	return "step " + step + " done. " + detailsHint(id)
}

// errorKind is a sentence for the kind of err that the channels may carry, or
// "" when err is of no kind KubeNeuron knows.
func errorKind(err error) string {
	var outcome *mutation.Failure
	var hold *cloud.RecoveryHold
	switch {
	case errors.Is(err, cloud.ErrReplacementCapacity):
		return "the cloud did not give a machine for the replacement (capacity or quota), and nothing was deleted"
	case errors.As(err, &outcome):
		return outcome.Reason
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
	case errors.Is(err, context.DeadlineExceeded):
		return "the step did not finish in time"
	case errors.Is(err, context.Canceled):
		return "the step was cancelled"
	}
	return ""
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
// failed. The agent's own words stay in the audit.
var errAgentStepFailed = errors.New("the agent reported a failure")

type agentStepError struct {
	op, detail string
}

func (e agentStepError) Error() string {
	return fmt.Sprintf("agent.%s failed: %s", e.op, e.detail)
}

func (e agentStepError) Is(target error) bool { return target == errAgentStepFailed }
