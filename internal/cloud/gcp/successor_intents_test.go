// SPDX-License-Identifier: Apache-2.0

package gcp

import (
	"errors"
	"net/http"
	"slices"
	"testing"

	"google.golang.org/api/googleapi"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// The replacement tells its caller when it deleted nothing: that the group
// no longer lists the pinned instance when no delete is sent, whatever
// Compute Engine has; that Compute Engine refused the delete, which still
// fails the call as before. A delete that runs, or one that fails otherwise,
// tells nothing of that. It tells of a delete that Compute Engine accepted,
// and of no other.
func TestAddFirstReplaceTellsAnInstanceGoneBeforeItsDelete(t *testing.T) {
	old := testName(testZone, 1)
	drop := func(f *fakeGKE, deleted bool) {
		f.groups[0].members = slices.DeleteFunc(f.groups[0].members, func(m member) bool { return m.Name == old })
		if deleted {
			f.deleted = append(f.deleted, old)
		}
	}
	notFound := refused(&googleapi.Error{Code: http.StatusNotFound, Message: "The resource was not found"})
	for _, tc := range []struct {
		name    string
		before  func(*fakeGKE)
		deletes int
		ok      bool
		found   addfirst.Finding
		sent    bool
	}{
		{name: "deleted by this call", deletes: 1, ok: true, sent: true},
		{name: "gone before the call", before: func(f *fakeGKE) { drop(f, true) }, ok: true, found: addfirst.InstanceGroupUnlisted},
		{name: "left the group, still in Compute Engine", before: func(f *fakeGKE) { drop(f, false) }, ok: true, found: addfirst.InstanceGroupUnlisted},
		{name: "refused, gone meanwhile", before: func(f *fakeGKE) {
			f.deleteErr = notFound
			f.beforeDelete = func() { drop(f, true) }
		}, deletes: 1, found: addfirst.DeleteRefused},
		{name: "refused, still listed", before: func(f *fakeGKE) { f.deleteErr = notFound }, deletes: 1, found: addfirst.DeleteRefused},
		{name: "unanswered", before: func(f *fakeGKE) {
			f.deleteErr = refused(&googleapi.Error{Code: http.StatusServiceUnavailable, Message: "backend error"})
		}, deletes: 1},
		{name: "accepted, its operation failed", before: func(f *fakeGKE) {
			f.deleteErr = addfirst.Accepted(&googleapi.Error{Code: http.StatusServiceUnavailable, Message: "backend error"})
		}, deletes: 1, sent: true},
		{name: "another machine left the group", before: func(f *fakeGKE) {
			f.groups[0].members = slices.DeleteFunc(f.groups[0].members, func(m member) bool { return m.Name == testName(testZone, 2) })
			f.groups[0].target--
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeGKE(3)
			p := testProvider(f)
			s := created(t, p)
			f.calls = nil
			if tc.before != nil {
				tc.before(f)
			}
			var found addfirst.Finding
			sent := false
			err := p.ReplaceWithSuccessorIntents(t.Context(), s, addfirst.Intents{Found: func(f addfirst.Finding) { found = f }, Sent: func() { sent = true }})
			if (err == nil) != tc.ok || (err != nil && !errors.Is(err, cloud.ErrNeedsOperator)) {
				t.Fatalf("replace = %v, want ok=%v or needs-operator", err, tc.ok)
			}
			if len(f.calls) != tc.deletes || found != tc.found || sent != tc.sent {
				t.Fatalf("calls=%q found=%d sent=%t, want %d deletes found=%d sent=%t", f.calls, found, sent, tc.deletes, tc.found, tc.sent)
			}
		})
	}
}
