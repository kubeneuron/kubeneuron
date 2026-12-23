// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/safety"
)

// resumeRequest is a DELETE /api/v1/pause with header as its ActorHeader,
// when not empty.
func resumeRequest(path, token, header, body string) *http.Request {
	req := operatorRequest(http.MethodDelete, path, token, body)
	if header != "" {
		req.Header.Set(ActorHeader, header)
	}
	return req
}

// A resume takes its actor from the header, so the name stays out of the
// request line; a client that sends it in the query, as clients before this
// one do, still resumes. The body of a resume is not read.
func TestResumeTakesTheActorFromTheHeaderOrTheQuery(t *testing.T) {
	for _, tc := range []struct {
		name, path, header, body string
		actor                    string
	}{
		{"header", "/api/v1/pause", "alice", "", "token:alice"},
		{"path-escaped header", "/api/v1/pause", "Ann%20Lee%2Fops", "", "token:Ann Lee/ops"},
		{"query of an earlier client", "/api/v1/pause?actor=bob", "", "", "token:bob"},
		{"header over query", "/api/v1/pause?actor=bob", "carol", "", "token:carol"},
		{"blank header keeps the query", "/api/v1/pause?actor=bob", "%20", "", "token:bob"},
		{"body not read", "/api/v1/pause?actor=bob", "", `{"actor":"dave"}`, "token:bob"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op := &pauseRecorder{fakeOperator: &fakeOperator{paused: true}}
			rec := httptest.NewRecorder()
			operatorServer(op, "secret").ServeHTTP(rec, resumeRequest(tc.path, "secret", tc.header, tc.body))
			if rec.Code != http.StatusNoContent || op.paused {
				t.Fatalf("resume = %d %s, paused %v", rec.Code, rec.Body.String(), op.paused)
			}
			if !reflect.DeepEqual(op.actors, []string{tc.actor}) {
				t.Fatalf("actors %q, want %q", op.actors, tc.actor)
			}
		})
	}
	for _, tc := range []struct{ name, path, header, want string }{
		{"no actor", "/api/v1/pause", "", "actor is required"},
		{"a blank header and no query", "/api/v1/pause", "%20", "actor is required"},
		{"a header not path-escaped", "/api/v1/pause?actor=bob", "50%zz", ActorHeader},
	} {
		t.Run("refused: "+tc.name, func(t *testing.T) {
			op := &pauseRecorder{fakeOperator: &fakeOperator{paused: true}}
			rec := httptest.NewRecorder()
			operatorServer(op, "secret").ServeHTTP(rec, resumeRequest(tc.path, "secret", tc.header, ""))
			if rec.Header().Get("KubeNeuron-Error") != "v1" {
				t.Error("unmarked resume refusal can trigger a query retry")
			}
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.want) || !op.paused || len(op.actors) != 0 {
				t.Fatalf("resume = %d %s, paused %v, actors %q; want 400 %q and still paused", rec.Code, rec.Body.String(), op.paused, op.actors, tc.want)
			}
		})
	}
}

func TestPauseActorPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name, query, header, body, actor string
	}{
		{"body first", "?actor=bob", "carol", `{"actor":"alice"}`, "token:alice"},
		{"header only", "", "Ann%20Lee%2Fops", "{}", "token:Ann Lee/ops"},
		{"query only", "?actor=bob", "", "{}", "token:bob"},
		{"header before query", "?actor=bob", "carol", `{"actor":" "}`, "token:carol"},
		{"blank header keeps query", "?actor=bob", "%20", "{}", "token:bob"},
		{"no claim", "", "%20", "{}", ""},
		{"bad escape", "?actor=bob", "%zz", "{}", ""},
		{"body required", "", "carol", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op := &pauseRecorder{fakeOperator: &fakeOperator{}}
			req := operatorRequest(http.MethodPost, "/api/v1/pause"+tc.query, "secret", tc.body)
			if tc.header != "" {
				req.Header.Set(ActorHeader, tc.header)
			}
			rec := httptest.NewRecorder()
			operatorServer(op, "secret").ServeHTTP(rec, req)
			if tc.actor == "" {
				if rec.Code != http.StatusBadRequest || op.paused || len(op.actors) != 0 {
					t.Fatalf("pause = %d %s, actors %q, want 400 and no change", rec.Code, rec.Body, op.actors)
				}
				return
			}
			if rec.Code != http.StatusNoContent || !op.paused || !reflect.DeepEqual(op.actors, []string{tc.actor}) {
				t.Fatalf("pause = %d %s, actors %q, want %q", rec.Code, rec.Body, op.actors, tc.actor)
			}
		})
	}
}

