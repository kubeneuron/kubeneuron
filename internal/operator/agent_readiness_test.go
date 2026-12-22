// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func rollingAgents(desired, updated int32) *appsv1.DaemonSet {
	return &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: "kubeneuron-agent", Namespace: "kube-neuron", Generation: 2},
		Spec:       appsv1.DaemonSetSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubeneuron.io/agent": "true"}}},
		Status: appsv1.DaemonSetStatus{ObservedGeneration: 2, DesiredNumberScheduled: desired, CurrentNumberScheduled: desired,
			UpdatedNumberScheduled: updated, NumberAvailable: desired - 1, NumberUnavailable: 1},
	}
}

// agentPodOn is an agent Pod on node: ready, or not ready after restarts, or
// not ready without one.
func agentPodOn(name, node string, ready bool, restarts int32) *corev1.Pod {
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	container := corev1.ContainerStatus{Name: "agent", Ready: ready, RestartCount: restarts}
	if restarts > 0 && !ready {
		container.State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}
		container.LastTerminationState = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 78, Message: "the container's own error"}}
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "kube-neuron", Labels: map[string]string{"kubeneuron.io/agent": "true"}},
		Spec:       corev1.PodSpec{NodeName: node},
		Status: corev1.PodStatus{
			Phase:             corev1.PodRunning,
			Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: status}},
			ContainerStatuses: []corev1.ContainerStatus{container},
		},
	}
}

func agentsNotAvailableFor(t *testing.T, agents *appsv1.DaemonSet, pods ...*corev1.Pod) string {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	objects := make([]client.Object, 0, len(pods))
	for _, pod := range pods {
		objects = append(objects, pod)
	}
	r := &KubeNeuronReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build(), Scheme: scheme}
	return r.agentsNotAvailable(context.Background(), agents)
}

// An agent that keeps restarting during an update holds the rolling update:
// the condition names its node, says the update has stopped with the counts,
// and ends with the command that shows why. The container's error is not in it.
func TestAgentsNotAvailableNamesTheRestartingNodeAndTheStoppedUpdate(t *testing.T) {
	got := agentsNotAvailableFor(t, rollingAgents(3, 2),
		agentPodOn("kubeneuron-agent-a", "node-a", true, 0),
		agentPodOn("kubeneuron-agent-b", "node-b", false, 5),
		agentPodOn("kubeneuron-agent-c", "node-c", true, 0))
	const want = "the agent on node node-b keeps restarting, so the agent update has stopped: 2 of 3 agents run the new version, " +
		"and the rest still run the previous one. To see why: kubectl -n kube-neuron logs kubeneuron-agent-b --previous"
	if got != want {
		t.Fatalf("message:\n got %q\nwant %q", got, want)
	}
}

// With every agent on the new version, or outside an update, there is no
// update to stop: only the node and the command.
func TestAgentsNotAvailableRestartingWithoutAStoppedUpdate(t *testing.T) {
	got := agentsNotAvailableFor(t, rollingAgents(2, 2),
		agentPodOn("kubeneuron-agent-a", "node-a", true, 0),
		agentPodOn("kubeneuron-agent-b", "node-b", false, 1))
	const want = "the agent on node node-b keeps restarting. To see why: kubectl -n kube-neuron logs kubeneuron-agent-b --previous"
	if got != want {
		t.Fatalf("message:\n got %q\nwant %q", got, want)
	}
}

// Several nodes: up to three names in node order, then a count; the command
// is for the first.
func TestAgentsNotAvailableNamesUpToThreeNodes(t *testing.T) {
	two := agentsNotAvailableFor(t, rollingAgents(4, 4),
		agentPodOn("kubeneuron-agent-z", "node-b", false, 2),
		agentPodOn("kubeneuron-agent-y", "node-a", false, 2))
	if want := "the agents on nodes node-a and node-b keep restarting. To see why: kubectl -n kube-neuron logs kubeneuron-agent-y --previous"; two != want {
		t.Fatalf("two nodes:\n got %q\nwant %q", two, want)
	}
	three := agentsNotAvailableFor(t, rollingAgents(4, 4),
		agentPodOn("kubeneuron-agent-c", "node-c", false, 2),
		agentPodOn("kubeneuron-agent-a", "node-a", false, 2),
		agentPodOn("kubeneuron-agent-b", "node-b", false, 2))
	if want := "the agents on nodes node-a, node-b and node-c keep restarting. To see why: kubectl -n kube-neuron logs kubeneuron-agent-a --previous"; three != want {
		t.Fatalf("three nodes:\n got %q\nwant %q", three, want)
	}
	five := agentsNotAvailableFor(t, rollingAgents(6, 1),
		agentPodOn("kubeneuron-agent-e", "node-e", false, 1),
		agentPodOn("kubeneuron-agent-d", "node-d", false, 1),
		agentPodOn("kubeneuron-agent-c", "node-c", false, 1),
		agentPodOn("kubeneuron-agent-b", "node-b", false, 1),
		agentPodOn("kubeneuron-agent-a", "node-a", false, 1),
		agentPodOn("kubeneuron-agent-f", "node-f", true, 0))
	const want = "the agents on nodes node-a, node-b, node-c and 2 more keep restarting, so the agent update has stopped: " +
		"1 of 6 agents run the new version, and the rest still run the previous one. To see why: kubectl -n kube-neuron logs kubeneuron-agent-a --previous"
	if five != want {
		t.Fatalf("five nodes:\n got %q\nwant %q", five, want)
	}
}

