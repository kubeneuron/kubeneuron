// SPDX-License-Identifier: Apache-2.0

package gcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/resizediff"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const removeFirstOp = "inc-1-a1"

// restarted is the plan as a restarted controller reads it back from the
// store, continued by a new provider.
func restarted(t *testing.T, f *fakeGKE, plan cloud.RemoveFirstPlan) (*Provider, cloud.RemoveFirstPlan) {
	t.Helper()
	raw, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	var back cloud.RemoveFirstPlan
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	return testProvider(f), back
}

func planRemoveFirst(t *testing.T, f *fakeGKE) cloud.RemoveFirstPlan {
	t.Helper()
	plan, err := testProvider(f).PlanRemoveFirst(t.Context(), testInstance(1), removeFirstOp)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Phase != cloud.RemoveFirstPlanned || len(f.calls) != 0 {
		t.Fatalf("plan %+v wrote %q", plan, f.calls)
	}
	return plan
}

// waits continues the plan once, as after a restart, and wants the plan as it
// was, with the reason why nothing was sent.
func waits(t *testing.T, f *fakeGKE, plan cloud.RemoveFirstPlan) cloud.RemoveFirstPlan {
	t.Helper()
	calls := len(f.calls)
	p, plan := restarted(t, f, plan)
	delete(plan.State, types.RemoveFirstDeleteWaitsFor) // as the controller does
	next, err := p.ContinueRemoveFirst(t.Context(), plan)
	if err != nil || !reflect.DeepEqual(next, removefirst.WaitForPool(plan)) || len(f.calls) != calls {
		t.Fatalf("%+v, %v, calls %q, want the plan %+v to wait for the pool", next, err, f.calls, plan)
	}
	return next
}

// step continues the plan once, as after a restart, and wants the phase.
func step(t *testing.T, f *fakeGKE, plan cloud.RemoveFirstPlan, want cloud.RemoveFirstPhase) cloud.RemoveFirstPlan {
	t.Helper()
	p, plan := restarted(t, f, plan)
	next, err := p.ContinueRemoveFirst(t.Context(), plan)
	if err != nil {
		t.Fatalf("continue from %q: %v", plan.Phase, err)
	}
	if next.Phase != want {
		t.Fatalf("phase %q from %q, want %q", next.Phase, plan.Phase, want)
	}
	return next
}

// resize continues a plan whose instance is gone through the resize: the
// first step only returns resizing, for the caller to record, and sends
// nothing; the second sends it.
func resize(t *testing.T, f *fakeGKE, plan cloud.RemoveFirstPlan) cloud.RemoveFirstPlan {
	t.Helper()
	calls := len(f.calls)
	plan = step(t, f, plan, cloud.RemoveFirstResizing)
	if len(f.calls) != calls || plan.State[stateOperation] != "" {
		t.Fatalf("the step to resizing called %q", f.calls[calls:])
	}
	plan = step(t, f, plan, cloud.RemoveFirstResizing)
	if plan.State[stateOperation] == "" || plan.State[stateOperationLocation] != testLocation {
		t.Fatalf("resize not recorded: %v", plan.State)
	}
	return plan
}

func sizes(f *fakeGKE) []int32 {
	var out []int32
	for _, g := range f.groups {
		out = append(out, g.target)
	}
	return out
}

// The instance is deleted by name, then the pool is set back to its size;
// every phase is continued by a restarted provider from the recorded plan.
func TestRemoveFirstDeletesThenRestoresTheSize(t *testing.T) {
	f := newFakeGKE(3)
	plan := planRemoveFirst(t, f)
	if plan.State[stateSize] != "3" || !strings.Contains(plan.Restore, "--node-pool gpu --num-nodes 3 --location us-central1") {
		t.Fatalf("plan %+v", plan)
	}
	plan = step(t, f, plan, cloud.RemoveFirstDeleting)
	if len(f.calls) != 0 {
		t.Fatalf("the step to deleting called %q", f.calls)
	}
	plan = step(t, f, plan, cloud.RemoveFirstDeleting)
	if !slices.Equal(f.calls, []string{"delete " + testZone + " " + testName(testZone, 1)}) {
		t.Fatalf("calls %q", f.calls)
	}
	plan = resize(t, f, plan)
	if f.calls[len(f.calls)-1] != "setSize gpu 3" || plan.State[stateOperation] == "" {
		t.Fatalf("calls %q state %v", f.calls, plan.State)
	}
	plan = step(t, f, plan, cloud.RemoveFirstDone)
	step(t, f, plan, cloud.RemoveFirstDone)
	if len(f.calls) != 2 || f.groups[0].target != 3 {
		t.Fatalf("calls %q target %d", f.calls, f.groups[0].target)
	}
}

// A pool across zones of the same size is restored in the zone that lost
// the instance; the other zones stay as they are.
func TestRemoveFirstAcrossEqualZones(t *testing.T) {
	f := newFakeGKE(2, testZone, "us-central1-b")
	if err := testProvider(f).CheckRemoveFirst(t.Context(), testInstance(1)); err != nil {
		t.Fatal(err)
	}
	if err := testProvider(f).CheckReplacePermission(t.Context(), testInstance(1)); err != nil {
		t.Fatal(err)
	}
	plan := step(t, f, step(t, f, planRemoveFirst(t, f), cloud.RemoveFirstDeleting), cloud.RemoveFirstDeleting)
	if !slices.Equal(sizes(f), []int32{1, 2}) {
		t.Fatalf("sizes %v", sizes(f))
	}
	plan = resize(t, f, plan)
	step(t, f, plan, cloud.RemoveFirstDone)
	if !slices.Equal(sizes(f), []int32{2, 2}) || f.calls[1] != "setSize gpu 2" {
		t.Fatalf("sizes %v calls %q", sizes(f), f.calls)
	}
}

