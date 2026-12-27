// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"errors"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/kubeneuron/kubeneuron/internal/platform"
)

var (
	forbiddenAnswer   = apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, "gpu-1", errors.New("denied by policy"))
	unavailableAnswer = apierrors.NewServiceUnavailable("etcd is not answering")
	timeoutAnswer     = apierrors.NewTimeoutError("request did not complete", 1)
)

// bookkeepingSite is one of the janitor's writes of its own records onto a
// node: how to bring the node to where the write is due, the write, whether it
// landed, and a change by somebody else after which the write is not due any
// more.
type bookkeepingSite struct {
	setup   func(t *testing.T, client *fake.Clientset, p *Platform)
	write   func(ctx context.Context, p *Platform) (bool, error)
	written func(node *corev1.Node) bool
	replace func(node *corev1.Node)
	// noChangedResult: the write reports only an error, so its bool says
	// nothing.
	noChangedResult bool
}

func cordonForInc1(t *testing.T, p *Platform) {
	t.Helper()
	if err := p.CordonForOwner(context.Background(), "gpu-1", "inc-1", "kubeneuron: ecc-dbe (inc-1)"); err != nil {
		t.Fatal(err)
	}
}

func markInc1Unknown(t *testing.T, p *Platform) {
	t.Helper()
	if marked, err := p.MarkCordonUnknownIfOwner(context.Background(), "gpu-1", "inc-1", "generation"); err != nil || !marked {
		t.Fatalf("MarkCordonUnknownIfOwner = %v, %v", marked, err)
	}
}

func bookkeepingSites() map[string]bookkeepingSite {
	return map[string]bookkeepingSite{
		"held mark by owner": {
			setup: func(t *testing.T, _ *fake.Clientset, p *Platform) { cordonForInc1(t, p) },
			write: func(ctx context.Context, p *Platform) (bool, error) {
				return p.MarkCordonHeldIfOwner(ctx, "gpu-1", "inc-1")
			},
			written: func(n *corev1.Node) bool { return n.Annotations[cordonHeldAnnotation] == "true" },
			replace: func(n *corev1.Node) { n.Annotations[cordonOwnersAnnotation] = `["inc-2"]` },
		},
		"held mark by reason": {
			setup: func(t *testing.T, client *fake.Clientset, _ *Platform) {
				if err := client.Tracker().Update(nodesResource, untrackedCordonNode(nil), ""); err != nil {
					t.Fatal(err)
				}
			},
			write: func(ctx context.Context, p *Platform) (bool, error) {
				return p.MarkCordonHeldIfReason(ctx, "gpu-1", untrackedReason)
			},
			written: func(n *corev1.Node) bool { return n.Annotations[cordonHeldAnnotation] == "true" },
			replace: func(n *corev1.Node) { n.Annotations[cordonReasonAnnotation] = "kubeneuron: xid-79 (inc-other)" },
		},
		"kept cordon of an unknown incident": {
			setup: func(t *testing.T, _ *fake.Clientset, p *Platform) { cordonForInc1(t, p) },
			write: func(ctx context.Context, p *Platform) (bool, error) {
				return p.MarkCordonUnknownIfOwner(ctx, "gpu-1", "inc-1", "generation")
			},
			written: func(n *corev1.Node) bool { return n.Annotations[cordonUnknownOwnersAnnotation] == `["inc-1"]` },
			replace: func(n *corev1.Node) { n.Annotations[cordonOwnersAnnotation] = `["inc-2"]` },
		},
		"kept cordon released by hand": {
			setup: func(t *testing.T, client *fake.Clientset, p *Platform) {
				cordonForInc1(t, p)
				markInc1Unknown(t, p)
				uncordonByHand(t, client, "gpu-1")
			},
			write: func(ctx context.Context, p *Platform) (bool, error) {
				cleared, err := p.ClearUnknownCordonsReleasedByHand(ctx)
				return len(cleared) == 1, err
			},
			written: func(n *corev1.Node) bool {
				_, left := n.Annotations[cordonUnknownOwnersAnnotation]
				return !left
			},
			// A re-cordon alone does not stop this write (the cordon is the
			// person's and stays); a record that changed with it does.
			replace: func(n *corev1.Node) {
				n.Spec.Unschedulable = true
				n.Annotations[cordonUnknownOwnersAnnotation] = `["inc-1","inc-2"]`
			},
		},
		"holds of a node uncordoned by hand": {
			setup: func(t *testing.T, client *fake.Clientset, p *Platform) {
				cordonForInc1(t, p)
				if marked, err := p.MarkCordonHeldIfOwner(context.Background(), "gpu-1", "inc-1"); err != nil || !marked {
					t.Fatalf("MarkCordonHeldIfOwner = %v, %v", marked, err)
				}
				uncordonByHand(t, client, "gpu-1")
			},
			write: func(ctx context.Context, p *Platform) (bool, error) {
				return p.DropHoldsUncordonedByHand(ctx, "gpu-1", []string{"inc-1"})
			},
			written: func(n *corev1.Node) bool {
				_, left := n.Annotations[cordonOwnersAnnotation]
				return !left
			},
			replace: func(n *corev1.Node) { n.Spec.Unschedulable = true },
		},
		"accepting a kept cordon notice": {
			setup: func(t *testing.T, _ *fake.Clientset, p *Platform) {
				cordonForInc1(t, p)
				markInc1Unknown(t, p)
			},
			write: func(ctx context.Context, p *Platform) (bool, error) {
				_, err := p.CordonNotice(ctx, "gpu-1", "inc-1", "generation", true)
				return false, err
			},
			written: func(n *corev1.Node) bool {
				_, left := n.Annotations[cordonPendingAnnotation]
				return !left
			},
			replace:         func(n *corev1.Node) { n.Annotations[cordonUnknownOwnersAnnotation] = `["inc-2"]` },
			noChangedResult: true,
		},
	}
}

