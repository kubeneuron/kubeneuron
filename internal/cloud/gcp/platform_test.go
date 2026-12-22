// SPDX-License-Identifier: Apache-2.0

package gcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/platform/kubernetes"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// apiServer is a Kubernetes API that serves one Node, which a test may
// change.
type apiServer struct {
	mu   sync.Mutex
	node corev1.Node
}

func (s *apiServer) setUID(uid types.UID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.node.UID = uid
}

func (s *apiServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.Method != http.MethodGet || r.URL.Path != "/api/v1/nodes/"+s.node.Name {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.node)
}

// kubePlatform is the Kubernetes platform, as the controller builds it,
// against api.
func kubePlatform(t *testing.T, api http.Handler) *kubernetes.Platform {
	t.Helper()
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	path := filepath.Join(t.TempDir(), "kubeconfig")
	config := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: test
  cluster:
    server: %s
users:
- name: test
contexts:
- name: test
  context:
    cluster: test
    user: test
current-context: test
`, srv.URL)
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	// Not the cluster the test may run in.
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	plat, err := kubernetes.New(path)
	if err != nil {
		t.Fatal(err)
	}
	return plat
}

// On a node pool under the cluster autoscaler, the Kubernetes platform takes
// this provider's delete with intent. The record comes once, before the
// delete, for the instance of the pinned Node, whose name and UID the
// controller keeps with it. The instance reads as the original machine only
// while the Node keeps that UID and the instance is a running member of its
// pool, and as nothing once the delete runs.
func TestPlatformRecordsTheDeleteFromAnAutoscaledPool(t *testing.T) {
	f := autoscaled(3)
	name := testName(testZone, 1)
	api := &apiServer{node: readyNode(1)}
	plat := kubePlatform(t, api)
	plat.SetInstanceRecycler(testProvider(f))
	if !plat.SupportsDeleteIntent() {
		t.Fatal("the platform does not take this provider's delete with intent")
	}
	ctx := t.Context()
	ref, err := plat.CloudNode(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	pin := ref.Identity
	if pin.Node != name || pin.NodeUID != "uid-1" || pin.InstanceID != testInstance(1) {
		t.Fatalf("pinned %+v", pin)
	}
	if got, err := plat.ObservePinnedDelete(ctx, pin, testPool, name); err != nil || got != removefirst.Listed {
		t.Fatalf("before the delete: %q, %v", got, err)
	}
	api.setUID("uid-2")
	if got, err := plat.ObservePinnedDelete(ctx, pin, testPool, name); err != nil || got != removefirst.IdentityChanged {
		t.Fatalf("another Node of the name: %q, %v", got, err)
	}
	api.setUID("uid-1")
	_, err = plat.ReplacePinnedNodeWithIntent(ctx, pin, func(pool, machine, successor string) error {
		f.calls = append(f.calls, "record "+pool+" "+machine+" "+successor)
		return nil
	})
	want := []string{"record " + testPool + " " + name + " ", "delete " + testZone + " " + name}
	if err != nil || !slices.Equal(f.calls, want) {
		t.Fatalf("%v, calls %q; want %q", err, f.calls, want)
	}
	if got, err := plat.ObservePinnedDelete(ctx, pin, testPool, name); err != nil || got != removefirst.Deleted {
		t.Fatalf("after the delete: %q, %v", got, err)
	}
}

// readyNode is the Ready Node of instance i, with UID uid-1.
func readyNode(i int) corev1.Node {
	return corev1.Node{
		TypeMeta:   metav1.TypeMeta{Kind: "Node", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{Name: testName(testZone, i), UID: "uid-1"},
		Spec:       corev1.NodeSpec{ProviderID: "gce://" + testInstance(i)},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
			NodeInfo:   corev1.NodeSystemInfo{BootID: "boot-1"},
		},
	}
}

// The Kubernetes platform does not allow the replacement while the
// instance's group acts on it, as the cluster autoscaler has it delete a
// node it no longer needs, for the same reason it does not while a GKE
// operation runs on the pool: whether the cloud repairs the node cannot be
// excluded. The controller holds the step on that answer; a delete with
// intent asked meanwhile records nothing and deletes nothing.
func TestPlatformHoldsWhileThePoolOrTheGroupActs(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(*fakeGKE)
		reason string
	}{
		{"a GKE operation on the pool", func(f *fakeGKE) { f.addOp("UPGRADE_NODES", "RUNNING", poolLink(testPool)) }, "has GKE operation"},
		{"its group deleting the instance", func(f *fakeGKE) { f.groups[0].members[1].Action = "DELETING" }, "its instance group is acting on instance " + testName(testZone, 1) + " (DELETING)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := autoscaled(3)
			plat := kubePlatform(t, &apiServer{node: readyNode(1)})
			plat.SetInstanceRecycler(testProvider(f))
			ctx := t.Context()
			ref, err := plat.CloudNode(ctx, testName(testZone, 1))
			if err != nil {
				t.Fatal(err)
			}
			pin := ref.Identity
			if v, err := plat.RecoveryEligibility(ctx, pin); err != nil || !v.ReplaceAllowed {
				t.Fatalf("quiet pool: %+v, %v", v, err)
			}
			tc.setup(f)
			v, err := plat.RecoveryEligibility(ctx, pin)
			if err != nil || v.ReplaceAllowed || !strings.Contains(v.Reason, "cannot be excluded: ") || !strings.Contains(v.Reason, tc.reason) {
				t.Fatalf("%+v, %v; want the replacement not allowed: %s", v, err, tc.reason)
			}
			recorded := 0
			if _, err := plat.ReplacePinnedNodeWithIntent(ctx, pin, func(string, string, string) error { recorded++; return nil }); err == nil || recorded != 0 || len(f.calls) != 0 {
				t.Fatalf("delete with intent: %v, recorded %d, calls %q", err, recorded, f.calls)
			}
		})
	}
}

// A pool that changes while the delete of the old instance is being recorded,
// after the platform found the instance replaceable, or that is not read after
// the record: no delete is sent, and none is told as sent.
func TestPlatformAddFirstPoolChangesWhileTheDeleteIsRecorded(t *testing.T) {
	for name, tc := range map[string]struct {
		member int
		action string
		target int32
		unread bool
		calls  int
		unsent bool
	}{
		"nothing":                                {1, "NONE", 4, false, 1, false},
		"old instance deleted":                   {1, "DELETING", 3, false, 0, true},
		"old instance abandoned":                 {1, "ABANDONING", 3, false, 0, true},
		"other instance deleted":                 {2, "DELETING", 3, false, 0, true},
		"successor being stopped":                {3, "STOPPING", 4, false, 0, true},
		"successor being replaced":               {3, "RECREATING", 4, false, 0, true},
		"successor gone":                         {3, "", 3, false, 0, true},
		"successor gone, group not read":         {3, "", 3, true, 0, true},
		"other instance deleted, group not read": {2, "DELETING", 3, true, 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeGKE(3)
			s := created(t, testProvider(f))
			plat := kubePlatform(t, &apiServer{node: readyNode(1)})
			plat.SetInstanceRecycler(testProvider(f))
			ref, err := plat.CloudNode(t.Context(), testName(testZone, 1))
			if err != nil {
				t.Fatal(err)
			}
			f.calls = nil
			recorded, sent := 0, 0
			err = plat.ReplacePinnedNodeWithSuccessorIntents(t.Context(), ref.Identity, s, func() error {
				recorded++
				g := f.groups[0]
				i := slices.IndexFunc(g.members, func(m member) bool { return m.Name == testName(testZone, tc.member) })
				if g.members[i].Action, g.target = tc.action, tc.target; tc.action == "" {
					g.members = slices.Delete(g.members, i, i+1)
				}
				if tc.unread {
					f.groupErr = errors.New("backend error")
				}
				return nil
			}, addfirst.Intents{Sent: func() { sent++ }})
			if recorded != 1 || len(f.calls) != tc.calls || sent != tc.calls || (err == nil) != (tc.calls == 1) || errors.Is(err, addfirst.ErrDeleteUnsent) != tc.unsent {
				t.Fatalf("%v, recorded %d, told sent %d, calls %q; want %d", err, recorded, sent, f.calls, tc.calls)
			}
		})
	}
}

// Add-first on a fixed-size pool, through the Kubernetes platform. Once the
// successor is created, its group may still act on it, as Compute Engine
// does while it creates and verifies a new instance. Only the pinned
// instance is asked about, and its group does not act on it: the old
// instance is replaced, and only it is deleted.
func TestPlatformAddFirstWhileTheGroupStillActsOnTheSuccessor(t *testing.T) {
	for _, action := range []string{"CREATING", "VERIFYING"} {
		t.Run(action, func(t *testing.T) {
			f := newFakeGKE(3)
			plat := kubePlatform(t, &apiServer{node: readyNode(1)})
			plat.SetInstanceRecycler(testProvider(f))
			ctx := t.Context()
			ref, err := plat.CloudNode(ctx, testName(testZone, 1))
			if err != nil {
				t.Fatal(err)
			}
			pin := ref.Identity
			s := newOperation()
			for i := 0; s.Phase != cloud.SuccessorCreated; i++ {
				if i == 3 {
					t.Fatalf("phase %q after three steps", s.Phase)
				}
				if s, err = plat.PrepareSuccessor(ctx, pin, s); err != nil {
					t.Fatalf("prepare: %v", err)
				}
				if s.UnrequestedPlan() {
					s.RequestedAt = fakeStartTime
				}
			}
			members := f.groups[0].members
			if successor := members[len(members)-1]; "gce://"+testProject+"/"+testZone+"/"+successor.Name != s.ProviderID {
				t.Fatalf("the last member %q is not the successor %q", successor.Name, s.ProviderID)
			}
			members[len(members)-1].Action = action
			if v, err := plat.RecoveryEligibility(ctx, pin); err != nil || !v.ReplaceAllowed {
				t.Fatalf("%+v, %v; want the old instance replaceable", v, err)
			}
			f.calls = nil
			if err := plat.ReplacePinnedNodeWithSuccessor(ctx, pin, s); err != nil || !slices.Equal(f.calls, []string{"delete " + testZone + " " + testName(testZone, 1)}) {
				t.Fatalf("%v, calls %q", err, f.calls)
			}
		})
	}
}
