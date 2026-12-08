// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"maps"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/kubeneuron/kubeneuron/internal/platform"
)

// requireNoCordonRecord fails when any annotation KubeNeuron writes for a
// cordon is still on the node.
func requireNoCordonRecord(t *testing.T, node *corev1.Node) {
	t.Helper()
	for _, ann := range cordonAnnotations {
		if _, left := node.Annotations[ann]; left {
			t.Errorf("annotation %s left on the node", ann)
		}
	}
}

// After a human uncordons a node, dropping the last hold removes everything
// KubeNeuron wrote and its karpenter.sh/do-not-disrupt pin. A pin that was
// there before KubeNeuron cordoned the node stays, and a node that was
// cordoned before KubeNeuron is not cordoned again.
func TestDropHoldsUncordonedByHandRemovesTheRecord(t *testing.T) {
	for _, tc := range []struct {
		name                string
		pinnedFirst         bool
		unschedulableBefore bool
	}{
		{name: "pin set by KubeNeuron"},
		{name: "pin set by its owner", pinnedFirst: true},
		{name: "cordoned before KubeNeuron", unschedulableBefore: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := gpuNode("gpu-1", "8")
			node.Spec.Unschedulable = tc.unschedulableBefore
			if tc.pinnedFirst {
				node.Annotations = map[string]string{doNotDisruptAnnotation: "true"}
			}
			client := fake.NewSimpleClientset(node)
			applyAPIServerPatchSemantics(client)
			p := &Platform{client: client}
			ctx := context.Background()
			if err := p.CordonForOwner(ctx, "gpu-1", "inc-1", "kubeneuron: ecc-dbe (inc-1)"); err != nil {
				t.Fatal(err)
			}
			if marked, err := p.MarkCordonHeldIfOwner(ctx, "gpu-1", "inc-1"); err != nil || !marked {
				t.Fatalf("MarkCordonHeldIfOwner = %v, %v", marked, err)
			}
			if listed, err := p.UncordonedByHand(ctx); err != nil || len(listed) != 0 {
				t.Fatalf("UncordonedByHand = %+v, %v while the node is cordoned", listed, err)
			}

			uncordonByHand(t, client, "gpu-1")
			listed, err := p.UncordonedByHand(ctx)
			if err != nil || len(listed) != 1 || listed[0].Name != "gpu-1" || !listed[0].HeldBy("inc-1") {
				t.Fatalf("UncordonedByHand = %+v, %v; want gpu-1 with the hold of inc-1", listed, err)
			}
			dropped, err := p.DropHoldsUncordonedByHand(ctx, "gpu-1", []string{"inc-1"})
			if err != nil || !dropped {
				t.Fatalf("DropHoldsUncordonedByHand = %v, %v", dropped, err)
			}
			got := nodeState(t, client, "gpu-1")
			requireNoCordonRecord(t, got)
			if _, pinned := got.Annotations[doNotDisruptAnnotation]; pinned != tc.pinnedFirst {
				t.Fatalf("do-not-disrupt present = %v, want %v", pinned, tc.pinnedFirst)
			}
			if got.Spec.Unschedulable {
				t.Fatal("dropping the holds cordoned the node again")
			}

			if listed, err := p.UncordonedByHand(ctx); err != nil || len(listed) != 0 {
				t.Fatalf("UncordonedByHand = %+v, %v after the drop", listed, err)
			}
			if dropped, err := p.DropHoldsUncordonedByHand(ctx, "gpu-1", []string{"inc-1"}); err != nil || dropped {
				t.Fatalf("second DropHoldsUncordonedByHand = %v, %v; want nothing to do", dropped, err)
			}
		})
	}
}

// Holds that stay keep the reason, the restore record and the pin: their
// incidents release those themselves.
func TestDropHoldsUncordonedByHandKeepsTheHoldsThatStay(t *testing.T) {
	client := fake.NewSimpleClientset(gpuNode("gpu-1", "8"))
	applyAPIServerPatchSemantics(client)
	p := &Platform{client: client}
	ctx := context.Background()
	for _, id := range []string{"inc-1", "inc-2"} {
		if err := p.CordonForOwner(ctx, "gpu-1", id, "kubeneuron: ecc-dbe ("+id+")"); err != nil {
			t.Fatal(err)
		}
	}
	if marked, err := p.MarkCordonHeldIfOwner(ctx, "gpu-1", "inc-1"); err != nil || !marked {
		t.Fatalf("MarkCordonHeldIfOwner = %v, %v", marked, err)
	}
	uncordonByHand(t, client, "gpu-1")
	before := nodeState(t, client, "gpu-1")

	dropped, err := p.DropHoldsUncordonedByHand(ctx, "gpu-1", []string{"inc-1"})
	if err != nil || !dropped {
		t.Fatalf("DropHoldsUncordonedByHand = %v, %v", dropped, err)
	}
	got := nodeState(t, client, "gpu-1")
	if got.Annotations[cordonOwnersAnnotation] != `["inc-2"]` {
		t.Fatalf("owners = %q, want only the hold that stays", got.Annotations[cordonOwnersAnnotation])
	}
	if held, left := got.Annotations[cordonHeldOwnersAnnotation]; left {
		t.Fatalf("held owners = %q, want the dropped hold's verdict gone", held)
	}
	for _, ann := range []string{cordonReasonAnnotation, cordonRestoreAnnotation, doNotDisruptAnnotation} {
		if got.Annotations[ann] != before.Annotations[ann] {
			t.Errorf("%s = %q, want %q kept for the hold that stays", ann, got.Annotations[ann], before.Annotations[ann])
		}
	}
	if got.Spec.Unschedulable {
		t.Fatal("dropping a hold cordoned the node again")
	}
	if dropped, err := p.DropHoldsUncordonedByHand(ctx, "gpu-1", []string{"inc-1"}); err != nil || dropped {
		t.Fatalf("second DropHoldsUncordonedByHand = %v, %v; want nothing to do", dropped, err)
	}
}

