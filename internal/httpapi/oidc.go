// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	gooidc "github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// OIDC single sign-on for the panel: any spec-compliant provider (Okta,
// Keycloak, Dex, Entra, Google, …). The controller runs the authorization
// code flow; the verified identity (email when present, else subject)
// becomes the audited actor. Bearer credentials for CLI/automation are
// untouched.

const (
	// oidcStateCookie holds the state of a sign-in under way over plain HTTP,
	// and secureOIDCStateCookie over HTTPS. As with the session cookie, no
	// page on another host of the same site can set a __Host- cookie, so none
	// can plant the state of a sign-in it started itself and so sign the
	// browser in to its own account. Such a cookie needs Path=/.
	oidcStateCookie       = "kn_oidc_state"
	secureOIDCStateCookie = "__Host-kn_oidc_state"
	oidcStateTTL          = 10 * time.Minute
)

// The reasons logged for a single sign-on callback refused before the
// account check. They are fixed sentences, so the line never carries the
// state, the code, a token or the provider's own error text.
const (
	ssoReasonStateMismatch    = "the state does not match a sign-in under way"
	ssoReasonExchangeFailed   = "the code exchange with the identity provider failed"
	ssoReasonNoIDToken        = "the identity provider returned no identity token"
	ssoReasonClaimsUnreadable = "the identity token claims could not be read"
	ssoReasonNotVerified      = "the identity token failed verification"
)

// OIDCConfig configures single sign-on.
type OIDCConfig struct {
	IssuerURL    string
	ClientID     string
	ClientSecret string
	// RedirectURL must be the externally reachable
	// https://<panel>/api/v1/auth/oidc/callback.
	RedirectURL string
	// AllowedEmailDomains optionally restricts who may sign in (checked
	// against the verified email claim). Empty allows any authenticated
	// principal of the issuer.
	AllowedEmailDomains []string
}

type oidcAuthenticator struct {
	cfg      OIDCConfig
	verifier *gooidc.IDTokenVerifier
	oauth    oauth2.Config
}

// EnableOIDC wires the provider (issuer discovery happens here, so a dead
// issuer fails loudly at startup instead of at first login).
func (s *Server) EnableOIDC(ctx context.Context, cfg OIDCConfig) error {
	provider, err := gooidc.NewProvider(ctx, cfg.IssuerURL)
	if err != nil {
		return fmt.Errorf("oidc: discover issuer %s: %w", cfg.IssuerURL, err)
	}
	s.oidc = &oidcAuthenticator{
		cfg:      cfg,
		verifier: provider.Verifier(&gooidc.Config{ClientID: cfg.ClientID}),
		oauth: oauth2.Config{
			ClientID:     cfg.ClientID,
			ClientSecret: cfg.ClientSecret,
			Endpoint:     provider.Endpoint(),
			RedirectURL:  cfg.RedirectURL,
			Scopes:       []string{gooidc.ScopeOpenID, "profile", "email"},
		},
	}
	return nil
}

// authorize resolves the audited actor from verified OIDC claims and enforces
// the email trust rules. The email claim is authority only when the IdP marks it
// verified: it becomes the actor whenever present and gates AllowedEmailDomains,
// so an unverified email (from an IdP that allows self-asserted addresses) must
// be refused rather than granting an outsider a full operator session. Returns a
// non-nil error the caller surfaces as 403.
func (cfg OIDCConfig) authorize(email string, emailVerified bool, subject string) (string, error) {
	actor := email
	if actor == "" {
		actor = subject
	}
	if email != "" && !emailVerified {
		return "", fmt.Errorf("your identity provider has not verified this email address")
	}
	if len(cfg.AllowedEmailDomains) > 0 {
		if email == "" {
			return "", fmt.Errorf("an email-domain allowlist is configured but the identity provider returned no email")
		}
		domain := ""
		if at := strings.LastIndexByte(email, '@'); at > 0 {
			domain = strings.ToLower(email[at+1:])
		}
		allowed := false
		for _, want := range cfg.AllowedEmailDomains {
			if domain == strings.ToLower(want) {
				allowed = true
				break
			}
		}
		if !allowed {
			return "", fmt.Errorf("your account's email domain is not allowed here")
		}
	}
	return actor, nil
}

