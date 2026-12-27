// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/platform/kubernetes"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func (t *checkTurns) due() []string {
	var ids []string
	for _, place := range t.order(nil) {
		ids = append(ids, place.id)
	}
	return ids
}

// Exercise the sweep alone, without advancing ordinary incidents.
func (c *Controller) sweepRemoveFirst(ctx context.Context) {
	plans, finish := c.collectRemoveFirst(ctx)
	if len(plans) != 0 {
		c.checkDue(ctx, nil, plans)
	}
	finish()
}

type slowSweep struct {
	*kubernetes.Platform
	clock *passClock
	reads []string
}

func (p *slowSweep) ObservePinnedDelete(_ context.Context, _ cloud.NodeIdentity, pool, _ string) (removefirst.Observation, error) {
	p.reads = append(p.reads, pool)
	p.clock.add(time.Second)
	return removefirst.Listed, nil
}

func (p *slowSweep) ObservePinnedGrow(_ context.Context, g removefirst.Grow) (removefirst.GrowObservation, error) {
	p.clock.add(time.Second)
	return removefirst.GrowObservation{Size: g.Target}, nil
}

func (p *slowSweep) RecoveryEligibility(_ context.Context, pin cloud.NodeIdentity) (cloud.RecoveryEligibility, error) {
	p.reads = append(p.reads, "regular")
	p.clock.add(passCheckBudget)
	return cloud.RecoveryEligibility{Identity: pin, Mode: cloud.RepairOff, Reason: "held"}, nil
}

// Two sweep reads together exhaust the pass. A regular check competes
// for time every pass. After discovery all turns stay in due order.
func TestSlowRemoveFirstTurns(t *testing.T) {
	for _, n := range []int{2, 8} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			f := newWaitingFleet(t, modeEngine(t, recoverymode.Approval, nil), "cloud-replace", 0)
			f.incidents = f.incidents[:n+1]
			holdGrowth(f.incidents[:n])
			regular := f.incidents[n]
			regular.CloudIdentity = fleetPin(regular.Target.Node)
			f.seed(t)
			p := &slowSweep{Platform: f.live, clock: &passClock{t: time.Now()}}
			f.c.platform = p
			f.c.turns.now = p.clock.now
			for i := range 6 * (n + 1) {
				f.c.reconcile(t.Context())
				want := "regular"
				if j := i % (n + 1); j < n {
					want = "pool-" + fleetNode(j)
				}
				if len(p.reads) != i+1 || p.reads[i] != want || f.c.turns.spent != passCheckBudget {
					t.Fatalf("pass %d: want %s, got %v, spent %v", i, want, p.reads, f.c.turns.spent)
				}
				p.clock.add(61*time.Second - passCheckBudget)
			}
		})
	}
}

// A newly discovered overdue plan precedes a younger one even when
// the younger one's ID sorts first. A confirmed enlarged pool stays held.
func TestRemoveFirstOverdueBeforeYounger(t *testing.T) {
	f := growthFleet(t, 2)
	late := mustIncident(t, f.st, f.incidents[1].ID)
	late.RemoveFirst.PlannedAt = time.Now().Add(-2 * removeFirstDeadline)
	if err := f.st.UpdateIncident(t.Context(), late); err != nil {
		t.Fatal(err)
	}
	p := &slowSweep{Platform: f.live, clock: &passClock{t: time.Now()}}
	f.c.platform = p
	f.c.turns.now = p.clock.now
	f.c.reconcile(t.Context())
	if len(p.reads) != 1 || p.reads[0] != late.RemoveFirst.Pool || !mustIncident(t, f.st, late.ID).RemoveFirst.Open() {
		t.Fatalf("first pass %v, want only %s still held", p.reads, late.RemoveFirst.Pool)
	}
	f.c.reconcile(t.Context())
	if len(p.reads) != 2 || p.reads[1] != f.incidents[0].RemoveFirst.Pool {
		t.Fatalf("second pass %v", p.reads)
	}
}

func sweepPass(t *testing.T, c *Controller) {
	c.turns.begin()
	defer c.turns.end()
	c.sweepRemoveFirst(t.Context())
}

