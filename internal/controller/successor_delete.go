// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/mutation"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// An add-first replacement records on its successor operation that it may
// delete the pinned instance before the provider is asked, as remove-first
// does. From then on the delete may have reached the cloud whatever the step
// learns of it: the successor is never released, and the step does not run
// again. The reconcile pass reads from the pool how far the delete got, not
// from the pinned node, which the cloud may remove with its instance: it ends
// the replacement once the instance is gone, waits while it goes, sends the
// delete again as a new mutation once the pool has shown it untouched for a
// while, and leaves the replacement to an operator past removeFirstDeadline.
// A provider that cannot read its pool leaves it to an operator then. Where an
// instance can leave its pool and still run, the replacement ends only once
// the cloud shows the instance itself terminated (checkOldInstance).

const successorDeleteIntentAction = "add-first-delete-intent"

// untouchedBeforeRepeat is how long the pool must keep showing the pinned
// instance untouched before its delete is sent again: a delete the cloud has
// accepted may not show at once. Each repeat after it waits twice as long.
const untouchedBeforeRepeat = time.Minute

// untouchedDelete is what this controller has read of a recorded delete.
type untouchedDelete struct {
	since   time.Time // the first reading untouched since any other reading or repeat
	repeats int       // the repeats this controller sent
}

// foundTexts are the step results of an add-first delete that removed
// nothing of its own, by what the provider found: the pinned node, the
// successor and the operation.
var foundTexts = map[addfirst.Finding]string{
	addfirst.GroupUnlisted:         "the Auto Scaling group no longer lists the instance behind %s, and KubeNeuron did not terminate it; successor %s took over (operation %s)",
	addfirst.InstanceGroupUnlisted: "the instance group no longer lists the instance behind %s, and KubeNeuron did not delete it; successor %s took over (operation %s)",
	addfirst.DeleteRefused:         "Compute Engine refused the delete of the instance behind %s, and the instance group no longer lists it; successor %s took over (operation %s)",
	addfirst.NoPoolMachine:         "the node pool lists no machine for the instance behind %s, and KubeNeuron did not delete one; successor %s took over (operation %s)",
	addfirst.TerminateDenied:       "Amazon EC2 Auto Scaling denied the terminate call for the instance behind %s, and the Auto Scaling group no longer lists it; successor %s took over (operation %s)",
	addfirst.MachineDeleteRefused:  "Azure refused the delete of the machine for the instance behind %s, and the node pool lists no machine for it; successor %s took over (operation %s)",
}

// The step results of an add-first delete that was recorded and whose
// instance is gone: after a delete the cloud accepted, and after one of which
// KubeNeuron does not know that it was sent or accepted.
const (
	removedText         = "removed the instance behind %s; successor %s took over (operation %s)"
	goneUnconfirmedText = "the instance behind %s is gone from its pool, and KubeNeuron has no confirmation that its own delete removed it; successor %s took over (operation %s)"
)

// errSuccessorDeletePending is a step whose recorded delete did not answer
// with its end: the incident waits while the reconcile pass confirms it.
var errSuccessorDeletePending = errors.New("the removal of the original machine is not confirmed yet")

// errPoolNotAsPlanned is a step that sent no delete because of what the pool
// showed right before it. The machine or the sizes are not in it.
var errPoolNotAsPlanned = errors.New("the node pool was not as planned right before the delete of the old machine, and no delete was sent")

// errPoolNotConfirmed is the same step when it is not known that the pool
// changed: the provider could not confirm that the delete was safe to send.
var errPoolNotConfirmed = errors.New("the node pool could not be confirmed ready for the delete of the old machine, and no delete was sent")

// errOldInstanceUnread is an old machine its pool no longer lists and whose
// own state the cloud did not tell. The cloud's answer is not in it.
var errOldInstanceUnread = errors.New("the state of the old machine, which its pool no longer lists, could not be read")

// oldInstanceRemains is the error of a replacement whose old machine left its
// pool and is not terminated.
type oldInstanceRemains struct {
	state addfirst.InstanceState
	gone  string // the cloud's word for a machine that is no more
}

