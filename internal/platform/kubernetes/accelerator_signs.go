// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// acceleratorSignLabels are the node labels that show a node has a GPU or a
// TPU, whatever their value. They are here so that a GPU node whose driver
// and device plugin do not run yet, and which therefore advertises no device
// resource, is not taken for a node without GPUs.
var acceleratorSignLabels = []string{
	// NVIDIA's GPU Operator sets it on a node with an NVIDIA GPU before it
	// installs the driver there.
	"nvidia.com/gpu.present",
	// GKE: GPU and TPU nodes.
	"cloud.google.com/gke-accelerator",
	"cloud.google.com/gke-tpu-accelerator",
	// EKS Auto Mode, and Karpenter on AWS: instance types with GPUs, and
	// with Inferentia or Trainium devices.
	"eks.amazonaws.com/instance-gpu-count",
	"karpenter.k8s.aws/instance-gpu-count",
	"karpenter.k8s.aws/instance-accelerator-count",
	// The label the Cluster Autoscaler reads for the GPUs of an AWS node
	// group.
	"k8s.amazonaws.com/accelerator",
	// AKS: GPU node pools, and GPU nodes of node auto-provisioning.
	"kubernetes.azure.com/accelerator",
	"karpenter.azure.com/sku-gpu-manufacturer",
	"karpenter.azure.com/sku-gpu-name",
}

// nfdPCILabel is how Node Feature Discovery names a PCI device it found:
// feature.node.kubernetes.io/pci-<fields>.present, the fields joined by "_"
// as configured (by default the class and the vendor, as in pci-0302_10de).
const (
	nfdPCILabelPrefix = "feature.node.kubernetes.io/pci-"
	nfdPCILabelSuffix = ".present"
)

// acceleratorPCIVendors are the PCI vendor IDs of NVIDIA and AMD GPUs.
var acceleratorPCIVendors = map[string]struct{}{"10de": {}, "1002": {}}

// NodeAcceleratorSigns implements platform.AcceleratorSignObserver: the
// accelerator resources the node lists in status.capacity or
// status.allocatable, at any count, zero included, and its labels from
// acceleratorSignLabels or of Node Feature Discovery for an NVIDIA or AMD
// PCI device, sorted. It reads the node from the watch-maintained cache once
// synced, and live otherwise.
func (p *Platform) NodeAcceleratorSigns(ctx context.Context, node string) ([]string, bool, error) {
	n, err := p.cachedNode(ctx, node)
	if apierrors.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return acceleratorSigns(n), true, nil
}

func acceleratorSigns(n *corev1.Node) []string {
	set := map[string]struct{}{}
	for _, list := range []corev1.ResourceList{n.Status.Capacity, n.Status.Allocatable} {
		for name := range list {
			// isAcceleratorResource is the permissive matcher, which errs
			// toward an accelerator; a TPU is not GPU-shaped, so it is
			// taken from the inventory's table.
			if _, inventoried := inventoryResources[name]; inventoried || isAcceleratorResource(name) {
				set[string(name)] = struct{}{}
			}
		}
	}
	for _, key := range acceleratorSignLabels {
		if _, ok := n.Labels[key]; ok {
			set[key] = struct{}{}
		}
	}
	for key := range n.Labels {
		if nfdAcceleratorLabel(key) {
			set[key] = struct{}{}
		}
	}
	out := make([]string, 0, len(set))
	for sign := range set {
		out = append(out, sign)
	}
	sort.Strings(out)
	return out
}

// nfdAcceleratorLabel reports whether a label is one Node Feature Discovery
// sets for an NVIDIA or AMD PCI device.
func nfdAcceleratorLabel(key string) bool {
	fields, ok := strings.CutPrefix(key, nfdPCILabelPrefix)
	if !ok {
		return false
	}
	fields, ok = strings.CutSuffix(fields, nfdPCILabelSuffix)
	if !ok {
		return false
	}
	for _, field := range strings.Split(fields, "_") {
		if _, vendor := acceleratorPCIVendors[field]; vendor {
			return true
		}
	}
	return false
}
