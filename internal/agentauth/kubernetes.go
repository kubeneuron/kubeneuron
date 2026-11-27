// SPDX-License-Identifier: Apache-2.0

// Package agentauth authenticates controller requests made by Kubernetes node
// agents. A fleet mTLS certificate proves installation membership; a
// Pod-bound ServiceAccount token supplies the exact Pod and node identity.
package agentauth

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"fmt"
	"k8s.io/utils/lru"
	"net/http"
	"net/url"
	"strings"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/kubeneuron/kubeneuron/internal/httpapi"
)

const (
	podNameExtra = "authentication.kubernetes.io/pod-name"
	podUIDExtra  = "authentication.kubernetes.io/pod-uid"
)

// Config is the fixed installation identity an agent request must match.
type Config struct {
	Audience       string
	Namespace      string
	ServiceAccount string
	// AgentDaemonSets are the DaemonSet names allowed to own authenticated
	// agent Pods: the primary agent DaemonSet, plus the detection-only
	// companion that exists when Enabled arming narrows the primary. A listed
	// name with no live DaemonSet admits nothing — the owner UID is always
	// verified against the live object.
	AgentDaemonSets   []string
	InstallationName  string
	InstallationUID   string
	MaximumCertPeriod time.Duration
}

// Authenticator validates projected tokens using the Kubernetes API.
type Authenticator struct {
	reviews     positiveReviews
	pendingPods *pendingPodReads
	objects     identityObjects
	client      kubernetes.Interface
	cfg         Config
	now         func() time.Time
}

// agentComponents are the component labels of the agent DaemonSets: the
// primary, the retired detection companion, and the two journal variants.
var agentComponents = map[string]bool{
	"agent": true, "agent-detect": true,
	"agent-detect-journal-var": true, "agent-detect-journal-run": true,
}

// allowedDaemonSet reports whether name is one of the configured agent
// DaemonSets.
func (a *Authenticator) allowedDaemonSet(name string) bool {
	for _, allowed := range a.cfg.AgentDaemonSets {
		if name == allowed {
			return true
		}
	}
	return false
}

// New builds a fail-closed Kubernetes agent authenticator.
func New(client kubernetes.Interface, cfg Config) (*Authenticator, error) {
	if client == nil {
		return nil, fmt.Errorf("kubernetes client is required")
	}
	for name, value := range map[string]string{
		"audience":          cfg.Audience,
		"namespace":         cfg.Namespace,
		"service account":   cfg.ServiceAccount,
		"installation name": cfg.InstallationName,
		"installation UID":  cfg.InstallationUID,
	} {
		if strings.TrimSpace(value) == "" {
			return nil, fmt.Errorf("%s is required", name)
		}
	}
	if len(cfg.AgentDaemonSets) == 0 {
		return nil, fmt.Errorf("agent DaemonSet is required")
	}
	for _, name := range cfg.AgentDaemonSets {
		if strings.TrimSpace(name) == "" {
			return nil, fmt.Errorf("agent DaemonSet names must be non-empty")
		}
	}
	if cfg.MaximumCertPeriod == 0 {
		cfg.MaximumCertPeriod = 100 * 24 * time.Hour
	}
	if cfg.MaximumCertPeriod < 0 {
		return nil, fmt.Errorf("maximum certificate period must be positive")
	}
	return &Authenticator{reviews: positiveReviews{entries: lru.New(4096)}, pendingPods: newPendingPodReads(), client: client, cfg: cfg, now: time.Now}, nil
}

// AuthenticateAgent implements httpapi.AgentAuthenticator.
func (a *Authenticator) AuthenticateAgent(r *http.Request) (httpapi.AgentPrincipal, error) {
	if err := a.verifyTLSIdentity(r); err != nil {
		return httpapi.AgentPrincipal{}, err
	}
	token, err := bearerToken(r)
	if err != nil {
		return httpapi.AgentPrincipal{}, err
	}

	started := a.now()
	key := reviewKey{tokenDigest: sha256.Sum256([]byte(token)), audience: a.cfg.Audience}
	if binding, hit := a.reviews.get(key, started); hit {
		principal, err := a.principal(r, binding)
		if !isForbidden(err) {
			return principal, err
		}
		// The objects no longer match the cached review, so the token may
		// have stopped being valid: ask the API again rather than answer
		// from the cache.
		a.reviews.remove(key)
	}
	binding, err := a.reviewBinding(r, token)
	if err != nil {
		return httpapi.AgentPrincipal{}, err
	}
	principal, err := a.principal(r, binding)
	if err != nil {
		return httpapi.AgentPrincipal{}, err
	}
	a.reviews.admit(key, token, binding, started, a.now())
	return principal, nil
}

