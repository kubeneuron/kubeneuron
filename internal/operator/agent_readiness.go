// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// agentNodesNamed is how many node names the Ready condition lists for agents
// in the same state; the rest are counted.
const agentNodesNamed = 3

// agentPod is an agent Pod that keeps its DaemonSet from being available, and
// the node it is for.
type agentPod struct {
	node, pod string
}

// agentsNotAvailable says why an agent DaemonSet is not fully available at its
// current generation: the nodes whose agent keeps restarting or is not ready,
// whether the rolling update has stopped behind them, and the command that
// shows why. A rolling update replaces at most one unavailable agent at a
// time, so an agent that keeps restarting holds the update on every other
// node. The container's own error text is not copied into status: the
// command reads it. When no agent Pod explains it, or the Pods cannot be
// listed, the plain message stays.
func (r *KubeNeuronReconciler) agentsNotAvailable(ctx context.Context, agents *appsv1.DaemonSet) string {
	plain := "agent daemonset " + agents.Name + " is not fully available at its current generation"
	desired, updated := agents.Status.DesiredNumberScheduled, agents.Status.UpdatedNumberScheduled
	if agents.Spec.Selector == nil || len(agents.Spec.Selector.MatchLabels) == 0 {
		return plain
	}
	pods, err := r.podsWithLabels(ctx, agents.Namespace, agents.Spec.Selector.MatchLabels)
	if err != nil {
		return plain
	}
	now := time.Now()
	var restarting, notReady, starting []agentPod
	for i := range pods {
		pod := &pods[i]
		if pod.DeletionTimestamp != nil || podConditionReady(pod) {
			continue
		}
		found := agentPod{node: agentPodNode(pod), pod: pod.Name}
		if podRestarted(pod) {
			restarting = append(restarting, found)
		} else if agentPodStarting(pod, now) {
			starting = append(starting, found)
		} else {
			notReady = append(notReady, found)
		}
	}
	byNode := func(list []agentPod) {
		sort.Slice(list, func(i, j int) bool {
			if list[i].node != list[j].node {
				return list[i].node < list[j].node
			}
			return list[i].pod < list[j].pod
		})
	}
	byNode(restarting)
	byNode(notReady)
	switch {
	case len(restarting) > 0:
		message := agentsOnNodes(restarting, "keeps restarting", "keep restarting")
		if updated < desired {
			message += fmt.Sprintf(", so the agent update has stopped: %d of %d agents run the new version, and the rest still run the previous one", updated, desired)
		}
		return message + ". To see why: kubectl -n " + agents.Namespace + " logs " + restarting[0].pod + " --previous"
	case len(notReady) > 0:
		return agentsOnNodes(notReady, "is not ready", "are not ready") +
			". To see why: kubectl -n " + agents.Namespace + " describe pod " + notReady[0].pod
	case len(starting) > 0:
		byNode(starting)
		return agentsOnNodes(starting, "is starting", "are starting") +
			". To see progress: kubectl -n " + agents.Namespace + " get pods -l " + labels.Set(agents.Spec.Selector.MatchLabels).String() + " -o wide"
	case updated < desired:
		return fmt.Sprintf("the agent update is in progress: %d of %d agents run the new version", updated, desired)
	}
	return plain
}

