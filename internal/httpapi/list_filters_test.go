// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

type recordingIncidentLister struct {
	*fakeOperator
	states []string
	node   string
}

func (r *recordingIncidentLister) ListIncidents(_ context.Context, states []string, node string, _ int) ([]*types.Incident, error) {
	r.states, r.node = states, node
	return nil, nil
}

func TestIncidentListStateFilterIsMatchedWithoutCase(t *testing.T) {
	op := &recordingIncidentLister{fakeOperator: &fakeOperator{}}
	handler := operatorServer(op, "secret")

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest(http.MethodGet, "/api/v1/incidents?state="+url.QueryEscape("open, Resolved ,needs_human")+"&node="+url.QueryEscape(" gpu-a "), "secret", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("list = %d %s", rec.Code, rec.Body.String())
	}
	if want := []string{"OPEN", "RESOLVED", "NEEDS_HUMAN"}; !reflect.DeepEqual(op.states, want) {
		t.Fatalf("states = %q, want %q", op.states, want)
	}
	if op.node != "gpu-a" {
		t.Fatalf("node = %q, want it trimmed", op.node)
	}

	for _, state := range []string{"bogus", "OPEN,", "OPEN,,RESOLVED"} {
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, operatorRequest(http.MethodGet, "/api/v1/incidents?state="+url.QueryEscape(state), "secret", ""))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "is not an incident state: send one or more of OPEN, ") {
			t.Fatalf("state %q = %d %s, want 400", state, rec.Code, rec.Body.String())
		}
	}
}

func TestOperationalListStateFilterIsMatchedWithoutCase(t *testing.T) {
	handler, closeStore := newOperationalHTTPServer(t)
	defer closeStore()

	for _, path := range []string{
		"/api/v1/candidates?state=UPLOADED",
		"/api/v1/previews?state=Complete",
		"/api/v1/health-checks?state=%20queued%20",
		"/api/v1/nodes/gpu-a/health-checks?state=TIMED_OUT",
		"/api/v1/simulations?state=Permitted",
		"/api/v1/autonomy/plans?state=awaitingapproval",
		"/api/v1/runtime-contract-qualifications?state=observing",
		"/api/v1/candidates?tenant=%20team-a%20&cluster=%20c1%20",
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, operatorRequest(http.MethodGet, path, "secret", ""))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s = %d %s, want 200", path, rec.Code, rec.Body.String())
		}
	}
	for path, want := range map[string]string{
		"/api/v1/candidates?state=bogus":                       "send one of uploaded, revoked",
		"/api/v1/health-checks?state=permitted":                "send one of queued, completed, blocked, failed, cancelled, timed_out",
		"/api/v1/simulations?state=completed":                  "send one of permitted, blocked",
		"/api/v1/autonomy/plans?state=open":                    "send one of Draft, Simulated,",
		"/api/v1/runtime-contract-qualifications?state=queued": "send one of Observing, ReadyForApproval, Invalidated, Expired",
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, operatorRequest(http.MethodGet, path, "secret", ""))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "is not a state of this list: "+want) {
			t.Fatalf("%s = %d %s, want 400 with %q", path, rec.Code, rec.Body.String(), want)
		}
	}
}

func TestOperationalListStateFilterFindsTheStoredItem(t *testing.T) {
	handler, closeStore := newOperationalHTTPServer(t)
	defer closeStore()
	request := operatorRequest(http.MethodPost, "/api/v1/candidates?actor=alice", "secret", `apiVersion: kubeneuron.io/v1alpha1
kind: CandidateConfiguration
accelerator_profiles:
  - name: nvidia-a100
    node_selector: {pool: a100}
    vendor: nvidia
    profile_digest: sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
    driver_version: "550.54.15"
    runtime_version: dcgm-3.3.5
    profile_uid: profile-uid
    profile_generation: 1
    max_report_age: 5m
`)
	request.Header.Set("Content-Type", "application/yaml")
	request.Header.Set("Idempotency-Key", "list-filter")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, request)
	if rec.Code != http.StatusCreated {
		t.Fatalf("candidate create = %d %s", rec.Code, rec.Body.String())
	}
	for state, want := range map[string]int{"UPLOADED": 1, " uploaded ": 1, "Revoked": 0} {
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, operatorRequest(http.MethodGet, "/api/v1/candidates?state="+url.QueryEscape(state), "secret", ""))
		var page struct {
			Items []json.RawMessage `json:"items"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &page) != nil || len(page.Items) != want {
			t.Fatalf("state %q = %d %s, want %d items", state, rec.Code, rec.Body.String(), want)
		}
	}
}
