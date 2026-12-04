// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"
)

// A failed bearer authentication is logged with the source address. A
// request the limiter refuses, one refused because too many authentications
// are in flight, and a failed password sign-in are counted and write no line.
func TestOnlyAFailedBearerAuthenticationIsLogged(t *testing.T) {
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
	for i := range authFailureLimit - 1 {
		expect(fmt.Sprintf("wrong password %d", i+1), login(), http.StatusUnauthorized, "")
	}
	expect("wrong password from a blocked source", login(), http.StatusTooManyRequests, "")
	for range cap(p.loginSlots) {
		p.loginSlots <- struct{}{}
	}
	expect("password sign-in past the in-flight limit", login(), http.StatusServiceUnavailable, "")
	for range cap(p.loginSlots) {
		<-p.loginSlots
	}
}
