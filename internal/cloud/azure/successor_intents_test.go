// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"errors"
	"slices"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// The replacement tells its caller that the pool lists no machine for the
// pinned instance when the pool, still tagged for the operation, closes at its size
// before the request with no delete sent. A delete that runs, a pool still a
// node larger, or a pool whose tag is already cleared tells nothing.
func TestAddFirstReplaceTellsAMachineGoneBeforeItsDelete(t *testing.T) {
	drop := func(f *fakeAKS, shrink bool) {
		f.machines = slices.DeleteFunc(f.machines, func(m machine) bool { return m.Name == testMachine(1).Name })
		if shrink {
			f.count--
		}
	}
	for _, tc := range []struct {
		name     string
		before   func(*fakeAKS)
		deletes  bool
		operator bool
		gone     bool
	}{
		{name: "deleted by this call", deletes: true},
		{name: "gone before the call", before: func(f *fakeAKS) { drop(f, true) }, gone: true},
		{name: "gone, pool still a node larger", before: func(f *fakeAKS) { drop(f, false) }, operator: true},
		{name: "gone, tag already cleared", before: func(f *fakeAKS) {
			drop(f, true)
			delete(f.tags, successorTag)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
				f := newFake(3)
				p := testProvider(f)
				s := prepare(t, p, newOperation(), cloud.SuccessorPlanned)
				s = prepare(t, p, s, cloud.SuccessorRequested)
				s = prepare(t, p, s, cloud.SuccessorCreated)
				f.calls = nil
				if tc.before != nil {
					tc.before(f)
				}
				gone := false
				err := p.ReplaceWithSuccessorIntents(t.Context(), s, addfirst.Intents{Found: func(f addfirst.Finding) {
					if f != addfirst.NoPoolMachine {
						t.Fatalf("found %d", f)
					}
					gone = true
				}})
				if errors.Is(err, cloud.ErrNeedsOperator) != tc.operator || (!tc.operator && err != nil) {
					t.Fatalf("replace = %v, want needs-operator %v", err, tc.operator)
				}
				deleted := slices.Contains(f.calls, "delete "+testMachine(1).Name)
				if deleted != tc.deletes || gone != tc.gone {
					t.Fatalf("calls=%q gone=%v, want delete %v gone %v", f.calls, gone, tc.deletes, tc.gone)
				}
			})
		})
	}
}