func (e oldInstanceRemains) Error() string {
	return "the pool no longer lists the old machine, and it is not " + e.gone + ": it is " + string(e.state)
}

// checkOldInstance returns nil once the old machine, which its pool no longer
// lists, is terminated, or when the provider reads only the pool. Otherwise
// it returns oldInstanceRemains or errOldInstanceUnread.
func (c *Controller) checkOldInstance(ctx context.Context, inc *types.Incident) error {
	reader, ok := c.platform.(platform.PinnedInstanceReader)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, successorSweepTimeout)
	defer cancel()
	state, err := reader.PinnedInstanceState(ctx, inc.Successor.Successor)
	if err != nil {
		return errOldInstanceUnread
	}
	if state.Remains() {
		if onComputeEngine(inc) {
			return oldInstanceRemains{state, "deleted"}
		}
		return oldInstanceRemains{state, "terminated"}
	}
	return nil
}

// keptMachine names the successor at the start of a sentence. Without a
// recorded node name it says only that there is a machine: its Node may not
// have registered, or KubeNeuron may not have seen it.
func keptMachine(rec *types.SuccessorRecord) string {
	if rec.Node == "" {
		return "The new machine"
	}
	return "The new node " + rec.Node
}

// oldInstanceHandover is the hand-over for err of a replacement that is
// otherwise done, or false while it is to be tried again: an old machine that
// is not terminated is left to an operator at once, one that cannot be read
// only when overdue.
func oldInstanceHandover(inc *types.Incident, err error, overdue bool) (handover, bool) {
	rec := inc.Successor
	var remains oldInstanceRemains
	var what string
	if left := errors.As(err, &remains); onComputeEngine(inc) && (left || errors.Is(err, errOldInstanceUnread)) {
		what, ok := computeEngineOldMachine(inc.Target.Node, rec.Pool, remains.state, overdue)
		return handover{
			What:    what + " " + keptMachine(rec) + " was kept.",
			Check:   "Find the old machine with your cloud provider, and delete it if nothing needs it. Then run",
			Command: settlementCommand(inc.ID),
		}, ok
	}
	switch {
	case errors.As(err, &remains):
		what = fmt.Sprintf("Pool %s no longer lists the old machine of node %s, but the machine is not terminated: the cloud provider shows it as %s.", rec.Pool, inc.Target.Node, remains.state)
		if remains.state == addfirst.OtherState {
			what = fmt.Sprintf("Pool %s no longer lists the old machine of node %s, but the cloud provider does not show the machine as terminated.", rec.Pool, inc.Target.Node)
		}
	case overdue && errors.Is(err, errOldInstanceUnread):
		what = fmt.Sprintf("Pool %s no longer lists the old machine of node %s, and KubeNeuron could not read from the cloud provider whether the machine is terminated.", rec.Pool, inc.Target.Node)
	default:
		return handover{}, false
	}
	return handover{
		What:    what + " It may still be running and billed. " + keptMachine(rec) + " was kept.",
		Check:   "Find the old machine with your cloud provider, and terminate it if nothing needs it. Then run",
		Command: settlementCommand(inc.ID),
	}, true
}

