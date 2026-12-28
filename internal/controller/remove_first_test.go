// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

// plannedPlatform is a cloud platform on one fixed-size pool whose size the
// provider sets back after a delete, through a plan.
type plannedPlatform struct {
	*successorPlatform

	pmu    sync.Mutex
	before int
	size   int
	gone   map[string]bool
	// hold keeps a plan in its phase: planned, or deleting once the
	// instance is gone.
	holdPlanned, holdResize bool
	// loseDelete / loseResize fail the answer of the next call, which is
	// made; needsOperator fails the next resize for good.
	loseDelete, loseResize, needsOperator, poolGone bool
	// left is what the cloud shows of an instance that left the pool without
	// being deleted; nil once it is deleted.
	left                                    *removefirst.InstanceNotDeleted
	planErr, recheckErr, resizeErr, sizeErr error
	deletes, resizes                        map[string]int
	// plans counts the plans asked for, by operation.
	plans map[string]int
	// beforeDelete is what the read right before the delete finds: with an
	// error nothing is sent.
	beforeDelete error
	// unsettled makes that read find a pool the delete has to wait for.
	unsettled bool
	// atDelete runs before each delete is sent.
	atDelete func(op string)
}

func newPlannedPlatform() *plannedPlatform {
	return &plannedPlatform{successorPlatform: newSuccessorPlatform(), before: 4, size: 4, gone: map[string]bool{},
		deletes: map[string]int{}, resizes: map[string]int{}, plans: map[string]int{}}
}

func (p *plannedPlatform) PlanRemoveFirst(_ context.Context, pin cloud.NodeIdentity, op string) (cloud.RemoveFirstPlan, error) {
	p.pmu.Lock()
	defer p.pmu.Unlock()
	p.plans[op]++
	if p.planErr != nil {
		return cloud.RemoveFirstPlan{}, p.planErr
	}
	return cloud.RemoveFirstPlan{Operation: op, Instance: pin.InstanceID, Pool: "gpu", Phase: cloud.RemoveFirstPlanned, PlannedAt: time.Now(),
		Restore: fmt.Sprintf("resize gpu --num-nodes %d", p.size), State: map[string]string{"size": fmt.Sprint(p.size), "groups": "z1"}}, nil
}

func (p *plannedPlatform) ContinueRemoveFirst(_ context.Context, _ cloud.NodeIdentity, plan cloud.RemoveFirstPlan) (cloud.RemoveFirstPlan, error) {
	p.pmu.Lock()
	switch plan.Phase {
	case cloud.RemoveFirstPlanned:
		if p.recheckErr != nil {
			p.pmu.Unlock()
			return plan, p.recheckErr
		}
		if p.holdPlanned {
			p.pmu.Unlock()
			return plan, nil
		}
		plan.Phase = cloud.RemoveFirstDeleting
		p.pmu.Unlock()
		return plan, nil
	case cloud.RemoveFirstDone:
		p.pmu.Unlock()
		return plan, nil
	}
	if !p.gone[plan.Instance] {
		if err := p.beforeDelete; err != nil {
			p.pmu.Unlock()
			return plan, err
		}
		if p.unsettled {
			p.pmu.Unlock()
			return removefirst.WaitForPool(plan), nil
		}
		if !removefirst.DeleteMaySend(plan, time.Now()) {
			p.pmu.Unlock()
			return plan, nil
		}
		at := p.atDelete
		p.pmu.Unlock()
		if at != nil {
			at(plan.Operation)
		}
		p.pmu.Lock()
		defer p.pmu.Unlock()
		p.deletes[plan.Operation]++
		p.gone[plan.Instance] = true
		p.size--
		if p.loseDelete {
			p.loseDelete = false
			return plan, errors.Join(removefirst.ErrDeleteSent, errors.New("context deadline exceeded"))
		}
		return plan, nil
	}
	defer p.pmu.Unlock()
	if p.left != nil {
		return plan, p.left
	}
	if p.size >= p.before {
		plan.Phase = cloud.RemoveFirstDone
		if plan.State["operation"] == "" {
			plan.State = map[string]string{"size": plan.State["size"], "evidence": "final-state"}
		}
		return plan, nil
	}
	if plan.Phase != cloud.RemoveFirstResizing {
		// Recorded by the caller before the resize is sent.
		plan.Phase = cloud.RemoveFirstResizing
		return plan, nil
	}
	if p.holdResize && plan.State["operation"] != "" {
		return plan, nil
	}
	if p.poolGone {
		return plan, fmt.Errorf("private-project: %w: %w", cloud.ErrNeedsOperator, removefirst.ErrPoolGone)
	}
	if p.resizeErr != nil {
		return plan, p.resizeErr
	}
	if p.needsOperator {
		return plan, fmt.Errorf("pool changed; to set the size back: %s: %w", plan.Restore, cloud.ErrNeedsOperator)
	}
	p.resizes[plan.Operation]++
	if !p.holdResize {
		p.size = p.before
	}
	if p.loseResize {
		p.loseResize = false
		return plan, errors.New("context deadline exceeded")
	}
	plan.State = map[string]string{"size": plan.State["size"], "operation": "op-" + fmt.Sprint(p.resizes[plan.Operation])}
	return plan, nil
}

func (p *plannedPlatform) ObservePinnedPoolSize(context.Context, cloud.RemoveFirstPlan) (removefirst.PoolSize, error) {
	p.pmu.Lock()
	defer p.pmu.Unlock()
	if p.sizeErr != nil {
		return removefirst.PoolSize{}, p.sizeErr
	}
	return removefirst.PoolSize{Current: int32(p.size), Planned: int32(p.before)}, nil
}

func (p *plannedPlatform) set(f func(*plannedPlatform)) {
	p.pmu.Lock()
	defer p.pmu.Unlock()
	f(p)
}

func (p *plannedPlatform) calls(op string) (deletes, resizes int) {
	p.pmu.Lock()
	defer p.pmu.Unlock()
	return p.deletes[op], p.resizes[op]
}

func plannedFixture(t *testing.T, p *plannedPlatform) (*Controller, *sqlite.Store) {
	t.Helper()
	c, st, _ := successorFixture(t, recoverymode.Automatic, p.successorPlatform, recoverymode.RemoveFirst)
	c.platform = p
	return c, st
}

