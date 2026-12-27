// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/mutation"
	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/resizediff"
	"github.com/kubeneuron/kubeneuron/internal/owntext"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A planned remove-first replacement deletes the node's instance and then
// sets its pool back to the size it had, on a pool whose size does not come
// back on its own. The plan is the incident's: it is recorded before the
// cloud is asked for anything, before the delete is sent, after every step,
// and when it ends. The step drives it until the instance is gone; from
// there, and after a restart, the reconcile pass finishes it from the record
// alone. One plan is open per pool at a time.

// removeFirstDeadline is how long an open plan may go on past the delete,
// with errors or without progress, before it is left for an operator with
// the command that sets the size back.
var removeFirstDeadline = removefirst.Deadline

// errPoolPlanOpen is another incident's plan still open on the same pool.
var errPoolPlanOpen = errors.New("another remove-first replacement is open on the node pool")

// errPoolHeldForOperator is another incident's plan on the same pool left
// for an operator and not settled: the pool may still be short, so a new
// plan would take its size now as the size to set it back to.
var errPoolHeldForOperator = errors.New("node pool waits for an operator after another remove-first replacement")

// poolHeldError is why a pool is not used for a replacement now: kind is
// errPoolHeldForOperator, errPoolPlanOpen or errPoolSizeOpen, and msg the text
// an operator reads. KubeNeuron writes all of msg, with nothing from the cloud
// or the store in it.
type poolHeldError struct {
	kind error
	msg  string
}

func (e *poolHeldError) Error() string        { return e.msg }
func (e *poolHeldError) Is(target error) bool { return target == e.kind }

// KubeNeuronText marks the text as KubeNeuron's own (owntext.Own).
func (e *poolHeldError) KubeNeuronText() {}

// poolWait is a pool that waits for the replacement why names.
func poolWait(kind error, why string) error {
	return &poolHeldError{kind: kind, msg: kind.Error() + ": " + why}
}

const unknownDeletePoolReason = "the node pool could not be identified, so KubeNeuron did not send the delete. Check the node's pool membership and pool label before trying another replacement"

var errUnknownDeletePool = errors.New(unknownDeletePoolReason)

// deletePoolRefusal returns only the controller's reason for refusing the
// intent. A provider can wrap that refusal with its own diagnostic. It is
// shown to every reader and in the channels, so a wait for another
// replacement, which names that incident, is only in stepFailureDetail.
func deletePoolRefusal(err error) string {
	var held *poolHeldError
	switch {
	case errors.As(err, &held) && held.kind == errPoolHeldForOperator:
		return held.msg
	case errors.Is(err, errUnknownDeletePool):
		return unknownDeletePoolReason
	}
	return ""
}

// replaceRemoveFirst replaces the pinned node through a plan when the
// provider needs one. handled is false when it does not: the caller replaces
// by deleting only.
func (c *Controller) replaceRemoveFirst(ctx context.Context, inc *types.Incident, plat platform.PlannedRemoveFirstRecycler, pin cloud.NodeIdentity) (res *types.ActionResult, handled bool, err error) {
	op := successorOperation(inc)
	if rec := inc.RemoveFirst; rec.Open() && rec.Operation != op {
		return nil, true, owntext.Errorf("platform.replace_node: remove-first operation %s of an earlier attempt is still setting node pool %s back", rec.Operation, rec.Pool)
	}
	if rec := inc.RemoveFirst; rec != nil && !rec.Open() && rec.Operation == op && rec.Phase != cloud.RemoveFirstPlanned {
		// This attempt's plan already ended past the delete: it is not
		// planned, or deleted, again.
		if rec.Outcome == types.RemoveFirstRestored {
			return okResult(inc, fmt.Sprintf("the instance behind %s was deleted and node pool %s set back to its size (operation %s)", pin.Node, rec.Pool, rec.Operation)), true, nil
		}
		return nil, true, fmt.Errorf("platform.replace_node: remove-first operation %s ended %s: %s", rec.Operation, rec.Outcome, rec.Reason)
	}
	if _, bounded := ctx.Deadline(); !bounded {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultRecycleWaitTimeout)
		defer cancel()
	}
	var waited error
	for !inc.RemoveFirst.Open() {
		if err := c.awaitPoolSize(ctx, inc); err != nil {
			return nil, true, fmt.Errorf("platform.replace_node: %w", endedWait(ctx, err, waited))
		}
		plan, err := plat.PlanRemoveFirst(ctx, pin, op)
		if errors.Is(err, cloud.ErrRemoveFirstUnplanned) {
			return nil, false, nil
		}
		if err != nil {
			return nil, true, fmt.Errorf("platform.replace_node: %w", endedWait(ctx, err, waited))
		}
		// A plan of another incident on the pool is waited for; the plan is
		// made again once it ends, since the pool's size may have changed.
		if err := c.claimRemoveFirst(ctx, inc, plan); err != nil {
			if !errors.Is(err, errPoolPlanOpen) && !errors.Is(err, errPoolSizeOpen) || !c.pause(ctx) {
				return nil, true, fmt.Errorf("platform.replace_node: %w", endedWait(ctx, err, waited))
			}
			waited = err
		}
	}
	for {
		rec := inc.RemoveFirst
		if err := c.continueRemoveFirst(ctx, inc, plat, pin); err != nil {
			// Once the delete is committed the node is not given back: a
			// transient error is retried here, then by the reconcile pass.
			if !inc.RemoveFirst.Open() || inc.RemoveFirst.Phase == cloud.RemoveFirstPlanned || !c.pause(ctx) {
				return nil, true, fmt.Errorf("platform.replace_node: %w", err)
			}
			continue
		}
		switch {
		case inc.RemoveFirst.Outcome == types.RemoveFirstNeedsOperator:
			return nil, true, errors.New(inc.RemoveFirst.Reason)
		case !inc.RemoveFirst.Open():
			return okResult(inc, fmt.Sprintf("deleted the instance behind %s and set node pool %s back to its size (operation %s)", pin.Node, rec.Pool, rec.Operation)), true, nil
		case inc.RemoveFirst.Phase == cloud.RemoveFirstResizing && !removefirst.ResizeMaySend(inc.RemoveFirst.RemoveFirstPlan):
			// The node is gone and the resize sent; the reconcile pass sees
			// the size set back.
			return okResult(inc, fmt.Sprintf("deleted the instance behind %s; node pool %s is being set back to its size (operation %s)", pin.Node, rec.Pool, rec.Operation)), true, nil
		}
		if !c.pause(ctx) {
			return nil, true, fmt.Errorf("platform.replace_node: remove-first operation %s still in phase %s: %w", rec.Operation, inc.RemoveFirst.Phase, ctx.Err())
		}
	}
}

