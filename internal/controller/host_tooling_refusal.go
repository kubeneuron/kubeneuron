// SPDX-License-Identifier: Apache-2.0
package controller

import (
	"context"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/kubernetes"
)

// nodeAgentPodsReader reads the installation's agent Pods on one node,
// or on all nodes when node is empty.
type nodeAgentPodsReader func(ctx context.Context, node string) ([]corev1.Pod, error)

// hostToolingRefusalHold is how long an agent must have refused to start for
// missing host tooling before KubeNeuron hands an incident on its node to a
// person instead of waiting. A directory can exist before a driver container
// puts nvidia-smi into it, which takes minutes, and the agent finds it only
// when the kubelet starts it again, after a back-off of up to five minutes.
// A variable only so that tests can shorten it.
var hostToolingRefusalHold = 15 * time.Minute

// hostToolingRefusalMinRestarts is the number of restarts below which a
// refusal is never handed over, however long ago the Pod became not ready:
// one exit at boot is no pattern.
const hostToolingRefusalMinRestarts = 3

// hostToolingRead bounds the read of a node's agent Pods on the reconcile
// walk, as incidentRefusalRead bounds the incident texts' reading: a slow API
// server must not stall the walk. A read that does not finish in time gives
// no verdict. Tests shorten it.
var hostToolingRead = incidentRefusalRead

// ConfigureNodeAgentPods binds the reading of agent Pods to the named
// DaemonSets that the installation with uid owns. Call before serving requests.
func (c *Controller) ConfigureNodeAgentPods(kube kubernetes.Interface, namespace, uid string, daemonSets []string) {
	c.nodeAgentPods = func(ctx context.Context, node string) ([]corev1.Pod, error) {
		var out []corev1.Pod
		seen := map[string]bool{}
		lists := map[string]*corev1.PodList{}
		for _, name := range daemonSets {
			if seen[name] {
				continue
			}
			seen[name] = true
			ds, err := kube.AppsV1().DaemonSets(namespace).Get(ctx, name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			owner := metav1.GetControllerOf(ds)
			if owner == nil || string(owner.UID) != uid || ds.DeletionTimestamp != nil {
				continue
			}
			selector, err := metav1.LabelSelectorAsSelector(ds.Spec.Selector)
			if err != nil {
				return nil, err
			}
			key := selector.String()
			pods := lists[key]
			if pods == nil {
				opts := metav1.ListOptions{LabelSelector: key}
				if node != "" {
					opts.FieldSelector = fields.OneTermEqualSelector("spec.nodeName", node).String()
				}
				pods, err = kube.CoreV1().Pods(namespace).List(ctx, opts)
				if err != nil {
					return nil, err
				}
				lists[key] = pods
			}
			for i := range pods.Items {
				pod := pods.Items[i]
				if pod.Spec.NodeName == "" || node != "" && pod.Spec.NodeName != node {
					continue
				}
				if pod.DeletionTimestamp != nil || !metav1.IsControlledBy(&pod, ds) {
					continue
				}
				out = append(out, pod)
			}
		}
		return out, nil
	}
}

// hostToolingVerdict is what an agent that refuses to start for missing host
// tooling means for an incident on its node.
type hostToolingVerdict int

const (
	// hostToolingNone: no such refusal can be told; the incident goes on as
	// it would without this check.
	hostToolingNone hostToolingVerdict = iota
	// hostToolingWait: the agent refuses, not yet for hostToolingRefusalHold;
	// the incident waits.
	hostToolingWait
	// hostToolingHandOver: the agent has refused for hostToolingRefusalHold
	// or longer; the incident goes to a person.
	hostToolingHandOver
)

// hostToolingRefusal is an agent's refusal to start for missing host tooling:
// since when its Pod has not been ready, and how often the kubelet restarted
// the agent. Namespace and Pod name the agent's Pod, for a person to see it.
type hostToolingRefusal struct {
	Since          time.Time
	Restarts       int32
	Namespace, Pod string
}

// hostToolingRefusalOf judges one agent Pod at now. It refuses when its agent
// container is not ready and exited, or is about to exit, with the code for
// missing nvidia-smi (the rules of agentContainerRefusal). Since is when the
// Pod's Ready condition last turned False, or its start where that is later:
// the condition keeps its time across restarts of the container and changes of
// the controller's leader. Without a Ready condition, or with a time after now,
// nothing can be told.
func hostToolingRefusalOf(pod *corev1.Pod, now time.Time) (hostToolingRefusal, hostToolingVerdict) {
	var agent *corev1.ContainerStatus
	for i := range pod.Status.ContainerStatuses {
		if pod.Status.ContainerStatuses[i].Name == "agent" {
			agent = &pod.Status.ContainerStatuses[i]
		}
	}
	if agent == nil || agentContainerRefusal(*agent, now) != "SMIMissing" {
		return hostToolingRefusal{}, hostToolingNone
	}
	var since time.Time
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionFalse {
			since = condition.LastTransitionTime.Time
		}
	}
	if since.IsZero() {
		return hostToolingRefusal{}, hostToolingNone
	}
	if start := pod.Status.StartTime; start != nil && start.After(since) {
		since = start.Time
	}
	if since.After(now) {
		return hostToolingRefusal{}, hostToolingNone
	}
	refusal := hostToolingRefusal{Since: since, Restarts: agent.RestartCount, Namespace: pod.Namespace, Pod: pod.Name}
	if now.Sub(since) >= hostToolingRefusalHold && agent.RestartCount >= hostToolingRefusalMinRestarts {
		return refusal, hostToolingHandOver
	}
	return refusal, hostToolingWait
}