// restartWith is a new controller process on the same store and platform.
func restartWith(t *testing.T, c *Controller, st failoverStore, p platform.Platform) *Controller {
	t.Helper()
	live := safety.Limits{MaxConcurrentRemediations: 8, MaxConcurrentReboots: 8}
	r := New(st, st, nil, safety.NewGate(live), safety.NewFlapDetector(100, time.Hour), p, nil, &recordingNotifier{},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := r.InstallRuntimeConfig(RuntimeConfig{SafetyLimits: &live}); err != nil {
		t.Fatal(err)
	}
	r.SetEngine(c.runtimeConfig(context.Background()).Engine)
	qualifyAutoProfile(t, r)
	r.SetTimings(time.Millisecond, 0)
	r.successorPoll = time.Millisecond
	return r
}

// crashWhen runs reconcile passes until cond holds, then ends the process:
// its context is cancelled and its step goroutines stop.
func crashWhen(t *testing.T, c *Controller, st failoverStore, id string, cond func(*types.Incident) bool) {
	t.Helper()
	ctx, crash := context.WithCancel(context.Background())
	deadline := time.Now().Add(10 * time.Second)
	for !cond(mustIncident(t, st, id)) {
		if time.Now().After(deadline) {
			t.Fatalf("condition not reached%s", dump(trail(t, st, id)))
		}
		c.reconcile(ctx)
		time.Sleep(2 * time.Millisecond)
	}
	crash()
	waitStepDone(t, c, id)
}

func planPhase(phase cloud.RemoveFirstPhase) func(*types.Incident) bool {
	return func(inc *types.Incident) bool { return inc.RemoveFirst.Open() && inc.RemoveFirst.Phase == phase }
}

func planEnded(inc *types.Incident) bool { return inc.RemoveFirst != nil && !inc.RemoveFirst.Open() }

// The plan is on the incident before the delete is sent; the delete and the
// resize are made once, the plan ends restored, and the plain delete-only
// replacement is not used.
func TestRemoveFirstPlanRecordedBeforeTheDelete(t *testing.T) {
	p := newPlannedPlatform()
	c, st := plannedFixture(t, p)
	id := openOn(t, c, "n1")
	var recorded []cloud.RemoveFirstPhase
	p.set(func(p *plannedPlatform) {
		p.atDelete = func(string) {
			if inc := mustIncident(t, st, id); inc.RemoveFirst != nil {
				recorded = append(recorded, inc.RemoveFirst.Phase)
			}
		}
	})
	inc := waitSettled(t, c, st, id, planEnded)
	op := inc.RemoveFirst.Operation
	if deletes, resizes := p.calls(op); deletes != 1 || resizes != 1 || len(recorded) != 1 || recorded[0] != cloud.RemoveFirstDeleting {
		t.Fatalf("deletes=%d resizes=%d recorded at the delete %v", deletes, resizes, recorded)
	}
	if inc.RemoveFirst.Outcome != types.RemoveFirstRestored || p.size != 4 {
		t.Fatalf("plan %+v size %d", inc.RemoveFirst, p.size)
	}
	if _, _, _, plain, _ := p.counts(); plain != 0 {
		t.Fatalf("plain replace %d", plain)
	}
	if !auditHas(trail(t, st, id), "remove-first-planned", "planned operation") {
		t.Fatalf("no plan in the trail%s", dump(trail(t, st, id)))
	}
}

func TestRemoveFirstPermissionHoldAudit(t *testing.T) {
	for _, stage := range []string{"plan", "recheck"} {
		t.Run(stage, func(t *testing.T) {
			const diagnostic = "test-provider-diagnostic"
			hold := &cloud.RecoveryHold{Code: cloud.HoldReadFailed, Reason: "Cloud permissions could not be checked.",
				Action: "Check the permissions.", Cause: errors.New(diagnostic)}
			refusal := platform.CloudNotAsked(hold)
			p := newPlannedPlatform()
			c, st := plannedFixture(t, p)
			if stage == "plan" {
				p.planErr = refusal
				escalateToReplaceAgain(t, c)
			} else {
				p.recheckErr = refusal
			}
			logs := &jsonLog{}
			c.log = logs.logger()
			id := openOn(t, c, "n1")
			inc, entries := reconcileUntil(t, c, st, id, func(inc *types.Incident, _ []*types.AuditEntry) bool {
				return inc.State == types.StateNeedsHuman
			})
			if inc.State != types.StateNeedsHuman {
				t.Fatalf("unexpected state %s%s", inc.State, dump(entries))
			}
			want := hold.Message() + cloudLogHint
			// The failed step says the hold in its own words; the detail has
			// the step's error, and neither has the provider's text.
			failed := lastEntry(entries, "replace")
			if failed == nil || failed.Result != types.FailedStepPrefix+hold.Message() || !strings.Contains(failed.Params[types.AuditDetailParam], want) || strings.Contains(failed.Params[types.AuditDetailParam], diagnostic) {
				t.Errorf("unexpected failed-step result: %+v", failed)
			}
			for _, entry := range entries {
				if strings.Contains(entry.Result, diagnostic) {
					t.Errorf("the provider diagnostic is in the result of %s: %s", entry.Action, entry.Result)
				}
				for key, value := range entry.Params {
					if strings.Contains(value, diagnostic) {
						t.Errorf("the provider diagnostic is in parameter %s of %s: %s", key, entry.Action, value)
					}
				}
			}
			if stage == "plan" {
				escalated := lastEntry(entries, "escalate")
				if escalated == nil || !strings.Contains(escalated.Result, want) || strings.Contains(escalated.Result, diagnostic) {
					t.Errorf("unexpected escalation: %+v", escalated)
				}
			}
			q := lastEntry(entries, "quarantine")
			if q == nil || !strings.Contains(q.Params["cause"], want) || strings.Contains(q.Params["cause"], diagnostic) {
				t.Errorf("unexpected quarantine: %+v", q)
			}
			// The controller log has the provider's text, the hold's Cause.
			logs.requireStepCause(t, id, "replace", diagnostic)
			requireLoggedCause(t, logs, "cloud mutation failed", id, diagnostic)
			requireCleanIncidentResponse(t, c, id, hold.Message(), diagnostic, true)
			_, err := c.recycleNodeStep(t.Context(), inc, true)
			var got *cloud.RecoveryHold
			if !errors.Is(err, platform.ErrCloudNotAsked) || !errors.Is(err, hold.Cause) || !errors.As(err, &got) || got != hold {
				t.Errorf("replacement error lost the platform classification or cause: %v", err)
			}
		})
	}
}

// A controller that stops in any phase is followed by one that finishes the
// plan from the record: nothing is deleted or resized twice. A plan that
// stopped at planned reached nothing; it is ended and made again.
func TestRemoveFirstRestartInEveryPhase(t *testing.T) {
	for _, tc := range []struct {
		phase cloud.RemoveFirstPhase
		hold  func(*plannedPlatform, bool)
	}{
		{cloud.RemoveFirstPlanned, func(p *plannedPlatform, on bool) { p.holdPlanned = on }},
		{cloud.RemoveFirstResizing, func(p *plannedPlatform, on bool) { p.holdResize = on }},
	} {
		t.Run(string(tc.phase), func(t *testing.T) {
			p := newPlannedPlatform()
			c, st := plannedFixture(t, p)
			id := openOn(t, c, "n1")
			p.set(func(p *plannedPlatform) { tc.hold(p, true) })
			crashWhen(t, c, st, id, func(inc *types.Incident) bool {
				return planPhase(tc.phase)(inc) && (tc.phase != cloud.RemoveFirstResizing || !removefirst.ResizeMaySend(inc.RemoveFirst.RemoveFirstPlan))
			})
			p.set(func(p *plannedPlatform) {
				tc.hold(p, false)
				if tc.phase == cloud.RemoveFirstResizing {
					p.size = p.before - 1 // the held resize never ran
				}
			})
			r := restartWith(t, c, st, p)
			inc := waitSettled(t, r, st, id, checkedEachPass(r, func(inc *types.Incident) bool {
				return inc.RemoveFirst.Outcome == types.RemoveFirstRestored
			}))
			deletes, resizes := p.calls(inc.RemoveFirst.Operation)
			want := 1
			if tc.phase == cloud.RemoveFirstResizing {
				want = 2 // the held one, then the one sent again
			}
			if deletes != 1 || resizes != want || p.size != p.before {
				t.Fatalf("deletes=%d resizes=%d size=%d%s", deletes, resizes, p.size, dump(trail(t, st, id)))
			}
			if tc.phase == cloud.RemoveFirstPlanned && !auditHas(trail(t, st, id), "remove-first-not-started", "stopped before the delete; KubeNeuron sent neither a resize nor a delete to the cloud for it") {
				t.Fatalf("the unstarted plan was not ended%s", dump(trail(t, st, id)))
			}
		})
	}
}

// A controller that stops while the delete is in flight, its answer lost,
// continues from deleting: the instance gone, it only sets the size back.
func TestRemoveFirstRestartAfterALostDeleteAnswer(t *testing.T) {
	p := newPlannedPlatform()
	c, st := plannedFixture(t, p)
	id := openOn(t, c, "n1")
	p.set(func(p *plannedPlatform) { p.loseDelete, p.holdResize = true, true })
	crashWhen(t, c, st, id, func(*types.Incident) bool {
		p.pmu.Lock()
		defer p.pmu.Unlock()
		return len(p.deletes) == 1
	})
	p.set(func(p *plannedPlatform) { p.holdResize = false })
	r := restartWith(t, c, st, p)
	inc := waitSettled(t, r, st, id, checkedEachPass(r, func(inc *types.Incident) bool { return inc.RemoveFirst.Outcome == types.RemoveFirstRestored }))
	if deletes, _ := p.calls(inc.RemoveFirst.Operation); deletes != 1 || p.size != p.before {
		t.Fatalf("deletes=%d size=%d", deletes, p.size)
	}
}

// A resize whose answer is lost is continued, not given up: the plan ends
// restored.
func TestRemoveFirstLostResizeAnswer(t *testing.T) {
	p := newPlannedPlatform()
	p.loseResize = true
	c, st := plannedFixture(t, p)
	id := openOn(t, c, "n1")
	inc := waitSettled(t, c, st, id, planEnded)
	if inc.RemoveFirst.Outcome != types.RemoveFirstRestored || p.size != p.before {
		t.Fatalf("plan %+v size %d", inc.RemoveFirst, p.size)
	}
}

// A pool that cannot be set back ends the plan for an operator, with the
// command that sets the size back.
func TestRemoveFirstNeedsOperatorShowsSettlement(t *testing.T) {
	p := newPlannedPlatform()
	p.needsOperator = true
	c, st := plannedFixture(t, p)
	id := openOn(t, c, "n1")
	inc := waitSettled(t, c, st, id, planEnded)
	if inc.RemoveFirst.Outcome != types.RemoveFirstNeedsOperator || !strings.Contains(inc.RemoveFirst.Reason, "set it back to 4 nodes") {
		t.Fatalf("plan %+v", inc.RemoveFirst)
	}
	if !auditHas(trail(t, st, id), "remove-first-needs-operator", "set it back to 4 nodes") {
		t.Fatalf("trail%s", dump(trail(t, st, id)))
	}
}

func TestRemoveFirstHandoffLogsProviderError(t *testing.T) {
	const detail = "provider-specific diagnostic"
	for _, tc := range []struct {
		name string
		err  error
		age  time.Duration
	}{
		{"refusal", fmt.Errorf("%s: %w", detail, cloud.ErrNeedsOperator), time.Minute},
		{"deadline", errors.New(detail), 2 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPlannedPlatform()
			p.gone["i-3"] = true
			p.size--
			p.resizeErr = tc.err
			c, st := plannedFixture(t, p)
			var log strings.Builder
			c.log = slog.New(slog.NewTextHandler(&log, nil))
			now := time.Now()
			inc := &types.Incident{ID: "rf-error", State: types.StateExecuting, Target: types.Target{Node: "n3"}, Class: types.ClassFellOffBus, OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
				RemoveFirst: &types.RemoveFirstRecord{RemoveFirstPlan: cloud.RemoveFirstPlan{Pool: "gpu", Operation: "rf-error-a1", Instance: "i-3", Phase: cloud.RemoveFirstResizing, PlannedAt: now.Add(-tc.age)}}}
			ctx := t.Context()
			if err := st.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			if err := c.continueRemoveFirst(ctx, inc, p, cloud.NodeIdentity{}); err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"level=WARN", "incident=rf-error", "operation=rf-error-a1", "err=", detail} {
				if !strings.Contains(log.String(), field) {
					t.Fatalf("missing %q in %s", field, log.String())
				}
			}
			got := mustIncident(t, st, inc.ID)
			if got.RemoveFirst.Outcome != types.RemoveFirstNeedsOperator || strings.Contains(got.RemoveFirst.Reason, detail) || strings.Contains(dump(trail(t, st, inc.ID)), detail) {
				t.Fatalf("unexpected handoff: %+v", got.RemoveFirst)
			}
		})
	}
}

