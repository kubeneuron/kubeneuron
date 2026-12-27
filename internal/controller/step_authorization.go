// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// authorizeAndStartStep is the decision boundary shared by evaluation and
// approval resumption. Authorization never bypasses startStep's live safety
// checks. Policy authorization can extend this boundary without changing the
// recovery ladder or treating a parked state as proof of consent.
func (c *Controller) authorizeAndStartStep(ctx context.Context, inc *types.Incident, step *playbook.Step) error {
	// Nothing below decides under a configuration the operator has already
	// replaced: not a policy, not a park for approval, not a system step.
	// A parked round is held where its decision is honoured.
	if inc.State != types.StateAwaitingApproval && c.holdUnloadedConfig(ctx, inc, step) {
		return nil
	}
	// Provider first, so a changed target is superseded whatever the policy
	// says; then the policy's recovery settings. Both before any approval.
	// Before a recycle-only rung starts, the provider is asked about its
	// recycle: a refused recycle skips the rung before its cordon.
	// A cloud-interruption step waits for its deadline to come within the
	// policy's lead, and its cordon for the node to be free of other work.
	if held, err := c.holdInterruptionStep(ctx, inc, step); held || err != nil {
		return err
	}
	// The repair of a node another incident owns is that incident's: this
	// one waits for it before it asks the provider for a recovery of its
	// own, which the owner's may have left no room for.
	if owned, err := c.repairOwnedByAnother(ctx, inc, step); err != nil || owned {
		if err == nil {
			_, err = c.holdForRepairOwner(ctx, inc, step)
		}
		return err
	}
	assess := step
	if recycle := c.rungRecycle(ctx, inc); recycle != nil {
		assess = recycle
	}
	checked := false
	if c.asksProvider(ctx, inc, assess) {
		verdict, turn := c.takeTurn(ctx, inc, assess, step)
		switch verdict {
		case turnHeld, turnQueued:
			return nil
		case turnNow:
			if held, err := c.checkWithProvider(ctx, turn); held || err != nil {
				return err
			}
		}
		checked = true
	}
	if stopAfterCheck(ctx) {
		return nil
	}
	// A parked round resumes under its own checks: startStep applies the
	// policy's recovery settings again before anything runs.
	if inc.State == types.StateAwaitingApproval {
		return c.resumeAwaitingApproval(ctx, inc)
	}
	if !checked {
		if held, err := c.checkPolicyRecovery(ctx, inc, step); held || err != nil {
			return err
		}
	}
	if c.stepNeedsApproval(ctx, inc, step) {
		note := "step requires human approval"
		if c.successorStep(ctx, inc, step) && !c.simulating(ctx, inc) {
			note = successorApprovalNote(inc)
		}
		pol, automatic := c.automaticPolicyFor(ctx, inc)
		if !automatic {
			if held, err := c.holdForRepairOwner(ctx, inc, step); held || err != nil {
				return err
			}
			return c.parkForApproval(ctx, inc, step, note)
		}
		return c.authorizeAutomatic(ctx, inc, step, pol)
	}
	// A drain or eviction stops the node's work: on a ladder an automatic
	// policy recovers, it stays within the policy's checkpoint age and limits
	// whether or not the playbook asks for approval. A cordon does not stop
	// running work and is not held here.
	if stopsWork(step.Action) && c.cloudRecoveryLadder(ctx, inc.Playbook) {
		if pol, automatic := c.automaticPolicyFor(ctx, inc); automatic {
			return c.authorizeAutomatic(ctx, inc, step, pol)
		}
	}
	if held, err := c.holdForRepairOwner(ctx, inc, step); held || err != nil {
		return err
	}
	return c.startStep(ctx, inc, step, "system")
}