// endedWait is waited, the last wait of a step, when all that err tells a
// reader is that ctx ended later, on its own or while the replacement was
// planned. An err that names what failed stays, also when it failed for time.
func endedWait(ctx context.Context, err, waited error) error {
	if waited == nil || ctx.Err() == nil {
		return err
	}
	ended, detail := stepFailureDetail(ctx.Err()), stepFailureDetail(err)
	if detail == ended || detail == planningReplacement+": "+ended+cloudLogHint {
		return waited
	}
	return err
}

// pause waits one poll interval; false when ctx ended first.
func (c *Controller) pause(ctx context.Context) bool {
	timer := time.NewTimer(c.successorPollInterval())
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// claimRemoveFirst records a new plan on the incident, unless another
// incident has a plan open on the same pool: two plans would each restore a
// size the other changed. The check is made in the transaction that writes
// the plan; only the leader writes plans, and the lock keeps its own
// replace steps from checking at the same time.
func (c *Controller) claimRemoveFirst(ctx context.Context, inc *types.Incident, plan cloud.RemoveFirstPlan) error {
	c.removeFirstPools.Lock()
	defer c.removeFirstPools.Unlock()
	rec := &types.RemoveFirstRecord{RemoveFirstPlan: plan}
	size := removefirst.PlannedSize(plan)
	if size == "" {
		size = "its size"
	}
	return c.saveRemoveFirst(ctx, inc, rec, "remove-first-planned",
		fmt.Sprintf("planned operation %s: delete the instance, then set node pool %s back to %s", plan.Operation, plan.Pool, size))
}

// plannedAgain reports whether action plans again an operation that ended
// before its delete, as a step restarted after the sweep closed its plan
// does: the one write over an ended plan of the same operation.
func plannedAgain(ended *types.RemoveFirstRecord, action string) bool {
	return action == "remove-first-planned" && ended.Outcome == types.RemoveFirstNotStarted
}

const deleteIntentAction = "remove-first-delete-intent"

// deleteRepeatAction records a recorded delete sent again, before it is sent.
const deleteRepeatAction = "remove-first-delete-repeated"

// claimDeleteIntent commits the target, optional resize diff and audit before
// the provider may issue its first delete. A retry must reconcile this record.
func (c *Controller) claimDeleteIntent(ctx context.Context, inc *types.Incident, pin cloud.NodeIdentity, pool, machine, successor string) error {
	return c.recordDeleteIntent(ctx, inc, pin, pool, machine, successor, removefirst.Grow{})
}

func (c *Controller) recordDeleteIntent(ctx context.Context, inc *types.Incident, pin cloud.NodeIdentity, pool, machine, successor string, resumed removefirst.Grow) error {
	if err := pin.Validate(); err != nil {
		return err
	}
	if pool == "" {
		return errUnknownDeletePool
	}
	if machine == "" {
		return errors.New("remove-first delete requires a known pool and machine")
	}
	rec := &types.RemoveFirstRecord{
		Version: 1, DeleteActionID: actionID(inc), Provider: providerOf(inc), DeleteTarget: &pin, MachineName: machine,
		RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: successorOperation(inc), Pool: pool, Instance: pin.InstanceID,
			Phase: cloud.RemoveFirstDeleting, PlannedAt: time.Now().UTC()},
	}
	if grown := inc.RemoveFirst; grown.Open() && grown.Version == 1 && grown.Phase == removefirst.PhaseGrowing &&
		grown.Operation == rec.Operation && grown.DeleteActionID == rec.DeleteActionID && grown.DeleteTarget != nil && *grown.DeleteTarget == pin {
		// This attempt's own grow, now applied: the same record moves on to
		// the delete, keeping when it started and what the pool was.
		if !strings.EqualFold(grown.MachineName, machine) || grown.Pool != pool {
			return fmt.Errorf("remove-first delete of %s in pool %s does not match the recorded grow for %s in pool %s", machine, pool, grown.MachineName, grown.Pool)
		}
		rec = grown.Clone()
		rec.Phase = cloud.RemoveFirstDeleting
	}
	if resumed.Marker != "" || resumed.Snapshot != "" {
		if pool != resumed.Pool || !strings.EqualFold(machine, resumed.Machine) || (rec.State[stateMarker] != "" && rec.State[stateMarker] != resumed.Marker) {
			return removefirst.ErrTargetChanged
		}
		saveGrowth(rec, resumed)
	}
	if successor != "" {
		rec.State = resizediff.WithInstance(rec.State, successor)
	}
	c.removeFirstPools.Lock()
	defer c.removeFirstPools.Unlock()
	return c.saveRemoveFirst(ctx, inc, rec, deleteIntentAction, "recorded the removal target before sending the delete")
}