// hostToolingReads keeps the first reading of a pass, including a failure.
// Keep only the assessment of each node, not the Pods.
type hostToolingReads struct {
	once   sync.Once
	byNode map[string]agentAssessment
	err    error
}

type agentAssessment struct {
	refusal hostToolingRefusal
	verdict hostToolingVerdict
}

// read judges exactly one live agent Pod per node. Two while a DaemonSet
// changes tell nothing. A failed read gives no verdict for any node.
func (r *hostToolingReads) read(ctx context.Context, reader nodeAgentPodsReader, now time.Time) {
	pods, err := reader(ctx, "")
	if err != nil {
		r.err = err
		return
	}
	r.byNode = make(map[string]agentAssessment, len(pods))
	for i := range pods {
		node := pods[i].Spec.NodeName
		var a agentAssessment
		if _, seen := r.byNode[node]; !seen {
			a.refusal, a.verdict = hostToolingRefusalOf(&pods[i], now)
		}
		r.byNode[node] = a
	}
}

// nodeHostToolingRefusal always reads the node itself.
func (c *Controller) nodeHostToolingRefusal(ctx context.Context, node string, now time.Time) (hostToolingRefusal, hostToolingVerdict) {
	a, _ := c.checkHostTooling(ctx, node, now, nil)
	return a.refusal, a.verdict
}

// checkHostTooling reports whether the reading came from an earlier check.
func (c *Controller) checkHostTooling(ctx context.Context, node string, now time.Time, pass *passReads) (agentAssessment, bool) {
	if c.nodeAgentPods == nil || node == "" {
		return agentAssessment{}, false
	}
	ctx, cancel := context.WithTimeout(ctx, hostToolingRead)
	defer cancel()
	var a agentAssessment
	var err error
	reused := false
	if pass == nil {
		var pods []corev1.Pod
		pods, err = c.nodeAgentPods(ctx, node)
		if err == nil && len(pods) == 1 {
			a.refusal, a.verdict = hostToolingRefusalOf(&pods[0], now)
		}
	} else {
		r := &pass.tooling
		reused = true
		r.once.Do(func() {
			reused = false
			r.read(ctx, c.nodeAgentPods, now)
		})
		a, err = r.byNode[node], r.err
	}
	if err != nil && c.log != nil {
		c.log.Debug("agent Pods of the node unavailable", "node", node, "err", err)
	}
	return a, reused
}
