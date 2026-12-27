// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"errors"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/kubeneuron/kubeneuron/internal/platform"
)

// taintSite is one write for the degraded taint or its records: the node it
// starts from, the write, and whether the write is on the node.
type taintSite struct {
	node    func() *corev1.Node
	write   func(ctx context.Context, p *Platform) error
	written func(n *corev1.Node) bool
}

func withDegradedRecords(n *corev1.Node, owners []string, unknown bool) *corev1.Node {
	n.Annotations = map[string]string{}
	if owners != nil {
		n.Annotations[degradedOwnersAnnotation] = encodeCordonOwners(owners)
	}
	if unknown {
		n.Annotations[degradedUnknownAnnotation] = "true"
	}
	return n
}

func taintSites() map[string]taintSite {
	hasRecords := func(n *corev1.Node) bool {
		_, owners := n.Annotations[degradedOwnersAnnotation]
		_, unknown := n.Annotations[degradedUnknownAnnotation]
		return owners || unknown
	}
	return map[string]taintSite{
		"apply": {
			node: func() *corev1.Node { return taintedNode("gpu-1") },
			write: func(ctx context.Context, p *Platform) error {
				return p.ApplyDegradedTaint(ctx, "gpu-1", "ecc-dbe", "PreferNoSchedule")
			},
			written: func(n *corev1.Node) bool { return hasDegradedTaint(n.Spec.Taints) },
		},
		"remove": {
			node:    func() *corev1.Node { return taintedNode("gpu-1", degradedTaint) },
			write:   func(ctx context.Context, p *Platform) error { return p.RemoveDegradedTaint(ctx, "gpu-1") },
			written: func(n *corev1.Node) bool { return !hasDegradedTaint(n.Spec.Taints) },
		},
		"owners": {
			node: func() *corev1.Node { return taintedNode("gpu-1", degradedTaint) },
			write: func(ctx context.Context, p *Platform) error {
				return p.UpdateDegradedTaintOwners(ctx, "gpu-1", []string{"inc-1"}, nil)
			},
			written: func(n *corev1.Node) bool {
				_, ok := n.Annotations[degradedOwnersAnnotation]
				return ok
			},
		},
		"kept mark": {
			node: func() *corev1.Node { return taintedNode("gpu-1", degradedTaint) },
			write: func(ctx context.Context, p *Platform) error {
				_, err := p.MarkDegradedTaintUnknown(ctx, "gpu-1", "generation")
				return err
			},
			written: func(n *corev1.Node) bool { return n.Annotations[degradedUnknownAnnotation] == "true" },
		},
		"accept kept taint notice": {
			node: func() *corev1.Node {
				n := withDegradedRecords(taintedNode("gpu-1", degradedTaint), nil, true)
				n.Annotations[degradedPendingAnnotation] = "generation"
				return n
			},
			write: func(ctx context.Context, p *Platform) error {
				_, err := p.TaintNotice(ctx, "gpu-1", "generation", true)
				return err
			},
			written: func(n *corev1.Node) bool { _, ok := n.Annotations[degradedPendingAnnotation]; return !ok },
		},
		"clear records": {
			node: func() *corev1.Node { return withDegradedRecords(taintedNode("gpu-1"), []string{"inc-1"}, true) },
			write: func(ctx context.Context, p *Platform) error {
				_, err := p.ClearDegradedTaintRecords(ctx)
				return err
			},
			written: func(n *corev1.Node) bool { return !hasRecords(n) },
		},
	}
}

// answerPatches answers the node patches with answers in order; nil and any
// patch past the list go to the store.
func answerPatches(client *fake.Clientset, answers ...error) *int {
	calls := 0
	client.PrependReactor("patch", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		calls++
		if calls > len(answers) || answers[calls-1] == nil {
			return false, nil, nil
		}
		return true, nil, answers[calls-1]
	})
	return &calls
}

func repeat(err error, n int) []error {
	out := make([]error, n)
	for i := range out {
		out[i] = err
	}
	return out
}

// Every write for the degraded taint tells a refusal by the API server (403,
// or a conflict or an invalid object on every one of four attempts) from an
// error that says nothing about whether the write would be taken, and repeats
// a write that lost to a concurrent one.
func TestDegradedTaintWritesTellARefusal(t *testing.T) {
	conflict := apierrors.NewConflict(schema.GroupResource{Resource: "nodes"}, "gpu-1", errors.New("moved"))
	invalid := apierrors.NewInvalid(schema.GroupKind{Kind: "Node"}, "gpu-1", nil)
	cases := map[string]struct {
		answers  []error
		refused  bool
		failed   bool
		attempts int
	}{
		"forbidden":                 {answers: []error{forbiddenAnswer}, refused: true, failed: true, attempts: 1},
		"conflict on every attempt": {answers: repeat(conflict, 4), refused: true, failed: true, attempts: 4},
		"invalid on every attempt":  {answers: repeat(invalid, 4), refused: true, failed: true, attempts: 4},
		"conflict then taken":       {answers: []error{conflict, invalid, conflict}, attempts: 4},
		"unavailable":               {answers: []error{unavailableAnswer}, failed: true, attempts: 1},
		"timeout":                   {answers: []error{timeoutAnswer}, failed: true, attempts: 1},
	}
	for siteName, site := range taintSites() {
		for name, tc := range cases {
			t.Run(siteName+"/"+name, func(t *testing.T) {
				client, p := ownedTaintClient(t, site.node())
				calls := answerPatches(client, tc.answers...)
				err := site.write(context.Background(), p)
				if got := errors.Is(err, platform.ErrNodeChangeRefused); got != tc.refused {
					t.Fatalf("err = %v; refused = %v, want %v", err, got, tc.refused)
				}
				if (err != nil) != tc.failed {
					t.Fatalf("err = %v; want failed = %v", err, tc.failed)
				}
				if *calls != tc.attempts {
					t.Fatalf("patches = %d, want %d", *calls, tc.attempts)
				}
				node, _ := client.CoreV1().Nodes().Get(context.Background(), "gpu-1", metav1.GetOptions{})
				if site.written(node) == tc.failed {
					t.Fatalf("written = %v after err %v", site.written(node), err)
				}
			})
		}
	}
}