func TestRemoveFirstTurnsChargeHeldResizeAndOverdueRetry(t *testing.T) {
	p, c, st, id := resizeNext(t)
	c.gate.Pause()
	endedAs(t, st, id, types.StateExecuting, 2*removeFirstDeadline)
	p.set(func(p *plannedPlatform) { p.sizeErr = context.DeadlineExceeded })
	clock := &passClock{t: time.Now()}
	c.turns.now = clock.now
	stamp := clock.now()
	c.platform = overdueResize{resizeReads{p, func(at string) {
		if at == "pool" {
			clock.add(time.Second)
			if clock.now().Sub(stamp) >= 2*time.Second {
				p.set(func(p *plannedPlatform) { p.sizeErr, p.size = nil, p.before })
			}
		}
	}}, func(ctx context.Context) {
		clock.add(time.Second)
		if removefirst.MaySend(ctx) {
			t.Error("held resize allowed to send")
		}
	}}
	sweepPass(t, c)
	if rec := mustIncident(t, st, id).RemoveFirst; rec.Outcome != types.RemoveFirstRestored || c.turns.spent != 3*time.Second {
		t.Fatalf("outcome %q, spent %v", rec.Outcome, c.turns.spent)
	}
}

func TestRemoveFirstTurnsKeepDeadlineAndAcceptLateGrow(t *testing.T) {
	for _, applied := range []bool{false, true} {
		t.Run(fmt.Sprint(applied), func(t *testing.T) {
			p := &growPlatform{plannedPlatform: newPlannedPlatform(), reads: []removefirst.GrowObservation{{}}}
			c, st, id := growing(t, p, 2*removeFirstDeadline)
			clock := &passClock{t: time.Now()}
			c.turns.now = clock.now
			before := mustIncident(t, st, id)
			c.turns.begin()
			start := clock.now()
			c.turns.ask("other", cloudAssessmentKey{}, turnJump{})
			clock.add(passCheckBudget)
			c.turns.done("other", cloudAssessmentKey{}, turnJump{}, start, false, turnHold{})
			c.sweepRemoveFirst(t.Context())
			c.turns.end()
			if p.growReads != 0 || mustIncident(t, st, id).Version != before.Version {
				t.Fatal("deferred grow was read or written")
			}
			if applied {
				p.reads[0].State = removefirst.GrowApplied
			}
			sweepPass(t, c)
			rec := mustIncident(t, st, id).RemoveFirst
			if p.growReads != 1 || !rec.PlannedAt.Equal(before.RemoveFirst.PlannedAt) ||
				(applied && rec.Phase != cloud.RemoveFirstDeleting) || (!applied && rec.Outcome != types.RemoveFirstNeedsOperator) {
				t.Fatalf("reads %d, record %+v", p.growReads, rec)
			}
		})
	}
}

// The phase change is due immediately. Once the cloud reports deletion,
// a failed tag clear must be checked live on the next turn.
func TestRemoveFirstTurnsSettleLive(t *testing.T) {
	p := &growPlatform{plannedPlatform: newPlannedPlatform(),
		reads:       []removefirst.GrowObservation{{State: removefirst.GrowApplied, Size: 3}},
		deleteState: removefirst.Deleted, settleErr: removefirst.ErrTagClearUnconfirmed}
	c, st, id := growing(t, p, 0)
	clock := &passClock{t: time.Now()}
	c.turns.now = clock.now
	sweepPass(t, c)
	sweepPass(t, c)
	p.settleErr, p.settle = nil, removefirst.SettleResult{Confirmed: true, Size: 2, Before: 2}
	clock.add(checkTurnAge - time.Second)
	sweepPass(t, c)
	if p.settles != 1 || !mustIncident(t, st, id).RemoveFirst.Open() {
		t.Fatalf("settlements before next turn %d, want one and still open", p.settles)
	}
	clock.add(time.Second)
	sweepPass(t, c)
	if rec := mustIncident(t, st, id).RemoveFirst; p.settles != 2 || rec.Outcome != types.RemoveFirstDeleteConfirmed {
		t.Fatalf("settlements %d, outcome %q", p.settles, rec.Outcome)
	}
}

func TestRemoveFirstTurnsDueAtDeadline(t *testing.T) {
	p := &growPlatform{plannedPlatform: newPlannedPlatform(), reads: []removefirst.GrowObservation{{}}}
	c, st, id := growing(t, p, 0)
	plan := mustIncident(t, st, id).RemoveFirst
	clock := &passClock{t: plan.PlannedAt.Add(removeFirstDeadline - time.Second)}
	c.turns.now = clock.now
	sweepPass(t, c)
	sweepPass(t, c)
	if p.growReads != 1 {
		t.Fatalf("reads before deadline %d", p.growReads)
	}
	clock.add(time.Second)
	sweepPass(t, c)
	if p.growReads != 2 {
		t.Fatalf("reads at deadline %d", p.growReads)
	}
}

func (p *slowSweep) ContinueRemoveFirst(_ context.Context, _ cloud.NodeIdentity, plan cloud.RemoveFirstPlan) (cloud.RemoveFirstPlan, error) {
	p.reads = append(p.reads, plan.Operation)
	p.clock.add(passCheckBudget)
	return plan, nil
}