// replaceRecordingDelete is the step's replacement through a platform that
// records the delete first. Once it is recorded, the step ends only with
// what the pool confirms.
func (c *Controller) replaceRecordingDelete(ctx context.Context, inc *types.Incident, plat platform.SuccessorDeleteRecorder, pin cloud.NodeIdentity) (*types.ActionResult, error) {
	rec := inc.Successor
	recorded, sent, found := false, false, addfirst.Finding(0)
	// A delete recorded before this call, or one of a version that recorded
	// none, may have been sent: what the provider finds now does not show
	// that KubeNeuron deleted nothing.
	earlier := rec.DeleteIntentAt != nil || c.replaceStartedUnrecorded(ctx, inc)
	record := func() error {
		if err := c.claimSuccessorDelete(ctx, inc, pin); err != nil {
			return err
		}
		recorded = true
		return nil
	}
	var err error
	if withIntents, ok := plat.(platform.SuccessorDeleteIntents); ok {
		err = withIntents.ReplacePinnedNodeWithSuccessorIntents(ctx, pin, rec.Successor, record,
			addfirst.Intents{Found: func(f addfirst.Finding) { found = f }, Sent: func() { sent = true }})
	} else {
		err = plat.ReplacePinnedNodeWithSuccessorIntent(ctx, pin, rec.Successor, record)
		sent = err == nil
	}
	if sent {
		c.recordDeleteSent(ctx, inc)
	}
	if errors.Is(err, mutation.ErrGroupIdentity) {
		return nil, c.groupIdentityFailure(ctx, inc)
	}
	if err != nil && !recorded {
		return nil, c.unsentSuccessorDelete(ctx, inc, err)
	}
	if errors.Is(err, addfirst.ErrDeleteUnsent) && !earlier {
		// A pool that lost a machine since the plan looks like a delete under
		// way: nothing was sent, so there is none to follow.
		return nil, c.unsentDeleteFailure(ctx, inc, err)
	}
	if err != nil && ctx.Err() != nil && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		// The controller stops: the next one follows the delete from the pool.
		return nil, fmt.Errorf("platform.replace_node: %w: %w", errSuccessorDeletePending, err)
	}
	// The call may have ended with the step's time: what is left of it is
	// bounded as the reconcile pass bounds its own.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), successorSweepTimeout)
	defer cancel()
	text := removedText
	if inc.Successor.DeleteSentAt == nil {
		text = goneUnconfirmedText
	}
	done := okResult(inc, fmt.Sprintf(text, pin.Node, rec.Node, rec.Operation))
	if err == nil {
		if found != 0 {
			// Nothing was deleted: the reconcile pass ends the replacement,
			// or leaves it to an operator, when this does not.
			if err := c.checkOldInstance(ctx, inc); err != nil {
				return nil, fmt.Errorf("platform.replace_node: %w: %w", errSuccessorDeletePending, err)
			}
		}
		if err := c.endSuccessor(ctx, inc, types.SuccessorReplaced, ""); err != nil {
			return nil, fmt.Errorf("recording the replacement of %s: %w: %w", pin.Node, errSuccessorDeletePending, err)
		}
		// The provider deleted nothing of its own: the result says what it
		// found instead.
		if text, ok := foundTexts[found]; ok && !found.Refused() && !earlier {
			return okResult(inc, fmt.Sprintf(text, pin.Node, rec.Node, rec.Operation)), nil
		}
		return done, nil
	}
	observed, oerr := c.observeSuccessorDelete(ctx, inc)
	c.warnSuccessor(ctx, inc, "checking a recorded add-first delete failed", oerr)
	switch {
	case errors.Is(oerr, mutation.ErrGroupIdentity):
		return nil, c.groupIdentityFailure(ctx, inc)
	case oerr == nil && observed == addfirst.Settled:
		if ferr := c.finishSuccessorDelete(ctx, inc); ferr != nil {
			if errors.Is(ferr, mutation.ErrGroupIdentity) {
				return nil, c.groupIdentityFailure(ctx, inc)
			}
			return nil, fmt.Errorf("platform.replace_node: %w: %w", errSuccessorDeletePending, errors.Join(err, ferr))
		}
		// The group shows the replacement done after a refused delete, and
		// no earlier delete of the machine was recorded that may have done it.
		if text, ok := foundTexts[found]; ok && found.Refused() && !earlier {
			return okResult(inc, fmt.Sprintf(text, pin.Node, rec.Node, rec.Operation)), nil
		}
		return done, nil
	case oerr == nil && observed == addfirst.Unknown && errors.Is(err, cloud.ErrNeedsOperator):
		// Refused, and a pool the operation does not explain: the successor
		// stays, and nothing more is changed automatically. A pool that
		// shows the instance untouched may not show an accepted delete yet,
		// and is followed like one that shows it going.
		return nil, c.unsentSuccessorDelete(ctx, inc, err)
	}
	return nil, fmt.Errorf("platform.replace_node: %w: %w", errSuccessorDeletePending, err)
}