// oidcStateCookieFor is the name and path of the state cookie for r.
func (s *Server) oidcStateCookieFor(r *http.Request) (name, path string) {
	if s.requestIsSecure(r) {
		return secureOIDCStateCookie, "/"
	}
	return oidcStateCookie, "/api/v1/auth/oidc"
}

// handleOIDCLogin starts the authorization code flow.
func (s *Server) handleOIDCLogin(w http.ResponseWriter, r *http.Request) {
	if s.oidc == nil {
		http.Error(w, "single sign-on is not configured", http.StatusNotFound)
		return
	}
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		http.Error(w, "state unavailable", http.StatusInternalServerError)
		return
	}
	state := base64.RawURLEncoding.EncodeToString(raw)
	name, path := s.oidcStateCookieFor(r)
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: state, Path: path,
		HttpOnly: true, SameSite: http.SameSiteLaxMode,
		Secure: s.requestIsSecure(r), MaxAge: int(oidcStateTTL.Seconds()),
	})
	http.Redirect(w, r, s.oidc.oauth.AuthCodeURL(state), http.StatusFound)
}

// handleOIDCCallback finishes the flow and issues the panel session.
func (s *Server) handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	if s.oidc == nil {
		http.Error(w, "single sign-on is not configured", http.StatusNotFound)
		return
	}
	// Anyone can call the callback, so every refusal counts in the
	// per-source failure limiter, and a blocked source is answered before
	// the state check: no line and no call to the identity provider.
	if s.authLimiter.blocked(remoteSource(r)) {
		http.Error(w, TooManyFailedAuthentications, http.StatusTooManyRequests)
		return
	}
	name, path := s.oidcStateCookieFor(r)
	states := r.CookiesNamed(name)
	if len(states) != 1 || states[0].Value == "" || r.URL.Query().Get("state") != states[0].Value {
		s.refuseSingleSignOn(w, r, http.StatusBadRequest, ssoReasonStateMismatch, "state mismatch; restart sign-in")
		return
	}
	http.SetCookie(w, &http.Cookie{Name: name, Value: "", Path: path, MaxAge: -1, HttpOnly: true, Secure: name == secureOIDCStateCookie})

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	token, err := s.oidc.oauth.Exchange(ctx, r.URL.Query().Get("code"))
	if err != nil {
		s.refuseSingleSignOn(w, r, http.StatusBadGateway, ssoReasonExchangeFailed, "code exchange failed")
		return
	}
	rawID, ok := token.Extra("id_token").(string)
	if !ok {
		s.refuseSingleSignOn(w, r, http.StatusBadGateway, ssoReasonNoIDToken, "provider returned no id_token")
		return
	}
	idToken, err := s.oidc.verifier.Verify(ctx, rawID)
	if err != nil {
		s.refuseSingleSignOn(w, r, http.StatusUnauthorized, ssoReasonNotVerified, "id_token verification failed")
		return
	}
	var claims struct {
		Email         string `json:"email"`
		EmailVerified bool   `json:"email_verified"`
	}
	if err := idToken.Claims(&claims); err != nil {
		// A decode failure is not a benign empty-claims case: an IdP that emits
		// email_verified as a string (some do) would otherwise silently look like
		// an unverified email and be refused for the wrong reason. Surface it so
		// the misconfiguration is diagnosable rather than misattributed.
		s.refuseSingleSignOn(w, r, http.StatusBadGateway, ssoReasonClaimsUnreadable, "id_token claims could not be read")
		return
	}

	actor, err := s.oidc.cfg.authorize(claims.Email, claims.EmailVerified, idToken.Subject)
	if err != nil {
		// The reason is one of authorize's fixed sentences; the line keeps
		// neither the email address nor the subject the provider returned.
		s.refuseSingleSignOn(w, r, http.StatusForbidden, err.Error(), err.Error())
		return
	}
	if err := s.issueSession(w, r, session{actor: actor, method: "oidc"}); err != nil {
		writeSessionError(w, err)
		return
	}
	http.Redirect(w, r, "/", http.StatusFound)
}

// refuseSingleSignOn answers a refused callback with status and body, counts
// the refusal for the request's source and logs it with the fixed reason.
func (s *Server) refuseSingleSignOn(w http.ResponseWriter, r *http.Request, status int, reason, body string) {
	source := remoteSource(r)
	s.authLimiter.record(source)
	slog.Warn("operator single sign-on refused", "remote", source, "status", status, "reason", reason)
	http.Error(w, body, status)
}
