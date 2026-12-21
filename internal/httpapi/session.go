// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/kubeneuron/kubeneuron/internal/metrics"
)

// Browser sessions for the embedded panel. Humans sign in with a username
// and password (bcrypt hashes from a Kubernetes Secret), through OIDC, or by
// exchanging an operator token for a session (handleTokenLogin), so the page
// never holds a credential; automation keeps using bearer credentials. Sessions live in the leader's
// memory: a controller restart or failover signs everyone out, which is
// deliberately fail-closed and cheap to recover from.

const (
	// sessionCookie is the session cookie's name over plain HTTP, and
	// secureSessionCookie its name over HTTPS. Browsers accept a cookie whose
	// name has the __Host- prefix only from the host itself, Secure, with
	// Path=/ and no Domain, so no page on another host of the same site can
	// set one for the panel's host. Over HTTPS only that one is read.
	sessionCookie       = "kn_session"
	secureSessionCookie = "__Host-kn_session"
	sessionTTL          = 12 * time.Hour
	// kubernetesSessionTTL bounds a session signed in with a Kubernetes token.
	// The session keeps who the token belongs to, not the token, and asks
	// Kubernetes on each request whether that principal may still act; it
	// cannot see the token itself expire or be revoked.
	kubernetesSessionTTL = time.Hour
	sessionIDBytes       = 32
	maxLoginBytes        = 4 << 10
	bcryptMaxSecret      = 72 // bcrypt truncates beyond 72 bytes; reject instead
	// maxSessions bounds the sessions the controller holds. Past it a sign-in
	// is refused until a session ends or expires; none ends to make room.
	maxSessions = 4096
	// maxSessionsPerIdentity bounds the sessions of one person; their next
	// sign-in ends their oldest.
	maxSessionsPerIdentity = 16
	// maxStaticTokenSessions bounds the sessions signed in with the shared
	// static token. It names no person, so they count together; the next
	// sign-in past the bound ends the oldest.
	maxStaticTokenSessions = 256
	// sessionSweepInterval is the least time between two sweeps of expired
	// sessions while the store has room, and how long a sign-in refused for
	// a full store is told to wait.
	sessionSweepInterval = time.Minute
)

// errTooManySessions is why a sign-in gets no session while the store is full
// of sessions that have not expired.
var errTooManySessions = errors.New("too many sessions")

type session struct {
	actor               string
	method              string
	expires             time.Time
	passwordFingerprint [sha256.Size]byte
	// tokenFingerprint is the sha256 of the static operator token a
	// "static-token" session signed in with; a rotated token ends it.
	tokenFingerprint [sha256.Size]byte
	// principal is who a "kubernetes" session's token belonged to; each
	// request is authorized for it.
	principal *OperatorPrincipal
}

// identity is whose session it is: one person, signed in one way.
func (v session) identity() string { return v.method + "\x00" + v.actor }

// identityBound is how many sessions v's identity may hold.
func (v session) identityBound() int {
	if v.method == "static-token" {
		return maxStaticTokenSessions
	}
	return maxSessionsPerIdentity
}

type sessionStore struct {
	mu       sync.Mutex
	sessions map[string]session
	// byIdentity lists each identity's session IDs, oldest first.
	byIdentity map[string][]string
	// earliest is no later than the earliest expiry of a session held, and
	// swept is when expired sessions were last removed. A sign-in sweeps only
	// once a session may have expired, and while the store has room at most
	// once a sessionSweepInterval, rather than walking every session each
	// time.
	earliest, swept time.Time
	now             func() time.Time
}

func newSessionStore() *sessionStore {
	return &sessionStore{sessions: make(map[string]session), byIdentity: make(map[string][]string), now: time.Now}
}