// replaceStartedUnrecorded reports whether a version that recorded no delete
// before it sent one, v1.0.0-rc.2 or earlier, may have started a replace step
// of inc: any start that namesAttempt does not tell to be of the current step
// attempt. Such a step may have sent its delete. A trail that cannot be read
// counts as one with a start of an earlier version.
func (c *Controller) replaceStartedUnrecorded(ctx context.Context, inc *types.Incident) bool {
	trail, err := c.store.AuditMatches(ctx, inc.ID, store.AuditFilter{Replacement: true})
	if err != nil {
		if c.log != nil {
			c.log.Warn("reading the history of a replacement failed", "incident", inc.ID,
				"step", c.stepForLog(ctx, inc, "platform.replace_node"), "err", stepLogError(err))
		}
		return true
	}
	id := actionID(inc)
	return slices.ContainsFunc(trail, func(e *types.AuditEntry) bool {
		return !e.DryRun && auditRow(e).StepRecord() && e.Result == auditStepStartResult("platform.replace_node") && !namesAttempt(e, id)
	})
}

func (c *Controller) groupIdentityFailure(ctx context.Context, inc *types.Incident) error {
	h := groupIdentityHandover(inc.ID)
	if err := c.endSuccessor(ctx, inc, types.SuccessorHandedOver, h.message()); err != nil {
		return errors.Join(errSuccessorDeletePending, err)
	}
	return keptSuccessorError{handover: h, err: mutation.ErrGroupIdentity}
}

// unsentDeleteFailure hands the replacement to an operator because of what the
// provider read right before the delete of the old machine, which it did not
// send, and no delete was recorded before this step: err, which can name a
// machine or the sizes, stays in the controller log.
func (c *Controller) unsentDeleteFailure(ctx context.Context, inc *types.Incident, err error) error {
	c.warnSuccessor(ctx, inc, "add-first delete not sent, replacement handed to operator", err)
	h, kind := unconfirmedPoolHandover(inc.ID), errPoolNotConfirmed
	if errors.Is(err, addfirst.ErrPoolNotAsPlanned) {
		h, kind = changedPoolHandover(inc.ID), errPoolNotAsPlanned
	}
	if serr := c.endSuccessor(ctx, inc, types.SuccessorHandedOver, h.message()); serr != nil {
		return errors.Join(errSuccessorDeletePending, serr)
	}
	return keptSuccessorError{handover: h, err: kind}
}

// unsentSuccessorDelete is the step's error for a replacement that ended
// without a delete to follow.
func (c *Controller) unsentSuccessorDelete(ctx context.Context, inc *types.Incident, err error) error {
	if errors.Is(err, cloud.ErrNeedsOperator) {
		// The old instance may be gone: the successor stays, and nothing
		// more is changed automatically.
		if serr := c.handOverSuccessor(ctx, inc, err); serr != nil {
			return errors.Join(c.cloudMutationFailure(inc.ID, "platform.replace_node", err), serr)
		}
	}
	return c.cloudMutationFailure(inc.ID, "platform.replace_node", err)
}

// claimSuccessorDelete records, before the delete is sent, that the step may
// delete the pinned instance of the incident's open operation. A repeat
// keeps the time of the first.
func (c *Controller) claimSuccessorDelete(ctx context.Context, inc *types.Incident, pin cloud.NodeIdentity) error {
	rec := inc.Successor.Clone()
	if !rec.Open() || rec.Instance != pin.InstanceID {
		return fmt.Errorf("successor operation %s does not replace %s", rec.Operation, pin.InstanceID)
	}
	rec.DeleteActionID = actionID(inc)
	if rec.DeleteIntentAt == nil {
		now := time.Now().UTC()
		rec.DeleteIntentAt = &now
	}
	return c.saveSuccessor(ctx, inc, rec, successorDeleteIntentAction,
		fmt.Sprintf("KubeNeuron is about to ask the cloud to delete the old machine %s of node %s. %s stays in the pool", pin.InstanceID, pin.Node, keptMachine(rec)))
}

