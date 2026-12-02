// SPDX-License-Identifier: Apache-2.0
package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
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