// poolPlanOpen is another incident's open plan on the pool of rec, or one
// left for an operator and not settled, read in tx.
func poolPlanOpen(ctx context.Context, tx store.Tx, inc *types.Incident, rec *types.RemoveFirstRecord) error {
	scope := &store.PlanPool{Provider: providerOf(inc), Name: rec.Pool}
	open, err := tx.ListIncidents(ctx, store.IncidentFilter{OpenRemoveFirst: true, PlanPool: scope})
	if err != nil {
		return err
	}
	for _, other := range open {
		if other.ID != inc.ID && other.RemoveFirst.Pool == rec.Pool && providerOf(other) == providerOf(inc) {
			return poolWait(errPoolPlanOpen, fmt.Sprintf("incident %s is still setting node pool %s back to its size (operation %s); waiting", other.ID, rec.Pool, other.RemoveFirst.Operation))
		}
	}
	if rec.Phase == cloud.RemoveFirstPlanned {
		// The plan was made while the size on record was being written.
		if err := refusePoolSizeOpen(ctx, tx, inc, rec.Pool); err != nil {
			return err
		}
	}
	held, err := tx.ListIncidents(ctx, store.IncidentFilter{UnsettledRemoveFirst: true, PlanPool: scope})
	if err != nil {
		return err
	}
	// A record with no pool name holds no pool: it cannot be told apart from
	// another one without a name.
	for _, other := range held {
		if other.ID != inc.ID && rec.Pool != "" && other.RemoveFirst.Pool == rec.Pool && providerOf(other) == providerOf(inc) {
			return &poolHeldError{kind: errPoolHeldForOperator, msg: poolWaitsForOperator(rec.Pool, other) + "; this repair is refused until then"}
		}
	}
	return nil
}

// poolWaitsForOperator says that pool waits for the outcome of the
// remove-first replacement of held, and how to record it.
func poolWaitsForOperator(pool string, held *types.Incident) string {
	return fmt.Sprintf("node pool %s waits for an operator after incident %s (operation %s): check the pool's size, set it back if it is short, and run %s",
		pool, held.ID, held.RemoveFirst.Operation, settlementCommand(held.ID))
}

// poolHeldForOperator is the incident whose remove-first replacement in pool,
// that of inc's node (nodePool), was left for an operator and has no recorded
// outcome; nil when there is none or the pool is unknown. Once a step of inc
// that takes the node out of service has started, it is nil too: the node may
// be cordoned already, and the replacement's plan is refused instead
// (poolPlanOpen).
func (c *Controller) poolHeldForOperator(ctx context.Context, inc *types.Incident, pool string) (*types.Incident, error) {
	if pool == "" {
		return nil, nil
	}
	scope := &store.PlanPool{Provider: providerOf(inc), Name: pool}
	held, err := c.store.ListIncidents(ctx, store.IncidentFilter{UnsettledRemoveFirst: true, PlanPool: scope})
	if err != nil {
		diagnostic := stepLogError(err)
		if c.logOnce.first("pool-held/" + inc.ID + "/" + diagnostic) {
			c.log.Warn("could not read the replacements left for an operator", "incident", inc.ID, "step", c.stepForLog(ctx, inc, "platform.replace_node"), "err", diagnostic)
		}
		return nil, err
	}
	for _, other := range held {
		if other.ID != inc.ID && other.RemoveFirst.Pool == pool && providerOf(other) == providerOf(inc) {
			var starts []string
			for _, action := range disruptiveActions {
				starts = append(starts, auditStepStartResult(action))
			}
			trail, err := c.store.AuditMatches(ctx, inc.ID, store.AuditFilter{Results: starts})
			if err != nil {
				return nil, err
			}
			for _, e := range trail {
				if action, ok := strings.CutPrefix(e.Result, auditStepStartPrefix); ok && auditRow(e).StepRecord() && takesNodeOutOfService(action) {
					return nil, nil
				}
			}
			return other, nil
		}
	}
	return nil, nil
}

// sentDeleteSaveTimeout bounds the save of a delete whose answer took the rest
// of the pass's time.
const sentDeleteSaveTimeout = 10 * time.Second

