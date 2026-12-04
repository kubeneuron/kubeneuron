// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A failed bearer authentication and a failed password sign-in are logged
// with the source address, the sign-in without the user name. A repeated
// bearer token the limiter refuses and a request refused because too many
// authentications are in flight are counted and write no line.
func TestFailedAuthenticationIsLoggedWithTheSource(t *testing.T) {
	var logged bytes.Buffer
	saved := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(saved) })

	bearer := func(handler http.Handler, source, token string) int {
		req := operatorRequest(http.MethodGet, "/api/v1/incidents", token, "")
		req.RemoteAddr = source + ":40000"
		return serve(handler, req).Code
	}
	// expect fails unless the request answers code and logs exactly line,
	// or nothing when line is empty.
	expect := func(name string, code, want int, line string) {
		t.Helper()
		out := logged.String()
		logged.Reset()
		if code != want {
			t.Fatalf("%s: status %d, want %d", name, code, want)
		}
		if line == "" {
			if out != "" {
				t.Errorf("%s: logged\n%s", name, out)
			}
			return
		}
		if !strings.Contains(out, line) || strings.Count(out, "\n") != 1 {
			t.Errorf("%s: want one %q line, got\n%s", name, line, out)
		}
		if strings.Contains(out, "alice") || strings.Contains(out, "not-the-password") {
			t.Errorf("%s: the line names the user or the password\n%s", name, out)
		}
	}

	static := operatorServer(&fakeOperator{}, "secret")
	for i := range authFailureLimit {
		expect(fmt.Sprintf("wrong bearer token %d", i+1), bearer(static, "198.51.100.7", "wrong"),
			http.StatusUnauthorized, `msg="operator authentication failed" remote=198.51.100.7`)
	}
	expect("bearer token from a blocked source", bearer(static, "198.51.100.7", "wrong"), http.StatusTooManyRequests, "")

	s, reviewed := countingServer(&countingAuth{})
	for range cap(s.operatorAuthSlots) {
		s.operatorAuthSlots <- struct{}{}
	}
	expect("bearer token past the in-flight limit", bearer(reviewed, "198.51.100.8", "kube-token-of-alice"), http.StatusServiceUnavailable, "")
	for range cap(s.operatorAuthSlots) {
		<-s.operatorAuthSlots
	}

	p, passwords, _ := basicAuthServer(t)
	logged.Reset()
	wrongPassword := `{"username":"alice","password":"not-the-password"}`
	login := func() int {
		req := foreignRequest("/api/v1/login", wrongPassword, panelOrigin, nil)
		req.RemoteAddr = "198.51.100.9:40000"
		return serve(passwords, req).Code
	}
	const refusedPassword = `msg="operator password sign-in failed" remote=198.51.100.9 status=401`
	for i := range authFailureLimit - 1 {
		expect(fmt.Sprintf("wrong password %d", i+1), login(), http.StatusUnauthorized, refusedPassword)
	}
	// The password is still checked from a blocked source, so its failure
	// is logged before the limiter answers.
	expect("wrong password from a blocked source", login(), http.StatusTooManyRequests, refusedPassword)
	for range cap(p.loginSlots) {
		p.loginSlots <- struct{}{}
	}
	expect("password sign-in past the in-flight limit", login(), http.StatusServiceUnavailable, "")
	for range cap(p.loginSlots) {
		<-p.loginSlots
	}
}

// A refused single sign-on callback is logged with the source address, the
// status and the reason, and without the email address or subject the
// provider sent.
func TestRefusedSingleSignOnIsLoggedWithTheSource(t *testing.T) {
	for _, tc := range []struct {
		name, audience string
		domains        []string
		status         int
		reason         string
	}{
		{name: "token for another client", audience: "another-client", status: http.StatusUnauthorized, reason: ssoReasonNotVerified},
		{name: "email domain not allowed", audience: "panel", domains: []string{"example.org"}, status: http.StatusForbidden, reason: "your account's email domain is not allowed here"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logged bytes.Buffer
			saved := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
			t.Cleanup(func() { slog.SetDefault(saved) })

			s := New(&registrationBackend{})
			s.EnableOperatorAPI(&fakeOperator{}, "static-token")
			panel := httptest.NewServer(s.Routes())
			defer panel.Close()
			idp := fakeIdentityProvider(t, tc.audience, "alice@example.com")
			if err := s.EnableOIDC(context.Background(), OIDCConfig{
				IssuerURL: idp.URL, ClientID: "panel", ClientSecret: "secret",
				RedirectURL: panel.URL + "/api/v1/auth/oidc/callback", AllowedEmailDomains: tc.domains,
			}); err != nil {
				t.Fatal(err)
			}
			client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			step := func(target string, cookies ...*http.Cookie) *http.Response {
				t.Helper()
				req, _ := http.NewRequest(http.MethodGet, target, nil)
				for _, c := range cookies {
					req.AddCookie(c)
				}
				resp, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				_ = resp.Body.Close()
				return resp
			}
			login := step(panel.URL + "/api/v1/auth/oidc/login")
			var state *http.Cookie
			for _, c := range login.Cookies() {
				if c.Name == oidcStateCookie {
					state = c
				}
			}
			if state == nil {
				t.Fatal("no state cookie")
			}
			logged.Reset()
			callback := step(step(login.Header.Get("Location")).Header.Get("Location"), state)
			if callback.StatusCode != tc.status {
				t.Fatalf("callback = %d, want %d", callback.StatusCode, tc.status)
			}
			out := logged.String()
			want := fmt.Sprintf(`msg="operator single sign-on refused" remote=127.0.0.1 status=%d reason=%q`, tc.status, tc.reason)
			if !strings.Contains(out, want) || strings.Count(out, "\n") != 1 {
				t.Errorf("want one %q line, got\n%s", want, out)
			}
			if strings.Contains(out, "alice") || strings.Contains(out, "example.com") || strings.Contains(out, "user-1") {
				t.Errorf("the line names the user\n%s", out)
			}
			if got := limiterFailures(s, "127.0.0.1"); got != 1 {
				t.Errorf("the limiter counted %d failures for the source, want 1", got)
			}
		})
	}
}

