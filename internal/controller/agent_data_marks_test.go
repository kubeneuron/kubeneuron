// SPDX-License-Identifier: Apache-2.0
package controller

import (
	"errors"
	"io"
	"log/slog"
	"maps"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	apitypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
)

func markNode(name string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{"example.com/keep": "x"}}}
}

func markPod(name, node, dsName, dsUID string) *corev1.Pod {
	pod := refusalPod(name, node, dsName, dsUID, corev1.ContainerStatus{})
	pod.UID = apitypes.UID("pod-" + name)
	return pod
}

// nodePatches are the nodes the client patched, in order.
func nodePatches(client *fake.Clientset) []string {
	var out []string
	for _, a := range client.Actions() {
		if p, ok := a.(k8stesting.PatchAction); ok && a.GetResource().Resource == "nodes" {
			out = append(out, p.GetName())
		}
	}
	return out
}

// marks are the agent data annotations on each node that has one.
func marks(t *testing.T, client *fake.Clientset) map[string]map[string]string {
	t.Helper()
	nodes, err := client.CoreV1().Nodes().List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]string{}
	for _, n := range nodes.Items {
		for k, v := range n.Annotations {
			if k == "example.com/keep" {
				if v != "x" {
					t.Fatalf("node %s: example.com/keep = %q, changed by the mark", n.Name, v)
				}
				continue
			}
			if out[n.Name] == nil {
				out[n.Name] = map[string]string{}
			}
			out[n.Name][k] = v
		}
	}
	return out
}

func markController() *Controller {
	return &Controller{log: slog.New(slog.NewTextHandler(io.Discard, nil)), logOnce: newLogOnce(64)}
}

// The node of each agent Pod of the installation gets the mark with the
// installation's UID in its key and a fixed value, journal variants and Pods
// going away included. Pods not scheduled yet, Pods no listed DaemonSet of
// the installation controls, and Pods of another installation mark nothing.
func TestAgentDataMarksTheNodesOfTheInstallationsAgentPods(t *testing.T) {
	leaving := markPod("leaving", "n3", "fleet-agent", "uid-ds")
	leaving.DeletionTimestamp, leaving.Finalizers = ptr.To(metav1.Now()), []string{"example.com/hold"}
	orphan := markPod("orphan", "n5", "fleet-agent", "uid-ds")
	orphan.OwnerReferences = nil
	client := fake.NewClientset(
		refusalDaemonSet("fleet-agent", "uid-ds", "uid-a"),
		refusalDaemonSet("fleet-agent-detect-journal-var", "uid-journal", "uid-a"),
		refusalDaemonSet("fleet-agent-detect", "uid-other", "uid-b"),
		markNode("n1"), markNode("n2"), markNode("n3"), markNode("n4"), markNode("n5"), markNode("n6"),
		markPod("a1", "n1", "fleet-agent", "uid-ds"),
		markPod("j2", "n2", "fleet-agent-detect-journal-var", "uid-journal"),
		leaving, orphan,
		markPod("pending", "", "fleet-agent", "uid-ds"),
		markPod("o4", "n4", "fleet-agent-detect", "uid-other"),
	)
	c := markController()
	c.ConfigureAgentDataMarks(client, "kube-neuron", "uid-a", agentDaemonSets)
	c.markAgentDataNodes(t.Context())
	key := kubeneuronv1alpha1.AgentDataAnnotationPrefix + "uid-a"
	mark := map[string]string{key: kubeneuronv1alpha1.AgentDataAnnotationValue}
	want := map[string]map[string]string{"n1": mark, "n2": mark, "n3": mark}
	got := marks(t, client)
	if !maps.EqualFunc(got, want, maps.Equal) {
		t.Fatalf("marks = %v, want %v", got, want)
	}
	if got := nodePatches(client); slices.Contains(got, "") {
		t.Fatalf("patches = %q, want none for the Pod not scheduled yet", got)
	}
	if key != "kubeneuron.io/agent-data-uid-a" || mark[key] != "true" {
		t.Fatalf("mark %s=%s; install.sh and the uninstall page read kubeneuron.io/agent-data-<UID>=true", key, mark[key])
	}
}