// checkWithProvider is the turn of an incident: what the provider and the
// policy's recovery settings say of its step. A turn that does not hold the
// step ends before the incident goes on: a step that starts owns it.
func (c *Controller) checkWithProvider(ctx context.Context, turn *checkTurnHandle) (held bool, err error) {
	defer turn.finish(false)
	ctx, inc, step := withCheckDeadline(ctx), turn.inc, turn.at
	// Check the actual step, not a later recycle assessed before a cordon.
	// A parked round already went through evaluation.
	if inc.State == types.StateEvaluating {
		if refused, err := c.refuseUnrecyclableNode(ctx, inc, step); refused || err != nil {
			return true, err
		}
	}
	held, skip, err := c.holdUnavailableCloudRecovery(ctx, inc, turn.step)
	if held || err != nil {
		return true, err
	}
	if skip != "" {
		return true, c.skipRecycle(ctx, inc, step, skip)
	}
	if inc.State != types.StateAwaitingApproval {
		if held, err := c.checkPolicyRecovery(ctx, inc, step); held || err != nil {
			turn.counted = err == nil
			return true, err
		}
	}
	turn.finish(true)
	return false, nil
}

// checkPolicyRecovery holds or skips a step by the policy's recovery
// settings and, for a step that adds a node first, plans that node before
// anybody is asked for it. Planning reads the pool and changes nothing; it
// names the pool the person is asked to add a node to.
func (c *Controller) checkPolicyRecovery(ctx context.Context, inc *types.Incident, step *playbook.Step) (held bool, err error) {
	if handled, err := c.holdOrSkipByPolicy(ctx, inc, step); handled || err != nil {
		return true, err
	}
	if !c.successorStep(ctx, inc, step) || c.simulating(ctx, inc) {
		return false, nil
	}
	if err := c.planSuccessor(ctx, inc); err != nil {
		reason := poolHoldMessage(c.addFirstReason(inc.ID, err), heldStepEnding(step))
		c.deferStep(inc, step, metrics.DeferRecoveryUnavailable)
		c.logOnceStepUnavailable(inc, step, reason)
		return true, nil
	}
	return false, nil
}

// stopsWork reports whether a step of the action stops the work running on
// the node.
func stopsWork(action string) bool {
	return action == "platform.drain" || action == "platform.evict_gpu_workload"
}

// authorizeAutomatic is the automatic gate of a step that an automatic
// policy authorises: the policy runs it, holds it at a limit, or hands it to
// a person.
func (c *Controller) authorizeAutomatic(ctx context.Context, inc *types.Incident, step *playbook.Step, pol playbook.Policy) error {
	var check readinessCheck
	verdict, reason := c.authorizeByPolicy(ctx, inc, step, pol, &check)
	switch verdict {
	case policyRun:
		// Recorded in the transaction that starts the step, so every step
		// the policy started names the policy, however fast the step
		// finishes, and no step names it without having started.
		if held, err := c.holdForRepairOwner(ctx, inc, step); held || err != nil {
			return err
		}
		params, _ := c.authorisedPool(ctx, inc, pol.Automatic)
		if params == nil {
			params = map[string]string{}
		}
		params["config_digest"] = c.runtimeConfig(ctx).SourceDigest
		now := time.Now()
		return c.startStepWithAudit(ctx, inc, step, policyActor(pol.Name), &types.AuditEntry{
			IncidentID: inc.ID, FromState: types.StateExecuting, ToState: types.StateExecuting,
			Actor: policyActor(pol.Name), Action: policyAuthorisedAction, Params: params,
			Result: policyAuthorisationNote(pol, now) + ": " + step.Name, DryRun: inc.DryRun,
		}, &check)
	case policyHold:
		c.deferStep(inc, step, metrics.DeferAutomaticLimit)
		c.logOnceStepHeld(inc, step, pol, reason)
		return nil
	case policyParkUnconfirmed:
		if held, err := c.holdForRepairOwner(ctx, inc, step); held || err != nil {
			return err
		}
		return c.parkRound(ctx, inc, step, reason, map[string]string{parkKindParam: parkKindUnconfirmed}, &check)
	default:
		if held, err := c.holdForRepairOwner(ctx, inc, step); held || err != nil {
			return err
		}
		return c.parkRound(ctx, inc, step,
			fmt.Sprintf("automatic policy %s did not authorise this step: %s", pol.Name, reason), nil, &check)
	}
}
