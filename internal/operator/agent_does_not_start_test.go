// SPDX-License-Identifier: Apache-2.0
package operator

import (
	"strings"
	"testing"
	"time"

	api "github.com/kubeneuron/kubeneuron/api/v1alpha1"
	"github.com/kubeneuron/kubeneuron/internal/inventory"
	"k8s.io/apimachinery/pkg/api/meta"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// Agents that do not start on the nodes the summary counts make
// GPUVisibility False while the others report GPUs, with those nodes and
// the cause; without a count the summary reads as before.
func TestGPUVisibilityNamesAgentsThatDoNotStart(t *testing.T) {
	root := testKubeNeuron()
	root.UID = "installation-a"
	root.Spec.Agent.HostTooling = &api.HostToolingSpec{}
	scheme := newOperatorScheme(t)
	r := &KubeNeuronReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).Build(), Scheme: scheme}
	ctx := t.Context()
	if err := r.ensureInventorySummary(ctx, root); err != nil {
		t.Fatal(err)
	}
	key := client.ObjectKey{Namespace: root.Spec.Namespace, Name: root.Name + inventory.Suffix}
	now := time.Now()
	reporting := inventory.Summary{ObservedAt: now, LastReportAt: now, ReportingNodes: 2, AdvertisedNodes: 4, GPUs: 8}
	for _, tc := range []struct {
		name       string
		diagnostic string
		nodes      int
		reporting  bool
		status     metav1.ConditionStatus
		reason     string
		message    string
	}{
		{"part of the fleet", "SMIMissing", 2, true, metav1.ConditionFalse, "SMIMissing",
			"The managed agent does not start on 2 nodes: it could not find nvidia-smi in the host tooling set in spec.agent.hostTooling."},
		{"a driver that does not answer", "DriverUnavailable", 1, true, metav1.ConditionFalse, "DriverUnavailable",
			"The managed agent does not start on 1 node: it found nvidia-smi but could not read the NVIDIA GPUs with it."},
		{"the whole fleet", "SMIMissing", 4, false, metav1.ConditionUnknown, "SMIMissing", "The managed agent does not start on 4 nodes:"},
		{"no count", "SMIMissing", 0, true, metav1.ConditionTrue, "InventoryReported", "Agents on 2 nodes report 8 GPUs."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			summary := inventory.Summary{ObservedAt: now, AdvertisedNodes: 4}
			if tc.reporting {
				summary = reporting
			}
			summary.Diagnostic, summary.DiagnosticNodes = tc.diagnostic, tc.nodes
			var cm corev1.ConfigMap
			if err := r.Get(ctx, key, &cm); err != nil {
				t.Fatal(err)
			}
			cm.Data = summary.Data()
			if err := r.Update(ctx, &cm); err != nil {
				t.Fatal(err)
			}
			r.setInventoryConditions(ctx, root, true)
			c := meta.FindStatusCondition(root.Status.Conditions, "GPUVisibility")
			if c == nil || c.Status != tc.status || c.Reason != tc.reason || !strings.HasPrefix(c.Message, tc.message) ||
				!strings.HasSuffix(c.Message, ". See docs/quickstart.md#check-gpu-visibility.") || strings.Contains(c.Message, "..") {
				t.Fatalf("GPUVisibility = %+v", c)
			}
		})
	}
}
