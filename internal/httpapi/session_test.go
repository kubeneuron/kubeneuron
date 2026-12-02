// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

func basicAuthServer(t *testing.T) (*Server, http.Handler, string) {
	t.Helper()
	dir := t.TempDir()
	hash, err := bcrypt.GenerateFromPassword([]byte("s3cret-pass"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "alice"), hash, 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(&registrationBackend{})
	s.EnableOperatorAPI(&fakeOperator{}, "static-token")
	s.SetBasicUsersDir(dir)
	return s, s.Routes(), dir
}

func login(t *testing.T, handler http.Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/v1/login", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	handler.ServeHTTP(rec, req)
	return rec
}

func TestPasswordLoginIssuesAuditedSession(t *testing.T) {
	_, handler, _ := basicAuthServer(t)

	rec := login(t, handler, `{"username":"alice","password":"s3cret-pass"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("login = %d %s", rec.Code, rec.Body.String())
	}
	var cookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie {
			cookie = c
		}
	}
	if cookie == nil || cookie.Value == "" || !cookie.HttpOnly {
		t.Fatalf("session cookie = %+v, want HttpOnly value", cookie)
	}

	// The session authenticates API calls, and mutations are audited under
	// the verified user identity — the body actor is ignored.
	srv, handler2, _ := basicAuthServer(t)
	opRef := &fakeOperator{}
	srv.operator = opRef
	rec = login(t, handler2, `{"username":"alice","password":"s3cret-pass"}`)
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie {
			cookie = c
		}
	}
	approve := httptest.NewRequest("POST", "/api/v1/incidents/inc-1/approve", strings.NewReader(`{"actor":"mallory"}`))
	approve.Header.Set("Content-Type", "application/json")
	approve.Header.Set("Origin", "http://example.com")
	approve.AddCookie(cookie)
	rec = httptest.NewRecorder()
	handler2.ServeHTTP(rec, approve)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("session approve = %d %s", rec.Code, rec.Body.String())
	}
	if len(opRef.decisions) != 1 || opRef.decisions[0] != "inc-1:approved:user:alice:0" {
		t.Fatalf("decisions = %v, want the verified user:alice actor", opRef.decisions)
	}

	// Logout revokes the session.
	out := httptest.NewRequest("POST", "/api/v1/logout", nil)
	out.Header.Set("Origin", "http://example.com")
	out.AddCookie(cookie)
	rec = httptest.NewRecorder()
	handler2.ServeHTTP(rec, out)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("logout = %d", rec.Code)
	}
	after := httptest.NewRequest("GET", "/api/v1/incidents", nil)
	after.AddCookie(cookie)
	rec = httptest.NewRecorder()
	handler2.ServeHTTP(rec, after)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked session = %d, want 401", rec.Code)
	}
}

func TestPasswordLoginRejectsAndThrottles(t *testing.T) {
	_, handler, _ := basicAuthServer(t)
	for _, body := range []string{
		`{"username":"alice","password":"wrong"}`,
		`{"username":"bob","password":"s3cret-pass"}`,
		`{"username":"../../etc/passwd","password":"x"}`,
		`{"username":".hidden","password":"x"}`,
	} {
		if rec := login(t, handler, body); rec.Code != http.StatusUnauthorized {
			t.Fatalf("login %s = %d, want 401", body, rec.Code)
		}
	}
	// Failed logins burn the same per-source budget as bad tokens.
	for i := 0; i < authFailureLimit; i++ {
		login(t, handler, `{"username":"alice","password":"wrong"}`)
	}
	if rec := login(t, handler, `{"username":"alice","password":"wrong"}`); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("post-budget login = %d, want 429", rec.Code)
	}
}

// Fix H-F2: a correct password must authenticate even from an IP that has
// exhausted its failure budget, so a shared NAT egress cannot lock out every
// legitimate operator behind it.
func TestPasswordLoginNotLockedOutBySharedIP(t *testing.T) {
	_, handler, _ := basicAuthServer(t)

	// Burn the per-source failure budget with wrong passwords.
	for i := 0; i < authFailureLimit+5; i++ {
		login(t, handler, `{"username":"alice","password":"wrong"}`)
	}
	// A further wrong password from that source is throttled.
	if rec := login(t, handler, `{"username":"alice","password":"wrong"}`); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("throttled wrong password = %d, want 429", rec.Code)
	}
	// But the CORRECT password from the same IP must still authenticate.
	rec := login(t, handler, `{"username":"alice","password":"s3cret-pass"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("correct password from a throttled shared IP = %d, want 200", rec.Code)
	}
}

// Fix H-F6: behind a TLS-terminating proxy the panel speaks plain HTTP, so the
// session cookie must be marked Secure, and given its __Host- name, from a
// trusted X-Forwarded-Proto rather than only from r.TLS.
func TestSessionCookieSecureUnderProxiedTLS(t *testing.T) {
	s, handler, _ := basicAuthServer(t)

	loginProxied := func() *http.Cookie {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/api/v1/login", strings.NewReader(`{"username":"alice","password":"s3cret-pass"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-Proto", "https")
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("login = %d %s", rec.Code, rec.Body.String())
		}
		for _, c := range rec.Result().Cookies() {
			if c.Name == sessionCookie || c.Name == secureSessionCookie {
				return c
			}
		}
		t.Fatal("no session cookie issued")
		return nil
	}

	// With proxy headers trusted, a forwarded https scheme marks the cookie
	// Secure and names it with the __Host- prefix.
	s.TrustProxyHeaders(true)
	if c := loginProxied(); !c.Secure || c.Name != secureSessionCookie {
		t.Fatalf("cookie must be a Secure %s behind proxied TLS: %+v", secureSessionCookie, c)
	}

	// Without trusting the header, a caller-supplied X-Forwarded-Proto must not
	// be able to influence the decision (and plain HTTP stays non-Secure).
	s.TrustProxyHeaders(false)
	if c := loginProxied(); c.Secure || c.Name != sessionCookie {
		t.Fatalf("untrusted X-Forwarded-Proto must not set Secure or the __Host- name: %+v", c)
	}
}

