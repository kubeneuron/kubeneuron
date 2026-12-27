// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// Some clouds keep a pool size of their own, which growing the pool for a
// successor raises and deleting the old machine does not lower. Once such an
// operation has ended, its record carries a PoolSizeRecord until the cloud
// has the size the pool is left at on record, or a person was told that it
// does not. The operation's outcome never depends on it.

const (
	// poolSizeDeadline is how long after the operation's end a pool that
	// cannot be read, or keeps changing, is waited for.
	poolSizeDeadline = time.Hour
	// poolSizeShows is how long a write may take to show. It is not sent
	// again: whether the cloud took it is then for a person to look at.
	poolSizeShows = time.Minute
	// poolSizeRetry is the time between a write that the cloud refused and
	// the next one, and poolSizeRefusals how many it may refuse.
	poolSizeRetry    = time.Minute
	poolSizeRefusals = 3
)

const (
	poolSizeIntentAction  = "successor-size-intent"
	poolSizeSetAction     = "successor-size-set"
	poolSizeNotSentAction = "successor-size-not-sent"
	poolSizeNotSetAction  = "successor-size-not-recorded"
)

// poolSizeAutoscaledResult is the audit's word for a pool whose size nobody
// needs to record.
const poolSizeAutoscaledResult = "size not recorded: the pool is under the cluster autoscaler, which owns its size"

// poolSizeStepTime is the least time a step needs left to move its own
// follow-up on.
const poolSizeStepTime = 30 * time.Second

// errPoolSizeOpen is a pool whose recorded size is still to be checked or
// written after an add-first replacement: a write that crossed another change of the pool's
// size would undo it, and a remove-first plan would take the pool for a short
// one.
var errPoolSizeOpen = errors.New("the size GKE has on record for the node pool is not settled yet after another replacement")

// poolSizeRecorder is the platform's recorder, or nil when its cloud keeps no
// pool size of its own.
func (c *Controller) poolSizeRecorder() platform.PoolSizeRecorder {
	if plat, ok := c.platform.(platform.PoolSizeRecorder); ok && plat.RecordsPoolSize() {
		return plat
	}
	return nil
}

// poolSizeAfter is the follow-up an operation that ends with outcome leaves,
// or nil: only one that asked the cloud for a successor changed the recorded
// size, and one handed to an operator leaves the pool's size to them.
func (c *Controller) poolSizeAfter(rec *types.SuccessorRecord, outcome string) *types.PoolSizeRecord {
	if outcome == types.SuccessorHandedOver || rec.Phase == "" || rec.UnrequestedPlan() || c.poolSizeRecorder() == nil {
		return nil
	}
	return &types.PoolSizeRecord{State: types.PoolSizePending}
}

type incidentLister interface {
	ListIncidents(ctx context.Context, f store.IncidentFilter) ([]*types.Incident, error)
}

// openPoolSize is an incident whose follow-up on the pool is open, or nil.
func openPoolSize(ctx context.Context, st incidentLister, provider, pool string) (*types.Incident, error) {
	if pool == "" {
		return nil, nil
	}
	waiting, err := st.ListIncidents(ctx, store.IncidentFilter{SuccessorNotice: true, PlanPool: &store.PlanPool{Provider: provider, Name: pool}})
	if err != nil {
		return nil, err
	}
	for _, other := range waiting {
		if other.Successor.PoolSize.Open() && other.Successor.Pool == pool && providerOf(other) == provider {
			return other, nil
		}
	}
	return nil, nil
}

// poolSizeWaits says that pool waits for the follow-up of other.
func poolSizeWaits(pool string, other *types.Incident) string {
	return fmt.Sprintf("node pool %s waits for the check of the size GKE has on record after the replacement of incident %s", pool, other.ID)
}

// refusePoolSizeOpen is errPoolSizeOpen while a follow-up on the pool is
// open, read in tx.
func refusePoolSizeOpen(ctx context.Context, tx store.Tx, inc *types.Incident, pool string) error {
	other, err := openPoolSize(ctx, tx, providerOf(inc), pool)
	if err != nil || other == nil {
		return err
	}
	return poolWait(errPoolSizeOpen, poolSizeWaits(pool, other))
}

