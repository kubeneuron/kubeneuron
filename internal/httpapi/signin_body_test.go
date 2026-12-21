// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
)

// A sign-in body is one JSON object with only the route's fields and at most
// white space after it. Another field, or anything else after the object, is
// refused with a fixed sentence that does not echo the field and adds no
// session; a body past the route's limit is refused with 413.
func TestSignInRefusesDataAfterTheJSONBody(t *testing.T) {
	s, handler, _ := basicAuthServer(t)
	s.SetOperatorAuthenticator(&principalAuth{token: "kube-token-of-alice"})
	const trailing = "sign-in request has data after its JSON body"
	const unknownLogin = "sign-in request has a field this route does not read: send only username and password"
	const unknownToken = "sign-in request has a field this route does not read: send only token"
	pad := func(body string, size int) string { return body + strings.Repeat(" ", size-len(body)) }
	for i, c := range []struct {
		path, body string
		code       int
		answer     string
	}{
		{"/api/v1/login", passwordSignIn, http.StatusOK, ""},
		{"/api/v1/login", passwordSignIn + "\n", http.StatusOK, ""},
		{"/api/v1/login", " \t\r\n" + passwordSignIn + " \t\r\n", http.StatusOK, ""},
		{"/api/v1/login", pad(passwordSignIn, maxLoginBytes), http.StatusOK, ""},
		{"/api/v1/login", passwordSignIn + "x", http.StatusBadRequest, trailing},
		{"/api/v1/login", passwordSignIn + "\n" + passwordSignIn, http.StatusBadRequest, trailing},
		{"/api/v1/login", passwordSignIn + "{", http.StatusBadRequest, trailing},
		{"/api/v1/login", passwordSignIn + "\x00", http.StatusBadRequest, trailing},
		{"/api/v1/login", passwordSignIn + " 1", http.StatusBadRequest, trailing},
		{"/api/v1/login", pad(passwordSignIn, maxLoginBytes+1), http.StatusRequestEntityTooLarge, "sign-in request is too large"},
		{"/api/v1/login", pad(passwordSignIn, maxLoginBytes) + "x", http.StatusRequestEntityTooLarge, "sign-in request is too large"},
		{"/api/v1/login", `{"username":"alice"`, http.StatusBadRequest, "bad request"},
		{"/api/v1/login", `{"username":"alice","password":"s3cret-pass","remember":true}`, http.StatusBadRequest, unknownLogin},
		{"/api/v1/login", `{"username":"alice","password":"s3cret-pass","token":"static-token"}`, http.StatusBadRequest, unknownLogin},
		{"/api/v1/login", `{"Username":"alice","Password":"s3cret-pass"}`, http.StatusOK, ""},
		{"/api/v1/session/token", staticSignIn, http.StatusOK, ""},
		{"/api/v1/session/token", kubeSignIn + "\r\n", http.StatusOK, ""},
		{"/api/v1/session/token", pad(staticSignIn, maxTokenLoginBytes), http.StatusOK, ""},
		{"/api/v1/session/token", staticSignIn + "x", http.StatusBadRequest, trailing},
		{"/api/v1/session/token", kubeSignIn + kubeSignIn, http.StatusBadRequest, trailing},
		{"/api/v1/session/token", staticSignIn + `"`, http.StatusBadRequest, trailing},
		{"/api/v1/session/token", pad(staticSignIn, maxTokenLoginBytes+1), http.StatusRequestEntityTooLarge, "sign-in request is too large"},
		{"/api/v1/session/token", `{"token":"` + strings.Repeat("x", maxTokenLoginBytes) + `"}`, http.StatusRequestEntityTooLarge, "sign-in request is too large"},
		{"/api/v1/session/token", `{"token":"static-token"`, http.StatusBadRequest, "bad request"},
		{"/api/v1/session/token", `{"token":"static-token","username":"alice"}`, http.StatusBadRequest, unknownToken},
		{"/api/v1/session/token", `{"token":"static-token","\u0000x":1}`, http.StatusBadRequest, unknownToken},
	} {
		before := len(s.sessions.sessions)
		req := foreignRequest(c.path, c.body, panelOrigin, nil)
		req.RemoteAddr = fmt.Sprintf("10.1.%d.1:40000", i)
		rec := serve(handler, req)
		issued := issuedCookie(rec) != nil
		if rec.Code != c.code || issued != (c.code == http.StatusOK) || len(s.sessions.sessions) != before+map[bool]int{true: 1}[issued] {
			t.Errorf("%s %q: status %d, session issued %v, want %d", c.path, c.body, rec.Code, issued, c.code)
			continue
		}
		if c.answer != "" && strings.TrimSpace(rec.Body.String()) != c.answer {
			t.Errorf("%s %q: answer %q, want %q", c.path, c.body, rec.Body.String(), c.answer)
		}
	}
}

// A reader can wrap one of the sign-in errors. Only the fixed guidance
// for that error may reach the panel.
func TestSignInWrappedRefusals(t *testing.T) {
	_, handler, _ := basicAuthServer(t)
	for _, path := range []string{"/api/v1/login", "/api/v1/session/token"} {
		for _, cause := range []error{errSignInUnknownField, errSignInTrailingData} {
			req := foreignRequest(path, "", panelOrigin, nil)
			req.Body = io.NopCloser(iotest.ErrReader(fmt.Errorf("%s: %w", errorPoison, cause)))
			req.ContentLength = -1
			rec := serve(handler, req)
			checkPanelError(t, rec)
			if rec.Code != http.StatusBadRequest || !strings.HasPrefix(rec.Body.String(), cause.Error()) || strings.Contains(rec.Body.String(), errorPoison) {
				t.Errorf("%s returned %d %q for wrapped %v", path, rec.Code, rec.Body.String(), cause)
			}
		}
		rec := serve(handler, foreignRequest(path, "{}", map[string]string{"Origin": "https://other.test"}, nil))
		if rec.Code != http.StatusForbidden || rec.Result().Header.Get("KubeNeuron-Error") != "" {
			t.Errorf("%s should leave the cross-origin refusal unmarked", path)
		}
	}
}