// Each of the janitor's writes of its own records reads the node again after a
// 422 or a 409 and decides again. A write the API server does not take — a 403,
// or a 422 or a 409 on every attempt — comes back as
// platform.ErrNodeChangeRefused, never as "nothing to do". Any other error is
// not a refusal, and a record somebody else really changed is left alone.
func TestJanitorBookkeepingWritesReadTheNodeAgainAndReportARefusal(t *testing.T) {
	type outcome int
	const (
		landed outcome = iota
		refused
		failed
		leftAlone
		nothing
	)
	for siteName, site := range bookkeepingSites() {
		for answerName, tc := range map[string]struct {
			change      bool
			answer      []error
			readAnswer  error
			want        outcome
			wantPatches int32
			wantErr     func(error) bool
		}{
			"success":                   {want: landed, wantPatches: 1},
			"409 once":                  {answer: []error{conflictAnswer, nil}, want: landed, wantPatches: 2},
			"422 once then success":     {answer: []error{invalidAnswer, nil}, want: landed, wantPatches: 2},
			"422 on every attempt":      {answer: []error{invalidAnswer}, want: refused, wantPatches: cordonPatchAttempts},
			"409 on every attempt":      {answer: []error{conflictAnswer}, want: refused, wantPatches: cordonPatchAttempts},
			"403":                       {answer: []error{forbiddenAnswer}, want: refused, wantPatches: 1},
			"503 on the write":          {answer: []error{unavailableAnswer}, want: failed, wantPatches: 1, wantErr: apierrors.IsServiceUnavailable},
			"timeout on the write":      {answer: []error{timeoutAnswer}, want: failed, wantPatches: 1, wantErr: apierrors.IsTimeout},
			"503 on the read":           {readAnswer: unavailableAnswer, want: failed, wantErr: apierrors.IsServiceUnavailable},
			"404 on the read":           {readAnswer: notFoundAnswer, want: nothing},
			"404 on the write":          {answer: []error{notFoundAnswer}, want: failed, wantPatches: 1, wantErr: apierrors.IsNotFound},
			"value replaced after read": {change: true, want: leftAlone, wantPatches: 1},
		} {
			t.Run(siteName+"/"+answerName, func(t *testing.T) {
				client := fake.NewSimpleClientset(gpuNode("gpu-1", "8"))
				applyAPIServerPatchSemantics(client)
				p := &Platform{client: client}
				site.setup(t, client, p)
				before := nodeState(t, client, "gpu-1")

				var change func(*corev1.Node)
				if tc.change {
					change = site.replace
				}
				patches := patchAnswers(t, client, change, tc.answer...)
				writing := true
				if tc.readAnswer != nil {
					client.PrependReactor("get", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
						return writing, nil, tc.readAnswer
					})
				}

				changed, err := site.write(context.Background(), p)
				writing = false
				got := nodeState(t, client, "gpu-1")
				if n := patches.Load(); n != tc.wantPatches {
					t.Errorf("patches = %d, want %d", n, tc.wantPatches)
				}
				switch tc.want {
				case landed:
					if err != nil || (!site.noChangedResult && !changed) || !site.written(got) {
						t.Fatalf("changed=%v err=%v written=%v; a 409 or a 422 said only that the node "+
							"moved, and the record was still due on a fresh read", changed, err, site.written(got))
					}
				case refused:
					if !errors.Is(err, platform.ErrNodeChangeRefused) || changed || site.written(got) {
						t.Fatalf("changed=%v err=%v written=%v; a write the API server did not take must "+
							"come back as a refusal, not as nothing to do", changed, err, site.written(got))
					}
				case failed:
					if err == nil || !tc.wantErr(err) || errors.Is(err, platform.ErrNodeChangeRefused) || changed {
						t.Fatalf("changed=%v err=%v; want the error as it is, not counted as a refusal", changed, err)
					}
				case leftAlone:
					if err != nil || changed || site.written(got) {
						t.Fatalf("changed=%v err=%v written=%v; somebody else's change must be left alone",
							changed, err, site.written(got))
					}
					want := before.DeepCopy()
					site.replace(want)
					if !equalNodeRecords(want, got) {
						t.Fatalf("node = %v unschedulable=%v, want only the other change: %v unschedulable=%v",
							got.Annotations, got.Spec.Unschedulable, want.Annotations, want.Spec.Unschedulable)
					}
				case nothing:
					if err != nil || changed {
						t.Fatalf("changed=%v err=%v; a node that is gone has nothing to write", changed, err)
					}
				}
			})
		}
	}
}