// awaitPoolSize waits while the recorded size of the pool of inc's node is
// open. The reconcile pass writes it for other incidents, but not for one
// whose step is running, so a follow-up of inc's own is moved on here. A pool
// that cannot be told is not waited for: its plan is refused instead.
func (c *Controller) awaitPoolSize(ctx context.Context, inc *types.Incident) error {
	if c.poolSizeRecorder() == nil {
		return nil
	}
	pool, _ := c.nodePool(ctx, inc, nil)
	var held *types.Incident
	for {
		c.advanceOwnPoolSize(ctx, inc)
		other, err := openPoolSize(ctx, c.store, providerOf(inc), pool)
		if err == nil {
			if other == nil {
				return nil
			}
			held = other
		}
		if !c.pause(ctx) {
			// The last read may have failed only because the step ended.
			if held == nil {
				return err
			}
			return poolWait(errPoolSizeOpen, poolSizeWaits(pool, held))
		}
	}
}

// advanceOwnPoolSize moves inc's own follow-up on from inside its step.
func (c *Controller) advanceOwnPoolSize(ctx context.Context, inc *types.Incident) {
	if inc.Successor == nil || !inc.Successor.PoolSize.Open() {
		return
	}
	if end, ok := ctx.Deadline(); ok && time.Until(end) < poolSizeStepTime {
		// A read the step has no time for tells nothing of the pool. The
		// reconcile pass goes on once the step has ended.
		return
	}
	if err := c.advancePoolSize(ctx, inc); err != nil {
		c.logPoolSize(ctx, inc, err)
	}
}

// poolSizeCall bounds one call to the cloud to a third of the time ctx has
// left: after the read and the write, each at its bound, what they tell, or
// that nothing was sent, can still be saved.
func poolSizeCall(ctx context.Context) (context.Context, context.CancelFunc) {
	left := successorSweepTimeout
	if end, ok := ctx.Deadline(); ok {
		left = time.Until(end)
	}
	return context.WithTimeout(ctx, left/3)
}

func (c *Controller) logPoolSize(ctx context.Context, inc *types.Incident, err error) {
	c.log.Warn("recording the size of a node pool after a replacement failed; retrying",
		"incident", inc.ID, "operation", inc.Successor.Operation, "step", c.stepForLog(ctx, inc, "platform.replace_node"), "err", stepLogError(err))
}

// sweepPoolSizes moves every open follow-up on. Like sweepSuccessors it runs
// while automation is paused: it finishes an operation that was approved, and
// adds or removes no machine. An incident whose step is running is left to a
// later pass, since a write under the step would make its result a conflict.
func (c *Controller) sweepPoolSizes(ctx context.Context) {
	if c.poolSizeRecorder() == nil {
		// Nothing can be read or written: the records stay open, and a
		// controller that can go on finds them.
		return
	}
	waiting, err := c.store.ListIncidents(ctx, store.IncidentFilter{SuccessorNotice: true})
	if err != nil {
		c.log.Error("listing pool sizes to record failed", "err", stepLogError(err))
		return
	}
	for _, inc := range waiting {
		if !inc.Successor.PoolSize.Open() || c.isInFlight(inc.ID) {
			continue
		}
		func() {
			ctx, cancel := context.WithTimeout(ctx, successorSweepTimeout)
			defer cancel()
			if err := c.advancePoolSize(ctx, inc); err != nil {
				c.logPoolSize(ctx, inc, err)
			}
		}()
	}
}

// poolSizeBusy reports whether another replacement is changing the size of
// the pool of inc's ended operation: an add-first one that asked for its
// successor, or a remove-first one that is planned.
func poolSizeBusy(ctx context.Context, st incidentLister, inc *types.Incident) (bool, error) {
	pool, provider := inc.Successor.Pool, providerOf(inc)
	scope := &store.PlanPool{Provider: provider, Name: pool}
	adding, err := st.ListIncidents(ctx, store.IncidentFilter{OpenSuccessor: true, PlanPool: scope})
	if err != nil {
		return false, err
	}
	for _, other := range adding {
		if s := other.Successor; s.Pool == pool && s.Phase != "" && !s.UnrequestedPlan() && providerOf(other) == provider {
			return true, nil
		}
	}
	removing, err := st.ListIncidents(ctx, store.IncidentFilter{OpenRemoveFirst: true, PlanPool: scope})
	if err != nil {
		return false, err
	}
	for _, other := range removing {
		if other.RemoveFirst.Pool == pool && providerOf(other) == provider {
			return true, nil
		}
	}
	return false, nil
}

