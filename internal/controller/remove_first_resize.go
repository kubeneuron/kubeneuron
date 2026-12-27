// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// What holds a repeat a sweep would send for a step that no longer runs.
const (
	holdOther     = "other"
	holdPause     = "pause"
	holdNodePause = "node-pause"
	holdConfig    = "config"
	holdDryRun    = "dry-run"
	holdApproval  = "approval"
)

// repeatHold is why a repeat may not be sent now; kind is "" when it may.
type repeatHold struct {
	pool   *readinessCheck
	kind   string
	policy string
	// config is the text of a published configuration not yet loaded, or
	// of configuration files that could not be loaded when files is set.
	config string
	files  bool
	// A resize hold is visible even before a second reload fails.
	unconfirmed     bool
	pauseUnreadable bool
	// why is the check that held a repeat of kind holdOther, for the log.
	why string
}

// repeatHold decides a repeat of a remove-first mutation as a new one: the
// step that was allowed to make it no longer runs, so its approval alone
// does not allow it again. It is sent only from one of states. The caller
// holds runtimeMu for reading until the repeat is sent.
func (c *Controller) repeatHold(ctx context.Context, inc *types.Incident, states ...types.IncidentState) (repeatHold, error) {
	rec := inc.RemoveFirst
	pinned := inc.CloudIdentity != nil && (rec.DeleteTarget == nil && rec.Instance == inc.CloudIdentity.InstanceID ||
		rec.DeleteTarget != nil && *inc.CloudIdentity == *rec.DeleteTarget)
	return c.mutationRepeatHold(ctx, inc, pinned, rec.Operation, recoverymode.RemoveFirst, states...)
}

// mutationRepeatHold checks both delete orders and the resize. A hold with
// a pool has already recorded its readiness reason. Another check can
// replace that reason without starting a wait of its own.
func (c *Controller) mutationRepeatHold(ctx context.Context, inc *types.Incident, pinned bool, operation string, strategy recoverymode.Strategy, states ...types.IncidentState) (hold repeatHold, err error) {
	defer func() {
		if hold.kind == "" || hold.pool != nil {
			return
		}
		why := hold.why
		switch hold.kind {
		case holdConfig:
			why = hold.config
		case holdPause, holdNodePause, holdDryRun:
			if hold.pauseUnreadable {
				why = unreadablePauseReason
				break
			}
			why, _ = hold.heldFor(inc)
		case holdApproval:
			why = fmt.Sprintf("Policy %s requires approval for this step; no approval request is pending", hold.policy)
		}
		c.stopRepeat(ctx, inc, why)
	}()
	config := c.runtimeConfig(ctx)
	if config != c.runtime.Load() || config.Engine == nil {
		return repeatHold{kind: holdOther, why: "the runtime configuration is being replaced"}, nil
	}
	// What holds the incident's step holds the repeat too, in any state.
	if c.gate.Paused() {
		return repeatHold{kind: holdPause}, nil
	}
	if paused, unread := c.pauseHold(ctx, inc); paused {
		return repeatHold{kind: holdNodePause, pauseUnreadable: unread}, nil
	}
	if reason, params, quiet := c.unloadedConfig(ctx, inc.ID, c.stepForLog(ctx, inc, "platform.replace_node"), nil); reason != "" {
		return repeatHold{kind: holdConfig, config: reason, files: params["config_reload_failed_since"] != "", unconfirmed: quiet}, nil
	}
	pol, ok := config.Engine.PolicyFor(inc.Class, inc.Vendor)
	if ok && pol.Mode.Effective() == recoverymode.DryRun {
		return repeatHold{kind: holdDryRun, policy: pol.Name}, nil
	}
	if !pinned {
		return repeatHold{kind: holdOther, why: "the record does not pin the incident's cloud node"}, nil
	}
	if operation != successorOperation(inc) {
		return repeatHold{kind: holdOther, why: "the record belongs to another attempt"}, nil
	}
	if ok && pol.Mode.Effective() == recoverymode.Approval {
		// The repeat needs an approval no step can ask for any more: the
		// step's node is gone.
		return repeatHold{kind: holdApproval, policy: pol.Name}, nil
	}
	if !slices.Contains(states, inc.State) {
		return repeatHold{kind: holdOther, why: "the incident is " + string(inc.State)}, nil
	}
	if c.effectiveDryRun(ctx, inc) {
		return repeatHold{kind: holdOther, why: "the incident runs in dry-run"}, nil
	}
	step, done, err := config.Engine.NextStep(inc)
	if err != nil || done || step == nil || step.Action != "platform.replace_node" {
		return repeatHold{kind: holdOther, why: "the incident's next step is not the node replacement"}, err
	}
	pol, ok = c.automaticPolicyFor(ctx, inc)
	if !ok || pol.ReplacementStrategy.Effective() != strategy {
		return repeatHold{kind: holdOther, why: "no automatic " + string(strategy) + " policy applies"}, nil
	}
	var check readinessCheck
	if verdict, reason := c.authorizeByPolicy(ctx, inc, step, pol, &check); verdict != policyRun {
		hold = repeatHold{kind: holdOther, why: "policy " + pol.Name + " does not run the step now: " + reason}
		if verdict == policyHold && (check.unread || check.tripCount != 0) {
			hold.pool = &check
			check.recordRepeat(ctx, c, inc, reason)
		}
		return hold, nil
	}
	if reason, result := c.destructiveStepConfinement(ctx, inc, step); result != confinementAllowed {
		return repeatHold{kind: holdOther, why: "the step is not confined: " + reason}, nil
	}
	if preflightHold, skip, _ := c.policyRecoveryPreflight(ctx, inc, step, nil); preflightHold != "" || skip != "" {
		return repeatHold{kind: holdOther, why: "the recovery preflight holds the step: " + preflightHold + skip}, nil
	}
	return repeatHold{pool: &check}, nil
}

