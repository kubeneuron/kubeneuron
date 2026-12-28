// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/owntext"
	"github.com/kubeneuron/kubeneuron/internal/platform"
)

func gpuNode(name string, gpus string) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if gpus != "" {
		n.Status.Capacity = corev1.ResourceList{"nvidia.com/gpu": resource.MustParse(gpus)}
	}
	return n
}

func pod(name string, owner *metav1.OwnerReference, phase corev1.PodPhase, mirror bool) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: k8stypes.UID("uid-" + name)},
		Spec:       corev1.PodSpec{NodeName: "n1"},
		Status:     corev1.PodStatus{Phase: phase},
	}
	if owner != nil {
		p.OwnerReferences = []metav1.OwnerReference{*owner}
	}
	if mirror {
		p.Annotations = map[string]string{corev1.MirrorPodAnnotationKey: "true"}
	}
	return p
}

func controllerRef(kind string) *metav1.OwnerReference {
	yes := true
	return &metav1.OwnerReference{Kind: kind, Name: "owner", Controller: &yes}
}

func TestListNodesFiltersOnGPUCapacity(t *testing.T) {
	gpu := gpuNode("gpu-1", "8")
	gpu.UID = k8stypes.UID("gpu-node-uid")
	client := fake.NewSimpleClientset(gpu, gpuNode("cpu-1", ""))
	p := &Platform{client: client}

	nodes, err := p.ListNodes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 1 || nodes[0].Name != "gpu-1" {
		t.Fatalf("nodes = %+v, want only gpu-1", nodes)
	}
	if len(nodes[0].GPUs) != 8 {
		t.Fatalf("gpu count = %d, want 8", len(nodes[0].GPUs))
	}
	if nodes[0].Platform != "kubernetes" {
		t.Fatalf("platform = %q", nodes[0].Platform)
	}
	if nodes[0].UID != "gpu-node-uid" {
		t.Fatalf("node UID = %q, want immutable Kubernetes UID", nodes[0].UID)
	}
}

// Once StartNodeCache syncs, ListNodes serves from the informer cache — same
// filtering, same shape — and tracks watch updates without touching the
// apiserver List path again (admission checks must not pay a round trip per
// destructive step).
func TestListNodesServesFromSyncedNodeCache(t *testing.T) {
	gpu := gpuNode("gpu-1", "8")
	client := fake.NewSimpleClientset(gpu, gpuNode("cpu-1", ""))
	p := &Platform{client: client}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	p.StartNodeCache(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for p.nodeLister.Load() == nil {
		if time.Now().After(deadline) {
			t.Fatal("node cache never synced")
		}
		time.Sleep(10 * time.Millisecond)
	}

	nodes, err := p.ListNodes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 1 || nodes[0].Name != "gpu-1" {
		t.Fatalf("cached nodes = %+v, want only gpu-1", nodes)
	}

	// A label change arriving through the watch is visible without a List.
	fresh := gpuNode("gpu-1", "8")
	fresh.Labels = map[string]string{"blast-radius": "yes"}
	if _, err := client.CoreV1().Nodes().Update(context.Background(), fresh, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		nodes, err = p.ListNodes(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(nodes) == 1 && nodes[0].Labels["blast-radius"] == "yes" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("cache never observed the label update; nodes = %+v", nodes)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestCordonSetsUnschedulableAndReason(t *testing.T) {
	client := fake.NewSimpleClientset(gpuNode("gpu-1", "8"))
	p := &Platform{client: client}
	ctx := context.Background()

	if err := p.Cordon(ctx, "gpu-1", "xid-79"); err != nil {
		t.Fatal(err)
	}
	n, err := client.CoreV1().Nodes().Get(ctx, "gpu-1", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !n.Spec.Unschedulable {
		t.Fatal("node must be unschedulable after Cordon")
	}
	if got := n.Annotations[cordonReasonAnnotation]; got != "xid-79" {
		t.Fatalf("cordon reason = %q, want xid-79", got)
	}

	if err := p.Uncordon(ctx, "gpu-1"); err != nil {
		t.Fatal(err)
	}
	n, err = client.CoreV1().Nodes().Get(ctx, "gpu-1", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if n.Spec.Unschedulable {
		t.Fatal("node must be schedulable after Uncordon")
	}
	if _, ok := n.Annotations[cordonReasonAnnotation]; ok {
		t.Fatal("cordon reason annotation must be cleared by Uncordon")
	}
}

func TestSkipDuringDrainMirrorsKubectl(t *testing.T) {
	for name, tc := range map[string]struct {
		pod   *corev1.Pod
		force bool
		skip  bool
	}{
		"replicaset pod is evicted":        {pod("p", controllerRef("ReplicaSet"), corev1.PodRunning, false), false, false},
		"daemonset pod is left alone":      {pod("p", controllerRef("DaemonSet"), corev1.PodRunning, false), false, true},
		"mirror pod is left alone":         {pod("p", nil, corev1.PodRunning, true), false, true},
		"succeeded pod is left alone":      {pod("p", nil, corev1.PodSucceeded, false), false, true},
		"unmanaged pod needs force":        {pod("p", nil, corev1.PodRunning, false), false, true},
		"unmanaged pod evicted with force": {pod("p", nil, corev1.PodRunning, false), true, false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := skipDuringDrain(tc.pod, tc.force); got != tc.skip {
				t.Fatalf("skipDuringDrain = %v, want %v", got, tc.skip)
			}
		})
	}
}

func TestDrainEvictsOnlyEvictablePods(t *testing.T) {
	rsPod := pod("app", controllerRef("ReplicaSet"), corev1.PodRunning, false)
	dsPod := pod("ds", controllerRef("DaemonSet"), corev1.PodRunning, false)
	bare := pod("bare", nil, corev1.PodRunning, false)
	client := fake.NewSimpleClientset(rsPod, dsPod, bare)

	var evicted []string
	client.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "eviction" {
			return false, nil, nil
		}
		ev := action.(k8stesting.CreateAction).GetObject().(*policyv1.Eviction)
		evicted = append(evicted, ev.Name)
		if err := client.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("pods"), ev.Namespace, ev.Name); err != nil {
			return true, nil, err
		}
		return true, nil, nil
	})

	p := &Platform{client: client}
	err := p.Drain(context.Background(), "n1", platform.DrainOptions{
		Timeout: 5 * time.Second, GracePeriod: platform.DrainUsePodGracePeriod,
	})
	// A pod with no controller is not evicted AND the drain must say so.
	//
	// This assertion used to be `err != nil -> fatal`, which encoded the
	// defect: the bare pod was skipped, Drain returned nil, and the ladder
	// rebooted a node with somebody's unmanaged job still on it. kubectl drain
	// aborts in exactly this case unless --force is given.
	if err == nil {
		t.Fatal("Drain reported success while a pod with no controller was left running; " +
			"nothing reschedules that pod, and the ladder's next rung reboots the node")
	}
	if !strings.Contains(err.Error(), "default/bare") || !owntext.Is(err) {
		t.Fatalf("the refusal does not name the pod a human has to deal with, or a reader does not get it: %v", err)
	}
	// And NOTHING was evicted. The refusal is a pre-flight, like kubectl's:
	// the first version collected the names inside the eviction loop, so it
	// destroyed the customer's managed pods, waited for them to terminate, and
	// only then failed — after which the ladder escalated and did it again at
	// every remaining rung, for a node it could never drain.
	if len(evicted) != 0 {
		t.Fatalf("evicted = %v; a drain that cannot succeed must not disrupt anything first", evicted)
	}
	// DaemonSet and unmanaged pods must survive a non-forced drain.
	for _, name := range []string{"ds", "bare"} {
		if _, err := client.CoreV1().Pods("default").Get(context.Background(), name, metav1.GetOptions{}); err != nil {
			t.Fatalf("pod %s must survive drain: %v", name, err)
		}
	}
}

// The refusal goes into the incident's history, so a node full of such pods
// does not make it longer than its limits.
func TestRefusedDrainNamesALimitedNumberOfPods(t *testing.T) {
	names := func(n, length int) (out []string) {
		for i := range n {
			out = append(out, fmt.Sprintf("team/%0*d", length-len("team/"), i))
		}
		return out
	}
	for name, tc := range map[string]struct {
		pods  []string
		shown int
	}{
		"one":                      {names(1, 20), 1},
		"at the limit":             {names(drainNamesPods, 20), drainNamesPods},
		"over the limit":           {names(drainNamesPods+1, 20), drainNamesPods},
		"long names":               {names(200, 317), drainNamesBytes / 317},
		"one name over the length": {names(2, drainNamesBytes+1), 1},
	} {
		t.Run(name, func(t *testing.T) {
			want := fmt.Sprintf("%d pod(s) on the node have no controller and cannot be evicted (%s", len(tc.pods), strings.Join(tc.pods[:tc.shown], ", "))
			if more := len(tc.pods) - tc.shown; more > 0 {
				want += fmt.Sprintf(" and %d more", more)
			}
			want += "); nothing would reschedule them, so this node cannot be drained — nothing was evicted"
			if err := refusedDrain(tc.pods); err.Error() != want || !owntext.Is(err) {
				t.Errorf("got %q\nwant %q", err, want)
			}
		})
	}
}

// TestDrainDoesNotTruncateThePodGracePeriod covers the workload with the most
// to lose on the node we are about to reset.
//
// DeleteOptions.GracePeriodSeconds overrides the pod spec in BOTH directions,
// and the drain passed a hardcoded 30s — so a job declaring
// terminationGracePeriodSeconds: 600 precisely so it could checkpoint on
// SIGTERM was SIGKILLed at 30 instead.
func TestDrainDoesNotTruncateThePodGracePeriod(t *testing.T) {
	long := int64(600)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "trainer", Namespace: "default", UID: "uid-trainer",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "rs",
				Controller: func() *bool { b := true; return &b }(),
			}},
		},
		Spec:   corev1.PodSpec{NodeName: "n1", TerminationGracePeriodSeconds: &long},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	client := fake.NewSimpleClientset(pod)

	var override *int64
	var sawEviction bool
	client.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "eviction" {
			return false, nil, nil
		}
		ev := action.(k8stesting.CreateAction).GetObject().(*policyv1.Eviction)
		sawEviction = true
		if ev.DeleteOptions != nil {
			override = ev.DeleteOptions.GracePeriodSeconds
		}
		return true, nil, client.Tracker().Delete(
			corev1.SchemeGroupVersion.WithResource("pods"), ev.Namespace, ev.Name)
	})

	p := &Platform{client: client}
	// A step budget that comfortably fits the pod's 600s: the pod keeps its own.
	if err := p.Drain(context.Background(), "n1", platform.DrainOptions{
		Timeout: 30 * time.Minute, GracePeriod: platform.DrainUsePodGracePeriod,
	}); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if !sawEviction {
		t.Fatal("no eviction was issued, so this test proves nothing")
	}
	if override != nil {
		t.Fatalf("the eviction overrode the pod's grace period with %ds; a job that asked for "+
			"%ds to checkpoint gets SIGKILL instead", *override, long)
	}
}

// TestDrainClampsAGracePeriodItCannotHonour covers the other side of the same
// decision.
//
// terminationGracePeriodSeconds is tenant-writable and unbounded. Honouring it
// unconditionally hands the drain's duration to whoever wrote the pod: a spec
// declaring far more than the step's budget cannot terminate inside it, so the
// drain times out, the step fails, and the incident climbs the whole ladder to
// NEEDS_HUMAN having repaired nothing. A tenant must not be able to deny
// remediation of the node they are running on.
func TestDrainClampsAGracePeriodItCannotHonour(t *testing.T) {
	day := int64(86400)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "squatter", Namespace: "default", UID: "uid-squatter",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "rs",
				Controller: func() *bool { b := true; return &b }(),
			}},
		},
		Spec:   corev1.PodSpec{NodeName: "n1", TerminationGracePeriodSeconds: &day},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	client := fake.NewSimpleClientset(pod)

	var override *int64
	client.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "eviction" {
			return false, nil, nil
		}
		ev := action.(k8stesting.CreateAction).GetObject().(*policyv1.Eviction)
		if ev.DeleteOptions != nil {
			override = ev.DeleteOptions.GracePeriodSeconds
		}
		return true, nil, client.Tracker().Delete(
			corev1.SchemeGroupVersion.WithResource("pods"), ev.Namespace, ev.Name)
	})

	p := &Platform{client: client}
	if err := p.Drain(context.Background(), "n1", platform.DrainOptions{
		Timeout: 10 * time.Minute, GracePeriod: platform.DrainUsePodGracePeriod,
	}); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if override == nil {
		t.Fatal("a pod asking for 24 hours against a 10-minute step was left unclamped; the drain " +
			"cannot finish, and the ladder escalates to a human having repaired nothing")
	}
	if *override <= 0 || *override >= day {
		t.Fatalf("clamped to %ds, want something inside the step budget and above zero", *override)
	}
}

// A PodDisruptionBudget rejection (HTTP 429) must be retried until the
// budget frees up, not surfaced as a step failure that escalates the ladder.
func TestDrainRetriesPDBBlockedEvictions(t *testing.T) {
	old := drainPollInterval
	drainPollInterval = 10 * time.Millisecond
	defer func() { drainPollInterval = old }()

	rsPod := pod("app", controllerRef("ReplicaSet"), corev1.PodRunning, false)
	client := fake.NewSimpleClientset(rsPod)

	attempts := 0
	client.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "eviction" {
			return false, nil, nil
		}
		attempts++
		if attempts <= 2 {
			return true, nil, apierrors.NewTooManyRequests("Cannot evict pod as it would violate the pod's disruption budget.", 1)
		}
		ev := action.(k8stesting.CreateAction).GetObject().(*policyv1.Eviction)
		if err := client.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("pods"), ev.Namespace, ev.Name); err != nil {
			return true, nil, err
		}
		return true, nil, nil
	})

	p := &Platform{client: client}
	if err := p.Drain(context.Background(), "n1", platform.DrainOptions{Timeout: 5 * time.Second, GracePeriod: 30 * time.Second}); err != nil {
		t.Fatalf("Drain must retry PDB rejections: %v", err)
	}
	if attempts != 3 {
		t.Fatalf("eviction attempts = %d, want 3 (two 429s then success)", attempts)
	}
}

// A permanently blocking PDB fails the drain only at the timeout, with an
// error naming the budget as the cause.
func TestDrainPermanentPDBBlockTimesOut(t *testing.T) {
	old := drainPollInterval
	drainPollInterval = 10 * time.Millisecond
	defer func() { drainPollInterval = old }()

	rsPod := pod("app", controllerRef("ReplicaSet"), corev1.PodRunning, false)
	client := fake.NewSimpleClientset(rsPod)
	client.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "eviction" {
			return false, nil, nil
		}
		return true, nil, budgetRefusal()
	})

	p := &Platform{client: client}
	err := p.Drain(context.Background(), "n1", platform.DrainOptions{Timeout: 100 * time.Millisecond, GracePeriod: 30 * time.Second})
	if err == nil {
		t.Fatal("permanently blocked drain must fail at the timeout")
	}
	wantStopped(t, err, context.DeadlineExceeded,
		"the eviction of 1 pod(s) was not confirmed (default/app); a disruption budget refused the eviction of 1 of them; kubectl get pdb -n <namespace> lists the budgets",
		"the eviction of 1 pod(s) was not confirmed; a disruption budget refused the eviction of 1 of them")
}

// wantStopped checks a drain that ended early.
func wantStopped(t *testing.T, err, cause error, detail, result string) {
	t.Helper()
	var stopped *platform.DrainStopped
	if !errors.As(err, &stopped) || !errors.Is(err, cause) {
		t.Fatalf("got %v, want a stopped drain because of %v", err, cause)
	}
	if stopped.Detail != detail || stopped.Result != result {
		t.Errorf("detail %q\nwant   %q\nresult %q\nwant   %q", stopped.Detail, detail, stopped.Result, result)
	}
}

// budgetRefusal is the API server's answer when a disruption budget refuses an
// eviction. Its message names the budget.
func budgetRefusal() error {
	err := apierrors.NewTooManyRequests("Cannot evict pod as it would violate the pod's disruption budget.", 0)
	err.ErrStatus.Details.Causes = append(err.ErrStatus.Details.Causes, metav1.StatusCause{
		Type: policyv1.DisruptionBudgetCause, Message: "The disruption budget secret-budget needs 1 healthy pods and has 1 currently",
	})
	return err
}

