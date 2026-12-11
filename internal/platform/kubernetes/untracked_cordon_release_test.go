// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/kubeneuron/kubeneuron/internal/platform"
)

// A cordon placed by a build that predates owner sets: a reason and a restore
// record, no owner set.
const untrackedReason = "kubeneuron: ecc-dbe (inc-old)"

var nodesResource = schema.GroupVersionResource{Version: "v1", Resource: "nodes"}

func untrackedCordonNode(extra map[string]string) *corev1.Node {
	node := gpuNode("gpu-1", "8")
	node.Spec.Unschedulable = true
	node.Annotations = map[string]string{
		cordonReasonAnnotation:  untrackedReason,
		cordonRestoreAnnotation: "",
		doNotDisruptAnnotation:  "true",
	}
	for k, v := range extra {
		node.Annotations[k] = v
	}
	return node
}

// patchAnswers makes the node patches answer from answer, in order of the
// call: a non-nil error is the API server's answer to that call, and nil lets
// the patch through. Calls past the end of answer repeat its last entry. When
// change is set, it edits the stored node before the first patch is applied —
// somebody writing to the node between the controller's read and its write.
func patchAnswers(t *testing.T, client *fake.Clientset, change func(*corev1.Node), answer ...error) *atomic.Int32 {
	t.Helper()
	var calls atomic.Int32
	client.PrependReactor("patch", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		n := int(calls.Add(1))
		if n == 1 && change != nil {
			obj, err := client.Tracker().Get(nodesResource, "", action.(k8stesting.PatchAction).GetName())
			if err != nil {
				t.Fatal(err)
			}
			node := obj.(*corev1.Node).DeepCopy()
			change(node)
			if err := client.Tracker().Update(nodesResource, node, ""); err != nil {
				t.Fatal(err)
			}
		}
		if len(answer) == 0 {
			return false, nil, nil
		}
		if err := answer[min(n, len(answer))-1]; err != nil {
			return true, nil, err
		}
		return false, nil, nil
	})
	return &calls
}

var (
	invalidAnswer  = apierrors.NewInvalid(schema.GroupKind{Kind: "Node"}, "gpu-1", nil)
	conflictAnswer = apierrors.NewConflict(schema.GroupResource{Resource: "nodes"}, "gpu-1", nil)
	notFoundAnswer = apierrors.NewNotFound(schema.GroupResource{Resource: "nodes"}, "gpu-1")
)

