// SPDX-License-Identifier: Apache-2.0
package operator

import (
	"reflect"
	"strings"
	"testing"
	"time"

	api "github.com/kubeneuron/kubeneuron/api/v1alpha1"
	"github.com/kubeneuron/kubeneuron/internal/inventory"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestInventorySummaryPreservesReportAndScopesWriter(t *testing.T) {
	ctx := t.Context()
	scheme := newOperatorScheme(t)
	root := testKubeNeuron()
	root.UID = "installation-a"
	r := &KubeNeuronReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).Build(), Scheme: scheme}
	if err := r.ensureInventorySummary(ctx, root); err != nil {
		t.Fatal(err)
	}
	key := client.ObjectKey{Name: root.Name + "-inventory-summary", Namespace: root.Spec.Namespace}
	var cm corev1.ConfigMap
	if err := r.Get(ctx, key, &cm); err != nil || !metav1.IsControlledBy(&cm, root) || len(cm.Data) != 0 {
		t.Fatalf("empty owned summary: err=%v owner=%v data=%v", err, cm.OwnerReferences, cm.Data)
	}
	cm.Data = map[string]string{"schemaVersion": "1"}
	if err := r.Update(ctx, &cm); err != nil {
		t.Fatal(err)
	}
	if err := r.ensureInventorySummary(ctx, root); err != nil {
		t.Fatal(err)
	}
	if err := r.Get(ctx, key, &cm); err != nil || cm.Data["schemaVersion"] != "1" {
		t.Fatalf("reconcile lost controller report: %v %v", err, cm.Data)
	}
	var role rbacv1.Role
	want := []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps"}, ResourceNames: []string{key.Name}, Verbs: []string{"get", "update", "patch"}}}
	if err := r.Get(ctx, key, &role); err != nil || !reflect.DeepEqual(role.Rules, want) {
		t.Fatalf("unexpected summary writer permissions: %v %+v", err, role.Rules)
	}
	var binding rbacv1.RoleBinding
	if err := r.Get(ctx, key, &binding); err != nil {
		t.Fatal(err)
	}
	if binding.RoleRef.Kind != "Role" || binding.RoleRef.Name != key.Name || !reflect.DeepEqual(binding.Subjects, []rbacv1.Subject{{Kind: "ServiceAccount", Namespace: key.Namespace, Name: root.Name + "-controller"}}) {
		t.Fatalf("unexpected summary role binding: %+v %+v", binding.RoleRef, binding.Subjects)
	}
}