// continueRemoveFirst moves the incident's open plan on by one step and
// records what came of it. A pool that refuses the plan before the delete
// ends it with nothing changed; one that cannot be set back safely, or a plan
// past its deadline, ends it for an operator. Any other error leaves the plan
// open, to be continued.
func (c *Controller) continueRemoveFirst(ctx context.Context, inc *types.Incident, plat platform.PlannedRemoveFirstRecycler, pin cloud.NodeIdentity) error {
	rec := inc.RemoveFirst.Clone()
	waited := rec.State[types.RemoveFirstDeleteWaitsFor]
	plan := rec.RemoveFirstPlan
	if waited != "" {
		// Each read says anew whether the delete waits for the pool.
		plan.State = maps.Clone(plan.State)
		delete(plan.State, types.RemoveFirstDeleteWaitsFor)
	}
	next, err := plat.ContinueRemoveFirst(ctx, pin, plan)
	if err != nil && waited != "" && !errors.Is(err, removefirst.ErrDeleteSent) {
		next.State = rec.State // a failed read does not end the wait
	}
	if next.Phase != rec.Phase || !maps.Equal(next.State, rec.State) {
		action, result := "remove-first-"+string(next.Phase), fmt.Sprintf("operation %s: %s", rec.Operation, next.Phase)
		if next.State[types.RemoveFirstDeleteWaitsFor] != "" {
			action, result = "remove-first-held", fmt.Sprintf(
				"Node pool %s is still changing, or does not list exactly the planned machines. KubeNeuron sends no request to delete the machine of node %s while this is so. "+
					"It checks again until one hour after the replacement was planned, then hands the replacement to an operator.", rec.Pool, inc.Target.Node)
		}
		rec.RemoveFirstPlan = next
		save := ctx
		if errors.Is(err, removefirst.ErrDeleteSent) && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			// The request used up the pass's time. That it was sent is recorded
			// all the same, or the wait would still be shown as going on.
			var cancel context.CancelFunc
			save, cancel = context.WithTimeout(context.WithoutCancel(ctx), sentDeleteSaveTimeout)
			defer cancel()
		}
		if serr := c.saveRemoveFirst(save, inc, rec, action, result); serr != nil {
			return errors.Join(err, serr)
		}
	}
	var left *removefirst.InstanceNotDeleted
	switch {
	case errors.As(err, &left):
		what, ok := computeEngineOldMachine(inc.Target.Node, rec.Pool, left.State, time.Since(rec.PlannedAt) > removeFirstDeadline)
		if !ok {
			return err
		}
		c.log.Warn("remove-first plan needs an operator", "incident", inc.ID, "step", c.stepForLog(ctx, inc, "platform.replace_node"),
			"operation", rec.Operation, "err", stepLogError(err))
		if rec.Phase == cloud.RemoveFirstDeleting {
			what += " KubeNeuron did not set the size of the pool back."
		}
		return c.parkWithHandover(ctx, inc, handover{
			What: what,
			Check: fmt.Sprintf("Find the old machine with your cloud provider, and delete it if nothing needs it. Check the size of the pool; if it is one node short, set it back to %s. Then run",
				plannedPoolSize(inc)),
			Command: settlementCommand(inc.ID),
		})
	case errors.Is(err, cloud.ErrRemoveFirstUnavailable) && rec.Phase == cloud.RemoveFirstPlanned:
		// Log the provider response without copying it to the audit.
		c.log.Warn("remove-first plan unavailable", "incident", inc.ID, "step", c.stepForLog(ctx, inc, "platform.replace_node"), "err", stepLogError(err))
		if eerr := c.endRemoveFirst(ctx, inc, types.RemoveFirstNotStarted, cloud.ErrRemoveFirstUnavailable.Error()); eerr != nil {
			return errors.Join(err, eerr)
		}
		return err
	case errors.Is(err, mutation.ErrGroupIdentity):
		return c.parkWithHandover(ctx, inc, groupIdentityHandover(inc.ID))
	case errors.Is(err, removefirst.ErrPoolGone):
		return c.parkWithHandover(ctx, inc, handover{What: fmt.Sprintf("Pool %s no longer exists, so its size cannot be restored. Nothing more will be changed.", rec.Pool), Check: "Check the cluster, then run", Command: settlementCommand(inc.ID)})
	case errors.Is(err, cloud.ErrNeedsOperator):
		c.logRemoveFirstHandover(ctx, inc, err)
		return c.parkWithHandover(ctx, inc, restoreHandover(err, rec.Pool, plannedPoolSize(inc), inc.ID))
	case err != nil:
		if time.Since(rec.PlannedAt) > removeFirstDeadline && rec.Phase != cloud.RemoveFirstPlanned {
			c.logRemoveFirstHandover(ctx, inc, err)
			return c.removeFirstOverdue(ctx, inc, rec)
		}
		return err
	case next.Phase == cloud.RemoveFirstDone && next.State[removefirst.StateEvidence] == removefirst.EvidenceFinalState:
		return c.endRemoveFirst(ctx, inc, types.RemoveFirstRestored, finalStateEvidence)
	case next.Phase == cloud.RemoveFirstDone:
		return c.endRemoveFirst(ctx, inc, types.RemoveFirstRestored, "")
	}
	return c.removeFirstOverdue(ctx, inc, inc.RemoveFirst)
}

// Handover consumes a provider error instead of returning it to the sweep.
// An inconclusive read can also reach the deadline without an error.
func (c *Controller) logRemoveFirstHandover(ctx context.Context, inc *types.Incident, err error) {
	if err != nil {
		c.log.Warn("remove-first plan needs an operator", "incident", inc.ID, "step", c.stepForLog(ctx, inc, "platform.replace_node"),
			"operation", inc.RemoveFirst.Operation, "err", stepLogError(err))
	}
}

func (c *Controller) parkMissingRemoveFirstIdentity(ctx context.Context, inc *types.Incident) error {
	ctx = c.prepareRemoveFirstHandover(ctx, inc)
	pool := inc.RemoveFirst.Pool
	planned := plannedPoolSize(inc)
	return c.parkWithHandover(ctx, inc, handover{
		What:    fmt.Sprintf("KubeNeuron cannot confirm which cloud machine belonged to node %s when the replacement in pool %s started.", inc.Target.Node, pool),
		Check:   fmt.Sprintf("Check the original machine and the size of pool %s; if the pool is one node short, set it back to %s. Then run", pool, planned),
		Command: settlementCommand(inc.ID),
	})
}

func plannedPoolSize(inc *types.Incident) string {
	if total, ok := removefirst.PlannedTotal(inc.RemoveFirst.RemoveFirstPlan); ok {
		return fmt.Sprintf("%d nodes", total)
	}
	return "its size before the replacement"
}

// finalStateEvidence is the reason of a plan ended without the resize
// operation's own report.
const finalStateEvidence = "confirmed by the pool's final state, not by the cloud operation"

func unconfirmedResize(node, pool string) string {
	return fmt.Sprintf("Node %s was removed from pool %s, and after more than an hour KubeNeuron could not confirm that the pool size was set back.", node, pool)
}

func overdueResizeReason(node, pool string, size removefirst.PoolSize, read bool) string {
	if !read {
		return unconfirmedResize(node, pool)
	}
	if size.Current < size.Planned {
		return fmt.Sprintf("Pool %s has had %d of %d nodes for more than an hour: node %s was removed and the pool size was not set back.", pool, size.Current, size.Planned, node)
	}
	// A pool's total does not tell us whether the operation finished.
	return fmt.Sprintf("Pool %s has %d nodes, planned %d. More than an hour after the replacement was planned, KubeNeuron still has no final result for it; the node count alone does not show that the replacement finished.", pool, size.Current, size.Planned)
}

