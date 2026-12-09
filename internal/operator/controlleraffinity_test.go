// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"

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
	// NVIDIA's node-feature-discovery, the one GKE puts on its GPU nodes, as
	// it did in our runs where the other was absent, the GPU count of EKS
	// Auto Mode, and the GPU maker that the GPU nodes of AKS node
	// auto-provisioning had in our run; then, from vendor documentation, the
	// label OKE puts on its GPU nodes and the one of the Neuron device plugin.
	want := []corev1.NodeSelectorRequirement{
		{Key: "nvidia.com/gpu.present", Operator: corev1.NodeSelectorOpNotIn, Values: []string{"true"}},
		{Key: "cloud.google.com/gke-accelerator", Operator: corev1.NodeSelectorOpDoesNotExist},
		{Key: "eks.amazonaws.com/instance-gpu-count", Operator: corev1.NodeSelectorOpDoesNotExist},
		{Key: "karpenter.azure.com/sku-gpu-manufacturer", Operator: corev1.NodeSelectorOpDoesNotExist},
		{Key: "nvidia.com/gpu", Operator: corev1.NodeSelectorOpNotIn, Values: []string{"true"}},
		{Key: "neuron.amazonaws.com/present", Operator: corev1.NodeSelectorOpNotIn, Values: []string{"true"}},
	}
	if got := required.NodeSelectorTerms[0].MatchExpressions; !reflect.DeepEqual(got, want) {
		t.Fatalf("expressions = %+v, want %+v", got, want)
	}
	// No preferred term either: AKS node auto-provisioning makes no node for
	// a Pod that prefers nodes without its GPU label.
	if preferred := affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution; preferred != nil {
		t.Fatalf("preferred terms = %+v, want none", preferred)
	}
}

// The expressions of the one term hold together: a node with any one of the
// GPU labels is excluded, and a node with none of them is not.
func TestControllerAffinityExcludesANodeWithAnyGPULabel(t *testing.T) {
	term := controllerAffinity(&kubeneuronv1alpha1.KubeNeuron{}).NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0]
	// The scheduler matches a term's expressions as this label selector.
	operators := map[corev1.NodeSelectorOperator]selection.Operator{
		corev1.NodeSelectorOpIn:           selection.In,
		corev1.NodeSelectorOpNotIn:        selection.NotIn,
		corev1.NodeSelectorOpExists:       selection.Exists,
		corev1.NodeSelectorOpDoesNotExist: selection.DoesNotExist,
	}
	selector := labels.NewSelector()
	for _, e := range term.MatchExpressions {
		r, err := labels.NewRequirement(e.Key, operators[e.Operator], e.Values)
		if err != nil {
			t.Fatal(err)
		}
		selector = selector.Add(*r)
	}
	for _, tc := range []struct {
		node     labels.Set
		excluded bool
	}{
		{labels.Set{}, false},
		{labels.Set{"nvidia.com/gpu.present": "false"}, false},
		// A node provisioner that makes a node for this term gives the node
		// a value of its own for the NotIn, as AKS node auto-provisioning did.
		{labels.Set{"nvidia.com/gpu.present": "8418458133146279445"}, false},
		{labels.Set{"nvidia.com/gpu.present": "true"}, true},
		{labels.Set{"cloud.google.com/gke-accelerator": "nvidia-tesla-t4"}, true},
		{labels.Set{"eks.amazonaws.com/instance-gpu-count": "1"}, true},
		// A GPU node of AKS node auto-provisioning, and one without a GPU,
		// as they were labelled in our run.
		{labels.Set{"karpenter.azure.com/sku-gpu-count": "1", "karpenter.azure.com/sku-gpu-manufacturer": "nvidia", "karpenter.azure.com/sku-gpu-name": "T4"}, true},
		{labels.Set{"karpenter.azure.com/sku-gpu-count": "0"}, false},
		// Not excluded by the term: a taint keeps the Pods off such a node.
		{labels.Set{"kubernetes.azure.com/accelerator": "nvidia"}, false},
		// A GPU node of OKE and a node where the Neuron device plugin runs, as
		// their vendors document them.
		{labels.Set{"nvidia.com/gpu": "true"}, true},
		{labels.Set{"neuron.amazonaws.com/present": "true"}, true},
		{labels.Set{"nvidia.com/gpu": "false", "neuron.amazonaws.com/present": "false"}, false},
		// A Neuron node before the plugin labels it, and one of Karpenter or
		// EKS Auto Mode, whose accelerator counts are not in the term: a taint
		// keeps the Pods off.
		{labels.Set{"node.kubernetes.io/instance-type": "trn1.2xlarge"}, false},
		{labels.Set{"karpenter.k8s.aws/instance-accelerator-count": "1"}, false},
		{labels.Set{"eks.amazonaws.com/instance-accelerator-count": "1", "eks.amazonaws.com/instance-accelerator-name": "trainium"}, false},
	} {
		if got := !selector.Matches(tc.node); got != tc.excluded {
			t.Errorf("node %v: excluded = %v, want %v", tc.node, got, tc.excluded)
		}
	}
}

// No term needs its label: a node with none of the labels, as every node of
// a cluster without GPUs, or of a cloud that sets none of them, is matched by
// each expression on its own, so the Pods stay schedulable there.
func TestControllerAffinityNeedsNoLabel(t *testing.T) {
	term := controllerAffinity(&kubeneuronv1alpha1.KubeNeuron{}).NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0]
	for _, e := range term.MatchExpressions {
		if e.Operator != corev1.NodeSelectorOpNotIn && e.Operator != corev1.NodeSelectorOpDoesNotExist {
			t.Errorf("%s: operator %s needs the label on the node", e.Key, e.Operator)
		}
	}
	if len(term.MatchFields) != 0 {
		t.Errorf("match fields = %+v, want none", term.MatchFields)
	}
}

// allowGPUNodes removes the whole affinity, every label with it.
func TestControllerMayOptIntoGPUNodes(t *testing.T) {
	installation := &kubeneuronv1alpha1.KubeNeuron{}
	installation.Spec.Controller.AllowGPUNodes = true
	if affinity := controllerAffinity(installation); affinity != nil {
		t.Fatalf("affinity = %+v, want none when the operator opts in", affinity)
	}
}
