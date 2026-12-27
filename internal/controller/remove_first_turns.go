// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A sweep remembers only when to look again. Even a halted incident can
// have an open plan, so these places are separate from the step checks.
type sweepTurn struct {
	operation string
	phase     cloud.RemoveFirstPhase
	planned   time.Time
	due       time.Time
}

// Only the remove-first plan (delete or resize) and a recorded add-first
// delete can carry a readiness wait between looks. A look after the hour
// can be early, but hands over instead of sending another delete.
func (t *checkTurns) sweepDue(id string) (due, paced bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if e, ok := t.sweeps[id]; ok {
		return !t.clock().Before(e.due), true
	}
	e := t.retries.entries[retryKey{id, retryRecordedDelete}]
	return e != nil && !t.clock().Before(e.due), e != nil
}

func pacedPlan(rec *types.RemoveFirstRecord) bool {
	return rec.Version == 1 || (rec.Version == 0 && rec.Phase != cloud.RemoveFirstPlanned)
}

// sweepPlaces gives each recurring observation a place in the same
// queue as the step checks. A new operation or phase is due on sight,
// or from its original deadline if that has already passed.
func (t *checkTurns) sweepPlaces(open []*types.Incident) (immediate []*types.Incident, due []checkPlace) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.inPass {
		return open, nil
	}
	now := t.clock()
	next := make(map[string]sweepTurn)
	for _, inc := range open {
		rec := inc.RemoveFirst
		if !pacedPlan(rec) {
			immediate = append(immediate, inc)
			continue
		}
		e, ok := t.sweeps[inc.ID]
		if !ok || e.operation != rec.Operation || e.phase != rec.Phase || !e.planned.Equal(rec.PlannedAt) {
			e = sweepTurn{rec.Operation, rec.Phase, rec.PlannedAt, now}
			if deadline := rec.PlannedAt.Add(removeFirstDeadline); deadline.Before(now) {
				e.due = deadline
			}
		}
		next[inc.ID] = e
		if !now.Before(e.due) {
			due = append(due, checkPlace{id: inc.ID, at: e.due, plan: inc})
		}
	}
	t.sweeps = next
	return immediate, due
}

// Charge the whole operation, including any retry, live settlement or
// continuation. A check already in progress finishes even if it runs over.
func (t *checkTurns) sweep(inc *types.Incident, run func()) {
	t.mu.Lock()
	t.lastJumped = false
	t.given++
	start := t.clock()
	e := t.sweeps[inc.ID]
	e.due = start.Add(checkTurnAge)
	// Crossing the original deadline makes the plan due sooner. It does
	// not renew the deadline or decide the outcome of a late observation.
	if deadline := e.planned.Add(removeFirstDeadline); start.Before(deadline) && deadline.Before(e.due) {
		e.due = deadline
	}
	t.sweeps[inc.ID] = e
	t.mu.Unlock()

	run()

	t.mu.Lock()
	t.spent += t.clock().Sub(start)
	t.mu.Unlock()
}

// A plan save copies back the new version and record only. The row can
// contain a concurrent operator decision too. Never give the walk that
// new version with the old state, even if the plan itself has ended.
func (c *Controller) refreshAfterSweep(ctx context.Context, inc *types.Incident) bool {
	fresh, err := c.store.GetIncident(ctx, inc.ID)
	if err != nil {
		c.log.Warn("could not read the incident again after a remove-first sweep", "incident", inc.ID, "err", stepLogError(err))
		return false
	}
	if fresh == nil || fresh.State.Halted() {
		return false
	}
	*inc = *fresh
	return true
}
