// SPDX-License-Identifier: Apache-2.0
package controller

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// notReadySince gives pod a Ready condition False since since, and a start
// at started (none where started is zero).
func notReadySince(pod *corev1.Pod, since, started time.Time) *corev1.Pod {
	pod.Status.Conditions = []corev1.PodCondition{
		{Type: corev1.PodScheduled, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(started.Add(-time.Hour))},
		{Type: corev1.PodReady, Status: corev1.ConditionFalse, LastTransitionTime: metav1.NewTime(since)},
	}
	if !started.IsZero() {
		pod.Status.StartTime = ptr.To(metav1.NewTime(started))
	}
	return pod
}

// restartingAfter is a container the kubelet waits to restart after restarts
// earlier ones, the last of which exited with code.
func restartingAfter(restarts, code int32) corev1.ContainerStatus {
	status := restarting(code, "")
	status.RestartCount = restarts
	return status
}

// An agent that refuses to start for missing nvidia-smi makes an incident on
// its node wait, and once it has refused for hostToolingRefusalHold with at
// least three restarts, go to a person. "Since" is when its Pod became not
// ready, or its start where that is later. Any other state tells nothing.
func TestHostToolingRefusalOfAnAgentPod(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	hold := hostToolingRefusalHold
	pod := func(status corev1.ContainerStatus, since, started time.Time) *corev1.Pod {
		return notReadySince(refusalPod("a", "n1", "fleet-agent", "uid-ds", status), since, started)
	}
	ready := running(now.Add(-time.Hour), 4, 78)
	ready.Ready = true
	noCondition := refusalPod("a", "n1", "fleet-agent", "uid-ds", restartingAfter(6, 78))
	cases := []struct {
		name  string
		pod   *corev1.Pod
		want  hostToolingVerdict
		since time.Time
	}{
		{"refused for the hold", pod(restartingAfter(6, 78), now.Add(-hold), time.Time{}), hostToolingHandOver, now.Add(-hold)},
		{"refused for longer", pod(restartingAfter(9, 78), now.Add(-time.Hour), now.Add(-2*time.Hour)), hostToolingHandOver, now.Add(-time.Hour)},
		{"a second short of the hold", pod(restartingAfter(6, 78), now.Add(-hold+time.Second), time.Time{}), hostToolingWait, now.Add(-hold + time.Second)},
		{"long enough, two restarts", pod(restartingAfter(2, 78), now.Add(-time.Hour), time.Time{}), hostToolingWait, now.Add(-time.Hour)},
		{"the Pod started after it became not ready", pod(restartingAfter(6, 78), now.Add(-time.Hour), now.Add(-time.Minute)), hostToolingWait, now.Add(-time.Minute)},
		{"restarted, running less than a minute", pod(running(now.Add(-10*time.Second), 6, 78), now.Add(-time.Hour), time.Time{}), hostToolingHandOver, now.Add(-time.Hour)},
		{"exited, not restarted yet", pod(exited(78, ""), now.Add(-time.Minute), time.Time{}), hostToolingWait, now.Add(-time.Minute)},
		{"the driver (79)", pod(restartingAfter(9, 79), now.Add(-time.Hour), time.Time{}), hostToolingNone, time.Time{}},
		{"another exit", pod(restartingAfter(9, 1), now.Add(-time.Hour), time.Time{}), hostToolingNone, time.Time{}},
		{"ready", pod(ready, now.Add(-time.Hour), time.Time{}), hostToolingNone, time.Time{}},
		{"running for an hour", pod(running(now.Add(-time.Hour), 6, 78), now.Add(-2*time.Hour), time.Time{}), hostToolingNone, time.Time{}},
		{"no Ready condition", noCondition, hostToolingNone, time.Time{}},
		{"a time after now", pod(restartingAfter(9, 78), now.Add(time.Minute), time.Time{}), hostToolingNone, time.Time{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, verdict := hostToolingRefusalOf(tc.pod, now)
			if verdict != tc.want || !got.Since.Equal(tc.since) {
				t.Fatalf("verdict %d since %v, want %d since %v", verdict, got.Since, tc.want, tc.since)
			}
		})
	}
}

