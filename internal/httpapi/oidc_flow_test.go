// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/web"
)

// fakeIdentityProvider is an OIDC provider that signs in everyone as email
// at once: its authorization endpoint sends the browser straight back to
// the client's redirect URI with a code.
func fakeIdentityProvider(t *testing.T, clientID, email string) *httptest.Server {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	b64 := base64.RawURLEncoding.EncodeToString
	var issuer string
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
	mux.HandleFunc("GET /authorize", func(w http.ResponseWriter, r *http.Request) {
		back, err := url.Parse(r.URL.Query().Get("redirect_uri"))
		if err != nil {
			http.Error(w, "bad redirect_uri", http.StatusBadRequest)
			return
		}
		back.RawQuery = url.Values{"code": {"the-code"}, "state": {r.URL.Query().Get("state")}}.Encode()
		http.Redirect(w, r, back.String(), http.StatusFound)
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("code") != "the-code" {
			http.Error(w, "bad code", http.StatusBadRequest)
			return
		}
		header, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": "k1", "typ": "JWT"})
		claims, _ := json.Marshal(map[string]any{
			"iss": issuer, "sub": "user-1", "aud": clientID, "email": email, "email_verified": true,
			"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
		})
		signed := b64(header) + "." + b64(claims)
		digest := sha256.Sum256([]byte(signed))
		signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]any{"access_token": "a", "token_type": "Bearer", "expires_in": 3600, "id_token": signed + "." + b64(signature)})
	})
	idp := httptest.NewServer(mux)
	issuer = idp.URL
	t.Cleanup(idp.Close)
	return idp
}

// After single sign-on the browser returns from the provider in a
// navigation another site started, so it sends no SameSite=Strict cookie
// with the callback's redirect to the panel. The panel page needs none: it
// is served without a session and then reads the session with a request of
// its own, which carries the cookie.
func TestOIDCSignInEndsInAStrictSessionThePageSees(t *testing.T) {
	dist, err := web.Dist()
	if err != nil {
		t.Fatal(err)
	}
	s := New(&registrationBackend{})
	s.EnableOperatorAPI(&fakeOperator{}, "static-token")
	s.SetUI(http.FS(dist))
	panel := httptest.NewServer(s.Routes())
	defer panel.Close()
	idp := fakeIdentityProvider(t, "panel", "alice@example.com")
	if err := s.EnableOIDC(context.Background(), OIDCConfig{
		IssuerURL: idp.URL, ClientID: "panel", ClientSecret: "secret", RedirectURL: panel.URL + "/api/v1/auth/oidc/callback",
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
	cookie := func(resp *http.Response, name string) *http.Cookie {
		for _, c := range resp.Cookies() {
			if c.Name == name && c.Value != "" {
				return c
			}
		}
		t.Fatalf("%s: no %s cookie", resp.Request.URL.Path, name)
		return nil
	}

	login := step(panel.URL + "/api/v1/auth/oidc/login")
	state := cookie(login, oidcStateCookie)
	// The state cookie must reach the callback, a top-level navigation from
	// the provider's site: Lax lets it.
	if state.SameSite != http.SameSiteLaxMode {
		t.Fatalf("state cookie = %+v", state)
	}
	callback := step(step(login.Header.Get("Location")).Header.Get("Location"), state)
	if callback.StatusCode != http.StatusFound || callback.Header.Get("Location") != "/" {
		t.Fatalf("callback = %d to %q", callback.StatusCode, callback.Header.Get("Location"))
	}
	session := cookie(callback, sessionCookie)
	if session.SameSite != http.SameSiteStrictMode || !session.HttpOnly {
		t.Fatalf("session cookie = %+v", session)
	}
	// The redirect to the panel arrives without the session cookie.
	if page := step(panel.URL + "/"); page.StatusCode != http.StatusOK || !strings.HasPrefix(page.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("panel without a cookie = %d %s", page.StatusCode, page.Header.Get("Content-Type"))
	}
	req, _ := http.NewRequest(http.MethodGet, panel.URL+"/api/v1/session", nil)
	req.AddCookie(session)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var who struct {
		Authenticated bool
		Actor, Method string
	}
	if err := json.NewDecoder(resp.Body).Decode(&who); err != nil || !who.Authenticated || who.Actor != "alice@example.com" || who.Method != "oidc" {
		t.Fatalf("session = %+v (%v)", who, err)
	}
}
