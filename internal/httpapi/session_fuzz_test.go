// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

// fuzzServer signs in password user alice, the static token static-token and
// the Kubernetes token kube-token-of-alice.
func fuzzServer(tb testing.TB) (*Server, http.Handler) {
	tb.Helper()
	dir := tb.TempDir()
	hash, err := bcrypt.GenerateFromPassword([]byte("s3cret-pass"), bcrypt.MinCost)
	if err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "alice"), hash, 0o600); err != nil {
		tb.Fatal(err)
	}
	s := New(&registrationBackend{})
	s.EnableOperatorAPI(&fakeOperator{}, "static-token")
	s.SetBasicUsersDir(dir)
	s.SetOperatorAuthenticator(&principalAuth{token: "kube-token-of-alice"})
	return s, s.Routes()
}

// signInRefusals are the bodies of a refused sign-in.
var signInRefusals = map[string]bool{
	"bad request":                                                       true,
	"token is required":                                                 true,
	"operator authentication failed":                                    true,
	"invalid username or password":                                      true,
	TooManyFailedAuthentications:                                        true,
	"too many authentications in flight":                                true,
	"too many sign-in attempts in flight":                               true,
	"sign-in request is too large":                                      true,
	errSignInTrailingData.Error():                                       true,
	errSignInUnknownField.Error() + ": send only username and password": true,
	errSignInUnknownField.Error() + ": send only token":                 true,
}

// decodesAlone reports whether body decodes into v as one JSON value with
// only the fields v declares and nothing but JSON white space after it.
func decodesAlone(body string, v any) bool {
	dec := json.NewDecoder(strings.NewReader(body))
	dec.DisallowUnknownFields()
	return dec.Decode(v) == nil && strings.Trim(body[dec.InputOffset():], " \t\r\n") == ""
}

// emptySessions ends every session in s, so that each fuzz input starts
// with an empty store and no bound on sessions ends one it issued.
func emptySessions(s *Server) {
	s.sessions.mu.Lock()
	defer s.sessions.mu.Unlock()
	clear(s.sessions.sessions)
	clear(s.sessions.byIdentity)
}

// checkSignIn fails t unless a session was issued exactly when it had to be:
// never without may, always with must.
func checkSignIn(t *testing.T, s *Server, before int, rec *httptest.ResponseRecorder, body string, may, must bool) {
	t.Helper()
	issued := issuedCookie(rec) != nil
	switch {
	case issued && !may:
		t.Fatalf("body %q issued a session", body)
	case must && !issued:
		t.Fatalf("body %q: %d %q, want a session", body, rec.Code, rec.Body.String())
	case issued != (len(s.sessions.sessions) == before+1):
		t.Fatalf("body %q: issued %v, store %d after %d", body, issued, len(s.sessions.sessions), before)
	case !issued && !signInRefusals[strings.TrimSpace(rec.Body.String())]:
		t.Fatalf("body %q: refused with %d %q", body, rec.Code, rec.Body.String())
	}
}

// Whatever the body, the token sign-in issues a session only for a body that
// names the static token or the Kubernetes token, and refuses anything else
// with one of its own messages.
func FuzzTokenSignInBody(f *testing.F) {
	for _, seed := range []string{
		staticSignIn, kubeSignIn, `{"token":" static-token\n"}`, `{"Token":"static-token"}`,
		`{"token":"static-token","token":"wrong"}`, `{"token":"wrong","token":"static-token"}`,
		`{"token":"static-token"} trailing`, "{\"token\":\"static-token\"}\n", `{"token":"static-token"}{}`, `{"token":"static-token\u0000"}`, `{"token":"static-token"}`,
		`{"token":["static-token"]}`, `{"token":null}`, `{"token":1}`, `{}`, `[]`, `null`, "", "\xff",
		`{"token":"` + strings.Repeat("a", maxTokenLoginBytes) + `"}`, strings.Repeat("[", 10000),
	} {
		f.Add(seed)
	}
	s, handler := fuzzServer(f)
	f.Fuzz(func(t *testing.T, body string) {
		emptySessions(s)
		before := len(s.sessions.sessions)
		rec := serve(handler, foreignRequest("/api/v1/session/token", body, panelOrigin, nil))
		var sent struct {
			Token string `json:"token"`
		}
		decoded := decodesAlone(body, &sent)
		token := strings.TrimSpace(sent.Token)
		valid := decoded && (token == "static-token" || token == "kube-token-of-alice")
		checkSignIn(t, s, before, rec, body, valid, valid && len(body) <= maxTokenLoginBytes)
	})
}