// A node is patched once per agent Pod: a later pass patches only the node
// of a new Pod, and a Pod that left is forgotten, so a new Pod on its node
// (a node recreated under the same name) marks it again.
func TestAgentDataMarksPatchOncePerPod(t *testing.T) {
	client := fake.NewClientset(
		refusalDaemonSet("fleet-agent", "uid-ds", "uid-a"),
		markNode("n1"), markNode("n2"),
		markPod("a1", "n1", "fleet-agent", "uid-ds"),
	)
	c := markController()
	c.ConfigureAgentDataMarks(client, "kube-neuron", "uid-a", agentDaemonSets)
	c.markAgentDataNodes(t.Context())
	c.markAgentDataNodes(t.Context())
	if got := nodePatches(client); !slices.Equal(got, []string{"n1"}) {
		t.Fatalf("patches after two passes = %v, want [n1]", got)
	}
	if _, err := client.CoreV1().Pods("kube-neuron").Create(t.Context(), markPod("a2", "n2", "fleet-agent", "uid-ds"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	c.markAgentDataNodes(t.Context())
	if got := nodePatches(client); !slices.Equal(got, []string{"n1", "n2"}) {
		t.Fatalf("patches after a new Pod = %v, want [n1 n2]", got)
	}
	if err := client.CoreV1().Pods("kube-neuron").Delete(t.Context(), "a1", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	c.markAgentDataNodes(t.Context())
	if _, err := client.CoreV1().Pods("kube-neuron").Create(t.Context(), markPod("a3", "n1", "fleet-agent", "uid-ds"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	c.markAgentDataNodes(t.Context())
	if got := nodePatches(client); !slices.Equal(got, []string{"n1", "n2", "n1"}) {
		t.Fatalf("patches after a replaced Pod = %v, want [n1 n2 n1]", got)
	}
	if len(c.agentData.marked) != 2 {
		t.Fatalf("remembered Pods = %v, want the two there are", c.agentData.marked)
	}
}

// A failed patch is tried again on the next pass; a failed read patches
// nothing and forgets nothing.
func TestAgentDataMarksRetryAFailedPatch(t *testing.T) {
	client := fake.NewClientset(
		refusalDaemonSet("fleet-agent", "uid-ds", "uid-a"),
		markNode("n1"), markNode("n2"),
		markPod("a1", "n1", "fleet-agent", "uid-ds"),
		markPod("a2", "n2", "fleet-agent", "uid-ds"),
	)
	failPatch, failList := true, false
	client.PrependReactor("patch", "nodes", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if failPatch && a.(k8stesting.PatchAction).GetName() == "n2" {
			return true, nil, errors.New("forbidden")
		}
		return false, nil, nil
	})
	client.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		if failList {
			return true, nil, errors.New("timeout")
		}
		return false, nil, nil
	})
	c := markController()
	c.ConfigureAgentDataMarks(client, "kube-neuron", "uid-a", agentDaemonSets)
	c.markAgentDataNodes(t.Context())
	if got := marks(t, client); len(got) != 1 || got["n1"] == nil {
		t.Fatalf("marks after a failed patch = %v, want n1 only", got)
	}
	failPatch, failList = false, true
	c.markAgentDataNodes(t.Context())
	if got := nodePatches(client); len(got) != 2 {
		t.Fatalf("patches after a failed read = %v, want none more", got)
	}
	failList = false
	c.markAgentDataNodes(t.Context())
	if got := nodePatches(client); !slices.Equal(got[2:], []string{"n2"}) {
		t.Fatalf("patches after the read came back = %v, want n2 again only", got)
	}
	if got := marks(t, client); len(got) != 2 {
		t.Fatalf("marks = %v, want n1 and n2", got)
	}
}

// Two agent Pods on one node patch it once, and both count as marked.
func TestAgentDataMarksPatchANodeOncePerPass(t *testing.T) {
	client := fake.NewClientset(
		refusalDaemonSet("fleet-agent", "uid-ds", "uid-a"),
		refusalDaemonSet("fleet-agent-detect-journal-var", "uid-journal", "uid-a"),
		markNode("n1"),
		markPod("a1", "n1", "fleet-agent", "uid-ds"),
		markPod("j1", "n1", "fleet-agent-detect-journal-var", "uid-journal"),
	)
	c := markController()
	c.ConfigureAgentDataMarks(client, "kube-neuron", "uid-a", agentDaemonSets)
	c.markAgentDataNodes(t.Context())
	c.markAgentDataNodes(t.Context())
	if got := nodePatches(client); !slices.Equal(got, []string{"n1"}) {
		t.Fatalf("patches after two passes = %v, want [n1]", got)
	}
}

// A controller without the installation's identity marks no node.
func TestAgentDataMarksNeedConfiguring(t *testing.T) {
	c := markController()
	c.markAgentDataNodes(t.Context())
}
