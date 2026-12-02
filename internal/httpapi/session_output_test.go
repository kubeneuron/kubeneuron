// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/web"
)

// Every response of the public listener carries the policy headers: every
// route with and without a session, error answers, a wrong method, unknown
// paths and redirects. Every path under the panel's routes carries the
// panel's policy, the others the policy that allows nothing.
func TestEveryPublicResponseCarriesThePolicy(t *testing.T) {
	dist, err := web.Dist()
	if err != nil {
		t.Fatal(err)
	}
	s, _, _ := basicAuthServer(t)
	s.SetUI(http.FS(dist))
	s.SetMetricsHandler(http.NotFoundHandler())
	s.SetBackupStore(t.Context(), nopBackupStore{}, t.TempDir())
	handler := s.Routes()
	cookie := signIn(t, handler, "/api/v1/login", passwordSignIn, nil)
	checked := map[int]bool{}
	check := func(name string, panel bool, req *http.Request) {
		t.Helper()
		rec := serve(handler, req)
		checked[rec.Code] = true
		h := rec.Header()
		want := apiContentSecurityPolicy
		if panel {
			want = s.panelPolicy
			if h.Get("X-Frame-Options") != "DENY" || h.Get("Cross-Origin-Opener-Policy") != "same-origin" {
				t.Errorf("%s (%d): panel headers %v", name, rec.Code, h)
			}
		}
		if h.Get("Content-Security-Policy") != want || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Referrer-Policy") != "no-referrer" {
			t.Errorf("%s (%d): Content-Security-Policy %q, nosniff %q, Referrer-Policy %q; want %q", name, rec.Code,
				h.Get("Content-Security-Policy"), h.Get("X-Content-Type-Options"), h.Get("Referrer-Policy"), want)
		}
	}

	routes := &routeRecorder{}
	s.registerPublicRoutes(routes)
	for i, route := range routes.routes {
		method, path, _ := strings.Cut(route.pattern, " ")
		path = concretePath(strings.TrimSuffix(path, "{$}"))
		panel := path == "/" || path == "/ui/"
		bare := httptest.NewRequest(method, path, strings.NewReader(`{}`))
		bare.RemoteAddr = fmt.Sprintf("10.5.%d.1:40000", i)
		check(route.pattern+" without credentials", panel, bare)
		presented := cookie
		if route.pattern == "POST /api/v1/logout" {
			presented = signIn(t, handler, "/api/v1/login", passwordSignIn, nil)
		}
		check(route.pattern+" with a session", panel, withCookie(method, path, presented))
		check(route.pattern+" from another origin", panel, foreignRequest(path, `{}`, foreignRequests[0].headers, cookie))
	}
	for _, tc := range []struct {
		method, path string
		panel        bool
	}{
		{http.MethodGet, "/ui/index.html", true},
		{http.MethodGet, "/ui/no-such-file.js", true},
		{http.MethodGet, "/ui/../api/v1/session", true},
		{http.MethodHead, "/", true},
		{http.MethodGet, "/ui", false},
		{http.MethodGet, "//ui/", false},
		{http.MethodGet, "/UI/", false},
		{http.MethodGet, "/index.html", false},
		{http.MethodGet, "/no-such-route", false},
		{http.MethodPut, "/api/v1/incidents", false},
		{http.MethodOptions, "/api/v1/session/token", false},
	} {
		check(tc.method+" "+tc.path, tc.panel, httptest.NewRequest(tc.method, tc.path, nil))
	}
	check("text/plain mutation", false, foreignRequest("/api/v1/incidents/inc-1/approve", `{}`, map[string]string{"Content-Type": "text/plain", "Origin": "http://example.com"}, cookie))
	for range authFailureLimit {
		serve(handler, operatorRequest(http.MethodGet, "/api/v1/incidents", "wrong", ""))
	}
	check("throttled", false, operatorRequest(http.MethodGet, "/api/v1/incidents", "wrong", ""))
	s.SetReadyCheck(func() bool { return false })
	check("standby", false, withCookie(http.MethodGet, "/api/v1/incidents", cookie))
	for _, code := range []int{200, 204, 301, 400, 401, 403, 404, 405, 415, 429, 503} {
		if !checked[code] {
			t.Errorf("no response with status %d was checked", code)
		}
	}
}

// mapAuth stands in for the Kubernetes authenticator: allowed tokens belong
// to users that may do everything, denied ones to users that may do nothing,
// and other tokens are unknown.
type mapAuth struct{ allowed, denied map[string]string }

