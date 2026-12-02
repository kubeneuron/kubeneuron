// SPDX-License-Identifier: Apache-2.0

package agentauth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/kubeneuron/kubeneuron/internal/httpapi"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// changeRecorder is an operator backend that records who made each change.
type changeRecorder struct {
	mu     sync.Mutex
	actors []string
}

func (c *changeRecorder) record(actor string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.actors = append(c.actors, actor)
	return nil
}

func (c *changeRecorder) recorded() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.actors)
}

func (c *changeRecorder) ListIncidents(context.Context, []string, string, int) ([]*types.Incident, error) {
	return nil, nil
}

func (c *changeRecorder) IncidentDetail(context.Context, string) (*types.Incident, []*types.AuditEntry, error) {
	return nil, nil, nil
}

func (c *changeRecorder) DecideApproval(_ context.Context, _, actor, _ string, _ types.ApprovalDecision, _ int, _, _ string) error {
	return c.record(actor)
}

func (c *changeRecorder) ResolveIncident(_ context.Context, _, actor, _ string) error {
	return c.record(actor)
}

func (c *changeRecorder) Nodes(context.Context) ([]*types.Node, error)      { return nil, nil }
func (c *changeRecorder) Node(context.Context, string) (*types.Node, error) { return nil, nil }

func (c *changeRecorder) SetPaused(_ context.Context, _ bool, actor string) error {
	return c.record(actor)
}

func (c *changeRecorder) Paused() bool { return false }

// kubeAPI answers TokenReview for the tokens in users and allows a
// SubjectAccessReview for the verbs in rights, counting both.
type kubeAPI struct {
	mu      sync.Mutex
	users   map[string]string
	rights  map[string][]string
	reviews int
	access  []string
}

func (k *kubeAPI) authenticator(t *testing.T) *OperatorAuthenticator {
	t.Helper()
	client := fake.NewClientset()
	client.PrependReactor("create", "tokenreviews", func(action clienttesting.Action) (bool, runtime.Object, error) {
		review := action.(clienttesting.CreateAction).GetObject().(*authenticationv1.TokenReview).DeepCopy()
		k.mu.Lock()
		defer k.mu.Unlock()
		k.reviews++
		if user, ok := k.users[review.Spec.Token]; ok {
			review.Status = authenticationv1.TokenReviewStatus{Authenticated: true,
				User: authenticationv1.UserInfo{Username: user, UID: "uid-" + user, Groups: []string{"sre"}}}
		}
		return true, review, nil
	})
	client.PrependReactor("create", "subjectaccessreviews", func(action clienttesting.Action) (bool, runtime.Object, error) {
		sar := action.(clienttesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview).DeepCopy()
		k.mu.Lock()
		defer k.mu.Unlock()
		verb := sar.Spec.ResourceAttributes.Verb
		k.access = append(k.access, sar.Spec.User+" "+verb)
		sar.Status.Allowed = slices.Contains(k.rights[sar.Spec.User], verb)
		return true, sar, nil
	})
	authenticator, err := NewOperator(client, "fleet")
	if err != nil {
		t.Fatal(err)
	}
	return authenticator
}

func (k *kubeAPI) calls() (int, []string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.reviews, slices.Clone(k.access)
}

func panelServer(op httpapi.OperatorBackend, authenticator *OperatorAuthenticator) http.Handler {
	s := httpapi.New(nil)
	s.EnableOperatorAPI(op, "break-glass-token")
	s.SetOperatorAuthenticator(authenticator)
	return s.Routes()
}

// panelRequest is a request the panel's own page sends.
func panelRequest(method, path, body string, cookie *http.Cookie) *http.Request {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://example.com")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if cookie != nil {
		req.AddCookie(cookie)
	}
	return req
}