// errRepeatHeld stops the platform before it sends a delete. A hold
// leaves the record and the wait for a repeat as they were.
var errRepeatHeld = errors.New("delete repeat held")

// Recheck before a resize or inside either delete callback. Preflight and
// the target reads can outlast the publication that allowed the repeat.
func (c *Controller) checkRepeatPublication(ctx context.Context, inc *types.Incident) error {
	if held, _, _ := c.unloadedConfig(ctx, inc.ID, c.stepForLog(ctx, inc, "platform.replace_node"), nil); held != "" {
		c.stopRepeat(ctx, inc, held)
		return errRepeatHeld
	}
	return nil
}

// The two delete orders record their intent before the provider can send.
func (p *readinessCheck) recordDeleteRepeat(ctx context.Context, c *Controller, inc *types.Incident, save func() error) error {
	if err := c.checkRepeatPublication(ctx, inc); err != nil {
		return err
	}
	if err := save(); err != nil {
		c.stopRepeat(ctx, inc, "KubeNeuron could not record the repeat of the delete request and did not send it; KubeNeuron can try again when it next reaches this check")
		return err
	}
	p.written()
	return nil
}

// logHeld writes one controller log line for each new reason a repeat of
// what (a delete or a resize) is not sent for.
func (c *Controller) logHeld(inc *types.Incident, what string, hold repeatHold) {
	why := hold.why
	if why == "" {
		why = hold.kind
	}
	if c.logOnce.first("remove-first-held/" + inc.ID + "/" + what + "/" + why) {
		c.log.Info("remove-first repeat not sent", "incident", inc.ID, "operation", inc.RemoveFirst.Operation, "repeat", what, "reason", why)
	}
}

