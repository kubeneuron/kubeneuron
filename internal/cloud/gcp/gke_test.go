// SPDX-License-Identifier: Apache-2.0

package gcp

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	compute "cloud.google.com/go/compute/apiv1"
	container "cloud.google.com/go/container/apiv1"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
)

// Only Compute Engine's answer to the delete request itself can refuse it,
// and then only a 4xx other than a timeout: the request was not accepted.
// An operation that ends in an error, a 5xx, a timeout or a lost connection
// leaves open whether the delete runs. A refusal reads as the answer. An
// operation that ends in an error, or is not read, is a delete that was
// accepted all the same.
func TestDeleteInstancesRefusesOnlyTheRequest(t *testing.T) {
	for _, tc := range []struct {
		name string
		// answer is the status of the answer to the delete request, 0 a
		// connection lost before it; failed, of the operation once done.
		answer, failed int
		refused        bool
	}{
		{name: "bad request", answer: http.StatusBadRequest, refused: true},
		{name: "forbidden", answer: http.StatusForbidden, refused: true},
		{name: "not found", answer: http.StatusNotFound, refused: true},
		{name: "conflict", answer: http.StatusConflict, refused: true},
		{name: "precondition failed", answer: http.StatusPreconditionFailed, refused: true},
		{name: "rate limited", answer: http.StatusTooManyRequests, refused: true},
		{name: "request timeout", answer: http.StatusRequestTimeout},
		{name: "server error", answer: http.StatusInternalServerError},
		{name: "unavailable", answer: http.StatusServiceUnavailable},
		{name: "connection lost", answer: 0},
		{name: "operation failed", answer: http.StatusOK, failed: http.StatusForbidden},
		{name: "operation done", answer: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/deleteInstances") && tc.answer == 0:
					conn, _, err := w.(http.Hijacker).Hijack()
					if err == nil {
						_ = conn.Close()
					}
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/deleteInstances") && tc.answer != http.StatusOK:
					w.WriteHeader(tc.answer)
					_, _ = fmt.Fprintf(w, `{"error":{"code":%d,"message":"answer %d"}}`, tc.answer, tc.answer)
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/deleteInstances"):
					_, _ = fmt.Fprint(w, `{"name":"operation-1","status":"RUNNING"}`)
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/operations/operation-1") && tc.failed != 0:
					_, _ = fmt.Fprintf(w, `{"name":"operation-1","status":"DONE","httpErrorStatusCode":%d,"httpErrorMessage":"FORBIDDEN"}`, tc.failed)
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/operations/operation-1"):
					_, _ = fmt.Fprint(w, `{"name":"operation-1","status":"DONE"}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			groups, err := compute.NewInstanceGroupManagersRESTClient(t.Context(), option.WithEndpoint(srv.URL), option.WithHTTPClient(srv.Client()))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = groups.Close() }()
			api := &sdkAPI{groups: groups}
			err = api.DeleteInstances(t.Context(), groupRef{project: testProject, zone: testZone, name: "gke-training-gpu-a-grp"}, []string{testName(testZone, 1)}, "request-1")
			if tc.answer == http.StatusOK && tc.failed == 0 {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if accepted := tc.answer == http.StatusOK; err == nil || errors.Is(err, removefirst.ErrRefused) != tc.refused || errors.Is(err, addfirst.ErrAccepted) != accepted {
				t.Fatalf("err = %v; want refused %t, accepted %t", err, tc.refused, accepted)
			}
			if strings.Contains(err.Error(), addfirst.ErrAccepted.Error()) {
				t.Fatalf("err = %v; want the operation's error, as it reads", err)
			}
			var answer *googleapi.Error
			if tc.failed != 0 && (!errors.As(err, &answer) || answer.Code != tc.failed) {
				t.Fatalf("err = %v; want the operation's own error in it", err)
			}
			if tc.refused && (!errors.As(err, &answer) || answer.Code != tc.answer || !strings.Contains(err.Error(), fmt.Sprintf("answer %d", tc.answer)) || strings.Contains(err.Error(), removefirst.ErrRefused.Error())) {
				t.Fatalf("err = %v; want the answer, as it reads", err)
			}
		})
	}
}

// Only a 404 is an operation that GKE does not list.
func TestOperationTellsAMissingOne(t *testing.T) {
	for _, tc := range []struct {
		answer  int
		missing bool
	}{
		{answer: http.StatusOK},
		{answer: http.StatusNotFound, missing: true},
		{answer: http.StatusForbidden},
		{answer: http.StatusBadRequest},
	} {
		t.Run(http.StatusText(tc.answer), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.answer)
				if tc.answer == http.StatusOK {
					_, _ = fmt.Fprint(w, `{"name":"operation-1","status":"DONE"}`)
					return
				}
				_, _ = fmt.Fprintf(w, `{"error":{"code":%d,"message":"answer %d"}}`, tc.answer, tc.answer)
			}))
			defer srv.Close()
			clusters, err := container.NewClusterManagerRESTClient(t.Context(), option.WithEndpoint(srv.URL), option.WithHTTPClient(srv.Client()))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = clusters.Close() }()
			got, err := (&sdkAPI{clusters: clusters, settings: settings{project: testProject, location: testLocation}}).Operation(t.Context(), "operation-1")
			if (err == nil) != (tc.answer == http.StatusOK) || (err == nil && got.Status != opDone) || errors.Is(err, errNoOperation) != tc.missing {
				t.Fatalf("operation %+v, %v; want missing %t", got, err, tc.missing)
			}
		})
	}
}

// Only a 404 is an instance that is no more; its state is the one Compute
// Engine gives, and any other answer is an error.
func TestInstanceReadsTheState(t *testing.T) {
	for _, tc := range []struct {
		answer int
		status string
		gone   bool
	}{
		{answer: http.StatusOK, status: "TERMINATED"},
		{answer: http.StatusNotFound, gone: true},
		{answer: http.StatusForbidden},
		{answer: http.StatusBadRequest},
	} {
		t.Run(http.StatusText(tc.answer), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.answer)
				if tc.answer == http.StatusOK {
					_, _ = fmt.Fprintf(w, `{"name":"x","status":%q}`, tc.status)
					return
				}
				_, _ = fmt.Fprintf(w, `{"error":{"code":%d,"message":"answer %d"}}`, tc.answer, tc.answer)
			}))
			defer srv.Close()
			instances, err := compute.NewInstancesRESTClient(t.Context(), option.WithEndpoint(srv.URL), option.WithHTTPClient(srv.Client()))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = instances.Close() }()
			got, err := (&sdkAPI{instances: instances}).Instance(t.Context(), instance{project: testProject, zone: testZone, name: "x"})
			if got.Status != tc.status || (err == nil) != (tc.answer == http.StatusOK) || errors.Is(err, errGone) != tc.gone {
				t.Fatalf("state %q, %v; want %q, gone %t", got.Status, err, tc.status, tc.gone)
			}
		})
	}
}