// A drain that ends early names the pods it was waiting for, says "disruption
// budget" only when the API did, and takes no text from the API's answer.
func TestStoppedDrainNamesThePodsItWaitedFor(t *testing.T) {
	old := drainPollInterval
	drainPollInterval = 10 * time.Millisecond
	defer func() { drainPollInterval = old }()

	busy := apierrors.NewTooManyRequests("secret-server is busy", 1)
	for name, tc := range map[string]struct {
		answer map[string]error // of an eviction, by pod; a missing one is accepted and the pod stays
		cancel bool
		detail string
		result string
	}{
		"a budget and a busy server": {
			answer: map[string]error{"a": busy, "b": budgetRefusal()},
			detail: "the eviction of 2 pod(s) was not confirmed (default/a, default/b); a disruption budget refused the eviction of 1 of them; kubectl get pdb -n <namespace> lists the budgets",
			result: "the eviction of 2 pod(s) was not confirmed; a disruption budget refused the eviction of 1 of them",
		},
		"a busy server only": {
			answer: map[string]error{"a": busy},
			detail: "the eviction of 1 pod(s) was not confirmed (default/a)",
			result: "the eviction of 1 pod(s) was not confirmed",
		},
		"accepted and still there": {
			detail: "2 pod(s) were still on the node (default/a, default/b)",
			result: "2 pod(s) were still on the node",
		},
		"cancelled": {
			cancel: true,
			detail: "2 pod(s) were still on the node (default/a, default/b)",
			result: "2 pod(s) were still on the node",
		},
	} {
		t.Run(name, func(t *testing.T) {
			client := fake.NewSimpleClientset(
				pod("b", controllerRef("ReplicaSet"), corev1.PodRunning, false),
				pod("a", controllerRef("ReplicaSet"), corev1.PodRunning, false))
			client.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
				if action.GetSubresource() != "eviction" {
					return false, nil, nil
				}
				ev := action.(k8stesting.CreateAction).GetObject().(*policyv1.Eviction)
				return true, nil, tc.answer[ev.Name]
			})
			ctx, cause, opts := context.Background(), context.DeadlineExceeded, platform.DrainOptions{Timeout: 100 * time.Millisecond}
			if tc.cancel {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				time.AfterFunc(50*time.Millisecond, cancel)
				cause, opts.Timeout = context.Canceled, 0
			}
			wantStopped(t, (&Platform{client: client}).Drain(ctx, "n1", opts), cause, tc.detail, tc.result)
		})
	}
}

// An eviction that fails for a reason other than "too many requests" ends the
// drain at once, on the first request and on a repeated one.
func TestDrainNamesThePodOfAFailedEviction(t *testing.T) {
	old := drainPollInterval
	drainPollInterval = time.Millisecond
	defer func() { drainPollInterval = old }()

	for _, refusals := range []int{0, 1} {
		client := fake.NewSimpleClientset(pod("app", controllerRef("ReplicaSet"), corev1.PodRunning, false))
		forbidden := apierrors.NewForbidden(corev1.Resource("pods"), "app", errors.New("secret-role"))
		seen := 0
		client.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if seen++; seen > refusals {
				return true, nil, forbidden
			}
			return true, nil, budgetRefusal()
		})
		err := (&Platform{client: client}).Drain(context.Background(), "n1", platform.DrainOptions{Timeout: 5 * time.Second})
		var failed *platform.EvictionFailed
		if !errors.As(err, &failed) || failed.Pod != "default/app" || !apierrors.IsForbidden(err) || owntext.Is(err) {
			t.Errorf("after %d refusals: got %v", refusals, err)
		}
	}
}

// The time can also run out inside a request. The drain then still says which
// pods it was waiting for, and says that pods are on the node only when the
// last list showed them there.
func TestDrainCutOffInsideARequestNamesThePods(t *testing.T) {
	old := drainPollInterval
	drainPollInterval = time.Millisecond
	defer func() { drainPollInterval = old }()

	for name, tc := range map[string]struct {
		verb  string
		after int    // requests of that kind answered before the cut
		names string // what the detail has after the result's text
		want  string
	}{
		"the first eviction": {"create", 0, " (default/app)", "the eviction of 1 pod(s) was not confirmed"},
		"a repeated eviction": {"create", 1, " (default/app); a disruption budget refused the eviction of 1 of them; kubectl get pdb -n <namespace> lists the budgets",
			"the eviction of 1 pod(s) was not confirmed; a disruption budget refused the eviction of 1 of them"},
		"a repeated list of the node": {"list", 2, " (default/app); the pods of the node could not be listed again",
			"1 pod(s) were last seen on the node; the pods of the node could not be listed again"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			client := fake.NewSimpleClientset(pod("app", controllerRef("ReplicaSet"), corev1.PodRunning, false))
			seen := 0
			client.PrependReactor("*", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
				if action.GetVerb() == tc.verb {
					if seen++; seen > tc.after {
						cancel()
						return true, nil, context.Canceled
					}
				}
				if action.GetSubresource() != "eviction" {
					return false, nil, nil
				}
				if tc.verb == "create" {
					return true, nil, budgetRefusal()
				}
				return true, nil, nil
			})
			err := (&Platform{client: client}).Drain(ctx, "n1", platform.DrainOptions{})
			what, _, _ := strings.Cut(tc.want, ";")
			wantStopped(t, err, context.Canceled, what+tc.names, tc.want)
		})
	}
}

// Without one successful list of the wait, the drain says nothing about pods.
func TestDrainWhoseWaitListedNothingNamesNoPods(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := fake.NewSimpleClientset(pod("app", controllerRef("ReplicaSet"), corev1.PodRunning, false))
	evicted := false
	client.PrependReactor("*", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		switch {
		case action.GetSubresource() == "eviction":
			evicted = true
			return true, nil, nil
		case evicted && action.GetVerb() == "list":
			cancel()
			return true, nil, context.Canceled
		}
		return false, nil, nil
	})
	err := (&Platform{client: client}).Drain(ctx, "n1", platform.DrainOptions{})
	var stopped *platform.DrainStopped
	if !evicted || !errors.Is(err, context.Canceled) || errors.As(err, &stopped) || strings.Contains(err.Error(), "app") {
		t.Errorf("evicted %v, got %v", evicted, err)
	}
}

// terminatingPod returns a running pod whose deletion was requested and that a
// finalizer keeps on the node, with a GPU limit.
func terminatingPod(name string, owner *metav1.OwnerReference, mirror bool) *corev1.Pod {
	p := pod(name, owner, corev1.PodRunning, mirror)
	now := metav1.Now()
	p.DeletionTimestamp = &now
	p.Finalizers = []string{"example.com/hold"}
	p.Spec.Containers = []corev1.Container{{
		Name: "main",
		Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
		},
	}}
	return p
}

// evictByDeleting makes every eviction delete its pod and records the names.
func evictByDeleting(client *fake.Clientset, evicted *[]string) {
	client.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "eviction" {
			return false, nil, nil
		}
		ev := action.(k8stesting.CreateAction).GetObject().(*policyv1.Eviction)
		*evicted = append(*evicted, ev.Name)
		return true, nil, client.Tracker().Delete(
			corev1.SchemeGroupVersion.WithResource("pods"), ev.Namespace, ev.Name)
	})
}

// A pod with no controller whose deletion was requested is not refused and
// not evicted, but its processes run until it is gone and can hold the GPU.
// Drain must not report the node drained before then.
func TestDrainWaitsForAnUnmanagedPodBeingDeleted(t *testing.T) {
	old := drainPollInterval
	drainPollInterval = 10 * time.Millisecond
	defer func() { drainPollInterval = old }()

	client := fake.NewSimpleClientset(
		pod("app", controllerRef("ReplicaSet"), corev1.PodRunning, false),
		terminatingPod("bare", nil, false))
	var evicted []string
	evictByDeleting(client, &evicted)
	lists := make(chan struct{}, 1)
	client.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		select {
		case lists <- struct{}{}:
		default:
		}
		return false, nil, nil
	})

	p := &Platform{client: client}
	done := make(chan error, 1)
	go func() {
		done <- p.Drain(context.Background(), "n1", platform.DrainOptions{
			Timeout: 10 * time.Second, GracePeriod: platform.DrainUsePodGracePeriod,
		})
	}()
	// The listing before the evictions, then polls of waitDrained.
	for range 4 {
		select {
		case <-lists:
		case err := <-done:
			t.Fatalf("Drain returned (%v) while default/bare, being deleted, still holds the GPU", err)
		case <-time.After(5 * time.Second):
			t.Fatal("Drain stopped listing the node's pods")
		}
	}
	if err := client.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("pods"), "default", "bare"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Drain after the pod is gone: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Drain did not end after the pod being deleted was gone")
	}
	if !slices.Equal(evicted, []string{"app"}) {
		t.Fatalf("evicted = %v, want [app]: a pod being deleted is not evicted again", evicted)
	}
}

// If such a pod stays, the drain fails at its timeout and names it.
func TestDrainTimesOutOnAnUnmanagedPodThatStays(t *testing.T) {
	old := drainPollInterval
	drainPollInterval = 10 * time.Millisecond
	defer func() { drainPollInterval = old }()

	client := fake.NewSimpleClientset(terminatingPod("bare", nil, false))
	var evicted []string
	evictByDeleting(client, &evicted)

	p := &Platform{client: client}
	err := p.Drain(context.Background(), "n1", platform.DrainOptions{
		Timeout: 100 * time.Millisecond, GracePeriod: platform.DrainUsePodGracePeriod,
	})
	if err == nil {
		t.Fatal("Drain reported success while default/bare, being deleted, was still on the node")
	}
	if want := "1 pod(s) were still on the node (default/bare)"; !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %v, want it to contain %q", err, want)
	}
	if len(evicted) != 0 {
		t.Fatalf("evicted = %v, want none", evicted)
	}
}

// DaemonSet and mirror pods are left alone by a drain, also while they are
// being deleted, and so is a finished pod.
func TestDrainDoesNotWaitForInfrastructurePodsBeingDeleted(t *testing.T) {
	old := drainPollInterval
	drainPollInterval = 10 * time.Millisecond
	defer func() { drainPollInterval = old }()

	finished := terminatingPod("done", nil, false)
	finished.Status.Phase = corev1.PodSucceeded
	client := fake.NewSimpleClientset(
		terminatingPod("ds", controllerRef("DaemonSet"), false),
		terminatingPod("mirror", nil, true),
		finished)
	var evicted []string
	evictByDeleting(client, &evicted)

	p := &Platform{client: client}
	if err := p.Drain(context.Background(), "n1", platform.DrainOptions{
		Timeout: 5 * time.Second, GracePeriod: platform.DrainUsePodGracePeriod,
	}); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if len(evicted) != 0 {
		t.Fatalf("evicted = %v, want none", evicted)
	}
}

func TestNodeWorkloadsReportsGPUUsage(t *testing.T) {
	gpuPod := pod("training", controllerRef("ReplicaSet"), corev1.PodRunning, false)
	gpuPod.Spec.Containers = []corev1.Container{{
		Name: "main",
		Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
		},
	}}
	client := fake.NewSimpleClientset(gpuPod, pod("web", controllerRef("ReplicaSet"), corev1.PodRunning, false))
	p := &Platform{client: client}

	workloads, err := p.NodeWorkloads(context.Background(), "n1")
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]bool{}
	for _, w := range workloads {
		byName[w.Name] = w.UsesGPU
	}
	if !byName["training"] || byName["web"] {
		t.Fatalf("GPU usage detection wrong: %v", byName)
	}
}

// A hardcoded nvidia.com/gpu made two failures silent: an AMD or Intel node
// inventoried as zero GPUs, and evict_gpu_workload reporting success while
// leaving live jobs on a device about to be reset. The matcher is the fix, so
// it carries the regression.
func TestAcceleratorResourceMatchingIsVendorNeutral(t *testing.T) {
	accelerators := []string{
		"nvidia.com/gpu",
		"amd.com/gpu",
		"gpu.intel.com/i915",
		"gpu.intel.com/xe",
		"nvidia.com/mig-1g.5gb",
	}
	for _, name := range accelerators {
		if !isAcceleratorResource(corev1.ResourceName(name)) {
			t.Errorf("%s must be recognised as an accelerator — an unrecognised one silently skips eviction", name)
		}
	}
	notAccelerators := []string{
		"cpu", "memory", "ephemeral-storage",
		"hugepages-2Mi",
		"example.com/fpga",
		"example.com/gpumemory",
	}
	for _, name := range notAccelerators {
		if isAcceleratorResource(corev1.ResourceName(name)) {
			t.Errorf("%s must not be treated as an accelerator", name)
		}
	}
}

// TestFleetMembershipRejectsLookalikeResources pins the blast-radius side of
// the accelerator matcher. A resource that merely has a GPU-ish shape must
// not admit a machine to the fleet: everything in the fleet is a machine a
// playbook may cordon, drain and reboot.
func TestFleetMembershipRejectsLookalikeResources(t *testing.T) {
	cases := []struct {
		name     string
		capacity corev1.ResourceList
		want     bool
		wantGPUs int
	}{
		{"nvidia whole device", corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("8")}, true, 8},
		{"amd whole device", corev1.ResourceList{"amd.com/gpu": resource.MustParse("4")}, true, 4},
		{"intel family", corev1.ResourceList{"gpu.intel.com/i915": resource.MustParse("2")}, true, 2},
		// A partition count is not a device count: reporting it would put a
		// fabricated capacity number in front of whoever pays for the fleet.
		// Zero means unknown until the agent registers the real devices.
		{"mig partitions only", corev1.ResourceList{"nvidia.com/mig-1g.5gb": resource.MustParse("7")}, true, 0},
		{
			"mixed strategy counts silicon once",
			corev1.ResourceList{
				"nvidia.com/gpu":        resource.MustParse("2"),
				"nvidia.com/mig-1g.5gb": resource.MustParse("14"),
			},
			true, 2,
		},
		{
			"gpu memory is not a device count",
			corev1.ResourceList{"aliyun.com/gpu-mem": resource.MustParse("16384")},
			true, 0,
		},
		{
			"third-party licence counter is not a GPU",
			corev1.ResourceList{"example.com/gpu-licence": resource.MustParse("100")},
			false, 0,
		},
		{"cpu only", corev1.ResourceList{"cpu": resource.MustParse("64")}, false, 0},
		{"unqualified gpu name", corev1.ResourceList{"gpu": resource.MustParse("1")}, false, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := nodeAdvertisesAccelerator(tc.capacity); got != tc.want {
				t.Errorf("nodeAdvertisesAccelerator = %v, want %v", got, tc.want)
			}
			if got := acceleratorCount(tc.capacity, nil); got != tc.wantGPUs {
				t.Errorf("acceleratorCount = %d, want %d", got, tc.wantGPUs)
			}
		})
	}
}

// TestEvictionMatcherStaysGenerous is the other half of the asymmetry: on the
// eviction path an unrecognised vendor must still count as holding a device,
// because failing to evict leaves a live job on hardware about to be reset.
func TestEvictionMatcherStaysGenerous(t *testing.T) {
	unknownVendor := pod("training", controllerRef("ReplicaSet"), corev1.PodRunning, false)
	unknownVendor.Spec.Containers = []corev1.Container{{
		Name: "main",
		Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{"newvendor.example/gpu": resource.MustParse("1")},
		},
	}}
	if !podUsesGPU(unknownVendor) {
		t.Fatal("pod holding an unrecognised vendor's GPU was not seen as a GPU workload; " +
			"it would be left running on a device under remediation")
	}
	if nodeAdvertisesAccelerator(corev1.ResourceList{"newvendor.example/gpu": resource.MustParse("1")}) {
		t.Fatal("the same unrecognised resource admitted a node to the fleet; " +
			"fleet membership must be the conservative side")
	}
}

// TestUncordonRestoresMarksItDidNotPlace covers the node somebody else was
// already holding.
//
// Both things Cordon writes may already belong to another party: a human who
// ran `kubectl cordon`, or an operator who pinned the node with
// karpenter.sh/do-not-disrupt because a long training job is on it — which is
// precisely what that annotation is for. Uncordon used to null both
// unconditionally, so a KubeNeuron cordon/uncordon cycle handed Karpenter a
// node its owner had deliberately pinned and returned to the scheduler a node
// a human had deliberately removed from it.
func TestUncordonRestoresMarksItDidNotPlace(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "n1",
			Annotations: map[string]string{doNotDisruptAnnotation: "true"},
		},
		Spec: corev1.NodeSpec{Unschedulable: true}, // a human cordoned it
	}
	client := fake.NewSimpleClientset(node)
	p := &Platform{client: client}
	ctx := context.Background()

	if err := p.Cordon(ctx, "n1", "incident inc-1"); err != nil {
		t.Fatal(err)
	}
	if err := p.Uncordon(ctx, "n1"); err != nil {
		t.Fatal(err)
	}

	got, err := client.CoreV1().Nodes().Get(ctx, "n1", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !got.Spec.Unschedulable {
		t.Fatal("a node a human had cordoned came back schedulable after our cordon/uncordon cycle")
	}
	if _, pinned := got.Annotations[doNotDisruptAnnotation]; !pinned {
		t.Fatal("karpenter.sh/do-not-disrupt was deleted; Karpenter is now free to consolidate a " +
			"node its owner pinned, and that annotation exists to stop exactly that")
	}
	if _, held := got.Annotations[cordonReasonAnnotation]; held {
		t.Fatal("our own cordon record survived the uncordon")
	}
}

