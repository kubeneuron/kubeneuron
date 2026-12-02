// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// writeUser adds password user user to the users directory dir.
func writeUser(t *testing.T, dir, user, password string) {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, user), hash, 0o600); err != nil {
		t.Fatal(err)
	}
}

// issuedCookie returns the session cookie a response issues, under either
// name, or nil.
func issuedCookie(rec *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if (c.Name == sessionCookie || c.Name == secureSessionCookie) && c.Value != "" {
			return c
		}
	}
	return nil
}

// readStatus is the status of an operator read made with cookie.
func readStatus(handler http.Handler, cookie *http.Cookie) int {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/incidents", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec.Code
}

// checkStoreIndex fails t unless every session is listed under its identity
// exactly once, nothing else is listed, and no bound is exceeded.
func checkStoreIndex(t *testing.T, st *sessionStore) {
	t.Helper()
	listed := 0
	for key, own := range st.byIdentity {
		if len(own) == 0 {
			t.Fatalf("identity %q lists no sessions", key)
		}
		for _, id := range own {
			value, ok := st.sessions[id]
			if !ok || value.identity() != key {
				t.Fatalf("identity %q lists a session it does not hold", key)
			}
			if len(own) > value.identityBound() {
				t.Fatalf("identity %q lists %d sessions", key, len(own))
			}
		}
		listed += len(own)
	}
	if listed != len(st.sessions) || len(st.sessions) > maxSessions {
		t.Fatalf("%d sessions listed of %d held", listed, len(st.sessions))
	}
}

// One person's sessions are bounded: their sign-in past the bound ends their
// oldest session, so only their newest let a request in. Another person's
// sessions are untouched, and so is a session under the same name from
// another sign-in method.
func TestSessionsOfOnePersonAreBounded(t *testing.T) {
	s, handler, dir := basicAuthServer(t)
	writeUser(t, dir, "bob", "bob-pass")
	bob := issuedCookie(login(t, handler, `{"username":"bob","password":"bob-pass"}`))
	sso, err := s.sessions.create(session{actor: "user:alice", method: "oidc"}, sessionTTL)
	if err != nil {
		t.Fatal(err)
	}
	const extra = 4
	var alice []*http.Cookie
	for range maxSessionsPerIdentity + extra {
		alice = append(alice, sessionCookieFor(t, handler))
	}
	if n := len(s.sessions.sessions); n != maxSessionsPerIdentity+2 {
		t.Fatalf("%d sessions, want alice's %d newest, bob's and the other method's", n, maxSessionsPerIdentity)
	}
	for i, cookie := range alice {
		want := http.StatusOK
		if i < extra {
			want = http.StatusUnauthorized
		}
		if got := readStatus(handler, cookie); got != want {
			t.Errorf("alice's session %d of %d = %d, want %d", i+1, len(alice), got, want)
		}
	}
	if bob == nil || readStatus(handler, bob) != http.StatusOK {
		t.Error("bob's session ended")
	}
	if _, held := s.sessions.sessions[sso]; !held {
		t.Error("the session under alice's name from another sign-in method ended")
	}
	checkStoreIndex(t, s.sessions)
}