// A takeover is a person's: it stays, and so does the pin on the node it
// claims, as when the last owner releases a node taken over.
func TestDropHoldsUncordonedByHandLeavesATakeover(t *testing.T) {
	client := fake.NewSimpleClientset(gpuNode("gpu-1", "8"))
	applyAPIServerPatchSemantics(client)
	p := &Platform{client: client}
	ctx := context.Background()
	if err := p.CordonForOwner(ctx, "gpu-1", "inc-1", "kubeneuron: ecc-dbe (inc-1)"); err != nil {
		t.Fatal(err)
	}
	node := nodeState(t, client, "gpu-1")
	node.Annotations[cordonHandoffAnnotation] = "bad riser, leave it to me"
	node.Spec.Unschedulable = false
	if _, err := client.CoreV1().Nodes().Update(ctx, node, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	dropped, err := p.DropHoldsUncordonedByHand(ctx, "gpu-1", []string{"inc-1"})
	if err != nil || !dropped {
		t.Fatalf("DropHoldsUncordonedByHand = %v, %v", dropped, err)
	}
	got := nodeState(t, client, "gpu-1")
	requireNoCordonRecord(t, got)
	if got.Annotations[cordonHandoffAnnotation] != "bad riser, leave it to me" {
		t.Fatalf("takeover = %q, want it kept", got.Annotations[cordonHandoffAnnotation])
	}
	if _, pinned := got.Annotations[doNotDisruptAnnotation]; !pinned {
		t.Fatal("the pin went from a node a person took over")
	}
	if got.Spec.Unschedulable {
		t.Fatal("dropping the holds cordoned the node again")
	}
}

// A node cordoned again is not touched: neither when it is cordoned before
// the drop reads it, nor when the cordon lands between that read and the
// write.
func TestDropHoldsUncordonedByHandLeavesANodeCordonedAgain(t *testing.T) {
	for _, tc := range []struct {
		name      string
		staleRead bool
	}{{"cordoned before the read", false}, {"cordoned before the write", true}} {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewSimpleClientset(gpuNode("gpu-1", "8"))
			applyAPIServerPatchSemantics(client)
			p := &Platform{client: client}
			ctx := context.Background()
			if err := p.CordonForOwner(ctx, "gpu-1", "inc-1", "kubeneuron: ecc-dbe (inc-1)"); err != nil {
				t.Fatal(err)
			}
			uncordonByHand(t, client, "gpu-1")
			uncordoned := nodeState(t, client, "gpu-1")
			// kubectl cordon writes spec.unschedulable and nothing else.
			recordoned := uncordoned.DeepCopy()
			recordoned.Spec.Unschedulable = true
			if _, err := client.CoreV1().Nodes().Update(ctx, recordoned, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			if tc.staleRead {
				// The first read is from before the cordon; the write fails
				// its test op and the read after it sees the cordon.
				var reads atomic.Int32
				client.PrependReactor("get", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
					if reads.Add(1) > 1 {
						return false, nil, nil
					}
					return true, uncordoned.DeepCopy(), nil
				})
			}

			dropped, err := p.DropHoldsUncordonedByHand(ctx, "gpu-1", []string{"inc-1"})
			if err != nil || dropped {
				t.Fatalf("DropHoldsUncordonedByHand = %v, %v; want no write to a node cordoned again", dropped, err)
			}
			got, err := client.Tracker().Get(corev1.SchemeGroupVersion.WithResource("nodes"), "", "gpu-1")
			if err != nil {
				t.Fatal(err)
			}
			if node := got.(*corev1.Node); !maps.Equal(node.Annotations, uncordoned.Annotations) || !node.Spec.Unschedulable {
				t.Fatalf("node = %v unschedulable=%v, want it as the human cordoned it", node.Annotations, node.Spec.Unschedulable)
			}
		})
	}
	client := fake.NewSimpleClientset()
	p := &Platform{client: client}
	if dropped, err := p.DropHoldsUncordonedByHand(context.Background(), "gpu-gone", []string{"inc-1"}); err != nil || dropped {
		t.Fatalf("DropHoldsUncordonedByHand on a deleted node = %v, %v; want nothing to do", dropped, err)
	}
}