// anotherPoolSizeOpen reports whether a follow-up of another incident on the
// same pool is open: its write may settle this one too.
func (c *Controller) anotherPoolSizeOpen(ctx context.Context, inc *types.Incident) (bool, error) {
	scope := &store.PlanPool{Provider: providerOf(inc), Name: inc.Successor.Pool}
	waiting, err := c.store.ListIncidents(ctx, store.IncidentFilter{SuccessorNotice: true, PlanPool: scope})
	if err != nil {
		return false, err
	}
	for _, other := range waiting {
		if other.ID != inc.ID && other.Successor.PoolSize.Open() && other.Successor.Pool == inc.Successor.Pool && providerOf(other) == providerOf(inc) {
			return true, nil
		}
	}
	return false, nil
}

// advancePoolSize takes one step of the follow-up of inc's ended operation.
// Each write is on the record before it is sent, and only a later read of the
// cloud ends the follow-up, so a restart anywhere in between goes on from the
// record.
func (c *Controller) advancePoolSize(ctx context.Context, inc *types.Incident) error {
	rec := inc.Successor
	plat := c.poolSizeRecorder()
	if plat == nil {
		return errors.New("the platform cannot record the size of a node pool")
	}
	if busy, err := poolSizeBusy(ctx, c.store, inc); err != nil || busy {
		return err
	}
	callCtx, cancel := poolSizeCall(ctx)
	size, err := plat.ObserveRecordedSize(callCtx, rec.Successor)
	cancel()
	if err == nil && size.State == addfirst.SizeStale && rec.PoolSize.Sends == 0 {
		return c.sendPoolSize(ctx, inc, plat, size)
	}
	return c.settlePoolSize(ctx, inc, size, err)
}

// poolSizeOverdue is that the follow-up was waited for long enough.
func poolSizeOverdue(rec *types.SuccessorRecord) bool {
	return rec.EndedAt != nil && time.Since(*rec.EndedAt) > poolSizeDeadline
}

// settlePoolSize ends the follow-up as a read of the pool (size and err)
// that calls for no write tells, or leaves it open for a later one.
func (c *Controller) settlePoolSize(ctx context.Context, inc *types.Incident, size addfirst.RecordedSize, err error) error {
	rec := inc.Successor
	overdue := poolSizeOverdue(rec)
	sent := ""
	if rec.PoolSize.Sends > 0 {
		sent = "KubeNeuron sent GKE " + rec.PoolSize.Size + ", and "
	}
	if err != nil {
		if !overdue {
			return err
		}
		// The notice sends its reader to the log for the cloud's text.
		c.log.Warn("reading the size of a node pool after a replacement failed", "incident", inc.ID, "operation", rec.Operation,
			"step", c.stepForLog(ctx, inc, "platform.replace_node"), "err", stepLogError(err))
		return c.poolSizeNotSet(ctx, inc, size, sent+"the pool could not be read, more than an hour after the replacement ended"+cloudLogHint, true)
	}
	switch size.State {
	case addfirst.SizeRecorded, addfirst.SizeSmaller:
		switch asked := rec.PoolSize.Size; {
		case sent == "":
			return c.endPoolSize(ctx, inc, types.PoolSizeRecord{State: types.PoolSizeUnchanged, Size: size.Recorded}, "", "", "", nil)
		case size.Now != "" && size.Now != asked:
			return c.poolSizeChanged(ctx, inc, size, sent+"the pool is set to "+size.Now+" now", "size")
		case size.Recorded != "" && size.Recorded != asked:
			return c.poolSizeChanged(ctx, inc, size, sent+"GKE has "+size.Recorded+" on record now", "size")
		case size.Now == "" || size.Recorded == "":
			return c.poolSizeNotSet(ctx, inc, size, sent+"GKE does not show the size now", true)
		}
		return c.endPoolSize(ctx, inc, types.PoolSizeRecord{State: types.PoolSizeSet, Size: size.Recorded}, "", poolSizeSetAction,
			fmt.Sprintf("operation %s: GKE has the size of node pool %s on record: %s", rec.Operation, rec.Pool, size.Recorded), nil)
	case addfirst.SizeGone:
		// There is no size to record and nothing for a person to do.
		if sent == "" {
			return c.endPoolSize(ctx, inc, types.PoolSizeRecord{State: types.PoolSizeUnchanged}, "", "", "", nil)
		}
		none, why := "", sent+"the pool no longer exists"
		return c.endPoolSize(ctx, inc, types.PoolSizeRecord{State: types.PoolSizeNotSet, Reason: why}, "", poolSizeNotSetAction,
			fmt.Sprintf("operation %s: the size of node pool %s is not on record with GKE: %s", rec.Operation, rec.Pool, why), &none)
	case addfirst.SizeAutoscaled:
		if sent != "" {
			return c.poolSizeChanged(ctx, inc, size, sent+"GKE shows the pool under the cluster autoscaler now", "settings")
		}
		none := ""
		return c.endPoolSize(ctx, inc, types.PoolSizeRecord{State: types.PoolSizeAutoscaled}, "", poolSizeNotSetAction,
			fmt.Sprintf("operation %s: %s", rec.Operation, poolSizeAutoscaledResult), &none)
	case addfirst.SizeUnclear:
		if other, err := c.anotherPoolSizeOpen(ctx, inc); err != nil || other && !overdue {
			return err
		}
		return c.poolSizeNotSet(ctx, inc, size, sent+size.Why, false)
	case addfirst.SizeStale:
		// Only after a write: it has no effect that shows.
		if at := rec.PoolSize.SentAt; !overdue && at != nil && time.Since(*at) < poolSizeShows {
			return nil
		}
		shows := "GKE has " + size.Recorded + " on record"
		if size.Recorded == "" {
			shows = "GKE does not show the size on record"
		}
		return c.poolSizeNotSet(ctx, inc, size, sent+shows, size.Recorded == "")
	}
	if !overdue {
		return nil
	}
	return c.poolSizeNotSet(ctx, inc, size, sent+"the pool was still changing more than an hour after the replacement ended", true)
}