// TestUncordonReleasesAMarkItDidPlace: the ordinary case must still work, or
// the fix above would strand every node this product cordons.
func TestUncordonReleasesAMarkItDidPlace(t *testing.T) {
	client := fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n2"}})
	p := &Platform{client: client}
	ctx := context.Background()

	if err := p.Cordon(ctx, "n2", "incident inc-2"); err != nil {
		t.Fatal(err)
	}
	if err := p.Uncordon(ctx, "n2"); err != nil {
		t.Fatal(err)
	}
	got, err := client.CoreV1().Nodes().Get(ctx, "n2", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Spec.Unschedulable {
		t.Fatal("a node we cordoned ourselves was not released")
	}
	if _, pinned := got.Annotations[doNotDisruptAnnotation]; pinned {
		t.Fatal("our own do-not-disrupt pin survived the uncordon")
	}
}

// TestUncordonWithNoRecordDoesNotClearSomebodysPin covers the node cordoned by
// a build that predates the cordon-restore record and still held across the
// upgrade — the annotations live on the Node and survive the controller.
//
// An empty record means "we looked, and the node was clean". An ABSENT one
// means "we do not know". Splitting a missing key yields the same thing for
// both, which resolves the unknown case in the fail-open direction and deletes
// a karpenter.sh/do-not-disrupt somebody else placed — the exact harm the
// record was added to prevent.
func TestUncordonWithNoRecordDoesNotClearSomebodysPin(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "n1",
			Annotations: map[string]string{
				cordonReasonAnnotation: "kubeneuron: fell-off-bus (inc-1)",
				doNotDisruptAnnotation: "true", // a human's pin
				// deliberately NO cordonRestoreAnnotation
			},
		},
		Spec: corev1.NodeSpec{Unschedulable: true},
	}
	client := fake.NewSimpleClientset(node)
	p := &Platform{client: client}

	if err := p.Uncordon(context.Background(), "n1"); err != nil {
		t.Fatal(err)
	}
	got, err := client.CoreV1().Nodes().Get(context.Background(), "n1", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, pinned := got.Annotations[doNotDisruptAnnotation]; !pinned {
		t.Fatal("with no record of what was there before, the uncordon deleted a do-not-disrupt " +
			"annotation it cannot know it placed; Karpenter is now free to consolidate the node")
	}
	// And the cordon is kept, for the same reason as the pin.
	//
	// This assertion is the reverse of what it said a round ago, and the
	// reversal is the point. The first version released the cordon so that a
	// node cordoned by a pre-record build would not be stranded across the
	// upgrade — a real cost, and the reason it was written that way. But it
	// applied the two marks asymmetrically for no stated reason, and the
	// asymmetry ran toward the worse outcome: the single most common way a
	// node is already cordoned when a remediation opens on it is that an
	// engineer typed kubectl cordon, and releasing that puts tenant work back
	// on a machine somebody is physically working on, with nothing in the
	// audit trail naming who released it.
	//
	// Stranded capacity is recoverable by one kubectl command and is visible
	// in kubectl get nodes. The other direction is neither.
	if !got.Spec.Unschedulable {
		t.Fatal("with no record of what was there before, the uncordon released a cordon it " +
			"cannot know it placed; if a human cordoned this node, tenant work is now " +
			"scheduling onto a machine they deliberately took out of service")
	}
	// Our own annotations must go, so the node reads as a plain human cordon
	// rather than a KubeNeuron cordon nothing will ever clean up.
	if _, ours := got.Annotations[cordonReasonAnnotation]; ours {
		t.Fatal("the node kept a KubeNeuron cordon reason it will never be released by; it is " +
			"now stranded AND invisible, which is the worst of both")
	}
}

// --- shared cordons: one node, several remediations ---------------------------
//
// A node has many GPUs and an incident is per (target, class), so two of them
// can be remediating two GPUs of one machine at the same time. Everything below
// covers what that does to a cordon whose state used to be a single reason and a
// single restore snapshot.

// applyAPIServerPatchSemantics makes the fake client answer a JSON Patch that
// does not apply the way a real apiserver does.
//
// The fake applies patches in-process and hands back the patch library's own
// error; an apiserver turns every such failure — a failed `test` operation, a
// `remove` of an annotation that is no longer there — into HTTP 422, which
// client-go surfaces as apierrors.Invalid. Without this, every test below would
// exercise a failure mode that cannot happen against a cluster, and the retry
// paths would never be reached at all.
func applyAPIServerPatchSemantics(client *fake.Clientset) {
	react := k8stesting.ObjectReaction(client.Tracker())
	client.PrependReactor("patch", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		handled, obj, err := react(action)
		var status apierrors.APIStatus
		if err != nil && !errors.As(err, &status) {
			return handled, nil, apierrors.NewInvalid(
				schema.GroupKind{Kind: "Node"}, action.(k8stesting.PatchAction).GetName(), nil)
		}
		return handled, obj, err
	})
}

func nodeState(t *testing.T, client *fake.Clientset, name string) *corev1.Node {
	t.Helper()
	got, err := client.CoreV1().Nodes().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// TestOneOwnerLeavingDoesNotReleaseANodeAnotherIsStillRemediating is the defect
// this whole mechanism exists for.
//
// Two incidents on two GPUs of one node both cordon it. Under a single reason
// annotation the second cordon overwrote the first, and the first incident's
// uncordon then released the machine outright: the scheduler put tenant work
// onto a node whose other GPU was about to be reset.
func TestOneOwnerLeavingDoesNotReleaseANodeAnotherIsStillRemediating(t *testing.T) {
	client := fake.NewSimpleClientset(gpuNode("gpu-1", "8"))
	applyAPIServerPatchSemantics(client)
	p := &Platform{client: client}
	ctx := context.Background()

	if err := p.CordonForOwner(ctx, "gpu-1", "inc-1", "kubeneuron: ecc-dbe (inc-1)"); err != nil {
		t.Fatal(err)
	}
	if err := p.CordonForOwner(ctx, "gpu-1", "inc-2", "kubeneuron: xid-79 (inc-2)"); err != nil {
		t.Fatal(err)
	}

	released, remaining, err := p.ReleaseCordonOwners(ctx, "gpu-1", []string{"inc-1"})
	if err != nil {
		t.Fatal(err)
	}
	if released || remaining != 1 {
		t.Fatalf("released=%v remaining=%d; inc-2 is still remediating a GPU on this node", released, remaining)
	}
	got := nodeState(t, client, "gpu-1")
	if !got.Spec.Unschedulable {
		t.Fatal("the node came back schedulable when the FIRST of two remediations finished; the " +
			"scheduler puts tenant work onto a machine whose other GPU is about to be reset")
	}
	if _, pinned := got.Annotations[doNotDisruptAnnotation]; !pinned {
		t.Fatal("the autoscaler pin was lifted while a remediation is still running, so Karpenter " +
			"is free to consolidate the node out from under it")
	}
	if got.Annotations[cordonOwnersAnnotation] != `["inc-2"]` {
		t.Fatalf("owner set = %q, want only the remediation that has not finished",
			got.Annotations[cordonOwnersAnnotation])
	}

	// And the last one out does return the node to service, or this would strand
	// every node the product ever cordons.
	released, remaining, err = p.ReleaseCordonOwners(ctx, "gpu-1", []string{"inc-2"})
	if err != nil {
		t.Fatal(err)
	}
	if !released || remaining != 0 {
		t.Fatalf("released=%v remaining=%d, want the last owner out to release the node", released, remaining)
	}
	got = nodeState(t, client, "gpu-1")
	if got.Spec.Unschedulable {
		t.Fatal("the last remediation finished and the node stayed cordoned: a healthy GPU node is " +
			"out of the fleet with nothing left running to put it back")
	}
	for _, ann := range []string{cordonOwnersAnnotation, cordonReasonAnnotation, cordonRestoreAnnotation, doNotDisruptAnnotation} {
		if _, present := got.Annotations[ann]; present {
			t.Fatalf("annotation %s survived the last release; the janitor reads it as a cordon this "+
				"product still owns", ann)
		}
	}
}

// TestTheRestoreSnapshotIsWrittenOnceByTheFirstOwner covers what a second
// cordon must NOT do to the record of what the node looked like before any of
// this started.
//
// A human cordoned this node and pinned it with karpenter.sh/do-not-disrupt
// because a long training job is on it. If the second incident to arrive
// overwrites the snapshot, it records OUR cordon and OUR pin as the node's
// original state — and then the last release either hands a human's cordon back
// to the scheduler or leaves the node pinned and cordoned with nobody's name on
// it.
// Each case starts in a state our own cordon does NOT produce, so a snapshot
// taken by the second owner — which would record our cordon and our pin as the
// node's original state — cannot pass by coincidence.
func TestTheRestoreSnapshotIsWrittenOnceByTheFirstOwner(t *testing.T) {
	for name, tc := range map[string]struct {
		cordoned, pinned bool
		want             string
	}{
		// A human ran kubectl cordon on a node nobody had pinned.
		"cordoned by a human": {cordoned: true, want: "unschedulable"},
		// An operator pinned a node around a long training job, but left it
		// schedulable.
		"pinned by an operator": {pinned: true, want: "do-not-disrupt"},
	} {
		t.Run(name, func(t *testing.T) {
			start := gpuNode("gpu-1", "8")
			start.Spec.Unschedulable = tc.cordoned
			start.Annotations = map[string]string{}
			if tc.pinned {
				start.Annotations[doNotDisruptAnnotation] = "true"
			}
			client := fake.NewSimpleClientset(start)
			applyAPIServerPatchSemantics(client)
			p := &Platform{client: client}
			ctx := context.Background()

			if err := p.CordonForOwner(ctx, "gpu-1", "inc-1", "kubeneuron: ecc-dbe (inc-1)"); err != nil {
				t.Fatal(err)
			}
			if err := p.CordonForOwner(ctx, "gpu-1", "inc-2", "kubeneuron: xid-79 (inc-2)"); err != nil {
				t.Fatal(err)
			}
			if got := nodeState(t, client, "gpu-1").Annotations[cordonRestoreAnnotation]; got != tc.want {
				t.Fatalf("restore record = %q after a second owner joined, want %q — the state the "+
					"FIRST owner found. Anything else records our own cordon and our own pin as the "+
					"node's original state, and the last release then either leaves the machine "+
					"cordoned with nobody's name on it or hands back one a human took out of service",
					got, tc.want)
			}

			if _, _, err := p.ReleaseCordonOwners(ctx, "gpu-1", []string{"inc-1"}); err != nil {
				t.Fatal(err)
			}
			if _, _, err := p.ReleaseCordonOwners(ctx, "gpu-1", []string{"inc-2"}); err != nil {
				t.Fatal(err)
			}
			got := nodeState(t, client, "gpu-1")
			if got.Spec.Unschedulable != tc.cordoned {
				t.Fatalf("unschedulable = %v after two remediations came and went, want %v: a cordon "+
					"a human placed must survive, and one we placed must not",
					got.Spec.Unschedulable, tc.cordoned)
			}
			if _, pinned := got.Annotations[doNotDisruptAnnotation]; pinned != tc.pinned {
				t.Fatalf("do-not-disrupt present = %v, want %v: a pin its owner placed around a long "+
					"training job must survive, and ours must be lifted or the autoscaler is blocked "+
					"on this node forever", pinned, tc.pinned)
			}
		})
	}
}

// TestReleasingAnOwnerThatIsNotThereIsANoOp covers the replay.
//
// Steps are retried and re-driven after a controller restart, and the janitor
// asks about the same node on every reconcile tick. A release that already
// happened must be silent: an error here fails a playbook that has nothing left
// to do and escalates an incident that was finished.
func TestReleasingAnOwnerThatIsNotThereIsANoOp(t *testing.T) {
	client := fake.NewSimpleClientset(gpuNode("gpu-1", "8"))
	applyAPIServerPatchSemantics(client)
	p := &Platform{client: client}
	ctx := context.Background()
	if err := p.CordonForOwner(ctx, "gpu-1", "inc-1", "kubeneuron: ecc-dbe (inc-1)"); err != nil {
		t.Fatal(err)
	}
	if err := p.CordonForOwner(ctx, "gpu-1", "inc-2", "kubeneuron: xid-79 (inc-2)"); err != nil {
		t.Fatal(err)
	}

	// An incident that never held this node at all.
	released, remaining, err := p.ReleaseCordonOwners(ctx, "gpu-1", []string{"inc-elsewhere"})
	if err != nil {
		t.Fatalf("releasing an owner that is not on the node returned %v; a replayed or retried step "+
			"must not fail the playbook that owns it", err)
	}
	if released || remaining != 2 {
		t.Fatalf("released=%v remaining=%d; a stranger's release must change nothing", released, remaining)
	}

	// The same owner leaving twice.
	if _, _, err := p.ReleaseCordonOwners(ctx, "gpu-1", []string{"inc-1"}); err != nil {
		t.Fatal(err)
	}
	released, remaining, err = p.ReleaseCordonOwners(ctx, "gpu-1", []string{"inc-1"})
	if err != nil {
		t.Fatalf("a repeated release returned %v, want silence", err)
	}
	if released || remaining != 1 {
		t.Fatalf("released=%v remaining=%d on a repeated release", released, remaining)
	}
	if !nodeState(t, client, "gpu-1").Spec.Unschedulable {
		t.Fatal("a repeated release of an owner that had already left uncordoned a node inc-2 is " +
			"still remediating")
	}
}

// TestALostRaceOnTheOwnerSetDoesNotReleaseTheNode covers two controllers, or a
// step and a janitor pass, writing the set at the same moment.
//
// The owner set is one annotation, so a read-modify-write drops whatever landed
// between the read and the write. Here inc-1 reads the node a moment before
// inc-2 joins: without the compare-and-swap it computes "I was the only owner",
// restores the node, and hands the scheduler a machine inc-2 is about to reset a
// GPU on.
func TestALostRaceOnTheOwnerSetDoesNotReleaseTheNode(t *testing.T) {
	client := fake.NewSimpleClientset(gpuNode("gpu-1", "8"))
	applyAPIServerPatchSemantics(client)
	p := &Platform{client: client}
	ctx := context.Background()
	if err := p.CordonForOwner(ctx, "gpu-1", "inc-1", "kubeneuron: ecc-dbe (inc-1)"); err != nil {
		t.Fatal(err)
	}
	if err := p.CordonForOwner(ctx, "gpu-1", "inc-2", "kubeneuron: xid-79 (inc-2)"); err != nil {
		t.Fatal(err)
	}

	// The first read of the release below sees the node as it was before inc-2
	// joined; the live object already has both owners.
	react := k8stesting.ObjectReaction(client.Tracker())
	stale := true
	client.PrependReactor("get", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		handled, obj, err := react(action)
		if err != nil || !stale {
			return handled, obj, err
		}
		stale = false
		node := obj.(*corev1.Node).DeepCopy()
		node.Annotations[cordonOwnersAnnotation] = `["inc-1"]`
		return handled, node, nil
	})

	released, remaining, err := p.ReleaseCordonOwners(ctx, "gpu-1", []string{"inc-1"})
	if err != nil {
		t.Fatal(err)
	}
	if released || remaining != 1 {
		t.Fatalf("released=%v remaining=%d; the release was computed from a set that inc-2 had "+
			"already joined", released, remaining)
	}
	got := nodeState(t, client, "gpu-1")
	if !got.Spec.Unschedulable {
		t.Fatal("a release that lost the race on the owner set uncordoned the node anyway; the " +
			"scheduler puts tenant work onto a machine whose GPU is about to be reset")
	}
	if got.Annotations[cordonOwnersAnnotation] != `["inc-2"]` {
		t.Fatalf("owner set = %q; the retry must recompute against the set that is actually there, "+
			"not force the stale one over it", got.Annotations[cordonOwnersAnnotation])
	}
}

// TestTwoOwnersJoiningAtOnceKeepBothHolds is the same race on the way in. A
// cordon that silently drops the other incident's entry is a node that will be
// released while that incident is still working on it — the defect, just one
// step earlier.
func TestTwoOwnersJoiningAtOnceKeepBothHolds(t *testing.T) {
	client := fake.NewSimpleClientset(gpuNode("gpu-1", "8"))
	applyAPIServerPatchSemantics(client)
	p := &Platform{client: client}
	ctx := context.Background()
	if err := p.CordonForOwner(ctx, "gpu-1", "inc-1", "kubeneuron: ecc-dbe (inc-1)"); err != nil {
		t.Fatal(err)
	}

	// inc-2 reads the node before inc-1 cordoned it.
	react := k8stesting.ObjectReaction(client.Tracker())
	stale := true
	client.PrependReactor("get", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		handled, obj, err := react(action)
		if err != nil || !stale {
			return handled, obj, err
		}
		stale = false
		node := obj.(*corev1.Node).DeepCopy()
		delete(node.Annotations, cordonOwnersAnnotation)
		return handled, node, nil
	})
	if err := p.CordonForOwner(ctx, "gpu-1", "inc-2", "kubeneuron: xid-79 (inc-2)"); err != nil {
		t.Fatal(err)
	}
	if got := nodeState(t, client, "gpu-1").Annotations[cordonOwnersAnnotation]; got != `["inc-1","inc-2"]` {
		t.Fatalf("owner set = %q, want both holds; an entry dropped here is a node released while "+
			"the remediation that lost it is still resetting a GPU", got)
	}
}