func TestMissingPoolSettlementMessage(t *testing.T) {
	p := newPlannedPlatform()
	p.poolGone = true
	c, st := plannedFixture(t, p)
	id := openOn(t, c, "n1")
	inc := waitSettled(t, c, st, id, planEnded)
	want := fmt.Sprintf(`Pool gpu no longer exists, so its size cannot be restored. Nothing more will be changed. Check the cluster, then run kubeneuronctl resolve %s --cloud-operation-settled --reason "<what you found>"`, id)
	if inc.State != types.StateNeedsHuman || inc.RemoveFirst.Reason != want || !auditHas(trail(t, st, id), "remove-first-needs-operator", want) {
		t.Fatalf("incident %s: %+v", inc.State, inc.RemoveFirst)
	}
	// An ordinary reader gets it too: only an earlier release's is withheld.
	if read := types.WithholdDetails(trail(t, st, id)); !auditHas(read, "remove-first-needs-operator", want) {
		t.Fatalf("an ordinary reader does not get the text%s", dump(read))
	}
	if strings.Contains(dump(trail(t, st, id)), "private-project") {
		t.Fatal("provider error in incident audit")
	}
}

// A second incident on the same pool waits, with nothing planned or
// deleted, until the first plan has set the pool back.
func TestRemoveFirstOnePlanPerPool(t *testing.T) {
	p := newPlannedPlatform()
	c, st := plannedFixture(t, p)
	first := openOn(t, c, "n1")
	p.set(func(p *plannedPlatform) { p.holdResize = true })
	waitSettled(t, c, st, first, planPhase(cloud.RemoveFirstResizing))
	second := openOn(t, c, "n2")
	// Two nodes with one class share the fault: the second is approved.
	approved := func(inc *types.Incident) bool {
		if inc.State == types.StateAwaitingApproval {
			if err := c.DecideApproval(context.Background(), second, "alice", "cli", types.ApprovalApproved, inc.ApprovalEpoch, "", ""); err != nil {
				t.Fatal(err)
			}
		}
		return false
	}
	// The step has waited once it plans again after its first plan was
	// refused.
	waitSettled(t, c, st, second, func(inc *types.Incident) bool {
		approved(inc)
		if inc.State != types.StateExecuting {
			return false
		}
		p.pmu.Lock()
		defer p.pmu.Unlock()
		return p.plans[successorOperation(inc)] >= 2
	})
	if inc := mustIncident(t, st, second); inc.State != types.StateExecuting {
		t.Fatalf("the second incident is %s, want waiting in its replace step%s", inc.State, dump(trail(t, st, second)))
	}
	if inc := mustIncident(t, st, second); inc.RemoveFirst != nil {
		t.Fatalf("a second plan on the pool: %+v%s", inc.RemoveFirst, dump(trail(t, st, second)))
	}
	if deletes, _ := p.calls(successorOperation(mustIncident(t, st, second))); deletes != 0 {
		t.Fatalf("the second node was deleted while the pool was short")
	}
	p.set(func(p *plannedPlatform) { p.holdResize = false; p.size = p.before - 1 })
	waitSettled(t, c, st, first, checkedEachPass(c, planEnded))
	inc := waitSettled(t, c, st, second, checkedEachPass(c, func(inc *types.Incident) bool { approved(inc); return planEnded(inc) }))
	if inc.RemoveFirst.Outcome != types.RemoveFirstRestored || p.size != p.before {
		t.Fatalf("second plan %+v size %d", inc.RemoveFirst, p.size)
	}
}

// A plan that stops making progress past the delete, with no error (another
// GKE operation that never ends, a delete that never finishes), is left for
// an operator at the deadline, with the command.
func TestRemoveFirstDeadlineWithoutProgress(t *testing.T) {
	p := newPlannedPlatform()
	p.holdResize = true
	c, st := plannedFixture(t, p)
	id := openOn(t, c, "n1")
	// Age the plan only after the node is gone and the resize has been sent.
	waitSettled(t, c, st, id, func(inc *types.Incident) bool {
		return planPhase(cloud.RemoveFirstResizing)(inc) && !removefirst.ResizeMaySend(inc.RemoveFirst.RemoveFirstPlan)
	})
	waitStepDone(t, c, id)
	inc := mustIncident(t, st, id)
	inc.RemoveFirst.PlannedAt = time.Now().Add(-removeFirstDeadline - time.Second)
	if err := st.UpdateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
	inc = waitSettled(t, c, st, id, planEnded)
	if inc.RemoveFirst.Outcome != types.RemoveFirstNeedsOperator || !strings.Contains(inc.RemoveFirst.Reason, "Pool gpu has had 3 of 4 nodes for more than an hour") ||
		!strings.Contains(inc.RemoveFirst.Reason, "--cloud-operation-settled") {
		t.Fatalf("plan %+v", inc.RemoveFirst)
	}
}

// waitingForPool is an incident whose delete waits for its pool, with the
// step's process gone.
func waitingForPool(t *testing.T) (*plannedPlatform, *Controller, *sqlite.Store, string) {
	t.Helper()
	p := newPlannedPlatform()
	p.unsettled = true
	c, st := plannedFixture(t, p)
	id := openOn(t, c, "n1")
	crashWhen(t, c, st, id, func(inc *types.Incident) bool { return types.RemoveFirstHeld(inc) != "" })
	return p, c, st, id
}

// The wait ends when the delete is sent, also when its reply is lost: the
// machine may be on its way out, so the incident no longer says that nothing
// is sent. The delete is not repeated.
func TestRemoveFirstWaitEndsWhenTheDeleteIsSent(t *testing.T) {
	for name, tc := range map[string]struct {
		age     time.Duration
		resizes int
		outcome string
	}{
		"inside the hour": {0, 1, types.RemoveFirstRestored},
		"past the hour":   {61 * time.Minute, 0, types.RemoveFirstNeedsOperator},
	} {
		t.Run(name, func(t *testing.T) {
			p, c, st, id := waitingForPool(t)
			r := restartWith(t, c, st, p)
			p.set(func(p *plannedPlatform) { p.unsettled, p.loseDelete = false, true })
			r.sweepRemoveFirst(t.Context())
			inc := mustIncident(t, st, id)
			op := inc.RemoveFirst.Operation
			if deletes, _ := p.calls(op); deletes != 1 || !inc.RemoveFirst.Open() || types.RemoveFirstHeld(inc) != "" {
				t.Fatalf("deletes %d, record %+v, want one delete and no wait", deletes, inc.RemoveFirst)
			}
			inc.RemoveFirst.PlannedAt = inc.RemoveFirst.PlannedAt.Add(-tc.age)
			if err := st.UpdateIncident(t.Context(), inc); err != nil {
				t.Fatal(err)
			}
			r = restartWith(t, r, st, p)
			for range 3 {
				r.sweepRemoveFirst(t.Context())
			}
			inc = mustIncident(t, st, id)
			if deletes, resizes := p.calls(op); deletes != 1 || resizes != tc.resizes || inc.RemoveFirst.Outcome != tc.outcome {
				t.Fatalf("deletes %d, resizes %d, record %+v", deletes, resizes, inc.RemoveFirst)
			}
		})
	}
}

// expiringDelete holds the call until its context ends: before the delete is
// sent, or after it.
type expiringDelete struct {
	*plannedPlatform
	before bool
}

func (p *expiringDelete) ContinueRemoveFirst(ctx context.Context, pin cloud.NodeIdentity, plan cloud.RemoveFirstPlan) (cloud.RemoveFirstPlan, error) {
	if p.before {
		<-ctx.Done()
		return plan, ctx.Err()
	}
	next, err := p.plannedPlatform.ContinueRemoveFirst(ctx, pin, plan)
	if errors.Is(err, removefirst.ErrDeleteSent) {
		<-ctx.Done()
		return next, errors.Join(removefirst.ErrDeleteSent, ctx.Err())
	}
	return next, err
}