// agentPodStarting only changes the explanation of Ready=False. Allow time
// to pull the image, then six ten-second readiness probe periods on the
// first run. Do not mask a scheduling, image or container error.
func agentPodStarting(pod *corev1.Pod, now time.Time) bool {
	if age := now.Sub(pod.CreationTimestamp.Time); age < 0 || age >= 10*time.Minute {
		return false
	}
	pending := pod.Status.Phase == corev1.PodPending
	if !pending && pod.Status.Phase != corev1.PodRunning {
		return false
	}
	var unreadySince time.Time
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodScheduled && cond.Status != corev1.ConditionTrue {
			return false
		}
		// Volume setup can stall before the sandbox is ready. Point to
		// Pod events sooner than we would for a long image pull.
		if cond.Type == corev1.PodReadyToStartContainers && cond.Status == corev1.ConditionFalse {
			since := cond.LastTransitionTime.Time
			if since.IsZero() {
				since = pod.CreationTimestamp.Time
			}
			if now.Sub(since) >= 2*time.Minute {
				return false
			}
		}
		if cond.Type == corev1.PodReady {
			if cond.Status != corev1.ConditionFalse {
				return false
			}
			unreadySince = cond.LastTransitionTime.Time
		}
	}
	for _, c := range pod.Status.InitContainerStatuses {
		if c.RestartCount > 0 || c.LastTerminationState.Terminated != nil ||
			(c.State.Terminated != nil && c.State.Terminated.ExitCode != 0) || startupBlocked(c.State.Waiting) {
			return false
		}
	}
	starting := pending && len(pod.Status.ContainerStatuses) == 0
	for _, c := range pod.Status.ContainerStatuses {
		if c.RestartCount > 0 || c.LastTerminationState.Terminated != nil || c.State.Terminated != nil || startupBlocked(c.State.Waiting) {
			return false
		}
		if c.Ready {
			continue
		}
		if run := c.State.Running; run != nil {
			age := now.Sub(run.StartedAt.Time)
			if age < 0 || age >= time.Minute || unreadySince.After(run.StartedAt.Time) {
				return false
			}
		} else if c.State.Waiting == nil && !pending {
			return false
		}
		starting = true
	}
	return starting
}

func startupBlocked(wait *corev1.ContainerStateWaiting) bool {
	return wait != nil && wait.Reason != "ContainerCreating" && wait.Reason != "PodInitializing"
}

// agentsOnNodes names the nodes of the agents in one state: "the agent on node
// a <one>", "the agents on nodes a, b and c <many>", "the agents on nodes a,
// b, c and 2 more <many>".
func agentsOnNodes(list []agentPod, one, many string) string {
	if len(list) == 1 {
		return "the agent on node " + list[0].node + " " + one
	}
	names := make([]string, 0, agentNodesNamed)
	for i := 0; i < len(list) && i < agentNodesNamed; i++ {
		names = append(names, list[i].node)
	}
	var nodes string
	if more := len(list) - len(names); more > 0 {
		nodes = strings.Join(names, ", ") + fmt.Sprintf(" and %d more", more)
	} else {
		nodes = strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
	}
	return "the agents on nodes " + nodes + " " + many
}

// agentPodNode is the node an agent Pod runs on or, before it is bound, the
// node its DaemonSet made it for.
func agentPodNode(pod *corev1.Pod) string {
	if pod.Spec.NodeName != "" {
		return pod.Spec.NodeName
	}
	if affinity := pod.Spec.Affinity; affinity != nil && affinity.NodeAffinity != nil &&
		affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution != nil {
		for _, term := range affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms {
			for _, field := range term.MatchFields {
				if field.Key == "metadata.name" && len(field.Values) == 1 {
					return field.Values[0]
				}
			}
		}
	}
	return "<unknown>"
}

// podConditionReady reports the Pod's Ready condition.
func podConditionReady(pod *corev1.Pod) bool {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

// podRestarted reports a Pod with a container the kubelet has restarted: one
// that is not ready after a restart keeps failing to start.
func podRestarted(pod *corev1.Pod) bool {
	for _, container := range pod.Status.ContainerStatuses {
		if container.RestartCount > 0 {
			return true
		}
	}
	return false
}

// podsWithLabels lists the Pods in namespace with the labels, by name. A Pod
// that has failed or succeeded for good, such as one the kubelet evicted,
// stays in the API until it is garbage-collected, but its owner has already
// replaced it: it is left out.
func (r *KubeNeuronReconciler) podsWithLabels(ctx context.Context, namespace string, labels map[string]string) ([]corev1.Pod, error) {
	reader := client.Reader(r.Client)
	if r.APIReader != nil {
		reader = r.APIReader
	}
	var pods corev1.PodList
	if err := reader.List(ctx, &pods, client.InNamespace(namespace), client.MatchingLabels(labels)); err != nil {
		return nil, err
	}
	active := pods.Items[:0]
	for _, pod := range pods.Items {
		if pod.Status.Phase != corev1.PodFailed && pod.Status.Phase != corev1.PodSucceeded {
			active = append(active, pod)
		}
	}
	sort.Slice(active, func(i, j int) bool { return active[i].Name < active[j].Name })
	return active, nil
}