func (st *sessionStore) create(value session, ttl time.Duration) (string, error) {
	raw := make([]byte, sessionIDBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	id := base64.RawURLEncoding.EncodeToString(raw)
	st.mu.Lock()
	defer st.mu.Unlock()
	now := st.now()
	if now.After(st.earliest) && (len(st.sessions) >= maxSessions || now.Sub(st.swept) >= sessionSweepInterval) {
		st.sweep(now)
	}
	key := value.identity()
	if own := st.byIdentity[key]; len(own) >= value.identityBound() {
		st.remove(own[0])
	} else if len(st.sessions) >= maxSessions {
		return "", errTooManySessions
	}
	value.expires = now.Add(ttl)
	st.sessions[id] = value
	st.byIdentity[key] = append(st.byIdentity[key], id)
	if len(st.sessions) == 1 || value.expires.Before(st.earliest) {
		st.earliest = value.expires
	}
	return id, nil
}

// sweep removes the expired sessions; st.mu is held.
func (st *sessionStore) sweep(now time.Time) {
	st.earliest = time.Time{}
	for id, existing := range st.sessions {
		if now.After(existing.expires) {
			st.remove(id)
		} else if st.earliest.IsZero() || existing.expires.Before(st.earliest) {
			st.earliest = existing.expires
		}
	}
	st.swept = now
}

// remove ends session id; st.mu is held.
func (st *sessionStore) remove(id string) {
	value, ok := st.sessions[id]
	if !ok {
		return
	}
	delete(st.sessions, id)
	key := value.identity()
	if own := slices.DeleteFunc(st.byIdentity[key], func(other string) bool { return other == id }); len(own) > 0 {
		st.byIdentity[key] = own
	} else {
		delete(st.byIdentity, key)
	}
}

func (st *sessionStore) lookup(id string) (session, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	got, ok := st.sessions[id]
	if !ok || st.now().After(got.expires) {
		st.remove(id)
		return session{}, false
	}
	return got, true
}

func (st *sessionStore) revoke(id string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.remove(id)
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
	ttl := sessionTTL
	if value.principal != nil {
		ttl = kubernetesSessionTTL
	}
	id, err := s.sessions.create(value, ttl)
	if err != nil {
		return err
	}
	// Strict: the browser sends the cookie only with requests the panel's own
	// pages make, never with a request another site starts, a link included.
	http.SetCookie(w, &http.Cookie{
		Name: s.sessionCookieName(r), Value: id, Path: "/",
		HttpOnly: true, SameSite: http.SameSiteStrictMode,
		Secure: s.requestIsSecure(r), MaxAge: int(ttl.Seconds()),
	})
	return nil
}

// writeSessionError answers a sign-in that was granted no session.
func writeSessionError(w http.ResponseWriter, err error) {
	if errors.Is(err, errTooManySessions) {
		w.Header().Set("Retry-After", strconv.Itoa(int(sessionSweepInterval/time.Second)))
		writeAPIError(w, "too many sessions; try again later", http.StatusServiceUnavailable)
		return
	}
	writeAPIError(w, "session unavailable", http.StatusInternalServerError)
}

// sessionCookieName is the name of the session cookie that counts for r.
func (s *Server) sessionCookieName(r *http.Request) string {
	if s.requestIsSecure(r) {
		return secureSessionCookie
	}
	return sessionCookie
}

// sessionCookieValue returns the request's session cookie. A request that
// carries two is treated as carrying none: over plain HTTP a page on another
// host of the same site can set a session cookie of its own beside the
// person's, and the browser may send it first.
func (s *Server) sessionCookieValue(r *http.Request) (string, bool) {
	cookies := r.CookiesNamed(s.sessionCookieName(r))
	if len(cookies) != 1 || cookies[0].Value == "" {
		return "", false
	}
	return cookies[0].Value, true
}

// sessionIdentity resolves the request's session cookie, if any. For a
// session signed in with a Kubernetes token it also returns the principal,
// which each request must authorize (authorizePrincipal).
func (s *Server) sessionIdentity(r *http.Request) (OperatorIdentity, *OperatorPrincipal, bool) {
	id, ok := s.sessionCookieValue(r)
	if !ok {
		return OperatorIdentity{}, nil, false
	}
	got, ok := s.sessions.lookup(id)
	if !ok {
		return OperatorIdentity{}, nil, false
	}
	switch got.method {
	case "basic":
		hash, err := os.ReadFile(filepath.Join(s.basicUsersDir, strings.TrimPrefix(got.actor, "user:")))
		fingerprint := sha256.Sum256(bytes.TrimSpace(hash))
		if err != nil || subtle.ConstantTimeCompare(fingerprint[:], got.passwordFingerprint[:]) != 1 {
			s.sessions.revoke(id)
			return OperatorIdentity{}, nil, false
		}
	case "static-token":
		current := s.currentOperatorToken()
		fingerprint := sha256.Sum256([]byte(current))
		if current == "" || subtle.ConstantTimeCompare(fingerprint[:], got.tokenFingerprint[:]) != 1 {
			s.sessions.revoke(id)
			return OperatorIdentity{}, nil, false
		}
	}
	return OperatorIdentity{Actor: got.actor, Method: got.method}, got.principal, true
}

// errSignInTrailingData refuses a sign-in body that carries more than white
// space after its JSON value.
var errSignInTrailingData = errors.New("sign-in request has data after its JSON body")

// errSignInUnknownField refuses a sign-in body with a field the route does
// not read. The field's name is not echoed: the route answers callers that
// have not signed in.
var errSignInUnknownField = errors.New("sign-in request has a field this route does not read")

// decodeSignIn decodes a sign-in body into v. The body is one JSON value with
// only the fields v declares, and at most white space after it: a field v
// does not declare is refused with errSignInUnknownField and whatever follows
// the value with errSignInTrailingData, rather than ignored. An error reading
// the body, a body past its limit included, is returned as it is.
func decodeSignIn(body io.Reader, v any) error {
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		if strings.HasPrefix(err.Error(), "json: unknown field ") {
			return errSignInUnknownField
		}
		return err
	}
	if err := ensureJSONEOF(dec); err != nil {
		if jsonFeedback(err) != "" {
			return errSignInTrailingData
		}
		return err
	}
	return nil
}