// Zones of different sizes cannot be set back one at a time: refused before
// the cordon and at the plan, with nothing changed.
func TestRemoveFirstRefusesUnequalZones(t *testing.T) {
	f := newFakeGKE(2, testZone, "us-central1-b")
	f.groups[1].target = 3
	f.groups[1].grow(3, nil)
	p := testProvider(f)
	if err := p.CheckRemoveFirst(t.Context(), testInstance(1)); !errors.Is(err, cloud.ErrRemoveFirstUnavailable) {
		t.Fatalf("CheckRemoveFirst = %v", err)
	}
	if err := p.CheckReplacePermission(t.Context(), testInstance(1)); !errors.Is(err, cloud.ErrRemoveFirstUnavailable) {
		t.Fatalf("CheckReplacePermission = %v", err)
	}
	if _, err := p.PlanRemoveFirst(t.Context(), testInstance(1), removeFirstOp); !errors.Is(err, cloud.ErrRemoveFirstUnavailable) || len(f.calls) != 0 {
		t.Fatalf("plan = %v, calls %q", err, f.calls)
	}
}

// An autoscaled pool needs no plan (Replace only deletes); Autopilot has none.
func TestRemoveFirstPlanOnlyForFixedPools(t *testing.T) {
	if _, err := testProvider(autoscaled(3)).PlanRemoveFirst(t.Context(), testInstance(1), removeFirstOp); !errors.Is(err, cloud.ErrRemoveFirstUnplanned) {
		t.Fatalf("autoscaled: %v", err)
	}
	f := newFakeGKE(3)
	f.autopilot = true
	if _, err := testProvider(f).PlanRemoveFirst(t.Context(), testInstance(1), removeFirstOp); !errors.Is(err, cloud.ErrRemoveFirstUnavailable) {
		t.Fatalf("autopilot: %v", err)
	}
}

// A delete whose answer is lost is the same delete when resent: the
// instance gone, the plan goes on to the resize; a delete still running is
// waited for.
func TestRemoveFirstLostDeleteAnswer(t *testing.T) {
	f := newFakeGKE(3)
	plan := step(t, f, planRemoveFirst(t, f), cloud.RemoveFirstDeleting)
	f.loseDelete = true
	next, err := testProvider(f).ContinueRemoveFirst(t.Context(), plan)
	if err == nil || next.Phase != cloud.RemoveFirstDeleting {
		t.Fatalf("lost answer: %+v, %v", next, err)
	}
	next = resize(t, f, next)
	step(t, f, next, cloud.RemoveFirstDone)
	if !slices.Equal(f.calls, []string{"delete " + testZone + " " + testName(testZone, 1), "setSize gpu 3"}) {
		t.Fatalf("calls %q", f.calls)
	}

	f = newFakeGKE(3)
	plan = step(t, f, planRemoveFirst(t, f), cloud.RemoveFirstDeleting)
	f.slowDelete = true
	if next, err = testProvider(f).ContinueRemoveFirst(t.Context(), plan); err == nil || next.Phase != cloud.RemoveFirstDeleting {
		t.Fatalf("slow delete: %+v, %v", next, err)
	}
	f.calls = nil
	next = step(t, f, next, cloud.RemoveFirstDeleting)
	if len(f.calls) != 0 {
		t.Fatalf("a running delete was not waited for: %q", f.calls)
	}
	f.finishDeletes()
	next = resize(t, f, next)
	step(t, f, next, cloud.RemoveFirstDone)
	if !slices.Equal(f.calls, []string{"setSize gpu 3"}) || f.groups[0].target != 3 {
		t.Fatalf("calls %q target %d", f.calls, f.groups[0].target)
	}
}

// A controller that stopped during a call continues from the phase it had
// recorded before: the delete or the resize is not made twice. A plan
// recorded as planned reached nothing.
func TestRemoveFirstRestartDuringEachCall(t *testing.T) {
	f := newFakeGKE(3)
	deleting := step(t, f, planRemoveFirst(t, f), cloud.RemoveFirstDeleting)
	step(t, f, deleting, cloud.RemoveFirstDeleting) // the delete; never recorded
	resizing := step(t, f, deleting, cloud.RemoveFirstResizing)
	step(t, f, resizing, cloud.RemoveFirstResizing) // the resize; never recorded
	done := step(t, f, resizing, cloud.RemoveFirstDone)
	if !slices.Equal(f.calls, []string{"delete " + testZone + " " + testName(testZone, 1), "setSize gpu 3"}) {
		t.Fatalf("calls %q", f.calls)
	}
	if done.State[stateEvidence] != EvidenceFinalState {
		t.Fatalf("evidence %q, want the final state: no operation was recorded", done.State[stateEvidence])
	}
}

// resizing is a plan whose instance is gone, recorded as resizing.
func resizing(t *testing.T, f *fakeGKE) cloud.RemoveFirstPlan {
	t.Helper()
	plan := step(t, f, step(t, f, planRemoveFirst(t, f), cloud.RemoveFirstDeleting), cloud.RemoveFirstDeleting)
	return step(t, f, plan, cloud.RemoveFirstResizing)
}

// A resize whose answer is lost, or that is still running, is waited for and
// not sent again; a resize that failed to be sent is sent again.
func TestRemoveFirstLostAndFailedResize(t *testing.T) {
	f := newFakeGKE(3)
	plan := resizing(t, f)
	f.lose, f.hold = true, true
	next, err := testProvider(f).ContinueRemoveFirst(t.Context(), plan)
	if err == nil || next.Phase != cloud.RemoveFirstResizing || next.State[stateOperation] != "" {
		t.Fatalf("lost answer: %+v, %v", next, err)
	}
	next = step(t, f, next, cloud.RemoveFirstResizing)
	f.Deliver()
	done := step(t, f, next, cloud.RemoveFirstDone)
	if n := strings.Count(strings.Join(f.calls, "\n"), "setSize"); n != 1 || done.State[stateEvidence] != EvidenceFinalState {
		t.Fatalf("calls %q evidence %q", f.calls, done.State[stateEvidence])
	}

	f = newFakeGKE(3)
	plan = resizing(t, f)
	f.setSizeErr = errors.New("503")
	if next, err = testProvider(f).ContinueRemoveFirst(t.Context(), plan); err == nil || next.Phase != cloud.RemoveFirstResizing {
		t.Fatalf("failed resize: %+v, %v", next, err)
	}
	f.setSizeErr = nil
	next = step(t, f, next, cloud.RemoveFirstResizing)
	done = step(t, f, next, cloud.RemoveFirstDone)
	if n := strings.Count(strings.Join(f.calls, "\n"), "setSize gpu 3"); n != 2 || f.groups[0].target != 3 || done.State[stateEvidence] != EvidenceOperation {
		t.Fatalf("calls %q target %d evidence %q", f.calls, f.groups[0].target, done.State[stateEvidence])
	}
}

