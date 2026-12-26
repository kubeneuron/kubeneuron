// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	corelisters "k8s.io/client-go/listers/core/v1"
	k8stesting "k8s.io/client-go/testing"
)

// staleNodes is a node cache that shows one node.
type staleNodes struct {
	corelisters.NodeLister
	node *corev1.Node
}

func (l staleNodes) List(labels.Selector) ([]*corev1.Node, error) { return []*corev1.Node{l.node}, nil }

// NodesReady gives for each node the answer of NodeReady, from the API server
// and not from the node cache.
func TestNodesReadyAnswersLikeNodeReady(t *testing.T) {
	ctx := context.Background()
	node := func(name string, conditions ...corev1.NodeCondition) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: corev1.NodeStatus{Conditions: conditions}}
	}
	is := func(kind corev1.NodeConditionType, status corev1.ConditionStatus) corev1.NodeCondition {
		return corev1.NodeCondition{Type: kind, Status: status}
	}
	client := fake.NewClientset(
		node("ready", is(corev1.NodeMemoryPressure, corev1.ConditionFalse), is(corev1.NodeReady, corev1.ConditionTrue)),
		node("not-ready", is(corev1.NodeMemoryPressure, corev1.ConditionTrue), is(corev1.NodeReady, corev1.ConditionFalse)),
		node("unknown", is(corev1.NodeReady, corev1.ConditionUnknown)),
		node("no-condition"),
	)
	p := &Platform{client: client}
	var cached corelisters.NodeLister = staleNodes{node: node("not-ready", is(corev1.NodeReady, corev1.ConditionTrue))}
	p.nodeLister.Store(&cached)
	want := map[string]bool{"ready": true, "not-ready": false, "unknown": false, "no-condition": false}
	got, err := p.NodesReady(ctx)
	if err != nil || len(got) != len(want) {
		t.Fatalf("ready = %v, %v, want %v", got, err, want)
	}
	for name, ready := range want {
		one, err := p.NodeReady(ctx, name)
		if answer, ok := got[name]; err != nil || !ok || answer != ready || one != ready {
			t.Fatalf("%s: ready = %v in the list and %v, %v alone, want %v", name, got[name], one, err, ready)
		}
	}

	refused := errors.New("connection refused")
	client.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, refused })
	if got, err := p.NodesReady(ctx); !errors.Is(err, refused) || got != nil {
		t.Fatalf("ready = %v, %v, want the failure", got, err)
	}
}
