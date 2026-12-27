// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"maps"
	"os"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestMarkCordonUnknownIfOwnerHoldsAndRecordsOnce(t *testing.T) {
	client := fake.NewSimpleClientset(gpuNode("gpu-1", "8"))
	applyAPIServerPatchSemantics(client)
	p := &Platform{client: client}
	ctx := context.Background()
	if err := p.CordonForOwner(ctx, "gpu-1", "inc-1", "kubeneuron: ecc-dbe (inc-1)"); err != nil {
		t.Fatal(err)
	}

	marked, err := p.MarkCordonUnknownIfOwner(ctx, "gpu-1", "inc-1", "generation")
	if err != nil || !marked {
		t.Fatalf("MarkCordonUnknownIfOwner = %v, %v; want the first record written", marked, err)
	}
	marked, err = p.MarkCordonUnknownIfOwner(ctx, "gpu-1", "inc-1", "generation")
	if err != nil || marked {
		t.Fatalf("second MarkCordonUnknownIfOwner = %v, %v; want no second record, so no second notice", marked, err)
	}
	if marked, _ := p.MarkCordonUnknownIfOwner(ctx, "gpu-1", "inc-gone", "generation"); marked {
		t.Fatal("recorded a hold that is not in the owner set")
	}

	nodes, err := p.CordonedNodes(ctx)
	if err != nil || len(nodes) != 1 {
		t.Fatalf("CordonedNodes = %v, %v", nodes, err)
	}
	if !nodes[0].HeldBy("inc-1") {
		t.Fatalf("held owners = %v, want the kept hold marked held", nodes[0].HeldOwners)
	}
	got, _ := client.CoreV1().Nodes().Get(ctx, "gpu-1", metav1.GetOptions{})
	if got.Annotations[cordonUnknownOwnersAnnotation] != `["inc-1"]` {
		t.Fatalf("unknown owners = %q", got.Annotations[cordonUnknownOwnersAnnotation])
	}
}

func TestMarkCordonUnknownIfOwnerOnAnUntrackedCordon(t *testing.T) {
	node := gpuNode("gpu-1", "8")
	node.Spec.Unschedulable = true
	node.Annotations = map[string]string{cordonReasonAnnotation: "kubeneuron: ecc-dbe (inc-1)"}
	client := fake.NewSimpleClientset(node)
	applyAPIServerPatchSemantics(client)
	p := &Platform{client: client}
	ctx := context.Background()

	marked, err := p.MarkCordonUnknownIfOwner(ctx, "gpu-1", "legacy-reason:kubeneuron: ecc-dbe (inc-1)", "generation")
	if err != nil || !marked {
		t.Fatalf("MarkCordonUnknownIfOwner = %v, %v", marked, err)
	}
	nodes, _ := p.CordonedNodes(ctx)
	if len(nodes) != 1 || !nodes[0].Held {
		t.Fatalf("CordonedNodes = %+v, want the untracked cordon held", nodes)
	}
}

