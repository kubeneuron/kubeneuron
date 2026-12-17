// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/operations"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
)

// sessionRefusedRoutes refuse a panel session before any authorization.
var sessionRefusedRoutes = map[string]bool{
	"GET /api/v1/backup":                     true,
	"GET /api/v1/incidents/{id}/diagnostics": true,
}

// A Kubernetes-token session is authorized by a SubjectAccessReview on every
// request, with the request's verb (get for a read, update for every other
// method), before the route does anything else. The routes that ask none are
// the ones that answer without credentials: the sign-ins, the sign-out and
// the session's own state, single sign-on, the probes and the panel's pages.
func TestKubernetesSessionIsReviewedOnEveryRoute(t *testing.T) {
	auth := &principalAuth{token: "kube-token-of-alice", canUpdate: true}
	s, _, _ := basicAuthServer(t)
	s.SetOperatorAuthenticator(auth)
	s.SetMetricsHandler(http.NotFoundHandler())
	s.ui = http.NotFoundHandler()
	s.SetBackupStore(t.Context(), nopBackupStore{}, t.TempDir())
	handler := s.Routes()
	cookie := signIn(t, handler, "/api/v1/session/token", kubeSignIn, nil)
	// A standby answers each operator route with 503 once the request is
	// authorized, so no route runs and only its authorization is seen.
	s.SetReadyCheck(func() bool { return false })
	operatorRoutes := &routeRecorder{}
	s.registerOperatorRoutes(operatorRoutes)
	operator := map[string]bool{}
	for _, route := range operatorRoutes.routes {
		operator[route.pattern] = true
	}
	routes := &routeRecorder{}
	s.registerPublicRoutes(routes)
	reviewed := 0
	for _, route := range routes.routes {
		method, path, _ := strings.Cut(route.pattern, " ")
		presented := cookie
		if route.pattern == "POST /api/v1/logout" {
			presented = signIn(t, handler, "/api/v1/session/token", kubeSignIn, nil)
		}
		auth.mu.Lock()
		auth.verbs = nil
		auth.mu.Unlock()
		rec := httptest.NewRecorder()
		route.handler(rec, withCookie(method, concretePath(path), presented))
		want := "update"
		if method == http.MethodGet {
			want = "get"
		}
		if _, public := unauthenticatedRoutes[route.pattern]; public {
			want = ""
		} else if sessionRefusedRoutes[route.pattern] {
			// The route refuses any panel session before it authorizes.
			want = ""
			if rec.Code != http.StatusForbidden {
				t.Errorf("%s with a session: status %d, want 403", route.pattern, rec.Code)
			}
		} else if !operator[route.pattern] {
			// A webhook takes its own token; a session is no credential there.
			want = ""
			if rec.Code < 400 {
				t.Errorf("%s with a session: status %d, want a refusal", route.pattern, rec.Code)
			}
		} else if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s: status %d, want the standby's 503 after authorization (%s)", route.pattern, rec.Code, strings.TrimSpace(rec.Body.String()))
		}
		auth.mu.Lock()
		got := strings.Join(auth.verbs, ",")
		auth.mu.Unlock()
		if got != want {
			t.Errorf("%s: authorized %q, want %q", route.pattern, got, want)
		}
		if want != "" {
			reviewed++
		}
	}
	if reviewed < 50 {
		t.Fatalf("reviewed %d routes, want every operator route", reviewed)
	}

	// A review that refuses ends the request before the route.
	s.SetReadyCheck(nil)
	auth.canUpdate = false
	op := &fakeOperator{}
	s.operator = op
	if rec := serve(handler, withCookie(http.MethodPost, "/api/v1/incidents/inc-1/approve", cookie)); rec.Code != http.StatusForbidden || len(op.decisions) != 0 {
		t.Fatalf("approve refused by the review = %d, decisions %q", rec.Code, op.decisions)
	}
}

// pauseRecorder records who changed the pause, and why.
type pauseRecorder struct {
	*fakeOperator
	actors  []string
	reasons []string
}

func (p *pauseRecorder) SetPaused(ctx context.Context, paused bool, actor string) error {
	return p.SetPausedWithReason(ctx, paused, actor, "")
}

func (p *pauseRecorder) SetPausedWithReason(ctx context.Context, paused bool, actor, reason string) error {
	p.actors, p.reasons = append(p.actors, actor), append(p.reasons, reason)
	return p.fakeOperator.SetPaused(ctx, paused, actor)
}

