// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/action"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// resumedStepKey carries, in a step goroutine's context, the step a
// restarted controller resumed rather than started.
type resumedStepKey struct{}

// resumedStep is the start of a resumed step, which its timeout counts
// from, whether its queued action already had a result, whether an agent
// had taken that action, and whether the step fails for an agent that did
// not answer before its lease ended where the step would not start now.
type resumedStep struct {
	start      time.Time
	done       bool
	taken      bool
	leaseEnded bool
}

func resumedFrom(ctx context.Context) (resumedStep, bool) {
	r, ok := ctx.Value(resumedStepKey{}).(resumedStep)
	return r, ok
}

// resumeQueuedStep resumes, after a controller restart, an agent step whose
// action is already queued: it waits for that action's result under the
// approval and the admission the step started with, instead of walking the
// incident back to EVALUATING, where it could ask for an approval again
// while the agent runs the queued action. The step's timeout still counts
// from its original start, and a result already in the queue ends the step
// without a second request. It reports false, with nothing done, where the
// step is not such a step: the caller then walks the incident back.
//
// Where the step would not start now, because automation or the node is
// paused, dry-run is on or the policy now only simulates, an action that an
// agent answered, or still holds under an unexpired lease, ran or may have
// run on the node, so its step is resumed and records the agent's real
// result: walked back, under dry-run the step would be admitted again as
// simulated and record the action as one that did not run. An action an
// agent took and did not answer before its lease ended may have run too:
// its step is resumed only to fail, which withdraws the action, as asking
// for the step again would ask a person to approve a step whose action is
// not given out again. Any other action is withdrawn by the walk back, so
// that no agent takes it while the step would not start.
func (c *Controller) resumeQueuedStep(ctx context.Context, inc *types.Incident) (bool, error) {
	if c.actuator == nil {
		return false, nil
	}
	engine := c.runtimeConfig(ctx).Engine
	if engine == nil {
		return false, nil
	}
	step, done, err := engine.NextStep(inc)
	if err != nil || done || step == nil {
		return false, nil
	}
	def, ok := action.ByWire(step.Action)
	if !ok || def.Kind != action.KindAgent {
		return false, nil
	}
	id := actionID(inc)
	queued, err := c.store.GetAction(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if queued.Cancelled || queued.Dead || queued.IncidentID != inc.ID || !queuedForStep(queued.Action, def.Op, step) {
		return false, nil
	}
	// An action no agent took is withdrawn by the walk back where the step
	// would not start now; one whose agent did not answer before its lease
	// ended, by the step's failure.
	taken := queued.Done || queued.Attempts > 0
	holds := queued.Done || (queued.Attempts > 0 && queued.LeaseExpiresAt.After(time.Now()))
	leaseEnded := false
	if !holds && c.stepHeldAtRestart(ctx, engine, inc) {
		if !taken {
			return false, nil
		}
		leaseEnded = true
	}
	if !leaseEnded {
		// Not a transition: the step's start, which its timeout counts from
		// and which fences the transition that ends it, stays as it was.
		if err := c.store.AppendAudit(ctx, &types.AuditEntry{
			IncidentID: inc.ID, Time: time.Now(),
			FromState: types.StateExecuting, ToState: types.StateExecuting,
			Actor: "system", Action: "resume",
			Params: map[string]string{"action_id": id},
			Result: fmt.Sprintf("controller restarted mid-step; resuming step %s with its queued action %s under the approval already given", step.Name, id),
		}); err != nil {
			return false, err
		}
	}
	// The step keeps the per-step slot seeded for it at the restart, now
	// released when the step ends rather than when the incident leaves
	// EXECUTING.
	c.recoveredMu.Lock()
	slot, held := c.recoveredSlots[inc.ID]
	delete(c.recoveredSlots, inc.ID)
	c.recoveredMu.Unlock()
	if !held && step.Action != playbook.CheckpointWarningAction && c.gate != nil {
		slot = recoveredSlot{target: inc.Target, action: gateAction(step)}
		c.gate.OccupyStep(slot.target, slot.action)
		held = true
	}
	c.log.Info("resuming a step whose action was queued before the restart",
		"incident", inc.ID, "step", step.Name, "action", id, "done", queued.Done)
	ctx = context.WithValue(ctx, resumedStepKey{}, resumedStep{start: inc.StateChangedAt, done: queued.Done, taken: taken, leaseEnded: leaseEnded})
	if taken {
		// The step records what the agent did, not a simulation.
		ctx = context.WithValue(ctx, pinnedSimulateKey{}, false)
	}
	c.setInFlight(inc.ID, true)
	go func() {
		defer c.setInFlight(inc.ID, false)
		if held && c.gate != nil {
			defer c.gate.StepDone(slot.target, slot.action, 0)
		}
		c.runStep(ctx, engine, inc, step)
	}()
	return true, nil
}

// stepHeldAtRestart reports whether the incident's step would not start
// now: automation or the node is paused, dry-run is on or the policy now
// only simulates.
func (c *Controller) stepHeldAtRestart(ctx context.Context, engine *playbook.Engine, inc *types.Incident) bool {
	if inc.DryRun || c.simulating(ctx, inc) || c.currentRuntimeDryRun() {
		return true
	}
	if (c.gate != nil && c.gate.Paused()) || c.pauseHolds(ctx, inc) {
		return true
	}
	pol, ok := engine.PolicyFor(inc.Class, inc.Vendor)
	return ok && pol.Mode.Effective() == recoverymode.DryRun
}

// queuedForStep reports whether the queued action is the one the step
// queues now: the playbook may have changed the step since.
func queuedForStep(a types.Action, op string, step *playbook.Step) bool {
	if a.Type != types.ActionType(op) {
		return false
	}
	for k, v := range step.Params {
		if a.Params[k] != v {
			return false
		}
	}
	return true
}

// startedBeforeRestart is, for the step an approval round asked about, what
// of it had started before a controller restart walked the incident back to
// ask for the approval again: a clause for the handover, empty where nothing
// had started.
func (c *Controller) startedBeforeRestart(ctx context.Context, inc *types.Incident, stepName string, trail []*types.AuditEntry) (string, error) {
	id := actionID(inc)
	queued, err := c.store.GetAction(ctx, id)
	switch {
	case errors.Is(err, store.ErrNotFound):
	case err != nil:
		return "", err
	case queued.IncidentID != inc.ID:
	case queued.Done:
		return fmt.Sprintf("the agent on node %s had run its action %s before the controller restarted", inc.Target.Node, id), nil
	case queued.Attempts > 0:
		return fmt.Sprintf("the agent on node %s had taken its action %s before the controller restarted and has not answered, so it may have run", inc.Target.Node, id), nil
	}
	recovered := -1
	for i := len(trail) - 1; i >= 0; i-- {
		if e := trail[i]; e.Action == "recover" && e.FromState == types.StateExecuting {
			recovered = i
			break
		}
	}
	if recovered < 0 {
		return "", nil
	}
	for i := len(trail) - 1; i >= 0; i-- {
		e := trail[i]
		if e.ToState != types.StateExecuting || e.FromState == types.StateExecuting {
			continue
		}
		// The last start: one after the restart is not this round's.
		if i > recovered || e.Action != stepName {
			return "", nil
		}
		kind, wire := approvalAuditStep(e)
		def, known := action.ByWire(wire)
		if kind != approvalAuditStart || !known || def.Kind == action.KindNotify || def.Kind == action.KindVerify || def.Kind == action.KindAgent {
			return "", nil
		}
		if !outcomeWrittenAlone(wire) {
			return "the controller had started it before the restart", nil
		}
		if cloudOperationUnsettled(inc) || cloudOutcomeRecorded(trail[i+1:recovered], id) {
			return "the request had been sent to the provider before the restart", nil
		}
		return "the controller had started it before the restart and may have sent its request to the provider", nil
	}
	return "", nil
}

// cloudOutcomeRecorded reports whether entries hold the outcome a cloud step
// writes alone, naming its action ID, once the provider answered.
func cloudOutcomeRecorded(entries []*types.AuditEntry, id string) bool {
	for _, e := range entries {
		if e.Params["action_id"] == id && e.FromState == types.StateExecuting && e.ToState == types.StateExecuting {
			return true
		}
	}
	return false
}