func TestInventoryConditionsRejectStaleMalformedAndMissingEvidence(t *testing.T) {
	root := testKubeNeuron()
	root.UID = "installation-a"
	// With host tooling declared, GPUVisibility follows the summary alone.
	root.Spec.Agent.HostTooling = &api.HostToolingSpec{}
	scheme := newOperatorScheme(t)
	r := &KubeNeuronReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).Build(), Scheme: scheme}
	ctx := t.Context()
	if err := r.ensureInventorySummary(ctx, root); err != nil {
		t.Fatal(err)
	}
	key := client.ObjectKey{Namespace: root.Spec.Namespace, Name: root.Name + inventory.Suffix}
	check := func(data map[string]string, reason string) {
		t.Helper()
		var cm corev1.ConfigMap
		if err := r.Get(ctx, key, &cm); err != nil {
			t.Fatal(err)
		}
		cm.Data = data
		if err := r.Update(ctx, &cm); err != nil {
			t.Fatal(err)
		}
		r.setInventoryConditions(ctx, root, true)
		for _, kind := range []string{"GPUVisibility", "ResetAvailable"} {
			c := meta.FindStatusCondition(root.Status.Conditions, kind)
			if c == nil || c.Status != metav1.ConditionUnknown || c.Reason != reason {
				t.Fatalf("%s: %+v, want Unknown/%s", kind, c, reason)
			}
		}
	}
	check(inventory.Summary{ObservedAt: time.Now(), UndeclaredEKSPool: "train"}.Data(), "NoFreshAgentReport")
	if c := meta.FindStatusCondition(root.Status.Conditions, "EKSFixedSizeUndeclared"); c == nil || c.Status != metav1.ConditionTrue || c.Reason != "FixedSizeDeclarationMissing" {
		t.Fatalf("missing EKS pool warning: %+v", c)
	}
	check(inventory.Summary{ObservedAt: time.Now()}.Data(), "NoFreshAgentReport")
	if meta.FindStatusCondition(root.Status.Conditions, "EKSFixedSizeUndeclared") != nil {
		t.Fatal("resolved declaration warning persisted")
	}
	check(nil, "AwaitingController")
	check(map[string]string{inventory.FirstAlertAcceptedAt: time.Now().UTC().Format(time.RFC3339Nano)}, "AwaitingController")
	check(map[string]string{"schemaVersion": "99"}, "InvalidSummary")
	check(inventory.Summary{ObservedAt: time.Now().Add(-4 * inventory.Interval)}.Data(), "StaleSummary")
	check(inventory.Summary{ObservedAt: time.Now(), AdvertisedNodes: 1}.Data(), "AwaitingGPUAgents")
	check(inventory.Summary{ObservedAt: time.Now(), Diagnostic: "SMIMissing"}.Data(), "SMIMissing")
	now := time.Now()
	runtime := inventory.Summary{ObservedAt: now, LastReportAt: now, ReportingNodes: 1, AdvertisedNodes: 1, NVIDIANodes: 1, Diagnostic: "RuntimeDidNotExposeGPUs"}
	var cm corev1.ConfigMap
	if err := r.Get(ctx, key, &cm); err != nil {
		t.Fatal(err)
	}
	cm.Data = runtime.Data()
	if err := r.Update(ctx, &cm); err != nil {
		t.Fatal(err)
	}
	r.setInventoryConditions(ctx, root, true)
	if c := meta.FindStatusCondition(root.Status.Conditions, "GPUVisibility"); c == nil || c.Status != metav1.ConditionFalse ||
		c.Reason != "RuntimeDidNotExposeGPUs" || !strings.HasPrefix(c.Message, inventory.DiagnosticText(runtime)) {
		t.Fatalf("GPUVisibility = %+v", c)
	}
	// Agents that cannot run with the RuntimeClass are named while others
	// report GPUs.
	partial := inventory.Summary{ObservedAt: now, LastReportAt: now, ReportingNodes: 1, AdvertisedNodes: 3, GPUs: 1,
		Diagnostic: "AgentRuntimeClassNotStarting", DiagnosticNodes: 2}
	if err := r.Get(ctx, key, &cm); err != nil {
		t.Fatal(err)
	}
	cm.Data = partial.Data()
	if err := r.Update(ctx, &cm); err != nil {
		t.Fatal(err)
	}
	r.setInventoryConditions(ctx, root, true)
	if c := meta.FindStatusCondition(root.Status.Conditions, "GPUVisibility"); c == nil || c.Status != metav1.ConditionFalse ||
		c.Reason != "AgentRuntimeClassNotStarting" || !strings.HasPrefix(c.Message, "Agent Pods with spec.agent.runtimeClassName cannot start on 2 nodes.") {
		t.Fatalf("GPUVisibility = %+v", c)
	}
	r.setInventoryConditions(ctx, root, false)
	if meta.FindStatusCondition(root.Status.Conditions, "ResetAvailable") != nil || meta.FindStatusCondition(root.Status.Conditions, "GPUVisibility") == nil {
		t.Fatal("disabling node actions should remove only ResetAvailable")
	}
}

