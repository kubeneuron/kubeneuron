// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/storeschema"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// storeFree lists the operator routes the leader answers from memory, which
// still answer while its store is unusable.
var storeFree = map[string]bool{
	"GET /api/v1/version":        true,
	"GET /api/v1/pause":          true,
	"GET /api/v1/runtime-config": true,
}

// While the leader's workflow database has lost its schema, every operator
// route that needs the store answers 503 with the reason and one fixed text,
// and the routes held in memory still answer.
func TestEveryStoreRouteAnswersWorkflowStoreUnusableOnTheLeader(t *testing.T) {
	op := &fakeOperator{}
	s := New(&registrationBackend{})
	s.EnableOperatorAPI(op, "secret")
	s.SetRuntimeConfigInfo(RuntimeConfigInfo{SourceDigest: "sha256:1"})
	s.SetStoreUnusable(true)
	routes := &routeRecorder{}
	s.registerOperatorRoutes(routes)
	fenced, free := 0, 0
	for _, route := range routes.routes {
		if standbyServes[route.pattern] {
			continue
		}
		method, path, _ := strings.Cut(route.pattern, " ")
		req := operatorRequest(method, concretePath(path), "secret", `{}`)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		route.handler(rec, req)
		reason := rec.Header().Get(UnavailableHeader)
		if storeFree[route.pattern] {
			free++
			if rec.Code != http.StatusOK || reason != "" {
				t.Errorf("%s with an unusable store = %d %s=%q, want 200", route.pattern, rec.Code, UnavailableHeader, reason)
			}
			continue
		}
		fenced++
		if rec.Code != http.StatusServiceUnavailable || reason != UnavailableWorkflowStore || strings.TrimSpace(rec.Body.String()) != storeschema.APIBody {
			t.Errorf("%s with an unusable store = %d %s=%q %q, want 503 %s %q", route.pattern, rec.Code, UnavailableHeader, reason, rec.Body.String(), UnavailableWorkflowStore, storeschema.APIBody)
		}
	}
	if free != len(storeFree) || fenced < 30 {
		t.Fatalf("checked %d routes held in memory and %d store routes", free, fenced)
	}
	if op.paused {
		t.Fatal("a fenced pause changed the controller's pause")
	}
}

// The other leader routes, which write incidents and reports, are fenced too;
// a standby still answers standby; a usable store again serves.
func TestStoreUnusableFencesLeaderRoutesOnly(t *testing.T) {
	backend := &registrationBackend{}
	s := New(backend)
	s.EnableOperatorAPI(&fakeOperator{}, "secret")
	s.SetStoreUnusable(true)
	agent := s.AgentRoutes(fixedAgentAuthenticator{principal: AgentPrincipal{NodeName: "node-a"}})
	rec := httptest.NewRecorder()
	agent.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, types.AgentActionLeasePath, nil))
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get(UnavailableHeader) != UnavailableWorkflowStore {
		t.Fatalf("agent route with an unusable store = %d %s=%q", rec.Code, UnavailableHeader, rec.Header().Get(UnavailableHeader))
	}
	rec = httptest.NewRecorder()
	s.Routes().ServeHTTP(rec, operatorRequest(http.MethodPost, "/api/v1/webhooks/alertmanager", "", `{"alerts":[]}`))
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get(UnavailableHeader) != UnavailableWorkflowStore {
		t.Fatalf("alert webhook with an unusable store = %d %s=%q", rec.Code, UnavailableHeader, rec.Header().Get(UnavailableHeader))
	}

	s.SetReadyCheck(func() bool { return false })
	for _, path := range []string{"/api/v1/incidents", "/api/v1/version"} {
		rec = httptest.NewRecorder()
		s.Routes().ServeHTTP(rec, operatorRequest(http.MethodGet, path, "secret", ""))
		if rec.Code != http.StatusServiceUnavailable || rec.Header().Get(UnavailableHeader) != UnavailableStandby {
			t.Fatalf("GET %s on a standby = %d %s=%q, want %s", path, rec.Code, UnavailableHeader, rec.Header().Get(UnavailableHeader), UnavailableStandby)
		}
	}

	s.SetReadyCheck(func() bool { return true })
	s.SetStoreUnusable(false)
	rec = httptest.NewRecorder()
	s.Routes().ServeHTTP(rec, operatorRequest(http.MethodGet, "/api/v1/incidents", "secret", ""))
	if rec.Code != http.StatusOK || rec.Header().Get(UnavailableHeader) != "" {
		t.Fatalf("GET /api/v1/incidents with a usable store = %d %s=%q", rec.Code, UnavailableHeader, rec.Header().Get(UnavailableHeader))
	}
	rec = httptest.NewRecorder()
	agent.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, types.AgentActionLeasePath, nil))
	if rec.Code == http.StatusServiceUnavailable {
		t.Fatalf("agent route with a usable store = %d", rec.Code)
	}
}
