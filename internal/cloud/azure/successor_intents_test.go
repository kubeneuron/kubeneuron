// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// The replacement tells its caller that the pool lists no machine for the
// pinned instance when the pool, still tagged for the operation, closes at its size
// before the request with no delete sent, and that Azure refused the delete,
// which still fails the call as before. A delete that runs or fails
// otherwise, a pool still a node larger, or a pool whose tag is already
// cleared tells nothing of that. It tells of a delete that Azure accepted, and
// of no other.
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
		found    addfirst.Finding
		sent     bool
	}{
		{name: "deleted by this call", deletes: true, sent: true},
		{name: "gone before the call", before: func(f *fakeAKS) { drop(f, true) }, found: addfirst.NoPoolMachine},
		{name: "refused", before: func(f *fakeAKS) {
			f.deleteErr = refused(armAnswer(http.StatusForbidden, "AuthorizationFailed"))
		}, deletes: true, operator: true, found: addfirst.MachineDeleteRefused},
		{name: "unanswered", before: func(f *fakeAKS) {
			f.deleteErr = errors.New("context deadline exceeded")
		}, deletes: true, operator: true},
		{name: "accepted, its end not read", before: func(f *fakeAKS) {
			f.deleteErr = addfirst.Accepted(errors.New("context deadline exceeded"))
		}, deletes: true, operator: true, sent: true},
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
				var found addfirst.Finding
				sent := false
				err := p.ReplaceWithSuccessorIntents(t.Context(), s, addfirst.Intents{Found: func(f addfirst.Finding) { found = f }, Sent: func() { sent = true }})
				if errors.Is(err, cloud.ErrNeedsOperator) != tc.operator || (!tc.operator && err != nil) {
					t.Fatalf("replace = %v, want needs-operator %v", err, tc.operator)
				}
				deleted := slices.Contains(f.calls, "delete "+testMachine(1).Name)
				if deleted != tc.deletes || found != tc.found || sent != tc.sent {
					t.Fatalf("calls=%q found=%d sent=%t, want delete %v found %d sent %t", f.calls, found, sent, tc.deletes, tc.found, tc.sent)
				}
			})
		})
	}
}

// A replacement that Azure is not asked to delete for never tells the delete
// as accepted, whatever stopped it.
func TestAddFirstReplaceNeverTellsADeleteItDidNotSend(t *testing.T) {
	leave := func(f *fakeAKS, name string) {
		f.machines = slices.DeleteFunc(f.machines, func(m machine) bool { return m.Name == name })
	}
	for name, before := range map[string]func(*fakeAKS, *cloud.Successor){
		"machines not read":     func(f *fakeAKS, _ *cloud.Successor) { f.onMachines = func() error { return errors.New("no answer") } },
		"tag gone":              func(f *fakeAKS, _ *cloud.Successor) { delete(f.tags, successorTag) },
		"no operation in tag":   func(f *fakeAKS, _ *cloud.Successor) { f.tags[successorTag] = "" },
		"another operation":     func(_ *fakeAKS, s *cloud.Successor) { s.Operation = "inc-2-a1" },
		"being replaced":        func(f *fakeAKS, _ *cloud.Successor) { f.tags[replacingTag] = "other" },
		"another planned size":  func(_ *fakeAKS, s *cloud.Successor) { s.State[stateCount] = "5" },
		"another planned node":  func(_ *fakeAKS, s *cloud.Successor) { s.State[stateMachine] = testMachine(2).Name },
		"successor gone":        func(f *fakeAKS, _ *cloud.Successor) { leave(f, testMachine(3).Name) },
		"another machine added": func(f *fakeAKS, _ *cloud.Successor) { f.count++; f.machines = append(f.machines, testMachine(9)) },
		"another machine gone":  func(f *fakeAKS, _ *cloud.Successor) { f.count--; leave(f, testMachine(2).Name) },
		"count lowered":         func(f *fakeAKS, _ *cloud.Successor) { f.count-- },
	} {
		t.Run(name, func(t *testing.T) {
			inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
				f := newFake(3)
				p := testProvider(f)
				s := prepare(t, p, newOperation(), cloud.SuccessorPlanned)
				s = prepare(t, p, s, cloud.SuccessorRequested)
				s = prepare(t, p, s, cloud.SuccessorCreated)
				before(f, &s)
				f.calls = nil
				err := p.ReplaceWithSuccessorIntents(t.Context(), s, addfirst.Intents{Sent: func() { t.Error("told as sent") }})
				if err == nil || len(f.calls) != 0 {
					t.Fatalf("replace = %v, calls %q; want it stopped with no write", err, f.calls)
				}
			})
		})
	}
}
