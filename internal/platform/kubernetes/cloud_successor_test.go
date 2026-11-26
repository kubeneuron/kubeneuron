// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/kubeneuron/kubeneuron/internal/cloud/poolmarker"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// The cloud and the node spell the successor's providerID in different
// case: AKS lowercases the node resource group, ARM does not.
func TestSuccessorNodeMatchesTheProviderIDInAnyCase(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "aks-gpu-12345678-vmss000003", UID: "uid-3"},
		Spec:       corev1.NodeSpec{ProviderID: "azure:///subscriptions/s/resourceGroups/mc_ml_training_eastus/providers/Microsoft.Compute/virtualMachineScaleSets/aks-gpu-12345678-vmss/virtualMachines/3"},
		Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}},
	}
	p := &Platform{client: fake.NewSimpleClientset(node)}
	got, err := p.SuccessorNode(context.Background(),
		"azure:///subscriptions/s/resourceGroups/MC_ml_training_eastus/providers/Microsoft.Compute/virtualMachineScaleSets/aks-gpu-12345678-vmss/virtualMachines/3")
	if err != nil || !got.Found || got.Name != node.Name || !got.Ready {
		t.Fatalf("SuccessorNode = %+v, %v; want %s found and Ready", got, err, node.Name)
	}
}

// PoolNodes returns the nodes of one pool, read the same way a successor is.
func TestPoolNodesReadsOnePool(t *testing.T) {
	created := metav1.Now()
	member := func(name, pool string) *corev1.Node {
		return &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name), CreationTimestamp: created,
				Labels: map[string]string{"eks.amazonaws.com/nodegroup": pool}},
			Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}},
		}
	}
	p := &Platform{client: fake.NewSimpleClientset(member("a", "train"), member("b", "infer"), member("c", "train"))}
	got, err := p.PoolNodes(context.Background(), "eks.amazonaws.com/nodegroup", "train")
	if err != nil || len(got) != 2 {
		t.Fatalf("PoolNodes = %+v, %v; want a and c", got, err)
	}
	for _, n := range got {
		if n.Name == "b" || !n.Found || !n.Ready || n.UID != "uid-"+n.Name || !n.CreatedAt.Equal(created.Time) {
			t.Fatalf("PoolNodes returned %+v", n)
		}
	}
	if got, err := p.PoolNodes(context.Background(), "eks.amazonaws.com/nodegroup", ""); err != nil || got != nil {
		t.Fatalf("PoolNodes without a pool = %+v, %v; want none", got, err)
	}
}

type markingRecycler struct {
	fakeRecycler
	asked string
}

func (r *markingRecycler) PoolMarkers(_ context.Context, id string) ([]poolmarker.Marker, error) {
	r.asked = id
	return []poolmarker.Marker{{Pool: "gpu", Tag: "kubeneuron-successor", Value: "kn-0123456789abcdef:3"}}, nil
}

// Only a provider that implements poolmarker.Reader marks its pools and is
// asked for their markers.
func TestOnlyAProviderThatMarksPoolsIsAsked(t *testing.T) {
	pin := cloud.NodeIdentity{Node: "worker", NodeUID: "uid-old", ProviderID: "cloud:///zone/i-old", InstanceID: "i-old", BootID: "boot-old"}
	for _, p := range []*Platform{{}, {recycler: &fakeRecycler{}}} {
		if markers, err := p.PoolMarkers(context.Background(), pin); p.MarksPools() || markers != nil || err != nil {
			t.Fatalf("a provider without markers: marks %v, markers %+v, %v", p.MarksPools(), markers, err)
		}
	}
	rec := &markingRecycler{}
	p := &Platform{recycler: rec}
	markers, err := p.PoolMarkers(context.Background(), pin)
	if !p.MarksPools() || len(markers) != 1 || err != nil || rec.asked != "i-old" {
		t.Fatalf("a provider with markers: marks %v, markers %+v, %v, asked %q", p.MarksPools(), markers, err, rec.asked)
	}
}
