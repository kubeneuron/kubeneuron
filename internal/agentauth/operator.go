// SPDX-License-Identifier: Apache-2.0

package agentauth

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/kubeneuron/kubeneuron/internal/httpapi"
)

// OperatorAuthenticator authenticates operator API callers with their own
// Kubernetes credential instead of the shared static token. TokenReview
// establishes who is calling; SubjectAccessReview then requires that this
// principal may get/update the root KubeNeuron object — so operator-API
// rights are granted and revoked with ordinary Kubernetes RBAC on the CR,
// and every audit row carries a verifiable identity.
type OperatorAuthenticator struct {
	client       kubernetes.Interface
	installation string
}

// NewOperator builds the Kubernetes-credential authenticator for the
// operator API of the named installation.
func NewOperator(client kubernetes.Interface, installation string) (*OperatorAuthenticator, error) {
	if client == nil {
		return nil, fmt.Errorf("kubernetes client is required")
	}
	if strings.TrimSpace(installation) == "" {
		return nil, fmt.Errorf("installation name is required")
	}
	return &OperatorAuthenticator{client: client, installation: installation}, nil
}

// AuthenticateOperator implements httpapi.OperatorAuthenticator.
func (a *OperatorAuthenticator) AuthenticateOperator(r *http.Request, verb string) (httpapi.OperatorIdentity, error) {
	return a.authenticate(r, verb, "")
}

// AuthenticateOperatorSubresource implements
// httpapi.SubresourceAuthenticator: the access review names subresource of
// the root KubeNeuron object, so a right on the object alone does not grant
// it.
func (a *OperatorAuthenticator) AuthenticateOperatorSubresource(r *http.Request, verb, subresource string) (httpapi.OperatorIdentity, error) {
	if strings.TrimSpace(subresource) == "" {
		return httpapi.OperatorIdentity{}, forbidden("no subresource named")
	}
	return a.authenticate(r, verb, subresource)
}

func (a *OperatorAuthenticator) authenticate(r *http.Request, verb, subresource string) (httpapi.OperatorIdentity, error) {
	token, err := bearerToken(r)
	if err != nil {
		return httpapi.OperatorIdentity{}, err
	}
	principal, err := a.ReviewOperatorToken(r.Context(), token)
	if err != nil {
		return httpapi.OperatorIdentity{}, err
	}
	return a.authorize(r.Context(), principal, verb, subresource)
}

// ReviewOperatorToken implements httpapi.PrincipalAuthenticator: who token
// belongs to, by TokenReview.
func (a *OperatorAuthenticator) ReviewOperatorToken(ctx context.Context, token string) (httpapi.OperatorPrincipal, error) {
	// No audience restriction: human kubectl tokens and OIDC tokens carry
	// the API server audience, not an installation-specific one. Identity
	// is still fully verified by the API server.
	review, err := a.client.AuthenticationV1().TokenReviews().Create(ctx, &authenticationv1.TokenReview{
		Spec: authenticationv1.TokenReviewSpec{Token: token},
	}, metav1.CreateOptions{})
	if err != nil {
		return httpapi.OperatorPrincipal{}, unavailable("TokenReview failed", err)
	}
	if !review.Status.Authenticated || review.Status.User.Username == "" {
		return httpapi.OperatorPrincipal{}, unauthorized("token is not authenticated")
	}
	user := review.Status.User
	extra := make(map[string][]string, len(user.Extra))
	for key, values := range user.Extra {
		extra[key] = append([]string(nil), values...)
	}
	return httpapi.OperatorPrincipal{
		User: user.Username, UID: user.UID, Groups: append([]string(nil), user.Groups...), Extra: extra,
	}, nil
}

// AuthorizeOperator implements httpapi.PrincipalAuthenticator: whether
// principal may verb the root KubeNeuron object, by SubjectAccessReview.
func (a *OperatorAuthenticator) AuthorizeOperator(ctx context.Context, principal httpapi.OperatorPrincipal, verb string) (httpapi.OperatorIdentity, error) {
	return a.authorize(ctx, principal, verb, "")
}

func (a *OperatorAuthenticator) authorize(ctx context.Context, principal httpapi.OperatorPrincipal, verb, subresource string) (httpapi.OperatorIdentity, error) {
	extra := make(map[string]authorizationv1.ExtraValue, len(principal.Extra))
	for key, values := range principal.Extra {
		extra[key] = authorizationv1.ExtraValue(values)
	}
	access, err := a.client.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{
			User:   principal.User,
			Groups: principal.Groups,
			UID:    principal.UID,
			Extra:  extra,
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Group:       "kubeneuron.io",
				Resource:    "kubeneurons",
				Name:        a.installation,
				Verb:        verb,
				Subresource: subresource,
			},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		return httpapi.OperatorIdentity{}, unavailable("SubjectAccessReview failed", err)
	}
	if !access.Status.Allowed {
		target := "kubeneurons/" + a.installation
		if subresource != "" {
			target += "/" + subresource
		}
		return httpapi.OperatorIdentity{}, forbidden(fmt.Sprintf("%s may not %s %s", principal.User, verb, target))
	}
	roles := append([]string(nil), principal.Groups...)
	sort.Strings(roles)
	return httpapi.OperatorIdentity{Actor: principal.User, Method: "kubernetes", Roles: roles}, nil
}

var (
	_ httpapi.OperatorAuthenticator    = (*OperatorAuthenticator)(nil)
	_ httpapi.PrincipalAuthenticator   = (*OperatorAuthenticator)(nil)
	_ httpapi.SubresourceAuthenticator = (*OperatorAuthenticator)(nil)
)