// heldFor is what a held resize waits for, as status and pools print it,
// and the incident's sentences after the size.
func (h repeatHold) heldFor(inc *types.Incident) (waitingFor, text string) {
	node := inc.Target.Node
	switch h.kind {
	case holdPause:
		return "remediation to be resumed", "Setting it back is waiting for remediation to be resumed. To restore capacity: run kubeneuronctl resume."
	case holdNodePause:
		if h.pauseUnreadable {
			return "the node's pause setting to be read", "held: " + unreadablePauseReason
		}
		return fmt.Sprintf("the pause on node %s to be lifted", node),
			fmt.Sprintf("Setting it back is waiting for the pause on node %s to be lifted. To restore capacity: set spec.paused to false in the GPUNodeConfig whose spec.nodeName is %s, or delete that GPUNodeConfig.", node, node)
	case holdConfig:
		if h.unconfirmed {
			return "a successful configuration reload", "The last configuration reload failed. Setting the pool size back is waiting for a successful reload."
		}
		if h.files {
			return "the configuration files to be loaded", "held: " + h.config
		}
		return "the published configuration to be loaded", "held: " + h.config
	case holdDryRun:
		return fmt.Sprintf("policy %s to leave DryRun", h.policy),
			fmt.Sprintf("Setting it back is waiting for policy %s to leave DryRun. To restore capacity: set the mode of policy %s to Approval or Automatic.", h.policy, h.policy)
	case holdOther:
		return "KubeNeuron's checks to allow the replacement", "Setting it back is waiting for KubeNeuron's checks to allow the replacement; the controller log names the check. " +
			"If they do not allow it within an hour of the start of the replacement, the pool is handed to an operator: the incident goes to NEEDS_HUMAN, or keeps its state if it has already ended."
	}
	return "", ""
}

func (c *Controller) observePoolSize(ctx context.Context, inc *types.Incident) (removefirst.PoolSize, bool) {
	observer, ok := c.platform.(interface {
		ObservePinnedPoolSize(context.Context, cloud.RemoveFirstPlan) (removefirst.PoolSize, error)
	})
	if !ok {
		return removefirst.PoolSize{}, false
	}
	readCtx, cancel := context.WithTimeout(ctx, successorSweepTimeout)
	defer cancel()
	size, err := observer.ObservePinnedPoolSize(readCtx, inc.RemoveFirst.RemoveFirstPlan)
	if err != nil {
		c.log.Warn("reading the size of a pool with a held resize failed",
			"incident", inc.ID, "step", c.stepForLog(ctx, inc, "platform.replace_node"), "pool", inc.RemoveFirst.Pool, "err", stepLogError(err))
		return removefirst.PoolSize{}, false
	}
	return size, true
}

// sweepResize continues a plan whose resize may be sent next. A resize the
// sweep sends is a new mutation: it is held unless the policy would start
// the step now. A held resize is not sent; the pool's size is read, and the
// record notes what it waits for. A pool set back by someone else is read
// as such and the plan ends, with nothing sent.
func (c *Controller) sweepResize(ctx context.Context, inc *types.Incident, plat platform.PlannedRemoveFirstRecycler) error {
	c.runtimeMu.RLock()
	defer c.runtimeMu.RUnlock()
	// The step's node is gone, so the step is not decided again after a
	// restart: only the sweep sets the size back.
	hold, err := c.repeatHold(ctx, inc, types.StateExecuting, types.StateEvaluating)
	if err != nil {
		return err
	}
	ctx = c.prepareRemoveFirstHandover(ctx, inc)
	rec := inc.RemoveFirst
	if hold.kind != "" {
		c.logHeld(inc, "resize", hold)
	}
	if hold.kind == "" {
		if err := c.dropHeldNote(ctx, inc, "remove-first-hold-lifted",
			fmt.Sprintf("operation %s: setting node pool %s back to its size", rec.Operation, rec.Pool)); err != nil {
			return err
		}
		// Preflight and clearing a previous hold can outlast the
		// publication that allowed this resize.
		if why := hold.pool.confirmRepeat(ctx, c, inc); why != "" {
			c.logHeld(inc, "resize", repeatHold{kind: holdOther, why: why})
			if time.Since(rec.PlannedAt) > removeFirstDeadline {
				return c.heldResize(ctx, inc, plat, repeatHold{kind: holdOther, why: why})
			}
			return nil
		}
		if c.checkRepeatPublication(ctx, inc) != nil {
			return nil
		}
		err := c.continueRemoveFirst(ctx, inc, plat, *inc.CloudIdentity)
		if inc.RemoveFirst != nil && inc.RemoveFirst.State[removefirst.StateResizeOperation] != "" {
			hold.pool.written()
		} else if inc.RemoveFirst.Open() && removefirst.ResizeMaySend(inc.RemoveFirst.RemoveFirstPlan) {
			// An unchanged plan and a lost reply can look the same here.
			c.stopRepeat(ctx, inc, "KubeNeuron has recorded no result yet for setting the pool size back")
		}
		return err
	}
	return c.heldResize(ctx, inc, plat, hold)
}

