// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/auditrows"
	"github.com/kubeneuron/kubeneuron/internal/checkpoint"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// stepRecoverAction and stepRecoverResult are the audit action and the text of a
// step sent back after a controller restart.
const (
	stepRecoverAction = auditrows.RestartAction
	stepRecoverResult = auditrows.RestartResult
)

// auditRow returns the part of e that tells what kind of row it is.
func auditRow(e *types.AuditEntry) auditrows.Row {
	return auditrows.Row{From: string(e.FromState), To: string(e.ToState), Actor: e.Actor, Action: e.Action, Result: e.Result, Params: e.Params}
}

// errStepStartUnread holds a step whose start could not be read from the audit
// trail before it asked a workload to checkpoint.
var errStepStartUnread = errors.New("the audit trail could not be read, and this step reads it before it asks a workload to checkpoint; nothing was asked or disrupted in this pass, and the step is tried again")

// A step that is about to ask workloads repeats a failed read of the audit trail
// for checkpointTrailRetry and is held after that: the hold shows the reason,
// and the step has a whole window again once a pass can read the trail. The
// first attempt takes no longer than checkpointTrailRead, so that one lost
// answer does not cost the whole time. After an attempt that took that long the
// next one may take all the time that is left: the store may only be slow.
const (
	checkpointTrailRetry = time.Minute
	checkpointTrailRead  = 10 * time.Second
)

// stepStartParams are the parameters of the audit row that starts a step: the
// step's own and its action ID. The ID stays the same when the step is held or
// the controller restarts, and changes with the step or the attempt, so the
// first row with it is when the step began.
func stepStartParams(inc *types.Incident, step *playbook.Step) map[string]string {
	params := make(map[string]string, len(step.Params)+1)
	for k, v := range step.Params {
		params[k] = v
	}
	params["action_id"] = actionID(inc)
	return params
}

// stepTrail reads the audit trail for a step that is about to ask workloads to
// checkpoint. A read that fails is repeated for checkpointTrailRetry, or until
// ctx ends if that is sooner, and waited says that it was.
func (c *Controller) stepTrail(ctx context.Context, inc *types.Incident) (trail []*types.AuditEntry, waited bool, err error) {
	if trail, ok := ctx.Value(stepTrailKey{}).([]*types.AuditEntry); ok {
		return trail, false, nil
	}
	now := c.checkpointNowFunc()
	until := now().Add(checkpointTrailRetry)
	limit := checkpointTrailRead
	for {
		began := now()
		readCtx, cancel := context.WithTimeout(ctx, limit)
		trail, err := c.store.AuditTrail(readCtx, inc.ID)
		cancel()
		if err == nil {
			return trail, waited, nil
		}
		slow := now().Sub(began) >= checkpointTrailRead
		if !waited {
			c.log.Warn("checkpoint: the audit trail could not be read; trying again before any workload is asked",
				"incident", inc.ID, "err", stepLogError(err))
		}
		waited = true
		if !now().Before(until) || !checkpointSleep(ctx, c.checkpointPollInterval()) {
			return nil, waited, fmt.Errorf("%w: %w", errStepStartUnread, err)
		}
		if limit = checkpointTrailRead; slow {
			limit = max(limit, until.Sub(now()))
		}
	}
}

// lateTrail holds a step whose trail was read too late to grant a workload its
// whole wait. The next start of the step works from the trail it carries: a
// store that is always slow would hold the step for good otherwise.
type lateTrail struct {
	trail       []*types.AuditEntry
	left, whole time.Duration
}

func (e lateTrail) Error() string {
	return fmt.Sprintf("%v: %v of the %v to wait in are left", errStepStartUnread, e.left, e.whole)
}

func (e lateTrail) Unwrap() error { return errStepStartUnread }

// stepTrailKey is the context key of the audit trail that the pass which starts
// a held step again has read. The step works from it, so an unsteady store does
// not hold the step a second time.
type stepTrailKey struct{}

// unreadTrail is a step held because its incident's audit trail could not be
// read (errStepStartUnread).
type unreadTrail struct {
	action string              // the action ID of the held attempt
	until  time.Time           // the step is not started before this unless the trail is read
	tried  time.Time           // when a pass last could not read the trail
	trail  []*types.AuditEntry // the trail when it was read, but too late (lateTrail)
}

// holdUnreadTrail records that the step attempt action of the incident is held
// for cause, an errStepStartUnread. began is when the step started.
func (c *Controller) holdUnreadTrail(id, action string, step *playbook.Step, began time.Time, cause error) {
	c.unreadTrailMu.Lock()
	defer c.unreadTrailMu.Unlock()
	if c.unreadTrails == nil {
		c.unreadTrails = map[string]unreadTrail{}
	}
	now := c.checkpointNowFunc()()
	maps.DeleteFunc(c.unreadTrails, func(_ string, h unreadTrail) bool { return now.Sub(h.until) > time.Hour })
	var late lateTrail
	errors.As(cause, &late)
	c.unreadTrails[id] = unreadTrail{action: action, until: began.Add(effectiveStepTimeout(step) + agentResultGrace), trail: late.trail}
}

func (c *Controller) forgetUnreadTrail(id string) {
	c.unreadTrailMu.Lock()
	defer c.unreadTrailMu.Unlock()
	delete(c.unreadTrails, id)
}