// handleLogin signs a human in with username/password from the users Secret.
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if s.operator == nil || s.operatorToken == "" {
		writeOperatorAPIDisabled(w)
		return
	}
	if !s.BasicAuthEnabled() {
		writeAPIError(w, "password sign-in is not configured", http.StatusNotFound)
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
	if err := decodeSignIn(r.Body, &req); err != nil {
		switch {
		case errors.As(err, new(*http.MaxBytesError)):
			writeAPIError(w, "sign-in request is too large", http.StatusRequestEntityTooLarge)
		case errors.Is(err, errSignInTrailingData):
			writeAPIError(w, errSignInTrailingData.Error(), http.StatusBadRequest)
		case errors.Is(err, errSignInUnknownField):
			writeAPIError(w, errSignInUnknownField.Error()+": send only username and password", http.StatusBadRequest)
		default:
			writeAPIError(w, "bad request", http.StatusBadRequest)
		}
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
		writeAPIError(w, "too many sign-in attempts in flight", http.StatusServiceUnavailable)
		return
	}
	actor := "user:" + strings.TrimSpace(req.Username)
	fingerprint, ok := s.verifyBasicUser(strings.TrimSpace(req.Username), req.Password)
	if !ok {
		s.authLimiter.record(source)
		metrics.AuthFailures.WithLabelValues("operator").Inc()
		// The line names the source, as a refused bearer token does, and not
		// the user name: a password is sometimes typed into that field.
		slog.Warn("operator password sign-in failed", "remote", source, "status", http.StatusUnauthorized)
		if s.authLimiter.blocked(source) {
			writeAPIError(w, TooManyFailedAuthentications, http.StatusTooManyRequests)
			return
		}
		writeAPIError(w, "invalid username or password", http.StatusUnauthorized)
		return
	}
	if err := s.issueSession(w, r, session{actor: actor, method: "basic", passwordFingerprint: fingerprint}); err != nil {
		writeSessionError(w, err)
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
	// It ends every session the request carries, under either name, and
	// clears both cookies.
	for _, cookie := range r.Cookies() {
		if cookie.Name == sessionCookie || cookie.Name == secureSessionCookie {
			s.sessions.revoke(cookie.Value)
		}
	}
	for _, name := range []string{sessionCookie, secureSessionCookie} {
		http.SetCookie(w, &http.Cookie{Name: name, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: name == secureSessionCookie})
	}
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
	if identity, _, ok := s.sessionIdentity(r); ok {
		out["authenticated"] = true
		out["actor"] = identity.Actor
		out["method"] = identity.Method
	}
	writeJSON(w, out)
}