// A recorded resize is never sent again: one that ended with an error, or
// that finished with the pool still short, needs an operator; one no longer
// readable is decided by the sizes alone.
func TestRemoveFirstRecordedResizeIsNotResent(t *testing.T) {
	f := newFakeGKE(3)
	plan := step(t, f, resizing(t, f), cloud.RemoveFirstResizing)
	f.ops[len(f.ops)-1].ErrorCode = 9
	f.calls = nil
	if _, err := testProvider(f).ContinueRemoveFirst(t.Context(), plan); !errors.Is(err, cloud.ErrNeedsOperator) || changedBeforeDelete(err) || len(f.calls) != 0 {
		t.Fatalf("operation with an error: %v, calls %q", err, f.calls)
	}

	f = newFakeGKE(3)
	plan = step(t, f, resizing(t, f), cloud.RemoveFirstResizing)
	f.groups[0].target = 2
	f.calls = nil
	if _, err := testProvider(f).ContinueRemoveFirst(t.Context(), plan); !errors.Is(err, cloud.ErrNeedsOperator) || changedBeforeDelete(err) || len(f.calls) != 0 {
		t.Fatalf("finished operation, pool short: %v, calls %q", err, f.calls)
	}

	f = newFakeGKE(3)
	plan = step(t, f, resizing(t, f), cloud.RemoveFirstResizing)
	f.ops = nil
	done := step(t, f, plan, cloud.RemoveFirstDone)
	if done.State[stateEvidence] != EvidenceFinalState {
		t.Fatalf("evidence %q, want the final state", done.State[stateEvidence])
	}

	f = newFakeGKE(3)
	plan = step(t, f, resizing(t, f), cloud.RemoveFirstResizing)
	f.ops, f.groups[0].target = nil, 2
	f.calls = nil
	step(t, f, plan, cloud.RemoveFirstResizing)
	if len(f.calls) != 0 {
		t.Fatalf("calls %q: a recorded resize was sent again", f.calls)
	}
}

// Between the delete and the resize another operation on the pool is waited
// for; a resize by someone else that left the pool at its size or larger
// ends the plan with no call, and one that left another zone at another size
// needs an operator.
func TestRemoveFirstForeignResizeBetweenPhases(t *testing.T) {
	f := newFakeGKE(2, testZone, "us-central1-b")
	plan := step(t, f, step(t, f, planRemoveFirst(t, f), cloud.RemoveFirstDeleting), cloud.RemoveFirstDeleting)
	op := f.addOp(opSetSize, "RUNNING", poolLink(testPool))
	f.calls = nil
	plan = step(t, f, plan, cloud.RemoveFirstDeleting)
	if plan.State[types.RemoveFirstDeleteWaitsFor] != "" {
		t.Fatalf("the instance is gone and its delete still waits: %+v", plan)
	}
	op.Status = opDone
	f.groups[0].target, f.groups[1].target = 3, 3
	step(t, f, plan, cloud.RemoveFirstDone)
	if len(f.calls) != 0 || !slices.Equal(sizes(f), []int32{3, 3}) {
		t.Fatalf("calls %q sizes %v: a larger pool was lowered", f.calls, sizes(f))
	}

	f = newFakeGKE(2, testZone, "us-central1-b")
	plan = step(t, f, step(t, f, planRemoveFirst(t, f), cloud.RemoveFirstDeleting), cloud.RemoveFirstDeleting)
	f.groups[1].target = 3
	f.calls = nil
	_, err := testProvider(f).ContinueRemoveFirst(t.Context(), plan)
	if !errors.Is(err, cloud.ErrNeedsOperator) || changedBeforeDelete(err) || strings.Contains(err.Error(), "gcloud") || len(f.calls) != 0 {
		t.Fatalf("%v, calls %q", err, f.calls)
	}
}

// A pool changed after the plan and before the delete is refused with
// nothing changed.
func TestRemoveFirstRefusesAPoolChangedBeforeTheDelete(t *testing.T) {
	f := newFakeGKE(3)
	plan := planRemoveFirst(t, f)
	f.groups[0].target = 4
	if _, err := testProvider(f).ContinueRemoveFirst(t.Context(), plan); !errors.Is(err, cloud.ErrRemoveFirstUnavailable) || len(f.calls) != 0 {
		t.Fatalf("%v, calls %q", err, f.calls)
	}
	for name, set := range map[string]func(*fakeGKE){
		"autoscaling on": func(f *fakeGKE) { f.autoscaling = true },
		"autopilot":      func(f *fakeGKE) { f.autopilot = true },
	} {
		f = newFakeGKE(3)
		plan = planRemoveFirst(t, f)
		set(f)
		_, err := testProvider(f).ContinueRemoveFirst(t.Context(), plan)
		if !errors.Is(err, cloud.ErrRemoveFirstUnavailable) || !errors.Is(err, removefirst.ErrAutoscaled) || len(f.calls) != 0 {
			t.Fatalf("%s: %v, calls %q", name, err, f.calls)
		}
	}
}

// A zone at another size while the instance is still in the pool is a change
// before the delete, whichever zone it is: no delete, and no size is set.
func TestRemoveFirstTellsAResizeBeforeTheDelete(t *testing.T) {
	for name, tc := range map[string]struct {
		zone   int
		target int32
	}{
		"its zone larger":       {0, 4},
		"its zone two below":    {0, 1},
		"another zone larger":   {1, 4},
		"another zone one less": {1, 2},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeGKE(3, testZone, "us-central1-b")
			deleting := step(t, f, planRemoveFirst(t, f), cloud.RemoveFirstDeleting)
			f.groups[tc.zone].target = tc.target
			p, plan := restarted(t, f, deleting)
			next, err := p.ContinueRemoveFirst(t.Context(), plan)
			if !changedBeforeDelete(err) || strings.Contains(err.Error(), "gcloud") || next.Phase != cloud.RemoveFirstDeleting || len(f.calls) != 0 {
				t.Fatalf("%q, %v, calls %q, want a hand-over and no delete", next.Phase, err, f.calls)
			}
		})
	}
}