// TestACordonFromABuildWithoutOwnerSetsIsNotForgotten covers the upgrade.
//
// The annotations live on the Node and survive the controller, so an upgrade
// finds nodes cordoned by the previous build: a reason, a restore record, and no
// owner set at all. The remediation that placed one may still be running, and if
// the next incident to cordon that node simply starts a fresh owner set, the
// older incident becomes invisible — and the newcomer's release hands back a
// machine that is still being worked on.
func TestACordonFromABuildWithoutOwnerSetsIsNotForgotten(t *testing.T) {
	const oldReason = "kubeneuron: ecc-dbe (inc-old)"
	previousBuild := gpuNode("gpu-1", "8")
	previousBuild.Spec.Unschedulable = true
	previousBuild.Annotations = map[string]string{
		cordonReasonAnnotation:  oldReason,
		cordonRestoreAnnotation: "", // we looked, the node was clean
		doNotDisruptAnnotation:  "true",
	}
	client := fake.NewSimpleClientset(previousBuild)
	applyAPIServerPatchSemantics(client)
	p := &Platform{client: client}
	ctx := context.Background()

	if err := p.CordonForOwner(ctx, "gpu-1", "inc-new", "kubeneuron: xid-79 (inc-new)"); err != nil {
		t.Fatal(err)
	}
	owners := nodeState(t, client, "gpu-1").Annotations[cordonOwnersAnnotation]
	if !strings.Contains(owners, platform.LegacyCordonOwner(oldReason)) {
		t.Fatalf("owner set = %q; the remediation that cordoned this node before the upgrade is not "+
			"in it, so the next release will hand back a machine it is still working on", owners)
	}

	released, remaining, err := p.ReleaseCordonOwners(ctx, "gpu-1", []string{"inc-new", platform.LegacyCordonOwner("kubeneuron: xid-79 (inc-new)")})
	if err != nil {
		t.Fatal(err)
	}
	if released || remaining != 1 {
		t.Fatalf("released=%v remaining=%d, want the pre-upgrade remediation still holding the node",
			released, remaining)
	}
	if !nodeState(t, client, "gpu-1").Spec.Unschedulable {
		t.Fatal("the incident that cordoned this node before the upgrade lost its hold, and the node " +
			"went back into service in the middle of its remediation")
	}

	// The pre-upgrade incident reaches its own uncordon step on the new build.
	// It knows itself by its incident ID and by the reason its cordon carried.
	released, _, err = p.ReleaseCordonOwners(ctx, "gpu-1", []string{"inc-old", platform.LegacyCordonOwner(oldReason)})
	if err != nil {
		t.Fatal(err)
	}
	if !released {
		t.Fatal("a node cordoned before the upgrade could not be released by the very incident that " +
			"cordoned it; it is stranded out of the fleet until a human notices")
	}
	if nodeState(t, client, "gpu-1").Spec.Unschedulable {
		t.Fatal("the last hold was dropped and the node stayed cordoned")
	}
}

// TestAnUntrackedCordonIsReleasedOnlyByItsOwnReason: the same upgrade case with
// nothing else on the node. The old build's rule was one reason, one owner — so
// a matching reason means the caller IS the sole owner, and a reason that does
// not match belongs to somebody else.
func TestAnUntrackedCordonIsReleasedOnlyByItsOwnReason(t *testing.T) {
	const reason = "kubeneuron: ecc-dbe (inc-old)"
	for name, tc := range map[string]struct {
		release []string
		want    bool
	}{
		"its own incident releases it": {[]string{"inc-old", platform.LegacyCordonOwner(reason)}, true},
		"a stranger does not":          {[]string{"inc-other", platform.LegacyCordonOwner("kubeneuron: xid-79 (inc-other)")}, false},
	} {
		t.Run(name, func(t *testing.T) {
			node := gpuNode("gpu-1", "8")
			node.Spec.Unschedulable = true
			node.Annotations = map[string]string{
				cordonReasonAnnotation:  reason,
				cordonRestoreAnnotation: "",
				doNotDisruptAnnotation:  "true",
			}
			client := fake.NewSimpleClientset(node)
			applyAPIServerPatchSemantics(client)
			p := &Platform{client: client}

			released, _, err := p.ReleaseCordonOwners(context.Background(), "gpu-1", tc.release)
			if err != nil {
				t.Fatal(err)
			}
			if released != tc.want {
				t.Fatalf("released = %v, want %v: a pre-upgrade cordon is released by the incident "+
					"whose reason is on the node and by nobody else", released, tc.want)
			}
			if nodeState(t, client, "gpu-1").Spec.Unschedulable == tc.want {
				t.Fatalf("node unschedulable = %v after release=%v", !tc.want, tc.want)
			}
		})
	}
}

// TestASharedCordonIsNotReleasedByReasonAlone guards the janitor's older route
// into the same node. The reason annotation belongs to whichever incident
// cordoned LAST, so releasing on it alone throws away every other hold on the
// machine at once.
func TestASharedCordonIsNotReleasedByReasonAlone(t *testing.T) {
	client := fake.NewSimpleClientset(gpuNode("gpu-1", "8"))
	applyAPIServerPatchSemantics(client)
	p := &Platform{client: client}
	ctx := context.Background()
	if err := p.CordonForOwner(ctx, "gpu-1", "inc-1", "kubeneuron: ecc-dbe (inc-1)"); err != nil {
		t.Fatal(err)
	}
	if err := p.CordonForOwner(ctx, "gpu-1", "inc-2", "kubeneuron: xid-79 (inc-2)"); err != nil {
		t.Fatal(err)
	}

	released, err := p.UncordonIfReason(ctx, "gpu-1", "kubeneuron: xid-79 (inc-2)")
	if err != nil {
		t.Fatal(err)
	}
	if released || !nodeState(t, client, "gpu-1").Spec.Unschedulable {
		t.Fatal("a reason-scoped release emptied a cordon two remediations were holding; inc-1 is " +
			"still working on a GPU on this node and the scheduler has just been handed it")
	}
}

// TestMarkCordonHeldIsScopedToOneHold: the held mark deliberately outlives the
// incident row, so stamping it from a verdict about a hold that has since gone
// keeps a GPU node out of the fleet permanently.
func TestMarkCordonHeldIsScopedToOneHold(t *testing.T) {
	client := fake.NewSimpleClientset(gpuNode("gpu-1", "8"))
	applyAPIServerPatchSemantics(client)
	p := &Platform{client: client}
	ctx := context.Background()
	if err := p.CordonForOwner(ctx, "gpu-1", "inc-1", "kubeneuron: ecc-dbe (inc-1)"); err != nil {
		t.Fatal(err)
	}
	if err := p.CordonForOwner(ctx, "gpu-1", "inc-2", "kubeneuron: xid-79 (inc-2)"); err != nil {
		t.Fatal(err)
	}

	// A verdict about a hold that is still there lands, even though the REASON on
	// the node belongs to the other incident — which is the whole reason this
	// exists beside MarkCordonHeldIfReason.
	marked, err := p.MarkCordonHeldIfOwner(ctx, "gpu-1", "inc-1")
	if err != nil {
		t.Fatal(err)
	}
	if !marked || nodeState(t, client, "gpu-1").Annotations[cordonHeldAnnotation] != "true" {
		t.Fatal("a human's verdict on inc-1 was not recorded because the node's reason belongs to " +
			"inc-2; when retention prunes inc-1's row the janitor will put a node a human took " +
			"charge of straight back into service")
	}

	// A verdict about a hold that has gone does not.
	if _, _, err := p.ReleaseCordonOwners(ctx, "gpu-1", []string{"inc-1"}); err != nil {
		t.Fatal(err)
	}
	marked, err = p.MarkCordonHeldIfOwner(ctx, "gpu-1", "inc-1")
	if err != nil {
		t.Fatal(err)
	}
	if marked {
		t.Fatal("a held mark decided about a hold that has since been released was stamped onto the " +
			"node anyway; the mark outlives the incident row, so this node never returns to the fleet")
	}
}

// TestTheRestoreSnapshotIsGuardedAgainstAMarkPlacedWhileWeRead.
//
// The snapshot is decided from the object this call READ, but the compare-and-
// swap on the way out pins only the owner-set annotation. Neither of the two
// things the snapshot is about is that annotation: `kubectl cordon` writes
// spec.unschedulable and touches nothing else, and pinning a node writes
// karpenter.sh/do-not-disrupt. Either can land between our read and our write
// while the owner set sits perfectly still, and the patch then records "the node
// was clean" over the top of a mark an engineer had just placed deliberately.
//
// It surfaces at the LAST release, long after the window closed: the node is
// handed back to the scheduler although a human took it out of service, or its
// pin is lifted although somebody put it there to keep a week-long training run
// off the autoscaler's list.
func TestTheRestoreSnapshotIsGuardedAgainstAMarkPlacedWhileWeRead(t *testing.T) {
	for name, tc := range map[string]struct {
		cordoned, pinned bool
		want             string
	}{
		"an engineer cordons the node while we read it": {cordoned: true, want: "unschedulable"},
		"an operator pins the node while we read it":    {pinned: true, want: "do-not-disrupt"},
	} {
		t.Run(name, func(t *testing.T) {
			// The live node already carries the human's mark. A real Node always
			// has annotations, so this does not take the create-the-map path.
			live := gpuNode("gpu-1", "8")
			live.Annotations = map[string]string{"node.alpha.kubernetes.io/ttl": "0"}
			live.Spec.Unschedulable = tc.cordoned
			if tc.pinned {
				live.Annotations[doNotDisruptAnnotation] = "true"
			}
			client := fake.NewSimpleClientset(live)
			applyAPIServerPatchSemantics(client)

			// ...but our read happened a moment before they made it.
			react := k8stesting.ObjectReaction(client.Tracker())
			stale := true
			client.PrependReactor("get", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
				handled, obj, err := react(action)
				if err != nil || !stale {
					return handled, obj, err
				}
				stale = false
				node := obj.(*corev1.Node).DeepCopy()
				node.Spec.Unschedulable = false
				delete(node.Annotations, doNotDisruptAnnotation)
				return handled, node, nil
			})

			p := &Platform{client: client}
			ctx := context.Background()
			if err := p.CordonForOwner(ctx, "gpu-1", "inc-1", "kubeneuron: ecc-dbe (inc-1)"); err != nil {
				t.Fatal(err)
			}
			if got := nodeState(t, client, "gpu-1").Annotations[cordonRestoreAnnotation]; got != tc.want {
				t.Fatalf("restore record = %q, want %q: the snapshot was taken from a read that "+
					"predates the mark a human placed, and nothing in the patch noticed", got, tc.want)
			}

			if _, _, err := p.ReleaseCordonOwners(ctx, "gpu-1", []string{"inc-1"}); err != nil {
				t.Fatal(err)
			}
			got := nodeState(t, client, "gpu-1")
			if got.Spec.Unschedulable != tc.cordoned {
				t.Fatalf("unschedulable = %v, want %v: a cordon an engineer placed by hand was "+
					"handed back to the scheduler by our release", got.Spec.Unschedulable, tc.cordoned)
			}
			if _, pinned := got.Annotations[doNotDisruptAnnotation]; pinned != tc.pinned {
				t.Fatalf("do-not-disrupt present = %v, want %v: a pin somebody placed around a long "+
					"training job was lifted by our release, and the autoscaler is now free to "+
					"consolidate the node out from under it", pinned, tc.pinned)
			}
		})
	}
}

// TestTheRestoreSnapshotIsGuardedOnAnnotationlessNodes covers the OTHER half of
// the guard, which the test above deliberately excludes.
//
// A node with no annotations at all takes a different path: the patch has to
// CREATE the annotations map before it can test a member of it, because a JSON
// Patch `test` against a member of a missing map fails as missing rather than as
// a failed test — an error the retry loop cannot clear. So this branch emits a
// mutation before the snapshot's test ops, and it is worth pinning that the
// guard still bites through it.
//
// It also pins what `test` means for an ABSENT value, which the whole guard
// rests on: spec.unschedulable is omitempty, so it vanishes from the object when
// false, and testing it for null is the only way to assert "still not cordoned".
// If that ever stopped meaning what it means here, the snapshot would silently
// record a human's cordon as our own and the last release would hand their node
// back to the scheduler.
func TestTheRestoreSnapshotIsGuardedOnAnnotationlessNodes(t *testing.T) {
	for name, tc := range map[string]struct {
		cordoned, pinned bool
		want             string
	}{
		"an engineer cordons an annotationless node while we read it": {cordoned: true, want: "unschedulable"},
		"an operator pins an annotationless node while we read it":    {pinned: true, want: "do-not-disrupt"},
	} {
		t.Run(name, func(t *testing.T) {
			live := gpuNode("gpu-1", "8")
			live.Spec.Unschedulable = tc.cordoned
			if tc.pinned {
				live.Annotations = map[string]string{doNotDisruptAnnotation: "true"}
			}
			client := fake.NewSimpleClientset(live)
			applyAPIServerPatchSemantics(client)

			// ...but our read happened a moment before they made that mark, and
			// saw a node with nothing on it at all.
			react := k8stesting.ObjectReaction(client.Tracker())
			stale := true
			client.PrependReactor("get", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
				handled, obj, err := react(action)
				if err != nil || !stale {
					return handled, obj, err
				}
				stale = false
				node := obj.(*corev1.Node).DeepCopy()
				node.Spec.Unschedulable = false
				node.Annotations = nil
				return handled, node, nil
			})

			p := &Platform{client: client}
			ctx := context.Background()
			if err := p.CordonForOwner(ctx, "gpu-1", "inc-1", "kubeneuron: ecc-dbe (inc-1)"); err != nil {
				t.Fatal(err)
			}
			if got := nodeState(t, client, "gpu-1").Annotations[cordonRestoreAnnotation]; got != tc.want {
				t.Fatalf("restore record = %q, want %q: the snapshot was taken from a read that "+
					"predates the mark a human placed, and the map-creating branch of the guard "+
					"did not notice", got, tc.want)
			}
			if _, _, err := p.ReleaseCordonOwners(ctx, "gpu-1", []string{"inc-1"}); err != nil {
				t.Fatal(err)
			}
			got := nodeState(t, client, "gpu-1")
			if got.Spec.Unschedulable != tc.cordoned {
				t.Fatalf("unschedulable = %v, want %v: a cordon an engineer placed by hand was "+
					"handed back to the scheduler by our release", got.Spec.Unschedulable, tc.cordoned)
			}
			if _, pinned := got.Annotations[doNotDisruptAnnotation]; pinned != tc.pinned {
				t.Fatalf("do-not-disrupt present = %v, want %v: a pin somebody placed around a long "+
					"training job was lifted by our release", pinned, tc.pinned)
			}
		})
	}
}

// TestAHeldVerdictNamesOneHoldAndLeavesWithIt.
//
// The held mark is the one thing that stops the janitor releasing a hold whose
// incident row retention has swept, and it used to be recorded against the NODE.
// On a machine with two remediations that answers "a human owns this" for the
// other one too: its abandoned hold can never be dropped, the owner set can
// never empty, and the mark blocking it is only cleared when the set DOES empty.
// Eight GPUs deadlock out of the fleet with no incident row left to explain it.
func TestAHeldVerdictNamesOneHoldAndLeavesWithIt(t *testing.T) {
	client := fake.NewSimpleClientset(gpuNode("gpu-1", "8"))
	applyAPIServerPatchSemantics(client)
	p := &Platform{client: client}
	ctx := context.Background()
	if err := p.CordonForOwner(ctx, "gpu-1", "inc-1", "kubeneuron: ecc-dbe (inc-1)"); err != nil {
		t.Fatal(err)
	}
	if err := p.CordonForOwner(ctx, "gpu-1", "inc-2", "kubeneuron: xid-79 (inc-2)"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.MarkCordonHeldIfOwner(ctx, "gpu-1", "inc-1"); err != nil {
		t.Fatal(err)
	}

	listed, err := p.CordonedNodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 {
		t.Fatalf("cordoned nodes = %+v, want the one node we cordoned", listed)
	}
	if !listed[0].HeldBy("inc-1") {
		t.Fatalf("held owners = %v; the human's verdict about inc-1 was not reported against inc-1, "+
			"so once its row is pruned the janitor releases a node a human took charge of",
			listed[0].HeldOwners)
	}
	if listed[0].HeldBy("inc-2") {
		t.Fatalf("held owners = %v; a verdict about inc-1 also answers for inc-2, so inc-2's hold "+
			"can never be released, the owner set can never empty, and the machine is out of the "+
			"fleet for good", listed[0].HeldOwners)
	}

	// The verdict goes when its hold goes. One that outlives its hold is exactly
	// as permanent as one written about the wrong hold.
	if _, _, err := p.ReleaseCordonOwners(ctx, "gpu-1", []string{"inc-1"}); err != nil {
		t.Fatal(err)
	}
	listed, err = p.CordonedNodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].HeldBy("inc-1") || listed[0].HeldBy("inc-2") {
		t.Fatalf("cordoned nodes = %+v; the verdict about inc-1 survived inc-1's departure", listed)
	}

	// And the last hold out still takes every annotation with it.
	if _, _, err := p.ReleaseCordonOwners(ctx, "gpu-1", []string{"inc-2"}); err != nil {
		t.Fatal(err)
	}
	for _, ann := range cordonAnnotations {
		if _, present := nodeState(t, client, "gpu-1").Annotations[ann]; present {
			t.Fatalf("annotation %s survived the last release; the janitor reads it as a cordon this "+
				"product still owns", ann)
		}
	}
}

