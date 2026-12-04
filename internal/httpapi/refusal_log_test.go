// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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

// A refused single sign-on callback is logged with the source address and
// the status, and without the email address or subject the provider sent.
func TestRefusedSingleSignOnIsLoggedWithTheSource(t *testing.T) {
	for _, tc := range []struct {
		name, audience string
		domains        []string
		status         int
	}{
		{name: "token for another client", audience: "another-client", status: http.StatusUnauthorized},
		{name: "email domain not allowed", audience: "panel", domains: []string{"example.org"}, status: http.StatusForbidden},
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
			want := fmt.Sprintf(`msg="operator single sign-on refused" remote=127.0.0.1 status=%d`, tc.status)
			if !strings.Contains(out, want) || strings.Count(out, "\n") != 1 {
				t.Errorf("want one %q line, got\n%s", want, out)
			}
			if strings.Contains(out, "alice") || strings.Contains(out, "example.com") || strings.Contains(out, "user-1") {
				t.Errorf("the line names the user\n%s", out)
			}
		})
	}
}
