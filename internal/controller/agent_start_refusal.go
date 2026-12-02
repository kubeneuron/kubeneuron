// SPDX-License-Identifier: Apache-2.0
package controller

import (
	"context"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/kubeneuron/kubeneuron/internal/detect"
	"github.com/kubeneuron/kubeneuron/internal/inventory"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// startRefusalReading is a reading of agentStartRefusals and its time.
type startRefusalReading struct {
	at      time.Time
	refused map[string]string
}

// ConfigureAgentStartRefusals binds readiness to the exit codes of the
// installation's agent Pods: those of the DaemonSets named daemonSets, the
// journal variants among them, that the installation with uid owns. Call
// before serving requests.
func (c *Controller) ConfigureAgentStartRefusals(kube kubernetes.Interface, namespace, uid string, daemonSets []string) {
	c.agentStartRefusals = func(ctx context.Context) (map[string]string, error) {
		now := time.Now()
		refused, started := map[string]string{}, map[string]bool{}
		for _, name := range daemonSets {
			ds, err := kube.AppsV1().DaemonSets(namespace).Get(ctx, name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				// A listed name the installation does not run now.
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
			pods, err := kube.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
			if err != nil {
				return nil, err
			}
			for i := range pods.Items {
				pod := &pods.Items[i]
				if pod.DeletionTimestamp != nil || pod.Spec.NodeName == "" || !metav1.IsControlledBy(pod, ds) {
					continue
				}
				for _, container := range pod.Status.ContainerStatuses {
					switch {
					case container.Name != "agent":
					case container.Ready:
						started[pod.Spec.NodeName] = true
					default:
						if reason := agentContainerRefusal(container, now); reason != "" {
							refused[pod.Spec.NodeName] = reason
						}
					}
				}
			}
		}
		for node := range started {
			delete(refused, node)
		}
		return refused, nil
	}
}

// refusalWindow is how long a restarted agent container that is not ready
// yet may still be about to refuse again: an agent refuses within seconds of
// its start (its nvidia-smi query has a 10 s deadline), before it can be
// ready. One that has run longer has passed those checks, and is not ready
// for another cause, such as a controller it cannot reach.
const refusalWindow = time.Minute

// agentContainerRefusal is why an agent container refused to start, from the
// exit code of its current termination or of its last one: "SMIMissing",
// "DriverUnavailable", or "". The last one counts while the kubelet waits to
// restart the container, and while the restarted container, not ready yet,
// has run for less than refusalWindow at now. A ready container says
// nothing.
func agentContainerRefusal(container corev1.ContainerStatus, now time.Time) string {
	if container.Ready {
		return ""
	}
	state := container.State.Terminated
	waiting, running := container.State.Waiting, container.State.Running
	if waiting != nil && waiting.Reason == "CrashLoopBackOff" ||
		running != nil && container.RestartCount > 0 && now.Sub(running.StartedAt.Time) < refusalWindow {
		state = container.LastTerminationState.Terminated
	}
	return startupDiagnostic(state)
}

// agentStartRefusedNodes is, by node, why its agent does not start, from the
// exit code of its agent Pod: "SMIMissing" or "DriverUnavailable". The Pods
// are read at most once per inventory interval, for readiness and the
// inventory summary alike, and by one request at a time: those that come
// while they are read wait for that reading. So readiness for a fleet reads
// them once. A failed read names no node and is not repeated within the
// interval either, so that an API outage does not cost a read for every
// node; a read that its request gave up is left to the next request.
func (c *Controller) agentStartRefusedNodes(ctx context.Context) map[string]string {
	if c.agentStartRefusals == nil {
		return nil
	}
	c.startRefusalsMu.Lock()
	defer c.startRefusalsMu.Unlock()
	now := time.Now()
	if last := c.startRefusals; last != nil && !last.at.After(now) && now.Sub(last.at) < inventory.Interval {
		return last.refused
	}
	refused, err := c.agentStartRefusals(ctx)
	if err != nil {
		if ctx.Err() != nil {
			// The request went away: the next one reads.
			return nil
		}
		if c.log != nil {
			c.log.Debug("agent Pods unavailable", "err", err)
		}
		refused = nil
	}
	c.startRefusals = &startRefusalReading{at: now, refused: refused}
	return refused
}

// incidentRefusalRead bounds a reading of the agent Pods made for the texts
// of an incident, as the read of its evidence is bounded. A reading that
// another request makes is waited for, as readiness waits for it.
const incidentRefusalRead = 2 * time.Second

// nodeAgentRefusal is why the agent on node does not start, from the exit
// code of its Pod: SMIMissing or DriverUnavailable. It is "" where the agent
// Pods cannot be read within incidentRefusalRead, or the agent does not
// refuse to start: the incident then says what it said before.
func (c *Controller) nodeAgentRefusal(ctx context.Context, node string) string {
	if node == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, incidentRefusalRead)
	defer cancel()
	return c.agentStartRefusedNodes(ctx)[node]
}

// agentDownRefusal is nodeAgentRefusal for the node of an agent-down
// incident, and "" for an incident of any other class.
func (c *Controller) agentDownRefusal(ctx context.Context, inc *types.Incident) string {
	if inc.Class != types.ClassAgentDown {
		return ""
	}
	return c.nodeAgentRefusal(ctx, inc.Target.Node)
}

// observeOnlyReason is why no step runs for an incident of an observe-only
// class, as detect.ObserveOnly says it, and ok false for any other class. An
// agent-down incident whose agent does not start says why instead, and
// params record the refusal for the incident's detail.
func (c *Controller) observeOnlyReason(ctx context.Context, inc *types.Incident) (reason string, params map[string]string, ok bool) {
	reason, ok = detect.ObserveOnly(inc.Class)
	if !ok {
		return "", nil, false
	}
	refusal := c.agentDownRefusal(ctx, inc)
	if why, _, refused := detect.AgentDoesNotStart(refusal); refused {
		return why, map[string]string{detect.AgentStartRefusalParam: refusal}, true
	}
	return reason, nil, true
}

// startRefusalDiagnostic is the inventory diagnostic of nodes whose agents do
// not start, and on how many nodes. SMIMissing goes first: it comes from
// spec.agent.hostTooling, which every node shares, while a driver may still
// be installing. "" where no agent refuses to start.
func startRefusalDiagnostic(refused map[string]string) (string, int) {
	counts := map[string]int{}
	for _, reason := range refused {
		counts[reason]++
	}
	for _, reason := range []string{"SMIMissing", "DriverUnavailable"} {
		if counts[reason] > 0 {
			return reason, counts[reason]
		}
	}
	return "", 0
}
