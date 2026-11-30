// SPDX-License-Identifier: Apache-2.0

package gcp

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
)

// The recorded instance is listed only while it is a running member of its
// pool's group with nothing under way on it: one being deleted, recreated or
// stopped may be the delete running already. The autoscaler's own changes to
// the pool's size change nothing of that. It is deleted only when its pool's
// group in its zone no longer lists it and Compute Engine has no instance of
// the name; either alone, or a read that fails, says nothing. The read never
// says that a delete runs, and changes nothing.
func TestObserveRemoveFirstDeleteListsOnlyARunningMember(t *testing.T) {
	name := testName(testZone, 1)
	for _, tc := range []struct {
		name          string
		setup         func(*fakeGKE)
		pool, machine string
		want          removefirst.Observation
		failed        bool
	}{
		{name: "running member", pool: testPool, machine: name, want: removefirst.Listed},
		{name: "being deleted", setup: func(f *fakeGKE) { f.groups[0].members[1].Action = "DELETING" }, pool: testPool, machine: name},
		{name: "being abandoned", setup: func(f *fakeGKE) { f.groups[0].members[1].Action = "ABANDONING" }, pool: testPool, machine: name},
		{name: "being recreated", setup: func(f *fakeGKE) { f.groups[0].members[1].Action = "RECREATING" }, pool: testPool, machine: name},
		{name: "stopping", setup: func(f *fakeGKE) { f.groups[0].members[1].Status = "STOPPING" }, pool: testPool, machine: name},
		{name: "stopped", setup: func(f *fakeGKE) { f.groups[0].members[1].Status = "TERMINATED" }, pool: testPool, machine: name},
		{name: "gone", setup: gone, pool: testPool, machine: name, want: removefirst.Deleted},
		{name: "gone from Compute Engine, still in its group", setup: func(f *fakeGKE) { f.deleted = append(f.deleted, name) }, pool: testPool, machine: name},
		{name: "gone from Compute Engine, its group deleting it", setup: func(f *fakeGKE) {
			f.groups[0].members[1].Action = "DELETING"
			f.deleted = append(f.deleted, name)
		}, pool: testPool, machine: name},
		{name: "gone, recorded in another pool", setup: gone, pool: "system", machine: name},
		{name: "gone, recorded as another machine", setup: gone, pool: testPool, machine: testName(testZone, 2)},
		{name: "gone, cluster unreadable", setup: func(f *fakeGKE) { gone(f); f.clusterErr = errors.New("deadline exceeded") }, pool: testPool, machine: name, failed: true},
		{name: "gone, group unreadable", setup: func(f *fakeGKE) { gone(f); f.membersErr = errors.New("deadline exceeded") }, pool: testPool, machine: name, failed: true},
		{name: "gone, second instance read fails", setup: func(f *fakeGKE) {
			gone(f)
			f.instanceErrs = []error{nil, errors.New("Required 'compute.instances.get' permission")}
		}, pool: testPool, machine: name, failed: true},
		{name: "gone from its group, an instance of the name outside it", setup: func(f *fakeGKE) {
			f.groups[0].members = slices.Delete(f.groups[0].members, 1, 2)
			f.instanceErrs = []error{errGone}
		}, pool: testPool, machine: name},
		{name: "no longer a member", setup: func(f *fakeGKE) { f.groups[0].members = slices.Delete(f.groups[0].members, 1, 2) }, pool: testPool, machine: name, failed: true},
		{name: "recorded in another pool", pool: "system", machine: name},
		{name: "recorded as another machine", pool: testPool, machine: testName(testZone, 2)},
		{name: "nothing recorded"},
		{name: "the autoscaler grew the pool", setup: func(f *fakeGKE) {
			f.groups[0].target++
			f.groups[0].grow(f.groups[0].target, nil)
		}, pool: testPool, machine: name, want: removefirst.Listed},
		{name: "the autoscaler removed another node", setup: func(f *fakeGKE) {
			f.groups[0].members = slices.Delete(f.groups[0].members, 2, 3)
			f.groups[0].target--
			f.groups[0].stable = false
		}, pool: testPool, machine: name, want: removefirst.Listed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := autoscaled(3)
			if tc.setup != nil {
				tc.setup(f)
			}
			got, err := testProvider(f).ObserveRemoveFirstDelete(t.Context(), testInstance(1), tc.pool, tc.machine)
			if got != tc.want || (err != nil) != tc.failed || len(f.calls) != 0 {
				t.Fatalf("%q, %v, calls %q; want %q", got, err, f.calls, tc.want)
			}
		})
	}
	// The zone is the recorded instance's: a pool with no group there says
	// nothing of an instance of that name, even one Compute Engine lacks.
	f := autoscaled(3)
	other := strings.Replace(name, testZone[len(testZone)-1:]+"-", "z-", 1)
	f.deleted = append(f.deleted, other)
	if got, err := testProvider(f).ObserveRemoveFirstDelete(t.Context(), testProject+"/us-central1-z/"+other, testPool, other); got != removefirst.Unknown || err != nil {
		t.Fatalf("zone without a group: %q, %v", got, err)
	}
	// A read that fails is unknown, with its cause.
	p := newWithAPI(settings{project: testProject, location: testLocation, cluster: testCluster}, unavailableAPI{errors.New("no credentials")})
	if got, err := p.ObserveRemoveFirstDelete(t.Context(), testInstance(1), testPool, name); got != removefirst.Unknown || err == nil {
		t.Fatalf("unreadable: %q, %v", got, err)
	}
}

// gone deletes the second instance from its group and from Compute Engine,
// as a finished delete leaves it.
func gone(f *fakeGKE) {
	f.groups[0].members = slices.Delete(f.groups[0].members, 1, 2)
	f.deleted = append(f.deleted, testName(testZone, 1))
}