// Nodes with GPUs outside the agent selector change GPUVisibility only by
// the count of nodes in its diagnostic. Where all of them are outside, it
// says what it said before: the agents report no GPU, or none reports.
func TestGPUVisibilityWithNodesOutsideTheAgentSelector(t *testing.T) {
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
	for _, tc := range []struct {
		name    string
		summary inventory.Summary
		status  metav1.ConditionStatus
		reason  string
		message string
	}{
		{"one of two outside", inventory.Summary{ObservedAt: now, LastReportAt: now, ReportingNodes: 1, AdvertisedNodes: 2, NVIDIANodes: 1, UnselectedNodes: 1, Diagnostic: "RuntimeDidNotExposeGPUs"},
			metav1.ConditionFalse, "RuntimeDidNotExposeGPUs", "Kubernetes advertises NVIDIA GPUs on 1 node, but the agents see none."},
		{"all outside, agents on nodes without GPUs", inventory.Summary{ObservedAt: now, LastReportAt: now, ReportingNodes: 1, AdvertisedNodes: 2, UnselectedNodes: 2},
			metav1.ConditionFalse, "NoGPUsReported", "Agents report zero GPUs."},
		{"all outside, no agent", inventory.Summary{ObservedAt: now, AdvertisedNodes: 2, UnselectedNodes: 2},
			metav1.ConditionUnknown, "AwaitingGPUAgents", "Kubernetes advertises accelerator resources, but no agent has a fresh report."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cm corev1.ConfigMap
			if err := r.Get(ctx, key, &cm); err != nil {
				t.Fatal(err)
			}
			cm.Data = tc.summary.Data()
			if err := r.Update(ctx, &cm); err != nil {
				t.Fatal(err)
			}
			r.setInventoryConditions(ctx, root, true)
			if c := meta.FindStatusCondition(root.Status.Conditions, "GPUVisibility"); c == nil || c.Status != tc.status || c.Reason != tc.reason || !strings.HasPrefix(c.Message, tc.message) {
				t.Fatalf("GPUVisibility = %+v", c)
			}
		})
	}
}

// GPUVisibility ends the last sentence of the diagnostic before it points to
// the quickstart, also where that sentence ends with a link, and does not
// double the full stop of a sentence that has one.
func TestGPUVisibilityEndsTheDiagnosticBeforeTheQuickstart(t *testing.T) {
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
	for _, tc := range []struct{ reason, end string }{
		{"OperatorPermissionRequired", "follow docs/install.md#allow-node-level-actions-on-a-cloud-cluster. See docs/quickstart.md#check-gpu-visibility."},
		{"InstallationOptInRequired", "set them together: see docs/install.md#allow-node-level-actions-on-a-cloud-cluster. See docs/quickstart.md#check-gpu-visibility."},
		{"SMIMissing", "in the configured host tools. See docs/quickstart.md#check-gpu-visibility."},
	} {
		var cm corev1.ConfigMap
		if err := r.Get(ctx, key, &cm); err != nil {
			t.Fatal(err)
		}
		cm.Data = inventory.Summary{ObservedAt: time.Now(), Diagnostic: tc.reason}.Data()
		if err := r.Update(ctx, &cm); err != nil {
			t.Fatal(err)
		}
		r.setInventoryConditions(ctx, root, false)
		c := meta.FindStatusCondition(root.Status.Conditions, "GPUVisibility")
		if c == nil || c.Reason != tc.reason || !strings.HasSuffix(c.Message, tc.end) || strings.Contains(c.Message, "..") {
			t.Errorf("%s: %+v", tc.reason, c)
		}
	}
}