// recordDeleteSent notes on the open operation that the cloud accepted its
// delete, also while the step or the controller ends. It is best effort: an
// operation without the note is worded as one whose delete is not confirmed.
func (c *Controller) recordDeleteSent(ctx context.Context, inc *types.Incident) {
	if inc.Successor.DeleteSentAt != nil {
		return
	}
	now := time.Now().UTC()
	// The save that ends the operation writes it too.
	inc.Successor.DeleteSentAt = &now
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), successorSweepTimeout)
	defer cancel()
	var saved *types.Incident
	err := c.store.WithTx(ctx, func(tx store.Tx) error {
		fresh, err := tx.GetIncident(ctx, inc.ID)
		if err != nil {
			return err
		}
		if !fresh.Successor.Open() || fresh.Successor.Operation != inc.Successor.Operation || fresh.Successor.DeleteSentAt != nil {
			return nil
		}
		fresh.Successor.DeleteSentAt = &now
		fresh.UpdatedAt = now
		saved = fresh
		return tx.UpdateIncident(ctx, fresh)
	})
	if err != nil {
		c.warnSuccessor(ctx, inc, "recording that the cloud accepted an add-first delete failed", err)
		return
	}
	if saved != nil {
		inc.Version, inc.UpdatedAt = saved.Version, saved.UpdatedAt
	}
}

// observeSuccessorDelete asks the provider how far the recorded delete got.
func (c *Controller) observeSuccessorDelete(ctx context.Context, inc *types.Incident) (addfirst.Observation, error) {
	plat, ok := c.platform.(platform.SuccessorDeleteRecorder)
	if !ok {
		return addfirst.Unknown, nil
	}
	readCtx, cancel := context.WithTimeout(ctx, successorSweepTimeout)
	defer cancel()
	return plat.ObserveSuccessorReplacement(readCtx, inc.Successor.Successor)
}

// finishSuccessorDelete ends a replacement whose pinned instance the pool
// shows gone: the provider closes the operation, on AKS by dropping the
// pool's tag, and the successor serves in the old node's place. It ends
// nothing while checkOldInstance does not find that instance terminated.
func (c *Controller) finishSuccessorDelete(ctx context.Context, inc *types.Incident) error {
	return c.finishSuccessorDeleteIf(ctx, inc, func() bool { return true })
}

// errOldNodeNotGone is a replacement left open because the last read of the
// old node found it or failed.
var errOldNodeNotGone = errors.New("the original node was not confirmed gone")

// finishSuccessorDeleteIf is finishSuccessorDelete for a replacement that
// rests on the old Node being gone: it asks stillGone right before the
// provider closes the operation, and returns errOldNodeNotGone when that says
// no. Once the provider has closed it, the record follows without another
// read.
func (c *Controller) finishSuccessorDeleteIf(ctx context.Context, inc *types.Incident, stillGone func() bool) error {
	plat, ok := c.platform.(platform.SuccessorDeleteRecorder)
	if !ok {
		return errors.New("the platform cannot close an add-first replacement")
	}
	if err := c.checkOldInstance(ctx, inc); err != nil {
		return err
	}
	if !stillGone() {
		return errOldNodeNotGone
	}
	callCtx, cancel := context.WithTimeout(ctx, successorSweepTimeout)
	_, err := plat.FinishSuccessorReplacement(callCtx, inc.Successor.Successor)
	cancel()
	if err != nil {
		return err
	}
	return c.endSuccessor(ctx, inc, types.SuccessorReplaced, "the pool shows the original machine gone")
}

// sweepSuccessorDelete follows one recorded delete from the pool, within a
// bounded time. It returns why the replacement is not settled yet, which it has
// logged unless it is errNotSettled.
func (c *Controller) sweepSuccessorDelete(ctx context.Context, inc *types.Incident) error {
	c.facts.startSweep(inc.ID)
	ctx, cancel := repeatTimeout(ctx)
	defer cancel()
	operation := inc.Successor.Operation
	err := c.followSuccessorDelete(ctx, inc)
	if !inc.Successor.Open() {
		c.untouched.Delete(inc.ID + "/" + operation)
	}
	// Once per reason: nothing is sent again until it changes.
	if err != nil && !errors.Is(err, errNotSettled) && c.logOnce.first("add-first-delete/"+inc.ID+"/"+err.Error()) {
		c.warnSuccessor(ctx, inc, "checking a recorded add-first delete failed", err)
	}
	return err
}