// A single sign-on callback that stops before the identity token is
// verified is logged with the source address, the status and a fixed
// reason, and without the state, the code, the token or the provider's
// error text.
func TestEarlySingleSignOnStopIsLoggedWithAFixedReason(t *testing.T) {
	const marker = "MARKER-7f3a"
	tokenAnswers := map[string]func(sign func(map[string]any) string) (int, map[string]any){
		"exchange": func(func(map[string]any) string) (int, map[string]any) {
			return http.StatusBadRequest, map[string]any{"error": "invalid_grant", "error_description": "provider says " + marker}
		},
		"no id token": func(func(map[string]any) string) (int, map[string]any) {
			return http.StatusOK, map[string]any{"access_token": "access-" + marker, "token_type": "Bearer", "expires_in": 3600}
		},
		"claims": func(sign func(map[string]any) string) (int, map[string]any) {
			return http.StatusOK, map[string]any{"access_token": "access-" + marker, "token_type": "Bearer", "expires_in": 3600,
				"id_token": sign(map[string]any{"email": "alice-" + marker + "@example.com", "email_verified": "yes-" + marker})}
		},
	}
	for _, tc := range []struct {
		name, idp, cookie, query string
		status                   int
		reason                   string
	}{
		{name: "no state cookie", idp: "exchange", query: marker, status: http.StatusBadRequest, reason: ssoReasonStateMismatch},
		{name: "state does not match", idp: "exchange", cookie: "cookie-" + marker, query: "query-" + marker, status: http.StatusBadRequest, reason: ssoReasonStateMismatch},
		{name: "code exchange failed", idp: "exchange", cookie: "state-" + marker, query: "state-" + marker, status: http.StatusBadGateway, reason: ssoReasonExchangeFailed},
		{name: "no identity token", idp: "no id token", cookie: "state-" + marker, query: "state-" + marker, status: http.StatusBadGateway, reason: ssoReasonNoIDToken},
		{name: "claims unreadable", idp: "claims", cookie: "state-" + marker, query: "state-" + marker, status: http.StatusBadGateway, reason: ssoReasonClaimsUnreadable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logged bytes.Buffer
			saved := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
			t.Cleanup(func() { slog.SetDefault(saved) })

			s := New(&registrationBackend{})
			s.EnableOperatorAPI(&fakeOperator{}, "static-token")
			panel := httptest.NewServer(s.Routes())
			defer panel.Close()
			idp := scriptedIdentityProvider(t, "panel", tokenAnswers[tc.idp])
			if err := s.EnableOIDC(context.Background(), OIDCConfig{
				IssuerURL: idp.URL, ClientID: "panel", ClientSecret: "secret",
				RedirectURL: panel.URL + "/api/v1/auth/oidc/callback",
			}); err != nil {
				t.Fatal(err)
			}
			logged.Reset()
			query := url.Values{"state": {tc.query}, "code": {"code-" + marker}}
			req, _ := http.NewRequest(http.MethodGet, panel.URL+"/api/v1/auth/oidc/callback?"+query.Encode(), nil)
			if tc.cookie != "" {
				req.AddCookie(&http.Cookie{Name: oidcStateCookie, Value: tc.cookie})
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != tc.status {
				t.Fatalf("callback = %d, want %d", resp.StatusCode, tc.status)
			}
			out := logged.String()
			want := fmt.Sprintf(`msg="operator single sign-on refused" remote=127.0.0.1 status=%d reason=%q`, tc.status, tc.reason)
			if !strings.Contains(out, want) || strings.Count(out, "\n") != 1 {
				t.Errorf("want one %q line, got\n%s", want, out)
			}
			// A signed token begins with the encoded header `{"`, so "eyJ".
			if strings.Contains(out, marker) || strings.Contains(out, "invalid_grant") || strings.Contains(out, "alice") || strings.Contains(out, "eyJ") {
				t.Errorf("the line carries a value from the request or the provider\n%s", out)
			}
			if got := limiterFailures(s, "127.0.0.1"); got != 1 {
				t.Errorf("the limiter counted %d failures for the source, want 1", got)
			}
		})
	}
}

