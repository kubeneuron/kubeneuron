// SPDX-License-Identifier: Apache-2.0

package agentauth

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	authenticationv1 "k8s.io/api/authentication/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/kubeneuron/kubeneuron/internal/httpapi"
)

// A Kubernetes token refused the right on the KubeNeuron object is told the
// right the route needs and the rule that grants it, and nothing about the
// token: not its user, uid or groups, nor the review's own message. The
// panel's token sign-in answers the same bytes.
func TestObjectRightRefusalNamesTheRightAndNotTheCaller(t *testing.T) {
	const (
		get    = `operator authorization failed: this request needs get on the KubeNeuron object fleet (an RBAC rule in a ClusterRole bound with a ClusterRoleBinding, with apiGroups: ["kubeneuron.io"], resources: ["kubeneurons"], resourceNames: ["fleet"], verbs: ["get"])` + "\n"
		update = `operator authorization failed: this request needs update on the KubeNeuron object fleet (an RBAC rule in a ClusterRole bound with a ClusterRoleBinding, with apiGroups: ["kubeneuron.io"], resources: ["kubeneurons"], resourceNames: ["fleet"], verbs: ["update"]). update on the object is also the Kubernetes right to change the object itself.` + "\n"
	)
	api := &kubeAPI{
		users:  map[string]string{"token-of-carol": "carol@example.test", "token-of-dave": "dave@example.test"},
		rights: map[string][]string{"dave@example.test": {"get"}},
	}
	handler := panelServer(&changeRecorder{}, api.authenticator(t))
	bearer := func(method, path, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(`{"actor":"someone"}`))
		req.Header.Set("Authorization", "Bearer "+token)
		return serveRequest(handler, req)
	}
	refused := func(t *testing.T, rec *httptest.ResponseRecorder, want string) {
		t.Helper()
		if rec.Code != http.StatusForbidden || rec.Header().Get(httpapi.RefusalHeader) != httpapi.RefusalObjectRight || rec.Body.String() != want {
			t.Errorf("refusal = %d %s=%q %q, want 403 %s=%q %q", rec.Code, httpapi.RefusalHeader, rec.Header().Get(httpapi.RefusalHeader),
				rec.Body.String(), httpapi.RefusalHeader, httpapi.RefusalObjectRight, want)
		}
		for _, private := range []string{"carol", "dave", "example.test", "uid-", "sre", "token-of", "may not"} {
			if strings.Contains(rec.Body.String(), private) {
				t.Errorf("refusal shows %q: %s", private, rec.Body.String())
			}
		}
	}

	read := bearer(http.MethodGet, "/api/v1/incidents", "token-of-carol")
	refused(t, read, get)
	refused(t, bearer(http.MethodPost, "/api/v1/pause", "token-of-dave"), update)

	signIn := serveRequest(handler, panelRequest(http.MethodPost, "/api/v1/session/token", `{"token":"token-of-carol"}`, nil))
	refused(t, signIn, get)
	if signIn.Body.String() != read.Body.String() || signIn.Header().Get(httpapi.RefusalHeader) != read.Header().Get(httpapi.RefusalHeader) {
		t.Errorf("sign-in %q %q, bearer %q %q; want the same header and bytes", signIn.Header().Get(httpapi.RefusalHeader), signIn.Body.String(),
			read.Header().Get(httpapi.RefusalHeader), read.Body.String())
	}

	// Not a refused right: the bodies stay as they were, with no mark.
	for _, tc := range []struct {
		name   string
		rec    *httptest.ResponseRecorder
		status int
	}{
		{"unknown token", bearer(http.MethodGet, "/api/v1/incidents", "never-issued"), http.StatusUnauthorized},
		{"unknown token at sign-in", serveRequest(handler, panelRequest(http.MethodPost, "/api/v1/session/token", `{"token":"never-issued"}`, nil)), http.StatusUnauthorized},
	} {
		if tc.rec.Code != tc.status || tc.rec.Body.String() != "operator authentication failed\n" || tc.rec.Header().Get(httpapi.RefusalHeader) != "" {
			t.Errorf("%s = %d %q %q, want %d with the old body and no mark", tc.name, tc.rec.Code, tc.rec.Header().Get(httpapi.RefusalHeader), tc.rec.Body.String(), tc.status)
		}
	}
}