func (c *Controller) followSuccessorDelete(ctx context.Context, inc *types.Incident) error {
	rec := inc.Successor
	observed, err := c.observeSuccessorDelete(ctx, inc)
	key := inc.ID + "/" + rec.Operation
	read, _ := c.untouched.Load(key)
	seen, _ := read.(untouchedDelete)
	if err != nil || observed != addfirst.Untouched {
		seen.since = time.Time{}
	} else if seen.since.IsZero() {
		seen.since = time.Now()
	}
	c.untouched.Store(key, seen)
	overdue := time.Since(*rec.DeleteIntentAt) > removeFirstDeadline
	switch {
	case errors.Is(err, mutation.ErrGroupIdentity):
		return c.handOverSuccessorCleanup(ctx, inc, groupIdentityHandover(inc.ID))
	case err == nil && observed == addfirst.Settled:
		ferr := c.finishSuccessorDelete(ctx, inc)
		if errors.Is(ferr, mutation.ErrGroupIdentity) {
			return c.handOverSuccessorCleanup(ctx, inc, groupIdentityHandover(inc.ID))
		}
		if h, ok := oldInstanceHandover(inc, ferr, overdue); ok {
			return c.handOverSuccessorCleanup(ctx, inc, h)
		}
		if ferr == nil || !overdue {
			return ferr
		}
		c.warnSuccessor(ctx, inc, "closing an add-first replacement whose original machine is gone failed", ferr)
		return c.handOverSuccessorCleanup(ctx, inc, oldMachineGoneHandover(inc))
	case err == nil && observed == addfirst.ListedDeallocate:
		return c.handOverSuccessorCleanup(ctx, inc, aksRemovalHandover(inc, aksStillListed))
	case overdue:
		c.warnSuccessor(ctx, inc, "checking a recorded add-first delete failed", err)
		if providerOf(inc) == "azure" {
			return c.handOverSuccessorCleanup(ctx, inc, aksRemovalHandover(inc, aksUnconfirmed))
		}
		return c.handOverSuccessorCleanup(ctx, inc, unconfirmedDeleteHandover(inc))
	case err != nil:
		return err
	case observed != addfirst.Untouched || time.Since(seen.since) < untouchedBeforeRepeat<<seen.repeats:
		// Going, a pool the operation does not explain yet, or untouched
		// for too short a time: read again.
		return errNotSettled
	}
	// A held repeat is not one: it is sent by the first look after the hold
	// is gone, the pool still showing the instance untouched.
	tried, err := c.repeatSuccessorDelete(ctx, inc)
	if tried {
		c.untouched.Store(key, untouchedDelete{repeats: seen.repeats + 1})
	} else if err == nil {
		return errNotSettled
	}
	return err
}