// removeFirstOverdue ends a plan past the delete that is still open after
// removeFirstDeadline, for an operator. A plan at planned changed nothing
// and is left to its step.
func (c *Controller) removeFirstOverdue(ctx context.Context, inc *types.Incident, rec *types.RemoveFirstRecord) error {
	if !rec.Open() || rec.Phase == cloud.RemoveFirstPlanned || time.Since(rec.PlannedAt) <= removeFirstDeadline {
		return nil
	}
	reason := fmt.Sprintf("Replacement of node %s in pool %s started more than an hour ago, and KubeNeuron could not confirm that the machine was removed.", inc.Target.Node, rec.Pool)
	if rec.Phase == cloud.RemoveFirstResizing {
		size, read := c.observePoolSize(ctx, inc)
		reason = overdueResizeReason(inc.Target.Node, rec.Pool, size, read)
	}
	return c.parkRemoveFirst(ctx, inc, reason)
}

// saveRemoveFirst persists rec on the incident with one audit row, and keeps
// inc in step with what was written.
func (c *Controller) saveRemoveFirst(ctx context.Context, inc *types.Incident, rec *types.RemoveFirstRecord, action, result string) error {
	return c.saveRemoveFirstDetail(ctx, inc, rec, action, result, nil, nil)
}

// saveRemoveFirstDetail is saveRemoveFirst for a record of a kind that keeps
// the text behind its result in types.AuditDetailParam: detail, when not
// nil, is that text, "" when there is none. notice, when not nil, is stored
// in the same transaction, for the caller to send once it commits.
func (c *Controller) saveRemoveFirstDetail(ctx context.Context, inc *types.Incident, rec *types.RemoveFirstRecord, action, result string, detail *string, notice *storedNotice) error {
	now := time.Now()
	var saved *types.Incident
	var growth *storedNotice
	var noticeID int64
	if notice != nil {
		if _, ok := c.store.(store.PendingNoticeStore); ok {
			rec = rec.Clone()
			rec.NoticeState = types.SuccessorNoticePending
		}
	}
	err := c.store.WithTx(ctx, func(tx store.Tx) error {
		fresh, err := tx.GetIncident(ctx, inc.ID)
		if err != nil {
			return err
		}
		if creating := action == deleteIntentAction || action == growIntentAction; creating {
			// Only a delete after this attempt's own open grow may follow a
			// record of the same operation.
			afterGrow := action == deleteIntentAction && fresh.RemoveFirst.Open() && fresh.RemoveFirst.Version == 1 &&
				fresh.RemoveFirst.Phase == removefirst.PhaseGrowing && fresh.RemoveFirst.Operation == rec.Operation
			if fresh.Version != inc.Version || fresh.RemoveFirst != nil && fresh.RemoveFirst.Operation == rec.Operation && !afterGrow {
				return store.ErrConflict
			}
		} else if rec.Version == 1 && (!fresh.RemoveFirst.Open() || fresh.RemoveFirst.Version != 1) {
			return store.ErrConflict
		} else if ended := fresh.RemoveFirst; ended != nil && ended.Operation == rec.Operation && !ended.Open() && !plannedAgain(ended, action) {
			// Ended meanwhile, as by an operator's settlement: a pass that
			// read the plan before must not open it again.
			return store.ErrConflict
		}
		if fresh.RemoveFirst.Open() && fresh.RemoveFirst.Operation != rec.Operation {
			return store.ErrConflict
		}
		// A stale pass cannot reopen the delete, erase a new hold or repeat it.
		if fresh.RemoveFirst.Open() && fresh.RemoveFirst.Phase == types.RemoveFirstGrowthHeld &&
			(inc.RemoveFirst.Phase != types.RemoveFirstGrowthHeld || rec.Open() ||
				fresh.RemoveFirst.State[stateHeldDeletion] != inc.RemoveFirst.State[stateHeldDeletion]) {
			return store.ErrConflict
		}
		if notice != nil && fresh.State != notice.to {
			// The notice says which state the incident is in.
			return store.ErrConflict
		}
		if rec.Open() && !fresh.RemoveFirst.Open() {
			if err := poolPlanOpen(ctx, tx, fresh, rec); err != nil {
				return err
			}
		}
		fresh.RemoveFirst = rec.Clone()
		fresh.UpdatedAt = now
		if err := tx.UpdateIncident(ctx, fresh); err != nil {
			return err
		}
		if action == growthHoldAction {
			growth, err = c.queueGrowthNotice(ctx, tx, fresh)
			if err != nil {
				return err
			}
		}
		saved = fresh
		params := map[string]string{"operation": rec.Operation, "pool": rec.Pool, "phase": string(rec.Phase), "outcome": rec.Outcome}
		if detail != nil {
			params[types.AuditDetailParam] = *detail
		}
		if err := tx.AppendAudit(ctx, &types.AuditEntry{
			IncidentID: inc.ID, Time: now, FromState: fresh.State, ToState: fresh.State,
			Actor: "system", Action: action, Result: result, DryRun: fresh.DryRun,
			Params: params,
		}); err != nil || notice == nil {
			return err
		}
		noticeID, err = c.addNotice(ctx, tx, removeFirstNoticeRow(fresh, notice.ev.Message))
		return err
	})
	if err != nil {
		return err
	}
	if notice != nil {
		notice.id, notice.key = noticeID, removeFirstNoticeKey(saved)
	}
	inc.RemoveFirst = saved.RemoveFirst.Clone()
	inc.Version = saved.Version
	inc.UpdatedAt = saved.UpdatedAt
	if growth != nil {
		return c.sendNotice(ctx, growth)
	}
	return nil
}

// endRemoveFirst closes the plan with an outcome.
func (c *Controller) endRemoveFirst(ctx context.Context, inc *types.Incident, outcome, reason string) error {
	return c.endRemoveFirstNoticed(ctx, inc, outcome, reason, nil)
}