// After a human uncordons a kept node, everything KubeNeuron wrote goes, and
// so does its karpenter.sh/do-not-disrupt pin. A pin that was there before
// KubeNeuron cordoned the node is somebody else's and stays, and so is a
// takeover, which keeps the pin as well.
func TestClearUnknownCordonsReleasedByHand(t *testing.T) {
	for _, tc := range []struct {
		name        string
		pinnedFirst bool
		takenOver   bool
	}{{"pin set by KubeNeuron", false, false}, {"pin set by its owner", true, false}, {"node taken over", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			node := gpuNode("gpu-1", "8")
			if tc.pinnedFirst {
				node.Annotations = map[string]string{doNotDisruptAnnotation: "true"}
			}
			client := fake.NewSimpleClientset(node, gpuNode("gpu-2", "8"))
			applyAPIServerPatchSemantics(client)
			p := &Platform{client: client}
			ctx := context.Background()
			for _, n := range []string{"gpu-1", "gpu-2"} {
				if err := p.CordonForOwner(ctx, n, "inc-1", "kubeneuron: ecc-dbe (inc-1)"); err != nil {
					t.Fatal(err)
				}
				if _, err := p.MarkCordonUnknownIfOwner(ctx, n, "inc-1", "generation"); err != nil {
					t.Fatal(err)
				}
			}

			cleared, err := p.ClearUnknownCordonsReleasedByHand(ctx)
			if err != nil || len(cleared) != 0 {
				t.Fatalf("cleared = %v, %v while both nodes are still cordoned", cleared, err)
			}

			if tc.takenOver {
				node := nodeState(t, client, "gpu-1")
				node.Annotations[cordonHandoffAnnotation] = "bad riser, leave it to me"
				if _, err := client.CoreV1().Nodes().Update(ctx, node, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			uncordonByHand(t, client, "gpu-1")
			cleared, err = p.ClearUnknownCordonsReleasedByHand(ctx)
			if err != nil || len(cleared) != 1 || cleared[0] != "gpu-1" {
				t.Fatalf("cleared = %v, %v; want only the node a human uncordoned", cleared, err)
			}
			got, _ := client.CoreV1().Nodes().Get(ctx, "gpu-1", metav1.GetOptions{})
			for _, ann := range cordonAnnotations {
				if _, left := got.Annotations[ann]; left {
					t.Errorf("annotation %s left on the uncordoned node", ann)
				}
			}
			if _, pinned := got.Annotations[doNotDisruptAnnotation]; pinned != (tc.pinnedFirst || tc.takenOver) {
				t.Fatalf("do-not-disrupt present = %v, want %v", pinned, tc.pinnedFirst || tc.takenOver)
			}
			if _, kept := got.Annotations[cordonHandoffAnnotation]; kept != tc.takenOver {
				t.Fatalf("takeover present = %v, want %v", kept, tc.takenOver)
			}
			other, _ := client.CoreV1().Nodes().Get(ctx, "gpu-2", metav1.GetOptions{})
			if !other.Spec.Unschedulable || other.Annotations[cordonUnknownOwnersAnnotation] == "" {
				t.Fatal("the node still cordoned lost its kept cordon")
			}
		})
	}
}

func uncordonByHand(t *testing.T, client *fake.Clientset, name string) {
	t.Helper()
	ctx := context.Background()
	node, err := client.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	node.Spec.Unschedulable = false
	if _, err := client.CoreV1().Nodes().Update(ctx, node, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// A hand uncordon of a node that also holds a cordon for an incident the store
// knows clears only the unknown hold. The other hold keeps its bookkeeping
// and the do-not-disrupt pin.
func TestClearUnknownCordonsReleasedByHandLeavesKnownHolds(t *testing.T) {
	client := fake.NewSimpleClientset(gpuNode("gpu-1", "8"))
	applyAPIServerPatchSemantics(client)
	p := &Platform{client: client}
	ctx := context.Background()
	for _, id := range []string{"inc-old", "inc-live"} {
		if err := p.CordonForOwner(ctx, "gpu-1", id, "kubeneuron: ecc-dbe ("+id+")"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := p.MarkCordonUnknownIfOwner(ctx, "gpu-1", "inc-old", "generation"); err != nil {
		t.Fatal(err)
	}
	uncordonByHand(t, client, "gpu-1")

	cleared, err := p.ClearUnknownCordonsReleasedByHand(ctx)
	if err != nil || len(cleared) != 1 {
		t.Fatalf("cleared = %v, %v", cleared, err)
	}
	got, _ := client.CoreV1().Nodes().Get(ctx, "gpu-1", metav1.GetOptions{})
	if got.Annotations[cordonOwnersAnnotation] != `["inc-live"]` {
		t.Fatalf("owners = %q, want only the known hold", got.Annotations[cordonOwnersAnnotation])
	}
	if held := got.Annotations[cordonHeldOwnersAnnotation]; held != `[]` && held != "" {
		t.Fatalf("held owners = %q, want the unknown hold gone", held)
	}
	if _, left := got.Annotations[cordonPendingAnnotation]; left {
		t.Fatal("pending token stayed after the unknown hold left")
	}
	if _, left := got.Annotations[cordonUnknownOwnersAnnotation]; left {
		t.Fatal("the unknown record stayed")
	}
	if _, pinned := got.Annotations[doNotDisruptAnnotation]; !pinned {
		t.Fatal("do-not-disrupt went while a known hold still has the node")
	}
	if _, kept := got.Annotations[cordonRestoreAnnotation]; !kept {
		t.Fatal("the restore record went while a known hold still has the node")
	}
}

func TestAcceptUnknownCordon(t *testing.T) {
	client := fake.NewSimpleClientset(gpuNode("gpu-1", "8"))
	applyAPIServerPatchSemantics(client)
	p := &Platform{client: client}
	ctx := context.Background()
	if err := p.CordonForOwner(ctx, "gpu-1", "inc-1", "kubeneuron: ecc-dbe (inc-1)"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.MarkCordonUnknownIfOwner(ctx, "gpu-1", "inc-1", "generation"); err != nil {
		t.Fatal(err)
	}
	if ok, err := p.CordonNotice(ctx, "gpu-1", "inc-1", "old", true); ok || err != nil {
		t.Fatalf("old acceptance: %v %v", ok, err)
	}
	if ok, err := p.CordonNotice(ctx, "gpu-1", "inc-1", "generation", true); !ok || err != nil {
		t.Fatalf("acceptance: %v %v", ok, err)
	}
	nodes, _ := p.CordonedNodes(ctx)
	if len(nodes) != 1 || !nodes[0].HeldBy("inc-1") || len(nodes[0].PendingUnknown) != 0 {
		t.Fatalf("after acceptance: %+v", nodes)
	}

}

func TestSnapshotCleanupRechecksLiveCordon(t *testing.T) {
	node := gpuNode("gpu-1", "8")
	node.Annotations = map[string]string{cordonUnknownOwnersAnnotation: `["inc-1"]`, cordonOwnersAnnotation: `["inc-1"]`}
	client := fake.NewSimpleClientset(node)
	p := &Platform{client: client}
	ctx, err := p.WithJanitorNodeSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// The operator cordons the node again between the listing and cleanup.
	live := node.DeepCopy()
	live.Spec.Unschedulable = true
	if _, err := client.CoreV1().Nodes().Update(ctx, live, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	client.ClearActions()
	cleared, err := p.ClearUnknownCordonsReleasedByHand(ctx)
	if err != nil || len(cleared) != 0 {
		t.Fatalf("cleared %v, error %v", cleared, err)
	}
	actions := client.Actions()
	if len(actions) != 1 || actions[0].GetVerb() != "get" {
		t.Fatalf("expected a live GET before cleanup, got %v", actions)
	}
}

func TestCordonNoticeLeavesOtherOwnersPending(t *testing.T) {
	ctx := t.Context()
	client := fake.NewSimpleClientset(gpuNode("gpu-1", "8"))
	applyAPIServerPatchSemantics(client)
	p := &Platform{client: client}
	for _, owner := range []string{"inc-a", "inc-b"} {
		if err := p.CordonForOwner(ctx, "gpu-1", owner, "kubeneuron: ecc-dbe ("+owner+")"); err != nil {
			t.Fatal(err)
		}
		if ok, err := p.MarkCordonUnknownIfOwner(ctx, "gpu-1", owner, "gen-"+owner); !ok || err != nil {
			t.Fatalf("mark %s: %v %v", owner, ok, err)
		}
	}
	if _, _, err := p.ReleaseCordonOwners(ctx, "gpu-1", []string{"inc-a"}); err != nil {
		t.Fatal(err)
	}
	// CordonedNodes filters out orphaned tokens. Check the stored map too.
	live, err := client.CoreV1().Nodes().Get(ctx, "gpu-1", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pending, err := pendingCordons(live)
	if err != nil || !maps.Equal(pending, map[string]string{"inc-b": "gen-inc-b"}) {
		t.Fatalf("stored notices after partial release %v %v", pending, err)
	}
	nodes, err := p.CordonedNodes(ctx)
	if err != nil || len(nodes) != 1 || len(nodes[0].PendingUnknown) != 1 || nodes[0].PendingUnknown["inc-b"] != "gen-inc-b" {
		t.Fatalf("after partial release %v %v", nodes, err)
	}
	uncordonByHand(t, client, "gpu-1")
	if ok, err := p.CordonNotice(ctx, "gpu-1", "inc-b", "gen-inc-b", false); err != nil || ok {
		t.Fatalf("released notice: %v %v", ok, err)
	}
	if _, err := p.ClearUnknownCordonsReleasedByHand(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := client.CoreV1().Nodes().Get(ctx, "gpu-1", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, left := got.Annotations[cordonPendingAnnotation]; left {
		t.Fatal("pending after release")
	}
}

// A previous controller can remove the hold without knowing the pending
// annotation. A later cordon of the same owner needs a fresh generation.
func TestOrphanCordonNotice(t *testing.T) {
	ctx := t.Context()
	n := gpuNode("gpu-1", "8")
	n.Spec.Unschedulable = true
	n.Annotations = map[string]string{
		cordonOwnersAnnotation:        `["old","live"]`,
		cordonHeldOwnersAnnotation:    `["live"]`,
		cordonUnknownOwnersAnnotation: `["live"]`,
		cordonPendingAnnotation:       `{"old":"stale","live":"other"}`,
	}
	client := fake.NewSimpleClientset(n)
	applyAPIServerPatchSemantics(client)
	p := &Platform{client: client}
	nodes, err := p.CordonedNodes(ctx)
	if err != nil || len(nodes) != 1 {
		t.Fatalf("listed %v, %v", nodes, err)
	}
	if ok, err := p.CordonNotice(ctx, n.Name, "old", "stale", false); ok || err != nil {
		t.Fatalf("orphan is current: %v %v", ok, err)
	}
	if nodes[0].PendingUnknown["old"] != "" {
		t.Fatalf("unmarked owner inherits token %q, blocking its new mark", nodes[0].PendingUnknown["old"])
	}
	if ok, err := p.MarkCordonUnknownIfOwner(ctx, n.Name, "old", "new"); !ok || err != nil {
		t.Fatalf("fresh mark: %v %v", ok, err)
	}
	if ok, err := p.CordonNotice(ctx, n.Name, "old", "stale", true); ok || err != nil {
		t.Fatalf("stale acknowledgement: %v %v", ok, err)
	}
	for owner, gen := range map[string]string{"old": "new", "live": "other"} {
		if ok, err := p.CordonNotice(ctx, n.Name, owner, gen, false); !ok || err != nil {
			t.Fatalf("current %s: %v %v", owner, ok, err)
		}
	}
}

func TestClearOrphanCordonNotice(t *testing.T) {
	for _, changed := range []string{"none", "unknown owners", "pending notices"} {
		t.Run(changed, func(t *testing.T) {
			n := gpuNode("gpu-1", "8")
			n.Annotations = map[string]string{
				cordonOwnersAnnotation:     `["live"]`,
				cordonHeldOwnersAnnotation: `["live"]`,
				doNotDisruptAnnotation:     "true",
				cordonPendingAnnotation:    `{"live":"old"}`,
			}
			client := fake.NewSimpleClientset(n)
			applyAPIServerPatchSemantics(client)
			want := n.DeepCopy()
			delete(want.Annotations, cordonPendingAnnotation)
			patches := 0
			client.PrependReactor("patch", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
				patches++
				if changed != "none" && patches == 1 {
					// Re-cordon between the read and the patch. Changing either
					// record alone must defeat the stale removal.
					want = n.DeepCopy()
					want.Spec.Unschedulable = true
					if changed == "unknown owners" {
						want.Annotations[cordonUnknownOwnersAnnotation] = `["live"]`
					} else {
						want.Annotations[cordonPendingAnnotation] = `{"live":"new"}`
					}
					if err := client.Tracker().Update(action.GetResource(), want, ""); err != nil {
						t.Fatal(err)
					}
				}
				return false, nil, nil
			})
			p := &Platform{client: client}
			for range 2 {
				cleared, err := p.ClearUnknownCordonsReleasedByHand(t.Context())
				if err != nil || len(cleared) != 0 {
					t.Fatalf("unexpected release %v, %v", cleared, err)
				}
				got := nodeState(t, client, n.Name)
				if patches != 1 || !maps.Equal(got.Annotations, want.Annotations) || got.Spec.Unschedulable != want.Spec.Unschedulable {
					t.Fatalf("%d patches, unschedulable=%t annotations=%v", patches, got.Spec.Unschedulable, got.Annotations)
				}
			}
		})
	}
}

// Both records can contain a reason written by a person on an older install.
func TestUnreadableCordonNoticeOmitsOwnerText(t *testing.T) {
	for _, key := range []string{cordonPendingAnnotation, cordonUnknownOwnersAnnotation} {
		n := gpuNode("gpu-1", "8")
		n.Annotations = map[string]string{
			cordonOwnersAnnotation:  `["old"]`,
			cordonPendingAnnotation: `{"old":"token"}`,
		}
		n.Annotations[key] = `["legacy-reason:private"`
		reports := 0
		_, ours, err := cordonRecordFrom(n, func(node, annotation, value string, err error) {
			reports++
			if node != n.Name || annotation != key || strings.Contains(value+err.Error(), "private") {
				t.Fatalf("unexpected report for %s: %s %s %s %v", key, node, annotation, value, err)
			}
		})
		if ours || err == nil || strings.Contains(err.Error(), "private") || reports != 1 {
			t.Fatalf("%s: ours=%t err=%v reports=%d", key, ours, err, reports)
		}
	}
}

// The installer prints removal commands for each hold. Check both
// cleanup lists so a new mark cannot be silently left out of the instructions.
func TestUninstallListsHoldAnnotations(t *testing.T) {
	script, err := os.ReadFile("../../../deploy/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, keys := range [][]string{cordonAnnotations, degradedAnnotations} {
		for _, key := range keys {
			if strings.Count(string(script), `clear("`+key+`")`) != 1 {
				t.Errorf("want one uninstall instruction for %s", key)
			}
		}
	}
}