// The store holds at most maxSessions. Past it a sign-in is answered 503 with
// Retry-After and no cookie, and no session ends to make room; a person
// already at their own bound still signs in, in place of their oldest
// session. A session that expires frees its room for the next sign-in at
// once, even right after a sweep.
func TestSessionStoreIsBounded(t *testing.T) {
	s, handler, dir := basicAuthServer(t)
	writeUser(t, dir, "bob", "bob-pass")
	const bobSignIn = `{"username":"bob","password":"bob-pass"}`
	start := time.Now()
	now := start
	s.sessions.now = func() time.Time { return now }

	// carol's session expires first and dave's 40 s later.
	if _, err := s.sessions.create(session{actor: "user:carol", method: "basic"}, sessionTTL); err != nil {
		t.Fatal(err)
	}
	now = start.Add(40 * time.Second)
	if _, err := s.sessions.create(session{actor: "user:dave", method: "basic"}, sessionTTL); err != nil {
		t.Fatal(err)
	}
	// Once carol's has expired, alice's first sign-in sweeps it. Alice
	// reaches her bound, and other people fill the store.
	now = start.Add(sessionTTL + 10*time.Second)
	var alice []*http.Cookie
	for range maxSessionsPerIdentity {
		alice = append(alice, sessionCookieFor(t, handler))
	}
	if n := len(s.sessions.sessions); n != maxSessionsPerIdentity+1 {
		t.Fatalf("%d sessions once carol's expired, want alice's and dave's", n)
	}
	for i := 0; len(s.sessions.sessions) < maxSessions; i++ {
		if _, err := s.sessions.create(session{actor: fmt.Sprintf("user:person-%d", i), method: "basic"}, sessionTTL); err != nil {
			t.Fatalf("session %d: %v", len(s.sessions.sessions)+1, err)
		}
	}

	rec := login(t, handler, bobSignIn)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" || sessionCookieSet(rec) {
		t.Fatalf("sign-in to a full store = %d, Retry-After %q, sets the cookie %v; want 503, Retry-After and no cookie",
			rec.Code, rec.Header().Get("Retry-After"), sessionCookieSet(rec))
	}
	if n := len(s.sessions.sessions); n != maxSessions {
		t.Fatalf("%d sessions after the refusal, want %d", n, maxSessions)
	}
	for i, cookie := range alice {
		if got := readStatus(handler, cookie); got != http.StatusOK {
			t.Fatalf("alice's session %d = %d after the refusal, want 200", i+1, got)
		}
	}

	newest := sessionCookieFor(t, handler)
	if got := readStatus(handler, alice[0]); got != http.StatusUnauthorized {
		t.Fatalf("alice's oldest session = %d after her sign-in to a full store, want 401", got)
	}
	if got := readStatus(handler, newest); got != http.StatusOK || len(s.sessions.sessions) != maxSessions {
		t.Fatalf("alice's newest session = %d with %d sessions; want 200 and %d", got, len(s.sessions.sessions), maxSessions)
	}

	// dave's session expires 30 s after the last sweep, and bob gets its room.
	now = start.Add(sessionTTL + 41*time.Second)
	rec = login(t, handler, bobSignIn)
	if rec.Code != http.StatusOK || issuedCookie(rec) == nil || len(s.sessions.sessions) != maxSessions {
		t.Fatalf("sign-in once a session expired = %d with %d sessions; want 200 and %d", rec.Code, len(s.sessions.sessions), maxSessions)
	}
	checkStoreIndex(t, s.sessions)
}

// While the store has room, a sign-in sweeps expired sessions at most once a
// minute rather than walking every session each time. An expired session
// that waits for the next sweep is refused all the same.
func TestExpiredSessionsAreSweptAtMostOnceAMinute(t *testing.T) {
	s, handler, _ := basicAuthServer(t)
	start := time.Now()
	now := start
	s.sessions.now = func() time.Time { return now }
	first := sessionCookieFor(t, handler)
	now = start.Add(30 * time.Second)
	second := sessionCookieFor(t, handler)

	now = start.Add(sessionTTL + time.Second)
	sessionCookieFor(t, handler)
	if _, held := s.sessions.sessions[first.Value]; held {
		t.Fatal("the first sign-in after an expiry did not sweep")
	}
	now = start.Add(sessionTTL + 31*time.Second)
	sessionCookieFor(t, handler)
	if _, held := s.sessions.sessions[second.Value]; !held {
		t.Fatal("a sign-in swept again within a minute of the last sweep")
	}
	if got := readStatus(handler, second); got != http.StatusUnauthorized {
		t.Fatalf("the expired session = %d, want 401", got)
	}
	if _, held := s.sessions.sessions[second.Value]; held {
		t.Fatal("the refused expired session is still held")
	}
	checkStoreIndex(t, s.sessions)
}