// endRemoveFirstNoticed is endRemoveFirst that also stores notice, when not
// nil, with the end of the plan.
func (c *Controller) endRemoveFirstNoticed(ctx context.Context, inc *types.Incident, outcome, reason string, notice *storedNotice) error {
	rec := inc.RemoveFirst.Clone()
	if !rec.Open() {
		return nil
	}
	now := time.Now().UTC()
	rec.Outcome, rec.Reason, rec.OwnReason, rec.EndedAt = outcome, reason, reason != "", &now
	if rec.Version == 1 && outcome == types.RemoveFirstDeleteConfirmed {
		rec.Phase = cloud.RemoveFirstDone
	}
	result := fmt.Sprintf("operation %s ended %s", rec.Operation, outcome)
	if size := removefirst.PlannedSize(rec.RemoveFirstPlan); size != "" {
		result += fmt.Sprintf(" (planned size of node pool %s: %s)", rec.Pool, size)
	}
	if reason != "" {
		result += ": " + reason
	}
	if outcome == types.RemoveFirstNeedsOperator {
		c.log.Error("a remove-first replacement needs an operator", "incident", inc.ID, "pool", rec.Pool, "reason", reason)
	}
	var kept *string
	if outcome == types.RemoveFirstNotStarted || outcome == types.RemoveFirstNeedsOperator {
		// An empty marker distinguishes an authored result from legacy text.
		kept = new(string)
	}
	if err := c.saveRemoveFirstDetail(ctx, inc, rec, "remove-first-"+outcome, result, kept, notice); err != nil {
		return err
	}
	c.poolReplacementEnded(rec.Pool)
	return nil
}

// collectRemoveFirst gathers the open plans no step drives: after a restart
// or a change of leader, or once the step has returned with the size still
// being set back. A plan still at planned reached nothing in the cloud; with
// its step gone, it is ended.
func (c *Controller) collectRemoveFirst(ctx context.Context) ([]checkPlace, func()) {
	_, ok := c.platform.(platform.PlannedRemoveFirstRecycler)
	if !ok {
		return nil, func() {}
	}
	open, err := c.store.ListIncidents(ctx, store.IncidentFilter{OpenRemoveFirst: true})
	if err != nil {
		c.log.Error("listing open remove-first plans failed", "err", stepLogError(err))
		return nil, func() {}
	}
	finish := func() {
		// Pools handed to an operator stay noted until the incident is
		// resolved.
		parked, err := c.store.ListIncidents(ctx, store.IncidentFilter{States: []types.IncidentState{types.StateNeedsHuman}})
		if err != nil {
			c.log.Warn("listing incidents for held pools failed", "err", stepLogError(err))
			// A failed read is no sign that a pool was settled: the incidents
			// noted last stay noted, one handed over since then included, and
			// what this pass read of one wins.
			c.noteHeldResizes(append(slices.Clone(c.held.noted), open...))
			return
		}
		c.noteHeldResizes(append(slices.Clone(open), parked...))
	}
	immediate, plans := c.turns.sweepPlaces(open)
	for _, inc := range immediate {
		if !c.isInFlight(inc.ID) {
			c.sweepRemoveFirstPlan(ctx, inc)
		}
	}
	return plans, finish
}

func (c *Controller) sweepRemoveFirstPlan(ctx context.Context, inc *types.Incident) {
	plat := c.platform.(platform.PlannedRemoveFirstRecycler)
	if rec := inc.RemoveFirst; rec.Version != 0 {
		if rec.Version == 1 && rec.Phase == removefirst.PhaseGrowing {
			if err := c.sweepGrow(ctx, inc); err != nil {
				c.log.Warn("checking recorded grow failed",
					"incident", inc.ID, "step", c.stepForLog(ctx, inc, "platform.replace_node"), "err", stepLogError(err))
			}
		} else if rec.Version == 1 {
			// Once per reason: the delete is not sent until it changes.
			if err := c.sweepTargetedDelete(ctx, inc); err != nil && c.logOnce.first("remove-first-delete/"+inc.ID+"/"+err.Error()) {
				c.log.Warn("checking recorded delete failed; the delete is not sent",
					"incident", inc.ID, "step", c.stepForLog(ctx, inc, "platform.replace_node"), "err", stepLogError(err))
			}
		}
		return
	}
	if inc.RemoveFirst.Phase == cloud.RemoveFirstPlanned {
		if err := c.endRemoveFirst(ctx, inc, types.RemoveFirstNotStarted, "the step that planned it stopped before the delete; KubeNeuron sent neither a resize nor a delete to the cloud for it"); err != nil {
			c.log.Error("recording an unstarted remove-first plan failed", "incident", inc.ID, "err", stepLogError(err))
		}
		return
	}
	if inc.CloudIdentity == nil {
		if err := c.parkMissingRemoveFirstIdentity(ctx, inc); err != nil {
			c.log.Error("recording a remove-first plan for an operator failed", "incident", inc.ID, "err", stepLogError(err))
		}
		return
	}
	sctx, cancel := repeatTimeout(ctx)
	var err error
	if removefirst.ResizeMaySend(inc.RemoveFirst.RemoveFirstPlan) {
		err = c.sweepResize(sctx, inc, plat)
	} else {
		// Not under repeatHold, unlike the resize: a pause, dry-run or a
		// node pause does not hold it. While the old instance is present,
		// this resends the plan's own delete with the same request ID,
		// which Compute Engine runs once for as long as it keeps that ID.
		sctx = c.prepareRemoveFirstHandover(sctx, inc)
		err = c.continueRemoveFirst(sctx, inc, plat, *inc.CloudIdentity)
	}
	if err != nil {
		c.log.Warn("continuing a remove-first replacement failed; retrying", "incident", inc.ID, "step", c.stepForLog(ctx, inc, "platform.replace_node"), "operation", inc.RemoveFirst.Operation, "err", stepLogError(err))
	}
	cancel()
}

