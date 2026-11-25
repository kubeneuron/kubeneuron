// SPDX-License-Identifier: Apache-2.0

package agentauth

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/netip"
	"strings"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

const (
	peerAudience       = "kubeneuron-controller-pair"
	peerServiceAccount = "fleet-controller"
)

var peerNow = time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)

// peerToken is a JWT-shaped token: the review reactor decides who it is, and
// the cache reads only its exp claim.
func peerToken(name string, exp time.Time) string {
	claims := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"sub":%q,"exp":%d}`, name, exp.Unix())))
	return "eyJhbGciOiJSUzI1NiJ9." + claims + ".c2lnbmF0dXJl-" + name
}

func controllerPeerPod(name, uid, ip string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: testNamespace, UID: k8stypes.UID(uid),
			Labels: map[string]string{
				"app.kubernetes.io/name":       "kube-neuron",
				"app.kubernetes.io/instance":   testInstallation,
				"app.kubernetes.io/component":  "controller",
				"app.kubernetes.io/managed-by": "kubeneuron-operator",
			},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "fleet-controller-5d4f", UID: "rs-uid", Controller: ptrTo(true)}},
		},
		Spec:   corev1.PodSpec{ServiceAccountName: peerServiceAccount, NodeName: "node-a"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: ip, PodIPs: []corev1.PodIP{{IP: ip}}},
	}
}

func ptrTo[T any](v T) *T { return &v }

type peerReview struct {
	username, podName, podUID string
	audiences                 []string
	authenticated             bool
}

type peerFixture struct {
	auth    *PeerAuthenticator
	client  *fake.Clientset
	reviews map[string]peerReview
	calls   int
}

func newPeerFixture(t *testing.T, pods ...*corev1.Pod) *peerFixture {
	t.Helper()
	objects := []runtime.Object{&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: peerServiceAccount, Namespace: testNamespace, UID: "sa-uid"}}}
	for _, pod := range pods {
		objects = append(objects, pod)
	}
	f := &peerFixture{client: fake.NewClientset(objects...), reviews: map[string]peerReview{}}
	f.client.PrependReactor("create", "tokenreviews", func(action clienttesting.Action) (bool, runtime.Object, error) {
		f.calls++
		review := action.(clienttesting.CreateAction).GetObject().(*authenticationv1.TokenReview)
		want, ok := f.reviews[review.Spec.Token]
		if !ok || !want.authenticated {
			return true, &authenticationv1.TokenReview{}, nil
		}
		audiences := want.audiences
		if audiences == nil {
			audiences = review.Spec.Audiences
		}
		return true, &authenticationv1.TokenReview{Status: authenticationv1.TokenReviewStatus{
			Authenticated: true,
			Audiences:     audiences,
			User: authenticationv1.UserInfo{
				Username: want.username,
				UID:      "sa-uid",
				Extra: map[string]authenticationv1.ExtraValue{
					podNameExtra: {want.podName},
					podUIDExtra:  {want.podUID},
				},
			},
		}}, nil
	})
	auth, err := NewPeer(f.client, PeerConfig{Audience: peerAudience, Namespace: testNamespace, ServiceAccount: peerServiceAccount, InstallationName: testInstallation})
	if err != nil {
		t.Fatal(err)
	}
	auth.now = func() time.Time { return peerNow }
	f.auth = auth
	return f
}

func (f *peerFixture) issue(token, podName, podUID string) {
	f.reviews[token] = peerReview{
		username: "system:serviceaccount:" + testNamespace + ":" + peerServiceAccount,
		podName:  podName, podUID: podUID, authenticated: true,
	}
}

func TestPeerTokensOfBothPodsAreAccepted(t *testing.T) {
	f := newPeerFixture(t, controllerPeerPod("fleet-controller-a", "uid-a", "10.0.0.7"), controllerPeerPod("fleet-controller-b", "uid-b", "10.0.0.8"))
	// Each Pod has its own token, issued and refreshed by its kubelet at
	// different times: nothing is shared that could drift apart.
	older, newer := peerToken("a", peerNow.Add(10*time.Minute)), peerToken("b", peerNow.Add(time.Hour))
	f.issue(older, "fleet-controller-a", "uid-a")
	f.issue(newer, "fleet-controller-b", "uid-b")
	for token, want := range map[string]struct {
		name string
		ip   string
	}{older: {"fleet-controller-a", "10.0.0.7"}, newer: {"fleet-controller-b", "10.0.0.8"}} {
		name, err := f.auth.AuthenticatePeer(context.Background(), token, netip.MustParseAddr(want.ip))
		if err != nil || name != want.name {
			t.Fatalf("%s: %q, %v", want.name, name, err)
		}
	}
}

func TestPeerRefused(t *testing.T) {
	pod := controllerPeerPod("fleet-controller-b", "uid-b", "10.0.0.8")
	agent := controllerPeerPod("fleet-agent-x", "uid-x", "10.0.0.9")
	agent.Labels["app.kubernetes.io/component"] = "agent"
	other := controllerPeerPod("other-controller-b", "uid-o", "10.0.0.10")
	other.Labels["app.kubernetes.io/instance"] = "other"
	token := peerToken("b", peerNow.Add(time.Hour))
	for _, tc := range []struct {
		name   string
		setup  func(*peerFixture)
		source string
		want   string
	}{{
		name: "token of another ServiceAccount",
		setup: func(f *peerFixture) {
			f.reviews[token] = peerReview{username: "system:serviceaccount:" + testNamespace + ":fleet-agent", podName: pod.Name, podUID: "uid-b", authenticated: true}
		},
		source: "10.0.0.8", want: "unexpected ServiceAccount",
	}, {
		name:   "Pod UID not of the pair",
		setup:  func(f *peerFixture) { f.issue(token, pod.Name, "uid-gone") },
		source: "10.0.0.8", want: "Pod UID is not current",
	}, {
		name: "another audience",
		setup: func(f *peerFixture) {
			f.issue(token, pod.Name, "uid-b")
			r := f.reviews[token]
			r.audiences = []string{"kubeneuron-controller"}
			f.reviews[token] = r
		},
		source: "10.0.0.8", want: "not authenticated for the controller pair audience",
	}, {
		name:   "expired or unknown token",
		setup:  func(*peerFixture) {},
		source: "10.0.0.8", want: "not authenticated",
	}, {
		name:   "valid token from another address",
		setup:  func(f *peerFixture) { f.issue(token, pod.Name, "uid-b") },
		source: "10.0.0.66", want: "does not come from the Pod",
	}, {
		name:   "agent Pod",
		setup:  func(f *peerFixture) { f.issue(token, agent.Name, "uid-x") },
		source: "10.0.0.9", want: "do not identify a controller",
	}, {
		name:   "controller of another installation",
		setup:  func(f *peerFixture) { f.issue(token, other.Name, "uid-o") },
		source: "10.0.0.10", want: "do not identify a controller",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPeerFixture(t, pod, agent, other)
			tc.setup(f)
			_, err := f.auth.AuthenticatePeer(context.Background(), token, netip.MustParseAddr(tc.source))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if strings.Contains(err.Error(), token) || strings.Contains(err.Error(), "c2lnbmF0dXJl") {
				t.Fatalf("error text carries the token: %v", err)
			}
		})
	}
}

func TestPeerReviewCacheIsDroppedWhenThePodNoLongerMatches(t *testing.T) {
	pod := controllerPeerPod("fleet-controller-b", "uid-b", "10.0.0.8")
	f := newPeerFixture(t, pod)
	token := peerToken("b", peerNow.Add(time.Hour))
	f.issue(token, pod.Name, "uid-b")
	ctx := context.Background()
	for range 3 {
		if _, err := f.auth.AuthenticatePeer(ctx, token, netip.MustParseAddr("10.0.0.8")); err != nil {
			t.Fatal(err)
		}
	}
	if f.calls != 1 {
		t.Fatalf("TokenReview calls = %d, want 1 while the review is cached", f.calls)
	}
	// The Pod is recreated under the same name: the cached review names the
	// old UID, so the cache entry goes and the API is asked again.
	replaced := controllerPeerPod("fleet-controller-b", "uid-b2", "10.0.0.8")
	if _, err := f.client.CoreV1().Pods(testNamespace).Update(ctx, replaced, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.auth.AuthenticatePeer(ctx, token, netip.MustParseAddr("10.0.0.8")); err == nil {
		t.Fatal("token bound to the old Pod UID accepted")
	}
	if f.calls != 2 {
		t.Fatalf("TokenReview calls = %d, want 2 after the cached binding stopped matching", f.calls)
	}
	// The cache lifetime is the agents' one, not the token's exp.
	f.issue(token, pod.Name, "uid-b2")
	if _, err := f.auth.AuthenticatePeer(ctx, token, netip.MustParseAddr("10.0.0.8")); err != nil {
		t.Fatal(err)
	}
	f.auth.now = func() time.Time { return peerNow.Add(positiveReviewTTL + time.Second) }
	if _, err := f.auth.AuthenticatePeer(ctx, token, netip.MustParseAddr("10.0.0.8")); err != nil {
		t.Fatal(err)
	}
	if f.calls != 4 {
		t.Fatalf("TokenReview calls = %d, want 4: one review per cache lifetime", f.calls)
	}
}

func TestPeerTokenMalformed(t *testing.T) {
	f := newPeerFixture(t)
	for _, token := range []string{"", "a b", "a\nb"} {
		if _, err := f.auth.AuthenticatePeer(context.Background(), token, netip.MustParseAddr("10.0.0.8")); err == nil || f.calls != 0 {
			t.Fatalf("token %q: err %v, %d reviews", token, err, f.calls)
		}
	}
}

func TestPeerSharesTheAgentAuthenticatorCaches(t *testing.T) {
	client := fake.NewClientset()
	agents, err := New(client, Config{Audience: "kubeneuron-controller", Namespace: testNamespace, ServiceAccount: "fleet-agent", AgentDaemonSets: []string{"fleet-agent"}, InstallationName: testInstallation, InstallationUID: "uid"})
	if err != nil {
		t.Fatal(err)
	}
	peer, err := agents.Peer(PeerConfig{Audience: peerAudience, Namespace: testNamespace, ServiceAccount: peerServiceAccount, InstallationName: testInstallation})
	if err != nil {
		t.Fatal(err)
	}
	if peer.reviews.entries != agents.reviews.entries {
		t.Fatal("peer has a TokenReview cache of its own")
	}
	if _, err := agents.Peer(PeerConfig{Audience: peerAudience, Namespace: "elsewhere", ServiceAccount: peerServiceAccount, InstallationName: testInstallation}); err == nil {
		t.Fatal("peer in another namespace than the agents accepted")
	}
}