// TestAPreUpgradeHeldVerdictIsNotLostWhenANewOwnerJoins.
//
// A node cordoned by the previous build carries a node-scoped held mark, which
// is correct there because it has exactly one holder. The moment a second
// remediation joins, that mark stops answering for anybody in particular — so
// the holder it WAS about has to be named, or the very next janitor pass reads
// its hold as unexplained and hands back a machine a human took charge of before
// the upgrade.
func TestAPreUpgradeHeldVerdictIsNotLostWhenANewOwnerJoins(t *testing.T) {
	const oldReason = "kubeneuron: ecc-dbe (inc-old)"
	previousBuild := gpuNode("gpu-1", "8")
	previousBuild.Spec.Unschedulable = true
	previousBuild.Annotations = map[string]string{
		cordonReasonAnnotation:  oldReason,
		cordonRestoreAnnotation: "",
		cordonHeldAnnotation:    "true", // a human owns this cordon
		doNotDisruptAnnotation:  "true",
	}
	client := fake.NewSimpleClientset(previousBuild)
	applyAPIServerPatchSemantics(client)
	p := &Platform{client: client}
	ctx := context.Background()

	if err := p.CordonForOwner(ctx, "gpu-1", "inc-new", "kubeneuron: xid-79 (inc-new)"); err != nil {
		t.Fatal(err)
	}
	listed, err := p.CordonedNodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 {
		t.Fatalf("cordoned nodes = %+v, want the one node", listed)
	}
	if !listed[0].HeldBy(platform.LegacyCordonOwner(oldReason)) {
		t.Fatalf("held owners = %v; the human's verdict on the pre-upgrade cordon was dropped when "+
			"the owner set was created, so the janitor will return this machine to service",
			listed[0].HeldOwners)
	}
	if listed[0].HeldBy("inc-new") {
		t.Fatalf("held owners = %v; the newcomer inherited a verdict that was never about it, and "+
			"its abandoned hold can now never be cleaned up", listed[0].HeldOwners)
	}
}

// TestAnUnreadableOwnerSetLeavesTheNodeAlone: a hand-edited annotation must fail
// closed. Reporting the node with no owners sends the janitor down the
// single-owner path and releases a machine several remediations may be holding.
func TestAnUnreadableOwnerSetLeavesTheNodeAlone(t *testing.T) {
	node := gpuNode("gpu-1", "8")
	node.Spec.Unschedulable = true
	node.Annotations = map[string]string{
		cordonReasonAnnotation: "kubeneuron: ecc-dbe (inc-1)",
		cordonOwnersAnnotation: "inc-1, inc-2", // somebody edited it by hand
	}
	client := fake.NewSimpleClientset(node)
	p := &Platform{client: client}
	ctx := context.Background()

	listed, err := p.CordonedNodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 0 {
		t.Fatalf("cordoned nodes = %+v; a node whose owner set cannot be read must be left for a "+
			"human rather than judged by its reason alone", listed)
	}
	if _, _, err := p.ReleaseCordonOwners(ctx, "gpu-1", []string{"inc-1"}); err == nil {
		t.Fatal("releasing against an unreadable owner set reported success; the caller cannot know " +
			"whether it was the last hold on the machine")
	}
	if !nodeState(t, client, "gpu-1").Spec.Unschedulable {
		t.Fatal("a node with an unreadable owner set was uncordoned")
	}
}

// TestAnUnreadableHeldSetLeavesTheNodeAlone: the same rule for the record of
// which holds a HUMAN owns, and for a sharper reason.
//
// Reporting the node without that record tells the janitor nobody owns any of
// its holds, and the first pass that finds a pruned incident row then hands back
// a machine somebody deliberately took out of service — which is the exact
// inversion the held mark was added to prevent.
func TestAnUnreadableHeldSetLeavesTheNodeAlone(t *testing.T) {
	node := gpuNode("gpu-1", "8")
	node.Spec.Unschedulable = true
	node.Annotations = map[string]string{
		cordonReasonAnnotation:     "kubeneuron: ecc-dbe (inc-1)",
		cordonOwnersAnnotation:     `["inc-1","inc-2"]`,
		cordonHeldOwnersAnnotation: "inc-1", // somebody edited it by hand
		cordonRestoreAnnotation:    "",
	}
	client := fake.NewSimpleClientset(node)
	p := &Platform{client: client}
	ctx := context.Background()

	listed, err := p.CordonedNodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 0 {
		t.Fatalf("cordoned nodes = %+v; a node whose held-hold record cannot be read must be left "+
			"for a human, not reported as one nobody has taken charge of", listed)
	}
	if !nodeState(t, client, "gpu-1").Spec.Unschedulable {
		t.Fatal("a node with an unreadable held-hold record was uncordoned")
	}
}

// TestCordonedNodesReportsEveryHolder: the janitor evaluates one incident per
// hold, so a listing that carries only the reason cannot see the abandoned hold
// whose reason was overwritten by a later cordon.
func TestCordonedNodesReportsEveryHolder(t *testing.T) {
	client := fake.NewSimpleClientset(gpuNode("gpu-1", "8"))
	applyAPIServerPatchSemantics(client)
	p := &Platform{client: client}
	ctx := context.Background()
	if err := p.CordonForOwner(ctx, "gpu-1", "inc-1", "kubeneuron: ecc-dbe (inc-1)"); err != nil {
		t.Fatal(err)
	}
	if err := p.CordonForOwner(ctx, "gpu-1", "inc-2", "kubeneuron: xid-79 (inc-2)"); err != nil {
		t.Fatal(err)
	}

	listed, err := p.CordonedNodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 {
		t.Fatalf("cordoned nodes = %+v, want the one node we cordoned", listed)
	}
	if len(listed[0].Owners) != 2 {
		t.Fatalf("owners = %v; the janitor can only decide about the holds it is told about, and an "+
			"abandoned hold it never sees keeps a GPU node out of the fleet forever", listed[0].Owners)
	}
}

// TestACordonBeforeTheJanitorPassJoinsARetainedHold: `kubectl uncordon`
// returns the node to service but leaves the record of a retained hold on the
// Node until the janitor drops it. The next incident's cordon before that
// joins the hold, and the node stays cordoned after that incident releases its
// own.
func TestACordonBeforeTheJanitorPassJoinsARetainedHold(t *testing.T) {
	client := fake.NewSimpleClientset(gpuNode("gpu-1", "8"))
	applyAPIServerPatchSemantics(client)
	p := &Platform{client: client}
	ctx := context.Background()
	if err := p.CordonForOwner(ctx, "gpu-1", "inc-1", "kubeneuron: ecc-dbe (inc-1)"); err != nil {
		t.Fatal(err)
	}
	if marked, err := p.MarkCordonHeldIfOwner(ctx, "gpu-1", "inc-1"); err != nil || !marked {
		t.Fatalf("held mark for inc-1: marked=%v err=%v", marked, err)
	}

	// kubectl uncordon writes spec.unschedulable and nothing else.
	node := nodeState(t, client, "gpu-1")
	node.Spec.Unschedulable = false
	if _, err := client.CoreV1().Nodes().Update(ctx, node, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if listed, err := p.CordonedNodes(ctx); err != nil || len(listed) != 0 {
		t.Fatalf("after the manual uncordon: cordoned=%+v err=%v, want none", listed, err)
	}

	if err := p.CordonForOwner(ctx, "gpu-1", "inc-2", "kubeneuron: xid-79 (inc-2)"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.ReleaseCordonOwners(ctx, "gpu-1", []string{"inc-2"}); err != nil {
		t.Fatal(err)
	}
	if !nodeState(t, client, "gpu-1").Spec.Unschedulable {
		t.Fatal("the node returned to service when inc-2 released its cordon, " +
			"although the retained hold of inc-1 was still recorded on it")
	}
	listed, err := p.CordonedNodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || !listed[0].HeldBy("inc-1") || listed[0].HeldBy("inc-2") {
		t.Fatalf("cordoned nodes = %+v, want gpu-1 held for inc-1 only", listed)
	}
}

// TestAManualUncordonLeavesTheMarksOfAKnownIncident: after `kubectl
// uncordon` of a node that an incident holds, the pass for the holds of
// unknown incidents leaves that hold, KubeNeuron's annotations and the
// Karpenter pin alone. Whether the incident ended is the controller's to
// decide: UncordonedByHand lists the node with the hold, and only
// DropHoldsUncordonedByHand removes it.
func TestAManualUncordonLeavesTheMarksOfAKnownIncident(t *testing.T) {
	client := fake.NewSimpleClientset(gpuNode("gpu-1", "8"))
	applyAPIServerPatchSemantics(client)
	p := &Platform{client: client}
	ctx := context.Background()
	if err := p.CordonForOwner(ctx, "gpu-1", "inc-1", "kubeneuron: ecc-dbe (inc-1)"); err != nil {
		t.Fatal(err)
	}
	node := nodeState(t, client, "gpu-1")
	node.Spec.Unschedulable = false
	if _, err := client.CoreV1().Nodes().Update(ctx, node, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if listed, err := p.CordonedNodes(ctx); err != nil || len(listed) != 0 {
		t.Fatalf("after the manual uncordon: cordoned=%+v err=%v, want none", listed, err)
	}
	if cleared, err := p.ClearUnknownCordonsReleasedByHand(ctx); err != nil || len(cleared) != 0 {
		t.Fatalf("cleared=%v err=%v, want the hold of a known incident left alone", cleared, err)
	}
	if listed, err := p.UncordonedByHand(ctx); err != nil || len(listed) != 1 || !slices.Equal(listed[0].Holds(), []string{"inc-1"}) {
		t.Fatalf("UncordonedByHand = %+v, %v; want gpu-1 with the hold of inc-1", listed, err)
	}
	got := nodeState(t, client, "gpu-1")
	for _, ann := range []string{cordonOwnersAnnotation, cordonReasonAnnotation, cordonRestoreAnnotation, doNotDisruptAnnotation} {
		if _, present := got.Annotations[ann]; !present {
			t.Fatalf("%s was removed from a node uncordoned by hand: %v", ann, got.Annotations)
		}
	}
}

// The defect the hand-uncordon pass exists for: `kubectl uncordon` returns the
// node to service but leaves the record of a retained hold on the Node, and
// the next incident's cordon joined that hold, so the node stayed cordoned
// after that incident released its own. Once the hold of the incident that
// ended is dropped, the next cordon starts a new record and its release
// returns the node to service without KubeNeuron's pin.
func TestTheNextReleaseReturnsANodeUncordonedByHand(t *testing.T) {
	client := fake.NewSimpleClientset(gpuNode("gpu-1", "8"))
	applyAPIServerPatchSemantics(client)
	p := &Platform{client: client}
	ctx := context.Background()
	if err := p.CordonForOwner(ctx, "gpu-1", "inc-1", "kubeneuron: ecc-dbe (inc-1)"); err != nil {
		t.Fatal(err)
	}
	if marked, err := p.MarkCordonHeldIfOwner(ctx, "gpu-1", "inc-1"); err != nil || !marked {
		t.Fatalf("held mark for inc-1: marked=%v err=%v", marked, err)
	}

	// kubectl uncordon writes spec.unschedulable and nothing else.
	uncordonByHand(t, client, "gpu-1")
	if listed, err := p.CordonedNodes(ctx); err != nil || len(listed) != 0 {
		t.Fatalf("after the manual uncordon: cordoned=%+v err=%v, want none", listed, err)
	}
	listed, err := p.UncordonedByHand(ctx)
	if err != nil || len(listed) != 1 || !listed[0].HeldBy("inc-1") {
		t.Fatalf("UncordonedByHand = %+v, %v; want gpu-1 with the retained hold of inc-1", listed, err)
	}
	if dropped, err := p.DropHoldsUncordonedByHand(ctx, "gpu-1", []string{"inc-1"}); err != nil || !dropped {
		t.Fatalf("DropHoldsUncordonedByHand = %v, %v", dropped, err)
	}

	if err := p.CordonForOwner(ctx, "gpu-1", "inc-2", "kubeneuron: xid-79 (inc-2)"); err != nil {
		t.Fatal(err)
	}
	released, remaining, err := p.ReleaseCordonOwners(ctx, "gpu-1", []string{"inc-2"})
	if err != nil || !released || remaining != 0 {
		t.Fatalf("ReleaseCordonOwners = %v, %d, %v; want the node returned", released, remaining, err)
	}
	got := nodeState(t, client, "gpu-1")
	if got.Spec.Unschedulable {
		t.Fatal("the node stayed cordoned after inc-2 released its cordon")
	}
	requireNoCordonRecord(t, got)
	if _, pinned := got.Annotations[doNotDisruptAnnotation]; pinned {
		t.Fatal("KubeNeuron's pin stayed on the node it returned")
	}
}

// TestUncordonTakesTheHeldMarkWithIt: the mark is designed to outlive the
// incident row, so one left on a node that is back in service is read by the
// next janitor pass as "a human owns this cordon" — and the next incident to
// cordon this machine can then never have its cordon cleaned up.
func TestUncordonTakesTheHeldMarkWithIt(t *testing.T) {
	node := gpuNode("gpu-1", "8")
	node.Spec.Unschedulable = true
	node.Annotations = map[string]string{
		cordonReasonAnnotation:  "kubeneuron: ecc-dbe (inc-1)",
		cordonRestoreAnnotation: "",
		cordonHeldAnnotation:    "true",
		doNotDisruptAnnotation:  "true",
	}
	client := fake.NewSimpleClientset(node)
	p := &Platform{client: client}

	if err := p.Uncordon(context.Background(), "gpu-1"); err != nil {
		t.Fatal(err)
	}
	if _, held := nodeState(t, client, "gpu-1").Annotations[cordonHeldAnnotation]; held {
		t.Fatal("a held mark survived the uncordon that put this node back into service; the next " +
			"remediation to cordon it inherits a mark saying a human owns the cordon, and the " +
			"janitor will never release it")
	}
}

// TestAnUnownedUncordonRefusesASharedCordon: Uncordon carries no owner, so on a
// reference-counted cordon it cannot know whether it is the last one out.
func TestAnUnownedUncordonRefusesASharedCordon(t *testing.T) {
	client := fake.NewSimpleClientset(gpuNode("gpu-1", "8"))
	applyAPIServerPatchSemantics(client)
	p := &Platform{client: client}
	ctx := context.Background()
	if err := p.CordonForOwner(ctx, "gpu-1", "inc-1", "kubeneuron: ecc-dbe (inc-1)"); err != nil {
		t.Fatal(err)
	}
	if err := p.CordonForOwner(ctx, "gpu-1", "inc-2", "kubeneuron: xid-79 (inc-2)"); err != nil {
		t.Fatal(err)
	}
	if err := p.Uncordon(ctx, "gpu-1"); err != nil {
		t.Fatal(err)
	}
	if !nodeState(t, client, "gpu-1").Spec.Unschedulable {
		t.Fatal("an unowned uncordon released a node two remediations were holding; whichever of " +
			"them is mid-reset now shares the machine with freshly scheduled tenant work")
	}
}

// TestAReleaseDoesNotDiscardAVerdictReachedWhileItRead.
//
// The owner set and the held-owner record are two annotations that must move
// together, and each is written by a path that touches only one of them.
// MarkCordonHeldIfOwner adds a verdict without changing the owner set;
// ReleaseCordonOwners rewrites BOTH but pinned only the owner set on the way
// out. The owner-set test op therefore cannot see a verdict that landed since
// the read, and the release overwrote it from a stale value.
//
// The bill is not paid in the window. It is paid weeks later, when retention
// prunes the halted incident's row: the janitor sees a hold nothing explains,
// releases it, and the last release hands the machine back to the scheduler —
// with the GPU an engineer deliberately withdrew (a pending RMA, a card that
// fails ECC under load) back in the pool. At 3am the SRE sees a node they took
// out of service running tenant jobs and no audit line saying who put it back.
func TestAReleaseDoesNotDiscardAVerdictReachedWhileItRead(t *testing.T) {
	client := fake.NewSimpleClientset(gpuNode("gpu-1", "8"))
	applyAPIServerPatchSemantics(client)
	p := &Platform{client: client}
	ctx := context.Background()
	if err := p.CordonForOwner(ctx, "gpu-1", "inc-1", "kubeneuron: ecc-dbe (inc-1)"); err != nil {
		t.Fatal(err)
	}
	if err := p.CordonForOwner(ctx, "gpu-1", "inc-2", "kubeneuron: xid-79 (inc-2)"); err != nil {
		t.Fatal(err)
	}
	// A human has already taken charge of inc-1's hold.
	if _, err := p.MarkCordonHeldIfOwner(ctx, "gpu-1", "inc-1"); err != nil {
		t.Fatal(err)
	}

	// The view inc-1's release is about to be handed: taken before the janitor
	// pass below, which is what makes its read stale.
	stale := nodeState(t, client, "gpu-1").DeepCopy()

	// A janitor pass now reaches a verdict about inc-2. It moves the held-owner
	// record and leaves the owner set exactly as it was — precisely the write the
	// release's own compare-and-swap on the owner set cannot detect.
	if _, err := p.MarkCordonHeldIfOwner(ctx, "gpu-1", "inc-2"); err != nil {
		t.Fatal(err)
	}

	// inc-1's playbook hands its hold back, having read the node a moment before
	// that verdict landed. Only the FIRST read is stale; a retry sees the truth,
	// which is the whole point of a compare-and-swap that pins the right thing.
	react := k8stesting.ObjectReaction(client.Tracker())
	client.PrependReactor("get", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if stale == nil {
			return react(action)
		}
		was := stale
		stale = nil
		return true, was, nil
	})
	if _, _, err := p.ReleaseCordonOwners(ctx, "gpu-1", []string{"inc-1"}); err != nil {
		t.Fatal(err)
	}

	listed, err := p.CordonedNodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 {
		t.Fatalf("cordoned nodes = %+v, want the one node inc-2 still holds", listed)
	}
	if !listed[0].HeldBy("inc-2") {
		t.Fatalf("held owners = %v; inc-1's release discarded the verdict a human reached about "+
			"inc-2 while it was reading. Once retention prunes inc-2's row the janitor sees an "+
			"unexplained hold, releases it, and a GPU somebody deliberately withdrew is back in "+
			"the schedulable pool", listed[0].HeldOwners)
	}
}

// TestAHeldVerdictByReasonRefusesACountedCordon.
//
// MarkCordonHeldIfReason writes the NODE-scoped held mark, and that mark is the
// one thing CordonedNode.HeldBy will not consult on a counted cordon — HeldBy
// answers from the held-OWNER record there, because a node-scoped answer strands
// every other hold on the machine. So a verdict written by this path onto a
// counted cordon is invisible to every reader of it: written, and worth nothing.
//
// The janitor picks between the two by CordonedNode.Tracked(), decided from an
// informer listing. A node listed before its first owner joined is tracked by
// the time the write lands, and the verdict evaporates. Weeks later retention
// prunes the halted incident's row, the janitor finds a hold nothing explains,
// and hands a machine a human took out of service back to the scheduler.
func TestAHeldVerdictByReasonRefusesACountedCordon(t *testing.T) {
	const reason = "kubeneuron: ecc-dbe (inc-1)"
	client := fake.NewSimpleClientset(gpuNode("gpu-1", "8"))
	applyAPIServerPatchSemantics(client)
	p := &Platform{client: client}
	ctx := context.Background()
	if err := p.CordonForOwner(ctx, "gpu-1", "inc-1", reason); err != nil {
		t.Fatal(err)
	}

	if _, err := p.MarkCordonHeldIfReason(ctx, "gpu-1", reason); err != nil {
		t.Fatal(err)
	}
	listed, err := p.CordonedNodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 {
		t.Fatalf("cordoned nodes = %+v, want the one node we cordoned", listed)
	}
	_, stamped := nodeState(t, client, "gpu-1").Annotations[cordonHeldAnnotation]
	if stamped && !listed[0].HeldBy("inc-1") {
		t.Fatalf("a human's verdict was stamped onto the node but named no hold, and HeldBy "+
			"(held owners = %v) cannot see it. The janitor reads the hold as unexplained the "+
			"moment retention prunes the incident row and puts a machine a human took out of "+
			"service back into the fleet", listed[0].HeldOwners)
	}
}

// TestAnUnreadableCordonStateIsCountedNotJustLogged.
//
// Refusing to act on a cordon whose annotations do not parse is right: guessing
// at an owner set releases a machine several remediations may be holding
// mid-reset. But the refusal costs a GPU node held out of the fleet by nothing
// that can be asked to let go, and the only trace was a single log line,
// deduplicated forever after. Nobody greps for a warning they have never seen.
//
// At 3am the SRE has a cluster short of capacity, an ordinary-looking cordon in
// kubectl, no incident row (retention swept it long ago) and no owner to ask.
// The count says how many machines are in that state right now, and — because it
// is recomputed over the whole listing — falls back to zero on its own once the
// annotation is fixed, which a counter could never do.
func TestAnUnreadableCordonStateIsCountedNotJustLogged(t *testing.T) {
	node := gpuNode("gpu-1", "8")
	node.Spec.Unschedulable = true
	node.Annotations = map[string]string{
		cordonReasonAnnotation: "kubeneuron: ecc-dbe (inc-1)",
		cordonOwnersAnnotation: "inc-1, inc-2", // somebody edited it by hand
	}
	// A second, healthy cordon: the count must be of stranded machines, not of
	// every node this product holds.
	other := gpuNode("gpu-2", "8")
	other.Spec.Unschedulable = true
	other.Annotations = map[string]string{
		cordonReasonAnnotation:  "kubeneuron: xid-79 (inc-9)",
		cordonOwnersAnnotation:  `["inc-9"]`,
		cordonRestoreAnnotation: "",
	}
	client := fake.NewSimpleClientset(node, other)
	p := &Platform{client: client}
	ctx := context.Background()

	if _, err := p.CordonedNodes(ctx); err != nil {
		t.Fatal(err)
	}
	if got := testutil.ToFloat64(metrics.CordonsUnreadable); got != 1 {
		t.Fatalf("unreadable cordon nodes = %v, want 1: a GPU node is held out of the fleet by an "+
			"annotation nothing can release, and the only signal is one log line printed once", got)
	}

	// And it clears itself when a human fixes the annotation, or the alert it
	// backs stays lit for good and gets silenced.
	node.Annotations[cordonOwnersAnnotation] = `["inc-1"]`
	if _, err := client.CoreV1().Nodes().Update(ctx, node, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.CordonedNodes(ctx); err != nil {
		t.Fatal(err)
	}
	if got := testutil.ToFloat64(metrics.CordonsUnreadable); got != 0 {
		t.Fatalf("unreadable cordon nodes = %v after the annotation was repaired, want 0: an alert "+
			"that never clears is an alert somebody silences", got)
	}
}

// TestEvictionGraceNeverForceDeletes is the guard for the defect the clamp
// introduced: a grace of zero on the wire is a force-delete, and the platform
// contract states there is deliberately no way to express it.
//
// Driven across the whole gradient rather than one case, because the clamp
// reached zero by ARITHMETIC, not by a branch anybody wrote — the PDB retry
// loop recomputes it every 5s, so a contended drain walks the budget down
// through every value below on its way to the deadline.
func TestEvictionGraceNeverForceDeletes(t *testing.T) {
	pod := &corev1.Pod{}
	long := int64(600) // a job that checkpoints on SIGTERM
	pod.Spec.TerminationGracePeriodSeconds = &long

	for _, remaining := range []time.Duration{
		30 * time.Minute, 11 * time.Minute, 10 * time.Minute, time.Minute,
		35 * time.Second, 30 * time.Second, 10 * time.Second, time.Second, 0,
	} {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(remaining))
		grace, capped := evictionGrace(ctx, pod, platform.DrainOptions{})
		cancel()

		if !capped {
			continue // the pod keeps its own period; nothing goes on the wire
		}
		if grace <= 0 {
			t.Fatalf("with %s left the clamp emitted GracePeriodSeconds=%d: the pod is removed "+
				"from etcd at once and SIGKILLed with no SIGTERM, so a tenant who asked for 600s "+
				"to checkpoint before a GPU reset gets none — and waitDrained then reports the "+
				"node drained, letting the ladder reset a GPU whose process may still hold the "+
				"device", remaining, int64(grace/time.Second))
		}
		if grace < corev1DefaultGracePeriod {
			t.Fatalf("with %s left the clamp emitted %s, below Kubernetes' own default of %s; "+
				"below that this is a force-delete in all but name", remaining, grace,
				corev1DefaultGracePeriod)
		}
	}
}

// TestEvictionGraceStillClampsWhenItCan: the guard above must not be satisfied
// by never clamping at all. A tenant-declared period is unbounded, and honouring
// it unconditionally hands the drain's duration to whoever wrote the pod — a
// spec declaring 24h cannot terminate inside a 30-minute step, so the drain
// times out and the incident climbs the whole ladder having repaired nothing.
func TestEvictionGraceStillClampsWhenItCan(t *testing.T) {
	pod := &corev1.Pod{}
	day := int64(86400)
	pod.Spec.TerminationGracePeriodSeconds = &day

	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(10*time.Minute))
	defer cancel()
	grace, capped := evictionGrace(ctx, pod, platform.DrainOptions{})
	if !capped {
		t.Fatal("a pod declaring 24h was left unclamped inside a 10m step; the tenant can deny " +
			"remediation of the node they are running on")
	}
	if grace <= 0 || grace >= 10*time.Minute {
		t.Fatalf("clamped to %s, which is not inside the step's remaining budget", grace)
	}
}

// TestAcceleratorCountVendorMatrix pins what each vendor's resources MEAN.
//
// The count used to be decided by a switch that read "kind == gpu, or the
// domain is Intel's" — so every Intel resource was whole devices, and one card
// advertising millicores: 1000 was reported as a thousand GPUs. That number
// reaches kubeneuron_degraded_gpu_seconds_total and the degraded-GPU gauge, so
// a single node-scoped incident on one card billed a thousand GPU-hours of
// degraded capacity and tripped every fleet-fraction alert. A clamp added a
// round earlier masked it at two or more cards and left the single-card case
// exposed — doing real work, for the wrong reason.
//
// Driven as a matrix, and asserting BOTH directions, because the over-count had
// three siblings that reported too many and four that reported none at all.
func TestAcceleratorCountVendorMatrix(t *testing.T) {
	q := resource.MustParse
	for _, tc := range []struct {
		name     string
		capacity corev1.ResourceList
		labels   map[string]string
		want     int
		fleet    bool
		why      string
	}{
		{
			name: "one Intel card with its full advertisement",
			capacity: corev1.ResourceList{
				"gpu.intel.com/i915": q("1"), "gpu.intel.com/millicores": q("1000"),
				"gpu.intel.com/memory.max": q("17179869184"), "gpu.intel.com/tiles": q("1"),
			},
			want: 1, fleet: true,
			why: "millicores are a fraction of ONE card; it reported 1000",
		},
		{
			name:     "one Ponte Vecchio card with two tiles",
			capacity: corev1.ResourceList{"gpu.intel.com/i915": q("1"), "gpu.intel.com/tiles": q("2")},
			want:     1, fleet: true,
			why: "tiles are within a card; a silent 2x, well under the clamp",
		},
		{
			name:     "Intel monitoring handle alone",
			capacity: corev1.ResourceList{"gpu.intel.com/i915_monitoring": q("1")},
			want:     0, fleet: false,
			why: "a bookkeeping handle is not hardware, and must not admit a node to the " +
				"set of machines a playbook may cordon, drain and reboot",
		},
		{
			name:     "Habana Gaudi",
			capacity: corev1.ResourceList{"habana.ai/gaudi": q("8")},
			want:     8, fleet: true,
			why: "habana.ai was in the domain allow-list but unreachable — no gaudi kind is " +
				"GPU-shaped — so a whole Gaudi fleet was invisible, and silently: the " +
				"unrecognised-domain warning only fires for GPU-shaped names",
		},
		{
			name:     "AWS Neuron",
			capacity: corev1.ResourceList{"aws.amazon.com/neuron": q("16"), "aws.amazon.com/neuroncore": q("32")},
			want:     16, fleet: true,
			why: "Inf2/Trn1 were invisible entirely, in a repo that ships an AWS cloud provider",
		},
		{
			name:     "Aliyun fractional scheduling",
			capacity: corev1.ResourceList{"aliyun.com/gpu-count": q("4"), "aliyun.com/gpu-mem": q("65536")},
			want:     4, fleet: true,
			why: "gpu-count is devices; gpu-mem is MiB. Claimed support that reported 0",
		},
		{
			name:     "NVIDIA plain",
			capacity: corev1.ResourceList{"nvidia.com/gpu": q("8")},
			want:     8, fleet: true,
		},
		{
			name:     "NVIDIA time-sliced, four replicas per card",
			capacity: corev1.ResourceList{"nvidia.com/gpu": q("32")},
			labels:   map[string]string{"nvidia.com/gpu.replicas": "4"},
			want:     8, fleet: true,
			why: "the same multiplication as Intel's millicores, wearing the resource name " +
				"everything else trusts, and small enough to stay under the clamp",
		},
		{
			name:     "NVIDIA fully MIG'd",
			capacity: corev1.ResourceList{"nvidia.com/mig-1g.5gb": q("56")},
			want:     0, fleet: true,
			why: "partitions never yield a device count; 0 means unknown",
		},
		{
			name:     "AMD",
			capacity: corev1.ResourceList{"amd.com/gpu": q("4")},
			want:     4, fleet: true,
		},
		{
			name:     "a hostile capacity",
			capacity: corev1.ResourceList{"nvidia.com/gpu": q("9223372036854775807")},
			want:     0, fleet: true,
			why: "node-written; unknowable is 0, and it must not reach make([]GPUInfo, n)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := acceleratorCount(tc.capacity, tc.labels); got != tc.want {
				t.Errorf("acceleratorCount = %d, want %d — %s", got, tc.want, tc.why)
			}
			if got := nodeAdvertisesAccelerator(tc.capacity); got != tc.fleet {
				t.Errorf("nodeAdvertisesAccelerator = %v, want %v — %s", got, tc.fleet, tc.why)
			}
		})
	}
}