// An agent that is not ready without a restart is still starting, pulling its
// image or waiting to be scheduled: not "keeps restarting", and describe, not
// logs. A Pod not yet bound names the node its DaemonSet made it for.
func TestAgentsNotAvailablePendingAgentIsNotReady(t *testing.T) {
	pending := agentPodOn("kubeneuron-agent-b", "", false, 0)
	pending.Status.Phase = corev1.PodPending
	pending.Status.ContainerStatuses = nil
	pending.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
		NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{
			{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{"node-b"}},
		}}},
	}}}
	got := agentsNotAvailableFor(t, rollingAgents(2, 2), agentPodOn("kubeneuron-agent-a", "node-a", true, 0), pending)
	const want = "the agent on node node-b is not ready. To see why: kubectl -n kube-neuron describe pod kubeneuron-agent-b"
	if got != want {
		t.Fatalf("message:\n got %q\nwant %q", got, want)
	}
}

// A restarting agent outranks one that is only not ready.
func TestAgentsNotAvailableRestartingBeforeNotReady(t *testing.T) {
	got := agentsNotAvailableFor(t, rollingAgents(3, 3),
		agentPodOn("kubeneuron-agent-a", "node-a", false, 0),
		agentPodOn("kubeneuron-agent-b", "node-b", false, 3))
	const want = "the agent on node node-b keeps restarting. To see why: kubectl -n kube-neuron logs kubeneuron-agent-b --previous"
	if got != want {
		t.Fatalf("message:\n got %q\nwant %q", got, want)
	}
}

// An update with no agent in trouble is in progress.
func TestAgentsNotAvailableUpdateInProgress(t *testing.T) {
	got := agentsNotAvailableFor(t, rollingAgents(3, 1),
		agentPodOn("kubeneuron-agent-a", "node-a", true, 0),
		agentPodOn("kubeneuron-agent-b", "node-b", true, 0))
	if want := "the agent update is in progress: 1 of 3 agents run the new version"; got != want {
		t.Fatalf("message:\n got %q\nwant %q", got, want)
	}
}

// Without a Pod or a count that says more, the plain message stays.
func TestAgentsNotAvailablePlainWithoutAnExplanation(t *testing.T) {
	terminating := agentPodOn("kubeneuron-agent-b", "node-b", false, 2)
	terminating.DeletionTimestamp = ptr.To(metav1.Now())
	terminating.Finalizers = []string{"test"}
	got := agentsNotAvailableFor(t, rollingAgents(2, 2), agentPodOn("kubeneuron-agent-a", "node-a", true, 0), terminating)
	if want := "agent daemonset kubeneuron-agent is not fully available at its current generation"; got != want {
		t.Fatalf("message:\n got %q\nwant %q", got, want)
	}
}

