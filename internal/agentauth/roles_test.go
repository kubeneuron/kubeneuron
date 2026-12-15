// SPDX-License-Identifier: Apache-2.0

package agentauth

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"testing"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

// fakeAuthorizer answers SubjectAccessReviews from a set of rights, each
// "verb" or "verb subresource" on the installation's KubeNeuron object, as
// RBAC would, and records every review. With failRoles set, a review of a
// role's right fails as if the API server were down.
type fakeAuthorizer struct {
	mu        sync.Mutex
	rights    []string
	failRoles bool
	reviews   []authorizationv1.SubjectAccessReviewSpec
}

func (f *fakeAuthorizer) grant(rights ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rights = rights
}

func (f *fakeAuthorizer) roleReviews() []authorizationv1.SubjectAccessReviewSpec {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []authorizationv1.SubjectAccessReviewSpec
	for _, review := range f.reviews {
		if review.ResourceAttributes.Verb == RoleVerb {
			out = append(out, review)
		}
	}
	return out
}

// roleFixture authenticates a ServiceAccount whose groups include one named
// like a role.
func roleFixture(t *testing.T, authorizer *fakeAuthorizer) *OperatorAuthenticator {
	t.Helper()
	client := fake.NewClientset()
	client.PrependReactor("create", "tokenreviews", func(action clienttesting.Action) (bool, runtime.Object, error) {
		review := action.(clienttesting.CreateAction).GetObject().(*authenticationv1.TokenReview).DeepCopy()
		review.Status = authenticationv1.TokenReviewStatus{
			Authenticated: true,
			User: authenticationv1.UserInfo{
				Username: "system:serviceaccount:ops:sre-bot",
				UID:      "sa-uid",
				Groups:   []string{"system:serviceaccounts", "diagnostics-extended", "disruption-budget-approver"},
				Extra:    map[string]authenticationv1.ExtraValue{"scope": {"a"}},
			},
		}
		return true, review, nil
	})
	client.PrependReactor("create", "subjectaccessreviews", func(action clienttesting.Action) (bool, runtime.Object, error) {
		sar := action.(clienttesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview).DeepCopy()
		authorizer.mu.Lock()
		defer authorizer.mu.Unlock()
		authorizer.reviews = append(authorizer.reviews, sar.Spec)
		attrs := sar.Spec.ResourceAttributes
		if attrs.Verb == RoleVerb && authorizer.failRoles {
			return true, nil, errors.New("apiserver down")
		}
		right := attrs.Verb
		if attrs.Subresource != "" {
			right += " " + attrs.Subresource
		}
		sar.Status.Allowed = attrs.Group == "kubeneuron.io" && attrs.Resource == "kubeneurons" &&
			attrs.Name == "fleet" && slices.Contains(authorizer.rights, right)
		return true, sar, nil
	})
	authenticator, err := NewOperator(client, "fleet")
	if err != nil {
		t.Fatal(err)
	}
	return authenticator
}

var bothRoles = []string{"diagnostics-extended", "disruption-budget-approver"}

// The right to update the KubeNeuron object holds no role, and neither does
// a group named like the role: a role needs its own right.
func TestUpdateRightAndRoleNamedGroupHoldNoRole(t *testing.T) {
	authorizer := &fakeAuthorizer{}
	authorizer.grant("update", "get")
	authenticator := roleFixture(t, authorizer)
	identity, err := authenticator.AuthenticateOperator(operatorAuthRequest("caller-token"), "update")
	if err != nil {
		t.Fatal(err)
	}
	missing, err := identity.HoldsRoles(context.Background(), bothRoles)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(missing, bothRoles) {
		t.Fatalf("missing = %q, want both roles", missing)
	}
}