// TestLocalScratchIsNamedNotRefused pins the shape of the answer to kubectl's
// second abort condition.
//
// kubectl drain refuses on local data and makes you type
// --delete-emptydir-data. Refusing here would be wrong: nearly every serious
// GPU workload mounts an emptyDir for /dev/shm, so a refusal would make almost
// every GPU node in a real fleet undrainable. The drain warns about the volumes
// before requesting eviction. It cannot tell whether a pod will be replaced.
func TestLocalScratchIsNamedNotRefused(t *testing.T) {
	withScratch := func(name string, medium corev1.StorageMedium) corev1.Pod {
		return corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: "default",
				OwnerReferences: []metav1.OwnerReference{{
					Kind: "ReplicaSet", Name: "rs", Controller: ptrTrue(),
				}},
			},
			Spec: corev1.PodSpec{Volumes: []corev1.Volume{{
				Name:         "scratch",
				VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: medium}},
			}}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		}
	}

	got := podsWithLocalData([]corev1.Pod{
		withScratch("checkpointer", ""),                     // disk-backed: real data
		withScratch("shm-only", corev1.StorageMediumMemory), // tmpfs: nothing survives a restart anyway
	})

	if len(got) != 1 || got[0] != "default/checkpointer" {
		t.Fatalf("pods with destroyable scratch = %v, want exactly [default/checkpointer]; a "+
			"training job's checkpoints are lost here and nothing recorded that it happened", got)
	}
}

func ptrTrue() *bool { b := true; return &b }

// setHandoff models the one thing a person can do that our own state can never
// contain: claim a node KubeNeuron cordoned.
func setHandoff(t *testing.T, client *fake.Clientset, node, why string) {
	t.Helper()
	patch := []byte(`{"metadata":{"annotations":{"kubeneuron.io/cordon-handoff":"` + why + `"}}}`)
	if _, err := client.CoreV1().Nodes().Patch(context.Background(), node,
		k8stypes.StrategicMergePatchType, patch, metav1.PatchOptions{}); err != nil {
		t.Fatal(err)
	}
}