// sendPoolSize records a write and sends it. Only a write that the cloud
// refused is followed by another one.
func (c *Controller) sendPoolSize(ctx context.Context, inc *types.Incident, plat platform.PoolSizeRecorder, size addfirst.RecordedSize) error {
	rec := inc.Successor
	before := *rec.PoolSize.Clone()
	next := *rec.PoolSize.Clone()
	if poolSizeRefusedForGood(rec) {
		return c.poolSizeRefused(ctx, inc, size)
	}
	if next.SentAt != nil && time.Since(*next.SentAt) < poolSizeRetry {
		return nil
	}
	now := time.Now().UTC()
	next.State, next.Size, next.SentAt = types.PoolSizeSending, size.Size, &now
	next.Sends++
	action := ""
	if next.Refusals == 0 {
		action = poolSizeIntentAction
	}
	if err := func() error {
		// The replacements of this controller that change the size of a pool
		// check for this record under the same lock.
		c.removeFirstPools.Lock()
		defer c.removeFirstPools.Unlock()
		return c.savePoolSize(ctx, inc, next, "", action,
			fmt.Sprintf("operation %s: recording the size of node pool %s with GKE: %s", rec.Operation, rec.Pool, size.Size), nil,
			func(tx store.Tx) error {
				busy, err := poolSizeBusy(ctx, tx, inc)
				if err == nil && busy {
					err = errPoolSizeBusy
				}
				return err
			})
	}(); err != nil {
		if errors.Is(err, errPoolSizeBusy) {
			return nil
		}
		return err
	}
	callCtx, cancel := poolSizeCall(ctx)
	read, err := plat.SetRecordedSize(callCtx, inc.Successor.Successor)
	cancel()
	if errors.Is(err, addfirst.ErrSizeRefused) {
		// The answer is that nothing was written, so nothing counts as sent.
		// Logged before it is saved: the notice sends its reader there.
		c.log.Warn("the cloud refused to record the size of a node pool", "incident", inc.ID, "operation", rec.Operation, "step", c.stepForLog(ctx, inc, "platform.replace_node"), "err", stepLogError(err))
		before.Refusals, before.SentAt = before.Refusals+1, &now
		if err := c.savePoolSize(ctx, inc, before, "", "", "", nil, nil); err != nil || !poolSizeRefusedForGood(inc.Successor) {
			return err
		}
		return c.poolSizeRefused(ctx, inc, size)
	}
	if read.State == addfirst.SizeStale {
		return err
	}
	// The pool changed since the first read, or could not be read again:
	// nothing was sent, so nothing counts as sent. This read settles the
	// follow-up as the first one would have: past the deadline one of them
	// has to.
	if serr := c.savePoolSize(ctx, inc, before, "", poolSizeNotSentAction,
		fmt.Sprintf("operation %s: the size of node pool %s was not sent to GKE: the pool changed or could not be read right before", rec.Operation, rec.Pool), nil, nil); serr != nil {
		return errors.Join(err, serr)
	}
	return c.settlePoolSize(ctx, inc, read, err)
}

