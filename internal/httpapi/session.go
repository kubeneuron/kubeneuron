// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/kubeneuron/kubeneuron/internal/metrics"
)

// Browser sessions for the embedded panel. Humans sign in with a username
// and password (bcrypt hashes from a Kubernetes Secret) or through OIDC;
// automation keeps using bearer credentials. Sessions live in the leader's
// memory: a controller restart or failover signs everyone out, which is
// deliberately fail-closed and cheap to recover from.

const (
	sessionCookie   = "kn_session"
	sessionTTL      = 12 * time.Hour
	sessionIDBytes  = 32
	maxLoginBytes   = 4 << 10
	bcryptMaxSecret = 72 // bcrypt truncates beyond 72 bytes; reject instead
)

type session struct {
	actor               string
	method              string
	expires             time.Time
	passwordFingerprint [sha256.Size]byte
}

type sessionStore struct {
	mu       sync.Mutex
	sessions map[string]session
	now      func() time.Time
}

func newSessionStore() *sessionStore {
	return &sessionStore{sessions: make(map[string]session), now: time.Now}
}

func (st *sessionStore) create(value session) (string, error) {
	raw := make([]byte, sessionIDBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	id := base64.RawURLEncoding.EncodeToString(raw)
	st.mu.Lock()
	defer st.mu.Unlock()
	for key, existing := range st.sessions { // opportunistic expiry sweep
		if st.now().After(existing.expires) {
			delete(st.sessions, key)
		}
	}
	value.expires = st.now().Add(sessionTTL)
	st.sessions[id] = value
	return id, nil
}

func (st *sessionStore) lookup(id string) (session, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	got, ok := st.sessions[id]
	if !ok || st.now().After(got.expires) {
		delete(st.sessions, id)
		return session{}, false
	}
	return got, true
}

func (st *sessionStore) revoke(id string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	delete(st.sessions, id)
}

// SetBasicUsersDir enables username/password sign-in. Every file in dir is
// one user: the filename is the username, the content a bcrypt hash —
// exactly how the operator mounts the referenced Kubernetes Secret. Files
// are read per attempt, so rotating the Secret needs no restart.
func (s *Server) SetBasicUsersDir(dir string) { s.basicUsersDir = dir }

// BasicAuthEnabled reports whether password sign-in is configured.
func (s *Server) BasicAuthEnabled() bool { return s.basicUsersDir != "" }

func (s *Server) verifyBasicUser(username, password string) ([sha256.Size]byte, bool) {
	if s.basicUsersDir == "" || username == "" || password == "" || len(password) > bcryptMaxSecret {
		return [sha256.Size]byte{}, false
	}
	// The username becomes a filename: refuse anything path-like outright.
	if strings.ContainsAny(username, "/\\") || strings.HasPrefix(username, ".") {
		return [sha256.Size]byte{}, false
	}
	hash, err := os.ReadFile(filepath.Join(s.basicUsersDir, username))
	if err != nil {
		// Equalize timing between unknown users and wrong passwords.
		_ = bcrypt.CompareHashAndPassword([]byte("$2a$10$0123456789012345678901uGZwLBIV1i6Sw2Qh6ePGXH7Vc7XG8om"), []byte(password))
		return [sha256.Size]byte{}, false
	}
	hash = bytes.TrimSpace(hash)
	if bcrypt.CompareHashAndPassword(hash, []byte(password)) != nil {
		return [sha256.Size]byte{}, false
	}
	return sha256.Sum256(hash), true
}

func (s *Server) issueSession(w http.ResponseWriter, r *http.Request, value session) error {
	id, err := s.sessions.create(value)
	if err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: id, Path: "/",
		HttpOnly: true, SameSite: http.SameSiteLaxMode,
		Secure: s.requestIsSecure(r), MaxAge: int(sessionTTL.Seconds()),
	})
	return nil
}

// sessionCookieValue returns the request's session cookie. A request that
// carries two is treated as carrying none: a page on another host of the
// same site can set a session cookie of its own beside the person's, and the
// browser may send it first.
func sessionCookieValue(r *http.Request) (string, bool) {
	cookies := r.CookiesNamed(sessionCookie)
	if len(cookies) != 1 || cookies[0].Value == "" {
		return "", false
	}
	return cookies[0].Value, true
}