// With node-level actions the agent reads NVIDIA GPUs only through declared
// host tooling, so a spec without it is named from its first reconcile with a
// fresh summary in which a node advertises an accelerator: while agents from
// before the change still report GPUs, before any agent reports, and once the
// agents report none.
func TestGPUVisibilityNamesNodeLevelActionsWithoutHostTooling(t *testing.T) {
	root := testKubeNeuron()
	root.UID = "installation-a"
	scheme := newOperatorScheme(t)
	r := &KubeNeuronReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).Build(), Scheme: scheme}
	ctx := t.Context()
	if err := r.ensureInventorySummary(ctx, root); err != nil {
		t.Fatal(err)
	}
	key := client.ObjectKey{Namespace: root.Spec.Namespace, Name: root.Name + inventory.Suffix}
	visibility := func(data map[string]string, nodeActions bool) *metav1.Condition {
		t.Helper()
		var cm corev1.ConfigMap
		if err := r.Get(ctx, key, &cm); err != nil {
			t.Fatal(err)
		}
		cm.Data = data
		if err := r.Update(ctx, &cm); err != nil {
			t.Fatal(err)
		}
		r.setInventoryConditions(ctx, root, nodeActions)
		return meta.FindStatusCondition(root.Status.Conditions, "GPUVisibility")
	}
	now := time.Now()
	reported := inventory.Summary{ObservedAt: now, LastReportAt: now, ReportingNodes: 1, AdvertisedNodes: 1, NVIDIANodes: 1, GPUs: 1}
	for _, tc := range []struct {
		name  string
		s     inventory.Summary
		reset string
	}{
		{"while agents from before the change report GPUs", reported, "ResetNotAttested"},
		{"before any agent reports", inventory.Summary{ObservedAt: now, AdvertisedNodes: 1}, "AwaitingGPUAgents"},
		{"once the agents report none", inventory.Summary{ObservedAt: now, LastReportAt: now, ReportingNodes: 1, AdvertisedNodes: 1, Diagnostic: "HostToolingNotConfigured"}, "ResetNotAttested"},
	} {
		c := visibility(tc.s.Data(), true)
		if c == nil || c.Status != metav1.ConditionFalse || c.Reason != "HostToolingNotConfigured" ||
			c.Message != inventory.DiagnosticMessage("HostToolingNotConfigured")+" See docs/quickstart.md#check-gpu-visibility." {
			t.Fatalf("%s: GPUVisibility = %+v, want False/HostToolingNotConfigured", tc.name, c)
		}
		// Only GPUVisibility is said from the spec.
		if c := meta.FindStatusCondition(root.Status.Conditions, "ResetAvailable"); c == nil || c.Reason != tc.reset {
			t.Fatalf("%s: ResetAvailable = %+v, want %s", tc.name, c, tc.reset)
		}
	}
	// GPUVisibility is set once per reconcile: where the summary alone says
	// something else, its transition time stays all the same.
	for _, s := range []inventory.Summary{
		reported,
		{ObservedAt: now, AdvertisedNodes: 1, Diagnostic: "HostToolingNotConfigured"},
		{ObservedAt: now, AdvertisedNodes: 1},
		{ObservedAt: now, LastReportAt: now, ReportingNodes: 1, AdvertisedNodes: 1, Diagnostic: "HostToolingNotConfigured"},
	} {
		earlier := metav1.NewTime(now.Add(-time.Hour))
		visibility(s.Data(), true).LastTransitionTime = earlier
		if c := visibility(s.Data(), true); !c.LastTransitionTime.Equal(&earlier) {
			t.Errorf("%+v: GPUVisibility moved its transition time from %v to %v", s, earlier, c.LastTransitionTime)
		}
	}
	// Without a fresh summary the controller's state is said, and where no
	// node advertises an accelerator, the summary's.
	for _, tc := range []struct {
		name   string
		data   map[string]string
		reason string
	}{
		{"before the controller reports", nil, "AwaitingController"},
		{"stale summary", inventory.Summary{ObservedAt: now.Add(-4 * inventory.Interval), AdvertisedNodes: 1}.Data(), "StaleSummary"},
		{"no node advertises an accelerator, no agent reports", inventory.Summary{ObservedAt: now}.Data(), "NoFreshAgentReport"},
		{"no node advertises an accelerator", inventory.Summary{ObservedAt: now, LastReportAt: now, ReportingNodes: 1}.Data(), "NoGPUResource"},
	} {
		if c := visibility(tc.data, true); c == nil || c.Reason != tc.reason {
			t.Fatalf("%s: GPUVisibility = %+v, want %s", tc.name, c, tc.reason)
		}
	}
	// Node-level actions off, or not allowed by the operator: the agent asks
	// the container runtime for the GPUs.
	if c := visibility(reported.Data(), false); c == nil || c.Reason != "InventoryReported" {
		t.Fatalf("without node-level actions GPUVisibility = %+v, want InventoryReported", c)
	}
	root.Spec.Agent.HostTooling = &api.HostToolingSpec{}
	if c := visibility(reported.Data(), true); c == nil || c.Reason != "InventoryReported" {
		t.Fatalf("with host tooling GPUVisibility = %+v, want InventoryReported", c)
	}
}

