// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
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

// resetUnavailable returns the agent's reason when the node's fresh report
// proves that a reset of the incident's GPU cannot succeed there: the shared
// evaluator finds that fact (decision.ResetUnavailable) on an NVIDIA report
// that is bound to the live Node by its UID. ok is false when that is not
// proven — no report, a stale one, another reason, a partitioned GPU, a
// reset probe that could not answer, a capability the adapter did not
// declare — and the reset gate then holds the step as it always has. The fact does not change on its own, so it is read for a
// dry-run incident too.
func (c *Controller) resetUnavailable(ctx context.Context, inc *types.Incident) (reason string, ok bool) {
	if inc.Target.GPUUUID == "" {
		return "", false
	}
	snapshot, err := c.BuildDecisionSnapshot(ctx, inc.Target.Node, decision.Request{
		Class: decision.ActionRemediate, AcceleratorAction: types.AcceleratorActionResetDevice,
		Scope: types.AcceleratorScopePhysicalDevice, TargetDeviceID: inc.Target.GPUUUID,
	})
	if err != nil || !decision.ResetUnavailable(snapshot) || snapshot.Report.Vendor != types.AcceleratorVendorNVIDIA {
		return "", false
	}
	node, found := c.acceleratorNode(ctx, inc.Target.Node)
	if !found || node.UID == "" || snapshot.Report.NodeUID != node.UID {
		return "", false
	}
	for _, reason := range snapshot.Report.ReadinessReasons {
		if types.ResetUnsupported(reason) {
			return reason, true
		}
	}
	return "", false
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
			errors.New(refusal.reason), ""))
	}
	return c.quarantine(ctx, inc, unavailableResetHandover(inc, refusal, step, c.incidentRepairRan(ctx, inc), false))
}

// refuseApprovedUnavailableReset hands over the incident whose approved reset
// step the node's fresh report says cannot succeed. The step waited for its
// approval in AWAITING_APPROVAL, which has no edge back to EVALUATING, so
// the ladder cannot move on from it as it does from a step not yet parked.
func (c *Controller) refuseApprovedUnavailableReset(ctx context.Context, inc *types.Incident, refusal resetUnavailableError, step *playbook.Step) error {
	return c.quarantine(ctx, inc, unavailableResetHandover(inc, refusal, step, c.incidentRepairRan(ctx, inc), true))
}

// unavailableResetHandover says what a person gets where the reset cannot
// succeed and the ladder does not go on: what was not done and why, what the
// incident did to the node, and what to do. A node no step changed is not
// cordoned by the incident, so the handover gives the cordon command.
// approved is a step that waited for its approval.
func unavailableResetHandover(inc *types.Incident, refusal resetUnavailableError, step *playbook.Step, ran, approved bool) handover {
	what := fmt.Sprintf("KubeNeuron did not start playbook %s on node %s: a GPU reset is not possible on this node.", inc.Playbook, inc.Target.Node)
	if step != nil {
		what = fmt.Sprintf("KubeNeuron did not run step %s of playbook %s on node %s: a GPU reset is not possible on this node.", step.Name, inc.Playbook, inc.Target.Node)
	}
	what += fmt.Sprintf(" The agent reports: %s.", strings.TrimSuffix(refusal.reason, "."))
	check := fmt.Sprintf("Bind a playbook with a reboot or a replacement as the next playbook after %s, or repair the node by hand.", inc.Playbook)
	if approved {
		what += " The step waited for approval, and KubeNeuron does not go on to the next playbook from such a step."
		check = "Repair the node by hand, for example with a reboot or a replacement."
	} else {
		what += fmt.Sprintf(" No next playbook is configured after %s.", inc.Playbook)
	}
	if ran {
		what += " Earlier steps of this incident ran: check whether they left the node cordoned or drained."
	} else {
		what += " No step of this incident changed the node, and it did not cordon the node: new pods may still start on it."
		check += fmt.Sprintf(" To keep new pods off the node meanwhile, run kubectl cordon %s.", inc.Target.Node)
	}
	return handover{
		What:        what,
		Check:       check + " After you handle the node, run",
		Command:     "kubeneuronctl resolve " + inc.ID,
		auditParams: map[string]string{"cause": refusal.Error()},
	}
}

// incidentRepairRan reports whether a step of the incident that acts on the
// node ran. A trail that cannot be read counts as one that did, so the
// handover does not say the node is untouched without knowing it.
func (c *Controller) incidentRepairRan(ctx context.Context, inc *types.Incident) bool {
	trail, err := c.store.AuditTrail(ctx, inc.ID)
	if err != nil {
		c.log.Warn("reading the audit trail for the handover failed", "incident", inc.ID, "err", err)
		return true
	}
	return repairRan(trail)
}
