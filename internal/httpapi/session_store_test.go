// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// panelOrigin is what the panel's own fetch sends to example.com, the host
// httptest addresses.
var panelOrigin = map[string]string{"Origin": "http://example.com", "Sec-Fetch-Site": "same-origin"}

// signIn signs in at path from the panel's origin, presenting cookie if it
// is not nil, and returns the issued session cookie.
func signIn(t *testing.T, handler http.Handler, path, body string, cookie *http.Cookie) *http.Cookie {
	t.Helper()
	rec := serve(handler, foreignRequest(path, body, panelOrigin, cookie))
	issued := issuedCookie(rec)
	if rec.Code != http.StatusOK || issued == nil {
		t.Fatalf("sign-in at %s = %d %s", path, rec.Code, rec.Body.String())
	}
	return issued
}

const (
	passwordSignIn = `{"username":"alice","password":"s3cret-pass"}`
	staticSignIn   = `{"token":"static-token"}`
	kubeSignIn     = `{"token":"kube-token-of-alice"}`
)

// A client cannot choose its session ID: a sign-in that presents a session
// cookie, made up or valid, is issued a new random one, and the made-up ID
// never becomes a session.
func TestSignInIssuesANewIDWhateverTheClientPresents(t *testing.T) {
	s, handler, _ := basicAuthServer(t)
	planted := &http.Cookie{Name: sessionCookie, Value: base64.RawURLEncoding.EncodeToString(make([]byte, sessionIDBytes))}
	seen := map[string]bool{}
	for _, route := range []struct{ path, body string }{
		{"/api/v1/login", passwordSignIn},
		{"/api/v1/session/token", staticSignIn},
	} {
		valid := signIn(t, handler, route.path, route.body, nil)
		seen[valid.Value] = true
		for _, presented := range []*http.Cookie{planted, valid} {
			got := signIn(t, handler, route.path, route.body, presented)
			raw, err := base64.RawURLEncoding.DecodeString(got.Value)
			if got.Value == presented.Value || err != nil || len(raw) != sessionIDBytes || seen[got.Value] {
				t.Fatalf("%s presenting %q was issued %q", route.path, presented.Value, got.Value)
			}
			seen[got.Value] = true
		}
	}
	if _, kept := s.sessions.sessions[planted.Value]; kept {
		t.Fatal("the planted ID became a session")
	}
	if got := readStatus(handler, planted); got != http.StatusUnauthorized {
		t.Fatalf("a read with the planted ID = %d, want 401", got)
	}
}

// sessionKindsServer is a server on which all three sign-in routes issue a
// session: password user alice, the static token from token, and Kubernetes
// token kube-token-of-alice.
func sessionKindsServer(t *testing.T, dir string, token *string) (*Server, http.Handler) {
	t.Helper()
	s := New(&registrationBackend{})
	s.EnableOperatorAPI(&fakeOperator{}, "static-token")
	s.SetOperatorTokenProvider(func() string { return *token })
	s.SetBasicUsersDir(dir)
	s.SetOperatorAuthenticator(&principalAuth{token: "kube-token-of-alice"})
	return s, s.Routes()
}

// Each event that ends a session ends it on the server, so the cookie
// replayed afterwards is refused: the sign-out, a rotated static token, a
// changed password (a new hash of the same password included), and a
// controller restart, after which the new process knows no session.
func TestSessionEndsOnSignOutRotationPasswordChangeAndRestart(t *testing.T) {
	dir := t.TempDir()
	writeUser(t, dir, "alice", "s3cret-pass")
	token := "static-token"
	s, handler := sessionKindsServer(t, dir, &token)
	kinds := []struct{ path, body string }{
		{"/api/v1/login", passwordSignIn},
		{"/api/v1/session/token", staticSignIn},
		{"/api/v1/session/token", kubeSignIn},
	}

	for _, kind := range kinds {
		cookie := signIn(t, handler, kind.path, kind.body, nil)
		if rec := serve(handler, foreignRequest("/api/v1/logout", "", panelOrigin, cookie)); rec.Code != http.StatusNoContent {
			t.Fatalf("sign-out = %d", rec.Code)
		}
		if got := readStatus(handler, cookie); got != http.StatusUnauthorized {
			t.Errorf("%s: the cookie replayed after the sign-out = %d, want 401", kind.body, got)
		}
	}

	static := signIn(t, handler, "/api/v1/session/token", staticSignIn, nil)
	token = "rotated-token"
	if got := readStatus(handler, static); got != http.StatusUnauthorized {
		t.Errorf("static token session after the rotation = %d, want 401", got)
	}
	token = "static-token"

	password := signIn(t, handler, "/api/v1/login", passwordSignIn, nil)
	writeUser(t, dir, "alice", "s3cret-pass")
	if got := readStatus(handler, password); got != http.StatusUnauthorized {
		t.Errorf("password session after the password was hashed anew = %d, want 401", got)
	}

	var before []*http.Cookie
	for _, kind := range kinds {
		before = append(before, signIn(t, handler, kind.path, kind.body, nil))
	}
	for _, cookie := range before {
		if got := readStatus(handler, cookie); got != http.StatusOK {
			t.Fatalf("before the restart = %d", got)
		}
	}
	_, restarted := sessionKindsServer(t, dir, &token)
	for _, cookie := range before {
		if got := readStatus(restarted, cookie); got != http.StatusUnauthorized {
			t.Errorf("a session from before the restart = %d, want 401", got)
		}
	}
	if len(s.sessions.sessions) != len(before) {
		t.Fatalf("the first process holds %d sessions, want %d", len(s.sessions.sessions), len(before))
	}
}