// The reason of a refusal is shown in the incident and names no instance and
// no instance group; the error, which the controller logs, has the name.
func TestRemoveFirstRefusalNamesNoInstance(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*fakeGKE, *cloud.RemoveFirstPlan) string
		reason string
	}{
		"the instance is gone": {func(f *fakeGKE, _ *cloud.RemoveFirstPlan) string {
			gone := f.groups[0].members[1].Name
			f.groups[0].members = slices.Delete(f.groups[0].members, 1, 2)
			return gone
		}, "the node's instance is no longer a running member of node pool "},
		"another instance group": {func(_ *fakeGKE, plan *cloud.RemoveFirstPlan) string {
			plan.State[stateGroup] = groupRef{project: testProject, zone: testZone, name: "gke-other-grp"}.url()
			return "gke-other-grp"
		}, "the plan's instance group is not in node pool "},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeGKE(3)
			plan := planRemoveFirst(t, f)
			named := tc.change(f, &plan)
			_, err := testProvider(f).ContinueRemoveFirst(t.Context(), plan)
			refusedPool(t, f, err, tc.reason+plan.Pool)
			var restriction *removefirst.PoolRestriction
			if errors.As(err, &restriction) && strings.Contains(restriction.Error(), named) {
				t.Errorf("reason %q names %q", restriction, named)
			}
			if !strings.Contains(err.Error(), named) {
				t.Errorf("error %q does not name %q", err, named)
			}
		})
	}
}

// A delete Compute Engine accepted, whose member is still listed as it was,
// is waited for, by the next controller too: it is not sent again, not handed
// to an operator, and the pool is set back once.
func TestRemoveFirstAcceptedDeleteNotShownYet(t *testing.T) {
	f := newFakeGKE(3)
	plan := step(t, f, planRemoveFirst(t, f), cloud.RemoveFirstDeleting)
	f.acceptDelete = true
	next, err := testProvider(f).ContinueRemoveFirst(t.Context(), plan)
	if err == nil || errors.Is(err, cloud.ErrNeedsOperator) || f.groups[0].target != 2 {
		t.Fatalf("accepted delete: %+v, %v, target %d", next, err, f.groups[0].target)
	}
	next = waits(t, f, waits(t, f, next))
	if len(f.calls) != 1 || f.groups[0].target != 2 {
		t.Fatalf("while the delete runs: calls %q target %d", f.calls, f.groups[0].target)
	}
	f.finishDeletes()
	next = resize(t, f, next)
	step(t, f, next, cloud.RemoveFirstDone)
	if f.groups[0].target != 3 || !slices.Equal(f.calls, []string{"delete " + testZone + " " + testName(testZone, 1), "setSize gpu 3"}) {
		t.Fatalf("calls %q target %d", f.calls, f.groups[0].target)
	}
}

// A zone at one below without a delete of the plan is somebody else's change.
// Nothing is deleted there: while every member is still listed the plan
// waits, and once another one has gone, before this delete or by the resize,
// an operator gets it. The pool never loses two nodes.
func TestRemoveFirstSendsNoDeleteIntoAShortZone(t *testing.T) {
	for name, zones := range map[string][]string{"one zone": {testZone}, "two zones": {testZone, "us-central1-b"}} {
		t.Run(name, func(t *testing.T) {
			f := newFakeGKE(3, zones...)
			deleting := step(t, f, planRemoveFirst(t, f), cloud.RemoveFirstDeleting)
			g := f.groups[0]
			g.target = 2
			next := waits(t, f, deleting)
			g.members = g.members[:2]
			p, plan := restarted(t, f, next)
			next, err := p.ContinueRemoveFirst(t.Context(), plan)
			if !changedBeforeDelete(err) || !strings.Contains(err.Error(), "2 members with instance "+testName(testZone, 1)+" still there") ||
				next.Phase != cloud.RemoveFirstDeleting || len(f.calls) != 0 || g.target != 2 {
				t.Fatalf("%q, %v, calls %q, target %d, want a hand-over and no delete", next.Phase, err, f.calls, g.target)
			}
		})
	}
}

// The size a zone is set to is not what it has: a machine that is missing
// from a list leaves the pool short whatever the size says. No delete is sent
// then, first or after a wait, in whichever zone it is.
func TestRemoveFirstSendsNoDeleteWhenAMachineIsMissing(t *testing.T) {
	for name, tc := range map[string]struct {
		zones  []string
		in     int  // the zone that lists one fewer
		stable bool // what its group says of itself
		waited bool // the zone was one below its plan before
		short  bool // the instance's own zone is one below its plan, all listed
	}{
		"changing":                        {[]string{testZone}, 0, false, false, false},
		"settled":                         {[]string{testZone}, 0, true, false, false},
		"after a wait":                    {[]string{testZone}, 0, false, true, false},
		"after a wait, settled":           {[]string{testZone}, 0, true, true, false},
		"in another zone":                 {[]string{testZone, "us-central1-b"}, 1, true, false, false},
		"in another zone, own zone short": {[]string{testZone, "us-central1-b"}, 1, true, false, true},
		"changing, another zone":          {[]string{testZone, "us-central1-b"}, 1, false, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeGKE(3, tc.zones...)
			plan := step(t, f, planRemoveFirst(t, f), cloud.RemoveFirstDeleting)
			g := f.groups[tc.in]
			if tc.waited {
				g.target = 2
				plan = waits(t, f, plan)
				g.target = 3
			}
			if tc.short {
				f.groups[0].target = 2
				plan = waits(t, f, plan)
			}
			g.members, g.stable = g.members[:2], tc.stable
			p, plan := restarted(t, f, plan)
			next, err := p.ContinueRemoveFirst(t.Context(), plan)
			if !changedBeforeDelete(err) || !strings.Contains(err.Error(), g.ref.name+" has 2 members with instance "+testName(testZone, 1)+" still there") ||
				strings.Contains(err.Error(), "gcloud") || next.Phase != cloud.RemoveFirstDeleting || len(f.calls) != 0 {
				t.Fatalf("%q, %v, calls %q, want a hand-over and no delete", next.Phase, err, f.calls)
			}
		})
	}
}

