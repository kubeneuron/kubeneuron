// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/kubeneuron/kubeneuron/internal/metrics"
)

// maxTokenLoginBytes bounds the token sign-in body; a Kubernetes token is a
// few kilobytes at most.
const maxTokenLoginBytes = 16 << 10

// handleTokenLogin exchanges an operator token for a panel session, so the
// page keeps no credential a script could read.
//
// The static operator token gives a "static-token" session that keeps only
// the token's digest: a rotated token ends it at the next request. A
// Kubernetes token is reviewed once; the session keeps who it belongs to,
// not the token, and each request asks Kubernetes whether that principal may
// still act (authorizePrincipal). Such a session lasts kubernetesSessionTTL.
func (s *Server) handleTokenLogin(w http.ResponseWriter, r *http.Request) {
	if s.operator == nil || s.operatorToken == "" {
		writeOperatorAPIDisabled(w)
		return
	}
	// A page of another origin must not sign a browser in to a session of its
	// choosing.
	if status, reason := s.checkSessionMutation(r); status != 0 {
		http.Error(w, reason, status)
		return
	}
	var req struct {
		Token string `json:"token"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxTokenLoginBytes)
	if err := decodeSignIn(r.Body, &req); err != nil {
		switch {
		case errors.As(err, new(*http.MaxBytesError)):
			writeAPIError(w, "sign-in request is too large", http.StatusRequestEntityTooLarge)
		case errors.Is(err, errSignInTrailingData):
			writeAPIError(w, errSignInTrailingData.Error(), http.StatusBadRequest)
		case errors.Is(err, errSignInUnknownField):
			writeAPIError(w, errSignInUnknownField.Error()+": send only token", http.StatusBadRequest)
		default:
			writeAPIError(w, "bad request", http.StatusBadRequest)
		}
		return
	}
	token := strings.TrimSpace(req.Token)
	if token == "" {
		writeAPIError(w, "token is required", http.StatusBadRequest)
		return
	}
	source := remoteSource(r)
	if current := s.currentOperatorToken(); current != "" && subtle.ConstantTimeCompare([]byte(token), []byte(current)) == 1 {
		if err := s.issueSession(w, r, session{method: "static-token", tokenFingerprint: sha256.Sum256([]byte(current))}); err != nil {
			writeSessionError(w, err)
			return
		}
		writeJSON(w, map[string]string{"actor": "", "method": "static-token"})
		return
	}
	principals, ok := s.operatorAuth.(PrincipalAuthenticator)
	if !ok {
		s.refuseTokenLogin(w, source, "", nil, http.StatusUnauthorized)
		return
	}
	credKey := s.negativeAuth.hash("Bearer " + token)
	select {
	case s.operatorAuthSlots <- struct{}{}:
		defer func() { <-s.operatorAuthSlots }()
	default:
		metrics.AuthFailures.WithLabelValues("operator").Inc()
		w.Header().Set("Retry-After", "1")
		writeAPIError(w, "too many authentications in flight; try again", http.StatusServiceUnavailable)
		return
	}
	if s.authLimiter.blocked(source) && s.negativeAuth.seen(credKey) {
		metrics.AuthFailures.WithLabelValues("operator").Inc()
		writeAPIError(w, TooManyFailedAuthentications, http.StatusTooManyRequests)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), agentAuthenticationTimeout)
	defer cancel()
	principal, err := principals.ReviewOperatorToken(ctx, token)
	var identity OperatorIdentity
	if err == nil {
		identity, err = principals.AuthorizeOperator(ctx, principal, "get")
	}
	if err != nil {
		s.refuseTokenLogin(w, source, credKey, err, httpStatusOf(err))
		return
	}
	if err := s.issueSession(w, r, session{actor: identity.Actor, method: identity.Method, principal: &principal}); err != nil {
		writeSessionError(w, err)
		return
	}
	writeJSON(w, map[string]string{"actor": identity.Actor, "method": identity.Method})
}

// refuseTokenLogin answers a failed token sign-in as the bearer path answers
// a failed authentication: it counts against the source, and a credential
// the authenticator rejected is remembered.
func (s *Server) refuseTokenLogin(w http.ResponseWriter, source, credKey string, err error, status int) {
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		s.authLimiter.record(source)
		if credKey != "" {
			s.negativeAuth.remember(credKey)
		}
		metrics.AuthFailures.WithLabelValues("operator").Inc()
		slog.Warn("operator token sign-in failed", "remote", source, "status", status)
	}
	if s.authLimiter.blocked(source) {
		writeAPIError(w, TooManyFailedAuthentications, http.StatusTooManyRequests)
		return
	}
	refuseOperatorAuthentication(w, err, status)
}

// authorizePrincipal asks whether the principal of a Kubernetes-token session
// may verb, bounded like the bearer path's review.
func (s *Server) authorizePrincipal(ctx context.Context, principal OperatorPrincipal, verb string) (OperatorIdentity, error) {
	principals, ok := s.operatorAuth.(PrincipalAuthenticator)
	if !ok {
		return OperatorIdentity{}, authStatus(http.StatusUnauthorized)
	}
	select {
	case s.operatorAuthSlots <- struct{}{}:
		defer func() { <-s.operatorAuthSlots }()
	default:
		return OperatorIdentity{}, authStatus(http.StatusServiceUnavailable)
	}
	ctx, cancel := context.WithTimeout(ctx, agentAuthenticationTimeout)
	defer cancel()
	return principals.AuthorizeOperator(ctx, principal, verb)
}

type authStatus int

func (e authStatus) Error() string   { return http.StatusText(int(e)) }
func (e authStatus) HTTPStatus() int { return int(e) }

// httpStatusOf is the status an authentication error selects, 401 when it
// selects none.
func httpStatusOf(err error) int {
	var statusErr HTTPStatusError
	if errors.As(err, &statusErr) {
		return statusErr.HTTPStatus()
	}
	return http.StatusUnauthorized
}