// The incident that placed an untracked cordon releases it even when its first
// write fails with a 422 or a 409. Neither answer says whose cordon it is: the
// node is read again, and the release is reported as done only once it is
// done, or returned as an error — never as "nothing of this incident's to
// release" while the node stays cordoned.
func TestAnUntrackedCordonReleaseReadsTheNodeAgainAfterAFailedWrite(t *testing.T) {
	owners := []string{"inc-old", platform.LegacyCordonOwner(untrackedReason)}
	for name, tc := range map[string]struct {
		change       func(*corev1.Node)
		answer       []error
		wantReleased bool
		wantErr      func(error) bool
	}{
		"success": {wantReleased: true},
		"422: the autoscaler pin was taken off after the read": {
			change:       func(n *corev1.Node) { delete(n.Annotations, doNotDisruptAnnotation) },
			wantReleased: true,
		},
		"422 once":   {answer: []error{invalidAnswer, nil}, wantReleased: true},
		"409 once":   {answer: []error{conflictAnswer, nil}, wantReleased: true},
		"422 always": {answer: []error{invalidAnswer}, wantErr: apierrors.IsInvalid},
		"409 always": {answer: []error{conflictAnswer}, wantErr: apierrors.IsConflict},
		"404 on the write": {
			answer: []error{notFoundAnswer}, wantErr: apierrors.IsNotFound,
		},
	} {
		t.Run(name, func(t *testing.T) {
			client := fake.NewSimpleClientset(untrackedCordonNode(nil))
			applyAPIServerPatchSemantics(client)
			patchAnswers(t, client, tc.change, tc.answer...)
			p := &Platform{client: client}

			released, remaining, err := p.ReleaseCordonOwners(context.Background(), "gpu-1", owners)
			got := nodeState(t, client, "gpu-1")
			if tc.wantErr != nil {
				if err == nil || !tc.wantErr(err) {
					t.Fatalf("err = %v; a write the API server refused must reach the step as an "+
						"error, not as nothing to release", err)
				}
				if released || !got.Spec.Unschedulable || got.Annotations[cordonReasonAnnotation] != untrackedReason {
					t.Fatalf("released=%v unschedulable=%v reason=%q after a refused write",
						released, got.Spec.Unschedulable, got.Annotations[cordonReasonAnnotation])
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if released != tc.wantReleased || remaining != 0 {
				t.Fatalf("released=%v remaining=%d, want released=%v: the cordon is this incident's "+
					"and the write that failed said nothing else", released, remaining, tc.wantReleased)
			}
			if got.Spec.Unschedulable {
				t.Fatal("the step reported the release, but the node is still cordoned")
			}
			if _, left := got.Annotations[cordonReasonAnnotation]; left {
				t.Fatal("the node was uncordoned but still carries KubeNeuron's cordon reason")
			}
		})
	}
}

// A node that has no Node object any more has nothing to release.
func TestAnUntrackedCordonReleaseOfAGoneNodeIsNothingToDo(t *testing.T) {
	client := fake.NewSimpleClientset()
	p := &Platform{client: client}
	released, remaining, err := p.ReleaseCordonOwners(context.Background(), "gpu-1",
		[]string{"inc-old", platform.LegacyCordonOwner(untrackedReason)})
	if err != nil || released || remaining != 0 {
		t.Fatalf("released=%v remaining=%d err=%v, want nothing to do", released, remaining, err)
	}
}

// A cordon that was replaced by another incident's between the read and the
// write is not this incident's, and stays exactly as the other one left it.
func TestAnUntrackedCordonReplacedAfterTheReadIsLeftAlone(t *testing.T) {
	const other = "kubeneuron: xid-79 (inc-other)"
	client := fake.NewSimpleClientset(untrackedCordonNode(nil))
	applyAPIServerPatchSemantics(client)
	calls := patchAnswers(t, client, func(n *corev1.Node) { n.Annotations[cordonReasonAnnotation] = other })
	p := &Platform{client: client}

	released, remaining, err := p.ReleaseCordonOwners(context.Background(), "gpu-1",
		[]string{"inc-old", platform.LegacyCordonOwner(untrackedReason)})
	if err != nil || released || remaining != 0 {
		t.Fatalf("released=%v remaining=%d err=%v; the cordon is another incident's now", released, remaining, err)
	}
	got := nodeState(t, client, "gpu-1")
	if !got.Spec.Unschedulable || got.Annotations[cordonReasonAnnotation] != other ||
		got.Annotations[doNotDisruptAnnotation] != "true" {
		t.Fatalf("another incident's cordon was changed: unschedulable=%v annotations=%v",
			got.Spec.Unschedulable, got.Annotations)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("patches = %d, want 1: the re-read shows another reason and writes nothing", n)
	}
}

// UncordonIfReason, called on its own, gives the same answers.
func TestUncordonIfReasonReadsTheNodeAgainAfterAFailedWrite(t *testing.T) {
	for name, tc := range map[string]struct {
		change       func(*corev1.Node)
		answer       []error
		wantReleased bool
		wantErr      func(error) bool
	}{
		"success":    {wantReleased: true},
		"422 once":   {answer: []error{invalidAnswer, nil}, wantReleased: true},
		"409 once":   {answer: []error{conflictAnswer, nil}, wantReleased: true},
		"422 always": {answer: []error{invalidAnswer}, wantErr: apierrors.IsInvalid},
		"404 on the write": {
			answer: []error{notFoundAnswer}, wantErr: apierrors.IsNotFound,
		},
		"replaced after the read": {
			change: func(n *corev1.Node) { n.Annotations[cordonReasonAnnotation] = "kubeneuron: xid-79 (inc-other)" },
		},
	} {
		t.Run(name, func(t *testing.T) {
			client := fake.NewSimpleClientset(untrackedCordonNode(nil))
			applyAPIServerPatchSemantics(client)
			patchAnswers(t, client, tc.change, tc.answer...)
			p := &Platform{client: client}

			released, err := p.UncordonIfReason(context.Background(), "gpu-1", untrackedReason)
			if tc.wantErr != nil {
				if err == nil || !tc.wantErr(err) || released {
					t.Fatalf("released=%v err=%v; a refused write must be an error", released, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if released != tc.wantReleased || nodeState(t, client, "gpu-1").Spec.Unschedulable == tc.wantReleased {
				t.Fatalf("released=%v, want %v", released, tc.wantReleased)
			}
		})
	}
}

// An upgrade-era cordon taken over by hand keeps its node down, and loses only
// KubeNeuron's annotations. A 422 or a 409 on that write is not dropped: the
// node is read again, and a takeover removed in the meantime takes the
// ordinary release.
func TestATakenOverUntrackedCordonClearsOurAnnotationsAfterAFailedWrite(t *testing.T) {
	owners := []string{"inc-old", platform.LegacyCordonOwner(untrackedReason)}
	for name, tc := range map[string]struct {
		change       func(*corev1.Node)
		answer       []error
		wantReleased bool
		wantErr      func(error) bool
	}{
		"success":    {},
		"409 once":   {answer: []error{conflictAnswer, nil}},
		"422 once":   {answer: []error{invalidAnswer, nil}},
		"422 always": {answer: []error{invalidAnswer}, wantErr: apierrors.IsInvalid},
		"409 always": {answer: []error{conflictAnswer}, wantErr: apierrors.IsConflict},
		"the takeover was removed after the read": {
			change:       func(n *corev1.Node) { delete(n.Annotations, cordonHandoffAnnotation) },
			wantReleased: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			client := fake.NewSimpleClientset(untrackedCordonNode(map[string]string{cordonHandoffAnnotation: "ops"}))
			applyAPIServerPatchSemantics(client)
			patchAnswers(t, client, tc.change, tc.answer...)
			p := &Platform{client: client}

			released, _, err := p.ReleaseCordonOwners(context.Background(), "gpu-1", owners)
			got := nodeState(t, client, "gpu-1")
			if tc.wantErr != nil {
				if err == nil || !tc.wantErr(err) {
					t.Fatalf("err = %v; a refused write must reach the step as an error", err)
				}
				if released || !got.Spec.Unschedulable || got.Annotations[cordonReasonAnnotation] != untrackedReason {
					t.Fatalf("released=%v unschedulable=%v reason=%q after a refused write",
						released, got.Spec.Unschedulable, got.Annotations[cordonReasonAnnotation])
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if released != tc.wantReleased || got.Spec.Unschedulable == tc.wantReleased {
				t.Fatalf("released=%v unschedulable=%v, want released=%v",
					released, got.Spec.Unschedulable, tc.wantReleased)
			}
			for _, ann := range []string{cordonReasonAnnotation, cordonRestoreAnnotation} {
				if _, left := got.Annotations[ann]; left {
					t.Fatalf("%s is still on the node; it keeps looking KubeNeuron-cordoned", ann)
				}
			}
			if !tc.wantReleased && got.Annotations[doNotDisruptAnnotation] != "true" {
				t.Fatal("the autoscaler pin of a node taken over by hand was removed")
			}
		})
	}
}
