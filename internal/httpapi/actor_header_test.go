// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/operations"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func uploadWithActor(handler http.Handler, token, query, header, key string) *httptest.ResponseRecorder {
	req := operatorRequest(http.MethodPost, "/api/v1/candidates"+query, token, fuzzCandidateYAML)
	req.Header.Set("Content-Type", "application/yaml")
	req.Header.Set("Idempotency-Key", key)
	if header != "" {
		req.Header.Set(ActorHeader, header)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestCandidateActorHeader(t *testing.T) {
	for _, tc := range []struct {
		name, token, query, header, want, refusal string
	}{
		{"header", "secret", "", "%20Ann+Lee%2Fops%20", "token:Ann+Lee/ops", ""},
		{"query", "secret", "?actor=Ann+Lee", "", "token:Ann Lee", ""},
		{"header wins", "secret", "?actor=bob", "Ann%2BLee%20ops", "token:Ann+Lee ops", ""},
		{"blank header", "secret", "?actor=bob", "%20", "token:bob", ""},
		{"no claim", "secret", "", "%20", "", "actor is required"},
		{"bad escape", "secret", "?actor=bob", "bad%zz", "", ActorHeader},
		{"authenticated actor", "named", "?actor=bob", "alice", "operator", ""},
		{"authenticated without claim", "named", "", "", "operator", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler, closeStore := newOperationalHTTPServer(t, roleTokenAuthenticator{"named": {Actor: "operator", Method: "kubernetes"}})
			defer closeStore()
			rec := uploadWithActor(handler, tc.token, tc.query, tc.header, "candidate-actor")
			if tc.refusal != "" {
				if rec.Header().Get("KubeNeuron-Error") != "v1" {
					t.Error("unmarked upload refusal can trigger a query retry")
				}
				if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.refusal) {
					t.Fatalf("upload = %d %s, want 400 containing %q", rec.Code, rec.Body, tc.refusal)
				}
				return
			}
			var candidate operations.CandidateConfiguration
			if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &candidate) != nil || candidate.Actor != tc.want {
				t.Fatalf("upload = %d %s, want 201 with actor %q", rec.Code, rec.Body, tc.want)
			}
		})
	}
}

// An audit filter selects the actor stored on the event, independently of
// the operator reading it. Only a filter taken from the header is acknowledged.
func TestAuditActorHeader(t *testing.T) {
	handler, closeStore := newOperationalHTTPServer(t, roleTokenAuthenticator{"named": {Actor: "operator", Method: "kubernetes"}})
	defer closeStore()
	for _, actor := range []string{"Ann%2BLee+ops", "bob"} {
		rec := uploadWithActor(handler, "secret", "?actor="+actor, "", "seed-"+actor)
		if rec.Code != http.StatusCreated {
			t.Fatalf("seed upload = %d %s", rec.Code, rec.Body)
		}
	}

	const ann, bob = "token:Ann+Lee ops", "token:bob"
	for _, tc := range []struct {
		name, query, header, ack string
		want                     []string
	}{
		{"header", "", "%20token:Ann+Lee%20ops%20", "applied", []string{ann}},
		{"query", "?actor=token:bob", "", "", []string{bob}},
		{"header wins", "?actor=token:bob", "token%3AAnn%2BLee%20ops", "applied", []string{ann}},
		{"blank header", "?actor=token:bob", "%20", "", []string{bob}},
		{"sender only", "", "", "", []string{ann, bob}},
		{"unfiltered", "", "%20", "", []string{ann, bob}},
		{"exact match only", "", "bob", "applied", []string{}},
		{"bad escape", "?actor=token:bob", "bad%zz", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := operatorRequest(http.MethodGet, "/api/v1/audit-events"+tc.query, "named", "")
			req.Header.Set(ActorHeader, "token:someone-else")
			if tc.header != "" {
				req.Header.Set(AuditActorHeader, tc.header)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			response := rec.Result()
			defer func() { _ = response.Body.Close() }()
			if got := response.Header.Get("X-KubeNeuron-Actor-Filter"); got != tc.ack {
				t.Errorf("filter acknowledgement = %q, want %q", got, tc.ack)
			}
			if tc.want == nil {
				if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), AuditActorHeader) {
					t.Fatalf("audit = %d %s, want 400 naming %s", rec.Code, rec.Body, AuditActorHeader)
				}
				return
			}
			if response.Header.Get("Cache-Control") != "no-store" || !slices.Contains(response.Header.Values("Vary"), AuditActorHeader) {
				t.Errorf("audit headers = %v, want no-store and Vary on %s", response.Header, AuditActorHeader)
			}
			var page struct {
				Items []types.OperationalAuditEvent `json:"items"`
			}
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &page) != nil {
				t.Fatalf("audit = %d %s", rec.Code, rec.Body)
			}
			var got []string
			for _, event := range page.Items {
				got = append(got, event.Actor)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("audit actors = %q, want %q", got, tc.want)
			}
		})
	}
}