// With every machine listed and a zone that still changes, or lists one more,
// nothing is sent and nothing is handed over: the delete goes out, once, when
// the zone has settled.
func TestRemoveFirstWaitsForASettledPoolBeforeTheDelete(t *testing.T) {
	for name, change := range map[string]func(*fakeGroup){
		"still changing": func(g *fakeGroup) { g.stable = false },
		"one more listed": func(g *fakeGroup) {
			g.members = append(g.members, member{Name: "gke-training-gpu-extra", Action: "DELETING"})
		},
		"another machine in place of a planned one": func(g *fakeGroup) {
			g.members = append(slices.Clone(g.members[:2]), member{Name: "gke-training-gpu-other"})
		},
	} {
		for zone := range 2 {
			t.Run(fmt.Sprintf("%s, zone %d", name, zone), func(t *testing.T) {
				f := newFakeGKE(3, testZone, "us-central1-b")
				plan := step(t, f, planRemoveFirst(t, f), cloud.RemoveFirstDeleting)
				g := f.groups[zone]
				members := slices.Clone(g.members)
				change(g)
				plan = waits(t, f, plan)
				g.members, g.stable = members, true
				plan = step(t, f, plan, cloud.RemoveFirstDeleting)
				plan = resize(t, f, plan)
				step(t, f, plan, cloud.RemoveFirstDone)
				if !slices.Equal(f.calls, []string{"delete " + testZone + " " + testName(testZone, 1), "setSize gpu 3"}) {
					t.Fatalf("calls %q", f.calls)
				}
			})
		}
	}
}

// Another operation on the pool before the delete is a wait like any other.
func TestRemoveFirstWaitsForAnotherOperationBeforeTheDelete(t *testing.T) {
	f := newFakeGKE(3)
	plan := step(t, f, planRemoveFirst(t, f), cloud.RemoveFirstDeleting)
	op := f.addOp(opSetSize, "RUNNING", poolLink(testPool))
	plan = waits(t, f, plan)
	op.Status = opDone
	step(t, f, plan, cloud.RemoveFirstDeleting)
	if !slices.Equal(f.calls, []string{"delete " + testZone + " " + testName(testZone, 1)}) {
		t.Fatalf("calls %q", f.calls)
	}

	// A machine that is missing already is not waited for.
	f = newFakeGKE(3, testZone, "us-central1-b")
	plan = step(t, f, planRemoveFirst(t, f), cloud.RemoveFirstDeleting)
	f.addOp(opSetSize, "RUNNING", poolLink(testPool))
	f.groups[1].members = f.groups[1].members[1:]
	_, err := testProvider(f).ContinueRemoveFirst(t.Context(), plan)
	if !changedBeforeDelete(err) || len(f.calls) != 0 {
		t.Fatalf("%v, calls %q", err, f.calls)
	}
}

// Of a group whose machines' names the plan did not save, only the count is
// known.
func TestRemoveFirstWithoutPlannedNamesGoesByTheCount(t *testing.T) {
	for name, change := range map[string]func(cloud.RemoveFirstPlan){
		"no names": func(plan cloud.RemoveFirstPlan) {
			delete(plan.State, stateMembers)
			delete(plan.State, stateElsewhere)
		},
		"no names of the other zone": func(plan cloud.RemoveFirstPlan) {
			plan.State[stateMembers] = strings.Replace(plan.State[stateMembers], testName(testZone, 2), "gke-training-gpu-other", 1)
			delete(plan.State, stateElsewhere)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeGKE(3, testZone, "us-central1-b")
			plan := step(t, f, planRemoveFirst(t, f), cloud.RemoveFirstDeleting)
			change(plan)
			for _, g := range f.groups {
				g.members[2].Name = "gke-training-gpu-other"
			}
			f.groups[1].members = append(f.groups[1].members, member{Name: "gke-training-gpu-more"})
			plan = waits(t, f, plan)
			f.groups[1].members = f.groups[1].members[:3]
			step(t, f, plan, cloud.RemoveFirstDeleting)
			if len(f.calls) != 1 {
				t.Fatalf("calls %q, want the delete", f.calls)
			}
		})
	}
}

// Names saved while a zone listed more or fewer machines than its size, or
// none, do not tell which machines belong there: no delete is sent, also when
// the zone lists the planned number later.
func TestRemoveFirstSendsNoDeleteWhenThePlannedNamesDoNotFit(t *testing.T) {
	for name, tc := range map[string]struct {
		zone   int
		listed func([]member) []member
	}{
		"one more, own zone":     {0, func(m []member) []member { return append(m, member{Name: "gke-training-gpu-extra"}) }},
		"one more, other zone":   {1, func(m []member) []member { return append(m, member{Name: "gke-training-gpu-extra"}) }},
		"one fewer, own zone":    {0, func(m []member) []member { return m[:2] }},
		"one fewer, other zone":  {1, func(m []member) []member { return m[:2] }},
		"none listed, elsewhere": {1, func([]member) []member { return nil }},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeGKE(3, testZone, "us-central1-b")
			plan := planRemoveFirst(t, f)
			g := f.groups[tc.zone]
			members := slices.Clone(g.members)
			g.members = tc.listed(slices.Clone(members))
			plan = step(t, f, plan, cloud.RemoveFirstDeleting)
			g.members = members
			for range 3 {
				plan = waits(t, f, plan)
			}
			if len(f.calls) != 0 {
				t.Fatalf("calls %q, want none", f.calls)
			}
		})
	}
}

// Of a zone over the name limit the plan knows only the count. When the zone
// listed another number of machines than its size, a later list of the planned
// number does not tell that they are the planned ones: no delete is sent.
func TestRemoveFirstOverTheNameLimit(t *testing.T) {
	for _, tc := range []struct {
		size, listed, zone int
		substituted, sent  bool
	}{
		{100, 100, 1, false, true},
		{100, 100, 1, true, false},
		{100, 99, 1, true, false},
		{101, 100, 1, true, false},
		{101, 101, 1, true, true}, // the count is all there is to compare
		{101, 101, 0, true, true},
		{100, 101, 1, false, false},
		{100, 101, 1, true, false},
		{100, 101, 0, true, false},
		{101, 102, 1, true, false},
	} {
		t.Run(fmt.Sprintf("size %d, listed %d, zone %d, substituted %t", tc.size, tc.listed, tc.zone, tc.substituted), func(t *testing.T) {
			f := newFakeGKE(tc.size, testZone, "us-central1-b")
			plan := planRemoveFirst(t, f)
			g := f.groups[tc.zone]
			planned := slices.Clone(g.members)
			g.grow(int32(tc.listed), nil)
			g.members = g.members[:tc.listed]
			plan = step(t, f, plan, cloud.RemoveFirstDeleting)
			g.members = planned
			if tc.substituted {
				g.members[len(g.members)-1].Name = "gke-training-gpu-other"
			}
			if !tc.sent {
				waits(t, f, plan)
				return
			}
			step(t, f, plan, cloud.RemoveFirstDeleting)
			if len(f.calls) != 1 {
				t.Fatalf("calls %q, want the delete", f.calls)
			}
		})
	}
}