// A failed read of the node is not a refusal: it says nothing about whether
// the write would be taken.
func TestDegradedTaintWritesDoNotCallAFailedReadARefusal(t *testing.T) {
	for siteName, site := range taintSites() {
		t.Run(siteName, func(t *testing.T) {
			client, p := ownedTaintClient(t, site.node())
			client.PrependReactor("get", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, unavailableAnswer
			})
			err := site.write(context.Background(), p)
			if err == nil || errors.Is(err, platform.ErrNodeChangeRefused) {
				t.Fatalf("err = %v; want a failure that is not a refusal", err)
			}
		})
	}
}

// A node whose clearing the API server refuses keeps its records and does not
// stop the clearing of the others; the refusal names the node.
func TestClearDegradedTaintRecordsGoesOnPastARefusedNode(t *testing.T) {
	client, p := ownedTaintClient(t,
		withDegradedRecords(taintedNode("gpu-1"), []string{"inc-1"}, false),
		withDegradedRecords(taintedNode("gpu-2"), nil, true),
		withDegradedRecords(taintedNode("gpu-3"), []string{"inc-3"}, false))
	client.PrependReactor("patch", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.(k8stesting.PatchAction).GetName() == "gpu-2" {
			return true, nil, forbiddenAnswer
		}
		return false, nil, nil
	})
	cleared, err := p.ClearDegradedTaintRecords(context.Background())
	slices.Sort(cleared)
	if !slices.Equal(cleared, []string{"gpu-1", "gpu-3"}) {
		t.Fatalf("cleared = %v; want the nodes that were not refused", cleared)
	}
	var named platform.NodeChangeRefused
	if !errors.As(err, &named) || named.Node != "gpu-2" || !errors.Is(err, platform.ErrNodeChangeRefused) {
		t.Fatalf("err = %v; want the refusal named for gpu-2", err)
	}
	assertNoDegradedRecords(t, client, "gpu-1")
	assertNoDegradedRecords(t, client, "gpu-3")

	// An error that is not a refusal stops the pass and comes back with the
	// refusals before it.
	client, p = ownedTaintClient(t,
		withDegradedRecords(taintedNode("gpu-1"), []string{"inc-1"}, false),
		withDegradedRecords(taintedNode("gpu-2"), nil, true))
	client.PrependReactor("patch", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.(k8stesting.PatchAction).GetName() == "gpu-1" {
			return true, nil, forbiddenAnswer
		}
		return true, nil, unavailableAnswer
	})
	_, err = p.ClearDegradedTaintRecords(context.Background())
	if !errors.As(err, &named) || named.Node != "gpu-1" || !errors.Is(err, unavailableAnswer) {
		t.Fatalf("err = %v; want the refusal for gpu-1 joined with the failure", err)
	}
}

func TestClearDegradedTaintRecordsAsksForTheTurnOfEachNode(t *testing.T) {
	client, p := ownedTaintClient(t,
		withDegradedRecords(taintedNode("gpu-1"), []string{"inc-1"}, false),
		withDegradedRecords(taintedNode("gpu-2"), nil, true),
		withDegradedRecords(taintedNode("gpu-3"), []string{"inc-3"}, false))
	checkNodeTurns(t, client, p.ClearDegradedTaintRecords)
}

func TestDirectTaintNoticeRejectsOldToken(t *testing.T) {
	n := withDegradedRecords(taintedNode("gpu-1", degradedTaint), nil, true)
	n.Annotations[degradedPendingAnnotation] = "current"
	client, p := ownedTaintClient(t, n)
	calls := answerPatches(client)
	if ok, err := p.TaintNotice(t.Context(), n.Name, "old", true); err != nil || ok || *calls != 0 {
		t.Fatalf("stale token: ok=%v err=%v patches=%d, want no patch", ok, err, *calls)
	}

	// The token can also change between reading the node and applying the patch.
	client.PrependReactor("patch", "nodes", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if *calls == 0 {
			next := n.DeepCopy()
			next.Annotations[degradedPendingAnnotation] = "next"
			if err := client.Tracker().Update(a.GetResource(), next, ""); err != nil {
				t.Fatal(err)
			}
		}
		return false, nil, nil
	})
	if ok, err := p.TaintNotice(t.Context(), n.Name, "current", true); err != nil || ok || *calls != 1 {
		t.Fatalf("changed token: ok=%v err=%v patches=%d, want one rejected patch", ok, err, *calls)
	}
	if got := nodeState(t, client, n.Name).Annotations[degradedPendingAnnotation]; got != "next" {
		t.Fatalf("pending token = %q, want next", got)
	}
}
