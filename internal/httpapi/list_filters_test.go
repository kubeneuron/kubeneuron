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
	"time"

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

func TestListStateFilterIsMatchedWithoutCase(t *testing.T) {
	handler, closeStore := newOperationalHTTPServer(t)
	defer closeStore()

	for _, tc := range []struct{ path, state string }{
		{"/api/v1/incidents", "oPeN"},
		{"/api/v1/readiness", "eLiGiBlE"},
		{"/api/v1/candidates", "uPlOaDeD"},
		{"/api/v1/previews", "cOmPlEtE"},
		{"/api/v1/health-checks", "qUeUeD"},
		{"/api/v1/nodes/gpu-a/health-checks", "TiMeD_oUt"},
		{"/api/v1/simulations", "pErMiTtEd"},
		{"/api/v1/autonomy/plans", "aWaItInGaPpRoVaL"},
		{"/api/v1/runtime-contract-qualifications", "oBsErViNg"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			for state, want := range map[string]int{" " + tc.state + " ": http.StatusOK, "bogus": http.StatusBadRequest} {
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, operatorRequest(http.MethodGet, tc.path+"?state="+url.QueryEscape(state), "secret", ""))
				if rec.Code != want {
					t.Errorf("state %q = %d %s, want %d", state, rec.Code, rec.Body.String(), want)
				}
			}
		})
	}
}

func TestOperationalListFilters(t *testing.T) {
	handler, closeStore := newOperationalHTTPServer(t)
	defer closeStore()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest(http.MethodGet, "/api/v1/candidates?tenant=%20team-a%20&cluster=%20c1%20", "secret", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("padded tenant and cluster = %d %s, want 200", rec.Code, rec.Body.String())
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

func TestListTimeFilters(t *testing.T) {
	handler, closeStore := newOperationalHTTPServer(t)
	defer closeStore()

	// One upload gives both lists a record to include or exclude.
	rec := uploadWithActor(handler, "secret", "", "alice", "list-time")
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload = %d %s", rec.Code, rec.Body)
	}
	now := time.Now().UTC()
	before := now.Add(-time.Hour).Format(time.RFC3339)
	after := now.Add(time.Hour).Format(time.RFC3339)
	for _, path := range []string{"/api/v1/candidates", "/api/v1/audit-events"} {
		for _, tc := range []struct {
			key, value    string
			status, count int
		}{
			{"since", " " + before + " ", http.StatusOK, 1},
			{"since", " " + after + " ", http.StatusOK, 0},
			{"until", " " + before + " ", http.StatusOK, 0},
			{"until", " " + after + " ", http.StatusOK, 1},
			{"since", "   ", http.StatusBadRequest, 0},
			{"until", "   ", http.StatusBadRequest, 0},
			{"since", " yesterday ", http.StatusBadRequest, 0},
			{"until", " tomorrow ", http.StatusBadRequest, 0},
		} {
			target := path + "?" + tc.key + "=" + url.QueryEscape(tc.value)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, operatorRequest(http.MethodGet, target, "secret", ""))
			if rec.Code != tc.status {
				t.Errorf("%s = %d %s, want %d", target, rec.Code, rec.Body, tc.status)
				continue
			}
			var page struct {
				Items []json.RawMessage `json:"items"`
			}
			if rec.Code == http.StatusOK && (json.Unmarshal(rec.Body.Bytes(), &page) != nil || len(page.Items) != tc.count) {
				t.Errorf("%s = %s, want %d items", target, rec.Body, tc.count)
			}
		}
	}
}

func TestListTimeBounds(t *testing.T) {
	handler, closeStore := newOperationalHTTPServer(t)
	defer closeStore()

	const early = "2026-01-02T03:04:05Z"
	const late = "2026-01-02T03:04:06Z"
	const sameAsEarly = "2026-01-02T04:04:05+01:00"
	for _, path := range []string{
		"candidates", "previews", "health-checks", "nodes/gpu-a/health-checks",
		"simulations", "autonomy/plans", "runtime-contract-qualifications", "audit-events",
	} {
		t.Run(path, func(t *testing.T) {
			for _, tc := range []struct {
				since, until string
				status       int
			}{
				{early, "", http.StatusOK},
				{"", early, http.StatusOK},
				{early, late, http.StatusOK},
				{early, early, http.StatusOK},
				{" " + early + " ", " " + sameAsEarly + " ", http.StatusOK},
				{late, early, http.StatusBadRequest},
				{" " + late + " ", " " + sameAsEarly + " ", http.StatusBadRequest},
				{"2026-01-02T03:04:05.000000001Z", early, http.StatusBadRequest},
			} {
				query := url.Values{}
				if tc.since != "" {
					query.Set("since", tc.since)
				}
				if tc.until != "" {
					query.Set("until", tc.until)
				}
				target := "/api/v1/" + path + "?" + query.Encode()
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, operatorRequest(http.MethodGet, target, "secret", ""))
				if rec.Code != tc.status {
					t.Errorf("%s = %d %s, want %d", target, rec.Code, rec.Body, tc.status)
					continue
				}
				if rec.Code == http.StatusBadRequest {
					if marker := rec.Header().Get("KubeNeuron-Error"); marker != "v1" || rec.Body.String() != "until must not be before since\n" {
						t.Errorf("%s: KubeNeuron-Error = %q, body = %q", target, marker, rec.Body.String())
					}
				}
			}
		})
	}
}
