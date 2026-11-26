// SPDX-License-Identifier: Apache-2.0

package gcp

import (
	"errors"
	"slices"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
)

// The recorded instance is listed only while it is a running member of its
// pool's group with nothing under way on it: one being deleted, recreated or
// stopped may be the delete running already. The autoscaler's own changes to
// the pool's size change nothing of that. The read never says that a delete
// runs or is done, and changes nothing.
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
		{name: "gone", setup: func(f *fakeGKE) {
			f.groups[0].members = slices.Delete(f.groups[0].members, 1, 2)
			f.deleted = append(f.deleted, name)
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
	// A read that fails is unknown, with its cause.
	p := newWithAPI(settings{project: testProject, location: testLocation, cluster: testCluster}, unavailableAPI{errors.New("no credentials")})
	if got, err := p.ObserveRemoveFirstDelete(t.Context(), testInstance(1), testPool, name); got != removefirst.Unknown || err == nil {
		t.Fatalf("unreadable: %q, %v", got, err)
	}
}
