// SPDX-License-Identifier: Apache-2.0

package gcp

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/owntext"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// oldInstance is an answer of Compute Engine about an instance, and what it
// tells of it.
type oldInstance struct {
	name    string
	status  string
	deleted bool
	err     error
	want    addfirst.InstanceState
}

var errRead = errors.New("compute.instances.get denied")

var oldInstances = []oldInstance{
	{name: "not found", deleted: true, want: addfirst.Terminated},
	{name: "provisioning", status: "PROVISIONING", want: addfirst.Pending},
	{name: "staging", status: "STAGING", want: addfirst.Pending},
	{name: "pending", status: "PENDING", want: addfirst.Pending},
	{name: "running", status: "RUNNING", want: addfirst.Running},
	{name: "pending stop", status: "PENDING_STOP", want: addfirst.Ending},
	{name: "stopping", status: "STOPPING", want: addfirst.Ending},
	{name: "deprovisioning", status: "DEPROVISIONING", want: addfirst.Ending},
	{name: "stopped", status: "STOPPED", want: addfirst.Stopped},
	{name: "terminated, which is stopped", status: "TERMINATED", want: addfirst.Stopped},
	{name: "suspended", status: "SUSPENDED", want: addfirst.OtherState},
	{name: "repairing", status: "REPAIRING", want: addfirst.OtherState},
	{name: "a state added later", status: "HIBERNATED", want: addfirst.OtherState},
	{name: "no state", status: "", want: addfirst.OtherState},
	{name: "unreadable", err: errRead, want: addfirst.NotRead},
}

// answer has Compute Engine answer so about the instance name.
func (o oldInstance) answer(f *fakeGKE, name string) {
	f.statuses = map[string]string{name: o.status}
	if o.deleted {
		f.deleted = append(f.deleted, name)
	}
	if o.err != nil {
		f.instanceErrs = []error{o.err}
	}
}

// Only an instance Compute Engine does not find is deleted: one it calls
// TERMINATED is stopped. A read that failed is an error, not a state.
func TestPinnedInstanceState(t *testing.T) {
	for _, tc := range oldInstances {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeGKE(3)
			f.leave(testName(testZone, 1))
			tc.answer(f, testName(testZone, 1))
			got, err := testProvider(f).PinnedInstanceState(t.Context(), cloud.Successor{Instance: testInstance(1)})
			if got != tc.want || !errors.Is(err, tc.err) || (err == nil) != (tc.err == nil) || f.instanceReads != 1 {
				t.Fatalf("state %q, %v after %d reads; want %q, %v", got, err, f.instanceReads, tc.want, tc.err)
			}
			if err != nil && !owntext.Is(err) {
				t.Fatalf("%q is not KubeNeuron's own text", err)
			}
			if len(f.calls) != 0 {
				t.Fatalf("reading the instance called %q", f.calls)
			}
		})
	}
	f := newFakeGKE(3)
	if got, err := testProvider(f).PinnedInstanceState(t.Context(), cloud.Successor{Instance: "not-an-instance"}); err == nil || got != addfirst.NotRead || f.instanceReads != 0 {
		t.Fatalf("%q, %v after %d reads; want an error without a read", got, err, f.instanceReads)
	}
}