// A delete whose answer takes the rest of the pass's time is recorded as sent
// in the same pass, so the incident no longer says that nothing is sent. When
// the time runs out before the delete, the wait stays.
func TestRemoveFirstWaitEndsWhenTheSentDeleteTimesOut(t *testing.T) {
	for name, before := range map[string]bool{"after the delete": false, "before the delete": true} {
		t.Run(name, func(t *testing.T) {
			p, c, st, id := waitingForPool(t)
			p.set(func(p *plannedPlatform) { p.unsettled, p.loseDelete = false, true })
			slow := &expiringDelete{plannedPlatform: p, before: before}
			r := restartWith(t, c, st, slow)
			inc := mustIncident(t, st, id)
			op, wantDeletes := inc.RemoveFirst.Operation, 1
			if before {
				wantDeletes = 0
			}
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			if err := r.continueRemoveFirst(ctx, inc, slow, *inc.CloudIdentity); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("%v, want the deadline", err)
			}
			inc = mustIncident(t, st, id)
			if deletes, resizes := p.calls(op); deletes != wantDeletes || resizes != 0 || !inc.RemoveFirst.Open() || (types.RemoveFirstHeld(inc) != "") != before {
				t.Fatalf("deletes %d, resizes %d, record %+v", deletes, resizes, inc.RemoveFirst)
			}
			if before {
				return
			}
			r = restartWith(t, r, st, p)
			for range 3 {
				r.sweepRemoveFirst(t.Context())
			}
			inc = mustIncident(t, st, id)
			if deletes, resizes := p.calls(op); deletes != 1 || resizes != 1 || inc.RemoveFirst.Outcome != types.RemoveFirstRestored {
				t.Fatalf("deletes %d, resizes %d, record %+v", deletes, resizes, inc.RemoveFirst)
			}
		})
	}
}

// deadlineStore keeps the deadline of the last transaction.
type deadlineStore struct {
	store.Store
	last time.Time
}

func (s *deadlineStore) WithTx(ctx context.Context, fn func(store.Tx) error) error {
	s.last, _ = ctx.Deadline()
	return s.Store.WithTx(ctx, fn)
}

// The save after a sent delete has a time limit of its own, and a controller
// that is stopping does not make it.
func TestRemoveFirstSentDeleteSaveIsBounded(t *testing.T) {
	for _, stopping := range []bool{false, true} {
		t.Run(fmt.Sprintf("stopping %t", stopping), func(t *testing.T) {
			p, c, st, id := waitingForPool(t)
			p.set(func(p *plannedPlatform) { p.unsettled, p.loseDelete = false, true })
			slow := &expiringDelete{plannedPlatform: p}
			timed := &deadlineStore{Store: st}
			r := restartWith(t, c, st, slow)
			r.store = timed
			inc := mustIncident(t, st, id)
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			want := context.DeadlineExceeded
			if stopping {
				ctx, cancel = context.WithCancel(t.Context())
				time.AfterFunc(200*time.Millisecond, cancel)
				want = context.Canceled
			}
			defer cancel()
			if err := r.continueRemoveFirst(ctx, inc, slow, *inc.CloudIdentity); !errors.Is(err, want) {
				t.Fatalf("%v, want %v", err, want)
			}
			if held := types.RemoveFirstHeld(mustIncident(t, st, id)) != ""; held != stopping {
				t.Fatalf("wait shown %t", held)
			}
			if left := time.Until(timed.last); !stopping && (left <= 0 || left > sentDeleteSaveTimeout) {
				t.Fatalf("the save had %s", left)
			}
		})
	}
}

func poolWaitRows(trail []*types.AuditEntry) (rows []string) {
	for _, e := range trail {
		if e.Action == "remove-first-held" {
			rows = append(rows, e.Result)
		}
	}
	return rows
}

// A delete that waits for its pool says so on the incident, once, also after
// a restart; the note goes when the pool has settled and the delete is sent.
func TestWaitForASettledPoolIsShownOnce(t *testing.T) {
	p, c, st, id := waitingForPool(t)
	r := restartWith(t, c, st, p)
	for range 3 {
		r.sweepRemoveFirst(t.Context())
	}
	inc := mustIncident(t, st, id)
	line := "pool gpu: replacement of n1 is waiting for the pool to stop changing and to list exactly the planned machines (incident " + id + ")"
	if got := types.RemoveFirstHeld(inc); got != line || !slices.Equal(r.heldResizes()["gpu"], []string{strings.TrimPrefix(line, "pool gpu: ")}) {
		t.Fatalf("line %q, pools %q", got, r.heldResizes())
	}
	want := []string{"Node pool gpu is still changing, or does not list exactly the planned machines. KubeNeuron sends no request to delete the machine of node n1 while this is so. " +
		"It checks again until one hour after the replacement was planned, then hands the replacement to an operator."}
	if rows := poolWaitRows(trail(t, st, id)); !slices.Equal(rows, want) {
		t.Fatalf("rows %q", rows)
	}
	if deletes, _ := p.calls(inc.RemoveFirst.Operation); deletes != 0 {
		t.Fatalf("%d deletes while the pool changes", deletes)
	}

	p.set(func(p *plannedPlatform) { p.beforeDelete = errors.New("read failed") })
	r.sweepRemoveFirst(t.Context())
	if got := types.RemoveFirstHeld(mustIncident(t, st, id)); got != line {
		t.Fatalf("a failed read changed the note to %q", got)
	}
	p.set(func(p *plannedPlatform) { p.beforeDelete, p.unsettled = nil, false })
	r.sweepRemoveFirst(t.Context())
	inc = mustIncident(t, st, id)
	if deletes, _ := p.calls(inc.RemoveFirst.Operation); deletes != 1 || types.RemoveFirstHeld(inc) != "" || inc.RemoveFirst.State["size"] != "4" {
		t.Fatalf("deletes %d, plan %+v", deletes, inc.RemoveFirst)
	}
}

// The wait ends for an operator an hour after the recorded plan, whichever
// process counts it, and at once when a machine is missing.
func TestWaitForASettledPoolEnds(t *testing.T) {
	for name, tc := range map[string]struct {
		end  func(*plannedPlatform, *types.Incident)
		want string
	}{
		"an hour after the plan": {func(_ *plannedPlatform, inc *types.Incident) {
			inc.RemoveFirst.PlannedAt = time.Now().Add(-removeFirstDeadline - time.Second)
		}, "started more than an hour ago"},
		"settled only past the hour": {func(p *plannedPlatform, inc *types.Incident) {
			inc.RemoveFirst.PlannedAt = time.Now().Add(-removeFirstDeadline - time.Second)
			p.set(func(p *plannedPlatform) { p.unsettled = false })
		}, "started more than an hour ago"},
		"a machine is missing": {func(p *plannedPlatform, _ *types.Incident) {
			p.set(func(p *plannedPlatform) { p.beforeDelete = fmt.Errorf("one is missing: %w", cloud.ErrNeedsOperator) })
		}, "--cloud-operation-settled"},
	} {
		t.Run(name, func(t *testing.T) {
			p, c, st, id := waitingForPool(t)
			inc := mustIncident(t, st, id)
			planned := inc.RemoveFirst.PlannedAt
			r := restartWith(t, c, st, p)
			r.sweepRemoveFirst(t.Context())
			if inc = mustIncident(t, st, id); !inc.RemoveFirst.Open() || !inc.RemoveFirst.PlannedAt.Equal(planned) {
				t.Fatalf("the restart moved the plan from %s: %+v", planned, inc.RemoveFirst)
			}
			tc.end(p, inc)
			if err := st.UpdateIncident(t.Context(), inc); err != nil {
				t.Fatal(err)
			}
			r = restartWith(t, r, st, p)
			r.sweepRemoveFirst(t.Context())
			inc = mustIncident(t, st, id)
			deletes, _ := p.calls(inc.RemoveFirst.Operation)
			if inc.RemoveFirst.Outcome != types.RemoveFirstNeedsOperator || !strings.Contains(inc.RemoveFirst.Reason, tc.want) || deletes != 0 || types.RemoveFirstHeld(inc) != "" {
				t.Fatalf("deletes %d, plan %+v", deletes, inc.RemoveFirst)
			}
		})
	}
}