// The Warning goes out when GPUVisibility turns to HostToolingNotConfigured,
// not on every reconcile while it stays, and the status is not written again
// while nothing changes.
func TestNodeLevelActionsWithoutHostToolingWarnWhenSet(t *testing.T) {
	ctx := t.Context()
	scheme := newOperatorScheme(t)
	root := testKubeNeuron()
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(root).WithObjects(root).Build()
	events := record.NewFakeRecorder(16)
	r := &KubeNeuronReconciler{Client: c, Scheme: scheme, Recorder: events}
	if err := r.ensureInventorySummary(ctx, root); err != nil {
		t.Fatal(err)
	}
	var cm corev1.ConfigMap
	if err := c.Get(ctx, client.ObjectKey{Namespace: root.Spec.Namespace, Name: root.Name + inventory.Suffix}, &cm); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	cm.Data = inventory.Summary{ObservedAt: now, LastReportAt: now, ReportingNodes: 1, AdvertisedNodes: 1, GPUs: 1}.Data()
	if err := c.Update(ctx, &cm); err != nil {
		t.Fatal(err)
	}
	reconcile := func(hostTooling *api.HostToolingSpec) []string {
		t.Helper()
		var installation api.KubeNeuron
		if err := c.Get(ctx, client.ObjectKeyFromObject(root), &installation); err != nil {
			t.Fatal(err)
		}
		installation.Spec.Agent.HostTooling = hostTooling
		if err := r.updateStatus(ctx, &installation, &Snapshot{Digest: "d"}, nil, true, ""); err != nil {
			t.Fatal(err)
		}
		var warnings []string
		for len(events.Events) > 0 {
			if event := <-events.Events; strings.Contains(event, "HostToolingNotConfigured") {
				warnings = append(warnings, event)
			}
		}
		return warnings
	}
	want := []string{"Warning HostToolingNotConfigured " + inventory.DiagnosticMessage("HostToolingNotConfigured") + " See docs/quickstart.md#check-gpu-visibility."}
	if got := reconcile(nil); !reflect.DeepEqual(got, want) {
		t.Fatalf("first reconcile: events %q, want %q", got, want)
	}
	// An hour ago, so that a new transition time would differ when stored.
	var written api.KubeNeuron
	if err := c.Get(ctx, client.ObjectKeyFromObject(root), &written); err != nil {
		t.Fatal(err)
	}
	visibility := meta.FindStatusCondition(written.Status.Conditions, "GPUVisibility")
	if visibility == nil {
		t.Fatal("first reconcile set no GPUVisibility")
	}
	visibility.LastTransitionTime = metav1.NewTime(now.Add(-time.Hour))
	if err := c.Status().Update(ctx, &written); err != nil {
		t.Fatal(err)
	}
	if got := reconcile(nil); len(got) != 0 {
		t.Fatalf("second reconcile: events %q, want none", got)
	}
	var again api.KubeNeuron
	if err := c.Get(ctx, client.ObjectKeyFromObject(root), &again); err != nil {
		t.Fatal(err)
	}
	if again.ResourceVersion != written.ResourceVersion {
		t.Fatalf("second reconcile wrote the status again: %+v", again.Status.Conditions)
	}
	if got := reconcile(&api.HostToolingSpec{}); len(got) != 0 {
		t.Fatalf("with host tooling: events %q, want none", got)
	}
	if got := reconcile(nil); !reflect.DeepEqual(got, want) {
		t.Fatalf("host tooling removed: events %q, want %q", got, want)
	}
}