// An instance that left its group is not deleted by that: the plan is not
// continued to the resize, in whichever phase it is, until Compute Engine no
// longer finds the instance.
func TestRemoveFirstStaysWhileTheInstanceIsNotDeleted(t *testing.T) {
	old := testName(testZone, 1)
	for name, prepare := range map[string]func(*testing.T, *fakeGKE) cloud.RemoveFirstPlan{
		"deleting": func(t *testing.T, f *fakeGKE) cloud.RemoveFirstPlan {
			plan := step(t, f, planRemoveFirst(t, f), cloud.RemoveFirstDeleting)
			f.leave(old)
			return plan
		},
		"deleting, size already back": func(t *testing.T, f *fakeGKE) cloud.RemoveFirstPlan {
			plan := step(t, f, planRemoveFirst(t, f), cloud.RemoveFirstDeleting)
			f.leave(old)
			f.groups[0].target++
			f.fill()
			return plan
		},
		"resizing": func(t *testing.T, f *fakeGKE) cloud.RemoveFirstPlan {
			plan := step(t, f, planRemoveFirst(t, f), cloud.RemoveFirstDeleting)
			f.leave(old)
			plan.Phase = cloud.RemoveFirstResizing
			return plan
		},
	} {
		for _, tc := range oldInstances {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				f := newFakeGKE(3)
				plan := prepare(t, f)
				tc.answer(f, old)
				before := sizes(f)
				p, plan := restarted(t, f, plan)
				got, err := p.ContinueRemoveFirst(t.Context(), plan)
				if tc.deleted {
					if err != nil {
						t.Fatalf("continue = %v; want the plan continued", err)
					}
					return
				}
				var left *removefirst.InstanceNotDeleted
				if !errors.As(err, &left) || left.State != tc.want || (tc.err != nil && !errors.Is(err, tc.err)) {
					t.Fatalf("continue = %v; want the instance %q, %v", err, tc.want, tc.err)
				}
				// A reader may see its text: it is without the cloud's.
				if !owntext.Is(left) || tc.err != nil && strings.Contains(left.Error(), tc.err.Error()) {
					t.Fatalf("%q is not KubeNeuron's own text", left)
				}
				waits := tc.want == addfirst.NotRead || tc.want == addfirst.Ending
				if errors.Is(err, cloud.ErrNeedsOperator) == waits {
					t.Fatalf("continue = %v; needs an operator: want %t", err, !waits)
				}
				if !reflect.DeepEqual(got, plan) || len(f.calls) != 0 || !slices.Equal(sizes(f), before) {
					t.Fatalf("plan %+v from %+v, calls %q, sizes %v", got, plan, f.calls, sizes(f))
				}
			})
		}
	}
}

// The plan goes on from the same place once the instance is deleted.
func TestRemoveFirstGoesOnOnceTheInstanceIsDeleted(t *testing.T) {
	f := newFakeGKE(3)
	old := testName(testZone, 1)
	plan := step(t, f, planRemoveFirst(t, f), cloud.RemoveFirstDeleting)
	f.leave(old)
	f.statuses = map[string]string{old: "STOPPING"}
	p, plan := restarted(t, f, plan)
	plan, err := p.ContinueRemoveFirst(t.Context(), plan)
	var left *removefirst.InstanceNotDeleted
	if !errors.As(err, &left) {
		t.Fatalf("continue = %v; want the instance not deleted yet", err)
	}
	f.deleted = append(f.deleted, old)
	plan = resize(t, f, plan)
	step(t, f, plan, cloud.RemoveFirstDone)
	if !slices.Equal(f.calls, []string{"setSize gpu 3"}) || !slices.Equal(sizes(f), []int32{3}) {
		t.Fatalf("calls %q sizes %v", f.calls, sizes(f))
	}
}

// A release that finds the old instance gone from its group keeps the
// successor and does not say that the instance was deleted: it can have been
// abandoned by the group, and still run.
func TestReleaseAfterTheOldInstanceLeftItsGroup(t *testing.T) {
	f := newFakeGKE(3)
	p := testProvider(f)
	s := created(t, p)
	f.leave(testName(testZone, 1))
	f.calls = nil
	err := p.ReleaseSuccessor(t.Context(), s)
	if !errors.Is(err, cloud.ErrNeedsOperator) || !errors.Is(err, addfirst.ErrOldInstanceGone) || len(f.calls) != 0 {
		t.Fatalf("release = %v, calls %q; want needs-operator, the instance gone, and no change", err, f.calls)
	}
	if strings.Contains(err.Error(), "deleted") {
		t.Fatalf("%q says that the instance was deleted", err)
	}
	if got, err := p.PinnedInstanceState(t.Context(), s); got != addfirst.Running || err != nil {
		t.Fatalf("state %q, %v; want the instance still running", got, err)
	}
}

// A group that no longer lists the old instance and does not hold the planned
// members does not show the successor in its place: the release changes
// nothing, and gives no reason to ask whether the instance was deleted.
func TestReleaseWithAnUnexpectedMemberDoesNotAskForTheOldInstance(t *testing.T) {
	f := newFakeGKE(3)
	p := testProvider(f)
	s := created(t, p)
	f.leave(testName(testZone, 1))
	f.groups[0].target++
	f.fill()
	f.calls = nil
	err := p.ReleaseSuccessor(t.Context(), s)
	if !errors.Is(err, cloud.ErrNeedsOperator) || errors.Is(err, addfirst.ErrOldInstanceGone) || len(f.calls) != 0 {
		t.Fatalf("release = %v, calls %q; want needs-operator without the old instance's end, and no change", err, f.calls)
	}
}