func TestRemoveFirstDeadlineWithoutEvidence(t *testing.T) {
	for _, tc := range []struct {
		phase   cloud.RemoveFirstPhase
		message string
	}{
		{cloud.RemoveFirstDeleting, "Replacement of node n3 in pool gpu started more than an hour ago, and KubeNeuron could not confirm that the machine was removed."},
		{cloud.RemoveFirstResizing, "Node n3 was removed from pool gpu, and after more than an hour KubeNeuron could not confirm that the pool size was set back."},
	} {
		t.Run(string(tc.phase), func(t *testing.T) {
			p := newPlannedPlatform()
			c, st := plannedFixture(t, p)
			c.platform = p.successorPlatform // No pool-size observer.
			now := time.Now()
			inc := &types.Incident{ID: "rf-overdue", Target: types.Target{Node: "n3"}, Class: types.ClassFellOffBus, State: types.StateExecuting,
				OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
				RemoveFirst: &types.RemoveFirstRecord{RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: "rf-overdue-a1", Instance: "i-3", Pool: "gpu", Phase: tc.phase, PlannedAt: now.Add(-2 * time.Hour)}}}
			if err := st.CreateIncident(t.Context(), inc); err != nil {
				t.Fatal(err)
			}
			if err := c.removeFirstOverdue(t.Context(), inc, inc.RemoveFirst); err != nil {
				t.Fatal(err)
			}
			want := tc.message + ` Check the machine and the size of the pool, then run kubeneuronctl resolve rf-overdue --cloud-operation-settled --reason "<what you found>"`
			got := mustIncident(t, st, inc.ID)
			if got.State != types.StateNeedsHuman || got.RemoveFirst.Reason != want {
				t.Fatalf("state %s, reason %q", got.State, got.RemoveFirst.Reason)
			}
		})
	}
}

// An open plan the reconcile pass cannot continue, for want of the pinned
// identity, is left for an operator, not skipped for good.
func TestRemoveFirstSweepWithoutIdentity(t *testing.T) {
	for _, state := range []types.IncidentState{types.StateExecuting, types.StateResolved} {
		t.Run(string(state), func(t *testing.T) {
			p := newPlannedPlatform()
			c, st := plannedFixture(t, p)
			ctx := context.Background()
			now := time.Now()
			inc := &types.Incident{ID: "rf-orphan", Target: types.Target{Node: "n3"}, Class: types.ClassFellOffBus, State: state,
				OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
				RemoveFirst: &types.RemoveFirstRecord{RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: "rf-orphan-a1", Instance: "i-3", Pool: "gpu",
					Phase: cloud.RemoveFirstDeleting, PlannedAt: now, Restore: "resize gpu --num-nodes 4", State: map[string]string{"size": "4", "groups": "z1"}}}}
			if err := st.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			c.sweepRemoveFirst(ctx)
			got := mustIncident(t, st, inc.ID)
			wantState := types.StateNeedsHuman
			if state == types.StateResolved {
				wantState = types.StateResolved
			}
			wantReason := `KubeNeuron cannot confirm which cloud machine belonged to node n3 when the replacement in pool gpu started. Check the original machine and the size of pool gpu; if the pool is one node short, set it back to 4 nodes. Then run kubeneuronctl resolve rf-orphan --cloud-operation-settled --reason "<what you found>"`
			if got.State != wantState || got.RemoveFirst.Outcome != types.RemoveFirstNeedsOperator || got.RemoveFirst.Reason != wantReason {
				t.Fatalf("plan %+v", got.RemoveFirst)
			}
			resolved, _, err := c.ResolveSettledCloudOperation(ctx, inc.ID, "operator", "checked the original machine and pool size", 0, "confirm")
			if err != nil || resolved.State != types.StateResolved {
				t.Fatalf("settlement: incident=%+v err=%v", resolved, err)
			}
			next := mustIncident(t, st, openOn(t, c, "n1"))
			result, handled, err := c.replaceRemoveFirst(ctx, next, p, *next.CloudIdentity)
			if err != nil || !handled || result == nil || !result.OK || p.deletes[successorOperation(next)] != 1 {
				t.Fatalf("next replacement: result=%+v handled=%v deletes=%v err=%v", result, handled, p.deletes, err)
			}
		})
	}
}

// The check for an open plan on the pool is made in the transaction that
// writes the plan: a plan the in-process lock never saw (one a previous
// leader wrote) still keeps a second one out.
func TestRemoveFirstPoolCheckInTheTransaction(t *testing.T) {
	p := newPlannedPlatform()
	c, st := plannedFixture(t, p)
	ctx := context.Background()
	now := time.Now()
	other := &types.Incident{ID: "rf-other", Target: types.Target{Node: "n3"}, Class: types.ClassFellOffBus, State: types.StateExecuting,
		OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
		RemoveFirst: &types.RemoveFirstRecord{RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: "rf-other-a1", Instance: "i-3", Pool: "gpu",
			Phase: cloud.RemoveFirstResizing, PlannedAt: now}}}
	mine := &types.Incident{ID: "rf-mine", Target: types.Target{Node: "n1"}, Class: types.ClassFellOffBus, State: types.StateExecuting,
		OpenedAt: now, UpdatedAt: now, StateChangedAt: now}
	for _, inc := range []*types.Incident{other, mine} {
		if err := st.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
	}
	err := c.saveRemoveFirst(ctx, mine, &types.RemoveFirstRecord{RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: "rf-mine-a1", Pool: "gpu",
		Phase: cloud.RemoveFirstPlanned, PlannedAt: now}}, "remove-first-planned", "")
	if !errors.Is(err, errPoolPlanOpen) {
		t.Fatalf("saved a second open plan on the pool: %v", err)
	}
	if got := mustIncident(t, st, mine.ID); got.RemoveFirst != nil {
		t.Fatalf("plan written: %+v", got.RemoveFirst)
	}
}

