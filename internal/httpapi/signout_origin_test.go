// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// A page that is not the panel cannot sign a browser out: the sign-out
// refuses every foreign request, with the session cookie or without it, and
// neither clears the cookie nor ends the session. The panel's own sign-out,
// with the cookie or without it, still clears the cookie, and with it ends
// the session.
func TestSignOutRefusesOtherOriginsWithOrWithoutTheCookie(t *testing.T) {
	s, handler, _ := basicAuthServer(t)
	signedIn := sessionCookieFor(t, handler)
	for _, cookie := range []*http.Cookie{signedIn, nil} {
		for _, tc := range foreignRequests {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, foreignRequest("/api/v1/logout", "", tc.headers, cookie))
			if (rec.Code != http.StatusForbidden && rec.Code != http.StatusUnsupportedMediaType) || sessionCookieSet(rec) {
				t.Errorf("%s (with the cookie: %v): status %d, sets the session cookie %v; want 403 or 415 and no cookie",
					tc.name, cookie != nil, rec.Code, sessionCookieSet(rec))
			}
		}
	}
	if _, kept := s.sessions.sessions[signedIn.Value]; !kept {
		t.Fatal("a refused sign-out ended the session")
	}
	for _, cookie := range []*http.Cookie{nil, signedIn} {
		req := foreignRequest("/api/v1/logout", "", map[string]string{"Origin": "http://example.com", "Sec-Fetch-Site": "same-origin"}, cookie)
		req.Header.Del("Content-Type")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent || !sessionCookieSet(rec) {
			t.Fatalf("the panel's sign-out (with the cookie: %v) = %d, clears the cookie %v; want 204 and cleared",
				cookie != nil, rec.Code, sessionCookieSet(rec))
		}
	}
	if _, kept := s.sessions.sessions[signedIn.Value]; kept {
		t.Fatal("the panel's sign-out left the session")
	}
}