func (c *Controller) observeDeleteTarget(ctx context.Context, rec *types.RemoveFirstRecord) (removefirst.Observation, error) {
	state := removefirst.Unknown
	var err error
	if observer, ok := c.platform.(interface {
		ObservePinnedDelete(context.Context, cloud.NodeIdentity, string, string) (removefirst.Observation, error)
	}); ok && rec.DeleteTarget != nil {
		readCtx, cancel := context.WithTimeout(ctx, successorSweepTimeout)
		state, err = observer.ObservePinnedDelete(readCtx, *rec.DeleteTarget, rec.Pool, rec.MachineName)
		cancel()
	}
	return state, err
}

// awaitDeletedTarget holds the replace step whose delete was sent until the
// cloud reports the machine deleted, then confirms the delete. A machine the
// cloud has not reported deleted by the step's deadline fails the step with
// what was last read; the record stays open for the reconcile pass.
func (c *Controller) awaitDeletedTarget(ctx context.Context, inc *types.Incident) error {
	if _, bounded := ctx.Deadline(); !bounded {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultRecycleWaitTimeout)
		defer cancel()
	}
	rec := inc.RemoveFirst
	for {
		state, err := c.observeDeleteTarget(ctx, rec)
		if err == nil && state == removefirst.Deleted {
			// The provider left any replacement tag for this step. As on
			// restart, saving an operator handover can itself succeed.
			if err := c.settleDeletedTarget(ctx, inc); err != nil {
				return err
			}
			if inc.RemoveFirst.Outcome != types.RemoveFirstDeleteConfirmed {
				return cloud.ErrNeedsOperator
			}
			return nil
		}
		if err == nil && state == removefirst.ListedDeallocate {
			return errors.New(strings.TrimSuffix(aksStillListed, "."))
		}
		if !c.pause(ctx) {
			if errors.Is(ctx.Err(), context.Canceled) {
				return fmt.Errorf("platform.replace_node: waiting for the cloud to report machine %s deleted: %w", rec.MachineName, ctx.Err())
			}
			reason := "KubeNeuron sent the delete, and could not read whether the machine was deleted before the step timed out"
			switch {
			case err != nil:
			case state == removefirst.SameMachine || state == removefirst.Listed:
				reason = "KubeNeuron sent the delete, and the cloud still listed the machine when the step timed out"
			case state == removefirst.Deleting:
				reason = "KubeNeuron sent the delete, and the cloud was still deleting the machine when the step timed out"
			case state == removefirst.IdentityChanged:
				reason = "KubeNeuron sent the delete, and when the step timed out the cloud listed a machine by that name that KubeNeuron could not confirm as the original one"
			}
			return fmt.Errorf("platform.replace_node: machine %s in pool %s: %w", rec.MachineName, rec.Pool,
				&mutation.Failure{Reason: reason, Cause: errors.Join(ctx.Err(), err), DeadlineReported: true})
		}
	}
}

func (c *Controller) settleRefusedDelete(ctx context.Context, inc *types.Incident, cause error) error {
	var grow *removefirst.RefusedAfterGrow
	if errors.As(cause, &grow) {
		return c.holdRefusedGrowth(ctx, inc, grow.GrownSize, grow.CurrentSize)
	}
	state, err := c.observeDeleteTarget(ctx, inc.RemoveFirst)
	if err != nil || (state != removefirst.SameMachine && state != removefirst.Listed) {
		return nil
	}
	rec := inc.RemoveFirst
	reason := fmt.Sprintf("The cloud provider refused to remove machine %s from pool %s. The machine is still in the pool.", rec.MachineName, rec.Pool)
	return c.endRemoveFirst(ctx, inc, types.RemoveFirstNotStarted, reason)
}

func (c *Controller) sweepTargetedDelete(ctx context.Context, inc *types.Incident) error {
	ctx = c.prepareRemoveFirstHandover(ctx, inc)
	rec := inc.RemoveFirst
	if rec.Phase == types.RemoveFirstGrowthHeld && rec.State[stateHeldDeletion] == "true" {
		return c.settleDeletedTarget(ctx, inc)
	}
	state, err := c.observeDeleteTarget(ctx, rec)
	listed := err == nil && (state == removefirst.SameMachine || state == removefirst.Listed)
	key := "remove-first/" + inc.ID + "/" + rec.Operation
	if rec.Phase == types.RemoveFirstGrowthHeld {
		c.untouched.Delete(key)
		if err == nil && state == removefirst.Deleted {
			if err := c.confirmHeldDeletion(ctx, inc); err != nil {
				return err
			}
			return c.settleDeletedTarget(ctx, inc)
		}
		// The size alone cannot show which machine left the pool.
		if !listed {
			return c.waitForGrowthEvidence(ctx, inc, false, err)
		}
		return c.checkRefusedPool(ctx, inc)
	}
	read, _ := c.untouched.Load(key)
	seen, _ := read.(untouchedDelete)
	if !listed {
		seen.since = time.Time{}
	} else if seen.since.IsZero() {
		seen.since = time.Now()
	}
	c.untouched.Store(key, seen)
	defer func() {
		if !inc.RemoveFirst.Open() {
			c.untouched.Delete(key)
		}
	}()
	if err == nil && state == removefirst.Deleted {
		return c.settleDeletedTarget(ctx, inc)
	}

	var reason string
	switch {
	case err == nil && state == removefirst.ListedDeallocate:
		reason = aksStillListed
	case err == nil && state == removefirst.IdentityChanged && rec.Provider == "azure":
		reason = fmt.Sprintf("The removal of machine %s from pool %s was started, but its outcome was not recorded. A machine with this name is listed now, and KubeNeuron cannot confirm that it is the original one, so the removal was not repeated.", rec.MachineName, rec.Pool)
	case rec.Provider == "azure" && time.Since(rec.PlannedAt) > removeFirstDeadline:
		reason = aksUnconfirmed
	case time.Since(rec.PlannedAt) > removeFirstDeadline:
		c.logRemoveFirstHandover(ctx, inc, err)
		reason = fmt.Sprintf("The removal of machine %s from pool %s was started more than an hour ago, and KubeNeuron could not confirm that it completed.", rec.MachineName, rec.Pool)
	case listed:
		var owner string
		ownerErr := c.store.WithTx(ctx, func(tx store.Tx) error {
			var err error
			owner, err = tx.NodeRemediationOwner(ctx, rec.DeleteTarget.Node, rec.DeleteTarget.NodeUID)
			return err
		})
		if ownerErr != nil {
			return ownerErr
		}
		if owner == inc.ID {
			if time.Since(seen.since) < untouchedBeforeRepeat<<seen.repeats {
				// A delete the cloud has accepted may not show at once.
				return nil
			}
			tried, err := c.retryTargetedDelete(ctx, inc, state)
			if tried {
				c.untouched.Store(key, untouchedDelete{repeats: seen.repeats + 1})
			}
			return err
		}
		reason = fmt.Sprintf("The removal of machine %s from pool %s was started, but its outcome was not recorded. This incident is no longer the one handling the original node, so the removal was not repeated.", rec.MachineName, rec.Pool)
	default:
		return err
	}
	return c.parkRemoveFirst(ctx, inc, reason)
}

