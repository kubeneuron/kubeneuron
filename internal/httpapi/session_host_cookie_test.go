// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/oauth2"
)

// roundTrip serves req and returns the response.
func roundTrip(handler http.Handler, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

// overHTTPS is a request to path as it reaches the controller over HTTPS:
// directly, or from a TLS-terminating proxy whose headers are trusted. A
// request that is not a GET comes from the panel's own page.
func overHTTPS(method, path, body string, proxied bool, cookies ...*http.Cookie) *http.Request {
	target := "https://example.com" + path
	if proxied {
		target = "http://example.com" + path
	}
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if proxied {
		req.Header.Set("X-Forwarded-Proto", "https")
	}
	if method != http.MethodGet {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "https://example.com")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	return req
}

// Over HTTPS, directly or behind a trusted TLS-terminating proxy, the session
// cookie has the __Host- prefix: Secure, for /, with no Domain. Only that
// cookie is read there, so a kn_session cookie, which a page on another host
// of the same site can set, signs no request in, even with a valid session in
// it. Over plain HTTP the cookie is kn_session as before, and a __Host- cookie
// is not read.
func TestSessionCookieOverHTTPSHasTheHostPrefix(t *testing.T) {
	for _, proxied := range []bool{false, true} {
		s, handler, _ := basicAuthServer(t)
		s.TrustProxyHeaders(proxied)
		rec := roundTrip(handler, overHTTPS(http.MethodPost, "/api/v1/login", aliceSignIn, proxied))
		cookie := issuedCookie(rec)
		if cookie == nil || cookie.Name != secureSessionCookie || !cookie.Secure || cookie.Path != "/" || cookie.Domain != "" || !cookie.HttpOnly {
			t.Fatalf("proxied %v: sign-in over HTTPS = %d, cookie %+v; want a Secure, HttpOnly %s for / with no Domain", proxied, rec.Code, cookie, secureSessionCookie)
		}
		if got := roundTrip(handler, overHTTPS(http.MethodGet, "/api/v1/incidents", "", proxied, cookie)).Code; got != http.StatusOK {
			t.Fatalf("proxied %v: a read with it over HTTPS = %d, want 200", proxied, got)
		}
		old := &http.Cookie{Name: sessionCookie, Value: cookie.Value}
		if got := roundTrip(handler, overHTTPS(http.MethodGet, "/api/v1/incidents", "", proxied, old)).Code; got != http.StatusUnauthorized {
			t.Fatalf("proxied %v: a read with the session as %s over HTTPS = %d, want 401", proxied, sessionCookie, got)
		}
		if got := readStatus(handler, cookie); got != http.StatusUnauthorized {
			t.Fatalf("proxied %v: a read with %s over HTTP = %d, want 401", proxied, secureSessionCookie, got)
		}
	}
	_, handler, _ := basicAuthServer(t)
	cookie := issuedCookie(login(t, handler, aliceSignIn))
	if cookie == nil || cookie.Name != sessionCookie || cookie.Secure || readStatus(handler, cookie) != http.StatusOK {
		t.Fatalf("sign-in over HTTP issued %+v; want %s, not Secure, that reads", cookie, sessionCookie)
	}
}

// Over HTTPS a session cookie that a page on another host of the same site
// set under the old name is not read: a browser that holds only that cookie
// is signed out and can change nothing, and one that holds the person's own
// __Host- cookie beside it is the person's, in either order. Two __Host-
// cookies, which only the panel's own host could set, sign in as nobody.
func TestPlantedSessionCookieIsIgnoredOverHTTPS(t *testing.T) {
	s, handler, dir := basicAuthServer(t)
	op := &fakeOperator{}
	s.operator = op
	writeUser(t, dir, "mallory", "mallory-pass")
	planted := issuedCookie(login(t, handler, `{"username":"mallory","password":"mallory-pass"}`))
	persons := issuedCookie(roundTrip(handler, overHTTPS(http.MethodPost, "/api/v1/login", aliceSignIn, false)))
	other := issuedCookie(roundTrip(handler, overHTTPS(http.MethodPost, "/api/v1/login", aliceSignIn, false)))
	if planted == nil || planted.Name != sessionCookie || persons == nil || other == nil {
		t.Fatalf("sign-ins issued %+v, %+v, %+v", planted, persons, other)
	}
	session := func(cookies ...*http.Cookie) string {
		return strings.TrimSpace(roundTrip(handler, overHTTPS(http.MethodGet, "/api/v1/session", "", false, cookies...)).Body.String())
	}
	if got := session(planted); !strings.Contains(got, `"authenticated":false`) {
		t.Errorf("only the planted cookie: session = %s, want signed out", got)
	}
	if rec := roundTrip(handler, overHTTPS(http.MethodPost, "/api/v1/incidents/inc-1/approve", `{"actor":"panel"}`, false, planted)); rec.Code != http.StatusUnauthorized {
		t.Errorf("an approval with only the planted cookie = %d, want 401", rec.Code)
	}
	if len(op.decisions) != 0 {
		t.Fatalf("a request with only the planted cookie was recorded: %q", op.decisions)
	}
	for name, order := range map[string][]*http.Cookie{"planted first": {planted, persons}, "planted last": {persons, planted}} {
		if got := session(order...); !strings.Contains(got, `"actor":"user:alice"`) {
			t.Errorf("%s: session = %s, want alice's", name, got)
		}
	}
	if got := session(persons, other); !strings.Contains(got, `"authenticated":false`) {
		t.Errorf("two %s cookies: session = %s, want signed out", secureSessionCookie, got)
	}
}

// Sign-out ends every session the request carries, under either name, and
// clears both cookies, the __Host- one as such: Secure, for /.
func TestSignOutEndsAndClearsBothSessionCookies(t *testing.T) {
	s, handler, _ := basicAuthServer(t)
	secure := issuedCookie(roundTrip(handler, overHTTPS(http.MethodPost, "/api/v1/login", aliceSignIn, false)))
	plain := issuedCookie(login(t, handler, aliceSignIn))
	req := overHTTPS(http.MethodPost, "/api/v1/logout", "", false, secure, plain)
	req.Header.Del("Content-Type")
	rec := roundTrip(handler, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("sign-out = %d %s, want 204", rec.Code, rec.Body.String())
	}
	cleared := map[string]bool{}
	for _, c := range rec.Result().Cookies() {
		if c.MaxAge < 0 && c.Value == "" && c.Path == "/" && c.Domain == "" && c.Secure == (c.Name == secureSessionCookie) {
			cleared[c.Name] = true
		}
	}
	if !cleared[sessionCookie] || !cleared[secureSessionCookie] {
		t.Fatalf("sign-out cleared %v, want both cookies", cleared)
	}
	if n := len(s.sessions.sessions); n != 0 {
		t.Fatalf("%d sessions after the sign-out, want none", n)
	}
}

// Over HTTPS the state of a single sign-on under way is kept in a __Host-
// cookie for /, and only that cookie is read when the provider sends the
// browser back. A state cookie under the old name, which a page on another
// host of the same site could set with the state of a sign-in it started
// itself, is refused before the code is exchanged, and so are two state
// cookies. Over plain HTTP the state cookie is kn_oidc_state as before.
func TestSingleSignOnStateOverHTTPSHasTheHostPrefix(t *testing.T) {
	var exchanges atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		exchanges.Add(1)
		http.Error(w, "unknown code", http.StatusBadRequest)
	}))
	defer provider.Close()
	s := New(&registrationBackend{})
	s.oidc = &oidcAuthenticator{oauth: oauth2.Config{
		ClientID:    "panel",
		Endpoint:    oauth2.Endpoint{AuthURL: provider.URL + "/auth", TokenURL: provider.URL + "/token", AuthStyle: oauth2.AuthStyleInParams},
		RedirectURL: "https://example.com/api/v1/auth/oidc/callback",
	}}
	handler := s.Routes()
	start := func(target string) *http.Cookie {
		t.Helper()
		rec := roundTrip(handler, httptest.NewRequest(http.MethodGet, target+"/api/v1/auth/oidc/login", nil))
		cookies := rec.Result().Cookies()
		if len(cookies) != 1 {
			t.Fatalf("sign-in at %s set %d cookies", target, len(cookies))
		}
		location, err := url.Parse(rec.Header().Get("Location"))
		if err != nil || location.Query().Get("state") != cookies[0].Value {
			t.Fatalf("the redirect %q does not carry the state", rec.Header().Get("Location"))
		}
		return cookies[0]
	}
	callback := func(target, state string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, target+"/api/v1/auth/oidc/callback?code=c&state="+url.QueryEscape(state), nil)
		for _, c := range cookies {
			req.AddCookie(c)
		}
		return roundTrip(handler, req)
	}

	state := start("https://example.com")
	if state.Name != secureOIDCStateCookie || !state.Secure || state.Path != "/" || state.Domain != "" || !state.HttpOnly {
		t.Fatalf("state cookie over HTTPS = %+v; want a Secure, HttpOnly %s for / with no Domain", state, secureOIDCStateCookie)
	}
	for name, cookies := range map[string][]*http.Cookie{
		"the state under the old name": {{Name: oidcStateCookie, Value: state.Value}},
		"two state cookies":            {state, {Name: secureOIDCStateCookie, Value: state.Value}},
	} {
		if rec := callback("https://example.com", state.Value, cookies...); rec.Code != http.StatusBadRequest || exchanges.Load() != 0 {
			t.Fatalf("%s over HTTPS = %d after %d code exchanges; want 400 and none", name, rec.Code, exchanges.Load())
		}
	}
	rec := callback("https://example.com", state.Value, state)
	if rec.Code != http.StatusBadGateway || exchanges.Load() != 1 {
		t.Fatalf("the browser's own state over HTTPS = %d after %d code exchanges; want the code exchanged", rec.Code, exchanges.Load())
	}
	if cleared := rec.Result().Cookies(); len(cleared) != 1 || cleared[0].Name != secureOIDCStateCookie || cleared[0].MaxAge >= 0 || !cleared[0].Secure || cleared[0].Path != "/" {
		t.Fatalf("the callback over HTTPS set %+v; want the state cookie cleared", cleared)
	}

	state = start("http://example.com")
	if state.Name != oidcStateCookie || state.Secure || state.Path != "/api/v1/auth/oidc" {
		t.Fatalf("state cookie over HTTP = %+v; want %s for /api/v1/auth/oidc, not Secure", state, oidcStateCookie)
	}
	if rec := callback("http://example.com", state.Value, state); rec.Code != http.StatusBadGateway || exchanges.Load() != 2 {
		t.Fatalf("the browser's own state over HTTP = %d after %d code exchanges; want the code exchanged", rec.Code, exchanges.Load())
	}
}