func serveRequest(handler http.Handler, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

// A panel session signed in with a Kubernetes token, through the
// authenticator the controller runs: one TokenReview at sign-in, then a
// SubjectAccessReview for the token's user with each request's verb, and
// every change recorded under that user, not the actor the request claims.
// Taking the user's update right away refuses the next change.
func TestPanelSessionIsReviewedAndRecordedAsTheTokensUser(t *testing.T) {
	api := &kubeAPI{
		users:  map[string]string{"token-of-alice": "alice@example.test"},
		rights: map[string][]string{"alice@example.test": {"get", "update"}},
	}
	op := &changeRecorder{}
	handler := panelServer(op, api.authenticator(t))
	rec := serveRequest(handler, panelRequest(http.MethodPost, "/api/v1/session/token", `{"token":"token-of-alice"}`, nil))
	var cookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == "kn_session" && c.Value != "" {
			cookie = c
		}
	}
	if rec.Code != http.StatusOK || cookie == nil {
		t.Fatalf("sign-in = %d %s", rec.Code, rec.Body.String())
	}
	for _, step := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/v1/incidents", ""},
		{http.MethodPost, "/api/v1/incidents/inc-1/approve", `{"actor":"mallory"}`},
		{http.MethodPost, "/api/v1/incidents/inc-1/resolve", `{"actor":"mallory","reason":"done"}`},
		{http.MethodPost, "/api/v1/pause", `{"actor":"mallory"}`},
	} {
		if rec := serveRequest(handler, panelRequest(step.method, step.path, step.body, cookie)); rec.Code >= 300 {
			t.Fatalf("%s %s = %d %s", step.method, step.path, rec.Code, rec.Body.String())
		}
	}
	reviews, access := api.calls()
	want := []string{"alice@example.test get", "alice@example.test get", "alice@example.test update", "alice@example.test update", "alice@example.test update"}
	if reviews != 1 || !slices.Equal(access, want) {
		t.Fatalf("%d TokenReviews, SubjectAccessReviews %q; want 1 and %q", reviews, access, want)
	}
	if got := op.recorded(); !slices.Equal(got, []string{"alice@example.test", "alice@example.test", "alice@example.test"}) {
		t.Fatalf("changes recorded under %q, want the token's user", got)
	}

	api.mu.Lock()
	api.rights["alice@example.test"] = []string{"get"}
	api.mu.Unlock()
	if rec := serveRequest(handler, panelRequest(http.MethodPost, "/api/v1/incidents/inc-1/approve", `{"actor":"mallory"}`, cookie)); rec.Code != http.StatusForbidden {
		t.Fatalf("approve after the right was taken away = %d, want 403", rec.Code)
	}
	if got := op.recorded(); len(got) != 3 {
		t.Fatalf("changes = %q after the refusal", got)
	}
}

// The token sign-in tells an unknown token from a known user without rights
// as the bearer path does: the same status and body, at the same cost in
// Kubernetes API calls.
func TestTokenSignInCostsWhatTheBearerPathCosts(t *testing.T) {
	for _, tc := range []struct {
		token           string
		status          int
		reviews, access int
	}{
		{"never-issued", http.StatusUnauthorized, 1, 0},
		{"token-of-bob", http.StatusForbidden, 1, 1},
	} {
		apis := map[string]*kubeAPI{}
		answers := map[string]*httptest.ResponseRecorder{}
		for _, path := range []string{"sign-in", "bearer"} {
			api := &kubeAPI{users: map[string]string{"token-of-bob": "bob@example.test"}}
			handler := panelServer(&changeRecorder{}, api.authenticator(t))
			req := panelRequest(http.MethodPost, "/api/v1/session/token", `{"token":"`+tc.token+`"}`, nil)
			if path == "bearer" {
				req = httptest.NewRequest(http.MethodGet, "/api/v1/incidents", nil)
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			apis[path], answers[path] = api, serveRequest(handler, req)
		}
		signIn, bearer := answers["sign-in"], answers["bearer"]
		if signIn.Code != tc.status || bearer.Code != tc.status || signIn.Body.String() != bearer.Body.String() {
			t.Errorf("%s: sign-in %d %q, bearer %d %q; want both %d with one body", tc.token,
				signIn.Code, signIn.Body.String(), bearer.Code, bearer.Body.String(), tc.status)
		}
		for path, api := range apis {
			if reviews, access := api.calls(); reviews != tc.reviews || len(access) != tc.access {
				t.Errorf("%s on the %s path: %d TokenReviews, %d SubjectAccessReviews; want %d and %d", tc.token, path,
					reviews, len(access), tc.reviews, tc.access)
			}
		}
	}
}
