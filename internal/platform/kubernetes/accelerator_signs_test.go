// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// cpuNode is a node without an accelerator: core resources, an extended
// resource that is not a device, and labels a CPU node carries, Node Feature
// Discovery's included.
func cpuNode(name string) *corev1.Node {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{
		"kubernetes.io/hostname":                            name,
		"node.kubernetes.io/instance-type":                  "m6i.xlarge",
		"feature.node.kubernetes.io/pci-0300_1a03.present":  "true",
		"feature.node.kubernetes.io/pci-0200_8086.present":  "true",
		"feature.node.kubernetes.io/cpu-cpuid.AVX512F":      "true",
		"feature.node.kubernetes.io/pci-10de.sriov.capable": "true",
		"feature.node.kubernetes.io/pci-1002":               "true",
		"nvidia.com/gpu.deploy.operands":                    "false",
	}}}
	node.Status.Capacity = corev1.ResourceList{
		"cpu": resource.MustParse("4"), "memory": resource.MustParse("16Gi"), "pods": resource.MustParse("110"),
		"hugepages-2Mi": resource.MustParse("0"), "example.com/licence": resource.MustParse("3"),
	}
	node.Status.Allocatable = node.Status.Capacity.DeepCopy()
	return node
}

func TestNodeAcceleratorSigns(t *testing.T) {
	withCapacity := func(name corev1.ResourceName, count string) *corev1.Node {
		node := cpuNode("n")
		node.Status.Capacity[name] = resource.MustParse(count)
		return node
	}
	withAllocatable := func(name corev1.ResourceName, count string) *corev1.Node {
		node := cpuNode("n")
		node.Status.Allocatable[name] = resource.MustParse(count)
		return node
	}
	withLabel := func(key, value string) *corev1.Node {
		node := cpuNode("n")
		node.Labels[key] = value
		return node
	}
	cases := []struct {
		name string
		node *corev1.Node
		want []string
	}{
		{"cpu node", cpuNode("n"), []string{}},
		{"gpu at zero", withCapacity("nvidia.com/gpu", "0"), []string{"nvidia.com/gpu"}},
		{"mig partition, allocatable only", withAllocatable("nvidia.com/mig-1g.5gb", "7"), []string{"nvidia.com/mig-1g.5gb"}},
		{"amd gpu", withCapacity("amd.com/gpu", "8"), []string{"amd.com/gpu"}},
		{"tpu", withCapacity("google.com/tpu", "4"), []string{"google.com/tpu"}},
		{"neuron core", withCapacity("aws.amazon.com/neuroncore", "2"), []string{"aws.amazon.com/neuroncore"}},
		{"gpu of a domain not inventoried", withCapacity("example.com/gpu", "1"), []string{"example.com/gpu"}},
		{"nfd nvidia, vendor only", withLabel("feature.node.kubernetes.io/pci-10de.present", "true"), []string{"feature.node.kubernetes.io/pci-10de.present"}},
		{"nfd nvidia, class and vendor", withLabel("feature.node.kubernetes.io/pci-0302_10de.present", "true"), []string{"feature.node.kubernetes.io/pci-0302_10de.present"}},
		{"nfd amd", withLabel("feature.node.kubernetes.io/pci-1200_1002.present", "true"), []string{"feature.node.kubernetes.io/pci-1200_1002.present"}},
	}
	for _, key := range acceleratorSignLabels {
		cases = append(cases, struct {
			name string
			node *corev1.Node
			want []string
		}{"label " + key, withLabel(key, "false"), []string{key}})
	}
	both := withCapacity("nvidia.com/gpu", "8")
	both.Labels["nvidia.com/gpu.present"] = "true"
	cases = append(cases, struct {
		name string
		node *corev1.Node
		want []string
	}{"resource and label", both, []string{"nvidia.com/gpu", "nvidia.com/gpu.present"}})

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &Platform{client: fake.NewSimpleClientset(tc.node)}
			got, found, err := p.NodeAcceleratorSigns(context.Background(), "n")
			if err != nil || !found {
				t.Fatalf("NodeAcceleratorSigns = %v, found %v, err %v", got, found, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("signs = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestNodeAcceleratorSignsOfAMissingOrUnreadableNode(t *testing.T) {
	p := &Platform{client: fake.NewSimpleClientset(cpuNode("n"))}
	if signs, found, err := p.NodeAcceleratorSigns(context.Background(), "ghost"); err != nil || found || signs != nil {
		t.Fatalf("missing node = %v, found %v, err %v; want (nil, false, nil)", signs, found, err)
	}
	p.client.(*fake.Clientset).PrependReactor("get", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver unavailable")
	})
	if _, found, err := p.NodeAcceleratorSigns(context.Background(), "n"); err == nil || found {
		t.Fatalf("read failure = found %v, err %v; want an error", found, err)
	}
}

// Each label key is one a node can carry: a misspelt key would match no node
// and miss the GPU nodes it is there for.
func TestAcceleratorSignLabelsAreLabelKeys(t *testing.T) {
	seen := map[string]bool{}
	for _, key := range acceleratorSignLabels {
		if problems := validation.IsQualifiedName(key); len(problems) > 0 {
			t.Errorf("%q is not a label key: %v", key, problems)
		}
		if seen[key] {
			t.Errorf("%q is listed twice", key)
		}
		seen[key] = true
	}
}

// The API reference names every label that keeps a node from being one with
// no GPUs detected.
func TestAcceleratorSignLabelsAreDocumented(t *testing.T) {
	raw, err := os.ReadFile("../../../docs/reference-api.md")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(raw)
	for _, key := range append(acceleratorSignLabels, nfdPCILabelPrefix+"…"+nfdPCILabelSuffix) {
		if !strings.Contains(doc, "`"+key+"`") {
			t.Errorf("docs/reference-api.md does not name %s", key)
		}
	}
}
