// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// foreignRequests are the ways a page that is not the panel can make a
// browser send a request to the controller: a form or a fetch from another
// site, from a sibling origin of the same site, from another port of the same
// host, or from a page whose referrer policy hides where it is. httptest
// addresses requests to example.com.
var foreignRequests = []struct {
	name    string
	headers map[string]string
}{
	{"cross-site form", map[string]string{"Content-Type": "text/plain", "Origin": "https://attacker.test", "Sec-Fetch-Site": "cross-site"}},
	{"cross-site form from a no-referrer page", map[string]string{"Content-Type": "text/plain", "Origin": "null", "Sec-Fetch-Site": "cross-site"}},
	{"form from a browser without fetch metadata", map[string]string{"Content-Type": "text/plain", "Origin": "null"}},
	{"form without provenance headers", map[string]string{"Content-Type": "text/plain"}},
	{"urlencoded form", map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": "https://attacker.test"}},
	{"sibling origin", map[string]string{"Origin": "http://evil.example.com", "Sec-Fetch-Site": "same-site"}},
	{"sibling origin without fetch metadata", map[string]string{"Origin": "http://evil.example.com"}},
	{"another port of the host", map[string]string{"Origin": "http://example.com:8443"}},
	{"the host as a prefix of another", map[string]string{"Origin": "http://example.com.attacker.test"}},
	{"the host as user information", map[string]string{"Origin": "http://example.com@attacker.test"}},
	{"foreign referer only", map[string]string{"Referer": "https://attacker.test/page"}},
	{"a top-level navigation", map[string]string{"Sec-Fetch-Site": "none"}},
	{"same-origin metadata beside a foreign origin", map[string]string{"Origin": "https://attacker.test", "Sec-Fetch-Site": "same-origin"}},
}

// foreignRequest builds a POST to path with the given body and headers; the
// body is JSON unless the headers say otherwise.
func foreignRequest(path, body string, headers map[string]string, cookie *http.Cookie) *http.Request {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	return req
}

// sessionCookieSet reports whether the response sets or clears a session
// cookie, under either name.
func sessionCookieSet(rec *httptest.ResponseRecorder) bool {
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie || c.Name == secureSessionCookie {
			return true
		}
	}
	return false
}

const aliceSignIn = `{"username":"alice","password":"s3cret-pass"}`

// A page that is not the panel cannot sign a browser in to an account of its
// choosing: the password sign-in refuses every foreign request, whether or not
// the browser holds a session, sets no session cookie, adds no session and
// spends none of the source's failure budget. The browser's own session lives
// on.
func TestPasswordSignInRefusesOtherOrigins(t *testing.T) {
	s, handler, _ := basicAuthServer(t)
	signedIn := sessionCookieFor(t, handler)
	for _, cookie := range []*http.Cookie{nil, signedIn} {
		for _, tc := range foreignRequests {
			sessions := len(s.sessions.sessions)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, foreignRequest("/api/v1/login", aliceSignIn, tc.headers, cookie))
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
				t.Errorf("%s (session in the browser: %v): %s; want 403 or 415 and no session cookie",
					tc.name, cookie != nil, strings.Join(wrong, ", "))
			}
		}
	}
	if n := len(s.authLimiter.windows); n != 0 {
		t.Errorf("the refused sign-ins were counted as failures from %d sources", n)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/incidents", nil)
	req.AddCookie(signedIn)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("the browser's own session after the refused sign-ins = %d, want 200", rec.Code)
	}
}

// The panel's own sign-in still works: a same-origin fetch, and behind a
// TLS-terminating proxy whose headers are trusted. So does a command-line
// client that sends JSON and names no origin. Behind a proxy whose headers
// are not trusted, the proxy's public host is another origin. The body must
// be JSON: a form, or YAML that a cookie mutation may carry, is refused.
func TestPasswordSignInAcceptsThePanelAndCommandLineClients(t *testing.T) {
	proxied := map[string]string{"Origin": "https://panel.example.com", "Sec-Fetch-Site": "same-origin",
		"X-Forwarded-Host": "panel.example.com", "X-Forwarded-Proto": "https"}
	for _, tc := range []struct {
		name       string
		headers    map[string]string
		behindHost string
		trustProxy bool
		want       int
		secure     bool
	}{
		{"the panel's fetch", map[string]string{"Origin": "http://example.com", "Sec-Fetch-Site": "same-origin"}, "", false, http.StatusOK, false},
		{"the panel's fetch with a charset", map[string]string{"Origin": "http://example.com", "Content-Type": "Application/JSON; charset=utf-8"}, "", false, http.StatusOK, false},
		{"a command-line client", map[string]string{}, "", false, http.StatusOK, false},
		{"behind a trusted proxy", proxied, "kubeneuron-controller.kube-neuron.svc:8080", true, http.StatusOK, true},
		{"behind an untrusted proxy", proxied, "kubeneuron-controller.kube-neuron.svc:8080", false, http.StatusForbidden, false},
		{"a command-line client sending a form", map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, "", false, http.StatusUnsupportedMediaType, false},
		{"the panel's origin sending YAML", map[string]string{"Origin": "http://example.com", "Content-Type": "application/yaml"}, "", false, http.StatusUnsupportedMediaType, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, handler, _ := basicAuthServer(t)
			s.TrustProxyHeaders(tc.trustProxy)
			req := foreignRequest("/api/v1/login", aliceSignIn, tc.headers, nil)
			if tc.behindHost != "" {
				req.Host = tc.behindHost
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			var cookie *http.Cookie
			for _, c := range rec.Result().Cookies() {
				if (c.Name == sessionCookie || c.Name == secureSessionCookie) && c.Value != "" {
					cookie = c
				}
			}
			if rec.Code != tc.want || (cookie != nil) != (tc.want == http.StatusOK) {
				t.Fatalf("status %d, session cookie %v; want %d", rec.Code, cookie != nil, tc.want)
			}
			if cookie != nil && (cookie.Secure != tc.secure || (cookie.Name == secureSessionCookie) != tc.secure) {
				t.Fatalf("session cookie %s, Secure %v; want Secure %v, and the __Host- name only then", cookie.Name, cookie.Secure, tc.secure)
			}
		})
	}
}