func TestDeleteIntentCannotBeClaimedTwice(t *testing.T) {
	c, st := plannedFixture(t, newPlannedPlatform())
	id := openOn(t, c, "n1")
	inc := mustIncident(t, st, id)
	pin := *inc.CloudIdentity
	if err := c.claimDeleteIntent(t.Context(), inc, pin, "gpu", "old-machine", "named-successor"); err != nil {
		t.Fatal(err)
	}
	if err := c.claimDeleteIntent(t.Context(), inc, pin, "gpu", "other-machine", ""); err == nil {
		t.Fatal("accepted a second delete intent")
	}
	got := mustIncident(t, st, id).RemoveFirst
	if got == nil || got.MachineName != "old-machine" || got.DeleteTarget == nil || *got.DeleteTarget != pin {
		t.Fatalf("lost original delete target: %+v", got)
	}
	count := 0
	for _, e := range trail(t, st, id) {
		if e.Action == deleteIntentAction {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("got %d delete intent audit entries", count)
	}
}

func TestRestartFindsConfirmedDeleteWithoutStepOutcome(t *testing.T) {
	c, st := plannedFixture(t, newPlannedPlatform())
	id := openOn(t, c, "n1")
	inc := mustIncident(t, st, id)
	pin := *inc.CloudIdentity
	ctx := t.Context()
	if err := c.recordReplacementPool(ctx, inc, pin); err != nil {
		t.Fatal(err)
	}
	if err := c.claimDeleteIntent(ctx, inc, pin, "gpu", "old", "azure:///vm/next"); err != nil {
		t.Fatal(err)
	}
	if err := c.endRemoveFirst(ctx, inc, types.RemoveFirstDeleteConfirmed, ""); err != nil {
		t.Fatal(err)
	}
	r := restartWith(t, c, st, c.platform)
	reloaded := mustIncident(t, st, id)
	found, err := r.findCloudReplacement(ctx, reloaded)
	if err != nil || found == nil {
		t.Fatalf("confirmed delete after restart: %v %v", found, err)
	}
	if got := resizeDiffInstance(reloaded, &types.AuditEntry{}, nil); got != "azure:///vm/next" {
		t.Fatalf("successor ID = %q", got)
	}
	reloaded.Attempt++
	found, err = r.findCloudReplacement(ctx, reloaded)
	if err != nil || found != nil {
		t.Fatalf("previous attempt supplied a replacement: %v %v", found, err)
	}
}

type ambiguousMachinePlatform struct{ *plannedPlatform }

func (*ambiguousMachinePlatform) ObservePinnedDelete(context.Context, cloud.NodeIdentity, string, string) (removefirst.Observation, error) {
	return removefirst.IdentityChanged, nil
}

func TestRestartParksReusedAKSMachineName(t *testing.T) {
	p := &ambiguousMachinePlatform{newPlannedPlatform()}
	c, st := plannedFixture(t, p.plannedPlatform)
	id := openOn(t, c, "n1")
	inc := mustIncident(t, st, id)
	inc.State = types.StateExecuting
	inc.CloudIdentity.ProviderID = "azure:///private/subscription/old"
	if err := st.UpdateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
	inc = mustIncident(t, st, id)
	if err := c.claimDeleteIntent(t.Context(), inc, *inc.CloudIdentity, "gpu", "machine-old", ""); err != nil {
		t.Fatal(err)
	}
	r := restartWith(t, c, st, p)
	r.sweepRemoveFirst(t.Context())
	got := mustIncident(t, st, id)
	if got.State != types.StateNeedsHuman || got.RemoveFirst.Outcome != types.RemoveFirstNeedsOperator {
		t.Fatalf("state=%s outcome=%s", got.State, got.RemoveFirst.Outcome)
	}
	if !strings.Contains(got.RemoveFirst.Reason, "kubeneuronctl resolve "+id+" --cloud-operation-settled") || strings.Contains(got.RemoveFirst.Reason, "subscription") {
		t.Fatal(got.RemoveFirst.Reason)
	}
}

func TestUnknownDeleteExpiresFromOpeningTime(t *testing.T) {
	p := newPlannedPlatform() // No observation available.
	c, st := plannedFixture(t, p)
	id := openOn(t, c, "n1")
	inc := mustIncident(t, st, id)
	inc.State = types.StateExecuting
	if err := st.UpdateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
	inc = mustIncident(t, st, id)
	if err := c.claimDeleteIntent(t.Context(), inc, *inc.CloudIdentity, "gpu", "machine", ""); err != nil {
		t.Fatal(err)
	}
	r := restartWith(t, c, st, p)
	r.sweepRemoveFirst(t.Context())
	inc = mustIncident(t, st, id)
	if !inc.RemoveFirst.Open() {
		t.Fatal("deadline restarted or expired too early")
	}
	inc.RemoveFirst.PlannedAt = time.Now().Add(-time.Hour)
	if err := st.UpdateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
	r.sweepRemoveFirst(t.Context())
	got := mustIncident(t, st, id)
	if got.State != types.StateNeedsHuman || got.RemoveFirst.Outcome != types.RemoveFirstNeedsOperator || !strings.Contains(got.RemoveFirst.Reason, "was started more than an hour ago, and KubeNeuron could not confirm that it completed.") {
		t.Fatalf("state=%s record=%+v", got.State, got.RemoveFirst)
	}
}

// repeatDue has the controller have read the incident's recorded
// remove-first delete untouched long enough to send it again.
func repeatDue(t *testing.T, c *Controller, st failoverStore, id string) {
	t.Helper()
	inc := mustIncident(t, st, id)
	c.untouched.Store("remove-first/"+id+"/"+inc.RemoveFirst.Operation, untouchedDelete{since: time.Now().Add(-2 * untouchedBeforeRepeat)})
}

type retryCountingPlatform struct {
	*plannedPlatform
	reads, deletes int
	state          removefirst.Observation
	stays          bool // the machine is still listed after a delete
}

func (p *retryCountingPlatform) ObservePinnedDelete(context.Context, cloud.NodeIdentity, string, string) (removefirst.Observation, error) {
	p.reads++
	return p.state, nil
}
func (p *retryCountingPlatform) RetryPinnedDelete(_ context.Context, _ cloud.NodeIdentity, _, _ string, _ removefirst.Grow, _ removefirst.Observation, record func() error) error {
	if err := record(); err != nil {
		return err
	}
	p.deletes++
	if !p.stays {
		p.state = removefirst.Deleted
	}
	return nil
}

func TestRestartRechecksDeleteAuthority(t *testing.T) {
	for _, name := range []string{"eks", "aks", "recover-first", "digest", "paused", "node-paused", "dry-run", "approval", "lost-owner"} {
		t.Run(name, func(t *testing.T) {
			p := &retryCountingPlatform{plannedPlatform: newPlannedPlatform(), state: removefirst.SameMachine}
			if name == "aks" {
				p.state = removefirst.Listed
			}
			c, st := plannedFixture(t, p.plannedPlatform)
			id := openOn(t, c, "n1")
			ctx := t.Context()
			inc := mustIncident(t, st, id)
			inc.State, inc.StepIndex, inc.Playbook = types.StateExecuting, 2, "cloud-replace"
			if err := st.UpdateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			inc = mustIncident(t, st, id)
			pin := *inc.CloudIdentity
			if name != "lost-owner" {
				if err := st.WithTx(ctx, func(tx store.Tx) error {
					_, err := tx.ClaimNodeRemediation(ctx, pin.Node, pin.NodeUID, id, time.Now())
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := c.claimDeleteIntent(ctx, inc, pin, "train", pin.InstanceID, ""); err != nil {
				t.Fatal(err)
			}
			r := restartWith(t, c, st, p)
			repeatDue(t, r, st, id)
			switch name {
			case "recover-first":
				if err := r.recoverOrphanedExecution(ctx, mustIncident(t, st, id)); err != nil {
					t.Fatal(err)
				}
				if err := r.advanceEvaluating(ctx, mustIncident(t, st, id)); err != nil {
					t.Fatal(err)
				}
				if got := mustIncident(t, st, id); got.State != types.StateEvaluating || r.isInFlight(id) {
					t.Fatalf("reevaluation started another step: %s", got.State)
				}
			case "paused":
				r.gate.Pause()
			case "node-paused":
				n, err := st.GetNode(ctx, "n1")
				if err != nil {
					t.Fatal(err)
				}
				n.Paused = true
				if err := st.UpsertNode(ctx, n); err != nil {
					t.Fatal(err)
				}
			case "dry-run":
				cfg := *r.runtime.Load()
				limits := *cfg.SafetyLimits
				limits.DryRun = true
				cfg.SafetyLimits = &limits
				if err := r.InstallRuntimeConfig(cfg); err != nil {
					t.Fatal(err)
				}
			case "approval":
				r.SetEngine(modeEngine(t, recoverymode.Approval, nil))
			case "digest":
				kube := fake.NewSimpleClientset()
				r.ConfigurePublishedConfig(kube.CoreV1().ConfigMaps("kube-neuron"), "kn")
				loadDigest(t, r, "before")
				publishDigest(t, kube, "after")
			}
			r.sweepRemoveFirst(ctx)
			want := 0
			if name == "eks" || name == "aks" || name == "recover-first" {
				want = 1
			}
			if p.reads != 1 || p.deletes != want {
				t.Fatalf("reads=%d deletes=%d want deletes=%d", p.reads, p.deletes, want)
			}
			if name == "recover-first" {
				r.sweepRemoveFirst(ctx)
				if err := r.advanceEvaluating(ctx, mustIncident(t, st, id)); err != nil {
					t.Fatal(err)
				}
				got := mustIncident(t, st, id)
				if got.State != types.StateVerifying || got.RemoveFirst.Open() || p.deletes != 1 {
					t.Fatalf("state=%s open=%v deletes=%d", got.State, got.RemoveFirst.Open(), p.deletes)
				}
			}
			if name == "lost-owner" {
				got := mustIncident(t, st, id)
				if got.State != types.StateNeedsHuman || !strings.Contains(got.RemoveFirst.Reason, "This incident is no longer the one handling the original node, so the removal was not repeated.") {
					t.Fatalf("unexpected ownership handoff: %s %+v", got.State, got.RemoveFirst)
				}
			}
		})
	}
}

// listedAfterRestart is a remove-first delete recorded by a step that a
// restart ended, with the machine still listed and this incident owning
// the node.
func listedAfterRestart(t *testing.T) (*Controller, *sqlite.Store, *retryCountingPlatform, string) {
	t.Helper()
	p := &retryCountingPlatform{plannedPlatform: newPlannedPlatform(), state: removefirst.Listed, stays: true}
	c, st := plannedFixture(t, p.plannedPlatform)
	id := prepareListedDelete(t, c, st)
	return restartWith(t, c, st, p), st, p, id
}

func prepareListedDelete(t *testing.T, c *Controller, st failoverStore) string {
	t.Helper()
	return prepareDeleteRepeat(t, c, st, "n1", "train", recoverymode.RemoveFirst)
}

func prepareDeleteRepeat(t *testing.T, c *Controller, st failoverStore, node, pool string, order recoverymode.Strategy) string {
	t.Helper()
	id := openOn(t, c, node)
	ctx := t.Context()
	inc := mustIncident(t, st, id)
	inc.State, inc.StepIndex, inc.Playbook = types.StateExecuting, 2, "cloud-replace"
	if order == recoverymode.AddFirst {
		now := time.Now()
		inc.Successor = &types.SuccessorRecord{
			Successor: cloud.Successor{
				Operation: successorOperation(inc), Instance: inc.CloudIdentity.InstanceID,
				Pool: pool, Phase: cloud.SuccessorCreated,
			},
			ReadyAt: &now, Node: "new-" + node, NodeUID: "new-uid-" + node,
		}
	}
	if err := st.UpdateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	inc = mustIncident(t, st, id)
	pin := *inc.CloudIdentity
	if err := st.WithTx(ctx, func(tx store.Tx) error {
		_, err := tx.ClaimNodeRemediation(ctx, pin.Node, pin.NodeUID, id, time.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var err error
	if order == recoverymode.AddFirst {
		err = c.claimSuccessorDelete(ctx, inc, pin)
	} else {
		err = c.claimDeleteIntent(ctx, inc, pin, pool, pin.InstanceID, "")
	}
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// untouchedSince moves the first untouched reading of the incident's
// recorded remove-first delete d into the past, keeping its repeats.
func untouchedSince(t *testing.T, c *Controller, st *sqlite.Store, id string, d time.Duration) {
	t.Helper()
	key := "remove-first/" + id + "/" + mustIncident(t, st, id).RemoveFirst.Operation
	read, _ := c.untouched.Load(key)
	seen, _ := read.(untouchedDelete)
	seen.since = time.Now().Add(-d)
	c.untouched.Store(key, seen)
}

// A recorded delete the cloud still lists is sent again only once the
// machine has read untouched for a while, each repeat waiting twice as long
// as the one before, and each is recorded before it is sent.
func TestRemoveFirstDeleteRepeatIsRecordedAndPaced(t *testing.T) {
	r, st, p, id := listedAfterRestart(t)
	ctx := t.Context()
	repeats := func(want int) {
		t.Helper()
		entries := trail(t, st, id)
		var n int
		for _, e := range entries {
			if e.Action == deleteRepeatAction {
				n++
			}
		}
		if p.deletes != want || n != want {
			t.Fatalf("deletes=%d recorded=%d, want %d each%s", p.deletes, n, want, dump(entries))
		}
	}
	for range 3 {
		r.sweepRemoveFirst(ctx)
	}
	repeats(0)
	untouchedSince(t, r, st, id, untouchedBeforeRepeat+10*time.Second)
	r.sweepRemoveFirst(ctx)
	repeats(1)
	r.sweepRemoveFirst(ctx)
	untouchedSince(t, r, st, id, untouchedBeforeRepeat+10*time.Second)
	r.sweepRemoveFirst(ctx)
	repeats(1)
	untouchedSince(t, r, st, id, 2*untouchedBeforeRepeat+10*time.Second)
	r.sweepRemoveFirst(ctx)
	repeats(2)

	// A reading that is not untouched starts the wait over.
	untouchedSince(t, r, st, id, 4*untouchedBeforeRepeat+10*time.Second)
	p.state = removefirst.Deleting
	r.sweepRemoveFirst(ctx)
	p.state = removefirst.Listed
	r.sweepRemoveFirst(ctx)
	repeats(2)
	if got := mustIncident(t, st, id); !got.RemoveFirst.Open() || got.State != types.StateExecuting {
		t.Fatalf("state=%s record=%+v, want it open while the cloud lists the machine", got.State, got.RemoveFirst)
	}
}

// A removal left open by an incident that has ended, as one superseded when
// a later rung found its node registered again, or one whose approval
// expired, is handed to an operator an hour after it was planned without
// moving the incident out of its state. The node stays claimed until the
// settlement, which releases it.
func TestRemoveFirstOfAnEndedIncidentWaitsForAnOperator(t *testing.T) {
	for _, tc := range []struct {
		state types.IncidentState
		end   func(t *testing.T, r *Controller, st *sqlite.Store, p *retryCountingPlatform, id string)
	}{
		{types.StateSuperseded, func(t *testing.T, r *Controller, st *sqlite.Store, p *retryCountingPlatform, id string) {
			ctx := t.Context()
			inc := mustIncident(t, st, id)
			inc.State, inc.StepIndex, inc.Attempt = types.StateEvaluating, 0, 1
			if err := st.UpdateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			p.registerAgain("n1")
			r.reconcile(ctx)
			waitStepDone(t, r, id)
		}},
		{types.StateExpired, func(t *testing.T, _ *Controller, st *sqlite.Store, _ *retryCountingPlatform, id string) {
			inc := mustIncident(t, st, id)
			inc.State = types.StateExpired
			if err := st.UpdateIncident(t.Context(), inc); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(string(tc.state), func(t *testing.T) {
			r, st, p, id := listedAfterRestart(t)
			ctx := t.Context()
			tc.end(t, r, st, p, id)
			inc := mustIncident(t, st, id)
			if inc.State != tc.state || !inc.RemoveFirst.Open() {
				t.Fatalf("state=%s record=%+v, want %s with its removal open", inc.State, inc.RemoveFirst, tc.state)
			}
			inc.RemoveFirst.PlannedAt = inc.RemoveFirst.PlannedAt.Add(-2 * removeFirstDeadline)
			if err := st.UpdateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			if err := r.sweepTargetedDelete(ctx, mustIncident(t, st, id)); err != nil {
				t.Fatal(err)
			}
			got := mustIncident(t, st, id)
			entries := trail(t, st, id)
			if got.State != tc.state || got.RemoveFirst.Open() || got.RemoveFirst.Outcome != types.RemoveFirstNeedsOperator ||
				!strings.Contains(got.RemoveFirst.Reason, settlementCommand(id)) {
				t.Fatalf("state=%s record=%+v%s", got.State, got.RemoveFirst, dump(entries))
			}
			if !auditHas(entries, "remove-first-needs-operator", settlementCommand(id)) {
				t.Fatalf("no remove-first-needs-operator entry with the settlement command%s", dump(entries))
			}
			if s := got.PendingCloudSettlement(); s == nil || s.Command != settlementCommand(id) {
				t.Fatalf("pending settlement = %+v, want the settlement command", s)
			}
			pin := got.RemoveFirst.DeleteTarget
			owner := func() string {
				t.Helper()
				var owner string
				if err := st.WithTx(ctx, func(tx store.Tx) error {
					var err error
					owner, err = tx.NodeRemediationOwner(ctx, pin.Node, pin.NodeUID)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				return owner
			}
			if o := owner(); o != id {
				t.Fatalf("owner=%q before the settlement, want the node still claimed by %s", o, id)
			}
			if _, _, err := r.ResolveSettledCloudOperation(ctx, id, "alice", "machine checked", 0, "settle"); err != nil {
				t.Fatal(err)
			}
			if got, o := mustIncident(t, st, id), owner(); got.State != tc.state || got.RemoveFirst.Outcome != settledByOperator || o != "" {
				t.Fatalf("state=%s outcome=%s owner=%q", got.State, got.RemoveFirst.Outcome, o)
			}
		})
	}
}

// repeatRefusingStore fails the row that records a repeated delete.
type repeatRefusingStore struct{ *sqlite.Store }

func (s repeatRefusingStore) WithTx(ctx context.Context, fn func(store.Tx) error) error {
	return s.Store.WithTx(ctx, func(tx store.Tx) error { return fn(repeatRefusingTx{tx}) })
}

type repeatRefusingTx struct{ store.Tx }

func (tx repeatRefusingTx) AppendAudit(ctx context.Context, e *types.AuditEntry) error {
	if e.Action == deleteRepeatAction {
		return errors.New("store unavailable")
	}
	return tx.Tx.AppendAudit(ctx, e)
}

// A repeat that cannot be recorded is not sent; it is sent on a later pass
// once it can be.
func TestRemoveFirstDeleteRepeatNotRecordedIsNotSent(t *testing.T) {
	r, st, p, id := listedAfterRestart(t)
	ctx := t.Context()
	repeatDue(t, r, st, id)
	r.store = repeatRefusingStore{st}
	r.sweepRemoveFirst(ctx)
	if p.deletes != 0 {
		t.Fatalf("deletes=%d, want none without the record", p.deletes)
	}
	r.store = st
	r.sweepRemoveFirst(ctx)
	if p.deletes != 1 {
		t.Fatalf("deletes=%d, want the repeat sent once it is recorded", p.deletes)
	}
}

// A provider that sends no delete again, as on a GKE pool under the cluster
// autoscaler, can still read the recorded machine as deleted after a
// restart: the record ends confirmed with no second delete, and the step
// goes on to verification.
func TestRestartReadsTheRecordedMachineDeleted(t *testing.T) {
	p := &retryCountingPlatform{plannedPlatform: newPlannedPlatform(), state: removefirst.Deleted}
	c, st := plannedFixture(t, p.plannedPlatform)
	id := openOn(t, c, "n1")
	ctx := t.Context()
	inc := mustIncident(t, st, id)
	inc.State, inc.StepIndex, inc.Playbook = types.StateExecuting, 2, "cloud-replace"
	if err := st.UpdateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	inc = mustIncident(t, st, id)
	pin := *inc.CloudIdentity
	if err := st.WithTx(ctx, func(tx store.Tx) error {
		_, err := tx.ClaimNodeRemediation(ctx, pin.Node, pin.NodeUID, id, time.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.claimDeleteIntent(ctx, inc, pin, "train", "gke-train-a-0001", ""); err != nil {
		t.Fatal(err)
	}
	r := restartWith(t, c, st, p)
	if err := r.recoverOrphanedExecution(ctx, mustIncident(t, st, id)); err != nil {
		t.Fatal(err)
	}
	r.sweepRemoveFirst(ctx)
	if err := r.advanceEvaluating(ctx, mustIncident(t, st, id)); err != nil {
		t.Fatal(err)
	}
	got := mustIncident(t, st, id)
	if got.State != types.StateVerifying || got.RemoveFirst.Open() || got.RemoveFirst.Outcome != types.RemoveFirstDeleteConfirmed || p.deletes != 0 {
		t.Fatalf("state=%s record=%+v deletes=%d", got.State, got.RemoveFirst, p.deletes)
	}
}

func TestConfirmedDeleteAdvancesReevaluatedStep(t *testing.T) {
	p := newPlannedPlatform()
	c, st := plannedFixture(t, p)
	id := openOn(t, c, "n1")
	inc := mustIncident(t, st, id)
	inc.Playbook, inc.StepIndex, inc.State = "cloud-replace", 2, types.StateEvaluating
	ctx := t.Context()
	if err := st.UpdateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	inc = mustIncident(t, st, id)
	if err := c.claimDeleteIntent(ctx, inc, *inc.CloudIdentity, "train", "machine", ""); err != nil {
		t.Fatal(err)
	}
	if err := c.endRemoveFirst(ctx, inc, types.RemoveFirstDeleteConfirmed, ""); err != nil {
		t.Fatal(err)
	}
	r := restartWith(t, c, st, p)
	if err := r.advanceEvaluating(ctx, mustIncident(t, st, id)); err != nil {
		t.Fatal(err)
	}
	got := mustIncident(t, st, id)
	if got.State != types.StateVerifying || got.StepIndex != 3 || !auditHas(trail(t, st, id), "recover-confirmed-delete", "confirmed after restart") {
		t.Fatalf("state=%s index=%d %s", got.State, got.StepIndex, dump(trail(t, st, id)))
	}
}

// A GKE plan restored before the restart finishes the re-evaluated step: its
// node is gone and is not admitted again.
func TestRestoredPlanAdvancesReevaluatedStep(t *testing.T) {
	p := newPlannedPlatform()
	c, st := plannedFixture(t, p)
	id := openOn(t, c, "n1")
	inc := mustIncident(t, st, id)
	inc.Playbook, inc.StepIndex, inc.State = "cloud-replace", 2, types.StateEvaluating
	ctx := t.Context()
	if err := st.UpdateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	inc = mustIncident(t, st, id)
	plan, err := p.PlanRemoveFirst(ctx, *inc.CloudIdentity, successorOperation(inc))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.claimRemoveFirst(ctx, inc, plan); err != nil {
		t.Fatal(err)
	}
	if err := c.endRemoveFirst(ctx, inc, types.RemoveFirstRestored, finalStateEvidence); err != nil {
		t.Fatal(err)
	}
	r := restartWith(t, c, st, p)
	if err := r.advanceEvaluating(ctx, mustIncident(t, st, id)); err != nil {
		t.Fatal(err)
	}
	got := mustIncident(t, st, id)
	if got.State != types.StateVerifying || got.StepIndex != 3 || !auditHas(trail(t, st, id), "recover-restored-plan", "node pool gpu set back to its size") {
		t.Fatalf("state=%s index=%d %s", got.State, got.StepIndex, dump(trail(t, st, id)))
	}
	if len(p.deletes) != 0 || p.resizes["gpu"] != 0 {
		t.Fatalf("deletes=%v resizes=%v", p.deletes, p.resizes)
	}
	// Verification looks for the node that replaced it, not for the step's
	// lost outcome.
	if found, err := r.findCloudReplacement(ctx, got); err != nil || found == nil {
		t.Fatalf("the restored plan is not a replacement to verify: %v", err)
	}
}

func TestRefusedDeleteSettlesOnlyWithOriginalTarget(t *testing.T) {
	for _, state := range []removefirst.Observation{removefirst.SameMachine, removefirst.Listed, removefirst.Unknown} {
		t.Run(string(state), func(t *testing.T) {
			ctx := t.Context()
			p := &retryCountingPlatform{plannedPlatform: newPlannedPlatform(), state: state}
			c, st := plannedFixture(t, p.plannedPlatform)
			id := openOn(t, c, "n1")
			inc := mustIncident(t, st, id)
			if err := c.claimDeleteIntent(ctx, inc, *inc.CloudIdentity, "gpu", "old", ""); err != nil {
				t.Fatal(err)
			}
			c.platform = p
			if err := c.settleRefusedDelete(ctx, inc, removefirst.ErrRefused); err != nil {
				t.Fatal(err)
			}
			rec := mustIncident(t, st, id).RemoveFirst
			if state == removefirst.Listed && rec.Reason != "The cloud provider refused to remove machine old from pool gpu. The machine is still in the pool." {
				t.Fatal(rec.Reason)
			}
			wantOpen := state == removefirst.Unknown
			if p.reads != 1 || rec.Open() != wantOpen || (!wantOpen && rec.Outcome != types.RemoveFirstNotStarted) {
				t.Fatalf("reads=%d record=%+v", p.reads, rec)
			}
			other := *inc
			other.ID = "another-incident"
			err := st.WithTx(ctx, func(tx store.Tx) error { return poolPlanOpen(ctx, tx, &other, rec) })
			if wantOpen && !errors.Is(err, errPoolPlanOpen) || !wantOpen && err != nil {
				t.Fatalf("second incident pool check: %v", err)
			}
		})
	}
}

func TestRemoveFirstUnavailableLogsRecheckCause(t *testing.T) {
	const cause = "provider-recheck-diagnostic"
	p := newPlannedPlatform()
	p.recheckErr = fmt.Errorf("%w: %s", cloud.ErrRemoveFirstUnavailable, cause)
	c, st := plannedFixture(t, p)
	logs := &jsonLog{}
	c.log = logs.logger()
	id := openOn(t, c, "n1")
	inc := waitSettled(t, c, st, id, planEnded)
	// The step writes its own rows after the plan has ended.
	waitStepDone(t, c, id)
	if inc.RemoveFirst.Outcome != types.RemoveFirstNotStarted {
		t.Fatalf("unexpected plan outcome %s", inc.RemoveFirst.Outcome)
	}
	logs.requireStepCause(t, id, "replace", cause)
	requireLoggedCause(t, logs, "remove-first plan unavailable", id, p.recheckErr.Error())
	for _, row := range trail(t, st, id) {
		if strings.Contains(row.Result, cause) || strings.Contains(fmt.Sprint(row.Params), cause) {
			t.Fatal("provider response copied into remove-first audit")
		}
	}
}

// Warm the publication read of the pass. A repeat must ask again after
// the platform has checked the target.
func repeatPublication(t *testing.T, c *Controller, id string) *fake.Clientset {
	t.Helper()
	kube := fake.NewSimpleClientset()
	c.ConfigurePublishedConfig(kube.CoreV1().ConfigMaps("kube-neuron"), "kn")
	loadDigest(t, c, "automatic")
	publishDigest(t, kube, "automatic")
	c.facts.begin()
	t.Cleanup(c.facts.end)
	if held, _, _ := c.unloadedConfig(t.Context(), id, "replace", c.facts.current()); held != "" {
		t.Fatal(held)
	}
	return kube
}

type repeatCheck struct {
	*retryCountingPlatform
	check func() error
}

func (p repeatCheck) RetryPinnedDelete(ctx context.Context, pin cloud.NodeIdentity, pool, machine string, g removefirst.Grow, state removefirst.Observation, record func() error) error {
	if err := p.check(); err != nil {
		return err
	}
	return p.retryCountingPlatform.RetryPinnedDelete(ctx, pin, pool, machine, g, state, record)
}

func TestRemoveFirstRepeatChecksBeforeRecording(t *testing.T) {
	for _, name := range []string{"publication changed", "publication unread", "target unread"} {
		t.Run(name, func(t *testing.T) {
			c, st, p, id := listedAfterRestart(t)
			kube := repeatPublication(t, c, id)
			ctx := t.Context()
			checked := false
			c.platform = repeatCheck{p, func() error {
				checked = true
				switch name {
				case "target unread":
					return errors.New("cannot confirm the machine")
				case "publication unread":
					c.ConfigurePublishedConfig(fake.NewSimpleClientset().CoreV1().ConfigMaps("kube-neuron"), "kn")
				default:
					publishDigest(t, kube, "paused")
				}
				return nil
			}}
			repeatDue(t, c, st, id)
			c.sweepRemoveFirst(ctx)
			if !checked || p.deletes != 0 || auditHas(trail(t, st, id), deleteRepeatAction, "") {
				t.Fatalf("checked=%t deletes=%d%s", checked, p.deletes, dump(trail(t, st, id)))
			}
			// A withheld repeat does not restart the wait.
			c.platform = p
			c.ConfigurePublishedConfig(kube.CoreV1().ConfigMaps("kube-neuron"), "kn")
			publishDigest(t, kube, "automatic")
			c.sweepRemoveFirst(ctx)
			if p.deletes != 1 || !auditHas(trail(t, st, id), deleteRepeatAction, "") {
				t.Fatalf("deletes=%d after release%s", p.deletes, dump(trail(t, st, id)))
			}
		})
	}
}

func TestChangedTargetBeforeRepeatRecord(t *testing.T) {
	c, st, p, id := listedAfterRestart(t)
	c.platform = repeatCheck{p, func() error { return removefirst.ErrTargetChanged }}
	repeatDue(t, c, st, id)
	c.sweepRemoveFirst(t.Context())
	got := mustIncident(t, st, id)
	if got.State != types.StateNeedsHuman || got.RemoveFirst.Open() || !strings.Contains(got.RemoveFirst.Reason, aksTargetChanged) ||
		p.deletes != 0 || auditHas(trail(t, st, id), deleteRepeatAction, "") {
		t.Fatalf("deletes %d state %s record %+v", p.deletes, got.State, got.RemoveFirst)
	}
}