// principal checks a reviewed binding against the current Kubernetes objects.
func (a *Authenticator) principal(r *http.Request, binding reviewedBinding) (httpapi.AgentPrincipal, error) {
	podName, podUID := binding.podName, binding.podUID

	serviceAccount, err := a.objects.serviceAccounts.lookup(r.Context(), "serviceaccounts", a.cfg.ServiceAccount, a.client.CoreV1().ServiceAccounts(a.cfg.Namespace).Get)
	if err != nil {
		return httpapi.AgentPrincipal{}, lookupError("ServiceAccount", err)
	}
	if serviceAccount.DeletionTimestamp != nil || string(serviceAccount.UID) != binding.serviceAccountUID {
		return httpapi.AgentPrincipal{}, forbidden("token ServiceAccount UID is not current")
	}

	pod, err := a.objects.pods.lookup(r.Context(), "pods", podName, a.client.CoreV1().Pods(a.cfg.Namespace).Get)
	if err != nil {
		return httpapi.AgentPrincipal{}, lookupError("Pod", err)
	}
	if err := a.tokenPod(pod, podUID); err != nil {
		return httpapi.AgentPrincipal{}, err
	}
	if pod.Status.Phase == corev1.PodPending {
		if pod, err = a.currentPod(r.Context(), pod, podName, podUID); err != nil {
			return httpapi.AgentPrincipal{}, err
		}
	}
	if pod.Status.Phase != corev1.PodRunning && pod.Status.Phase != corev1.PodPending {
		return httpapi.AgentPrincipal{}, forbidden("Pod is not running")
	}
	if pod.Spec.NodeName == "" {
		return httpapi.AgentPrincipal{}, forbidden("Pod is not bound to a node")
	}
	component := pod.Labels["app.kubernetes.io/component"]
	if pod.Labels["app.kubernetes.io/name"] != "kube-neuron" ||
		pod.Labels["app.kubernetes.io/instance"] != a.cfg.InstallationName ||
		!agentComponents[component] ||
		pod.Labels["app.kubernetes.io/managed-by"] != "kubeneuron-operator" {
		return httpapi.AgentPrincipal{}, forbidden("Pod labels do not identify the expected agent")
	}

	// The Pod's controller must be one of the allow-listed agent DaemonSets —
	// the primary, or the detection-only companion under Enabled arming — and
	// the owner UID must match the live object, so a recreated or foreign
	// DaemonSet with a familiar name admits nothing.
	owner := metav1.GetControllerOf(pod)
	if owner == nil || owner.APIVersion != "apps/v1" || owner.Kind != "DaemonSet" ||
		!a.allowedDaemonSet(owner.Name) {
		return httpapi.AgentPrincipal{}, forbidden("Pod is not controlled by an expected agent DaemonSet")
	}
	daemonSet, err := a.objects.daemonSets.lookup(r.Context(), "daemonsets", owner.Name, a.client.AppsV1().DaemonSets(a.cfg.Namespace).Get)
	if err != nil {
		return httpapi.AgentPrincipal{}, lookupError("DaemonSet", err)
	}
	if daemonSet.DeletionTimestamp != nil {
		return httpapi.AgentPrincipal{}, forbidden("agent DaemonSet is terminating")
	}
	if owner.UID != daemonSet.UID {
		return httpapi.AgentPrincipal{}, forbidden("Pod is not controlled by an expected agent DaemonSet")
	}

	node, err := a.objects.nodes.lookup(r.Context(), "nodes", pod.Spec.NodeName, a.client.CoreV1().Nodes().Get)
	if err != nil {
		return httpapi.AgentPrincipal{}, lookupError("Node", err)
	}
	if node.DeletionTimestamp != nil {
		return httpapi.AgentPrincipal{}, forbidden("Node is terminating")
	}
	// Only a token that passes every other check learns that its Pod has not
	// started running yet.
	if pod.Status.Phase == corev1.PodPending {
		return httpapi.AgentPrincipal{}, httpapi.ErrAgentPodPending
	}

	return httpapi.AgentPrincipal{
		Namespace:      a.cfg.Namespace,
		ServiceAccount: a.cfg.ServiceAccount,
		PodName:        pod.Name,
		PodUID:         string(pod.UID),
		NodeName:       node.Name,
		NodeUID:        string(node.UID),
	}, nil
}

// tokenPod checks that pod is the one the token is bound to, not being
// deleted, and runs as the agent ServiceAccount.
func (a *Authenticator) tokenPod(pod *corev1.Pod, podUID string) error {
	if string(pod.UID) != podUID || pod.DeletionTimestamp != nil {
		return forbidden("token Pod UID is not current")
	}
	if pod.Spec.ServiceAccountName != a.cfg.ServiceAccount {
		return forbidden("Pod uses an unexpected ServiceAccount")
	}
	return nil
}

