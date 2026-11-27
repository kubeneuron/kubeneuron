// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
)

// A controller that can be scheduled onto a GPU node can be rebooted by its own
// playbook. That happened on hardware: the reboot succeeded, the boot_id guard
// stopped a second one, and the playbook was cut off mid-step leaving the node
// cordoned.
func TestControllerIsKeptOffGPUNodesByDefault(t *testing.T) {
	affinity := controllerAffinity(&kubeneuronv1alpha1.KubeNeuron{})
	if affinity == nil || affinity.NodeAffinity == nil {
		t.Fatal("want node affinity that excludes GPU nodes")
	}
	required := affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	if required == nil || len(required.NodeSelectorTerms) != 1 {
		t.Fatalf("affinity = %+v, want one required term", affinity.NodeAffinity)
	}
	// Required rather than preferred: a cluster where every node has a GPU
	// should make that choice explicitly instead of inheriting the failure.
	// One term, so a node is excluded by any of the labels: the one of
	// NVIDIA's node-feature-discovery, and those GKE and AKS put on their
	// GPU nodes, as they did in our runs where the other was absent.
	want := []corev1.NodeSelectorRequirement{
		{Key: "nvidia.com/gpu.present", Operator: corev1.NodeSelectorOpNotIn, Values: []string{"true"}},
		{Key: "cloud.google.com/gke-accelerator", Operator: corev1.NodeSelectorOpDoesNotExist},
		{Key: "kubernetes.azure.com/accelerator", Operator: corev1.NodeSelectorOpDoesNotExist},
	}
	if got := required.NodeSelectorTerms[0].MatchExpressions; !reflect.DeepEqual(got, want) {
		t.Fatalf("expressions = %+v, want %+v", got, want)
	}
}

func TestControllerMayOptIntoGPUNodes(t *testing.T) {
	installation := &kubeneuronv1alpha1.KubeNeuron{}
	installation.Spec.Controller.AllowGPUNodes = true
	if affinity := controllerAffinity(installation); affinity != nil {
		t.Fatalf("affinity = %+v, want none when the operator opts in", affinity)
	}
}