// With a Kubernetes identity the API records the reviewed user, whatever the
// body, header or query claims.
func TestPauseAndResumeByAKubernetesIdentityIgnoreTheClaimedActor(t *testing.T) {
	pause := operatorRequest(http.MethodPost, "/api/v1/pause?actor=bob", "k8s-token", "{}")
	pause.Header.Set(ActorHeader, "carol")
	pauseWithBody := operatorRequest(http.MethodPost, "/api/v1/pause?actor=bob", "k8s-token", "{\"actor\":\"alice\"}")
	pauseWithBody.Header.Set(ActorHeader, "carol")
	for _, req := range []*http.Request{
		pause, pauseWithBody,
		resumeRequest("/api/v1/pause", "k8s-token", "alice", ""),
		resumeRequest("/api/v1/pause?actor=alice", "k8s-token", "", ""),
		resumeRequest("/api/v1/pause", "k8s-token", "", ""),
	} {
		op := &pauseRecorder{fakeOperator: &fakeOperator{paused: true}}
		s := New(&registrationBackend{})
		s.EnableOperatorAPI(op, "secret")
		s.SetOperatorAuthenticator(objectOnlyAuth{identity: OperatorIdentity{Actor: "system:serviceaccount:ops:sre", Method: "kubernetes"}})
		rec := httptest.NewRecorder()
		s.Routes().ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent || !reflect.DeepEqual(op.actors, []string{"system:serviceaccount:ops:sre"}) {
			t.Fatalf("%s %s = %d %s, actors %q", req.Method, req.URL, rec.Code, rec.Body.String(), op.actors)
		}
	}
}

// stateMap is a safety state store kept in memory.
type stateMap map[string][]byte

func (m stateMap) SaveSafetyState(_ context.Context, kind string, payload []byte) error {
	m[kind] = append([]byte(nil), payload...)
	return nil
}

func (m stateMap) LoadSafetyState(_ context.Context, kind string) ([]byte, error) {
	return m[kind], nil
}

// gateOperator answers the pause from a safety gate.
type gateOperator struct {
	*fakeOperator
	gate *safety.Gate
}

func (g gateOperator) Paused() bool { return g.gate.Paused() }

func (g gateOperator) SetPaused(ctx context.Context, paused bool, actor string) error {
	return g.gate.SetPaused(ctx, paused, actor)
}

func (g gateOperator) PauseChange() (string, time.Time) { return g.gate.PauseChange() }

// GET /api/v1/pause names who paused while the pause is in force, and no
// one after a resume: the audit of the automation pause names who resumed.
func TestPauseNamesNoActorAfterAResume(t *testing.T) {
	store := stateMap{}
	gate := safety.NewGate(safety.Limits{MaxConcurrentRemediations: 1, MaxConcurrentReboots: 1})
	if err := gate.RestoreAndPersist(t.Context(), store, nil); err != nil {
		t.Fatal(err)
	}
	handler := operatorServer(gateOperator{&fakeOperator{}, gate}, "secret")
	get := func() string {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, operatorRequest(http.MethodGet, "/api/v1/pause", "secret", ""))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/pause = %d %s", rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	for _, step := range []struct {
		req    *http.Request
		paused bool
		actor  string
	}{
		{operatorRequest(http.MethodPost, "/api/v1/pause", "secret", `{"actor":"alice"}`), true, `"actor":"token:alice"`},
		{resumeRequest("/api/v1/pause", "secret", "bob", ""), false, ""},
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, step.req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("%s = %d %s", step.req.Method, rec.Code, rec.Body.String())
		}
		body := get()
		if !strings.Contains(body, `"changed_at":`) || gate.Paused() != step.paused {
			t.Fatalf("after %s: %s", step.req.Method, body)
		}
		if step.actor != "" && !strings.Contains(body, step.actor) {
			t.Fatalf("after %s: %s, want %s", step.req.Method, body, step.actor)
		}
		if step.actor == "" && (strings.Contains(body, `"actor"`) || strings.Contains(string(store["pause"]), `"actor"`)) {
			t.Fatalf("after %s: answer %s, row %s; want no actor", step.req.Method, body, store["pause"])
		}
	}
}