func (a *Authenticator) reviewBinding(r *http.Request, token string) (reviewedBinding, error) {
	return reviewToken(r.Context(), a.client, token, "agent", a.cfg.Audience, a.cfg.Namespace, a.cfg.ServiceAccount)
}

// reviewToken asks the API who token belongs to and returns the Pod binding
// of the expected ServiceAccount. purpose names the audience in errors; the
// token itself never appears in one.
func reviewToken(ctx context.Context, client kubernetes.Interface, token, purpose, audience, namespace, serviceAccount string) (reviewedBinding, error) {
	review, err := client.AuthenticationV1().TokenReviews().Create(ctx, &authenticationv1.TokenReview{
		Spec: authenticationv1.TokenReviewSpec{
			Token:     token,
			Audiences: []string{audience},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		return reviewedBinding{}, unavailable("TokenReview failed", err)
	}
	if !review.Status.Authenticated || !contains(review.Status.Audiences, audience) {
		return reviewedBinding{}, unauthorized("token is not authenticated for the " + purpose + " audience")
	}
	wantUsername := "system:serviceaccount:" + namespace + ":" + serviceAccount
	if review.Status.User.Username != wantUsername {
		return reviewedBinding{}, forbidden("token belongs to an unexpected ServiceAccount")
	}
	podName, ok := singleExtra(review.Status.User.Extra, podNameExtra)
	if !ok {
		return reviewedBinding{}, forbidden("token has no unique Pod name binding")
	}
	podUID, ok := singleExtra(review.Status.User.Extra, podUIDExtra)
	if !ok {
		return reviewedBinding{}, forbidden("token has no unique Pod UID binding")
	}
	return reviewedBinding{serviceAccountUID: review.Status.User.UID, podName: podName, podUID: podUID}, nil
}

func (a *Authenticator) verifyTLSIdentity(r *http.Request) error {
	if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.PeerCertificates) == 0 {
		return unauthorized("verified client certificate is required")
	}
	leaf := r.TLS.PeerCertificates[0]
	now := a.now()
	if leaf.IsCA || now.Before(leaf.NotBefore) || !now.Before(leaf.NotAfter) {
		return forbidden("client certificate is not a current leaf")
	}
	if leaf.NotAfter.Sub(leaf.NotBefore) > a.cfg.MaximumCertPeriod {
		return forbidden("client certificate lifetime exceeds the installation policy")
	}
	if !hasUsage(leaf.ExtKeyUsage, x509.ExtKeyUsageClientAuth) {
		return forbidden("client certificate is not valid for client authentication")
	}
	wantURI := &url.URL{
		Scheme: "spiffe",
		Host:   "kubeneuron.io",
		Path:   "/installation/" + a.cfg.InstallationUID + "/agent",
	}
	if len(leaf.URIs) != 1 || leaf.URIs[0].String() != wantURI.String() {
		return forbidden("client certificate belongs to another installation")
	}
	return nil
}

func bearerToken(r *http.Request) (string, error) {
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return "", unauthorized("exactly one bearer credential is required")
	}
	const prefix = "Bearer "
	if !strings.HasPrefix(values[0], prefix) {
		return "", unauthorized("bearer credential is malformed")
	}
	token := strings.TrimSpace(strings.TrimPrefix(values[0], prefix))
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return "", unauthorized("bearer credential is malformed")
	}
	return token, nil
}

func singleExtra(extra map[string]authenticationv1.ExtraValue, key string) (string, bool) {
	values := extra[key]
	if len(values) != 1 || strings.TrimSpace(values[0]) == "" {
		return "", false
	}
	return values[0], true
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func hasUsage(values []x509.ExtKeyUsage, want x509.ExtKeyUsage) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func lookupError(kind string, err error) error {
	if apierrors.IsNotFound(err) {
		return forbidden(kind + " identity no longer exists")
	}
	return unavailable(kind+" lookup failed", err)
}

type authError struct {
	status int
	msg    string
	cause  error
}

func (e *authError) Error() string {
	if e.cause != nil {
		return e.msg + ": " + e.cause.Error()
	}
	return e.msg
}

func isForbidden(err error) bool {
	var authErr *authError
	return errors.As(err, &authErr) && authErr.status == http.StatusForbidden
}

func (e *authError) Unwrap() error   { return e.cause }
func (e *authError) HTTPStatus() int { return e.status }

func unauthorized(message string) error {
	return &authError{status: http.StatusUnauthorized, msg: message}
}

func forbidden(message string) error {
	return &authError{status: http.StatusForbidden, msg: message}
}

func unavailable(message string, cause error) error {
	return &authError{status: http.StatusServiceUnavailable, msg: message, cause: cause}
}

var _ httpapi.AgentAuthenticator = (*Authenticator)(nil)
