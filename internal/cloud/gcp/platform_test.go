// SPDX-License-Identifier: Apache-2.0

package gcp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/platform/kubernetes"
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
	api := &apiServer{node: corev1.Node{
		TypeMeta:   metav1.TypeMeta{Kind: "Node", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: "uid-1"},
		Spec:       corev1.NodeSpec{ProviderID: "gce://" + testInstance(1)},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
			NodeInfo:   corev1.NodeSystemInfo{BootID: "boot-1"},
		},
	}}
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
	if got, err := plat.ObservePinnedDelete(ctx, pin, testPool, name); err != nil || got != removefirst.Unknown {
		t.Fatalf("after the delete: %q, %v", got, err)
	}
}
