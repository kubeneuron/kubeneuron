// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// atPlanPlatform runs at when the replacement step asks for its plan, after
// the preflight and the cordon.
type atPlanPlatform struct {
	*plannedPlatform
	at func()
}

func (p *atPlanPlatform) PlanRemoveFirst(ctx context.Context, pin cloud.NodeIdentity, op string) (cloud.RemoveFirstPlan, error) {
	p.at()
	return p.plannedPlatform.PlanRemoveFirst(ctx, pin, op)
}

// atSizePlatform runs at whenever the pool's recorded size is asked for.
type atSizePlatform struct {
	*sizedPlatform
	at func()
}

func (p *atSizePlatform) RecordsPoolSize() bool {
	p.at()
	return true
}

// A refusal of the replacement step that KubeNeuron worded itself is in the
// details of the failed step; everything around it, and every other error,
// is not. Each case runs the incident to its end.
func TestFailedReplacementShowsOnlyOwnReason(t *testing.T) {
	const reason = "node pool gpu has 3 of 4 nodes"
	const fixed = "the node's pool cannot replace the node by removing it first"
	restriction := &removefirst.PoolRestriction{Reason: reason}
	for name, text := range poisonedText {
		for where, refuse := range map[string]func(*plannedPlatform, error){
			"plan":   func(p *plannedPlatform, err error) { p.planErr = err },
			"delete": func(p *plannedPlatform, err error) { p.recheckErr = err },
		} {
			for kind, tc := range map[string]struct {
				err    error
				detail string
			}{
				"own reason":               {restriction, restriction.Error()},
				"own reason, wrapped":      {fmt.Errorf("instance %s: %w", text, restriction), restriction.Error()},
				"own reason, joined":       {errors.Join(errors.New(text), restriction), restriction.Error()},
				"unavailable, not ours":    {fmt.Errorf("%w: %s", cloud.ErrRemoveFirstUnavailable, text), fixed},
				"needs operator, not ours": {fmt.Errorf("%w: %s", cloud.ErrNeedsOperator, text), ""},
				"provider error":           {errors.New(text), ""},
			} {
				t.Run(name+"/"+where+"/"+kind, func(t *testing.T) {
					p := newPlannedPlatform()
					refuse(p, tc.err)
					c, st, notifier := successorFixture(t, "automatic", p.successorPlatform, "remove-first")
					c.platform = p
					logs := &jsonLog{}
					c.log = logs.logger()
					id := openOn(t, c, "n1")
					waitSettled(t, c, st, id, haltedAfterFailedStep(t, st))
					entries := trail(t, st, id)
					detail := failedDetail(t, entries)
					if tc.detail != "" && detail != tc.detail {
						t.Errorf("detail %q, want %q", detail, tc.detail)
					}
					if tc.detail == "" && (detail == "" || strings.Contains(detail, reason)) {
						t.Errorf("detail %q, want a fixed text", detail)
					}
					if !strings.Contains(logs.String(), poison) && kind != "own reason" {
						t.Errorf("the log does not have the error")
					}
					for _, e := range types.WithholdDetails(entries) {
						if strings.Contains(fmt.Sprint(e.Result, e.Params), reason) {
							t.Errorf("a reader without the diagnostics permission gets the reason: %+v", e)
						}
					}
					requireCleanChannels(t, notifier, st, id, false)
				})
			}
		}
	}
}

// haltedAfterFailedStep waits for the failed step's row too: a step that
// hands the replacement over halts the incident before its row is written.
func haltedAfterFailedStep(t *testing.T, st *sqlite.Store) func(*types.Incident) bool {
	return func(i *types.Incident) bool {
		return i.State.Halted() && slices.ContainsFunc(trail(t, st, i.ID), failedStepRow)
	}
}

func failedStepRow(e *types.AuditEntry) bool {
	return strings.HasPrefix(e.Result, types.FailedStepPrefix)
}

// failedDetail is the detail of the failed step's row.
func failedDetail(t *testing.T, entries []*types.AuditEntry) string {
	t.Helper()
	i := slices.IndexFunc(entries, failedStepRow)
	if i < 0 {
		t.Fatalf("no failed step%s", dump(entries))
	}
	return entries[i].Params[types.AuditDetailParam]
}

