// SPDX-License-Identifier: Apache-2.0

package agentauth

import (
	"context"
	"crypto/sha256"
	"fmt"
	"log/slog"
	"net/netip"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/lru"
)

// PeerConfig is the identity a PostgreSQL standby controller must prove to
// the leader before the leader accepts the client connections it carries.
type PeerConfig struct {
	Audience         string
	Namespace        string
	ServiceAccount   string
	InstallationName string
}

// PeerAuthenticator checks the projected ServiceAccount token a standby
// controller presents on the leader's pair port. It shares the agents'
// TokenReview path and cache: a cached review is reused only while the Pod
// it names is still current, running, one of this installation's
// controllers, and the source of the connection.
type PeerAuthenticator struct {
	reviews         positiveReviews
	pods            objectReader[*corev1.Pod]
	serviceAccounts objectReader[*corev1.ServiceAccount]
	client          kubernetes.Interface
	cfg             PeerConfig
	now             func() time.Time
}

// NewPeer builds a fail-closed pair peer authenticator.
func NewPeer(client kubernetes.Interface, cfg PeerConfig) (*PeerAuthenticator, error) {
	if client == nil {
		return nil, fmt.Errorf("kubernetes client is required")
	}
	for name, value := range map[string]string{
		"audience":          cfg.Audience,
		"namespace":         cfg.Namespace,
		"service account":   cfg.ServiceAccount,
		"installation name": cfg.InstallationName,
	} {
		if strings.TrimSpace(value) == "" {
			return nil, fmt.Errorf("%s is required", name)
		}
	}
	return &PeerAuthenticator{reviews: positiveReviews{entries: lru.New(64)}, client: client, cfg: cfg, now: time.Now}, nil
}

// Peer returns the pair peer authenticator for the controllers of the
// installation a serves, in the same namespace. It shares a's TokenReview
// cache and its Pod and ServiceAccount caches, so call it after
// a.StartObjectCaches.
func (a *Authenticator) Peer(cfg PeerConfig) (*PeerAuthenticator, error) {
	if cfg.Namespace != a.cfg.Namespace {
		return nil, fmt.Errorf("pair peers are in namespace %q, agents in %q", cfg.Namespace, a.cfg.Namespace)
	}
	peer, err := NewPeer(a.client, cfg)
	if err != nil {
		return nil, err
	}
	peer.reviews = a.reviews
	peer.pods = a.objects.pods
	peer.serviceAccounts = a.objects.serviceAccounts
	return peer, nil
}

// StartObjectCaches starts the Pod and ServiceAccount informers of the
// installation namespace. Until they have synced, lookups read live.
func (a *PeerAuthenticator) StartObjectCaches(ctx context.Context, log *slog.Logger) {
	ns := a.cfg.Namespace
	factory := informers.NewSharedInformerFactoryWithOptions(a.client, 0, informers.WithNamespace(ns))
	pods := factory.Core().V1().Pods()
	accounts := factory.Core().V1().ServiceAccounts()
	a.pods = objectReader[*corev1.Pod]{pods.Informer().HasSynced, pods.Lister().Pods(ns).Get}
	a.serviceAccounts = objectReader[*corev1.ServiceAccount]{accounts.Informer().HasSynced, accounts.Lister().ServiceAccounts(ns).Get}
	factory.Start(ctx.Done())
	go warnUnsynced(ctx, map[string]cache.InformerSynced{"pods": a.pods.synced, "serviceaccounts": a.serviceAccounts.synced}, log, 30*time.Second)
	wait, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cache.WaitForCacheSync(wait.Done(), a.pods.synced, a.serviceAccounts.synced)
}

// AuthenticatePeer returns the name of the controller Pod that token binds,
// when that Pod is the one the connection comes from. Errors never contain
// the token.
func (a *PeerAuthenticator) AuthenticatePeer(ctx context.Context, token string, source netip.Addr) (string, error) {
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return "", unauthorized("peer token is malformed")
	}
	started := a.now()
	key := reviewKey{tokenDigest: sha256.Sum256([]byte(token)), audience: a.cfg.Audience}
	if binding, hit := a.reviews.get(key, started); hit {
		name, err := a.peer(ctx, binding, source)
		if !isForbidden(err) {
			return name, err
		}
		a.reviews.remove(key)
	}
	binding, err := reviewToken(ctx, a.client, token, "controller pair", a.cfg.Audience, a.cfg.Namespace, a.cfg.ServiceAccount)
	if err != nil {
		return "", err
	}
	name, err := a.peer(ctx, binding, source)
	if err != nil {
		return "", err
	}
	a.reviews.admit(key, token, binding, started, a.now())
	return name, nil
}

// peer checks a reviewed binding against the current Pod and the address the
// connection comes from.
func (a *PeerAuthenticator) peer(ctx context.Context, binding reviewedBinding, source netip.Addr) (string, error) {
	serviceAccount, err := a.serviceAccounts.lookup(ctx, "serviceaccounts", a.cfg.ServiceAccount, a.client.CoreV1().ServiceAccounts(a.cfg.Namespace).Get)
	if err != nil {
		return "", lookupError("ServiceAccount", err)
	}
	if serviceAccount.DeletionTimestamp != nil || string(serviceAccount.UID) != binding.serviceAccountUID {
		return "", forbidden("token ServiceAccount UID is not current")
	}
	pod, err := a.pods.lookup(ctx, "pods", binding.podName, a.client.CoreV1().Pods(a.cfg.Namespace).Get)
	if err != nil {
		return "", lookupError("Pod", err)
	}
	if string(pod.UID) != binding.podUID || pod.DeletionTimestamp != nil {
		return "", forbidden("token Pod UID is not current")
	}
	if pod.Spec.ServiceAccountName != a.cfg.ServiceAccount {
		return "", forbidden("Pod uses an unexpected ServiceAccount")
	}
	if pod.Status.Phase != corev1.PodRunning {
		return "", forbidden("Pod is not running")
	}
	if pod.Labels["app.kubernetes.io/name"] != "kube-neuron" ||
		pod.Labels["app.kubernetes.io/instance"] != a.cfg.InstallationName ||
		pod.Labels["app.kubernetes.io/component"] != "controller" ||
		pod.Labels["app.kubernetes.io/managed-by"] != "kubeneuron-operator" {
		return "", forbidden("Pod labels do not identify a controller of this installation")
	}
	if owner := metav1.GetControllerOf(pod); owner == nil || owner.APIVersion != "apps/v1" || owner.Kind != "ReplicaSet" {
		return "", forbidden("Pod is not controlled by a ReplicaSet")
	}
	if !podHasIP(pod, source) {
		return "", forbidden("connection does not come from the Pod the token is bound to")
	}
	return pod.Name, nil
}

func podHasIP(pod *corev1.Pod, source netip.Addr) bool {
	source = source.Unmap()
	for _, ip := range pod.Status.PodIPs {
		if addr, err := netip.ParseAddr(ip.IP); err == nil && addr.Unmap() == source {
			return true
		}
	}
	if addr, err := netip.ParseAddr(pod.Status.PodIP); err == nil && addr.Unmap() == source {
		return true
	}
	return false
}