// A member that was listed before the delete is not reported as the new one
// when the plan could not keep the names.
func TestRemoveFirstNamesNoNewMemberWithoutTheNames(t *testing.T) {
	for _, tc := range []struct{ size, listed, left int }{
		{1, 101, 1},
		{100, 101, 1},
		{100, 101, 2},
		{101, 101, 1},
	} {
		t.Run(fmt.Sprintf("size %d, listed %d, then %d", tc.size, tc.listed, tc.left), func(t *testing.T) {
			f := newFakeGKE(tc.size)
			g, old := f.groups[0], testName(testZone, 1)
			if tc.size == 1 {
				g.members[0].Name, g.next = old, 2
			}
			plan := planRemoveFirst(t, f)
			g.grow(int32(tc.listed), nil)
			plan = step(t, f, plan, cloud.RemoveFirstDeleting)
			g.members = slices.DeleteFunc(g.members, func(m member) bool { return m.Name == old })[:tc.left]
			f.deleted = append(f.deleted, old)
			plan = step(t, f, plan, cloud.RemoveFirstDone)
			if len(f.calls) != 0 {
				t.Fatalf("calls %q, want none", f.calls)
			}
			if id := resizediff.FromPlan(plan); id != "" {
				t.Fatalf("new member %q, want none: it was listed before the delete", id)
			}
		})
	}
}

// The error of a delete that was sent says so; one of a read does not, so the
// caller can tell a plan that still waits from one that may have deleted.
func TestRemoveFirstErrorTellsWhetherTheDeleteWasSent(t *testing.T) {
	lost := errors.New("context deadline exceeded")
	for name, tc := range map[string]struct {
		fail func(*fakeGKE)
		sent bool
	}{
		"the delete": {func(f *fakeGKE) { f.deleteErr = lost }, true},
		"a list":     {func(f *fakeGKE) { f.membersErrIn = "us-central1-b" }, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeGKE(3, testZone, "us-central1-b")
			plan := step(t, f, planRemoveFirst(t, f), cloud.RemoveFirstDeleting)
			tc.fail(f)
			_, err := testProvider(f).ContinueRemoveFirst(t.Context(), plan)
			if err == nil || errors.Is(err, removefirst.ErrDeleteSent) != tc.sent || errors.Is(err, lost) != tc.sent || strings.Contains(err.Error(), lost.Error()) {
				t.Fatalf("%v, want an error with ErrDeleteSent %v", err, tc.sent)
			}
		})
	}
}

// No delete goes out later than an hour after the plan, also when the pool
// settles only then. One accepted before is still seen in the pool.
func TestRemoveFirstSendsNoDeleteAfterTheDeadline(t *testing.T) {
	for name, tc := range map[string]struct {
		age   time.Duration
		calls int
	}{"inside the hour": {59 * time.Minute, 1}, "past the hour": {time.Hour + time.Second, 0}} {
		t.Run(name, func(t *testing.T) {
			f := newFakeGKE(3)
			plan := step(t, f, planRemoveFirst(t, f), cloud.RemoveFirstDeleting)
			f.groups[0].stable = false
			plan = waits(t, f, plan)
			f.groups[0].stable = true
			plan.PlannedAt = time.Now().Add(-tc.age)
			plan = step(t, f, plan, cloud.RemoveFirstDeleting)
			if len(f.calls) != tc.calls {
				t.Fatalf("calls %q, want %d", f.calls, tc.calls)
			}
			plan.PlannedAt = time.Now().Add(-2 * time.Hour)
			f.groups[0].target, f.groups[0].members = 2, slices.Delete(slices.Clone(f.groups[0].members), 1, 2)
			f.deleted = append(f.deleted, testName(testZone, 1))
			step(t, f, plan, cloud.RemoveFirstResizing)
			if len(f.calls) != tc.calls {
				t.Fatalf("calls %q after the instance is gone, want %d", f.calls, tc.calls)
			}
		})
	}
}

// A list that cannot be read is no evidence: nothing is sent.
func TestRemoveFirstSendsNoDeleteWithoutEveryList(t *testing.T) {
	f := newFakeGKE(3, testZone, "us-central1-b")
	plan := step(t, f, planRemoveFirst(t, f), cloud.RemoveFirstDeleting)
	f.membersErrIn = "us-central1-b"
	next, err := testProvider(f).ContinueRemoveFirst(t.Context(), plan)
	if err == nil || errors.Is(err, cloud.ErrNeedsOperator) || next.Phase != cloud.RemoveFirstDeleting || len(f.calls) != 0 {
		t.Fatalf("%q, %v, calls %q, want an error to try again after and no delete", next.Phase, err, f.calls)
	}
}

// A plan whose state names a group the pool does not have, or a pool with
// no groups, is refused or handed over, never a panic.
func TestRemoveFirstMalformedPlanOrPool(t *testing.T) {
	f := newFakeGKE(3)
	plan := step(t, f, planRemoveFirst(t, f), cloud.RemoveFirstDeleting)
	bad := plan
	bad.State = withState(plan.State, stateGroup, "projects/ml-project/zones/us-central1-a/instanceGroupManagers/other")
	if _, err := testProvider(f).ContinueRemoveFirst(t.Context(), bad); !errors.Is(err, cloud.ErrNeedsOperator) || len(f.calls) != 0 {
		t.Fatalf("unknown group: %v, calls %q", err, f.calls)
	}
	empty := &fakeGKE{labels: f.labels}
	p := testProvider(empty)
	if err := p.fixedPoolSize(t.Context(), nodePool{Name: testPool}); !errors.Is(err, cloud.ErrRemoveFirstUnavailable) {
		t.Fatalf("no groups: %v", err)
	}
	if _, err := p.ContinueRemoveFirst(t.Context(), plan); err == nil {
		t.Fatal("a pool without groups continued the plan")
	}
}