// Eight older holds, a delete and a recorded resize compete for one
// turn per pass. Each must run once every ten passes, with its own ID.
func TestSlowRemoveFirstContinuations(t *testing.T) {
	const passes = 10
	f := growthFleet(t, passes)
	p := &slowSweep{Platform: f.live, clock: &passClock{t: time.Now()}}
	f.c.platform = p
	f.c.turns.now = p.clock.now
	var want []string
	for i, inc := range f.incidents {
		if i < 8 {
			want = append(want, inc.RemoveFirst.Pool)
			continue
		}
		row := mustIncident(t, f.st, inc.ID)
		plan := row.RemoveFirst.RemoveFirstPlan
		plan.Phase, plan.State = cloud.RemoveFirstDeleting, nil
		if i == 9 {
			plan.Phase = cloud.RemoveFirstResizing
			plan.State = map[string]string{removefirst.StateResizeOperation: "sent"}
		}
		row.RemoveFirst = &types.RemoveFirstRecord{RemoveFirstPlan: plan}
		if err := f.st.UpdateIncident(t.Context(), row); err != nil {
			t.Fatal(err)
		}
		want = append(want, plan.Operation)
	}
	for i := range 4 * passes {
		f.c.reconcile(t.Context())
		if len(p.reads) != i+1 || p.reads[i] != want[i%passes] || f.c.turns.spent != passCheckBudget {
			t.Fatalf("pass %d: want %s, got %v, spent %v", i, want[i%passes], p.reads, f.c.turns.spent)
		}
		for _, inc := range f.incidents[8:] {
			r := mustIncident(t, f.st, inc.ID).RemoveFirst
			if !r.Open() || r.Operation != inc.ID || !r.PlannedAt.Equal(inc.RemoveFirst.PlannedAt) {
				t.Fatalf("pass %d: continuation changed while waiting: %+v", i, r)
			}
		}
		p.clock.add(61*time.Second - passCheckBudget)
	}
}

type movingGrow struct {
	*growPlatform
	before  func()
	deletes int
	audits  int
}

func (p *movingGrow) NodeConditions(context.Context, string) (*types.NodeConditionSnapshot, error) {
	p.audits++
	return nil, nil
}

func (p *movingGrow) ObservePinnedGrow(ctx context.Context, g removefirst.Grow) (removefirst.GrowObservation, error) {
	p.before()
	return p.growPlatform.ObservePinnedGrow(ctx, g)
}

func (p *movingGrow) ObservePinnedDelete(context.Context, cloud.NodeIdentity, string, string) (removefirst.Observation, error) {
	p.deletes++
	return removefirst.Unknown, nil
}

func TestRemoveFirstTurnsKeepOperatorDecision(t *testing.T) {
	p := &growPlatform{plannedPlatform: newPlannedPlatform(), reads: []removefirst.GrowObservation{{State: removefirst.GrowApplied, Size: 3}}}
	c, st, id := growing(t, p, 0)
	clock := &passClock{t: time.Now()}
	c.turns.now = clock.now
	live := &movingGrow{growPlatform: p, before: func() {
		inc := mustIncident(t, st, id)
		inc.State = types.StateExpired
		if err := st.UpdateIncident(t.Context(), inc); err != nil {
			t.Fatal(err)
		}
	}}
	c.platform = live
	for range 3 {
		c.reconcile(t.Context())
		inc := mustIncident(t, st, id)
		if inc.State != types.StateExpired || inc.RemoveFirst.Phase != cloud.RemoveFirstDeleting {
			t.Fatalf("state %s, phase %s", inc.State, inc.RemoveFirst.Phase)
		}
	}
	// Only the grow needs audit context. Advancing the stale executing
	// incident would read the Node again before the store rejects it.
	if live.audits != 1 {
		t.Fatalf("audit reads %d, want one", live.audits)
	}
	if live.deletes != 1 {
		t.Fatalf("delete observations %d, want one", live.deletes)
	}
}

type waitingDelete struct {
	*slowSweep
	provider *plannedPlatform
}

func (p *waitingDelete) ContinueRemoveFirst(ctx context.Context, pin cloud.NodeIdentity, plan cloud.RemoveFirstPlan) (cloud.RemoveFirstPlan, error) {
	p.reads = append(p.reads, plan.Operation)
	p.clock.add(passCheckBudget)
	return p.provider.ContinueRemoveFirst(ctx, pin, plan)
}

