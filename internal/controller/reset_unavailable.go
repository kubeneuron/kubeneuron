// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/approval"
	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// resetUnavailableError is refuseInfeasibleReset's answer for a node whose
// fresh report says that no GPU reset can succeed there. The ladder moves on
// from it before the playbook's first step, and the incident goes to a person
// where no next playbook is configured.
type resetUnavailableError struct {
	playbook, node string
	// reason is the agent's own readiness reason.
	reason string
}

func (e resetUnavailableError) Error() string {
	return fmt.Sprintf("playbook %s resets a GPU, which cannot succeed on node %s: %s", e.playbook, e.node, e.reason)
}

// resetRefusalReason shows only the reason of the refusal. resetUnavailable
// chose that text: a known probe sentence, or the GPU index with fixed words.
type resetRefusalReason struct{ refusal resetUnavailableError }

func (e resetRefusalReason) Error() string { return e.refusal.reason }
func (resetRefusalReason) KubeNeuronText() {}

// ResetUnsupported validates the prefix and GPU index, but the detail
// can be arbitrary. Quote only the known NVML probe sentences.
const resetPCIAddress = `[[:xdigit:]]{4}:[[:xdigit:]]{2}:[[:xdigit:]]{2}\.[0-7]`

var resetProbeDetail = regexp.MustCompile(`^the kernel (exposes no PCI reset for device ` + resetPCIAddress +
	`(; without it the agent cannot reset this GPU and does not declare the reset capability)?|lists no usable reset method for PCI device ` + resetPCIAddress + `)$`)

// resetUnavailable returns the agent's reason when the node's fresh report
// proves that a reset of the incident's GPU cannot succeed there: the shared
// evaluator finds that fact (decision.ResetUnavailable) on an NVIDIA report
// that is bound to the live Node by its UID. ok is false when that is not
// proven — no report, a stale one, another reason, a partitioned GPU, a
// reset probe that could not answer, a capability the adapter did not
// declare — and the reset gate then holds the step as it always has. The fact does not change on its own, so it is read for a
// dry-run incident too.
func (c *Controller) resetUnavailable(ctx context.Context, inc *types.Incident) (reason string, ok bool) {
	// At the reset step itself the admission gate still checks the
	// evidence. Only a proven refusal moves the ladder on early.
	reason, ok, _ = c.checkResetUnavailable(ctx, inc)
	return reason, ok
}

