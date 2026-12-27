// SPDX-License-Identifier: Apache-2.0
package controller

import (
	"context"
	"encoding/json"
	"sync"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
)

// agentDataMarks marks the nodes where an agent Pod of the installation ran,
// so that the uninstall with --delete-data also finds a node whose agent Pod
// is gone. A node is patched once per agent Pod: marked holds the Pods whose
// node already carries the mark. It is lost on restart, and each node is then
// patched once more.
type agentDataMarks struct {
	// pods reads the installation's agent Pods that are on a node, by Pod
	// UID; mark sets the mark on a node.
	pods func(context.Context) (map[string]string, error)
	mark func(context.Context, string) error

	mu     sync.Mutex
	marked map[string]bool
}

// ConfigureAgentDataMarks binds the agent data mark to the Pods of the
// DaemonSets named daemonSets that the installation with uid owns. Without
// it the controller marks no node.
func (c *Controller) ConfigureAgentDataMarks(kube kubernetes.Interface, namespace, uid string, daemonSets []string) {
	key := kubeneuronv1alpha1.AgentDataAnnotationPrefix + uid
	c.agentData.pods = func(ctx context.Context) (map[string]string, error) {
		out := map[string]string{}
		for _, name := range daemonSets {
			ds, err := kube.AppsV1().DaemonSets(namespace).Get(ctx, name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			owner := metav1.GetControllerOf(ds)
			if owner == nil || string(owner.UID) != uid {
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
				// A Pod that is going away has run there too.
				if pod.Spec.NodeName == "" || !metav1.IsControlledBy(pod, ds) {
					continue
				}
				out[string(pod.UID)] = pod.Spec.NodeName
			}
		}
		return out, nil
	}
	c.agentData.mark = func(ctx context.Context, node string) error {
		patch, err := json.Marshal(map[string]any{
			"metadata": map[string]any{"annotations": map[string]any{key: kubeneuronv1alpha1.AgentDataAnnotationValue}},
		})
		if err != nil {
			return err
		}
		_, err = kube.CoreV1().Nodes().Patch(ctx, node, k8stypes.MergePatchType, patch, metav1.PatchOptions{})
		return err
	}
}

// markAgentDataNodes sets the agent data mark on the node of each agent Pod
// not marked yet. A failed read changes nothing; a failed patch is tried
// again a minute later at the earliest.
func (c *Controller) markAgentDataNodes(ctx context.Context) {
	m := &c.agentData
	if m.pods == nil {
		return
	}
	pods, err := m.pods(ctx)
	if err != nil {
		if c.logOnce.first("agent-data-pods/" + err.Error()) {
			c.log.Warn("could not read the agent Pods to mark their nodes", "err", err)
		}
		passMissed(ctx)
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	marked := make(map[string]bool, len(pods))
	// Whether this pass marked each node it patched.
	patched := map[string]bool{}
	for uid, node := range pods {
		if m.marked[uid] {
			marked[uid] = true
			continue
		}
		ok, tried := patched[node]
		if !tried {
			try, done := retryIn(ctx, retryKey{node, retryAgentDataMark})
			if !try {
				continue
			}
			err := m.mark(ctx, node)
			done(err)
			if err != nil && c.logOnce.first("agent-data-mark/"+node+"/"+err.Error()) {
				c.log.Warn("could not mark the node where the agent ran", "node", node, "err", err)
			}
			ok = err == nil
			patched[node] = ok
		}
		if ok {
			marked[uid] = true
		}
	}
	// Only the Pods there are now: their UIDs are not a bounded set.
	m.marked = marked
}