// The node's agent Pods are read for that node only, from the DaemonSets the
// installation owns; a Pod that is going away or not controlled by such a
// DaemonSet is not one of them. Exactly one Pod is judged: none, or two while
// a DaemonSet changes, and a failed read, tell nothing.
func TestNodeHostToolingRefusalReadsTheNodesAgentPod(t *testing.T) {
	now := time.Now()
	refusing := func(name, node, ds, dsUID string) *corev1.Pod {
		return notReadySince(refusalPod(name, node, ds, dsUID, restartingAfter(6, 78)), now.Add(-time.Hour), time.Time{})
	}
	leaving := refusing("leaving", "n3", "fleet-agent", "uid-ds")
	leaving.DeletionTimestamp, leaving.Finalizers = ptr.To(metav1.Now()), []string{"example.com/hold"}
	client := fake.NewClientset(
		refusalDaemonSet("fleet-agent", "uid-ds", "uid-a"),
		refusalDaemonSet("fleet-agent-detect-journal-var", "uid-journal", "uid-a"),
		refusalDaemonSet("fleet-agent-detect", "uid-other", "uid-b"),
		refusing("a1", "n1", "fleet-agent", "uid-ds"),
		// Two agents while the node moves between variants.
		refusing("a2", "n2", "fleet-agent", "uid-ds"), refusing("j2", "n2", "fleet-agent-detect-journal-var", "uid-journal"),
		leaving,
		refusing("o4", "n4", "fleet-agent-detect", "uid-other"),
		refusing("j5", "n5", "fleet-agent-detect-journal-var", "uid-journal"),
	)
	c := &Controller{}
	c.ConfigureNodeAgentPods(client, "kube-neuron", "uid-a", agentDaemonSets)
	for node, want := range map[string]hostToolingVerdict{
		"n1": hostToolingHandOver, "n2": hostToolingNone, "n3": hostToolingNone, "n4": hostToolingNone,
		"n5": hostToolingHandOver, "n6": hostToolingNone, "": hostToolingNone,
	} {
		if _, got := c.nodeHostToolingRefusal(t.Context(), node, now); got != want {
			t.Errorf("node %q: verdict %d, want %d", node, got, want)
		}
	}

	client.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver unavailable")
	})
	if _, got := c.nodeHostToolingRefusal(t.Context(), "n1", now); got != hostToolingNone {
		t.Fatalf("a failed read: verdict %d, want none", got)
	}
	if _, got := (&Controller{}).nodeHostToolingRefusal(context.Background(), "n1", now); got != hostToolingNone {
		t.Fatalf("no reader: verdict %d, want none", got)
	}
}

// Two owned DaemonSets share a selector. Only one current agent on a
// node can speak for it, including during a rollout between variants.
func TestHostToolingPassSharesSelectorsAndChecksOwners(t *testing.T) {
	now := time.Now()
	pod := func(name, node, owner string) *corev1.Pod {
		return notReadySince(refusalPod(name, node, owner, "uid-"+owner, restartingAfter(2, 78)), now.Add(-time.Minute), time.Time{})
	}
	leaving := pod("leaving", "n1", "b")
	leaving.DeletionTimestamp, leaving.Finalizers = ptr.To(metav1.Now()), []string{"example.com/hold"}
	client := fake.NewClientset(
		refusalDaemonSet("a", "uid-a", "fleet"), refusalDaemonSet("b", "uid-b", "fleet"),
		refusalDaemonSet("other", "uid-other", "foreign"),
		pod("one", "n1", "a"), leaving, pod("foreign", "n1", "other"),
		pod("old", "n2", "a"), pod("new", "n2", "b"), pod("three", "n3", "b"),
	)
	c := &Controller{}
	c.ConfigureNodeAgentPods(client, "kube-neuron", "fleet", []string{"a", "b", "a", "other", "missing"})
	for range 2 {
		client.ClearActions()
		c.facts.begin()
		for node, want := range map[string]hostToolingVerdict{"n1": hostToolingWait, "n2": hostToolingNone, "n3": hostToolingWait, "n4": hostToolingNone} {
			if a, _ := c.checkHostTooling(t.Context(), node, now, c.facts.current()); a.verdict != want {
				t.Errorf("%s: verdict %d, want %d", node, a.verdict, want)
			}
		}
		c.facts.end()
		var gets, lists int
		for _, action := range client.Actions() {
			switch {
			case action.Matches("get", "daemonsets"):
				gets++
			case action.Matches("list", "pods"):
				lists++
				filter := action.(k8stesting.ListAction).GetListRestrictions()
				if !filter.Fields.Empty() || filter.Labels.String() != "app=agent" || action.GetNamespace() != "kube-neuron" {
					t.Fatalf("unexpected Pod list: %+v", action)
				}
			default:
				t.Fatalf("unexpected action: %+v", action)
			}
		}
		if gets != 4 || lists != 1 {
			t.Fatalf("%d DaemonSet reads and %d Pod lists, want 4 and 1", gets, lists)
		}
	}
}