// sessionIdentity resolves the request's session cookie, if any.
func (s *Server) sessionIdentity(r *http.Request) (OperatorIdentity, bool) {
	id, ok := sessionCookieValue(r)
	if !ok {
		return OperatorIdentity{}, false
	}
	got, ok := s.sessions.lookup(id)
	if !ok {
		return OperatorIdentity{}, false
	}
	if got.method == "basic" {
		hash, err := os.ReadFile(filepath.Join(s.basicUsersDir, strings.TrimPrefix(got.actor, "user:")))
		fingerprint := sha256.Sum256(bytes.TrimSpace(hash))
		if err != nil || subtle.ConstantTimeCompare(fingerprint[:], got.passwordFingerprint[:]) != 1 {
			s.sessions.revoke(id)
			return OperatorIdentity{}, false
		}
	}
	return OperatorIdentity{Actor: got.actor, Method: got.method}, true
}

// handleLogin signs a human in with username/password from the users Secret.
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if s.operator == nil || s.operatorToken == "" {
		writeOperatorAPIDisabled(w)
		return
	}
	if !s.BasicAuthEnabled() {
		http.Error(w, "password sign-in is not configured", http.StatusNotFound)
		return
	}
	if status, reason := s.checkSignIn(r); status != 0 {
		http.Error(w, reason, status)
		return
	}
	source := remoteSource(r)
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxLoginBytes)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	// Bounded concurrency around the verification.
	//
	// The ordering below is deliberate and stays: verifying BEFORE consulting
	// the per-source throttle is what lets a correct password authenticate from
	// an IP with many prior failures, so a shared NAT egress cannot lock every
	// operator behind it out. But it also means the throttle prevents no bcrypt
	// at all, and bcrypt at cost 10 is ~100ms of CPU on the process that is the
	// sole elected leader. Unauthenticated, at whatever rate the attacker
	// chooses, that starves the reconcile walk, agent action polling and the
	// outbox drain.
	//
	// The 72-byte cap the comment used to lean on answers a different question:
	// it bounds the cost of ONE request, not the rate of them.
	//
	// A semaphore keeps both properties. A correct password still authenticates
	// from anywhere; the fleet's control plane cannot be spent on password
	// guesses. Past the limit callers are told to retry rather than queued,
	// because queueing is the same starvation with extra memory.
	select {
	case s.loginSlots <- struct{}{}:
		defer func() { <-s.loginSlots }()
	default:
		w.Header().Set("Retry-After", "1")
		http.Error(w, "too many sign-in attempts in flight", http.StatusServiceUnavailable)
		return
	}
	actor := "user:" + strings.TrimSpace(req.Username)
	fingerprint, ok := s.verifyBasicUser(strings.TrimSpace(req.Username), req.Password)
	if !ok {
		s.authLimiter.record(source)
		metrics.AuthFailures.WithLabelValues("operator").Inc()
		if s.authLimiter.blocked(source) {
			http.Error(w, TooManyFailedAuthentications, http.StatusTooManyRequests)
			return
		}
		http.Error(w, "invalid username or password", http.StatusUnauthorized)
		return
	}
	if err := s.issueSession(w, r, session{actor: actor, method: "basic", passwordFingerprint: fingerprint}); err != nil {
		http.Error(w, "session unavailable", http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]string{"actor": actor})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	// Signing out changes what the browser holds, so it must come from the
	// panel's own origin whether or not the request carries the session
	// cookie: clearing the cookie needs none.
	if status, reason := s.checkSessionMutation(r); status != 0 {
		http.Error(w, reason, status)
		return
	}
	if cookie, err := r.Cookie(sessionCookie); err == nil {
		s.sessions.revoke(cookie.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true})
	w.WriteHeader(http.StatusNoContent)
}

// handleSession tells the panel who is signed in and which sign-in methods
// exist. It intentionally works unauthenticated so the login page can
// render the right controls.
func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{
		"authenticated": false,
		"basic":         s.BasicAuthEnabled(),
		"sso":           s.oidc != nil,
	}
	if identity, ok := s.sessionIdentity(r); ok {
		out["authenticated"] = true
		out["actor"] = identity.Actor
		out["method"] = identity.Method
	}
	writeJSON(w, out)
}