func TestAutoscalerStatusAccess(t *testing.T) {
	ctx := t.Context()
	root := testKubeNeuron()
	root.UID = "installation-a"
	root.Spec.Cloud = &api.CloudSpec{Provider: "aws"}
	scheme := newOperatorScheme(t)
	r := &KubeNeuronReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).Build(), Scheme: scheme}
	if err := r.ensureAutoscalerStatusAccess(ctx, root); err != nil {
		t.Fatal(err)
	}
	key := client.ObjectKey{Namespace: "kube-system", Name: root.Name + "-autoscaler-status"}
	var role rbacv1.Role
	want := []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps"}, ResourceNames: []string{"cluster-autoscaler-status"}, Verbs: []string{"get"}}}
	if err := r.Get(ctx, key, &role); err != nil || !reflect.DeepEqual(role.Rules, want) {
		t.Fatalf("role %v: %+v", err, role.Rules)
	}
	var binding rbacv1.RoleBinding
	subjects := []rbacv1.Subject{{Kind: "ServiceAccount", Name: root.Name + "-controller", Namespace: root.Spec.Namespace}}
	if err := r.Get(ctx, key, &binding); err != nil || binding.RoleRef.Name != role.Name || !reflect.DeepEqual(binding.Subjects, subjects) {
		t.Fatalf("binding %v: %+v", err, binding)
	}
	// Off AWS the grant is emptied, not deleted: the operator may not delete
	// Roles in kube-system, and the Role goes with the installation.
	root.Spec.Cloud = nil
	if err := r.ensureAutoscalerStatusAccess(ctx, root); err != nil {
		t.Fatal(err)
	}
	if err := r.Get(ctx, key, &role); err != nil || len(role.Rules) != 0 || !metav1.IsControlledBy(&role, root) {
		t.Fatalf("role off AWS %v: %+v", err, role)
	}
	if err := r.Get(ctx, key, &binding); err != nil || !metav1.IsControlledBy(&binding, root) {
		t.Fatalf("binding off AWS %v: %+v", err, binding)
	}

	// An installation that was never on AWS gets nothing in kube-system.
	other := testKubeNeuron()
	other.Name, other.UID = "other", "installation-b"
	if err := r.ensureAutoscalerStatusAccess(ctx, other); err != nil {
		t.Fatal(err)
	}
	if err := r.Get(ctx, client.ObjectKey{Namespace: "kube-system", Name: "other-autoscaler-status"}, &rbacv1.Role{}); !apierrors.IsNotFound(err) {
		t.Fatalf("role of an installation never on AWS: %v", err)
	}
}

// The controller reads the published runtime ConfigMap, that one only.
func TestRuntimeConfigReaderCanGetOnlyTheRuntimeConfigMap(t *testing.T) {
	ctx := t.Context()
	scheme := newOperatorScheme(t)
	root := testKubeNeuron()
	root.UID = "installation-a"
	r := &KubeNeuronReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).Build(), Scheme: scheme}
	if err := r.ensureRuntimeConfigAccess(ctx, root); err != nil {
		t.Fatal(err)
	}
	key := client.ObjectKey{Namespace: root.Spec.Namespace, Name: root.Name + "-runtime-reader"}
	var role rbacv1.Role
	want := []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps"}, ResourceNames: []string{root.Name + "-runtime"}, Verbs: []string{"get"}}}
	if err := r.Get(ctx, key, &role); err != nil || !reflect.DeepEqual(role.Rules, want) || !metav1.IsControlledBy(&role, root) {
		t.Fatalf("runtime configuration reader: %v %+v", err, role.Rules)
	}
	var binding rbacv1.RoleBinding
	if err := r.Get(ctx, key, &binding); err != nil {
		t.Fatal(err)
	}
	if binding.RoleRef.Name != key.Name || !reflect.DeepEqual(binding.Subjects, []rbacv1.Subject{{Kind: "ServiceAccount", Namespace: key.Namespace, Name: root.Name + "-controller"}}) {
		t.Fatalf("unexpected reader binding: %+v %+v", binding.RoleRef, binding.Subjects)
	}
}