// repeatSuccessorDelete sends the delete again as a new mutation, under
// every guard of its step: the step that was allowed to send it no longer
// runs, so its approval alone does not allow it again. It reports whether
// the platform was asked.
func (c *Controller) repeatSuccessorDelete(ctx context.Context, inc *types.Incident) (bool, error) {
	rec := inc.Successor
	plat, ok := c.platform.(platform.SuccessorDeleteRecorder)
	if !ok || rec.DeleteActionID != actionID(inc) || inc.CloudIdentity == nil {
		return false, nil
	}
	c.runtimeMu.RLock()
	defer c.runtimeMu.RUnlock()
	pinned := rec.Instance == inc.CloudIdentity.InstanceID
	hold, err := c.mutationRepeatHold(ctx, inc, pinned, rec.Operation, recoverymode.AddFirst, types.StateExecuting, types.StateEvaluating)
	if err != nil {
		return false, err
	}
	pin := *inc.CloudIdentity
	if hold.kind == "" {
		var owner string
		if err := c.store.WithTx(ctx, func(tx store.Tx) (err error) {
			owner, err = tx.NodeRemediationOwner(ctx, inc.Target.Node, pin.NodeUID)
			return err
		}); err != nil {
			return false, err
		}
		if owner != inc.ID {
			hold = repeatHold{kind: holdOther, why: "the incident no longer handles the original node"}
		}
	}
	logHeld := func(why string) {
		if c.logOnce.first("add-first-held/" + inc.ID + "/" + why) {
			c.log.Info("add-first delete not sent again", "incident", inc.ID, "operation", rec.Operation, "reason", stepLogText(why))
		}
	}
	if hold.kind != "" {
		why := hold.why
		if why == "" {
			why = hold.kind
		}
		logHeld(why)
		return false, nil
	}
	record := func() error {
		if why := hold.pool.confirmRepeat(ctx, c, inc); why != "" {
			logHeld(why)
			return errRepeatHeld
		}
		if err := c.checkRepeatPublication(ctx, inc); err != nil {
			return err
		}
		err := c.claimSuccessorDelete(ctx, inc, pin)
		if err == nil {
			hold.pool.written()
		}
		return err
	}
	sent, found := false, addfirst.Finding(0)
	if withIntents, ok := plat.(platform.SuccessorDeleteIntents); ok {
		err = withIntents.ReplacePinnedNodeWithSuccessorIntents(ctx, pin, rec.Successor, record,
			addfirst.Intents{Found: func(f addfirst.Finding) { found = f }, Sent: func() { sent = true }})
	} else {
		err = plat.ReplacePinnedNodeWithSuccessorIntent(ctx, pin, rec.Successor, record)
		sent = err == nil
	}
	if errors.Is(err, errRepeatHeld) {
		return false, nil
	}
	if sent {
		c.recordDeleteSent(ctx, inc)
	}
	if err == nil && found != 0 {
		// The instance left the pool since it was read.
		err = c.checkOldInstance(ctx, inc)
	}
	if err != nil {
		if errors.Is(err, mutation.ErrGroupIdentity) {
			return true, c.handOverSuccessorCleanup(ctx, inc, groupIdentityHandover(inc.ID))
		}
		// Followed from the pool again by the next look.
		return true, err
	}
	return true, c.endSuccessor(ctx, inc, types.SuccessorReplaced, "")
}

const (
	aksStillListed = "AKS still lists the old machine in a pool with scale-down mode Deallocate. The machine may still exist and be billed. A later scale-up can start it again."
	aksUnconfirmed = "After one hour KubeNeuron could not confirm that the old machine left the AKS pool. The machine may still exist and be billed."
)

func aksRemovalHandover(inc *types.Incident, reason string) handover {
	return handover{What: reason + " KubeNeuron did not remove the new node.", Check: "Check the machine and the size of the pool, then run", Command: settlementCommand(inc.ID)}
}

// unconfirmedDeleteHandover is a recorded delete the pool did not show done
// within removeFirstDeadline. It says that the cloud was asked only when the
// cloud is known to have accepted the delete.
func unconfirmedDeleteHandover(inc *types.Incident) handover {
	rec := inc.Successor
	what := "KubeNeuron was about to ask the cloud to delete the old machine of node %s. It has no confirmation that the cloud accepted a delete request, and it could not confirm in 1 hour whether the machine was deleted. %s was kept."
	if rec.DeleteSentAt != nil {
		what = "The controller asked the cloud to delete the old machine of node %s and could not confirm in 1 hour whether it was deleted. %s was kept."
	}
	return handover{
		What:    fmt.Sprintf(what, inc.Target.Node, keptMachine(rec)),
		Check:   fmt.Sprintf("Check that pool %s has the machines you expect, then run", rec.Pool),
		Command: settlementCommand(inc.ID),
	}
}

// oldMachineGoneHandover is a replacement that did not end, though the old
// machine is gone and the successor serves in its place.
func oldMachineGoneHandover(inc *types.Incident) handover {
	rec := inc.Successor
	return handover{
		What:    fmt.Sprintf("The replacement failed after the old machine of node %s was deleted. %s was kept, and pool %s has the planned number of nodes.", inc.Target.Node, keptMachine(rec), rec.Pool),
		Check:   "Check that the new node is Ready, then run",
		Command: settlementCommand(inc.ID),
	}
}
