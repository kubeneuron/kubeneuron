// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"reflect"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
)

// Each place a custom resource names a class refuses a class outside the
// rule, and the error names the object, the field and the class, quoted.
func TestCompileRefusesAClassOutsideTheRule(t *testing.T) {
	const bad = "ECC DBE"
	installation := testKubeNeuron()
	playbooks := []kubeneuronv1alpha1.GPUPlaybook{{
		ObjectMeta: metav1.ObjectMeta{Name: "observe"},
		Spec: kubeneuronv1alpha1.GPUPlaybookSpec{
			KubeNeuronRef: installation.Name,
			Target:        kubeneuronv1alpha1.PlaybookTargetGPU,
			Steps:         []kubeneuronv1alpha1.PlaybookStep{{Name: "observe", Action: kubeneuronv1alpha1.ActionObserve}},
		},
	}}
	policy := func(class string) []kubeneuronv1alpha1.GPURemediationPolicy {
		return []kubeneuronv1alpha1.GPURemediationPolicy{{
			ObjectMeta: metav1.ObjectMeta{Name: "dbe"},
			Spec: kubeneuronv1alpha1.GPURemediationPolicySpec{
				KubeNeuronRef: installation.Name,
				Match:         kubeneuronv1alpha1.SignalMatch{Class: class},
				PlaybookRef:   "observe",
			},
		}}
	}
	mapping := []kubeneuronv1alpha1.GPUSignalMapping{{
		ObjectMeta: metav1.ObjectMeta{Name: "xid79"},
		Spec: kubeneuronv1alpha1.GPUSignalMappingSpec{
			KubeNeuronRef: installation.Name, Source: "xid", XIDCodes: []int32{79}, Class: bad, Severity: "critical",
		},
	}}
	skipping := testKubeNeuron()
	skipping.Spec.Safety.CheckpointCoordination = &kubeneuronv1alpha1.CheckpointCoordinationSpec{
		Enabled: true, Namespaces: []string{"ml"}, SkipClasses: []string{"gpu-lost", bad},
	}

	for name, tc := range map[string]struct {
		compile func() error
		want    string
	}{
		"policy": {func() error {
			_, err := CompileSnapshot(installation, policy(bad), playbooks, nil, nil, nil)
			return err
		}, `policy "dbe": spec.match.class: class "ECC DBE"`},
		"signal mapping": {func() error {
			_, err := CompileSnapshot(installation, policy("ecc-dbe"), playbooks, mapping, nil, nil)
			return err
		}, `signal mapping "xid79": spec.class: class "ECC DBE"`},
		"checkpoint skip class": {func() error {
			_, err := CompileSnapshot(skipping, policy("ecc-dbe"), playbooks, nil, nil, nil)
			return err
		}, `spec.safety.checkpointCoordination.skipClasses: class "ECC DBE"`},
	} {
		t.Run(name, func(t *testing.T) {
			if err := tc.compile(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("CompileSnapshot() error = %v, want %q", err, tc.want)
			}
		})
	}
	if _, err := CompileSnapshot(installation, policy("My-Team.ECC_dbe"), playbooks, nil, nil, nil); err != nil {
		t.Fatalf("a class inside the rule must compile: %v", err)
	}
}

