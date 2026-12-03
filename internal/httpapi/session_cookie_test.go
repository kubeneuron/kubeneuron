// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

// A page on another host of the same site can set a session cookie of its
// own beside the person's, and the browser may send it first. A request that
// carries two session cookies is signed in as nobody, in either order: it
// reads as signed out, its reads and changes are refused, and no change is
// recorded under either name. Each cookie alone is still its own session.
func TestRequestWithTwoSessionCookiesIsNotSignedIn(t *testing.T) {
	s, handler, dir := basicAuthServer(t)
	op := &fakeOperator{}
	s.operator = op
	hash, err := bcrypt.GenerateFromPassword([]byte("mallory-pass"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "mallory"), hash, 0o600); err != nil {
		t.Fatal(err)
	}
	persons := sessionCookieFor(t, handler)
	rec := login(t, handler, `{"username":"mallory","password":"mallory-pass"}`)
	var planted *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie && c.Value != "" {
			planted = c
		}
	}
	if planted == nil {
		t.Fatalf("sign-in = %d: no session cookie", rec.Code)
	}
	send := func(method, path string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		req := foreignRequest(path, `{"actor":"panel"}`, map[string]string{"Origin": "http://example.com", "Sec-Fetch-Site": "same-origin"}, nil)
		req.Method = method
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	for name, order := range map[string][]*http.Cookie{"planted first": {planted, persons}, "planted last": {persons, planted}} {
		if rec := send(http.MethodGet, "/api/v1/session", order...); !strings.Contains(rec.Body.String(), `"authenticated":false`) {
			t.Errorf("%s: session = %s, want signed out", name, strings.TrimSpace(rec.Body.String()))
		}
		if rec := send(http.MethodGet, "/api/v1/incidents", order...); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: read = %d, want 401", name, rec.Code)
		}
		if rec := send(http.MethodPost, "/api/v1/incidents/inc-1/approve", order...); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: approve = %d, want 401", name, rec.Code)
		}
	}
	if len(op.decisions) != 0 {
		t.Fatalf("a request with two session cookies was recorded: %q", op.decisions)
	}
	for user, cookie := range map[string]*http.Cookie{"alice": persons, "mallory": planted} {
		if rec := send(http.MethodGet, "/api/v1/session", cookie); !strings.Contains(rec.Body.String(), `"actor":"user:`+user+`"`) {
			t.Errorf("%s's cookie alone: session = %s", user, strings.TrimSpace(rec.Body.String()))
		}
	}
}