// Start the queue two passes in the past. When the third turn reaches
// the provider, the original hour has passed on both clocks.
func TestRemoveFirstTurnsDeletePastTheHour(t *testing.T) {
	const interval = 61 * time.Second
	f := waitingBook(t, "platform.replace_node")
	f.incidents = f.incidents[:3]
	holdGrowth(f.incidents)
	now := time.Now()
	for _, inc := range f.incidents[:2] {
		inc.RemoveFirst.PlannedAt = now.Add(-2 * removeFirstDeadline)
	}
	last := f.incidents[2]
	plan := last.RemoveFirst.RemoveFirstPlan
	plan.Phase, plan.State = cloud.RemoveFirstDeleting, nil
	plan.PlannedAt = now.Add(-removeFirstDeadline - time.Second)
	last.State = types.StateExecuting
	last.RemoveFirst = &types.RemoveFirstRecord{RemoveFirstPlan: plan}
	f.seed(t)
	p := &waitingDelete{&slowSweep{Platform: f.live, clock: &passClock{t: now.Add(-2 * interval)}}, newPlannedPlatform()}
	f.c.platform = p
	f.c.turns.now = p.clock.now
	before := mustIncident(t, f.st, last.ID)
	for i := range 2 {
		sweepPass(t, f.c)
		waiting := mustIncident(t, f.st, last.ID)
		if len(p.reads) != i+1 || p.reads[i] != f.incidents[i].RemoveFirst.Pool ||
			waiting.Version != before.Version || !waiting.RemoveFirst.Open() || waiting.RemoveFirst.Operation != plan.Operation ||
			!waiting.RemoveFirst.PlannedAt.Equal(plan.PlannedAt) {
			t.Fatalf("pass %d: reads %v, waiting %+v", i, p.reads, waiting.RemoveFirst)
		}
		p.clock.add(interval - passCheckBudget)
	}
	sweepPass(t, f.c)
	got := mustIncident(t, f.st, last.ID)
	rec := got.RemoveFirst
	if deletes, resizes := p.provider.calls(plan.Operation); deletes != 0 || resizes != 0 ||
		len(p.reads) != 3 || p.reads[2] != plan.Operation || got.State != types.StateNeedsHuman ||
		rec.Outcome != types.RemoveFirstNeedsOperator || !rec.PlannedAt.Equal(plan.PlannedAt) ||
		!strings.Contains(rec.Reason, "KubeNeuron could not confirm that the machine was removed.") {
		t.Fatalf("reads %v, deletes %d, resizes %d, state %s, record %+v", p.reads, deletes, resizes, got.State, rec)
	}
}

// A recovered step can return to evaluation while its plan waits. The
// ordinary walk must leave it for the sweep, even if the pool is ready.
func TestRemoveFirstTurnsOwnRestartedDelete(t *testing.T) {
	p, c, st, id := waitingForPool(t)
	r := restartWith(t, c, st, p)
	clock := &passClock{t: time.Now()}
	r.turns.now = clock.now
	r.reconcile(t.Context())
	p.set(func(p *plannedPlatform) { p.unsettled = false })
	for range 5 {
		r.reconcile(t.Context())
		waitStepDone(t, r, id)
		inc := mustIncident(t, st, id)
		if n, _ := p.calls(inc.RemoveFirst.Operation); n != 0 || inc.State != types.StateEvaluating || !inc.RemoveFirst.Open() {
			t.Fatalf("before the next turn: deletes %d, state %s%s", n, inc.State, dump(trail(t, st, id)))
		}
	}
	clock.add(checkTurnAge)
	r.reconcile(t.Context())
	waitStepDone(t, r, id)
	inc := mustIncident(t, st, id)
	if n, _ := p.calls(inc.RemoveFirst.Operation); n != 1 {
		t.Fatalf("deletes at the next turn %d, want one", n)
	}
}

func TestRemoveFirstTurnsOwnRestartedGrow(t *testing.T) {
	p := &lostGrowPlatform{growPlatform: &growPlatform{plannedPlatform: newPlannedPlatform(),
		reads: []removefirst.GrowObservation{{State: removefirst.GrowNotApplied, Size: 2}, {State: removefirst.GrowApplied, Size: 3}}}}
	r, st, id := lostGrow(t, p, new(bytes.Buffer))
	clock := &passClock{t: time.Now()}
	r.turns.now = clock.now
	for range 5 {
		r.reconcile(t.Context())
		waitStepDone(t, r, id)
		inc := mustIncident(t, st, id)
		if inc.State != types.StateEvaluating || p.growReads != 1 || inc.RemoveFirst.Phase != removefirst.PhaseGrowing {
			t.Fatalf("before the next turn: reads %d, state %s%s", p.growReads, inc.State, dump(trail(t, st, id)))
		}
	}
	clock.add(checkTurnAge)
	r.reconcile(t.Context())
	if got := mustIncident(t, st, id); p.growReads != 2 || got.RemoveFirst.Phase != cloud.RemoveFirstDeleting {
		t.Fatalf("reads %d, phase %s", p.growReads, got.RemoveFirst.Phase)
	}
}