// Whatever the body, the password sign-in issues a session only for alice's
// password, and refuses anything else with one of its own messages. The
// users directory follows its file system's rules for names, so a name that
// differs from alice only in case may sign in where names are not
// case-sensitive.
func FuzzPasswordSignInBody(f *testing.F) {
	for _, seed := range []string{
		passwordSignIn, `{"username":" alice ","password":"s3cret-pass"}`, `{"username":"alice","password":"s3cret-pass "}`,
		`{"username":"ALICE","password":"s3cret-pass"}`, `{"username":"../alice","password":"s3cret-pass"}`,
		`{"username":"./alice","password":"s3cret-pass"}`, `{"username":"alice\u0000","password":"s3cret-pass"}`,
		`{"username":"alice","password":"s3cret-pass\u0000"}`, `{"username":"alice","username":"bob","password":"s3cret-pass"}`,
		`{"username":"alice","password":"` + strings.Repeat("p", 73) + `"}`, `{"username":"","password":""}`,
		`{"username":".","password":"s3cret-pass"}`, `{"username":"alice"}`, passwordSignIn + " x", passwordSignIn + "\r\n", `{}`, "", "\xff",
		`{"username":"alice","password":"` + strings.Repeat("a", maxLoginBytes) + `"}`,
	} {
		f.Add(seed)
	}
	s, handler := fuzzServer(f)
	f.Fuzz(func(t *testing.T, body string) {
		emptySessions(s)
		before := len(s.sessions.sessions)
		rec := serve(handler, foreignRequest("/api/v1/login", body, panelOrigin, nil))
		var sent struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}
		decoded := decodesAlone(body, &sent)
		user := strings.TrimSpace(sent.Username)
		right := decoded && sent.Password == "s3cret-pass"
		checkSignIn(t, s, before, rec, body, right && strings.EqualFold(user, "alice"), right && user == "alice" && len(body) <= maxLoginBytes)
	})
}

// Whatever the Cookie header, a request is signed in only when it presents
// the issued session ID as its one session cookie under the name that counts
// for it, and no header adds a session. "{id}" in the input stands for the
// issued ID.
func FuzzSessionCookieHeader(f *testing.F) {
	for _, seed := range []string{
		"kn_session={id}", "kn_session={id}; kn_session={id}", "kn_session=x; kn_session={id}", "kn_session={id}; kn_session=x",
		`kn_session="{id}"`, "kn_session= {id}", "KN_SESSION={id}", "kn_session={id}x", "kn_session={id}; other=1",
		"other=1;kn_session={id}", "kn_session=", "", ";;", "kn_session={id};kn_session=", "kn_session=\x00{id}",
		"kn_session={id}\t", "kn_session=%7Bid%7D", "kn_session={id},kn_session=x",
		"__Host-kn_session={id}", "__Host-kn_session={id}; kn_session={id}", "kn_session=x; __Host-kn_session={id}",
		"__Host-kn_session={id}; __Host-kn_session=x", "__host-kn_session={id}", "__Host-kn_session={id}; __Host-kn_session={id}",
	} {
		f.Add(seed)
	}
	s, handler := fuzzServer(f)
	rec := serve(handler, foreignRequest("/api/v1/session/token", staticSignIn, panelOrigin, nil))
	issued := issuedCookie(rec)
	if issued == nil {
		f.Fatalf("sign-in = %d", rec.Code)
	}
	f.Fuzz(func(t *testing.T, input string) {
		header := strings.ReplaceAll(input, "{id}", issued.Value)
		// Over plain HTTP only kn_session counts, over HTTPS only
		// __Host-kn_session.
		for _, over := range []struct{ url, name string }{
			{"/api/v1/session", sessionCookie},
			{"https://example.com/api/v1/session", secureSessionCookie},
		} {
			req := httptest.NewRequest(http.MethodGet, over.url, nil)
			req.Header.Set("Cookie", header)
			rec := serve(handler, req)
			signedIn := strings.Contains(rec.Body.String(), `"authenticated":true`)
			var presented []string
			for _, c := range (&http.Request{Header: http.Header{"Cookie": {header}}}).Cookies() {
				if c.Name == over.name {
					presented = append(presented, c.Value)
				}
			}
			if want := len(presented) == 1 && presented[0] == issued.Value; signedIn != want {
				t.Fatalf("Cookie %q to %s: signed in %v, want %v", input, over.url, signedIn, want)
			}
		}
		if len(s.sessions.sessions) != 1 {
			t.Fatalf("Cookie %q: %d sessions", input, len(s.sessions.sessions))
		}
	})
}
