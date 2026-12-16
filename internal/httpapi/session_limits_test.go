// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// countingAuth stands in for the Kubernetes authenticator and counts what
// each request costs: kube-token-of-alice may read and update,
// kube-token-of-bob belongs to a known user without rights, and every other
// token is unknown. With hold set, each TokenReview says it started and waits
// until hold is closed.
type countingAuth struct {
	mu             sync.Mutex
	reviews        int
	authorizations int
	started        chan struct{}
	hold           chan struct{}
}

func (a *countingAuth) AuthenticateOperator(r *http.Request, verb string) (OperatorIdentity, error) {
	principal, err := a.ReviewOperatorToken(r.Context(), strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if err != nil {
		return OperatorIdentity{}, err
	}
	return a.AuthorizeOperator(r.Context(), principal, verb)
}

func (a *countingAuth) ReviewOperatorToken(_ context.Context, token string) (OperatorPrincipal, error) {
	a.mu.Lock()
	a.reviews++
	a.mu.Unlock()
	if a.hold != nil {
		a.started <- struct{}{}
		<-a.hold
	}
	switch token {
	case "kube-token-of-alice":
		return OperatorPrincipal{User: "alice@example", UID: "u-1"}, nil
	case "kube-token-of-bob":
		return OperatorPrincipal{User: "bob@example", UID: "u-2"}, nil
	}
	return OperatorPrincipal{}, &statusError{status: http.StatusUnauthorized}
}

func (a *countingAuth) AuthorizeOperator(_ context.Context, principal OperatorPrincipal, _ string) (OperatorIdentity, error) {
	a.mu.Lock()
	a.authorizations++
	a.mu.Unlock()
	if principal.User != "alice@example" {
		return OperatorIdentity{}, &statusError{status: http.StatusForbidden}
	}
	return OperatorIdentity{Actor: principal.User, Method: "kubernetes"}, nil
}

func (a *countingAuth) counts() (reviews, authorizations int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.reviews, a.authorizations
}

func countingServer(auth *countingAuth) (*Server, http.Handler) {
	s := New(&registrationBackend{})
	s.EnableOperatorAPI(&fakeOperator{}, "static-token")
	s.SetOperatorAuthenticator(auth)
	return s, s.Routes()
}

// tokenSignInFrom signs in with token from the panel's origin at source.
func tokenSignInFrom(handler http.Handler, source, token string) *httptest.ResponseRecorder {
	req := foreignRequest("/api/v1/session/token", fmt.Sprintf(`{"token":%q}`, token), panelOrigin, nil)
	req.RemoteAddr = source + ":40000"
	return serve(handler, req)
}

// Wrong tokens from one source are refused with 429 once the source's budget
// of failures is spent, and a token already proven wrong is not reviewed
// again for it. The budget is the source's: another source is still
// answered, and the right token still signs in from the blocked source, as on
// the bearer path. Many sources, each within its budget, are bounded only by
// the in-flight limit: every new token costs a review.
func TestTokenSignInFailuresAreLimitedPerSource(t *testing.T) {
	auth := &countingAuth{}
	_, handler := countingServer(auth)
	for i := range authFailureLimit {
		want := http.StatusUnauthorized
		if i == authFailureLimit-1 {
			want = http.StatusTooManyRequests
		}
		if rec := tokenSignInFrom(handler, "10.0.0.1", fmt.Sprintf("wrong-%d", i)); rec.Code != want {
			t.Fatalf("wrong token %d = %d, want %d", i+1, rec.Code, want)
		}
	}
	reviews, _ := auth.counts()
	rec := tokenSignInFrom(handler, "10.0.0.1", "wrong-0")
	if rec.Code != http.StatusTooManyRequests || strings.TrimSpace(rec.Body.String()) != TooManyFailedAuthentications {
		t.Fatalf("a repeated wrong token from the blocked source = %d %q", rec.Code, rec.Body.String())
	}
	if again, _ := auth.counts(); again != reviews {
		t.Fatal("a token proven wrong was reviewed again for the blocked source")
	}
	if rec := tokenSignInFrom(handler, "10.0.0.1", "wrong-new"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("a new wrong token from the blocked source = %d, want 429", rec.Code)
	}
	for _, token := range []string{"kube-token-of-alice", "static-token"} {
		if rec := tokenSignInFrom(handler, "10.0.0.1", token); rec.Code != http.StatusOK || issuedCookie(rec) == nil {
			t.Fatalf("the right token %s from the blocked source = %d", token, rec.Code)
		}
	}
	if rec := tokenSignInFrom(handler, "10.0.0.2", "wrong-0"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("another source = %d, want 401", rec.Code)
	}
	before, _ := auth.counts()
	const sources = 200
	for i := range sources {
		if rec := tokenSignInFrom(handler, fmt.Sprintf("10.1.%d.%d", i/250, i%250), fmt.Sprintf("guess-%d", i)); rec.Code != http.StatusUnauthorized {
			t.Fatalf("source %d = %d, want 401", i, rec.Code)
		}
	}
	if after, _ := auth.counts(); after-before != sources {
		t.Fatalf("%d sources cost %d reviews, want one each", sources, after-before)
	}
}

// Past the in-flight limit a token sign-in is answered 503 with Retry-After
// at once and starts no review, and a request of a Kubernetes-token session
// is answered 503 too; the static token, compared without a review, still
// signs in. The password sign-in has a limit of its own.
func TestSignInInFlightLimits(t *testing.T) {
	auth := &countingAuth{}
	s, handler := countingServer(auth)
	session := signIn(t, handler, "/api/v1/session/token", kubeSignIn, nil)
	auth.mu.Lock()
	auth.started, auth.hold = make(chan struct{}), make(chan struct{})
	auth.mu.Unlock()

	slots := cap(s.operatorAuthSlots)
	var wg sync.WaitGroup
	for i := range slots {
		wg.Go(func() { tokenSignInFrom(handler, fmt.Sprintf("10.2.0.%d", i), "kube-token-of-alice") })
	}
	for range slots {
		<-auth.started
	}
	reviews, _ := auth.counts()
	rec := tokenSignInFrom(handler, "10.3.0.1", "kube-token-of-alice")
	const tryAgain = "too many authentications in flight; try again"
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "1" || issuedCookie(rec) != nil ||
		strings.TrimSpace(rec.Body.String()) != tryAgain {
		t.Errorf("sign-in past the limit = %d %q, Retry-After %q", rec.Code, rec.Body.String(), rec.Header().Get("Retry-After"))
	}
	if after, _ := auth.counts(); after != reviews {
		t.Errorf("the refused sign-in started a review")
	}
	if got := readStatus(handler, session); got != http.StatusServiceUnavailable {
		t.Errorf("a session read past the limit = %d, want 503", got)
	}
	if rec := tokenSignInFrom(handler, "10.3.0.1", "static-token"); rec.Code != http.StatusOK {
		t.Errorf("static token sign-in past the limit = %d, want 200", rec.Code)
	}
	close(auth.hold)
	wg.Wait()

	p, passwords, _ := basicAuthServer(t)
	for range cap(p.loginSlots) {
		p.loginSlots <- struct{}{}
	}
	rec = serve(passwords, foreignRequest("/api/v1/login", passwordSignIn, panelOrigin, nil))
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "1" || issuedCookie(rec) != nil {
		t.Errorf("password sign-in past the limit = %d, Retry-After %q", rec.Code, rec.Header().Get("Retry-After"))
	}
	for range cap(p.loginSlots) {
		<-p.loginSlots
	}
	signIn(t, passwords, "/api/v1/login", passwordSignIn, nil)
}

// The token sign-in tells an unknown token from a known user without rights
// exactly as the bearer path does: the same status and body, and the same
// reviews, so the same time. It shows nothing the bearer path does not.
func TestTokenSignInRefusalsMatchTheBearerPath(t *testing.T) {
	for _, tc := range []struct {
		token                   string
		status                  int
		reviews, authorizations int
	}{
		{"never-issued", http.StatusUnauthorized, 1, 0},
		{"kube-token-of-bob", http.StatusForbidden, 1, 1},
	} {
		signInAuth, bearerAuth := &countingAuth{}, &countingAuth{}
		signInServer, signInHandler := countingServer(signInAuth)
		bearerServer, bearerHandler := countingServer(bearerAuth)

		signedIn := tokenSignInFrom(signInHandler, "10.4.0.1", tc.token)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/incidents", nil)
		req.Header.Set("Authorization", "Bearer "+tc.token)
		req.RemoteAddr = "10.4.0.1:40000"
		bearer := serve(bearerHandler, req)

		if signedIn.Code != tc.status || bearer.Code != tc.status || signedIn.Body.String() != bearer.Body.String() {
			t.Errorf("%s: sign-in %d %q, bearer %d %q; want both %d with one body", tc.token,
				signedIn.Code, signedIn.Body.String(), bearer.Code, bearer.Body.String(), tc.status)
		}
		for path, auth := range map[string]*countingAuth{"sign-in": signInAuth, "bearer": bearerAuth} {
			if reviews, authorizations := auth.counts(); reviews != tc.reviews || authorizations != tc.authorizations {
				t.Errorf("%s on the %s path: %d reviews, %d authorizations; want %d and %d", tc.token, path,
					reviews, authorizations, tc.reviews, tc.authorizations)
			}
		}
		for path, server := range map[string]*Server{"sign-in": signInServer, "bearer": bearerServer} {
			if failures := server.authLimiter.windows["10.4.0.1"]; failures == nil || failures.failures != 1 {
				t.Errorf("%s on the %s path: failures %+v, want one", tc.token, path, failures)
			}
		}
	}
}