func (c *Controller) heldResize(ctx context.Context, inc *types.Incident, plat platform.PlannedRemoveFirstRecycler, hold repeatHold) error {
	rec := inc.RemoveFirst
	if hold.kind == holdApproval {
		return c.sweepUnapprovableResize(ctx, inc, plat, hold)
	}
	size, read := c.observePoolSize(ctx, inc)
	overdue := time.Since(rec.PlannedAt) > removeFirstDeadline
	if overdue && !read {
		// Use the deadline's retry for the decision, not just the reason.
		size, read = c.observePoolSize(ctx, inc)
	}
	if read && size.Current >= size.Planned {
		// The total is back. Let the provider check the zones and the
		// operation without allowing it to send the held resize.
		return c.continueRemoveFirst(removefirst.WithoutSend(ctx), inc, plat, *inc.CloudIdentity)
	}
	if overdue {
		return c.parkRemoveFirst(ctx, inc, overdueResizeReason(inc.Target.Node, rec.Pool, size, read))
	}
	waitingFor, text := hold.heldFor(inc)
	// A failed read keeps the reason and drops the counts it cannot show.
	current, planned := "", ""
	result := fmt.Sprintf("The size of node pool %s could not be read; node %s was removed and the pool size has not been set back yet. %s", rec.Pool, inc.Target.Node, text)
	if read {
		current, planned = strconv.Itoa(int(size.Current)), strconv.Itoa(int(size.Planned))
		result = fmt.Sprintf("Pool %s has %d of %d nodes: node %s was removed and the pool size has not been set back yet. %s", rec.Pool, size.Current, size.Planned, inc.Target.Node, text)
	}
	return c.saveResizeHold(ctx, inc, waitingFor, current, planned, result)
}

func (c *Controller) saveResizeHold(ctx context.Context, inc *types.Incident, waitingFor, current, planned, result string) error {
	rec := inc.RemoveFirst
	if rec.State[types.RemoveFirstHeldFor] == waitingFor && rec.State[types.RemoveFirstHeldCurrent] == current && rec.State[types.RemoveFirstHeldPlanned] == planned {
		return nil
	}
	next := rec.Clone()
	next.State[types.RemoveFirstHeldFor] = waitingFor
	delete(next.State, types.RemoveFirstHeldCurrent)
	delete(next.State, types.RemoveFirstHeldPlanned)
	if current != "" {
		next.State[types.RemoveFirstHeldCurrent] = current
		next.State[types.RemoveFirstHeldPlanned] = planned
	}
	return c.saveRemoveFirst(ctx, inc, next, "remove-first-held", result)
}

// dropHeldNote removes what a held resize was noted to wait for, with
// action and result, when there is a note.
func (c *Controller) dropHeldNote(ctx context.Context, inc *types.Incident, action, result string) error {
	rec := inc.RemoveFirst
	if rec.State[types.RemoveFirstHeldFor] == "" {
		return nil
	}
	next := rec.Clone()
	for _, k := range []string{types.RemoveFirstHeldFor, types.RemoveFirstHeldCurrent, types.RemoveFirstHeldPlanned} {
		delete(next.State, k)
	}
	return c.saveRemoveFirst(ctx, inc, next, action, result)
}