// A pool that another replacement left for an operator between the preflight
// and the step names that incident and the command.
func TestFailedReplacementNamesTheHeldPool(t *testing.T) {
	p := newPlannedPlatform()
	c, st := plannedFixture(t, p)
	hook := &atPlanPlatform{plannedPlatform: p}
	// The other incident is stored once, as it was left: a pass that runs
	// next to the step could change it between two writes.
	elsewhere, other := plannedFixture(t, newPlannedPlatform())
	held := leaveForOperator(t, elsewhere, other, "n3", "gpu")
	var once sync.Once
	hook.at = func() {
		once.Do(func() {
			if err := st.CreateIncident(context.Background(), held); err != nil {
				t.Error(err)
			}
		})
	}
	c.platform = hook
	id := openOn(t, c, "n1")
	waitSettled(t, c, st, id, haltedAfterFailedStep(t, st))
	want := poolWaitsForOperator("gpu", held) + "; this repair is refused until then"
	if got := failedDetail(t, trail(t, st, id)); got != want || !strings.Contains(got, settlementCommand(held.ID)) {
		t.Fatalf("detail %q, want %q", got, want)
	}
}

// requireWaitOnlyInDetail checks that a failed step that waited for incident
// other names it in the row's detail only: not in the row's result, in the
// escalation message or in the hand-over at the end of the ladder.
func requireWaitOnlyInDetail(t *testing.T, err error, other string) {
	t.Helper()
	f := errorFailure("step platform.replace_node failed", err, "")
	if !strings.Contains(f.auditDetail, other) || !strings.Contains(stepFailureDetail(err), other) {
		t.Errorf("the detail does not name %s: %q", other, f.auditDetail)
	}
	for where, text := range map[string]string{
		"result": failedStepResult(err), "escalation": f.withDetails("current"), "hand-over": f.mutationOutcome,
	} {
		if strings.Contains(text, other) || strings.Contains(text, "node pool") {
			t.Errorf("the %s shows the wait: %q", where, text)
		}
	}
	if f.mutationOutcome != "" {
		t.Errorf("the wait is handed over as a refusal: %q", f.mutationOutcome)
	}
}

// A step that ends while it waits for another replacement of its pool names
// that replacement.
func TestStepReasonOfAWait(t *testing.T) {
	p := newPlannedPlatform()
	c, st := plannedFixture(t, p)
	other := leaveForOperator(t, c, st, "n3", "gpu")
	other.RemoveFirst.Outcome, other.RemoveFirst.EndedAt, other.RemoveFirst.Reason = "", nil, ""
	if err := st.UpdateIncident(t.Context(), other); err != nil {
		t.Fatal(err)
	}
	next := mustIncident(t, st, openOn(t, c, "n1"))
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	_, _, err := c.replaceRemoveFirst(ctx, next, p, *next.CloudIdentity)
	want := errPoolPlanOpen.Error() + ": incident " + other.ID + " is still setting node pool gpu back to its size (operation " + other.RemoveFirst.Operation + "); waiting"
	if !errors.Is(err, errPoolPlanOpen) || errors.Is(err, errPoolHeldForOperator) || stepFailureDetail(err) != want {
		t.Fatalf("detail %q of %v, want %q", stepFailureDetail(err), err, want)
	}

	requireWaitOnlyInDetail(t, err, other.ID)

	// The step ends during a read after the first wait: the wait stays its
	// reason, unless that read has a reason of its own.
	refusal := &removefirst.PoolRestriction{Reason: "node pool gpu has 3 of 4 nodes"}
	for name, tc := range map[string]struct {
		planErr error
		want    string
	}{
		"while the plan is recorded": {nil, want},
		"while the plan is made":     {fmt.Errorf("list nodes: %w", context.Canceled), want},
		"with a refusal":             {refusal, refusal.Error()},
		"with a joined refusal":      {errors.Join(context.Canceled, refusal), refusal.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			ending, end := context.WithCancel(t.Context())
			defer end()
			plans := 0
			hook := &atPlanPlatform{plannedPlatform: newPlannedPlatform()}
			hook.at = func() {
				if plans++; plans == 2 {
					end()
					hook.planErr = tc.planErr
				}
			}
			_, _, err := c.replaceRemoveFirst(ending, next, hook, *next.CloudIdentity)
			if got := stepFailureDetail(err); got != tc.want || plans != 2 {
				t.Fatalf("detail %q of %v after %d plans, want %q", got, err, plans, tc.want)
			}
		})
	}

	sized := newSizedPlatform()
	c, st, _ = sizedFixture(t, sized, "remove-first")
	other = leaveForOperator(t, c, st, "n3", "train")
	other.RemoveFirst.Outcome, other.RemoveFirst.EndedAt, other.RemoveFirst.Reason = "", nil, ""
	if err := st.UpdateIncident(t.Context(), other); err != nil {
		t.Fatal(err)
	}
	next = mustIncident(t, st, openOn(t, c, "n1"))
	ending, end := context.WithCancel(t.Context())
	defer end()
	reads := 0
	again := &atSizePlatform{sizedPlatform: sized, at: func() {
		if reads++; reads == 2 {
			end()
		}
	}}
	c.platform = again
	_, _, err = c.replaceRemoveFirst(ending, next, again, *next.CloudIdentity)
	if got := stepFailureDetail(err); !errors.Is(err, errPoolPlanOpen) || !strings.Contains(got, other.ID) || reads != 2 {
		t.Fatalf("detail %q of %v after %d reads, want the wait for %s", got, err, reads, other.ID)
	}

	sized = newSizedPlatform()
	c, st, _ = sizedFixture(t, sized, "remove-first")
	sizeOpen(t, st, sized, "inc-1", "n2", time.Minute)
	waits := keptIncident(types.StateExecuting, "", "", "")
	waits.ID, waits.Successor = "inc-2", nil
	if err := st.CreateIncident(t.Context(), waits); err != nil {
		t.Fatal(err)
	}
	short, stop := context.WithTimeout(t.Context(), 2*time.Second)
	defer stop()
	err = fmt.Errorf("platform.replace_node: %w", c.awaitPoolSize(short, waits))
	want = errPoolSizeOpen.Error() + ": node pool train waits until its size is recorded with GKE after the replacement of incident inc-1"
	if got := stepFailureDetail(err); !errors.Is(err, errPoolSizeOpen) || !strings.HasPrefix(got, want) {
		t.Fatalf("detail %q, want %q", got, want)
	}
	requireWaitOnlyInDetail(t, err, "inc-1")
}