// TestTheLastReleaseRestoresANodeNobodyClaimed is the control: without a
// takeover the machine goes back into the fleet exactly as before.
func TestTheLastReleaseRestoresANodeNobodyClaimed(t *testing.T) {
	client := fake.NewSimpleClientset(gpuNode("gpu-1", "8"))
	applyAPIServerPatchSemantics(client)
	p := &Platform{client: client}
	ctx := context.Background()

	if err := p.CordonForOwner(ctx, "gpu-1", "inc-1", "kubeneuron: ecc-dbe (inc-1)"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.ReleaseCordonOwners(ctx, "gpu-1", []string{"inc-1"}); err != nil {
		t.Fatal(err)
	}
	got, err := client.CoreV1().Nodes().Get(ctx, "gpu-1", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Spec.Unschedulable {
		t.Fatal("a node nobody claimed stayed cordoned after its last owner left")
	}
	for _, ann := range cordonAnnotations {
		if _, present := got.Annotations[ann]; present {
			t.Fatalf("%s survived the restore; the next janitor pass reports a stuck cordon "+
				"nobody can act on", ann)
		}
	}
}

// TestAHumanTakeoverSurvivesTheLastRelease is the defect.
//
// An engineer looks at a cordoned node at 3am and decides to keep it out of
// service. They set the same unschedulable flag we had — because that is the
// only flag there is — so the last release compared against its snapshot,
// concluded the marks were its own, and put the machine back in front of the
// scheduler over their decision. The takeover annotation is the one signal our
// own state can never contain.
func TestAHumanTakeoverSurvivesTheLastRelease(t *testing.T) {
	client := fake.NewSimpleClientset(gpuNode("gpu-1", "8"))
	applyAPIServerPatchSemantics(client)
	p := &Platform{client: client}
	ctx := context.Background()

	if err := p.CordonForOwner(ctx, "gpu-1", "inc-1", "kubeneuron: ecc-dbe (inc-1)"); err != nil {
		t.Fatal(err)
	}
	setHandoff(t, client, "gpu-1", "bad riser, RMA raised — leave it down")

	if _, _, err := p.ReleaseCordonOwners(ctx, "gpu-1", []string{"inc-1"}); err != nil {
		t.Fatal(err)
	}

	got, err := client.CoreV1().Nodes().Get(ctx, "gpu-1", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !got.Spec.Unschedulable {
		t.Fatal("the last release returned a node an engineer had explicitly taken over; tenant " +
			"work is now scheduling onto a machine somebody is working on")
	}
	if got.Annotations[cordonHandoffAnnotation] == "" {
		t.Fatal("the controller removed the takeover annotation; only the person who set it may")
	}
	// Our own bookkeeping still comes off, or the node collects stuck-cordon
	// reports for an incident that finished.
	for _, ann := range cordonAnnotations {
		if _, present := got.Annotations[ann]; present {
			t.Fatalf("%s survived a handed-off release", ann)
		}
	}
}

// TestATakeoverDoesNotAffectANonFinalRelease: the handoff governs the moment
// the node would go back to the scheduler, and nothing else. A release that is
// not the last one changes no node state either way.
func TestATakeoverDoesNotAffectANonFinalRelease(t *testing.T) {
	client := fake.NewSimpleClientset(gpuNode("gpu-1", "8"))
	applyAPIServerPatchSemantics(client)
	p := &Platform{client: client}
	ctx := context.Background()

	for _, id := range []string{"inc-1", "inc-2"} {
		if err := p.CordonForOwner(ctx, "gpu-1", id, "kubeneuron: ecc-dbe ("+id+")"); err != nil {
			t.Fatal(err)
		}
	}
	setHandoff(t, client, "gpu-1", "leave it down")

	released, remaining, err := p.ReleaseCordonOwners(ctx, "gpu-1", []string{"inc-1"})
	if err != nil {
		t.Fatal(err)
	}
	if released {
		t.Fatal("a non-final release reported the node released")
	}
	if remaining != 1 {
		t.Fatalf("remaining holders = %d, want 1", remaining)
	}
	got, err := client.CoreV1().Nodes().Get(ctx, "gpu-1", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !got.Spec.Unschedulable || got.Annotations[cordonHandoffAnnotation] == "" {
		t.Fatal("a non-final release disturbed the node or the takeover")
	}
}

// TestATakeoverPlacedMidReleaseIsNotRacedPast is the concurrency requirement.
//
// A GET, a check and a PATCH is not a check: the window between reading the
// node and writing the restore is exactly long enough for somebody to claim it.
// So the restore carries a `test` op asserting no takeover, and the apiserver —
// not our own re-read — is what rejects a write computed before the claim.
//
// Modelled by building the restore from the node as it was BEFORE the takeover
// and then applying it after, which is precisely the interleaving. Injecting
// the claim from inside a fake-client reactor would deadlock: the reactor runs
// under the tracker's lock and setting the annotation calls back into it.
func TestATakeoverPlacedMidReleaseIsNotRacedPast(t *testing.T) {
	client := fake.NewSimpleClientset(gpuNode("gpu-1", "8"))
	applyAPIServerPatchSemantics(client)
	p := &Platform{client: client}
	ctx := context.Background()

	if err := p.CordonForOwner(ctx, "gpu-1", "inc-1", "kubeneuron: ecc-dbe (inc-1)"); err != nil {
		t.Fatal(err)
	}

	// What the release sees when it reads: no takeover yet.
	before, err := client.CoreV1().Nodes().Get(ctx, "gpu-1", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ops := p.restoreOps("gpu-1", before)

	// An engineer claims the node in the window.
	setHandoff(t, client, "gpu-1", "claimed mid-release")

	patch, err := json.Marshal(ops)
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.CoreV1().Nodes().Patch(ctx, "gpu-1", k8stypes.JSONPatchType, patch, metav1.PatchOptions{})
	if err == nil {
		t.Fatal("a restore computed before the takeover was accepted after it; the node went " +
			"back to the scheduler while an engineer was claiming it")
	}
	if !apierrors.IsInvalid(err) && !apierrors.IsConflict(err) {
		t.Fatalf("the write failed for the wrong reason: %v", err)
	}

	got, err := client.CoreV1().Nodes().Get(ctx, "gpu-1", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !got.Spec.Unschedulable || got.Annotations[cordonHandoffAnnotation] == "" {
		t.Fatal("the rejected write still changed the node")
	}

	// And the retry that follows such a rejection does the right thing: it
	// re-reads, sees the takeover, and leaves the node down.
	if _, _, err := p.ReleaseCordonOwners(ctx, "gpu-1", []string{"inc-1"}); err != nil {
		t.Fatal(err)
	}
	if got, err = client.CoreV1().Nodes().Get(ctx, "gpu-1", metav1.GetOptions{}); err != nil {
		t.Fatal(err)
	}
	if !got.Spec.Unschedulable {
		t.Fatal("the retry after the rejected write released the node anyway")
	}
}

func TestInjectedAgentAuthClient(t *testing.T) {
	client := fake.NewClientset()
	p := &Platform{client: client}
	if p.AgentAuthClient() != client {
		t.Fatal("expected injected client for authentication")
	}
}

// The replacement is on another node. The old node's next list is empty,
// but the same namespace and name may still resolve to a different pod.
func TestEvictionUsesListedUID(t *testing.T) {
	old := drainPollInterval
	drainPollInterval = time.Millisecond
	defer func() { drainPollInterval = old }()
	resource := schema.GroupResource{Resource: "pods"}
	conflict := apierrors.NewConflict(resource, "job-0", errors.New("different UID"))
	gone := apierrors.NewNotFound(resource, "job-0")
	for _, mode := range []string{"ordinary", "forced", "targeted"} {
		for _, tc := range []struct {
			name     string
			uid      k8stypes.UID
			attempts int
			answer   error
		}{
			{"conflict", "listed", 1, conflict},
			{"retry-conflict", "listed", 2, conflict},
			{"not-found", "listed", 1, gone},
			{"retry-not-found", "listed", 2, gone},
			{"retry-accepted", "listed", 2, nil},
			{"missing-uid", "", 0, nil},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				listed := pod("job-0", controllerRef("StatefulSet"), corev1.PodRunning, false)
				listed.UID = tc.uid
				if mode == "forced" {
					listed.OwnerReferences = nil
				}
				client := fake.NewSimpleClientset(listed)
				p := &Platform{client: client}
				start := testutil.ToFloat64(metrics.ForcedUnmanagedEvictions)
				attempts, reads := 0, 0
				client.PrependReactor("get", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
					reads++
					if action.GetNamespace() != listed.Namespace || action.(k8stesting.GetAction).GetName() != listed.Name {
						t.Fatal("read a different pod")
					}
					if attempts < tc.attempts {
						return true, listed.DeepCopy(), nil
					}
					if tc.attempts == 2 {
						replacement := listed.DeepCopy()
						replacement.UID = "new"
						replacement.Spec.NodeName = "n2"
						return true, replacement, nil
					}
					return true, nil, gone
				})
				client.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
					ev := action.(k8stesting.CreateAction).GetObject().(*policyv1.Eviction)
					attempts++
					opts := ev.DeleteOptions
					if opts == nil || opts.Preconditions == nil || opts.Preconditions.UID == nil || *opts.Preconditions.UID != listed.UID {
						t.Fatalf("attempt %d not confined to the listed UID", attempts)
					}
					if mode == "targeted" && opts.GracePeriodSeconds != nil {
						t.Error("targeted eviction changed the grace period")
					}
					if attempts < tc.attempts {
						return true, nil, budgetRefusal()
					}
					if err := client.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("pods"), listed.Namespace, listed.Name); err != nil {
						t.Fatal(err)
					}
					return true, nil, tc.answer
				})
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				var err error
				wantAccepted := tc.uid != "" && tc.answer == nil
				if mode == "targeted" {
					ws, listErr := p.NodeWorkloads(ctx, "n1")
					if listErr != nil || len(ws) != 1 {
						t.Fatalf("listing: %v, got %d workloads", listErr, len(ws))
					}
					var accepted bool
					accepted, err = p.EvictWorkload(ctx, ws[0])
					if accepted != wantAccepted {
						t.Errorf("accepted %t, want %t", accepted, wantAccepted)
					}
				} else {
					err = p.Drain(ctx, "n1", platform.DrainOptions{Force: mode == "forced", GracePeriod: time.Minute})
				}
				wantReads := max(tc.attempts-1, 0) // one for each refusal
				if tc.answer == conflict {
					wantReads++
				}
				if reads != wantReads {
					t.Errorf("GETs %d, want %d", reads, wantReads)
				}
				if attempts != tc.attempts || (err != nil) != (tc.uid == "") {
					t.Fatalf("attempts %d, want %d, error %v", attempts, tc.attempts, err)
				}
				wantCount := 0.0
				if mode == "forced" && wantAccepted {
					wantCount = 1
				}
				if got := testutil.ToFloat64(metrics.ForcedUnmanagedEvictions) - start; got != wantCount {
					t.Errorf("counted %v, want %v", got, wantCount)
				}
			})
		}
	}
}

func TestDrainReportsOnlyTheLastRefusal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := fake.NewSimpleClientset(pod("app", controllerRef("ReplicaSet"), corev1.PodRunning, false))
		requests := 0
		client.PrependReactor("create", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			requests++
			if requests == 1 {
				return true, nil, budgetRefusal()
			}
			return true, nil, apierrors.NewTooManyRequests("busy", 0)
		})
		err := (&Platform{client: client}).Drain(t.Context(), "n1", platform.DrainOptions{Timeout: 3 * drainPollInterval / 2})
		wantStopped(t, err, context.DeadlineExceeded,
			"the eviction of 1 pod(s) was not confirmed (default/app)",
			"the eviction of 1 pod(s) was not confirmed")
		if requests != 2 {
			t.Fatalf("got %d requests, want 2", requests)
		}
	})
}

// A budget refusal is not reported when the API gave another answer after it.
func TestDrainForgetsARefusalAfterAnotherAnswer(t *testing.T) {
	const (
		plain  = "the eviction of 1 pod(s) was not confirmed"
		budget = "; a disruption budget refused the eviction of 1 of them"
	)
	for _, mode := range []string{"ordinary", "forced"} {
		for _, tc := range []struct {
			name   string
			answer func(ctx context.Context) error // to the second request
			budget bool
		}{
			{"conflict whose read expires", func(context.Context) error {
				return apierrors.NewConflict(corev1.Resource("pods"), "app", errors.New("changed"))
			}, false},
			{"server error at the deadline", func(ctx context.Context) error {
				<-ctx.Done()
				return apierrors.NewInternalError(errors.New("failed"))
			}, false},
			{"no answer", func(ctx context.Context) error {
				<-ctx.Done()
				return fmt.Errorf("Post: %w", ctx.Err())
			}, true},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					listed := pod("app", controllerRef("ReplicaSet"), corev1.PodRunning, false)
					if mode == "forced" {
						listed.OwnerReferences = nil
					}
					client := fake.NewSimpleClientset(listed)
					ctx, cancel := context.WithTimeout(t.Context(), 3*drainPollInterval/2)
					defer cancel()
					requests := 0
					client.PrependReactor("create", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
						if requests++; requests == 1 {
							return true, nil, budgetRefusal()
						}
						return true, nil, tc.answer(ctx)
					})
					client.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
						if requests == 1 {
							return false, nil, nil
						}
						<-ctx.Done()
						return true, nil, ctx.Err()
					})
					err := (&Platform{client: client}).Drain(ctx, "n1", platform.DrainOptions{Force: mode == "forced"})
					detail, result := plain+" (default/app)", plain
					if tc.budget {
						detail += budget + "; kubectl get pdb -n <namespace> lists the budgets"
						result += budget
					}
					wantStopped(t, err, context.DeadlineExceeded, detail, result)
					if requests != 2 {
						t.Fatalf("got %d requests, want 2", requests)
					}
				})
			})
		}
	}
}

// A pod that is proven gone leaves the list of forced evictions at once, also
// when the drain fails later. A pod whose read failed stays on it.
func TestForcedDrainForgetsAGonePod(t *testing.T) {
	notFound := apierrors.NewNotFound(corev1.Resource("pods"), "job-0")
	conflict := apierrors.NewConflict(corev1.Resource("pods"), "job-0", errors.New("changed"))
	replaced := func(context.Context) error { return nil }
	missing := func(context.Context) error { return notFound }
	expired := func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
	for _, tc := range []struct {
		name    string
		answers []error                     // to the requests, in order
		read    func(context.Context) error // after the last answer; nil shows the new pod
		kept    bool
	}{
		{"not found", []error{notFound}, nil, false},
		{"budget, replaced", []error{budgetRefusal()}, replaced, false},
		{"budget, missing", []error{budgetRefusal()}, missing, false},
		{"conflict, replaced", []error{conflict}, replaced, false},
		{"conflict, missing", []error{conflict}, missing, false},
		{"replaced at the second request", []error{budgetRefusal(), budgetRefusal()}, replaced, false},
		{"not found at the second request", []error{budgetRefusal(), notFound}, nil, false},
		{"read expired", []error{budgetRefusal()}, expired, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				listed := pod("job-0", nil, corev1.PodRunning, false)
				listed.UID = "abc-01"
				client := fake.NewSimpleClientset(listed)
				ctx, cancel := context.WithTimeout(t.Context(), 5*drainPollInterval/2)
				defer cancel()
				requests := 0
				client.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
					ev := action.(k8stesting.CreateAction).GetObject().(*policyv1.Eviction)
					if uid := ev.DeleteOptions.Preconditions.UID; uid == nil || *uid != listed.UID {
						t.Error("lost the listed UID")
					}
					requests++
					if requests > len(tc.answers) {
						t.Error("a request after the last answer")
						return true, nil, notFound
					}
					if requests == len(tc.answers) && !tc.kept {
						next := listed.DeepCopy()
						next.UID = "abc-02"
						if err := client.Tracker().Update(corev1.SchemeGroupVersion.WithResource("pods"), next, next.Namespace); err != nil {
							t.Error(err)
						}
					}
					return true, nil, tc.answers[requests-1]
				})
				client.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
					if requests < len(tc.answers) {
						return false, nil, nil
					}
					err := tc.read(ctx)
					return err != nil, nil, err
				})
				p := &Platform{client: client}
				counted := testutil.ToFloat64(metrics.ForcedUnmanagedEvictions)
				err := p.Drain(ctx, "n1", platform.DrainOptions{Force: true})
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("got %v, want the deadline", err)
				}
				if _, kept := p.forced["n1"][listed.UID]; kept != tc.kept {
					t.Errorf("the pod is on the list: %t, want %t", kept, tc.kept)
				}
				if _, node := p.forced["n1"]; node != tc.kept {
					t.Errorf("the node is on the list: %t, want %t", node, tc.kept)
				}
				if got := testutil.ToFloat64(metrics.ForcedUnmanagedEvictions) - counted; got != 0 {
					t.Errorf("counted %v forced evictions, want 0", got)
				}
			})
		})
	}
}

// "Too many requests" can be the answer before the UID is compared, so it does
// not say whether the listed pod is still there.
func TestRefusedEvictionReadsThePod(t *testing.T) {
	refusals := map[string]func() error{
		"budget": budgetRefusal,
		"busy":   func() error { return apierrors.NewTooManyRequests("busy", 0) },
	}
	for _, mode := range []string{"ordinary", "forced", "targeted"} {
		for refusal, refuse := range refusals {
			for _, tc := range []struct {
				name string
				uid  k8stypes.UID // of the pod the read returns
				err  error        // of the read
				gone bool
			}{
				{"replaced", "new", nil, true},
				{"replaced, same start", "lister", nil, true},
				{"replaced, longer UID", "listed-2", nil, true},
				{"replaced, shorter UID", "list", nil, true},
				{"missing", "", apierrors.NewNotFound(corev1.Resource("pods"), "job-0"), true},
				{"same-uid", "listed", nil, false},
				{"no-uid", "", nil, false},
				{"read-failed", "", apierrors.NewInternalError(errors.New("read failed")), false},
				{"read-forbidden", "", apierrors.NewForbidden(corev1.Resource("pods"), "job-0", errors.New("no")), false},
				{"read-throttled", "", apierrors.NewTooManyRequests("busy", 0), false},
			} {
				t.Run(mode+"/"+refusal+"/"+tc.name, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						listed := pod("job-0", controllerRef("StatefulSet"), corev1.PodRunning, false)
						listed.UID = "listed"
						if mode == "forced" {
							listed.OwnerReferences = nil
						}
						client := fake.NewSimpleClientset(listed)
						remove := func() {
							if err := client.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("pods"), listed.Namespace, listed.Name); err != nil {
								t.Error(err)
							}
						}
						attempts, reads := 0, 0
						client.PrependReactor("get", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
							reads++
							// A resource version would allow an answer from the API server's cache.
							if opts := action.(k8stesting.GetActionImpl).GetOptions; opts != (metav1.GetOptions{}) {
								t.Errorf("read with options %+v, want none", opts)
							}
							if tc.err != nil {
								return true, nil, tc.err
							}
							current := listed.DeepCopy()
							current.UID = tc.uid
							return true, current, nil
						})
						client.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
							attempts++
							ev := action.(k8stesting.CreateAction).GetObject().(*policyv1.Eviction)
							if uid := ev.DeleteOptions.Preconditions.UID; uid == nil || *uid != listed.UID {
								t.Error("lost the listed UID")
							}
							if tc.gone {
								remove()
							}
							if tc.gone || attempts <= 2 {
								return true, nil, refuse()
							}
							remove()
							return true, nil, nil
						})
						p := &Platform{client: client}
						counted := testutil.ToFloat64(metrics.ForcedUnmanagedEvictions)
						begin := time.Now()
						ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
						defer cancel()
						var err error
						if mode == "targeted" {
							var accepted bool
							accepted, err = p.EvictWorkload(ctx, platform.Workload{Namespace: listed.Namespace, Name: listed.Name, UID: "listed"})
							if accepted == tc.gone {
								t.Errorf("accepted %t with the pod gone %t", accepted, tc.gone)
							}
						} else {
							err = p.Drain(ctx, "n1", platform.DrainOptions{Force: mode == "forced"})
						}
						if err != nil {
							t.Fatal(err)
						}
						wantAttempts, wantReads, wantTook, wantCount := 3, 2, 2*drainPollInterval, 0.0
						if tc.gone {
							wantAttempts, wantReads, wantTook = 1, 1, 0
						} else if mode == "forced" {
							wantCount = 1
						}
						if attempts != wantAttempts || reads != wantReads {
							t.Errorf("requests %d, reads %d, want %d and %d", attempts, reads, wantAttempts, wantReads)
						}
						if took := time.Since(begin); took != wantTook {
							t.Errorf("took %s, want %s", took, wantTook)
						}
						if got := testutil.ToFloat64(metrics.ForcedUnmanagedEvictions) - counted; got != wantCount {
							t.Errorf("counted %v forced evictions, want %v", got, wantCount)
						}
					})
				})
			}
		}
	}
}