func TestAgentsNotAvailableStarting(t *testing.T) {
	pending := agentPodOn("pod-b", "b", false, 0)
	pending.Status.Phase = corev1.PodPending
	pending.CreationTimestamp = metav1.NewTime(time.Now().Add(-2 * time.Minute))
	pending.Status.ContainerStatuses = nil
	blocked := pending.DeepCopy()
	blocked.CreationTimestamp = metav1.NewTime(time.Now().Add(-9 * time.Minute))
	blocked.Status.ContainerStatuses = []corev1.ContainerStatus{{State: corev1.ContainerState{
		Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"},
	}}}
	blocked.Status.Conditions = append(blocked.Status.Conditions, corev1.PodCondition{
		Type: corev1.PodReadyToStartContainers, Status: corev1.ConditionFalse, LastTransitionTime: blocked.CreationTimestamp,
	})
	expired := pending.DeepCopy()
	expired.CreationTimestamp = metav1.NewTime(time.Now().Add(-11 * time.Minute))
	running := agentPodOn("pod-a", "a", false, 0)
	running.CreationTimestamp = pending.CreationTimestamp
	running.Status.ContainerStatuses[0].State.Running = &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(time.Now().Add(-10 * time.Second))}
	for _, tc := range []struct {
		name    string
		updated int32
		pods    []*corev1.Pod
		want    string
	}{
		{"waiting for volumes or sandbox", 2, []*corev1.Pod{blocked}, "the agent on node b is not ready. To see why: kubectl -n kube-neuron describe pod pod-b"},
		{"expired", 2, []*corev1.Pod{expired}, "the agent on node b is not ready. To see why: kubectl -n kube-neuron describe pod pod-b"},
		{"joining node", 2, []*corev1.Pod{pending}, "the agent on node b is starting. To see progress: kubectl -n kube-neuron get pods -l kubeneuron.io/agent=true -o wide"},
		{"first readiness probe", 1, []*corev1.Pod{running}, "the agent on node a is starting. To see progress: kubectl -n kube-neuron get pods -l kubeneuron.io/agent=true -o wide"},
		{"both", 1, []*corev1.Pod{pending, running}, "the agents on nodes a and b are starting. To see progress: kubectl -n kube-neuron get pods -l kubeneuron.io/agent=true -o wide"},
		{"other agent not ready", 1, []*corev1.Pod{pending, agentPodOn("pod-c", "c", false, 0)}, "the agent on node c is not ready. To see why: kubectl -n kube-neuron describe pod pod-c"},
		{"restart", 2, []*corev1.Pod{running, agentPodOn("pod-c", "c", false, 1)}, "the agent on node c keeps restarting. To see why: kubectl -n kube-neuron logs pod-c --previous"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := agentsNotAvailableFor(t, rollingAgents(2, tc.updated), tc.pods...); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAgentPodStarting(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	pod := agentPodOn("pod-a", "a", false, 0)
	pod.Status.Phase = corev1.PodPending
	pod.CreationTimestamp = metav1.NewTime(now.Add(-time.Minute))
	pod.Status.ContainerStatuses[0].State.Waiting = &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}
	sandbox := func(status corev1.ConditionStatus, since time.Time) func(*corev1.Pod) {
		return func(p *corev1.Pod) {
			p.CreationTimestamp = metav1.NewTime(now.Add(-9 * time.Minute))
			p.Status.Conditions = append(p.Status.Conditions, corev1.PodCondition{
				Type: corev1.PodReadyToStartContainers, Status: status, LastTransitionTime: metav1.NewTime(since),
			})
		}
	}
	for _, tc := range []struct {
		name   string
		change func(*corev1.Pod)
		want   bool
	}{
		{"sandbox just below limit", sandbox(corev1.ConditionFalse, now.Add(-2*time.Minute+time.Second)), true},
		{"sandbox at limit", sandbox(corev1.ConditionFalse, now.Add(-2*time.Minute)), false},
		{"sandbox without transition time", sandbox(corev1.ConditionFalse, time.Time{}), false},
		{"new sandbox without transition time", func(p *corev1.Pod) {
			p.Status.Conditions = append(p.Status.Conditions, corev1.PodCondition{Type: corev1.PodReadyToStartContainers, Status: corev1.ConditionFalse})
		}, true},
		{"sandbox ready", sandbox(corev1.ConditionTrue, now.Add(-8*time.Minute)), true},
		{"ready unknown", func(p *corev1.Pod) { p.Status.Conditions[0].Status = corev1.ConditionUnknown }, false},
		{"init exited before restart", func(p *corev1.Pod) {
			p.Status.InitContainerStatuses = []corev1.ContainerStatus{{State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{ExitCode: 1},
			}}}
		}, false},
		{"init image error", func(p *corev1.Pod) {
			p.Status.InitContainerStatuses = []corev1.ContainerStatus{{State: corev1.ContainerState{
				Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"},
			}}}
		}, false},
		{"pulling image", func(*corev1.Pod) {}, true},
		{"initializing", func(p *corev1.Pod) { p.Status.ContainerStatuses[0].State.Waiting.Reason = "PodInitializing" }, true},
		{"too old", func(p *corev1.Pod) { p.CreationTimestamp = metav1.NewTime(now.Add(-10 * time.Minute)) }, false},
		{"future", func(p *corev1.Pod) { p.CreationTimestamp = metav1.NewTime(now.Add(time.Second)) }, false},
		{"unschedulable", func(p *corev1.Pod) {
			p.Status.Conditions = append(p.Status.Conditions, corev1.PodCondition{Type: corev1.PodScheduled, Status: corev1.ConditionFalse})
		}, false},
		{"unknown", func(p *corev1.Pod) { p.Status.Phase = corev1.PodUnknown }, false},
		{"image error", func(p *corev1.Pod) { p.Status.ContainerStatuses[0].State.Waiting.Reason = "ImagePullBackOff" }, false},
		{"init error", func(p *corev1.Pod) { p.Status.InitContainerStatuses = []corev1.ContainerStatus{{RestartCount: 1}} }, false},
		{"terminated", func(p *corev1.Pod) {
			p.Status.ContainerStatuses[0].LastTerminationState.Terminated = &corev1.ContainerStateTerminated{}
		}, false},
		{"running too long", func(p *corev1.Pod) {
			p.Status.ContainerStatuses[0].State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(now.Add(-time.Minute))}}
		}, false},
		{"lost readiness", func(p *corev1.Pod) {
			p.Status.ContainerStatuses[0].State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(now.Add(-time.Second))}}
			p.Status.Conditions[0].LastTransitionTime = metav1.NewTime(now)
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := pod.DeepCopy()
			tc.change(p)
			if got := agentPodStarting(p, now); got != tc.want {
				t.Errorf("starting = %t, want %t", got, tc.want)
			}
		})
	}
}