func (c *Controller) unreadTrailOf(inc *types.Incident) (unreadTrail, bool) {
	c.unreadTrailMu.Lock()
	defer c.unreadTrailMu.Unlock()
	h, ok := c.unreadTrails[inc.ID]
	return h, ok && h.action == actionID(inc)
}

// retryUnreadTrail reads the trail once for a step held because it could not be
// read. While it still cannot be, held says to leave the step where it is: each
// start of a held step writes three audit rows, so it is started without the
// trail only once in the time a step has. A trail that was read, now or too late
// for the last start, goes with the returned context to the step.
func (c *Controller) retryUnreadTrail(ctx context.Context, inc *types.Incident) (next context.Context, held bool) {
	h, ok := c.unreadTrailOf(inc)
	if ok && h.trail != nil {
		return context.WithValue(ctx, stepTrailKey{}, h.trail), false
	}
	if !ok || !c.checkpointNowFunc()().Before(h.until) {
		return ctx, false
	}
	readCtx, cancel := context.WithTimeout(ctx, checkpointTrailRead)
	defer cancel()
	trail, err := c.store.AuditTrail(readCtx, inc.ID)
	if err == nil {
		return context.WithValue(ctx, stepTrailKey{}, trail), false
	}
	c.unreadTrailMu.Lock()
	defer c.unreadTrailMu.Unlock()
	// A transition committed during the read has ended this hold.
	if _, ok := c.unreadTrails[inc.ID]; ok {
		h.tried = time.Now()
		c.unreadTrails[inc.ID] = h
	}
	return ctx, true
}

// evidenceSince is when the wait for evidence about the next step of inc began:
// with its state, or once its trail could be read, since nothing was asked
// about the step before that.
func (c *Controller) evidenceSince(inc *types.Incident) time.Time {
	if h, ok := c.unreadTrailOf(inc); ok && h.tried.After(inc.StateChangedAt) {
		return h.tried
	}
	return inc.StateChangedAt
}

// fullCheckpointGrant is the longest wait a workload this step may ask is
// granted by a window of the given length. The peers of a group are not listed
// before the candidates are asked, so for a group it is the longest wait the
// policy grants anyone.
func fullCheckpointGrant(policy checkpoint.Policy, candidates []platform.Workload, window time.Duration) time.Duration {
	var longest time.Duration
	for _, w := range candidates {
		if _, grouped := checkpoint.GroupOf(w.Checkpoint()); grouped && policy.Groups.Enabled {
			return min(policy.MaxWait, window)
		}
		longest = max(longest, policy.BoundedWait(w.Checkpoint(), window))
	}
	return longest
}

// earlierReleaseStart returns when a release up to v1.0.0-rc.2 started the step
// attempt that inc is in, and the zero time when the trail does not show that
// one did. Only then can a request that names no step be this step's. With an
// earlier start of the same action in the incident, by another step or attempt,
// such a request may be of either, so that is the zero time too. A start that a
// restart or a hold followed is a start of the same step attempt.
func earlierReleaseStart(trail []*types.AuditEntry, inc *types.Incident) time.Time {
	id := actionID(inc)
	first := firstStepStart(trail, id, inc.Attempt)
	if first == nil || namesAttempt(first, id) {
		return time.Time{}
	}
	before := trail[:slices.Index(trail, first)]
	if slices.ContainsFunc(before, func(e *types.AuditEntry) bool { return auditRow(e).StartsStep() && e.Result == first.Result }) {
		return time.Time{}
	}
	return first.Time
}

// firstStepStart returns the row of the first start of the step attempt id in
// trail, and nil when the trail names none. attempt is the attempt
// number in id. A step that a release up to v1.0.0-rc.2 started and this release
// runs again began with that release's row, which namesAttempt does not
// recognize. A row in between that begins an attempt means that the row is of an
// earlier attempt. Those releases wrote no row for the return to the quiesce
// step: where the row that began this attempt is missing, an earlier start may
// be of another attempt, and only this release's own count.
func firstStepStart(trail []*types.AuditEntry, id string, attempt int) *types.AuditEntry {
	first := -1
	for i, e := range trail {
		if auditRow(e).StartsStep() && namesAttempt(e, id) {
			first = i
			break
		}
	}
	if first < 0 {
		return nil
	}
	if attempt > 0 && !slices.ContainsFunc(trail[:first], func(e *types.AuditEntry) bool { return beginsAttemptNumber(e, attempt) }) {
		return trail[first]
	}
	for i := first - 1; i >= 0; i-- {
		switch e := trail[i]; {
		case auditRow(e).LeavesStep():
			if !auditRow(e).RestartsStep() && !auditRow(e).HoldsStep() {
				return trail[first]
			}
		case auditRow(e).StartsStep():
			if e.Action != trail[first].Action || e.Result != trail[first].Result {
				return trail[first]
			}
			first = i
		case beginsAttempt(e):
			return trail[first]
		}
	}
	return trail[first]
}

// namesAttempt reports whether e, a row that starts a step, is one that this
// release wrote for the step attempt whose generated action ID is id. Releases
// up to v1.0.0-rc.2 wrote no ID of their own there, but copied an action_id that
// the playbook supplied, so another value does not tell who wrote the row.
func namesAttempt(e *types.AuditEntry, id string) bool {
	return e.Params["action_id"] == id
}
