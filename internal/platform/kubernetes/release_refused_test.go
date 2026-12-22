// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/kubeneuron/kubeneuron/internal/platform"
)

// A release the Kubernetes API answered and did not take is marked as refused,
// so the janitor can tell it from a release that never reached the write: a
// failed read, a timeout or a server error says nothing about whether the
// write would be taken. The API server's own answer stays in the chain.
func TestAReleaseTheAPIDidNotTakeIsMarkedRefused(t *testing.T) {
	counted := func() *corev1.Node {
		node := gpuNode("gpu-1", "8")
		node.Spec.Unschedulable = true
		node.Annotations = map[string]string{
			cordonOwnersAnnotation:  encodeCordonOwners([]string{"inc-1"}),
			cordonReasonAnnotation:  "kubeneuron: ecc-dbe (inc-1)",
			cordonRestoreAnnotation: "",
			doNotDisruptAnnotation:  "true",
		}
		return node
	}
	untracked := func() *corev1.Node { return untrackedCordonNode(nil) }
	takenOver := func() *corev1.Node {
		return untrackedCordonNode(map[string]string{cordonHandoffAnnotation: "ops"})
	}
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, "gpu-1",
		errors.New("admission webhook denied the request"))
	unavailable := apierrors.NewServiceUnavailable("etcd is not ready")
	timeout := apierrors.NewTimeoutError("request did not complete", 1)
	readFails := apierrors.NewInternalError(errors.New("etcd is not ready"))

	for shape, tc := range map[string]struct {
		node   func() *corev1.Node
		owners []string
	}{
		"counted cordon":              {node: counted, owners: []string{"inc-1"}},
		"untracked cordon":            {node: untracked, owners: []string{"inc-old", platform.LegacyCordonOwner(untrackedReason)}},
		"untracked cordon taken over": {node: takenOver, owners: []string{"inc-old", platform.LegacyCordonOwner(untrackedReason)}},
	} {
		for name, answer := range map[string]struct {
			write, read error
			refused     bool
			is          func(error) bool
		}{
			"422 on every attempt": {write: invalidAnswer, refused: true, is: apierrors.IsInvalid},
			"409 on every attempt": {write: conflictAnswer, refused: true, is: apierrors.IsConflict},
			"403 on the write":     {write: forbidden, refused: true, is: apierrors.IsForbidden},
			"503 on the write":     {write: unavailable, is: apierrors.IsServiceUnavailable},
			"timeout on the write": {write: timeout, is: apierrors.IsTimeout},
			"the read fails":       {read: readFails, is: apierrors.IsInternalError},
		} {
			t.Run(shape+"/"+name, func(t *testing.T) {
				client := fake.NewSimpleClientset(tc.node())
				applyAPIServerPatchSemantics(client)
				patchAnswers(t, client, nil, answer.write)
				if answer.read != nil {
					client.PrependReactor("get", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
						return true, nil, answer.read
					})
				}
				p := &Platform{client: client}

				released, _, err := p.ReleaseCordonOwners(context.Background(), "gpu-1", tc.owners)
				if err == nil || released {
					t.Fatalf("released=%v err=%v, want the release to fail", released, err)
				}
				if got := errors.Is(err, platform.ErrNodeChangeRefused); got != answer.refused {
					t.Fatalf("refused = %v for %v, want %v", got, err, answer.refused)
				}
				said := answer.write
				if answer.read != nil {
					said = answer.read
				}
				if !answer.is(err) || !strings.Contains(err.Error(), said.Error()) {
					t.Fatalf("err = %v lost the API server's answer", err)
				}
				var read *platform.CordonReadError
				if got := errors.As(err, &read); got != (answer.read != nil) || (got && !read.Release) {
					t.Fatalf("failed release read = %v for %v", got, err)
				}
				stored, err := client.Tracker().Get(nodesResource, "", "gpu-1")
				if err != nil {
					t.Fatal(err)
				}
				if !stored.(*corev1.Node).Spec.Unschedulable {
					t.Fatal("the node was uncordoned by a release that failed")
				}
				if _, kept := stored.(*corev1.Node).Annotations[cordonReasonAnnotation]; !kept {
					t.Fatal("a release that failed removed KubeNeuron's annotations")
				}
			})
		}
	}
}

