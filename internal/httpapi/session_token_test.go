// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// principalAuth stands in for the Kubernetes authenticator: one token, one
// principal, and update rights while canUpdate is set.
type principalAuth struct {
	mu        sync.Mutex
	token     string
	canUpdate bool
	verbs     []string
}

func (a *principalAuth) AuthenticateOperator(r *http.Request, verb string) (OperatorIdentity, error) {
	principal, err := a.ReviewOperatorToken(r.Context(), strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if err != nil {
		return OperatorIdentity{}, err
	}
	return a.AuthorizeOperator(r.Context(), principal, verb)
}

func (a *principalAuth) ReviewOperatorToken(_ context.Context, token string) (OperatorPrincipal, error) {
	if token != a.token {
		return OperatorPrincipal{}, &statusError{status: http.StatusUnauthorized}
	}
	return OperatorPrincipal{User: "alice@example", UID: "u-1", Groups: []string{"sre"}, Extra: map[string][]string{"scope": {"a"}}}, nil
}

func (a *principalAuth) AuthorizeOperator(_ context.Context, principal OperatorPrincipal, verb string) (OperatorIdentity, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.verbs = append(a.verbs, verb)
	if principal.User != "alice@example" || principal.UID != "u-1" || (verb != "get" && !a.canUpdate) {
		return OperatorIdentity{}, &statusError{status: http.StatusForbidden}
	}
	return OperatorIdentity{Actor: principal.User, Method: "kubernetes", HoldsRoles: heldRoles(principal.Groups...)}, nil
}

func tokenLogin(t *testing.T, handler http.Handler, token string, header ...string) (*httptest.ResponseRecorder, *http.Cookie) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/session/token", strings.NewReader(fmt.Sprintf(`{"token":%q}`, token)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie && c.Value != "" {
			return rec, c
		}
	}
	return rec, nil
}