// runRemoveFirst drives a plan from planned to done, calling between before
// the resize is asked for, and returns the finished plan.
func runRemoveFirst(t *testing.T, f *fakeGKE, between func()) cloud.RemoveFirstPlan {
	t.Helper()
	plan := step(t, f, step(t, f, planRemoveFirst(t, f), cloud.RemoveFirstDeleting), cloud.RemoveFirstDeleting)
	if between != nil {
		between()
	}
	for i := 0; plan.Phase != cloud.RemoveFirstDone; i++ {
		p, back := restarted(t, f, plan)
		next, err := p.ContinueRemoveFirst(t.Context(), back)
		if err != nil || i > 3 {
			t.Fatalf("continue from %q: %+v, %v", plan.Phase, next, err)
		}
		plan = next
	}
	return plan
}

// The group's members are recorded before the delete; once the size is back,
// its one new member is the instance that replaced the deleted one.
func TestRemoveFirstNamesTheOneNewMember(t *testing.T) {
	f := newFakeGKE(3)
	deleting := step(t, f, planRemoveFirst(t, f), cloud.RemoveFirstDeleting)
	if want := strings.Join([]string{testName(testZone, 0), testName(testZone, 1), testName(testZone, 2)}, ","); deleting.State[stateMembers] != want {
		t.Fatalf("members before the delete %q, want %q", deleting.State[stateMembers], want)
	}
	if got := resizediff.FromPlan(deleting); got != "" {
		t.Fatalf("an open plan names %q", got)
	}
	plan := resize(t, f, step(t, f, deleting, cloud.RemoveFirstDeleting))
	if got := resizediff.FromPlan(plan); got != "" {
		t.Fatalf("a resizing plan names %q", got)
	}
	plan = step(t, f, plan, cloud.RemoveFirstDone)
	if got, want := resizediff.FromPlan(plan), "gce://"+testProject+"/"+testZone+"/"+testName(testZone, 3); got != want {
		t.Fatalf("new instance %q, want %q", got, want)
	}
}

// No instance is named when the comparison cannot single one out: two new
// members, none, a group too large to record, or a plan recorded without the
// members (by an earlier release).
func TestRemoveFirstNamesNoInstanceWhenNotExactlyOne(t *testing.T) {
	cases := map[string]struct {
		f       *fakeGKE
		between func(f *fakeGKE)
	}{
		"two new members": {f: newFakeGKE(3), between: func(f *fakeGKE) {
			f.groups[0].target = 4 // resized past the plan by someone else
			f.fill()
		}},
		"pool resized larger by someone else": {f: newFakeGKE(2, testZone, "us-central1-b"), between: func(f *fakeGKE) {
			f.groups[0].target, f.groups[1].target = 3, 3
			f.fill()
		}},
		"no new member": {f: newFakeGKE(3), between: func(f *fakeGKE) {
			f.groups[0].target = 3 // set back by someone else, no instance listed yet
		}},
		"group above the limit": {f: newFakeGKE(resizediff.MaxMembers + 1)},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var between func()
			if tc.between != nil {
				between = func() { tc.between(tc.f) }
			}
			plan := runRemoveFirst(t, tc.f, between)
			if got := resizediff.FromPlan(plan); got != "" {
				t.Fatalf("named %q", got)
			}
		})
	}

	t.Run("plan without members", func(t *testing.T) {
		f := newFakeGKE(3)
		plan := step(t, f, planRemoveFirst(t, f), cloud.RemoveFirstDeleting)
		delete(plan.State, stateMembers)
		plan = step(t, f, plan, cloud.RemoveFirstDeleting)
		plan = step(t, f, resize(t, f, plan), cloud.RemoveFirstDone)
		if got := resizediff.FromPlan(plan); got != "" {
			t.Fatalf("named %q", got)
		}
	})
}

// A held resize reads the pool's size and changes nothing; the plan's
// operation key is the one the controller reads.
func TestObserveRemoveFirstSize(t *testing.T) {
	if stateOperation != removefirst.StateResizeOperation {
		t.Fatalf("operation key %q, controller reads %q", stateOperation, removefirst.StateResizeOperation)
	}
	f := newFakeGKE(2, testZone, "us-central1-b")
	plan := resizing(t, f)
	f.calls = nil
	size, err := testProvider(f).ObserveRemoveFirstSize(t.Context(), plan)
	if err != nil || size != (removefirst.PoolSize{Current: 3, Planned: 4}) || len(f.calls) != 0 {
		t.Fatalf("size %+v, %v, calls %q", size, err, f.calls)
	}
	if !removefirst.ResizeMaySend(plan) {
		t.Fatal("a plan recorded as resizing with no operation may send the resize")
	}
}

func TestRemoveFirstMissingPoolAfterDelete(t *testing.T) {
	f := newFakeGKE(3)
	plan := planRemoveFirst(t, f)
	plan.Phase = cloud.RemoveFirstResizing
	plan.Pool = "removed-pool"
	_, err := testProvider(f).ContinueRemoveFirst(t.Context(), plan)
	if !errors.Is(err, removefirst.ErrPoolGone) || !errors.Is(err, cloud.ErrNeedsOperator) || len(f.calls) != 0 {
		t.Fatalf("missing pool: err=%v calls=%v", err, f.calls)
	}
}

// short is a fixed pool of n nodes a zone, one of them deleted from every
// zone's group: GKE still has n on record.
func short(n int, zones ...string) *fakeGKE {
	f := newFakeGKE(n-1, zones...)
	f.recorded = int32(n)
	return f
}

// changedBeforeDelete reports a hand-over of a pool that changed while the
// instance was still in it: it says so, and not that a size was not restored.
func changedBeforeDelete(err error) bool {
	return errors.Is(err, cloud.ErrNeedsOperator) && errors.Is(err, removefirst.ErrChangedBeforeDelete)
}