// A failed read invalidates even the Pods read before it. A new pass
// tries again, without waiting for the readiness cache to expire.
func TestHostToolingPassKeepsReadFailure(t *testing.T) {
	for _, resource := range []string{"daemonsets", "pods"} {
		t.Run(resource, func(t *testing.T) {
			now := time.Now()
			pod := agentRefusing(78, 2, now.Add(-time.Minute))
			client := fake.NewClientset(refusalDaemonSet("kubeneuron-agent", "uid-ds", "fleet"), pod)
			failure := errors.New("unavailable")
			fail := true
			client.PrependReactor("*", resource, func(action k8stesting.Action) (bool, runtime.Object, error) {
				if fail && (resource == "pods" || action.(k8stesting.GetAction).GetName() == "missing") {
					return true, nil, failure
				}
				return false, nil, nil
			})
			c := &Controller{}
			c.ConfigureNodeAgentPods(client, "kube-neuron", "fleet", []string{"kubeneuron-agent", "missing"})
			for _, n := range []int{3, 50} {
				client.ClearActions()
				c.facts.begin()
				pass := c.facts.current()
				for i := range n {
					a, reused := c.checkHostTooling(t.Context(), "node-a", now, pass)
					if a.verdict != hostToolingNone || !errors.Is(pass.tooling.err, failure) || reused != (i > 0) {
						t.Fatalf("read %d: assessment %+v, error %v, reused %t", i, a, pass.tooling.err, reused)
					}
				}
				c.facts.end()
				want := 3
				if resource == "pods" {
					want = 2
				}
				if got := len(client.Actions()); got != want {
					t.Fatalf("%d requests for %d checks, want %d", got, n, want)
				}
			}
			fail = false
			c.facts.begin()
			defer c.facts.end()
			a, reused := c.checkHostTooling(t.Context(), "node-a", now, c.facts.current())
			if reused || a.verdict != hostToolingWait {
				t.Fatalf("after recovery: assessment %+v, reused %t", a, reused)
			}
		})
	}
}

// No agent answer can start a cordon while both slots are occupied.
// Reaching that hold needs only the shared read, even on an error.
func TestHostToolingBehindFullGate(t *testing.T) {
	for _, n := range []int{3, 50} {
		for _, failure := range []string{"daemonsets", "pods", "none"} {
			t.Run(fmt.Sprintf("n=%d/failure=%s", n, failure), func(t *testing.T) {
				f := waitingBook(t, "platform.cordon", "agent.reboot")
				f.incidents = f.incidents[:n]
				f.seed(t)
				f.c.health.read = map[string]bool{nodeHealthSource{}.name(): true}
				f.c.gate.OccupyRemediation(types.Target{Node: "busy-a"})
				f.c.gate.OccupyRemediation(types.Target{Node: "busy-b"})
				client := fake.NewClientset(refusalDaemonSet("kubeneuron-agent", "uid-ds", "fleet"))
				for _, inc := range f.incidents {
					pod := agentReady()
					pod.Name, pod.Spec.NodeName = "agent-"+inc.Target.Node, inc.Target.Node
					if err := client.Tracker().Add(pod); err != nil {
						t.Fatal(err)
					}
				}
				client.PrependReactor("*", failure, func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, errors.New("unavailable")
				})
				f.c.ConfigureNodeAgentPods(client, "kube-neuron", "fleet", []string{"kubeneuron-agent"})
				f.checkPasses(t, func(ctx context.Context) {
					client.ClearActions()
					f.c.reconcile(ctx)
					want := 2
					if failure == "daemonsets" {
						want = 1
					}
					actions := client.Actions()
					if len(actions) != want || !actions[0].Matches("get", "daemonsets") || want == 2 && !actions[1].Matches("list", "pods") {
						t.Fatalf("got %d requests, want one DaemonSet GET and %d Pod lists", len(actions), want-1)
					}
				}, liveRequests{})
				f.wantReason(t, "the limit on targets in repair at once is reached")
			})
		}
	}
}