// A cordon from a build before owner sets names its single holder by its
// reason. That holder leaves like any other; another owner does not take the
// node's record with it. Without a restore record nobody can tell whose the
// pin is, so it stays.
func TestDropHoldsUncordonedByHandOnAnUntrackedCordon(t *testing.T) {
	const reason = "kubeneuron: ecc-dbe (inc-1)"
	for _, tc := range []struct {
		name       string
		restore    *string
		wantPinned bool
	}{
		{name: "restore record says the node was clean", restore: new(string)},
		{name: "no restore record", wantPinned: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := gpuNode("gpu-1", "8")
			node.Annotations = map[string]string{
				cordonReasonAnnotation: reason,
				cordonHeldAnnotation:   "true",
				doNotDisruptAnnotation: "true",
			}
			if tc.restore != nil {
				node.Annotations[cordonRestoreAnnotation] = *tc.restore
			}
			client := fake.NewSimpleClientset(node)
			applyAPIServerPatchSemantics(client)
			p := &Platform{client: client}
			ctx := context.Background()

			listed, err := p.UncordonedByHand(ctx)
			if err != nil || len(listed) != 1 || len(listed[0].Holds()) != 1 || listed[0].Holds()[0] != platform.LegacyCordonOwner(reason) {
				t.Fatalf("UncordonedByHand = %+v, %v; want the untracked hold named by its reason", listed, err)
			}
			other := platform.LegacyCordonOwner("kubeneuron: ecc-dbe (inc-2)")
			if dropped, err := p.DropHoldsUncordonedByHand(ctx, "gpu-1", []string{other}); err != nil || dropped {
				t.Fatalf("DropHoldsUncordonedByHand(another owner) = %v, %v; want nothing to do", dropped, err)
			}
			dropped, err := p.DropHoldsUncordonedByHand(ctx, "gpu-1", listed[0].Holds())
			if err != nil || !dropped {
				t.Fatalf("DropHoldsUncordonedByHand = %v, %v", dropped, err)
			}
			got := nodeState(t, client, "gpu-1")
			requireNoCordonRecord(t, got)
			if _, pinned := got.Annotations[doNotDisruptAnnotation]; pinned != tc.wantPinned {
				t.Fatalf("do-not-disrupt present = %v, want %v", pinned, tc.wantPinned)
			}
		})
	}
}

// Only schedulable nodes that still record holds are listed, by name. A
// record that cannot be read is left alone: on a schedulable node it keeps
// nothing out of the fleet.
func TestUncordonedByHandListsSchedulableNodesWithHolds(t *testing.T) {
	unreadable := gpuNode("gpu-4", "8")
	unreadable.Annotations = map[string]string{cordonOwnersAnnotation: "not a set"}
	client := fake.NewSimpleClientset(
		gpuNode("gpu-5", "8"), gpuNode("gpu-1", "8"), gpuNode("gpu-2", "8"), gpuNode("gpu-3", "8"), unreadable)
	applyAPIServerPatchSemantics(client)
	p := &Platform{client: client}
	ctx := context.Background()
	for _, name := range []string{"gpu-5", "gpu-1", "gpu-2"} {
		if err := p.CordonForOwner(ctx, name, "inc-1", "kubeneuron: ecc-dbe (inc-1)"); err != nil {
			t.Fatal(err)
		}
	}
	uncordonByHand(t, client, "gpu-5")
	uncordonByHand(t, client, "gpu-2")

	listed, err := p.UncordonedByHand(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, n := range listed {
		names = append(names, n.Name)
	}
	if len(names) != 2 || names[0] != "gpu-2" || names[1] != "gpu-5" {
		t.Fatalf("UncordonedByHand = %v, want gpu-2 and gpu-5", names)
	}
}

// The hold of an incident that still runs stays on a node a human uncordoned,
// and that incident's own uncordon step removes it with the rest of the
// record and KubeNeuron's pin. The node stays in service.
func TestTheOwnReleaseOfARunningIncidentClearsANodeUncordonedByHand(t *testing.T) {
	client := fake.NewSimpleClientset(gpuNode("gpu-1", "8"))
	applyAPIServerPatchSemantics(client)
	p := &Platform{client: client}
	ctx := context.Background()
	if err := p.CordonForOwner(ctx, "gpu-1", "inc-1", "kubeneuron: ecc-dbe (inc-1)"); err != nil {
		t.Fatal(err)
	}
	uncordonByHand(t, client, "gpu-1")

	released, remaining, err := p.ReleaseCordonOwners(ctx, "gpu-1", []string{"inc-1"})
	if err != nil || !released || remaining != 0 {
		t.Fatalf("ReleaseCordonOwners = %v, %d, %v; want the record removed", released, remaining, err)
	}
	got := nodeState(t, client, "gpu-1")
	if got.Spec.Unschedulable {
		t.Fatal("the release cordoned a node a human had returned to service")
	}
	requireNoCordonRecord(t, got)
	if _, pinned := got.Annotations[doNotDisruptAnnotation]; pinned {
		t.Fatal("KubeNeuron's pin stayed after the release")
	}
}