// sweepUnapprovableResize hands a pool to an operator when its resize
// needs an approval that can no longer be requested.
func (c *Controller) sweepUnapprovableResize(ctx context.Context, inc *types.Incident, plat platform.PlannedRemoveFirstRecycler, hold repeatHold) error {
	// The pool can be restored and the publication can change while we
	// prepare a hand-over. Read both after the audit and notice lookups.
	size, read := c.observePoolSize(ctx, inc)
	rec := inc.RemoveFirst
	if !read {
		// The interrupted step cannot ask for approval, but we do not
		// know whether the pool still needs a resize.
		if time.Since(rec.PlannedAt) > removeFirstDeadline {
			// The deadline applies under any policy. Use the failed
			// observation above for the overdue reason.
			return c.parkRemoveFirst(ctx, inc, unconfirmedResize(inc.Target.Node, rec.Pool))
		}
		return c.saveResizeHold(ctx, inc, "the pool's size to be confirmed", "", "",
			fmt.Sprintf("The size of node pool %s could not be read.", rec.Pool))
	}
	if size.Current >= size.Planned {
		return c.continueRemoveFirst(removefirst.WithoutSend(ctx), inc, plat, *inc.CloudIdentity)
	}
	reason := fmt.Sprintf("Pool %s has %d of %d nodes: node %s was removed and the pool size was not set back.", rec.Pool, size.Current, size.Planned, inc.Target.Node)
	h := handover{
		What:    reason + fmt.Sprintf(" Policy %s requires approval for this step, and the approval can no longer be requested because the step was interrupted after the node was removed.", hold.policy),
		Check:   fmt.Sprintf("Set the size of pool %s back to %d nodes, then run", rec.Pool, size.Planned),
		Command: settlementCommand(inc.ID),
	}
	// The publication may have changed during the pool or audit reads.
	// Leave both writes for a later sweep until it matches again.
	if held, _, _ := c.unloadedConfig(ctx, inc.ID, c.stepForLog(ctx, inc, "platform.replace_node"), nil); held != "" {
		return nil
	}
	notice, err := c.tellRemoveFirstHandover(ctx, inc, h)
	if err != nil {
		return err
	}
	// status and pools show the pool's size with the operator's part.
	next := inc.RemoveFirst.Clone()
	next.State[types.RemoveFirstHeldFor] = types.RemoveFirstHeldForOperator
	next.State[types.RemoveFirstHeldCurrent] = strconv.Itoa(int(size.Current))
	next.State[types.RemoveFirstHeldPlanned] = strconv.Itoa(int(size.Planned))
	inc.RemoveFirst = next
	return c.endRemoveFirstHandedOver(ctx, inc, h.message(), notice)
}

// heldResizeNotes are the notes of held resizes by pool, as the last sweep
// read them from the incident records.
type heldResizeNotes struct {
	mu    sync.Mutex
	pools map[string][]string
	// noted are the incidents the notes were made from. Only the sweep uses
	// it.
	noted []*types.Incident
}

// noteHeldResizes keeps the notes of the given incidents, and which of them
// have one.
func (c *Controller) noteHeldResizes(incs []*types.Incident) {
	var noted []*types.Incident
	pools := map[string][]string{}
	seen := map[string]bool{}
	// The last read of an incident wins.
	for _, inc := range slices.Backward(incs) {
		if seen[inc.ID] {
			continue
		}
		seen[inc.ID] = true
		if note := types.RemoveFirstHeldNote(inc); note != "" {
			pools[inc.RemoveFirst.Pool] = append(pools[inc.RemoveFirst.Pool], note)
			noted = append(noted, inc)
		}
	}
	slices.Reverse(noted) // the order they came in
	c.held.noted = noted
	c.held.mu.Lock()
	defer c.held.mu.Unlock()
	c.held.pools = pools
}

func (c *Controller) heldResizes() map[string][]string {
	c.held.mu.Lock()
	defer c.held.mu.Unlock()
	return c.held.pools
}