// A request in a panel session signed in with a Kubernetes token is reviewed
// again for the token's user; a refusal there answers what the bearer path
// answers, for a read and for a change.
func TestRefusedSessionRequestAnswersWhatTheBearerPathAnswers(t *testing.T) {
	api := &kubeAPI{
		users:  map[string]string{"token-of-erin": "erin@example.test"},
		rights: map[string][]string{"erin@example.test": {"get"}},
	}
	handler := panelServer(&changeRecorder{}, api.authenticator(t))
	signIn := serveRequest(handler, panelRequest(http.MethodPost, "/api/v1/session/token", `{"token":"token-of-erin"}`, nil))
	var cookie *http.Cookie
	for _, c := range signIn.Result().Cookies() {
		if c.Name == "kn_session" && c.Value != "" {
			cookie = c
		}
	}
	if signIn.Code != http.StatusOK || cookie == nil {
		t.Fatalf("sign-in = %d %s", signIn.Code, signIn.Body.String())
	}
	bearer := func(method, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(`{"actor":"someone"}`))
		req.Header.Set("Authorization", "Bearer token-of-erin")
		return serveRequest(handler, req)
	}
	same := func(name string, session, bearer *httptest.ResponseRecorder, verb string) {
		t.Helper()
		if session.Code != http.StatusForbidden || session.Header().Get(httpapi.RefusalHeader) != httpapi.RefusalObjectRight ||
			session.Body.String() != httpapi.ObjectRightRefusal(verb, "fleet")+"\n" {
			t.Errorf("%s in the session = %d %q %q, want 403 with the %s refusal", name, session.Code, session.Header().Get(httpapi.RefusalHeader), session.Body.String(), verb)
		}
		if session.Code != bearer.Code || session.Header().Get(httpapi.RefusalHeader) != bearer.Header().Get(httpapi.RefusalHeader) || session.Body.String() != bearer.Body.String() {
			t.Errorf("%s: session %d %q %q, bearer %d %q %q; want the same status, header and bytes", name,
				session.Code, session.Header().Get(httpapi.RefusalHeader), session.Body.String(), bearer.Code, bearer.Header().Get(httpapi.RefusalHeader), bearer.Body.String())
		}
		if strings.Contains(session.Body.String(), "erin") {
			t.Errorf("%s refusal names the caller: %s", name, session.Body.String())
		}
	}

	same("a change", serveRequest(handler, panelRequest(http.MethodPost, "/api/v1/pause", `{"actor":"someone"}`, cookie)), bearer(http.MethodPost, "/api/v1/pause"), "update")
	api.mu.Lock()
	api.rights["erin@example.test"] = nil
	api.mu.Unlock()
	same("a read", serveRequest(handler, panelRequest(http.MethodGet, "/api/v1/incidents", "", cookie)), bearer(http.MethodGet, "/api/v1/incidents"), "get")
}

// A review the API server could not answer is not a refused right: it keeps
// its status and body.
func TestFailedReviewKeepsItsBody(t *testing.T) {
	client := fake.NewClientset()
	client.PrependReactor("create", "tokenreviews", func(action clienttesting.Action) (bool, runtime.Object, error) {
		return true, &authenticationv1.TokenReview{}, errors.New("apiserver unavailable")
	})
	authenticator, err := NewOperator(client, "fleet")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/incidents", nil)
	req.Header.Set("Authorization", "Bearer token-of-carol")
	rec := serveRequest(panelServer(&changeRecorder{}, authenticator), req)
	if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != "operator authentication failed\n" || rec.Header().Get(httpapi.RefusalHeader) != "" {
		t.Errorf("failed review = %d %q %q, want 503 with the old body and no mark", rec.Code, rec.Header().Get(httpapi.RefusalHeader), rec.Body.String())
	}
}