func (a mapAuth) AuthenticateOperator(r *http.Request, verb string) (OperatorIdentity, error) {
	principal, err := a.ReviewOperatorToken(r.Context(), strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if err != nil {
		return OperatorIdentity{}, err
	}
	return a.AuthorizeOperator(r.Context(), principal, verb)
}

func (a mapAuth) ReviewOperatorToken(_ context.Context, token string) (OperatorPrincipal, error) {
	if user, ok := a.allowed[token]; ok {
		return OperatorPrincipal{User: user}, nil
	}
	if user, ok := a.denied[token]; ok {
		return OperatorPrincipal{User: user}, nil
	}
	return OperatorPrincipal{}, &statusError{status: http.StatusUnauthorized}
}

func (a mapAuth) AuthorizeOperator(_ context.Context, principal OperatorPrincipal, _ string) (OperatorIdentity, error) {
	for _, user := range a.allowed {
		if user == principal.User {
			return OperatorIdentity{Actor: user, Method: "kubernetes"}, nil
		}
	}
	return OperatorIdentity{}, &statusError{status: http.StatusForbidden}
}

// No log line, response body or response header, other than the Set-Cookie
// that issues a session, carries a token, a password, a session ID or a
// digest of one, whatever the outcome of a sign-in or of a request made with
// a session or a token.
func TestSignInLogsAndErrorsCarryNoSecrets(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	static, kube, denied, password := rand.Text(), rand.Text(), rand.Text(), rand.Text()
	wrong := []string{rand.Text(), rand.Text()}
	secrets := append([]string{static, kube, denied, password}, wrong...)
	dir := t.TempDir()
	writeUser(t, dir, "alice", password)
	current := static
	s := New(&registrationBackend{})
	s.EnableOperatorAPI(&fakeOperator{}, static)
	s.SetOperatorTokenProvider(func() string { return current })
	s.SetBasicUsersDir(dir)
	s.SetOperatorAuthenticator(mapAuth{allowed: map[string]string{kube: "alice@example"}, denied: map[string]string{denied: "bob@example"}})
	handler := s.Routes()

	var answers []string
	var sessions []*http.Cookie
	send := func(req *http.Request, source int) {
		req.RemoteAddr = fmt.Sprintf("10.6.0.%d:40000", source)
		rec := serve(handler, req)
		answers = append(answers, rec.Body.String())
		issued := issuedCookie(rec)
		for name, values := range rec.Header() {
			if name == "Set-Cookie" && issued != nil {
				continue
			}
			answers = append(answers, name+": "+strings.Join(values, ", "))
		}
		if issued != nil {
			sessions = append(sessions, issued)
			secrets = append(secrets, issued.Value)
		}
	}
	tokenBody := func(token string) string { return fmt.Sprintf(`{"token":%q}`, token) }
	passwordBody := func(password string) string { return fmt.Sprintf(`{"username":"alice","password":%q}`, password) }
	bearer := func(method, path, token string) *http.Request {
		req := operatorRequest(method, path, token, `{"actor":"cli"}`)
		req.Header.Set("Content-Type", "application/json")
		return req
	}

	for i := range authFailureLimit + 2 {
		send(foreignRequest("/api/v1/session/token", tokenBody(wrong[i%2]), panelOrigin, nil), 1)
	}
	for _, token := range []string{denied, kube, static} {
		send(foreignRequest("/api/v1/session/token", tokenBody(token), panelOrigin, nil), 2)
	}
	send(foreignRequest("/api/v1/session/token", tokenBody(static), foreignRequests[0].headers, nil), 3)
	send(foreignRequest("/api/v1/session/token", tokenBody(static), map[string]string{"Content-Type": "text/plain", "Sec-Fetch-Site": "same-origin"}, nil), 3)
	send(foreignRequest("/api/v1/session/token", `{"token":"`+static+`"`, panelOrigin, nil), 3)
	send(foreignRequest("/api/v1/session/token", tokenBody(wrong[0]+strings.Repeat(" ", maxTokenLoginBytes)), panelOrigin, nil), 3)
	send(foreignRequest("/api/v1/login", passwordBody(wrong[1]), panelOrigin, nil), 4)
	send(foreignRequest("/api/v1/login", `{"username":"alice","password":"`+password+`"`, panelOrigin, nil), 4)
	send(foreignRequest("/api/v1/login", passwordBody(password), panelOrigin, nil), 4)

	for _, cookie := range sessions {
		send(withCookie(http.MethodGet, "/api/v1/incidents", cookie), 5)
		send(withCookie(http.MethodPost, "/api/v1/incidents/inc-1/approve", cookie), 5)
		send(foreignRequest("/api/v1/incidents/inc-1/approve", `{}`, foreignRequests[0].headers, cookie), 5)
	}
	for _, token := range []string{wrong[1], denied, kube, static} {
		send(bearer(http.MethodGet, "/api/v1/incidents", token), 6)
		send(bearer(http.MethodPost, "/api/v1/incidents/inc-1/approve", token), 6)
	}
	send(httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/callback?code="+wrong[0]+"&state="+wrong[1], nil), 7)
	unknown := &http.Cookie{Name: sessionCookie, Value: wrong[0]}
	send(withCookie(http.MethodGet, "/api/v1/incidents", unknown), 8)
	current = rand.Text()
	secrets = append(secrets, current)
	for _, cookie := range sessions {
		send(withCookie(http.MethodGet, "/api/v1/incidents", cookie), 9)
		send(foreignRequest("/api/v1/logout", "", panelOrigin, cookie), 9)
		send(withCookie(http.MethodGet, "/api/v1/session", cookie), 9)
	}

	if len(sessions) != 3 || !strings.Contains(logs.String(), "operator token sign-in failed") || !strings.Contains(logs.String(), "operator authentication failed") {
		t.Fatalf("%d sessions; logs:\n%s", len(sessions), logs.String())
	}
	var forms []string
	for _, secret := range secrets {
		sum := sha256.Sum256([]byte(secret))
		forms = append(forms, secret, hex.EncodeToString(sum[:]), base64.StdEncoding.EncodeToString(sum[:]),
			base64.RawURLEncoding.EncodeToString(sum[:]), s.negativeAuth.hash("Bearer "+secret))
	}
	for _, form := range forms {
		if strings.Contains(logs.String(), form) {
			t.Errorf("a log line carries a secret or its digest:\n%s", logs.String())
		}
		for _, answer := range answers {
			if strings.Contains(answer, form) {
				t.Errorf("an answer carries a secret or its digest: %.200s", answer)
			}
		}
	}
}