// refusedPool wants err to be a restriction of the pool that names each want,
// and nothing sent to the cloud.
func refusedPool(t *testing.T, f *fakeGKE, err error, want ...string) {
	t.Helper()
	var restriction *removefirst.PoolRestriction
	if !errors.As(err, &restriction) {
		t.Fatalf("error %v, want a restriction of the pool", err)
	}
	for _, w := range want {
		if !strings.Contains(restriction.Reason, w) {
			t.Errorf("reason %q does not name %q", restriction.Reason, w)
		}
	}
	if len(f.calls) != 0 {
		t.Errorf("calls %q", f.calls)
	}
}

// A pool already smaller than GKE's record is refused before the cordon and
// at the plan, with a command for each of the two sizes: set back to the size
// it has now, it would stay short. After the larger size is set, the
// replacement ends at that size.
func TestRemoveFirstRefusesAPoolBelowItsRecord(t *testing.T) {
	for name, zones := range map[string][]string{"one zone": {testZone}, "two zones": {testZone, "us-central1-b"}} {
		t.Run(name, func(t *testing.T) {
			f := short(3, zones...)
			want := []string{"has 2 nodes per zone, fewer than the 3 GKE has on record", "--num-nodes 2 ", "--num-nodes 3 ", "adds nodes that the cloud provider can bill"}
			refusedPool(t, f, testProvider(f).CheckRemoveFirst(t.Context(), testInstance(1)), want...)
			_, err := testProvider(f).PlanRemoveFirst(t.Context(), testInstance(1), removeFirstOp)
			refusedPool(t, f, err, want...)

			if _, err := f.SetPoolSize(t.Context(), testPool, 3); err != nil {
				t.Fatal(err)
			}
			f.calls = nil
			if plan := runRemoveFirst(t, f, nil); plan.State[stateSize] != "3" {
				t.Fatalf("planned size %q", plan.State[stateSize])
			}
			for _, n := range sizes(f) {
				if n != 3 {
					t.Fatalf("sizes %v, want 3 in every zone", sizes(f))
				}
			}
		})
	}
}

// A pool GKE gives no node count for has no size to compare with.
func TestRemoveFirstRefusesAPoolWithoutARecord(t *testing.T) {
	f := newFakeGKE(3)
	f.recorded = 0
	want := []string{"no node count on record", "cannot tell its planned size", "--num-nodes 3 "}
	refusedPool(t, f, testProvider(f).CheckRemoveFirst(t.Context(), testInstance(1)), want...)
	_, err := testProvider(f).PlanRemoveFirst(t.Context(), testInstance(1), removeFirstOp)
	refusedPool(t, f, err, want...)
}

// A pool larger than its record was grown on the group: its size now is the
// one set back.
func TestRemoveFirstRestoresAPoolAboveItsRecord(t *testing.T) {
	f := newFakeGKE(3)
	f.recorded = 2
	runRemoveFirst(t, f, nil)
	if f.groups[0].target != 3 || f.recorded != 3 {
		t.Fatalf("target %d, record %d, want 3 and 3", f.groups[0].target, f.recorded)
	}
}

// A plan recorded while the pool was short, as by a controller without the
// check, is refused before its delete.
func TestRemoveFirstRefusesAPlanOfAShortPool(t *testing.T) {
	f := newFakeGKE(2)
	plan := planRemoveFirst(t, f)
	f.recorded = 3
	next, err := testProvider(f).ContinueRemoveFirst(t.Context(), plan)
	refusedPool(t, f, err, "--num-nodes 2 ", "--num-nodes 3 ")
	if next.Phase != cloud.RemoveFirstPlanned {
		t.Fatalf("phase %q", next.Phase)
	}
}

// The autoscaler sizes the pool without GKE's record of it: the record is not
// compared while it is on. Turning it off leaves the record as it was, so a
// pool the autoscaler shrank is refused, and one it grew keeps its size.
func TestRemoveFirstComparesTheRecordOnlyWithoutTheAutoscaler(t *testing.T) {
	f := short(3)
	f.autoscaling = true
	if err := testProvider(f).CheckRemoveFirst(t.Context(), testInstance(1)); err != nil {
		t.Fatalf("autoscaled pool: %v", err)
	}
	f.autoscaling = false
	refusedPool(t, f, testProvider(f).CheckRemoveFirst(t.Context(), testInstance(1)), "--num-nodes 2 ", "--num-nodes 3 ")
	f.recorded = 1
	if plan := planRemoveFirst(t, f); plan.State[stateSize] != "2" {
		t.Fatalf("planned size %q", plan.State[stateSize])
	}
}

// Adding first serves a one-zone pool below its record, so the permission
// check leaves it open; neither path serves a short pool across zones.
func TestCheckReplacePermissionOfAShortPool(t *testing.T) {
	f := short(3)
	if err := testProvider(f).CheckReplacePermission(t.Context(), testInstance(1)); err != nil {
		t.Fatalf("one zone: %v", err)
	}
	f = short(3, testZone, "us-central1-b")
	refusedPool(t, f, testProvider(f).CheckReplacePermission(t.Context(), testInstance(1)), "--num-nodes 2 ", "--num-nodes 3 ")
}

// A pool can become a short one after the plan and before the delete, when
// someone resizes it through GKE and its group back: nothing is deleted then.
// A delete that was accepted is waited for whatever the record says since.
func TestRemoveFirstRefusesAPoolBelowItsRecordAtTheDelete(t *testing.T) {
	for name, recorded := range map[string]int32{"a larger size on record": 4, "no size on record": 0} {
		t.Run(name, func(t *testing.T) {
			f := newFakeGKE(3)
			deleting := step(t, f, planRemoveFirst(t, f), cloud.RemoveFirstDeleting)
			f.recorded = recorded
			p, plan := restarted(t, f, deleting)
			next, err := p.ContinueRemoveFirst(t.Context(), plan)
			if !changedBeforeDelete(err) || strings.Contains(err.Error(), "gcloud") || next.Phase != cloud.RemoveFirstDeleting || len(f.calls) != 0 {
				t.Fatalf("continued to %q, %v, calls %q, want a hand-over and no delete", next.Phase, err, f.calls)
			}
			f.groups[0].target = 2
			waits(t, f, plan)
		})
	}
}
