// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"fmt"
	"net/http"
	"testing"
	"time"
)

// tokenSessionServer accepts the static token and alice's Kubernetes token.
func tokenSessionServer() (*Server, http.Handler) {
	s := New(&registrationBackend{})
	s.EnableOperatorAPI(&fakeOperator{}, "static-token")
	s.SetOperatorAuthenticator(&principalAuth{token: "kube-token-of-alice"})
	return s, s.Routes()
}

// tokenSession signs in with token and returns the session cookie.
func tokenSession(t *testing.T, handler http.Handler, token string) *http.Cookie {
	t.Helper()
	rec, cookie := tokenLogin(t, handler, token)
	if cookie == nil {
		t.Fatalf("%s sign-in = %d %s", token, rec.Code, rec.Body.String())
	}
	return cookie
}

// The shared static token names no person, so its sessions count together,
// up to their own bound, and a sign-in past it ends the oldest. A person's
// Kubernetes token sessions are bounded as any person's are.
func TestTokenSessionsAreBounded(t *testing.T) {
	for _, tc := range []struct {
		token string
		bound int
	}{
		{"static-token", maxStaticTokenSessions},
		{"kube-token-of-alice", maxSessionsPerIdentity},
	} {
		s, handler := tokenSessionServer()
		const extra = 4
		var cookies []*http.Cookie
		for range tc.bound + extra {
			cookies = append(cookies, tokenSession(t, handler, tc.token))
		}
		if n := len(s.sessions.sessions); n != tc.bound {
			t.Fatalf("%s: %d sessions, want the %d newest", tc.token, n, tc.bound)
		}
		for i, cookie := range cookies {
			want := http.StatusOK
			if i < extra {
				want = http.StatusUnauthorized
			}
			if got := readStatus(handler, cookie); got != want {
				t.Errorf("%s: session %d of %d = %d, want %d", tc.token, i+1, len(cookies), got, want)
			}
		}
		checkStoreIndex(t, s.sessions)
	}
}

// A token sign-in to a full store is refused as a password sign-in is: 503
// with Retry-After and no cookie, and no session ends to make room.
func TestTokenSignInToAFullStoreIsRefused(t *testing.T) {
	s, handler := tokenSessionServer()
	for i := 0; len(s.sessions.sessions) < maxSessions; i++ {
		if _, err := s.sessions.create(session{actor: fmt.Sprintf("user:person-%d", i), method: "basic"}, sessionTTL); err != nil {
			t.Fatal(err)
		}
	}
	for _, token := range []string{"static-token", "kube-token-of-alice"} {
		rec, cookie := tokenLogin(t, handler, token)
		if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" || cookie != nil {
			t.Errorf("%s sign-in to a full store = %d, Retry-After %q, sets the cookie %v; want 503, Retry-After and no cookie",
				token, rec.Code, rec.Header().Get("Retry-After"), cookie != nil)
		}
	}
	if n := len(s.sessions.sessions); n != maxSessions {
		t.Fatalf("%d sessions after the refusals, want %d", n, maxSessions)
	}
}

// A Kubernetes token session lasts an hour, less than a session signed in
// before it. Once it expires, the next sign-in sweeps it rather than holding
// its room until the earlier session expires too.
func TestASessionThatExpiresFirstIsSweptFirst(t *testing.T) {
	s, handler := tokenSessionServer()
	start := time.Now()
	now := start
	s.sessions.now = func() time.Time { return now }
	tokenSession(t, handler, "static-token")
	now = start.Add(30 * time.Second)
	kube := tokenSession(t, handler, "kube-token-of-alice")
	now = start.Add(kubernetesSessionTTL + 2*time.Minute)
	tokenSession(t, handler, "static-token")
	if _, held := s.sessions.sessions[kube.Value]; held {
		t.Fatal("the expired Kubernetes token session is still held")
	}
	if n := len(s.sessions.sessions); n != 2 {
		t.Fatalf("%d sessions, want the two static token sessions", n)
	}
	checkStoreIndex(t, s.sessions)
}
