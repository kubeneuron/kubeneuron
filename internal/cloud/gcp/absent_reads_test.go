// SPDX-License-Identifier: Apache-2.0

package gcp

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/googleapis/gax-go/v2/apierror"
	"google.golang.org/api/googleapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// failedReads are answers of Google Cloud that do not give what was asked
// for and do not say that it is gone.
var failedReads = []struct {
	name string
	err  error
}{
	{"forbidden", status.Error(codes.PermissionDenied, "no access")},
	{"internal error", &googleapi.Error{Code: http.StatusInternalServerError}},
	{"unavailable", status.Error(codes.Unavailable, "try again")},
	{"deadline", context.DeadlineExceeded},
	{"transport", errors.New("connection reset")},
}

// Google Cloud says "not found" over HTTP or over gRPC: both are recognised,
// and no other code is.
func TestOnlyNotFoundOfEitherTransportReadsAsNotFound(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"HTTP not found", &googleapi.Error{Code: http.StatusNotFound}, true},
		{"gRPC not found", status.Error(codes.NotFound, "no such cluster"), true},
		{"HTTP gone", &googleapi.Error{Code: http.StatusGone}, false},
		{"HTTP forbidden", &googleapi.Error{Code: http.StatusForbidden}, false},
		{"HTTP internal error", &googleapi.Error{Code: http.StatusInternalServerError}, false},
		{"gRPC permission denied", status.Error(codes.PermissionDenied, "no access"), false},
		{"gRPC unavailable", status.Error(codes.Unavailable, "try again"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err, ok := apierror.FromError(tc.err)
			if !ok {
				t.Fatal("not an answer of the API")
			}
			if got := notFound(err); got != tc.want {
				t.Fatalf("not found = %t, want %t", got, tc.want)
			}
		})
	}
	if notFound(errors.New("404 not found")) {
		t.Fatal("the text of an error reads as not found")
	}
}

// Before a remove-first replacement, only an instance Compute Engine does not
// find is already gone: nothing to plan and no refusal. A read that failed is
// returned as it is.
func TestOnlyAMissingInstanceIsGoneBeforeARemoveFirst(t *testing.T) {
	f := newFakeGKE(3)
	f.deleted = []string{testName(testZone, 1)}
	p := testProvider(f)
	if _, err := p.PlanRemoveFirst(t.Context(), testInstance(1), removeFirstOp); !errors.Is(err, cloud.ErrRemoveFirstUnplanned) {
		t.Errorf("plan for a missing instance = %v, want none needed", err)
	}
	if err := p.CheckRemoveFirst(t.Context(), testInstance(1)); err != nil {
		t.Errorf("check of a missing instance = %v, want no refusal", err)
	}
	for _, tc := range failedReads {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeGKE(3)
			f.instanceErrs = []error{tc.err, tc.err}
			p := testProvider(f)
			if _, err := p.PlanRemoveFirst(t.Context(), testInstance(1), removeFirstOp); !errors.Is(err, tc.err) || errors.Is(err, cloud.ErrRemoveFirstUnplanned) {
				t.Errorf("plan = %v, want the error of the read", err)
			}
			if err := p.CheckRemoveFirst(t.Context(), testInstance(1)); !errors.Is(err, tc.err) {
				t.Errorf("check = %v, want the error of the read", err)
			}
		})
	}
}

// A pool is gone only when the cluster was read and does not list it, and
// only after the delete does that need an operator.
func TestOnlyAReadClusterSaysThatThePoolIsGone(t *testing.T) {
	for _, phase := range []cloud.RemoveFirstPhase{cloud.RemoveFirstPlanned, cloud.RemoveFirstResizing} {
		t.Run(string(phase), func(t *testing.T) {
			f := newFakeGKE(3)
			plan := planRemoveFirst(t, f)
			plan.Phase = phase
			for _, tc := range failedReads {
				f.clusterErr = tc.err
				if _, err := testProvider(f).ContinueRemoveFirst(t.Context(), plan); !errors.Is(err, tc.err) || errors.Is(err, removefirst.ErrPoolGone) {
					t.Errorf("%s: %v, want the error of the read", tc.name, err)
				}
			}
			f.clusterErr = nil
			plan.Pool = "removed-pool"
			_, err := testProvider(f).ContinueRemoveFirst(t.Context(), plan)
			var refusal *removefirst.PoolRestriction
			started := phase != cloud.RemoveFirstPlanned
			if errors.Is(err, removefirst.ErrPoolGone) != started || errors.Is(err, cloud.ErrNeedsOperator) != started || errors.As(err, &refusal) == started {
				t.Errorf("missing pool: %v, delete sent %t", err, started)
			}
			if len(f.calls) != 0 {
				t.Errorf("wrote %q", f.calls)
			}
		})
	}
}

// A recorded pool that the cluster no longer lists says nothing of its
// instance, even one Compute Engine does not find.
func TestAMissingPoolDoesNotReadAsADeletedInstance(t *testing.T) {
	f := newFakeGKE(3)
	name := testName(testZone, 1)
	f.leave(name)
	f.deleted = []string{name}
	for pool, want := range map[string]removefirst.Observation{testPool: removefirst.Deleted, "removed-pool": removefirst.Unknown} {
		if got, err := testProvider(f).ObserveRemoveFirstDelete(t.Context(), testInstance(1), pool, name); got != want || err != nil {
			t.Errorf("pool %s: observation %q, %v; want %q", pool, got, err, want)
		}
	}
}

// A resize GKE no longer lists leaves the successor to the group; a resize
// that could not be read stops there.
func TestOnlyAMissingResizeIsPassedOver(t *testing.T) {
	requested := func(t *testing.T) (*fakeGKE, *Provider, cloud.Successor) {
		t.Helper()
		f := newFakeGKE(3)
		p := testProvider(f)
		return f, p, prepare(t, p, newOperation(), cloud.SuccessorRequested)
	}
	f, p, s := requested(t)
	f.operationErr = errNoOperation
	if got, err := p.PrepareSuccessor(t.Context(), s); err != nil || got.Phase != cloud.SuccessorCreated {
		t.Errorf("missing resize: phase %q, %v; want the successor of the group", got.Phase, err)
	}
	for _, tc := range failedReads {
		t.Run(tc.name, func(t *testing.T) {
			f, p, s := requested(t)
			f.operationErr = tc.err
			if got, err := p.PrepareSuccessor(t.Context(), s); !errors.Is(err, tc.err) || got.Phase != cloud.SuccessorRequested {
				t.Fatalf("phase %q, %v; want the error of the read", got.Phase, err)
			}
		})
	}
}

// A pool or a group that could not be read is no finished replacement.
func TestAFailedPoolReadIsNotASettledReplacement(t *testing.T) {
	for _, tc := range failedReads {
		for read, fail := range map[string]func(f *fakeGKE){
			"cluster": func(f *fakeGKE) { f.clusterErr = tc.err },
			"members": func(f *fakeGKE) { f.membersErr = tc.err },
			"group":   func(f *fakeGKE) { f.groupErr = tc.err },
		} {
			t.Run(tc.name+"/"+read, func(t *testing.T) {
				f := newFakeGKE(3)
				p := testProvider(f)
				s := created(t, p)
				fail(f)
				if got, err := p.ObserveSuccessorReplacement(t.Context(), s); got != addfirst.Unknown || !errors.Is(err, tc.err) {
					t.Fatalf("observation %q, %v; want unknown with the error of the read", got, err)
				}
			})
		}
	}
}