// Each role is asked about as "use" on the subresource role-<role> of the
// installation's object, for the caller TokenReview named, and only the
// roles asked for are reviewed.
func TestRoleIsHeldByItsOwnRight(t *testing.T) {
	authorizer := &fakeAuthorizer{}
	authorizer.grant("update", "use role-diagnostics-extended")
	authenticator := roleFixture(t, authorizer)
	identity, err := authenticator.AuthenticateOperator(operatorAuthRequest("caller-token"), "update")
	if err != nil {
		t.Fatal(err)
	}
	if len(authorizer.roleReviews()) != 0 {
		t.Fatal("a role was reviewed before a request needed one")
	}
	missing, err := identity.HoldsRoles(context.Background(), bothRoles)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(missing, []string{"disruption-budget-approver"}) {
		t.Fatalf("missing = %q", missing)
	}
	reviews := authorizer.roleReviews()
	if len(reviews) != 2 {
		t.Fatalf("role reviews = %d, want 2", len(reviews))
	}
	for i, role := range bothRoles {
		spec := reviews[i]
		attrs := spec.ResourceAttributes
		if spec.User != "system:serviceaccount:ops:sre-bot" || spec.UID != "sa-uid" ||
			!slices.Contains(spec.Groups, "system:serviceaccounts") || len(spec.Extra["scope"]) != 1 ||
			attrs.Group != "kubeneuron.io" || attrs.Resource != "kubeneurons" || attrs.Name != "fleet" ||
			attrs.Verb != "use" || attrs.Subresource != "role-"+role {
			t.Fatalf("review of %s = %+v / %+v", role, spec, attrs)
		}
	}

	authorizer.grant("update", "use role-diagnostics-extended", "use role-disruption-budget-approver")
	if missing, err := identity.HoldsRoles(context.Background(), bothRoles); err != nil || len(missing) != 0 {
		t.Fatalf("with both rights: missing = %q, err = %v", missing, err)
	}
}

// Nothing is cached: a right taken away holds no role on the next request.
func TestRevokedRoleIsNotHeldOnTheNextRequest(t *testing.T) {
	authorizer := &fakeAuthorizer{}
	authorizer.grant("update", "use role-diagnostics-extended")
	authenticator := roleFixture(t, authorizer)
	identity, err := authenticator.AuthenticateOperator(operatorAuthRequest("caller-token"), "update")
	if err != nil {
		t.Fatal(err)
	}
	if missing, err := identity.HoldsRoles(context.Background(), bothRoles[:1]); err != nil || len(missing) != 0 {
		t.Fatalf("missing = %q, err = %v", missing, err)
	}
	authorizer.grant("update")
	if missing, err := identity.HoldsRoles(context.Background(), bothRoles[:1]); err != nil || len(missing) != 1 {
		t.Fatalf("after revoke: missing = %q, err = %v", missing, err)
	}
}

// A review that fails holds no role: the request is refused as unavailable.
func TestRoleReviewErrorHoldsNoRole(t *testing.T) {
	authorizer := &fakeAuthorizer{failRoles: true}
	authorizer.grant("update", "use role-diagnostics-extended")
	authenticator := roleFixture(t, authorizer)
	identity, err := authenticator.AuthenticateOperator(operatorAuthRequest("caller-token"), "update")
	if err != nil {
		t.Fatal(err)
	}
	missing, err := identity.HoldsRoles(context.Background(), bothRoles[:1])
	if missing != nil {
		t.Fatalf("missing = %q with an error, want none", missing)
	}
	assertHTTPStatus(t, err, http.StatusServiceUnavailable)
}

// A role name that is not a role's form is held by nobody and never reaches
// a review, where it could name another subresource.
func TestMalformedRoleIsNotReviewed(t *testing.T) {
	authorizer := &fakeAuthorizer{}
	authorizer.grant("update", "use role-a/b", "use role-")
	authenticator := roleFixture(t, authorizer)
	identity, err := authenticator.AuthenticateOperator(operatorAuthRequest("caller-token"), "update")
	if err != nil {
		t.Fatal(err)
	}
	roles := []string{"a/b", "", "-x", string(make([]byte, 64))}
	missing, err := identity.HoldsRoles(context.Background(), roles)
	if err != nil {
		t.Fatal(err)
	}
	if len(missing) != len(roles) || len(authorizer.roleReviews()) != 0 {
		t.Fatalf("missing = %q, reviews = %d", missing, len(authorizer.roleReviews()))
	}
}