var _ platform.PlannedRemoveFirstRecycler = (*atPlanPlatform)(nil)

// A pool that changed before the delete is handed over in its own words, in
// the notification, the record and the audit trail: no delete was sent and no
// size was to be set back. The reason with its names is in the log only.
func TestPoolChangedBeforeTheDeleteIsHandedOverAsSuch(t *testing.T) {
	const what = "Pool gpu changed while the machine that KubeNeuron was replacing was still in it. KubeNeuron sends no further request to delete that machine and does not change the size of the pool."
	for name, text := range poisonedText {
		t.Run(name, func(t *testing.T) {
			p := newPlannedPlatform()
			p.beforeDelete = errors.Join(removefirst.ErrChangedBeforeDelete, fmt.Errorf("%s: %w", text, cloud.ErrNeedsOperator))
			c, st, notifier := successorFixture(t, "automatic", p.successorPlatform, "remove-first")
			c.platform = p
			logs := &jsonLog{}
			c.log = logs.logger()
			id := openOn(t, c, "n1")
			inc := waitSettled(t, c, st, id, planEnded)
			if inc.State != types.StateNeedsHuman || !strings.HasPrefix(inc.RemoveFirst.Reason, what) || strings.Contains(inc.RemoveFirst.Reason, "could not safely restore") {
				t.Errorf("%s, reason %q", inc.State, inc.RemoveFirst.Reason)
			}
			if !auditHas(trail(t, st, id), "remove-first-needs-operator", what) {
				t.Errorf("the trail does not say it%s", dump(trail(t, st, id)))
			}
			told := 0
			notifier.mu.Lock()
			events := slices.Clone(notifier.events)
			notifier.mu.Unlock()
			for _, e := range events {
				if strings.Contains(e.Message, what) {
					told++
				}
			}
			if told != 1 {
				t.Errorf("%d notifications say it, want 1", told)
			}
			if len(p.deletes) != 0 || len(p.resizes) != 0 {
				t.Errorf("deletes %v, resizes %v", p.deletes, p.resizes)
			}
			if !strings.Contains(logs.String(), poison) {
				t.Error("the log does not have the error")
			}
			requireCleanChannels(t, notifier, st, id, false)
		})
	}
}