// poolSizeRefusedForGood is that no further write follows the refused ones.
func poolSizeRefusedForGood(rec *types.SuccessorRecord) bool {
	n := rec.PoolSize.Refusals
	return n >= poolSizeRefusals || n > 0 && poolSizeOverdue(rec)
}

// poolSizeRefused ends a follow-up whose writes the cloud refused.
func (c *Controller) poolSizeRefused(ctx context.Context, inc *types.Incident, size addfirst.RecordedSize) error {
	why := "GKE refused it"
	if n := inc.Successor.PoolSize.Refusals; n > 1 {
		why = fmt.Sprintf("GKE refused it %d times", n)
	}
	return c.poolSizeNotSet(ctx, inc, size, why+cloudLogHint, false)
}

// errPoolSizeBusy is another replacement that began between the read of the
// pool and the record of the write.
var errPoolSizeBusy = errors.New("another replacement is changing the size of the node pool")

// poolSizeNotSet ends the follow-up for a person: the outcome of the
// replacement stays, and a notice says that the size is not on record, what
// that stops and the command. unread is that the size the pool has now is not
// known, so the command holds only for the size it names.
func (c *Controller) poolSizeNotSet(ctx context.Context, inc *types.Incident, size addfirst.RecordedSize, why string, unread bool) error {
	rec, none := inc.Successor, ""
	// A write that was sent and does not show may still have arrived.
	unconfirmed := rec.PoolSize.Sends > 0 && (unread || size.State == addfirst.SizeStale)
	return c.endPoolSize(ctx, inc, types.PoolSizeRecord{State: types.PoolSizeNotSet, Size: size.Size, Reason: why, Unconfirmed: unconfirmed},
		poolSizeNotice(inc, size, why, unread, unconfirmed), poolSizeNotSetAction,
		fmt.Sprintf("operation %s: the size of node pool %s %s: %s", rec.Operation, rec.Pool, poolSizeMissing(unconfirmed), why), &none)
}

// poolSizeMissing says what is wrong with the record of the pool's size.
func poolSizeMissing(unconfirmed bool) string {
	if unconfirmed {
		return "could not be confirmed with GKE"
	}
	return "was not recorded with GKE"
}

// poolSizeChanged ends the follow-up of a pool that is not as it was written:
// something else may have changed it at about the same time, and either change
// may have undone the other. what says what was sent and what the pool is now,
// check what of the pool a person has to look at.
func (c *Controller) poolSizeChanged(ctx context.Context, inc *types.Incident, size addfirst.RecordedSize, what, check string) error {
	rec, none := inc.Successor, ""
	return c.endPoolSize(ctx, inc, types.PoolSizeRecord{State: types.PoolSizeNotSet, Size: size.Size, Reason: what},
		fmt.Sprintf("Incident %s: "+poolSizeDone(rec)+". To record the pool's size, %s; something else may have changed the pool at about the same time. Check that pool %s has the %s you want.",
			inc.ID, rec.Pool, what, rec.Pool, check), poolSizeNotSetAction,
		fmt.Sprintf("operation %s: the size of node pool %s changed: %s", rec.Operation, rec.Pool, what), &none)
}

// poolSizeDone says how rec's operation ended; %s is the pool.
func poolSizeDone(rec *types.SuccessorRecord) string {
	if rec.Outcome == types.SuccessorReplaced {
		return "the node in node pool %s was replaced"
	}
	return "the replacement in node pool %s was withdrawn"
}

func poolSizeNotice(inc *types.Incident, size addfirst.RecordedSize, why string, unread, unconfirmed bool) string {
	rec := inc.Successor
	text := fmt.Sprintf("Incident %s: "+poolSizeDone(rec)+", but the pool's size %s: %s.", inc.ID, rec.Pool, poolSizeMissing(unconfirmed), strings.TrimSuffix(why, ".")) +
		" Until GKE has it on record, KubeNeuron may refuse to replace a node of this pool by removing it first."
	switch {
	case size.Command == "":
		return text + fmt.Sprintf(" Check the size of pool %s.", rec.Pool)
	case unread && size.Size != "":
		return text + fmt.Sprintf(" Check the size of pool %s: if it has %s, run %s.", rec.Pool, size.Size, size.Command)
	}
	return text + " Run " + size.Command + "."
}