// checkResetUnavailable also reports a failed snapshot, or a failed read of
// the node, so that the preflight can wait before a cordon or drain.
func (c *Controller) checkResetUnavailable(ctx context.Context, inc *types.Incident) (string, bool, error) {
	if inc.Target.GPUUUID == "" {
		return "", false, nil
	}
	// The agent's report answers this, so the request is one that does not
	// depend on a maintenance window. The reset gate builds its own.
	snapshot, err := c.BuildDecisionSnapshot(ctx, inc.Target.Node, decision.Request{
		Class: decision.ActionRemediate, AcceleratorAction: types.AcceleratorActionResetDevice,
		Scope: types.AcceleratorScopePhysicalDevice, TargetDeviceID: inc.Target.GPUUUID,
		AllowDuringMaintenance: true,
	})
	// Only a missing node returns ErrNotFound directly. Errors from
	// the other snapshot reads are wrapped, including a failed list.
	if err == store.ErrNotFound {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if !decision.ResetUnavailable(snapshot) || snapshot.Report.Vendor != types.AcceleratorVendorNVIDIA {
		return "", false, nil
	}
	node, err := c.acceleratorNode(ctx, inc.Target.Node)
	if err != nil {
		return "", false, err
	}
	if node == nil || node.UID == "" || snapshot.Report.NodeUID != node.UID {
		return "", false, nil
	}
	for _, reason := range snapshot.Report.ReadinessReasons {
		if types.ResetUnsupported(reason) {
			gpu, detail, _ := strings.Cut(reason, " cannot be reset: ")
			if !resetProbeDetail.MatchString(detail) {
				if c.log != nil {
					c.log.Info("reset probe refused the device", "incident", inc.ID, "step", c.stepForLog(ctx, inc, "agent.gpu_reset"), "err", stepLogText(reason))
				}
				return gpu + " cannot be reset", true, nil
			}
			return reason, true, nil
		}
	}
	return "", false, nil
}

// refuseUnavailableReset moves the ladder on from a reset step the node's
// fresh report says cannot succeed. A report can turn fresh after the
// playbook's first steps ran; the ladder then moves on from where it is
// instead of holding the step until the evidence deadline.
func (c *Controller) refuseUnavailableReset(ctx context.Context, inc *types.Incident, step *playbook.Step) (bool, error) {
	if !resetGated(step) {
		return false, nil
	}
	reason, unavailable := c.resetUnavailable(ctx, inc)
	if !unavailable {
		return false, nil
	}
	refusal := resetUnavailableError{playbook: inc.Playbook, node: inc.Target.Node, reason: reason}
	c.log.Info("reset step refused: the node offers no GPU reset",
		"incident", inc.ID, "playbook", inc.Playbook, "step", step.Name, "reason", reason)
	return true, c.escalateUnavailableReset(ctx, inc, refusal, step)
}

// escalateUnavailableReset escalates the incident from a playbook whose reset
// cannot succeed on the node, or hands it to a person where no next playbook
// is configured. step is the reset step the incident reached, or nil when the
// playbook is refused before its first step.
func (c *Controller) escalateUnavailableReset(ctx context.Context, inc *types.Incident, refusal resetUnavailableError, step *playbook.Step) error {
	if _, next := c.runtimeConfig(ctx).Engine.Escalation(inc.Playbook); next {
		return c.escalate(ctx, inc, errorFailure(
			fmt.Sprintf("playbook %s resets a GPU, which cannot succeed on node %s", inc.Playbook, inc.Target.Node),
			resetRefusalReason{refusal}, ""))
	}
	return c.quarantine(ctx, inc, unavailableResetHandover(inc, refusal, step, c.resetHistory(ctx, inc), resetNotParked))
}

// refuseApprovedUnavailableReset hands over the incident whose approved reset
// step the node's fresh report says cannot succeed. The step waited for its
// approval in AWAITING_APPROVAL, which has no edge back to EVALUATING, so
// the ladder cannot move on from it as it does from a step not yet parked.
func (c *Controller) refuseApprovedUnavailableReset(ctx context.Context, inc *types.Incident, refusal resetUnavailableError, step *playbook.Step) error {
	return c.quarantine(ctx, inc, unavailableResetHandover(inc, refusal, step, c.resetHistory(ctx, inc), resetApproved))
}

// withdrawUnavailableReset withdraws the undecided round of a reset step the
// node's fresh report says cannot succeed, so nobody is asked to approve a
// step that cannot run. It returns the round's first decision: the
// withdrawal, or a person's decision recorded before it, which then stands.
// It returns nil where the round's step is not such a reset.
func (c *Controller) withdrawUnavailableReset(ctx context.Context, inc *types.Incident) (*types.Approval, error) {
	step, done, err := c.runtimeConfig(ctx).Engine.NextStep(inc)
	if err != nil || done || !resetGated(step) {
		return nil, nil
	}
	if _, unavailable := c.resetUnavailable(ctx, inc); !unavailable {
		return nil, nil
	}
	request, err := c.store.GetApprovalRequest(ctx, inc.ID, inc.ApprovalEpoch)
	if err != nil {
		return nil, nil // the resume below re-parks a round without a request
	}
	withdrawal := &types.Approval{
		IncidentID: inc.ID, StepName: request.StepName, Decision: types.ApprovalWithdrawn,
		Actor: "system", Channel: types.ApprovalChannelResetUnavailable, At: time.Now(),
		PlaybookName: request.PlaybookName, StepAction: request.StepAction, StepHash: request.StepHash,
		ParkEpoch: inc.ApprovalEpoch,
	}
	entry := &types.AuditEntry{
		IncidentID: inc.ID, Time: withdrawal.At, FromState: inc.State, ToState: inc.State,
		Actor: "system", Action: withdrawnAction, DryRun: inc.DryRun,
		Result: fmt.Sprintf("The approval request for step %s of incident %s is withdrawn: the step cannot succeed, because a GPU reset is not possible on node %s, so the incident goes to a person.",
			request.StepName, inc.ID, inc.Target.Node),
		Params: map[string]string{approvalRoundParam: strconv.Itoa(inc.ApprovalEpoch), "channel": types.ApprovalChannelResetUnavailable},
	}
	var decided approval.AlreadyDecided
	switch err := approval.Record(ctx, c.store, withdrawal, entry); {
	case errors.As(err, &decided):
		return decided.Prior, nil
	case err != nil:
		return nil, err
	}
	c.log.Info("approval request withdrawn: the node offers no GPU reset",
		"incident", inc.ID, "round", inc.ApprovalEpoch, "step", request.StepName)
	return withdrawal, nil
}

// handOverWithdrawnReset hands over the incident whose round
// withdrawUnavailableReset withdrew. The handover goes to every channel the
// request went to, and the incident leaves the list of those waiting for
// approval. A report that is no longer fresh after a restart is not quoted.
func (c *Controller) handOverWithdrawnReset(ctx context.Context, inc *types.Incident, step *playbook.Step) error {
	reason, _ := c.resetUnavailable(ctx, inc)
	refusal := resetUnavailableError{playbook: inc.Playbook, node: inc.Target.Node, reason: reason}
	return c.quarantine(ctx, inc, unavailableResetHandover(inc, refusal, step, c.resetHistory(ctx, inc), resetWithdrawn))
}

// resetParked is what became of a reset step's approval round when the
// handover is written.
type resetParked int

const (
	resetNotParked resetParked = iota // the step did not wait for approval
	resetApproved                     // the step waited and was approved
	resetWithdrawn                    // the controller withdrew the round
)

// unavailableResetHandover says what a person gets where the reset cannot
// succeed and the ladder does not go on: what was not done and why, what the
// incident did to the node, and what to do. A node no step changed is not
// cordoned by the incident, so the handover gives the cordon command.
// parked says whether the step waited for approval and how that ended.
func unavailableResetHandover(inc *types.Incident, refusal resetUnavailableError, step *playbook.Step, history resetRepairHistory, parked resetParked) handover {
	what := fmt.Sprintf("KubeNeuron did not start playbook %s on node %s: a GPU reset is not possible on this node.", inc.Playbook, inc.Target.Node)
	switch {
	case parked == resetWithdrawn:
		what = fmt.Sprintf("KubeNeuron withdrew the approval request for step %s of playbook %s on node %s: the step cannot succeed, because a GPU reset is not possible on this node.", step.Name, inc.Playbook, inc.Target.Node)
	case step != nil:
		what = fmt.Sprintf("KubeNeuron did not run step %s of playbook %s on node %s: a GPU reset is not possible on this node.", step.Name, inc.Playbook, inc.Target.Node)
	}
	if refusal.reason != "" {
		what += fmt.Sprintf(" The agent reports: %s.", strings.TrimSuffix(refusal.reason, "."))
	}
	check := fmt.Sprintf("Bind a playbook with a reboot or a replacement as the next playbook after %s, or repair the node by hand.", inc.Playbook)
	switch parked {
	case resetApproved:
		what += " The step waited for approval, and KubeNeuron does not go on to the next playbook from such a step."
		check = "Repair the node by hand, for example with a reboot or a replacement."
	case resetWithdrawn:
		what += " KubeNeuron does not go on to the next playbook from a step that waited for approval."
		check = "Repair the node by hand, for example with a reboot or a replacement."
	default:
		what += fmt.Sprintf(" No next playbook is configured after %s.", inc.Playbook)
	}
	switch history {
	case resetHistoryUnread:
		what += " KubeNeuron could not read the incident history. Check whether the node is cordoned or drained."
	case resetRepairPossible:
		what += " Check whether earlier steps of this incident left the node cordoned or drained."
	case resetUntouched:
		what += " No step of this incident changed the node, and it did not cordon the node: new pods may still start on it."
		check += fmt.Sprintf(" To keep new pods off the node meanwhile, run kubectl cordon %s.", inc.Target.Node)
	}
	return handover{
		What:        what,
		Check:       check + " After you handle the node, run",
		Command:     resolveCommand(inc.ID),
		auditParams: map[string]string{"cause": refusal.Error()},
	}
}

type resetRepairHistory int

const (
	resetHistoryUnread resetRepairHistory = iota
	resetRepairPossible
	resetUntouched
)

// resetHistory keeps a failed read distinct from evidence of a possible
// repair. An unmatched start alone cannot tell us the step ran.
func (c *Controller) resetHistory(ctx context.Context, inc *types.Incident) resetRepairHistory {
	trail, err := c.decisionTrail(ctx, inc.ID)
	if err != nil {
		c.log.Warn("reading the audit trail for the handover failed", "incident", inc.ID, "err", stepLogError(err))
		return resetHistoryUnread
	}
	if repairRan(trail) {
		return resetRepairPossible
	}
	return resetUntouched
}