// The error names a disruption budget only when the last answer did.
func TestEvictWorkloadRefusedUntilTheDeadline(t *testing.T) {
	busy := func() error { return apierrors.NewTooManyRequests("busy", 0) }
	const (
		budgetText = "evicting ml/app: still blocked by a PodDisruptionBudget: context deadline exceeded"
		busyText   = `evicting ml/app: the API server still answered "too many requests" and named no disruption budget: context deadline exceeded`
	)
	for _, tc := range []struct {
		name    string
		answers []func() error
		want    string
	}{
		{"budget", []func() error{budgetRefusal}, budgetText},
		{"busy", []func() error{busy}, busyText},
		{"budget, then busy", []func() error{budgetRefusal, busy}, busyText},
		{"busy, then budget", []func() error{busy, budgetRefusal}, budgetText},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				listed := pod("app", controllerRef("ReplicaSet"), corev1.PodRunning, false)
				listed.Namespace, listed.UID = "ml", "one"
				client := fake.NewSimpleClientset(listed)
				requests := 0
				client.PrependReactor("create", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
					requests++
					return true, nil, tc.answers[requests-1]()
				})
				limit := time.Duration(len(tc.answers))*drainPollInterval - drainPollInterval/2
				ctx, cancel := context.WithTimeout(t.Context(), limit)
				defer cancel()
				accepted, err := (&Platform{client: client}).EvictWorkload(ctx, platform.Workload{Namespace: "ml", Name: "app", UID: "one"})
				if accepted || !errors.Is(err, context.DeadlineExceeded) || err.Error() != tc.want {
					t.Errorf("accepted %v, error %v, want %s", accepted, err, tc.want)
				}
				if requests != len(tc.answers) {
					t.Errorf("%d requests, want %d", requests, len(tc.answers))
				}
			})
		})
	}
}

func TestEvictionConflictWithoutAReadableUID(t *testing.T) {
	current := pod("app", controllerRef("ReplicaSet"), corev1.PodRunning, false)
	current.UID = ""
	client := fake.NewSimpleClientset(current)
	client.PrependReactor("create", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewConflict(corev1.Resource("pods"), current.Name, errors.New("concurrent update"))
	})
	status, err := (&Platform{client: client}).requestEviction(t.Context(), current.Namespace, current.Name, "listed", nil)
	if status != evictionFailed || err == nil || !strings.Contains(err.Error(), "without its UID") {
		t.Fatalf("status %v, error %v, want failure on missing UID", status, err)
	}
}

func TestEvictionConflictWithPodStillPresent(t *testing.T) {
	old := drainPollInterval
	drainPollInterval = time.Millisecond
	defer func() { drainPollInterval = old }()
	resource := schema.GroupResource{Resource: "pods"}
	conflict := apierrors.NewConflict(resource, "job-0", errors.New("concurrent update"))
	for _, mode := range []string{"ordinary", "forced", "targeted"} {
		for _, tc := range []struct {
			name    string
			readErr error
		}{
			{"same-uid", nil},
			{"read-conflict", apierrors.NewConflict(resource, "job-0", errors.New("read failed"))},
			{"read-throttled", apierrors.NewTooManyRequests("read failed", 0)},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				listed := pod("job-0", controllerRef("StatefulSet"), corev1.PodRunning, false)
				if mode == "forced" {
					listed.OwnerReferences = nil
				}
				client := fake.NewSimpleClientset(listed)
				p := &Platform{client: client}
				start := testutil.ToFloat64(metrics.ForcedUnmanagedEvictions)
				attempts, reads := 0, 0
				client.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
					reads++
					return tc.readErr != nil, nil, tc.readErr
				})
				client.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
					attempts++
					ev := action.(k8stesting.CreateAction).GetObject().(*policyv1.Eviction)
					if ev.DeleteOptions == nil || ev.DeleteOptions.Preconditions == nil || ev.DeleteOptions.Preconditions.UID == nil || *ev.DeleteOptions.Preconditions.UID != listed.UID {
						t.Fatal("lost the listed UID")
					}
					if attempts <= 2 {
						return true, nil, conflict
					}
					// A drain must retry conflicts on both the first send and a retry.
					if err := client.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("pods"), listed.Namespace, listed.Name); err != nil {
						t.Fatal(err)
					}
					return true, nil, nil
				})
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				wantAttempts, wantReads, wantErr := 1, 1, tc.readErr
				wantCount := 0.0
				var err error
				if mode == "targeted" {
					var accepted bool
					accepted, err = p.EvictWorkload(ctx, platform.Workload{Namespace: listed.Namespace, Name: listed.Name, UID: string(listed.UID)})
					if accepted {
						t.Fatal("reported acceptance after a conflict")
					}
					if tc.readErr != nil && (err == nil || !strings.Contains(err.Error(), "checking pod after eviction conflict")) {
						t.Fatalf("missing read failure context: %v", err)
					}
					if wantErr == nil {
						wantErr = conflict
					}
				} else {
					err = p.Drain(ctx, "n1", platform.DrainOptions{Force: mode == "forced"})
					if tc.readErr == nil {
						wantAttempts, wantReads = 3, 2
						if mode == "forced" {
							wantCount = 1
						}
					}
				}
				if !errors.Is(err, wantErr) || attempts != wantAttempts || reads != wantReads {
					t.Fatalf("error %v, attempts %d, reads %d, want %v, %d, %d", err, attempts, reads, wantErr, wantAttempts, wantReads)
				}
				if got := testutil.ToFloat64(metrics.ForcedUnmanagedEvictions) - start; got != wantCount {
					t.Errorf("counted %v, want %v", got, wantCount)
				}
			})
		}
	}
}

func TestForcedEvictionsCountAcceptedPodsOnce(t *testing.T) {
	old := drainPollInterval
	drainPollInterval = time.Millisecond
	defer func() { drainPollInterval = old }()
	bare := pod("bare", nil, corev1.PodRunning, false)
	bare.UID = "first"
	client := fake.NewSimpleClientset(bare)
	p := &Platform{client: client}
	counter := metrics.ForcedUnmanagedEvictions
	start := testutil.ToFloat64(counter)
	attempts := 0
	var answer error
	var logged bytes.Buffer
	saved := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(saved) })
	before := start
	client.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "eviction" {
			return false, nil, nil
		}
		attempts++
		if testutil.ToFloat64(counter) != before || logged.Len() != 0 {
			t.Error("counted before the API answered")
		}
		return true, nil, answer
	})
	// Leave the same pod listed even after acceptance, like a stuck drain.
	drain := func(name string, err error, want float64) {
		t.Helper()
		answer = err
		attempts = 0
		before = testutil.ToFloat64(counter)
		logged.Reset()
		if err := p.Drain(t.Context(), "n1", platform.DrainOptions{Force: true, Timeout: 30 * time.Millisecond}); err == nil || attempts == 0 {
			t.Fatalf("%s: drain error %v, attempts %d", name, err, attempts)
		}
		if got := strings.Count(logged.String(), "pods=default/bare"); got != int(want-(before-start)) {
			t.Errorf("%s: unexpected log %q", name, logged.String())
		}
		if got := testutil.ToFloat64(counter) - start; got != want {
			t.Errorf("%s: counted %v, want %v", name, got, want)
		}
	}
	drain("failed", errors.New("refused"), 0)
	drain("budget refused", budgetRefusal(), 0)
	drain("already gone", apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, bare.Name), 0)
	drain("accepted", nil, 1)
	drain("same pod", nil, 1)
	pods := client.CoreV1().Pods(bare.Namespace)
	if err := pods.Delete(t.Context(), bare.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	bare.UID = "second"
	if _, err := pods.Create(t.Context(), bare, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	drain("new pod under the same name", nil, 2)
}

func TestForcedEvictionsCountOnlyAfterRetry(t *testing.T) {
	old := drainPollInterval
	drainPollInterval = time.Millisecond
	defer func() { drainPollInterval = old }()
	bare := pod("bare", nil, corev1.PodRunning, false)
	bare.UID = "bare"
	ending := pod("ending", nil, corev1.PodRunning, false)
	now := metav1.Now()
	ending.DeletionTimestamp = &now
	client := fake.NewSimpleClientset(bare, ending, pod("managed", controllerRef("ReplicaSet"), corev1.PodRunning, false))
	counter := metrics.ForcedUnmanagedEvictions
	start := testutil.ToFloat64(counter)
	var evicted []string
	evictByDeleting(client, &evicted)
	attempts := 0
	client.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		ev := action.(k8stesting.CreateAction).GetObject().(*policyv1.Eviction)
		if ev.Name == bare.Name {
			attempts++
			if testutil.ToFloat64(counter) != start {
				t.Error("counted before acceptance")
			}
			if attempts == 1 {
				return true, nil, budgetRefusal()
			}
		}
		return false, nil, nil
	})
	p := &Platform{client: client}
	if err := p.Drain(t.Context(), "n1", platform.DrainOptions{Force: true, Timeout: 5 * time.Second}); err != nil {
		t.Fatal(err)
	}
	if got := testutil.ToFloat64(counter) - start; attempts != 2 || got != 1 {
		t.Fatalf("attempts %d, counted %v, want two attempts and one pod", attempts, got)
	}
	if _, ok := p.forced["n1"]; ok {
		t.Error("still tracking the node after a successful drain")
	}
}

func TestForcedEvictionsPartialDrain(t *testing.T) {
	first, last := pod("a", nil, corev1.PodRunning, false), pod("b", nil, corev1.PodRunning, false)
	first.UID, last.UID = "a", "b"
	client := fake.NewSimpleClientset(first, last)
	p := &Platform{client: client}
	start := testutil.ToFloat64(metrics.ForcedUnmanagedEvictions)
	client.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		ev := action.(k8stesting.CreateAction).GetObject().(*policyv1.Eviction)
		if ev.Name == last.Name {
			return true, nil, errors.New("refused")
		}
		return true, nil, nil
	})
	for range 2 {
		if err := p.Drain(t.Context(), "n1", platform.DrainOptions{Force: true, Timeout: time.Second}); err == nil {
			t.Fatal("expected refusal")
		}
		if got := testutil.ToFloat64(metrics.ForcedUnmanagedEvictions) - start; got != 1 {
			t.Fatalf("counted %v, want only the first pod", got)
		}
		if flag := p.forced["n1"][first.UID]; flag == nil || !flag.Load() {
			t.Fatal("failed drain forgot the accepted eviction")
		}
	}
	if err := client.CoreV1().Pods(first.Namespace).Delete(t.Context(), first.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := p.Drain(t.Context(), "n1", platform.DrainOptions{Force: true, Timeout: time.Second}); err == nil {
		t.Fatal("expected refusal for the remaining pod")
	}
	if tracked := p.forced["n1"]; len(tracked) != 1 || tracked[last.UID] == nil {
		t.Fatalf("want only the remaining pod tracked, got %v", tracked)
	}
}

func TestForcedEvictionRetryForAPreviouslyUnmanagedPod(t *testing.T) {
	terminating := pod("bare", nil, corev1.PodRunning, false)
	now := metav1.Now()
	terminating.DeletionTimestamp = &now
	for _, tc := range []struct {
		name     string
		next     *corev1.Pod
		requests int
	}{
		{"terminating", terminating, 2},
		{"completed", pod("bare", nil, corev1.PodSucceeded, false), 1},
		{"adopted", pod("bare", controllerRef("ReplicaSet"), corev1.PodRunning, false), 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				bare := pod("bare", nil, corev1.PodRunning, false)
				bare.UID = "tracked"
				client := fake.NewSimpleClientset(bare)
				p := &Platform{client: client}
				start := testutil.ToFloat64(metrics.ForcedUnmanagedEvictions)
				pods := corev1.SchemeGroupVersion.WithResource("pods")
				requests := 0
				client.PrependReactor("create", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
					requests++
					if requests == 1 {
						return true, nil, nil
					}
					if seen := p.countedEvictions("n1")[bare.UID]; seen == nil || !seen.Load() {
						t.Fatal("retry lost the accepted eviction before the pod was gone")
					}
					return true, nil, client.Tracker().Delete(pods, bare.Namespace, bare.Name)
				})
				opts := platform.DrainOptions{Force: true, Timeout: 3 * drainPollInterval}
				if err := p.Drain(t.Context(), "n1", opts); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("first drain: %v, want timeout", err)
				}
				tc.next.UID = bare.UID
				if err := client.Tracker().Update(pods, tc.next, bare.Namespace); err != nil {
					t.Fatal(err)
				}
				if err := p.Drain(t.Context(), "n1", opts); err != nil {
					t.Fatal(err)
				}
				if got := testutil.ToFloat64(metrics.ForcedUnmanagedEvictions) - start; requests != tc.requests || got != 1 || len(p.forced) != 0 {
					t.Fatalf("requests %d, counted %v, retained %v", requests, got, p.forced)
				}
			})
		})
	}
}

func TestForcedEvictionTracksOnlyPreviouslyListedTerminatingPods(t *testing.T) {
	p := &Platform{}
	a := pod("a", nil, corev1.PodRunning, false)
	b := pod("b", nil, corev1.PodRunning, false)
	a.UID, b.UID = "a", "b"
	first := p.trackEvictions("n1", nil, []corev1.Pod{*a})
	now := metav1.Now()
	a.DeletionTimestamp, b.DeletionTimestamp = &now, &now
	retry := p.trackEvictions("n1", p.countedEvictions("n1"), []corev1.Pod{*a, *b})
	if len(retry) != 1 || retry[a.UID] != first[a.UID] || p.countedEvictions("n1")[b.UID] != nil {
		t.Fatalf("tracked %v, want only the original flag for a", retry)
	}
}

func TestOverlappingForcedEvictions(t *testing.T) {
	p := &Platform{}
	a := pod("a", nil, corev1.PodRunning, false)
	b := pod("b", nil, corev1.PodRunning, false)
	a.UID, b.UID = "a", "b"
	first := p.trackEvictions("n1", nil, []corev1.Pod{*a})
	previous := p.countedEvictions("n1")
	second := p.trackEvictions("n1", nil, []corev1.Pod{*a, *b})
	first[a.UID].Store(true)
	p.trackEvictions("n1", first, nil)
	late := p.trackEvictions("n1", previous, []corev1.Pod{*a})
	if !second[a.UID].Load() || !late[a.UID].Load() {
		t.Fatal("a delayed reply lost the first count")
	}
	if p.countedEvictions("n1")[b.UID] != second[b.UID] {
		t.Fatal("an earlier drain forgot a later eviction")
	}
}

// The first drain lists the pod, gets a budget refusal and waits. Another
// drain lists it too and gets an acceptance. The first drain then retries
// from its original list, which still has no deletion timestamp.
func TestForcedEvictionRetryOverlapsAnotherDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		bare := pod("bare", nil, corev1.PodRunning, false)
		bare.UID = "same"
		client := fake.NewSimpleClientset(bare)
		p := &Platform{client: client}
		start := testutil.ToFloat64(metrics.ForcedUnmanagedEvictions)
		requests := 0
		client.PrependReactor("create", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			requests++
			if requests == 1 {
				return true, nil, budgetRefusal()
			}
			if requests == 2 {
				ending := bare.DeepCopy()
				now := metav1.Now()
				ending.DeletionTimestamp = &now
				return true, nil, client.Tracker().Update(corev1.SchemeGroupVersion.WithResource("pods"), ending, bare.Namespace)
			}
			return true, nil, nil
		})
		opts := platform.DrainOptions{Force: true, Timeout: 3 * drainPollInterval}
		first := make(chan error, 1)
		go func() { first <- p.Drain(t.Context(), "n1", opts) }()
		synctest.Wait()
		if requests != 1 {
			t.Fatalf("first drain made %d requests before retry", requests)
		}
		second := p.Drain(t.Context(), "n1", opts)
		if err := <-first; err == nil || second == nil {
			t.Fatal("both drains should time out waiting for termination")
		}
		if got := testutil.ToFloat64(metrics.ForcedUnmanagedEvictions) - start; requests != 3 || got != 1 {
			t.Fatalf("requests %d, counted %v, want one pod after two acceptances", requests, got)
		}
	})
}

func TestScratchWarningBeforeRefusedEviction(t *testing.T) {
	bare := pod("bare", nil, corev1.PodRunning, false)
	bare.UID = "bare"
	bare.Spec.Volumes = []corev1.Volume{{Name: "scratch", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
	client := fake.NewSimpleClientset(bare)
	refused := errors.New("refused")
	client.PrependReactor("create", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, refused
	})
	var logged bytes.Buffer
	saved := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(saved) })
	p := &Platform{client: client}
	if err := p.Drain(t.Context(), "n1", platform.DrainOptions{Force: true}); !errors.Is(err, refused) {
		t.Fatalf("expected refusal, got %v", err)
	}
	if got := logged.String(); !strings.Contains(got, "drain found pods with emptyDir volumes that are not memory-backed; data in such a volume does not move with a pod") || !strings.Contains(got, "pods=default/bare") || strings.Count(got, "level=WARN") != 1 {
		t.Fatalf("scratch warning on refusal: %q", got)
	}
}