// Single sign-on callback refusals count in the per-source failure limiter.
// Once a source is blocked its callback is answered with 429 before the
// state check: no line and no call to the identity provider's token
// endpoint. Other sources keep signing in, and a source below the limit
// still signs in after its refusals.
func TestSingleSignOnRefusalsAreLimitedPerSource(t *testing.T) {
	var logged bytes.Buffer
	saved := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(saved) })

	var tokenCalls atomic.Int32
	idp := scriptedIdentityProvider(t, "panel", func(sign func(map[string]any) string) (int, map[string]any) {
		tokenCalls.Add(1)
		return http.StatusOK, map[string]any{"access_token": "a", "token_type": "Bearer", "expires_in": 3600,
			"id_token": sign(map[string]any{"email": "alice@example.com", "email_verified": true})}
	})
	s := New(&registrationBackend{})
	s.EnableOperatorAPI(&fakeOperator{}, "static-token")
	if err := s.EnableOIDC(context.Background(), OIDCConfig{
		IssuerURL: idp.URL, ClientID: "panel", ClientSecret: "secret",
		RedirectURL: "http://panel.example/api/v1/auth/oidc/callback",
	}); err != nil {
		t.Fatal(err)
	}
	routes := s.Routes()
	callback := func(source string, signIn bool) int {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/callback?state=s1&code=c1", nil)
		req.RemoteAddr = source + ":40000"
		if signIn {
			req.AddCookie(&http.Cookie{Name: oidcStateCookie, Value: "s1"})
		}
		return serve(routes, req).Code
	}
	// expect fails unless the callback answers want and logs lines lines.
	expect := func(name string, code, want, lines int) {
		t.Helper()
		out := logged.String()
		logged.Reset()
		if code != want {
			t.Fatalf("%s: status %d, want %d", name, code, want)
		}
		if got := strings.Count(out, "\n"); got != lines {
			t.Errorf("%s: %d lines, want %d\n%s", name, got, lines, out)
		}
	}

	for i := range authFailureLimit {
		expect(fmt.Sprintf("refusal %d", i+1), callback("198.51.100.20", false), http.StatusBadRequest, 1)
	}
	calls := tokenCalls.Load()
	expect("refusal from a blocked source", callback("198.51.100.20", false), http.StatusTooManyRequests, 0)
	expect("sign-in from a blocked source", callback("198.51.100.20", true), http.StatusTooManyRequests, 0)
	if got := tokenCalls.Load(); got != calls {
		t.Errorf("a blocked source made %d token calls", got-calls)
	}
	expect("sign-in from another source", callback("198.51.100.21", true), http.StatusFound, 0)

	for i := range authFailureLimit - 1 {
		expect(fmt.Sprintf("refusal %d below the limit", i+1), callback("198.51.100.22", false), http.StatusBadRequest, 1)
	}
	expect("sign-in below the limit", callback("198.51.100.22", true), http.StatusFound, 0)
	if got := limiterFailures(s, "198.51.100.22"); got != authFailureLimit-1 {
		t.Errorf("a sign-in changed the failure count to %d, want %d", got, authFailureLimit-1)
	}
}

// limiterFailures is the failure count of source in the current window.
func limiterFailures(s *Server, source string) int {
	s.authLimiter.mu.Lock()
	defer s.authLimiter.mu.Unlock()
	if w, ok := s.authLimiter.windows[source]; ok {
		return w.failures
	}
	return 0
}

// scriptedIdentityProvider is an OIDC provider whose token endpoint answers
// with whatever answer returns; sign makes a validly signed identity token
// for clientID from the given claims.
func scriptedIdentityProvider(t *testing.T, clientID string, answer func(sign func(map[string]any) string) (int, map[string]any)) *httptest.Server {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	b64 := base64.RawURLEncoding.EncodeToString
	var issuer string
	sign := func(extra map[string]any) string {
		header, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": "k1", "typ": "JWT"})
		claims := map[string]any{"iss": issuer, "sub": "user-1", "aud": clientID, "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix()}
		for k, v := range extra {
			claims[k] = v
		}
		body, _ := json.Marshal(claims)
		signed := b64(header) + "." + b64(body)
		digest := sha256.Sum256([]byte(signed))
		signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
		if err != nil {
			t.Error(err)
		}
		return signed + "." + b64(signature)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{
			"issuer": issuer, "authorization_endpoint": issuer + "/authorize", "token_endpoint": issuer + "/token",
			"jwks_uri": issuer + "/jwks", "id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("GET /jwks", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "alg": "RS256", "use": "sig", "kid": "k1",
			"n": b64(key.N.Bytes()), "e": b64(big.NewInt(int64(key.E)).Bytes()),
		}}})
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, _ *http.Request) {
		status, body := answer(sign)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	})
	idp := httptest.NewServer(mux)
	issuer = idp.URL
	t.Cleanup(idp.Close)
	return idp
}
