// SPDX-License-Identifier: Apache-2.0

package aws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/platform/kubernetes"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// nodeServer is a Kubernetes API that serves one Node.
type nodeServer struct{ node corev1.Node }

func (s *nodeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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

// unconfirmedOutsideAGroup is the reason recorded for a node outside an EKS
// managed node group, as the operations guide quotes it.
const unconfirmedOutsideAGroup = "KubeNeuron could not confirm that EKS is not repairing the node's EKS node group: EKS, Auto Scaling or EC2 did not confirm the node's group and state. KubeNeuron checks again in about a minute, or later when checks for other incidents come first."

// Stop/start recycle is disabled on AWS for every node. The provider the
// controller builds, with or without an interruption queue, declares no
// reinitialization in place, so the Kubernetes platform refuses a recycle
// before it calls EC2, whatever the instance's Auto Scaling membership. Only
// a member of an Auto Scaling group is refused at admission as well, before
// approval. Outside an EKS managed node group the provider cannot confirm that
// EKS is not repairing the node, so it does not allow a replacement either.
func TestNoAWSNodeIsStoppedForARecycle(t *testing.T) {
	for _, tc := range []struct {
		name   string
		labels map[string]string
		// group is the instance's Auto Scaling group tag, if any.
		group   string
		managed bool
	}{
		{"EKS managed node group", map[string]string{eksNodegroupLabel: "gpu"}, "workers", true},
		{"managed node group label, instance not tagged", map[string]string{eksNodegroupLabel: "gpu"}, "", true},
		{"Karpenter", map[string]string{"karpenter.sh/nodepool": "gpu"}, "", false},
		{"self-managed Auto Scaling group", nil, "self-managed", false},
	} {
		for _, queue := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/queue %t", tc.name, queue), func(t *testing.T) {
				// A recycle that reached EC2 would wait for a new boot.
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				plat := kubePlatform(t, &nodeServer{node: corev1.Node{
					ObjectMeta: metav1.ObjectMeta{Name: "n", UID: "uid", Labels: tc.labels},
					Spec:       corev1.NodeSpec{ProviderID: "aws:///az/i-pinned"},
					Status: corev1.NodeStatus{
						NodeInfo:   corev1.NodeSystemInfo{BootID: "boot"},
						Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
					},
				}})
				reader, _, _ := repairFixture(t, nil, "")
				api := &permissionEC2{t: t, response: fmt.Errorf("request: %w", &smithy.GenericAPIError{Code: "DryRunOperation"})}
				api.instanceID, api.asgName = "i-pinned", tc.group
				api.states = []ec2types.InstanceStateName{ec2types.InstanceStateNameRunning}
				var provider platform.InstanceRecycler = &managedProvider{Recycler: NewWithAPI(api), repairReader: &reader}
				if queue {
					provider = &queueProvider{managedProvider: provider.(*managedProvider)}
				}
				plat.SetInstanceRecycler(provider)
				ref, err := plat.CloudNode(ctx, "n")
				if err != nil {
					t.Fatal(err)
				}

				v, err := plat.RecoveryEligibility(ctx, ref.Identity)
				var hold *cloud.RecoveryHold
				if tc.managed && (err != nil || !v.ReplaceAllowed) || !tc.managed && (!errors.As(err, &hold) || hold.Code != cloud.HoldUnconfirmed || v.ReplaceAllowed) {
					t.Fatalf("eligibility %+v, error %v", v, err)
				}
				if !tc.managed && v.Reason != unconfirmedOutsideAGroup {
					t.Fatalf("reason %q", v.Reason)
				}
				if v.RecycleAllowed {
					t.Fatalf("recycle allowed: %+v", v)
				}
				if err := plat.CheckRecycleNode(ctx, "n"); errors.Is(err, cloud.ErrRecycleNotViable) != (tc.group != "") {
					t.Fatalf("admission verdict %v", err)
				}
				if _, err := plat.RecyclePinnedNodeVerified(ctx, ref.Identity); err == nil {
					t.Fatal("recycle accepted")
				}
				if api.stopCalls != 0 || api.startCalls != 0 {
					t.Fatalf("EC2 stop %d, start %d", api.stopCalls, api.startCalls)
				}
			})
		}
	}
}