func withCookie(method, path string, cookie *http.Cookie) *http.Request {
	var req *http.Request
	if method == http.MethodGet {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(`{"actor":"panel"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
	}
	req.AddCookie(cookie)
	return req
}

// decidedBy reports whether op's last decision was recorded under actor.
func decidedBy(op *fakeOperator, actor string) bool {
	return len(op.decisions) > 0 && strings.Contains(op.decisions[len(op.decisions)-1], ":"+actor+":")
}

func serve(handler http.Handler, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

// The static token is exchanged for a strict, script-unreadable session that
// keeps only the token's digest, and a rotated token ends the session.
func TestStaticTokenSignInIssuesASessionThatRotationEnds(t *testing.T) {
	op := &fakeOperator{}
	s := New(&registrationBackend{})
	s.EnableOperatorAPI(op, "static-token")
	current := "static-token"
	s.SetOperatorTokenProvider(func() string { return current })
	handler := s.Routes()

	rec, cookie := tokenLogin(t, handler, "static-token")
	if rec.Code != http.StatusOK || cookie == nil {
		t.Fatalf("sign-in = %d %s", rec.Code, rec.Body.String())
	}
	if !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode || cookie.MaxAge != int(sessionTTL.Seconds()) {
		t.Fatalf("cookie = %+v", cookie)
	}
	for _, kept := range s.sessions.sessions {
		if strings.Contains(fmt.Sprintf("%+v", kept), "static-token\"") || kept.actor != "" {
			t.Fatalf("session keeps %+v", kept)
		}
	}
	if rec := serve(handler, withCookie(http.MethodGet, "/api/v1/incidents", cookie)); rec.Code != http.StatusOK {
		t.Fatalf("read with the session = %d %s", rec.Code, rec.Body.String())
	}
	// The caller still names itself, as with the token in a header.
	if rec := serve(handler, withCookie(http.MethodPost, "/api/v1/incidents/inc-1/approve", cookie)); rec.Code != http.StatusNoContent || !decidedBy(op, "token:panel") {
		t.Fatalf("approve with the session = %d %s, decisions %q", rec.Code, rec.Body.String(), op.decisions)
	}

	current = "rotated"
	if rec := serve(handler, withCookie(http.MethodGet, "/api/v1/incidents", cookie)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("read after rotation = %d, want 401", rec.Code)
	}
	current = "static-token"
	if rec := serve(handler, withCookie(http.MethodGet, "/api/v1/incidents", cookie)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("a session ended by rotation came back: %d", rec.Code)
	}
}

// A Kubernetes token is reviewed once; the session keeps the principal, not
// the token, asks for each request's verb, and lasts an hour.
func TestKubernetesTokenSignInKeepsThePrincipalNotTheToken(t *testing.T) {
	op := &fakeOperator{}
	auth := &principalAuth{token: "kube-token-of-alice"}
	s := New(&registrationBackend{})
	s.EnableOperatorAPI(op, "static-token")
	s.SetOperatorAuthenticator(auth)
	handler := s.Routes()

	rec, cookie := tokenLogin(t, handler, "kube-token-of-alice")
	if rec.Code != http.StatusOK || cookie == nil || !strings.Contains(rec.Body.String(), `"actor":"alice@example"`) {
		t.Fatalf("sign-in = %d %s", rec.Code, rec.Body.String())
	}
	if cookie.SameSite != http.SameSiteStrictMode || cookie.MaxAge != int(time.Hour.Seconds()) {
		t.Fatalf("cookie = %+v", cookie)
	}
	for _, kept := range s.sessions.sessions {
		if strings.Contains(fmt.Sprintf("%+v %+v", kept, *kept.principal), "kube-token-of-alice") {
			t.Fatalf("session keeps the token: %+v", kept)
		}
	}

	if rec := serve(handler, withCookie(http.MethodGet, "/api/v1/incidents", cookie)); rec.Code != http.StatusOK {
		t.Fatalf("read = %d %s", rec.Code, rec.Body.String())
	}
	if rec := serve(handler, withCookie(http.MethodPost, "/api/v1/incidents/inc-1/approve", cookie)); rec.Code != http.StatusForbidden {
		t.Fatalf("approve without update rights = %d, want 403", rec.Code)
	}
	auth.canUpdate = true // RBAC granted: the next request sees it
	if rec := serve(handler, withCookie(http.MethodPost, "/api/v1/incidents/inc-1/approve", cookie)); rec.Code != http.StatusNoContent || !decidedBy(op, "alice@example") {
		t.Fatalf("approve = %d %s, decisions %q", rec.Code, rec.Body.String(), op.decisions)
	}
	if got := strings.Join(auth.verbs, ","); got != "get,get,update,update" {
		t.Fatalf("authorized verbs = %s, want the sign-in's get and one per request", got)
	}
	if rec := serve(handler, withCookie(http.MethodGet, "/api/v1/session", cookie)); !strings.Contains(rec.Body.String(), `"method":"kubernetes"`) {
		t.Fatalf("session = %s", rec.Body.String())
	}

	s.sessions.now = func() time.Time { return time.Now().Add(time.Hour + time.Minute) }
	if rec := serve(handler, withCookie(http.MethodGet, "/api/v1/incidents", cookie)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("read after an hour = %d, want 401", rec.Code)
	}
}

// A token the server does not accept gives no session, counts as a failed
// authentication, and a page of another origin cannot sign a browser in.
func TestTokenSignInRefusals(t *testing.T) {
	s := New(&registrationBackend{})
	s.EnableOperatorAPI(&fakeOperator{}, "static-token")
	s.SetOperatorAuthenticator(&principalAuth{token: "kube-token"})
	handler := s.Routes()

	if rec, cookie := tokenLogin(t, handler, "wrong"); rec.Code != http.StatusUnauthorized || cookie != nil {
		t.Fatalf("wrong token = %d, cookie %v", rec.Code, cookie)
	}
	for _, header := range [][]string{
		{"Sec-Fetch-Site", "cross-site"},
		{"Sec-Fetch-Site", "", "Origin", "https://evil.example"},
		{"Content-Type", "text/plain"},
	} {
		if rec, cookie := tokenLogin(t, handler, "static-token", header...); rec.Code < 400 || cookie != nil {
			t.Fatalf("%v: sign-in = %d, cookie %v", header, rec.Code, cookie)
		}
	}
	if rec, cookie := tokenLogin(t, handler, ""); rec.Code != http.StatusBadRequest || cookie != nil {
		t.Fatalf("empty token = %d", rec.Code)
	}
}

// A session carries no groups: an action that needs one is refused with the
// command that does it with the caller's own token, which still may.
func TestSessionCarriesNoRoles(t *testing.T) {
	auth := &principalAuth{token: "kube-token-of-alice", canUpdate: true}
	s := New(&registrationBackend{})
	s.EnableOperatorAPI(&fakeOperator{}, "static-token")
	s.SetOperatorAuthenticator(auth)
	needsGroup := s.requireOperatorVerb("update", func(w http.ResponseWriter, r *http.Request) {
		if s.requireVerifiedRoles(w, r, "kubeneuronctl do <it>", "this action", "sre") {
			w.WriteHeader(http.StatusNoContent)
		}
	})

	bearer := httptest.NewRequest(http.MethodPost, "/x", nil)
	bearer.Header.Set("Authorization", "Bearer kube-token-of-alice")
	if rec := serve(needsGroup, bearer); rec.Code != http.StatusNoContent {
		t.Fatalf("bearer with the group = %d %s", rec.Code, rec.Body.String())
	}
	_, cookie := tokenLogin(t, s.Routes(), "kube-token-of-alice")
	if cookie == nil {
		t.Fatal("no session")
	}
	rec := serve(needsGroup, withCookie(http.MethodPost, "/x", cookie))
	if rec.Code != http.StatusForbidden || strings.TrimSpace(rec.Body.String()) != "This action needs your own Kubernetes token. Run it with kubeneuronctl: kubeneuronctl do <it>" {
		t.Fatalf("session = %d %q", rec.Code, rec.Body.String())
	}
}
