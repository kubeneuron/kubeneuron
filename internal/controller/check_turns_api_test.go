// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apitypes "k8s.io/apimachinery/pkg/types"

	"github.com/kubeneuron/kubeneuron/internal/platform/kubernetes"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// repairingCloud is a provider whose own node repair is on for every pool.
type repairingCloud struct {
	cloud.Provider
	clock *passClock
	takes time.Duration

	mu    sync.Mutex
	asked []string
}

func (p *repairingCloud) Name() string { return "repairing-cloud-test" }

func (p *repairingCloud) InstanceID(providerID string) (string, error) {
	return providerID[strings.LastIndex(providerID, "/")+1:], nil
}

func (p *repairingCloud) Capabilities() cloud.Capabilities { return cloud.Capabilities{Replace: true} }

func (p *repairingCloud) RepairPolicy(_ context.Context, node cloud.NodeRef) (cloud.RepairPolicy, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.asked = append(p.asked, node.Identity.Node)
	p.clock.add(p.takes)
	return cloud.RepairPolicy{Mode: cloud.RepairOn, Reason: "the pool repairs its own nodes"}, nil
}

func (p *repairingCloud) OpenRepair(context.Context, cloud.NodeRef) (cloud.RepairObservation, error) {
	return cloud.RepairObservation{}, fmt.Errorf("not expected")
}

func (p *repairingCloud) CheckReplacePermission(context.Context, string) error {
	return fmt.Errorf("not expected")
}

// nodeAPI serves n Ready nodes with the identities of autoCloudPlatform, and
// counts the reads of single nodes.
type nodeAPI struct {
	mu   sync.Mutex
	gets int
}

func (a *nodeAPI) platform(t *testing.T, n int) *kubernetes.Platform {
	t.Helper()
	list := corev1.NodeList{TypeMeta: metav1.TypeMeta{Kind: "NodeList", APIVersion: "v1"}, ListMeta: metav1.ListMeta{ResourceVersion: "5"}}
	byPath := map[string]corev1.Node{}
	for i := range n {
		name := turnNode(i)
		node := corev1.Node{
			TypeMeta:   metav1.TypeMeta{Kind: "Node", APIVersion: "v1"},
			ObjectMeta: metav1.ObjectMeta{Name: name, UID: apitypes.UID("uid-" + name), ResourceVersion: "5", Labels: map[string]string{"pool": "train"}},
			Spec:       corev1.NodeSpec{ProviderID: "aws:///zone/i-" + name},
			Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{BootID: "boot-" + name},
				Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}},
		}
		byPath["/api/v1/nodes/"+name] = node
		list.Items = append(list.Items, node)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if node, ok := byPath[r.URL.Path]; ok && r.Method == http.MethodGet {
			a.mu.Lock()
			a.gets++
			a.mu.Unlock()
			_ = json.NewEncoder(w).Encode(node)
			return
		}
		if r.URL.Path == "/api/v1/nodes" && r.Method == http.MethodGet && r.URL.Query().Get("watch") == "" {
			_ = json.NewEncoder(w).Encode(list)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(metav1.Status{TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
			Status: metav1.StatusFailure, Reason: metav1.StatusReasonNotFound, Code: http.StatusNotFound})
	}))
	t.Cleanup(srv.Close)
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	config := fmt.Sprintf(`{"apiVersion":"v1","kind":"Config","current-context":"a",
"clusters":[{"name":"a","cluster":{"server":%q}}],"users":[{"name":"a","user":{}}],
"contexts":[{"name":"a","context":{"cluster":"a","user":"a"}}]}`, srv.URL)
	if err := os.WriteFile(kubeconfig, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := kubernetes.New(kubeconfig)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// With 500 incidents that wait for the cloud, a pass reads at most as many
// nodes from the Kubernetes API as it has checks in its two seconds, and each
// incident is checked once before any is checked again.
func TestPassReadsOnlyTheNodesItChecks(t *testing.T) {
	const waiting, perPass = 500, 20 // 2 s of checks that take 100 ms
	c, st, ids := waitingIncidents(t, recoverymode.Automatic, waiting, waiting)
	api := &nodeAPI{}
	real := api.platform(t, waiting)
	clock := &passClock{t: time.Now()}
	provider := &repairingCloud{clock: clock, takes: 100 * time.Millisecond}
	real.SetInstanceRecycler(provider)
	c.platform, c.turns.now = real, clock.now
	began := clock.now()
	checked := map[string]int{}
	for pass := range waiting / perPass {
		if d := began.Add(time.Duration(pass) * 10 * time.Second).Sub(clock.now()); d > 0 {
			clock.add(d)
		}
		provider.asked, api.gets = nil, 0
		c.reconcile(context.Background())
		if len(provider.asked) != perPass || api.gets != perPass {
			t.Fatalf("pass %d made %d provider checks and read %d nodes, want %d of each", pass, len(provider.asked), api.gets, perPass)
		}
		for _, node := range provider.asked {
			checked[node]++
		}
	}
	for i, id := range ids {
		if n := checked[turnNode(i)]; n != 1 {
			t.Errorf("node %s was checked %d times, want once", turnNode(i), n)
		}
		if got := shownHold(t, st, id); !strings.Contains(got, "the pool repairs its own nodes") {
			t.Errorf("incident %s shows %q, want the provider's reason", id, got)
		}
	}
}