func TestSessionEndpointAdvertisesMethods(t *testing.T) {
	s := New(&registrationBackend{})
	s.EnableOperatorAPI(&fakeOperator{}, "static-token")
	rec := httptest.NewRecorder()
	s.Routes().ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/session", nil))
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, `"authenticated":false`) ||
		!strings.Contains(body, `"basic":false`) || !strings.Contains(body, `"sso":false`) {
		t.Fatalf("bare session = %d %s", rec.Code, body)
	}

	srv, handler, _ := basicAuthServer(t)
	_ = srv
	rec = login(t, handler, `{"username":"alice","password":"s3cret-pass"}`)
	var cookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie {
			cookie = c
		}
	}
	req := httptest.NewRequest("GET", "/api/v1/session", nil)
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	body = rec.Body.String()
	if !strings.Contains(body, `"authenticated":true`) || !strings.Contains(body, `"actor":"user:alice"`) ||
		!strings.Contains(body, `"method":"basic"`) || !strings.Contains(body, `"basic":true`) {
		t.Fatalf("authenticated session = %s", body)
	}
}

func TestOIDCEndpointsFailClosedWhenUnconfigured(t *testing.T) {
	s := New(&registrationBackend{})
	s.EnableOperatorAPI(&fakeOperator{}, "static-token")
	for _, path := range []string{"/api/v1/auth/oidc/login", "/api/v1/auth/oidc/callback"} {
		rec := httptest.NewRecorder()
		s.Routes().ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s = %d, want 404 when SSO is not configured", path, rec.Code)
		}
	}
}

func TestPasswordSessionRequiresCurrentUserEntry(t *testing.T) {
	for _, change := range []string{"replace", "remove", "unreadable"} {
		t.Run(change, func(t *testing.T) {
			s, handler, dir := basicAuthServer(t)
			now := time.Now()
			s.sessions.now = func() time.Time { return now }
			password := rand.Text()
			hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
			if err != nil {
				t.Fatal(err)
			}
			signIn := func(user string) *http.Request {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, user), hash, 0600); err != nil {
					t.Fatal(err)
				}
				body, _ := json.Marshal(map[string]string{"username": user, "password": password})
				rec := login(t, handler, string(body))
				if rec.Code != http.StatusOK {
					t.Fatalf("login returned %d", rec.Code)
				}
				req := httptest.NewRequest("GET", "/api/v1/incidents", nil)
				req.AddCookie(rec.Result().Cookies()[0])
				return req
			}
			first, other := signIn("first"), signIn("other")
			path := filepath.Join(dir, "first")
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			switch change {
			case "replace":
				replacement, err := bcrypt.GenerateFromPassword([]byte(rand.Text()), bcrypt.MinCost)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, replacement, 0600); err != nil {
					t.Fatal(err)
				}
			case "unreadable":
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			}
			if _, _, ok := s.sessionIdentity(first); ok {
				t.Fatal("session accepted after user entry changed")
			}
			if err := os.RemoveAll(path); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, hash, 0600); err != nil {
				t.Fatal(err)
			}
			if _, _, ok := s.sessionIdentity(first); ok {
				t.Fatal("revoked session returned after restoring entry")
			}
			now = now.Add(12*time.Hour - time.Second)
			if _, _, ok := s.sessionIdentity(other); !ok {
				t.Fatal("other user's session ended early")
			}
			now = now.Add(2 * time.Second)
			if _, _, ok := s.sessionIdentity(other); ok {
				t.Fatal("session exceeded twelve hours")
			}
		})
	}
}