// The limits hold at the boundary: a session is valid up to and including
// the instant it expires and refused one nanosecond later, when a sign-in
// long after the last sweep removes it from the store; the cookie's Max-Age
// is the same limit.
// Password, static token and single sign-on sessions last 12 hours,
// Kubernetes token sessions one.
func TestSessionLimitsHoldAtTheBoundary(t *testing.T) {
	for _, tc := range []struct {
		kind string
		ttl  time.Duration
	}{
		{"basic", 12 * time.Hour},
		{"static-token", 12 * time.Hour},
		{"oidc", 12 * time.Hour},
		{"kubernetes", time.Hour},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			s, handler, _ := basicAuthServer(t)
			s.SetOperatorAuthenticator(&principalAuth{token: "kube-token-of-alice"})
			start := time.Now()
			now := start
			s.sessions.now = func() time.Time { return now }
			var cookie *http.Cookie
			switch tc.kind {
			case "basic":
				cookie = signIn(t, handler, "/api/v1/login", passwordSignIn, nil)
			case "static-token":
				cookie = signIn(t, handler, "/api/v1/session/token", staticSignIn, nil)
			case "kubernetes":
				cookie = signIn(t, handler, "/api/v1/session/token", kubeSignIn, nil)
			case "oidc":
				rec := httptest.NewRecorder()
				if err := s.issueSession(rec, httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/callback", nil), session{actor: "bob@example.test", method: "oidc"}); err != nil {
					t.Fatal(err)
				}
				cookie = issuedCookie(rec)
			}
			if cookie == nil || cookie.MaxAge != int(tc.ttl/time.Second) {
				t.Fatalf("cookie = %+v, want Max-Age %v", cookie, tc.ttl)
			}
			if got := s.sessions.sessions[cookie.Value].method; got != tc.kind {
				t.Fatalf("session method = %q", got)
			}
			now = start.Add(tc.ttl)
			if got := readStatus(handler, cookie); got != http.StatusOK {
				t.Fatalf("at the expiry instant = %d, want 200", got)
			}
			now = start.Add(tc.ttl + time.Nanosecond)
			signIn(t, handler, "/api/v1/session/token", staticSignIn, nil)
			if _, kept := s.sessions.sessions[cookie.Value]; kept {
				t.Fatal("the next sign-in kept the expired session")
			}
			if got := readStatus(handler, cookie); got != http.StatusUnauthorized {
				t.Fatalf("a nanosecond after the expiry = %d, want 401", got)
			}
		})
	}
}

// A sign-in that is refused, for whatever reason, adds no session.
func TestRefusedSignInsAddNoSession(t *testing.T) {
	s, handler, _ := basicAuthServer(t)
	s.SetOperatorAuthenticator(&principalAuth{token: "kube-token-of-alice"})
	for i, attempt := range []struct {
		path, body string
		headers    map[string]string
	}{
		{"/api/v1/login", `{"username":"alice","password":"wrong"}`, panelOrigin},
		{"/api/v1/login", `{"username":"mallory","password":"s3cret-pass"}`, panelOrigin},
		{"/api/v1/login", `{"username":"alice"}`, panelOrigin},
		{"/api/v1/login", `{"username":"alice","password":"s3cret-pass"`, panelOrigin},
		{"/api/v1/login", `{"username":"alice","password":"` + strings.Repeat("x", maxLoginBytes) + `"}`, panelOrigin},
		{"/api/v1/session/token", `{"token":"wrong"}`, panelOrigin},
		{"/api/v1/session/token", `{"token":" "}`, panelOrigin},
		{"/api/v1/session/token", `{"token":"static-token"`, panelOrigin},
		{"/api/v1/session/token", `{"token":"` + strings.Repeat("x", maxTokenLoginBytes) + `"}`, panelOrigin},
		{"/api/v1/session/token", staticSignIn, map[string]string{"Origin": "https://attacker.test"}},
		{"/api/v1/session/token", staticSignIn, map[string]string{"Sec-Fetch-Site": "", "Content-Type": "text/plain"}},
	} {
		req := foreignRequest(attempt.path, attempt.body, attempt.headers, nil)
		req.RemoteAddr = fmt.Sprintf("10.0.%d.1:40000", i)
		rec := serve(handler, req)
		if rec.Code < 400 || issuedCookie(rec) != nil {
			t.Errorf("%s %.60s: status %d, cookie %v", attempt.path, attempt.body, rec.Code, issuedCookie(rec))
		}
	}
	if n := len(s.sessions.sessions); n != 0 {
		t.Fatalf("refused sign-ins left %d sessions", n)
	}
}
