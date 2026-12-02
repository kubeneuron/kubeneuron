// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A page that is not the panel can neither sign a browser in, to an account
// of its choosing, nor sign it out: both sign-in routes and the sign-out
// refuse every foreign request and set no session cookie, with or without a
// session in the browser.
func TestSignInAndSignOutRefuseForeignRequests(t *testing.T) {
	s, handler, _ := basicAuthServer(t)
	s.SetOperatorAuthenticator(&principalAuth{token: "kube-token-of-alice"})
	signedIn := sessionCookieFor(t, handler)
	routes := []struct {
		name, path, body string
		cookie           *http.Cookie
	}{
		{"password sign-in", "/api/v1/login", `{"username":"alice","password":"s3cret-pass"}`, nil},
		{"password sign-in over a session", "/api/v1/login", `{"username":"alice","password":"s3cret-pass"}`, signedIn},
		{"static token sign-in", "/api/v1/session/token", `{"token":"static-token"}`, nil},
		{"Kubernetes token sign-in", "/api/v1/session/token", `{"token":"kube-token-of-alice"}`, nil},
		{"sign-out", "/api/v1/logout", "", signedIn},
		{"sign-out without the cookie", "/api/v1/logout", "", nil},
	}
	for _, route := range routes {
		for _, tc := range foreignRequests {
			sessions := len(s.sessions.sessions)
			rec := serve(handler, foreignRequest(route.path, route.body, tc.headers, route.cookie))
			var wrong []string
			if rec.Code != http.StatusForbidden && rec.Code != http.StatusUnsupportedMediaType {
				wrong = append(wrong, fmt.Sprintf("status %d", rec.Code))
			}
			if sessionCookieSet(rec) {
				wrong = append(wrong, "sets the session cookie")
			}
			if n := len(s.sessions.sessions); n != sessions {
				wrong = append(wrong, fmt.Sprintf("%d sessions, had %d", n, sessions))
			}
			if len(wrong) > 0 {
				t.Errorf("%s / %s: %s; want 403 or 415 and no session cookie", route.name, tc.name, strings.Join(wrong, ", "))
			}
		}
	}
	if rec := serve(handler, withCookie(http.MethodGet, "/api/v1/incidents", signedIn)); rec.Code != http.StatusOK {
		t.Fatalf("the session after the foreign sign-outs = %d, want it still signed in", rec.Code)
	}
}

// The panel's own requests still sign in and out: a same-origin fetch
// directly, and behind a TLS-terminating proxy whose headers are trusted,
// where the cookie has the __Host- name. Behind a proxy whose headers are
// not trusted, the proxy's public host is another origin.
func TestSignInAndSignOutAcceptThePanelsOwnRequests(t *testing.T) {
	direct := map[string]string{"Origin": "http://example.com", "Sec-Fetch-Site": "same-origin"}
	proxied := map[string]string{"Origin": "https://panel.example.com", "Sec-Fetch-Site": "same-origin",
		"X-Forwarded-Host": "panel.example.com", "X-Forwarded-Proto": "https"}
	for _, tc := range []struct {
		name         string
		headers      map[string]string
		trustProxy   bool
		want, secure bool
	}{
		{"same-origin fetch", direct, false, true, false},
		{"behind a trusted proxy", proxied, true, true, true},
		{"behind an untrusted proxy", proxied, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, handler, _ := basicAuthServer(t)
			s.TrustProxyHeaders(tc.trustProxy)
			for _, signIn := range []struct{ path, body string }{
				{"/api/v1/login", `{"username":"alice","password":"s3cret-pass"}`},
				{"/api/v1/session/token", `{"token":"static-token"}`},
			} {
				req := foreignRequest(signIn.path, signIn.body, tc.headers, nil)
				req.Host = "kubeneuron-controller.kube-neuron.svc:8080"
				if tc.name == "same-origin fetch" {
					req.Host = "example.com"
				}
				rec := serve(handler, req)
				if !tc.want {
					if rec.Code != http.StatusForbidden || sessionCookieSet(rec) {
						t.Errorf("%s: status %d, sets a session cookie %v; want 403 and none", signIn.path, rec.Code, sessionCookieSet(rec))
					}
					continue
				}
				name := sessionCookie
				if tc.secure {
					name = secureSessionCookie
				}
				var cookie *http.Cookie
				for _, c := range rec.Result().Cookies() {
					if c.Name == name && c.Value != "" {
						cookie = c
					}
				}
				if rec.Code != http.StatusOK || cookie == nil || cookie.Secure != tc.secure {
					t.Fatalf("%s: status %d, cookie %+v; want 200 and a cookie %s with Secure %v", signIn.path, rec.Code, cookie, name, tc.secure)
				}
				out := foreignRequest("/api/v1/logout", "", tc.headers, cookie)
				out.Host = req.Host
				if rec := serve(handler, out); rec.Code != http.StatusNoContent {
					t.Fatalf("sign-out: status %d %s", rec.Code, rec.Body.String())
				}
				if _, kept := s.sessions.sessions[cookie.Value]; kept {
					t.Fatalf("%s: the session outlived its sign-out", signIn.path)
				}
			}
		})
	}
}