func equalNodeRecords(a, b *corev1.Node) bool {
	if a.Spec.Unschedulable != b.Spec.Unschedulable || len(a.Annotations) != len(b.Annotations) {
		return false
	}
	for k, v := range a.Annotations {
		if b.Annotations[k] != v {
			return false
		}
	}
	return true
}

// One node whose write is refused does not keep the others' records: they are
// still cleared, and the refusal names its node.
func TestClearUnknownCordonsReleasedByHandGoesOnPastARefusedNode(t *testing.T) {
	ctx := context.Background()
	client := fake.NewSimpleClientset(gpuNode("gpu-1", "8"), gpuNode("gpu-2", "8"))
	applyAPIServerPatchSemantics(client)
	p := &Platform{client: client}
	for _, name := range []string{"gpu-1", "gpu-2"} {
		if err := p.CordonForOwner(ctx, name, "inc-1", "kubeneuron: ecc-dbe (inc-1)"); err != nil {
			t.Fatal(err)
		}
		if marked, err := p.MarkCordonUnknownIfOwner(ctx, name, "inc-1", "generation"); err != nil || !marked {
			t.Fatalf("MarkCordonUnknownIfOwner(%s) = %v, %v", name, marked, err)
		}
		uncordonByHand(t, client, name)
	}
	client.PrependReactor("patch", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.(k8stesting.PatchAction).GetName() == "gpu-1" {
			return true, nil, forbiddenAnswer
		}
		return false, nil, nil
	})

	cleared, err := p.ClearUnknownCordonsReleasedByHand(ctx)
	if len(cleared) != 1 || cleared[0] != "gpu-2" {
		t.Fatalf("cleared = %v, want gpu-2: a refusal on another node must not stop it", cleared)
	}
	var refusal platform.NodeChangeRefused
	if !errors.Is(err, platform.ErrNodeChangeRefused) || !errors.As(err, &refusal) || refusal.Node != "gpu-1" {
		t.Fatalf("err = %v; want the refusal, naming gpu-1", err)
	}
	if _, left := nodeState(t, client, "gpu-1").Annotations[cordonUnknownOwnersAnnotation]; !left {
		t.Fatal("the refused node lost its record")
	}
	if _, left := nodeState(t, client, "gpu-2").Annotations[cordonUnknownOwnersAnnotation]; left {
		t.Fatal("gpu-2 kept its record")
	}
}

// A node whose turn it is not is left alone, and the outcome of each other
// change is handed over.
func TestClearUnknownCordonsReleasedByHandAsksForTheTurnOfEachNode(t *testing.T) {
	ctx := context.Background()
	client := fake.NewSimpleClientset(gpuNode("gpu-1", "8"), gpuNode("gpu-2", "8"), gpuNode("gpu-3", "8"))
	applyAPIServerPatchSemantics(client)
	p := &Platform{client: client}
	for _, name := range []string{"gpu-1", "gpu-2", "gpu-3"} {
		if err := p.CordonForOwner(ctx, name, "inc-1", "kubeneuron: ecc-dbe (inc-1)"); err != nil {
			t.Fatal(err)
		}
		if marked, err := p.MarkCordonUnknownIfOwner(ctx, name, "inc-1", "generation"); err != nil || !marked {
			t.Fatalf("MarkCordonUnknownIfOwner(%s) = %v, %v", name, marked, err)
		}
		uncordonByHand(t, client, name)
	}
	checkNodeTurns(t, client, p.ClearUnknownCordonsReleasedByHand)
}

// checkNodeTurns has call, which has something to change on gpu-1, gpu-2 and
// gpu-3, leave gpu-1 out while the API server refuses the change of gpu-2.
func checkNodeTurns(t *testing.T, client *fake.Clientset, call func(context.Context) ([]string, error)) {
	t.Helper()
	var touched []string
	client.PrependReactor("patch", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		name := action.(k8stesting.PatchAction).GetName()
		touched = append(touched, name)
		if name == "gpu-2" {
			return true, nil, forbiddenAnswer
		}
		return false, nil, nil
	})
	outcomes := map[string]error{}
	cleared, err := call(platform.WithNodeTurns(context.Background(), func(node string) (bool, func(error)) {
		return node != "gpu-1", func(err error) { outcomes[node] = err }
	}))
	if !slices.Equal(cleared, []string{"gpu-3"}) || !errors.Is(err, platform.ErrNodeChangeRefused) {
		t.Fatalf("cleared = %v, err = %v; want gpu-3 and the refusal of gpu-2", cleared, err)
	}
	if slices.Contains(touched, "gpu-1") {
		t.Fatalf("changes sent to %v; want none to gpu-1", touched)
	}
	third, asked := outcomes["gpu-3"]
	if len(outcomes) != 2 || !errors.Is(outcomes["gpu-2"], platform.ErrNodeChangeRefused) || !asked || third != nil {
		t.Fatalf("outcomes = %v; want the refusal for gpu-2 and none for gpu-3", outcomes)
	}
}