// A cordon the Kubernetes API answered and did not take is marked as refused
// in the same way: a 403, or a 409 or 422 on every attempt. A failed read, a
// timeout or a server error is not. The API server's own answer stays in the
// chain, and the node is left as it was.
func TestACordonTheAPIDidNotTakeIsMarkedRefused(t *testing.T) {
	free := func() *corev1.Node { return gpuNode("gpu-1", "8") }
	heldByAnother := func() *corev1.Node {
		node := gpuNode("gpu-1", "8")
		node.Spec.Unschedulable = true
		node.Annotations = map[string]string{
			cordonOwnersAnnotation:  encodeCordonOwners([]string{"inc-other"}),
			cordonReasonAnnotation:  "kubeneuron: ecc-dbe (inc-other)",
			cordonRestoreAnnotation: "",
		}
		return node
	}
	readFails := apierrors.NewInternalError(errors.New("etcd is not ready"))

	for shape, node := range map[string]func() *corev1.Node{
		"node not cordoned":                 free,
		"node cordoned by another incident": heldByAnother,
	} {
		for name, answer := range map[string]struct {
			write, read error
			refused     bool
			attempts    int32
			is          func(error) bool
		}{
			"422 on every attempt": {write: invalidAnswer, refused: true, attempts: cordonPatchAttempts, is: apierrors.IsInvalid},
			"409 on every attempt": {write: conflictAnswer, refused: true, attempts: cordonPatchAttempts, is: apierrors.IsConflict},
			"403 on the write":     {write: forbiddenAnswer, refused: true, attempts: 1, is: apierrors.IsForbidden},
			"503 on the write":     {write: unavailableAnswer, attempts: 1, is: apierrors.IsServiceUnavailable},
			"timeout on the write": {write: timeoutAnswer, attempts: 1, is: apierrors.IsTimeout},
			"the read fails":       {read: readFails, is: apierrors.IsInternalError},
		} {
			t.Run(shape+"/"+name, func(t *testing.T) {
				before := node()
				client := fake.NewSimpleClientset(before)
				applyAPIServerPatchSemantics(client)
				patches := patchAnswers(t, client, nil, answer.write)
				if answer.read != nil {
					client.PrependReactor("get", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
						return true, nil, answer.read
					})
				}
				p := &Platform{client: client}

				err := p.CordonForOwner(context.Background(), "gpu-1", "successor-release/inc-1", "kubeneuron: removing an unused replacement")
				if err == nil {
					t.Fatal("the cordon succeeded, want it to fail")
				}
				if got := errors.Is(err, platform.ErrNodeChangeRefused); got != answer.refused {
					t.Fatalf("refused = %v for %v, want %v", got, err, answer.refused)
				}
				said := answer.write
				if answer.read != nil {
					said = answer.read
				}
				if !answer.is(err) || !strings.Contains(err.Error(), said.Error()) {
					t.Fatalf("err = %v lost the API server's answer", err)
				}
				var read *platform.CordonReadError
				if got := errors.As(err, &read); got != (answer.read != nil) || (got && read.Release) {
					t.Fatalf("failed cordon read = %v for %v", got, err)
				}
				if got := patches.Load(); got != answer.attempts {
					t.Fatalf("%d patches, want %d", got, answer.attempts)
				}
				stored, err := client.Tracker().Get(nodesResource, "", "gpu-1")
				if err != nil {
					t.Fatal(err)
				}
				after := stored.(*corev1.Node)
				if after.Spec.Unschedulable != before.Spec.Unschedulable ||
					after.Annotations[cordonOwnersAnnotation] != before.Annotations[cordonOwnersAnnotation] {
					t.Fatalf("a cordon that failed changed the node: unschedulable=%v owners=%q",
						after.Spec.Unschedulable, after.Annotations[cordonOwnersAnnotation])
				}
			})
		}
	}
}

func TestCordonReadAfterRejectedPatch(t *testing.T) {
	for name, rejected := range map[string]error{"conflict": conflictAnswer, "invalid": invalidAnswer} {
		for _, release := range []bool{false, true} {
			action := "cordon"
			if release {
				action = "release"
			}
			t.Run(name+"/"+action, func(t *testing.T) {
				node := gpuNode("gpu-1", "8")
				if release {
					node.Spec.Unschedulable = true
					node.Annotations = map[string]string{cordonOwnersAnnotation: encodeCordonOwners([]string{"inc-1"})}
				}
				client := fake.NewSimpleClientset(node)
				patches := patchAnswers(t, client, nil, rejected)
				client.PrependReactor("get", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
					if patches.Load() == 0 {
						return false, nil, nil
					}
					return true, nil, apierrors.NewServiceUnavailable("etcd is not ready")
				})
				p := &Platform{client: client}
				var err error
				if release {
					_, _, err = p.ReleaseCordonOwners(t.Context(), "gpu-1", []string{"inc-1"})
				} else {
					err = p.CordonForOwner(t.Context(), "gpu-1", "inc-1", "kubeneuron: ecc-dbe (inc-1)")
				}
				var read *platform.CordonReadError
				if !errors.As(err, &read) || read.Node != "gpu-1" || read.Release != release ||
					!apierrors.IsServiceUnavailable(err) || errors.Is(err, platform.ErrNodeChangeRefused) || patches.Load() != 1 {
					t.Fatalf("after %d patches: %v", patches.Load(), err)
				}
			})
		}
	}
}