// Re-evaluate a repeat as a new mutation. An earlier approval alone cannot
// authorize another delete following a controller restart. The repeat is
// recorded just before it is sent. It reports whether the delete went out.
func (c *Controller) retryTargetedDelete(ctx context.Context, inc *types.Incident, state removefirst.Observation) (bool, error) {
	rec := inc.RemoveFirst
	c.runtimeMu.RLock()
	defer c.runtimeMu.RUnlock()
	if rec.DeleteActionID != actionID(inc) || rec.Phase != cloud.RemoveFirstDeleting {
		return false, nil
	}
	hold, err := c.repeatHold(ctx, inc, types.StateExecuting, types.StateEvaluating)
	if err != nil || hold.kind != "" {
		if err == nil {
			c.logHeld(inc, "delete", hold)
		}
		return false, err
	}
	target, ok := c.platform.(interface {
		RetryPinnedDelete(context.Context, cloud.NodeIdentity, string, string, removefirst.Grow, removefirst.Observation, func() error) error
	})
	if !ok {
		return false, nil
	}
	next := rec.Clone()
	g, ready, err := c.retryGrowth(ctx, next, state)
	if errors.Is(err, removefirst.ErrTargetChanged) {
		return false, c.parkRemoveFirst(ctx, inc, aksTargetChanged)
	}
	if err != nil || !ready {
		return false, err
	}
	callCtx, cancel := repeatTimeout(ctx)
	defer cancel()
	// Only a delete that goes out is recorded: a provider with no way to
	// repeat it sends nothing. A repeat that could not be recorded is tried
	// again on a later turn.
	sent := false
	err = target.RetryPinnedDelete(callCtx, *rec.DeleteTarget, rec.Pool, rec.MachineName, g, state, func() error {
		if why := hold.pool.confirmRepeat(callCtx, c, inc); why != "" {
			c.logHeld(inc, "delete", repeatHold{kind: holdOther, why: why})
			return errRepeatHeld
		}
		recordErr := hold.pool.recordDeleteRepeat(callCtx, c, inc, func() error {
			return c.saveRemoveFirst(callCtx, inc, next, deleteRepeatAction,
				fmt.Sprintf("the cloud still listed machine %s; sending its delete again", rec.MachineName))
		})
		sent = recordErr == nil
		return recordErr
	})
	if errors.Is(err, errRepeatHeld) {
		return false, nil
	}
	if errors.Is(err, removefirst.ErrTargetChanged) {
		return sent, c.parkRemoveFirst(ctx, inc, aksTargetChanged)
	}
	if sent && errors.Is(err, removefirst.ErrRefused) && g.Target > 1 {
		var current int32
		if obs, readErr := c.observeGrow(ctx, g); readErr == nil && obs.State == removefirst.GrowApplied {
			current = obs.Size
		}
		return true, c.holdRefusedGrowth(ctx, inc, g.Target, current)
	}
	return sent, err
}

func restoreHandover(err error, pool, planned, id string) handover {
	h := handover{
		What:    fmt.Sprintf("KubeNeuron could not safely restore the size of pool %s.", pool),
		Check:   fmt.Sprintf("Check the original machine and the size of the pool; if it is one node short, set it back to %s. Then run", planned),
		Command: settlementCommand(id),
	}
	switch {
	case errors.Is(err, removefirst.ErrAutoscaled):
		h.What = fmt.Sprintf("KubeNeuron did not set the size of pool %s back because the pool is now autoscaled.", pool)
		h.Check = "Check the size of the pool; the autoscaler may already have replaced the node. Then run"
	case errors.Is(err, removefirst.ErrUnequalZones):
		h.What = fmt.Sprintf("KubeNeuron did not set the size of pool %s back because its zones now have different sizes, so it cannot tell which zone is one node short.", pool)
	case errors.Is(err, removefirst.ErrChangedBeforeDelete):
		h.What = fmt.Sprintf("Pool %s changed while the machine that KubeNeuron was replacing was still in it. KubeNeuron sends no further request to delete that machine and does not change the size of the pool.", pool)
	case errors.Is(err, removefirst.ErrChangedZones):
		h.What = fmt.Sprintf("KubeNeuron did not set the size of pool %s back because the zones of the pool changed after the replacement started.", pool)
	}
	return h
}

const aksTargetChanged = "KubeNeuron could not verify the machines and tags in the AKS pool against this replacement. It did not send this removal request. The pool may have an extra node that can be billed."