// A Kubernetes-token session's changes are recorded under the user the
// review named, whatever actor the request claims.
func TestKubernetesSessionRecordsTheReviewedUser(t *testing.T) {
	op := &pauseRecorder{fakeOperator: &fakeOperator{}}
	s := New(&registrationBackend{})
	s.EnableOperatorAPI(op, "static-token")
	s.SetOperatorAuthenticator(&principalAuth{token: "kube-token-of-alice", canUpdate: true})
	handler := s.Routes()
	cookie := signIn(t, handler, "/api/v1/session/token", kubeSignIn, nil)
	claim := `{"actor":"mallory","reason":"checked"}`
	for _, path := range []string{"/api/v1/incidents/inc-1/approve", "/api/v1/incidents/inc-2/reject", "/api/v1/incidents/inc-3/resolve", "/api/v1/pause"} {
		if rec := serve(handler, foreignRequest(path, claim, panelOrigin, cookie)); rec.Code >= 300 {
			t.Fatalf("%s = %d %s", path, rec.Code, rec.Body.String())
		}
	}
	unpause := foreignRequest("/api/v1/pause?actor=mallory", "", panelOrigin, cookie)
	unpause.Method = http.MethodDelete
	if rec := serve(handler, unpause); rec.Code >= 300 {
		t.Fatalf("unpause = %d %s", rec.Code, rec.Body.String())
	}
	recorded := append(append(append([]string{}, op.decisions...), op.resolved...), op.actors...)
	if len(recorded) != 5 {
		t.Fatalf("recorded %q, want five changes", recorded)
	}
	for _, row := range recorded {
		if strings.Contains(row, "mallory") || !strings.Contains(row, "alice@example") {
			t.Errorf("recorded %q, want the reviewed user", row)
		}
	}
}

// The actions that need a group refuse every kind of session, with the
// command that does the same with the caller's own token, and start nothing.
func TestGroupGatedActionsRefuseEverySessionKind(t *testing.T) {
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	s := New(&registrationBackend{})
	s.EnableOperatorAPI(&operationalOperator{fakeOperator: &fakeOperator{}, manager: operations.New(operations.Options{Resources: st, Workflow: st})}, "static-token")
	dir := t.TempDir()
	writeUser(t, dir, "alice", "s3cret-pass")
	s.SetBasicUsersDir(dir)
	s.SetOperatorAuthenticator(&principalAuth{token: "kube-token-of-alice", canUpdate: true})
	handler := s.Routes()
	oidc := httptest.NewRecorder()
	if err := s.issueSession(oidc, httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/callback", nil), session{actor: "bob@example.test", method: "oidc"}); err != nil {
		t.Fatal(err)
	}
	sessions := map[string]*http.Cookie{
		"password":         signIn(t, handler, "/api/v1/login", passwordSignIn, nil),
		"static token":     signIn(t, handler, "/api/v1/session/token", staticSignIn, nil),
		"Kubernetes token": signIn(t, handler, "/api/v1/session/token", kubeSignIn, nil),
		"single sign-on":   issuedCookie(oidc),
	}
	for kind, cookie := range sessions {
		for _, action := range []struct{ path, body, command string }{
			{"/api/v1/health-checks", `{"actor":"panel","node":"gpu-a","profile":"Extended","reason":"investigate"}`, extendedHealthCheckCommand},
			{"/api/v1/autonomy/plans/plan-1/approve", `{"actor":"panel","role":"platform","resource_version":1}`, "kubeneuronctl autonomy approve <plan-id> --role <role>"},
		} {
			req := foreignRequest(action.path, action.body, panelOrigin, cookie)
			req.Header.Set("Idempotency-Key", "gated")
			rec := serve(handler, req)
			want := "This action needs your own Kubernetes token. Run it with kubeneuronctl: " + action.command
			if rec.Code != http.StatusForbidden || strings.TrimSpace(rec.Body.String()) != want || rec.Header().Get(RefusalHeader) != "" {
				t.Errorf("%s session, %s = %d %s=%q %q", kind, action.path, rec.Code, RefusalHeader, rec.Header().Get(RefusalHeader), strings.TrimSpace(rec.Body.String()))
			}
		}
	}
	rec := serve(handler, operatorRequest(http.MethodGet, "/api/v1/health-checks", "static-token", ""))
	var list struct {
		Items []json.RawMessage `json:"items"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &list) != nil || len(list.Items) != 0 {
		t.Fatalf("health checks after the refusals = %d %s", rec.Code, rec.Body.String())
	}
}