// Every cookie-authenticated mutation refuses the foreign requests above,
// beyond the cases TestEveryCookieMutationRefusesForeignOrigins lists, and
// changes nothing.
func TestEveryCookieMutationRefusesEveryForeignRequest(t *testing.T) {
	s, handler, _ := basicAuthServer(t)
	op := &fakeOperator{}
	s.operator = op
	cookie := sessionCookieFor(t, handler)
	for _, route := range mutatingRoutes(t, s) {
		method, path, _ := strings.Cut(route.pattern, " ")
		for _, tc := range foreignRequests {
			req := foreignRequest(concretePath(path), `{"actor":"panel"}`, tc.headers, cookie)
			req.Method = method
			rec := httptest.NewRecorder()
			route.handler(rec, req)
			if rec.Code != http.StatusForbidden && rec.Code != http.StatusUnsupportedMediaType {
				t.Errorf("%s / %s: status %d, want 403 or 415 (%s)", route.pattern, tc.name, rec.Code, strings.TrimSpace(rec.Body.String()))
			}
		}
	}
	if len(op.decisions) != 0 || len(op.resolved) != 0 || op.paused {
		t.Fatalf("a foreign request changed the backend: decisions %q, resolved %q, paused %v", op.decisions, op.resolved, op.paused)
	}
}

// The scheme is not compared (csrf.go: behind a TLS-terminating proxy the
// controller sees plain HTTP for a page served over HTTPS), but the port is,
// with the default port of the origin's own scheme.
func TestSameOriginComparesHostAndPortNotScheme(t *testing.T) {
	s := New(&registrationBackend{})
	for _, tc := range []struct {
		host, origin string
		same         bool
	}{
		{"example.com", "https://example.com", true},
		{"example.com", "https://example.com:443", true},
		{"example.com:80", "http://example.com", true},
		{"example.com:443", "https://EXAMPLE.com", true},
		{"example.com:80", "https://example.com", false},
		{"example.com", "http://example.com:8080", false},
		{"example.com:8080", "http://example.com", false},
		{"[::1]:8080", "http://[::1]:8080", true},
		{"[::1]", "http://[::1]:80", true},
		{"example.com", "ftp://example.com", false},
		{"example.com", "//example.com", false},
		{"example.com", "http://", false},
		{"example.com", "http://example.com.", false},
	} {
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req.Host = tc.host
		if got := s.sameOrigin(req, tc.origin); got != tc.same {
			t.Errorf("host %q, origin %q: same origin %v, want %v", tc.host, tc.origin, got, tc.same)
		}
	}
}