func (c *Controller) endPoolSize(ctx context.Context, inc *types.Incident, end types.PoolSizeRecord, notice, action, result string, detail *string) error {
	now := time.Now().UTC()
	last := inc.Successor.PoolSize
	end.Sends, end.Refusals, end.SentAt, end.EndedAt = last.Sends, last.Refusals, last.SentAt, &now
	return c.savePoolSize(ctx, inc, end, notice, action, result, detail, nil)
}

// savePoolSize persists next, with notice unless it is "" and one audit row
// unless action is "", and keeps inc in step with what was written. check,
// when not nil, may refuse it in the same transaction.
func (c *Controller) savePoolSize(ctx context.Context, inc *types.Incident, next types.PoolSizeRecord, notice, action, result string, detail *string, check func(store.Tx) error) error {
	operation, sends, refusals := inc.Successor.Operation, inc.Successor.PoolSize.Sends, inc.Successor.PoolSize.Refusals
	now := time.Now().UTC()
	var saved *types.Incident
	var dropped []string
	err := c.store.WithTx(ctx, func(tx store.Tx) error {
		fresh, err := tx.GetIncident(ctx, inc.ID)
		if err != nil {
			return err
		}
		if s := fresh.Successor; s == nil || s.Operation != operation || !s.PoolSize.Open() || s.PoolSize.Sends != sends || s.PoolSize.Refusals != refusals {
			return store.ErrConflict
		}
		if check != nil {
			if err := check(tx); err != nil {
				return err
			}
		}
		fresh.Successor.PoolSize = next.Clone()
		dropped = nil
		if next.State == types.PoolSizeSet {
			// Earlier notices that this size was not recorded are not true any
			// more, whatever the incident does next.
			dropped = dropEarlierNotices(fresh.Successor)
		}
		if notice != "" {
			fresh.Successor.Notice, fresh.Successor.NoticeState, fresh.Successor.NoticeAt = notice, types.SuccessorNoticePending, nil
		}
		fresh.UpdatedAt = now
		if err := tx.UpdateIncident(ctx, fresh); err != nil {
			return err
		}
		saved = fresh
		for _, earlier := range dropped {
			if err := tx.AppendAudit(ctx, noticeEntry(fresh, now, earlier, successorNoticeDroppedAction, "the pool's size was recorded since")); err != nil {
				return err
			}
		}
		if action == "" {
			return nil
		}
		params := map[string]string{"operation": operation, "pool": fresh.Successor.Pool, "size": next.State}
		if detail != nil {
			params[types.AuditDetailParam] = *detail
		}
		return tx.AppendAudit(ctx, &types.AuditEntry{
			IncidentID: inc.ID, Time: now, FromState: fresh.State, ToState: fresh.State,
			Actor: "system", Action: action, Result: result, DryRun: fresh.DryRun, Params: params,
		})
	})
	if err != nil {
		return err
	}
	for _, earlier := range dropped {
		c.successorNotices.forget(inc.ID, earlier)
	}
	inc.Successor, inc.Version, inc.UpdatedAt = saved.Successor.Clone(), saved.Version, saved.UpdatedAt
	return nil
}

// Only the early policy check uses the pass list. Admission, repeats and
// the executing step ask about the node again. A missing node tells us
// nothing about its pool, unlike a listed node without a pool label.
func (c *Controller) nodePool(ctx context.Context, inc *types.Incident, pass *passReads) (string, error) {
	observer, ok := c.platform.(platform.CloudNodeObserver)
	if !ok || inc.CloudIdentity == nil {
		return "", nil
	}
	node := inc.CloudIdentity.Node
	if all, ok := c.platform.(nodesWithLabels); pass != nil && ok {
		pass.readNodeList(ctx, all)
		if pass.poolsErr != nil {
			return "", pass.poolsErr
		}
		pool, found := pass.pools[node]
		if !found {
			return "", platform.ErrNodeNotFound
		}
		return pool, nil
	}
	ref, err := answerInTime(ctx, func(ctx context.Context) (cloud.NodeRef, error) {
		return observer.CloudNode(ctx, node)
	})
	if err != nil {
		return "", err
	}
	return poolFromLabels(ref.Labels), nil
}

func poolFromLabels(labels map[string]string) string {
	for _, l := range poolLabels {
		if pool := labels[l.label]; pool != "" {
			return pool
		}
	}
	return ""
}