// A policy or signal mapping stored before the rule, with a class outside it,
// keeps the configuration the operator last published: the runtime ConfigMap
// stays, and so do the controller and the agents, at their image even when
// the installation names a new one, as an upgrade does; the installation says
// which object and field to change, every child says that the installation
// did not compile, and the next reconcile after the fix publishes again and
// rolls the new images.
func TestStoredClassOutsideTheRuleKeepsThePublishedConfiguration(t *testing.T) {
	ctx := context.Background()
	scheme := newOperatorScheme(t)
	installation := testKubeNeuron()
	installation.UID = types.UID("fleet-uid")
	playbook, policy := reconcileConfiguration(installation)
	mapping := &kubeneuronv1alpha1.GPUSignalMapping{
		ObjectMeta: metav1.ObjectMeta{Name: "xid79"},
		Spec: kubeneuronv1alpha1.GPUSignalMappingSpec{
			KubeNeuronRef: installation.Name, Source: "xid", XIDCodes: []int32{79}, Class: "ecc-dbe", Severity: "critical",
		},
	}
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: installation.Spec.Namespace}}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(
			&kubeneuronv1alpha1.KubeNeuron{},
			&kubeneuronv1alpha1.GPUPlaybook{},
			&kubeneuronv1alpha1.GPURemediationPolicy{},
			&kubeneuronv1alpha1.GPUSignalMapping{},
			&appsv1.Deployment{},
			&appsv1.DaemonSet{},
		).
		WithObjects(installation, namespace, playbook, policy, mapping).
		Build()
	reconciler := &KubeNeuronReconciler{Client: fakeClient, Scheme: scheme}
	request := ctrl.Request{NamespacedName: types.NamespacedName{Name: installation.Name}}
	if _, err := reconciler.Reconcile(ctx, request); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	runtimeKey := client.ObjectKey{Name: installation.Name + RuntimeConfigSuffix, Namespace: installation.Spec.Namespace}
	runtimeData := func() map[string]string {
		t.Helper()
		var cm corev1.ConfigMap
		if err := fakeClient.Get(ctx, runtimeKey, &cm); err != nil {
			t.Fatal(err)
		}
		return cm.Data
	}
	published := runtimeData()
	images := func() (controller, agent string) {
		t.Helper()
		var deployment appsv1.Deployment
		if err := fakeClient.Get(ctx, client.ObjectKey{Name: installation.Name + "-controller", Namespace: installation.Spec.Namespace}, &deployment); err != nil {
			t.Fatal(err)
		}
		var daemonSet appsv1.DaemonSet
		if err := fakeClient.Get(ctx, client.ObjectKey{Name: installation.Name + "-agent", Namespace: installation.Spec.Namespace}, &daemonSet); err != nil {
			t.Fatal(err)
		}
		return deployment.Spec.Template.Spec.Containers[0].Image, daemonSet.Spec.Template.Spec.Containers[0].Image
	}
	oldController, oldAgent := images()

	// The fake client applies no CRD schema: this is the object as an API
	// server that stored it before the pattern holds it.
	if err := fakeClient.Get(ctx, client.ObjectKeyFromObject(policy), policy); err != nil {
		t.Fatal(err)
	}
	policy.Spec.Match.Class = "Test Class"
	if err := fakeClient.Update(ctx, policy); err != nil {
		t.Fatal(err)
	}
	var root kubeneuronv1alpha1.KubeNeuron
	if err := fakeClient.Get(ctx, client.ObjectKey{Name: installation.Name}, &root); err != nil {
		t.Fatal(err)
	}
	root.Spec.Controller.Image = "example/controller:v2"
	root.Spec.Agent.Image = "example/agent:v2"
	if err := fakeClient.Update(ctx, &root); err != nil {
		t.Fatal(err)
	}
	if _, err := reconciler.Reconcile(ctx, request); err != nil {
		t.Fatalf("Reconcile() with the stored class error = %v", err)
	}
	if got := runtimeData(); !reflect.DeepEqual(got, published) {
		t.Fatalf("runtime ConfigMap changed while a class is outside the rule: %#v, want %#v", got, published)
	}
	if controller, agent := images(); controller != oldController || agent != oldAgent {
		t.Fatalf("images = %s, %s while a class is outside the rule, want %s, %s", controller, agent, oldController, oldAgent)
	}
	const want = `policy "observe": spec.match.class: class "Test Class"`
	if err := fakeClient.Get(ctx, client.ObjectKey{Name: installation.Name}, &root); err != nil {
		t.Fatal(err)
	}
	if c := meta.FindStatusCondition(root.Status.Conditions, "ConfigurationValid"); c == nil ||
		c.Status != metav1.ConditionFalse || !strings.Contains(c.Message, want) {
		t.Fatalf("root ConfigurationValid = %#v, want False naming %s", c, want)
	}
	// The playbook, the policy and the signal mapping say only that the
	// installation did not compile; its ConfigurationValid condition carries
	// the reason.
	for _, obj := range []client.Object{playbook, policy, mapping} {
		if err := fakeClient.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			t.Fatal(err)
		}
		if c := meta.FindStatusCondition(conditionsOf(t, obj), "Ready"); c == nil || c.Status != metav1.ConditionFalse ||
			c.Reason != "CompilationFailed" || c.Message != installationCompileFailed {
			t.Fatalf("%T %s Ready = %#v, want False/CompilationFailed with the installation-level text", obj, obj.GetName(), c)
		}
	}

	policy.Spec.Match.Class = "test-class"
	if err := fakeClient.Update(ctx, policy); err != nil {
		t.Fatal(err)
	}
	if _, err := reconciler.Reconcile(ctx, request); err != nil {
		t.Fatalf("Reconcile() after the fix error = %v", err)
	}
	if got := runtimeData()["policies.yaml"]; !strings.Contains(got, "class: test-class") {
		t.Fatalf("policies.yaml = %q, want the fixed class published", got)
	}
	if controller, agent := images(); controller != "example/controller:v2" || agent != "example/agent:v2" {
		t.Fatalf("images after the fix = %s, %s, want the v2 images", controller, agent)
	}

	// A signal mapping stored with a class outside the rule holds the
	// published configuration the same way.
	published = runtimeData()
	if err := fakeClient.Get(ctx, client.ObjectKeyFromObject(mapping), mapping); err != nil {
		t.Fatal(err)
	}
	mapping.Spec.Class = "ECC DBE"
	if err := fakeClient.Update(ctx, mapping); err != nil {
		t.Fatal(err)
	}
	if err := fakeClient.Get(ctx, client.ObjectKey{Name: installation.Name}, &root); err != nil {
		t.Fatal(err)
	}
	root.Spec.Controller.Image = "example/controller:v3"
	root.Spec.Agent.Image = "example/agent:v3"
	if err := fakeClient.Update(ctx, &root); err != nil {
		t.Fatal(err)
	}
	if _, err := reconciler.Reconcile(ctx, request); err != nil {
		t.Fatalf("Reconcile() with the stored mapping class error = %v", err)
	}
	if got := runtimeData(); !reflect.DeepEqual(got, published) {
		t.Fatalf("runtime ConfigMap changed while a mapping class is outside the rule: %#v, want %#v", got, published)
	}
	if controller, agent := images(); controller != "example/controller:v2" || agent != "example/agent:v2" {
		t.Fatalf("images = %s, %s while a mapping class is outside the rule, want the v2 images", controller, agent)
	}
	const wantMapping = `signal mapping "xid79": spec.class: class "ECC DBE"`
	if err := fakeClient.Get(ctx, client.ObjectKey{Name: installation.Name}, &root); err != nil {
		t.Fatal(err)
	}
	if c := meta.FindStatusCondition(root.Status.Conditions, "ConfigurationValid"); c == nil ||
		c.Status != metav1.ConditionFalse || !strings.Contains(c.Message, wantMapping) {
		t.Fatalf("root ConfigurationValid = %#v, want False naming %s", c, wantMapping)
	}
	for _, obj := range []client.Object{playbook, policy, mapping} {
		if err := fakeClient.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			t.Fatal(err)
		}
		if c := meta.FindStatusCondition(conditionsOf(t, obj), "Ready"); c == nil || c.Status != metav1.ConditionFalse ||
			c.Reason != "CompilationFailed" || c.Message != installationCompileFailed {
			t.Fatalf("%T %s Ready = %#v, want False/CompilationFailed with the installation-level text", obj, obj.GetName(), c)
		}
	}
}
