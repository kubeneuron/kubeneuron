// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
)

func TestReconcileCreatesSQLiteClaimAndControllerDeployment(t *testing.T) {
	ctx := context.Background()
	scheme := newOperatorScheme(t)
	installation := testKubeNeuron()
	installation.UID = types.UID("fleet-uid")
	installation.Generation = 1
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: installation.Spec.Namespace}}
	playbook := &kubeneuronv1alpha1.GPUPlaybook{
		ObjectMeta: metav1.ObjectMeta{Name: "observe"},
		Spec: kubeneuronv1alpha1.GPUPlaybookSpec{
			KubeNeuronRef: installation.Name,
			Target:        kubeneuronv1alpha1.PlaybookTargetGPU,
			Steps: []kubeneuronv1alpha1.PlaybookStep{{
				Name:   "observe",
				Action: kubeneuronv1alpha1.ActionObserve,
			}},
		},
	}
	policy := &kubeneuronv1alpha1.GPURemediationPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "observe"},
		Spec: kubeneuronv1alpha1.GPURemediationPolicySpec{
			KubeNeuronRef: installation.Name,
			Match:         kubeneuronv1alpha1.SignalMatch{Class: "test"},
			PlaybookRef:   playbook.Name,
		},
	}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(
			&kubeneuronv1alpha1.KubeNeuron{},
			&kubeneuronv1alpha1.GPUPlaybook{},
			&kubeneuronv1alpha1.GPURemediationPolicy{},
			&appsv1.Deployment{},
			&appsv1.DaemonSet{},
		).
		WithObjects(installation, namespace, playbook, policy).
		Build()
	reconciler := &KubeNeuronReconciler{Client: fakeClient, Scheme: scheme}

	request := ctrl.Request{NamespacedName: types.NamespacedName{Name: installation.Name}}
	result, err := reconciler.Reconcile(ctx, request)
	if err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if result.RequeueAfter != reconcileRetry {
		t.Fatalf("Reconcile() requeue = %v, want %v", result.RequeueAfter, reconcileRetry)
	}

	var claim corev1.PersistentVolumeClaim
	claimKey := client.ObjectKey{Name: "fleet-controller-state", Namespace: installation.Spec.Namespace}
	if err := fakeClient.Get(ctx, claimKey, &claim); err != nil {
		t.Fatalf("get PersistentVolumeClaim: %v", err)
	}
	owner := metav1.GetControllerOf(&claim)
	if owner == nil || owner.UID != installation.UID {
		t.Fatalf("PersistentVolumeClaim controller = %#v, want UID %q", owner, installation.UID)
	}

	var deployment appsv1.Deployment
	deploymentKey := client.ObjectKey{Name: "fleet-controller", Namespace: installation.Spec.Namespace}
	if err := fakeClient.Get(ctx, deploymentKey, &deployment); err != nil {
		t.Fatalf("get Deployment: %v", err)
	}
	stateVolume := findVolume(deployment.Spec.Template.Spec.Volumes, "state")
	if stateVolume == nil || stateVolume.PersistentVolumeClaim == nil ||
		stateVolume.PersistentVolumeClaim.ClaimName != claim.Name {
		t.Fatalf("Deployment state volume = %#v, want claim %q", stateVolume, claim.Name)
	}

	if _, err := reconciler.Reconcile(ctx, request); err != nil {
		t.Fatalf("second Reconcile() error = %v", err)
	}
}

func TestReconcilePublishesCompiledChildConfigurationStatus(t *testing.T) {
	ctx := context.Background()
	scheme := newOperatorScheme(t)
	installation := testKubeNeuron()
	installation.UID = types.UID("fleet-uid")
	installation.Generation = 7
	playbook, policy := reconcileConfiguration(installation)
	playbook.Generation = 3
	policy.Generation = 4
	profile := testAcceleratorRuntimeProfile(installation.Name, "nvidia-a100", "a100", "a")
	profile.Generation = 5
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: installation.Spec.Namespace}}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(
			&kubeneuronv1alpha1.KubeNeuron{},
			&kubeneuronv1alpha1.GPUPlaybook{},
			&kubeneuronv1alpha1.GPURemediationPolicy{},
			&kubeneuronv1alpha1.AcceleratorRuntimeProfile{},
			&appsv1.Deployment{},
			&appsv1.DaemonSet{},
		).
		WithObjects(installation, namespace, playbook, policy, &profile).
		Build()
	reconciler := &KubeNeuronReconciler{Client: fakeClient, Scheme: scheme}

	if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: installation.Name}}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	var actualBook kubeneuronv1alpha1.GPUPlaybook
	if err := fakeClient.Get(ctx, client.ObjectKey{Name: playbook.Name}, &actualBook); err != nil {
		t.Fatal(err)
	}
	bookReady := meta.FindStatusCondition(actualBook.Status.Conditions, "Ready")
	if actualBook.Status.ObservedGeneration != playbook.Generation || actualBook.Status.Digest == "" ||
		bookReady == nil || bookReady.Status != metav1.ConditionTrue || bookReady.Reason != "Compiled" ||
		bookReady.ObservedGeneration != playbook.Generation {
		t.Fatalf("GPUPlaybook status = %#v, want current compiled status", actualBook.Status)
	}

	var actualPolicy kubeneuronv1alpha1.GPURemediationPolicy
	if err := fakeClient.Get(ctx, client.ObjectKey{Name: policy.Name}, &actualPolicy); err != nil {
		t.Fatal(err)
	}
	policyReady := meta.FindStatusCondition(actualPolicy.Status.Conditions, "Ready")
	if actualPolicy.Status.ObservedGeneration != policy.Generation || actualPolicy.Status.Digest == "" ||
		actualPolicy.Status.ResolvedPlaybook != playbook.Name || policyReady == nil ||
		policyReady.Status != metav1.ConditionTrue || policyReady.Reason != "Resolved" ||
		policyReady.ObservedGeneration != policy.Generation {
		t.Fatalf("GPURemediationPolicy status = %#v, want current resolved status", actualPolicy.Status)
	}

	var actualProfile kubeneuronv1alpha1.AcceleratorRuntimeProfile
	if err := fakeClient.Get(ctx, client.ObjectKey{Name: profile.Name}, &actualProfile); err != nil {
		t.Fatal(err)
	}
	profileReady := meta.FindStatusCondition(actualProfile.Status.Conditions, "Ready")
	if actualProfile.Status.ObservedGeneration != profile.Generation || profileReady == nil ||
		profileReady.Status != metav1.ConditionTrue || profileReady.Reason != "Compiled" ||
		profileReady.ObservedGeneration != profile.Generation {
		t.Fatalf("AcceleratorRuntimeProfile status = %#v, want current compiled status", actualProfile.Status)
	}
}

func TestReconcileClearsChildSuccessStatusWhenConfigurationIsInvalid(t *testing.T) {
	ctx := context.Background()
	scheme := newOperatorScheme(t)
	installation := testKubeNeuron()
	installation.Generation = 8
	playbook, policy := reconcileConfiguration(installation)
	playbook.Generation = 5
	policy.Generation = 6
	playbook.Status = kubeneuronv1alpha1.GPUPlaybookStatus{
		ObservedGeneration: 4,
		Digest:             "stale-digest",
		Conditions: []metav1.Condition{{
			Type:               "Ready",
			Status:             metav1.ConditionTrue,
			Reason:             "Compiled",
			ObservedGeneration: 4,
			LastTransitionTime: metav1.Now(),
		}},
	}
	policy.Status = kubeneuronv1alpha1.GPURemediationPolicyStatus{
		ObservedGeneration: 5,
		ResolvedPlaybook:   playbook.Name,
		Digest:             "stale-digest",
		Conditions: []metav1.Condition{{
			Type:               "Ready",
			Status:             metav1.ConditionTrue,
			Reason:             "Resolved",
			ObservedGeneration: 5,
			LastTransitionTime: metav1.Now(),
		}},
	}
	playbook.Spec.Steps[0].Action = kubeneuronv1alpha1.PlaybookAction("Unsupported")
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(
			&kubeneuronv1alpha1.KubeNeuron{},
			&kubeneuronv1alpha1.GPUPlaybook{},
			&kubeneuronv1alpha1.GPURemediationPolicy{},
		).
		WithObjects(installation, playbook, policy).
		Build()
	reconciler := &KubeNeuronReconciler{Client: fakeClient, Scheme: scheme}

	result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: installation.Name}})
	if err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if result.RequeueAfter != reconcileRetry {
		t.Fatalf("Reconcile() requeue = %v, want %v", result.RequeueAfter, reconcileRetry)
	}

	var actualBook kubeneuronv1alpha1.GPUPlaybook
	if err := fakeClient.Get(ctx, client.ObjectKey{Name: playbook.Name}, &actualBook); err != nil {
		t.Fatal(err)
	}
	bookReady := meta.FindStatusCondition(actualBook.Status.Conditions, "Ready")
	if actualBook.Status.ObservedGeneration != playbook.Generation || actualBook.Status.Digest != "" ||
		bookReady == nil || bookReady.Status != metav1.ConditionFalse || bookReady.Reason != "CompilationFailed" ||
		bookReady.ObservedGeneration != playbook.Generation {
		t.Fatalf("GPUPlaybook status = %#v, want current failed status", actualBook.Status)
	}

	var actualPolicy kubeneuronv1alpha1.GPURemediationPolicy
	if err := fakeClient.Get(ctx, client.ObjectKey{Name: policy.Name}, &actualPolicy); err != nil {
		t.Fatal(err)
	}
	policyReady := meta.FindStatusCondition(actualPolicy.Status.Conditions, "Ready")
	if actualPolicy.Status.ObservedGeneration != policy.Generation || actualPolicy.Status.Digest != "" ||
		actualPolicy.Status.ResolvedPlaybook != "" || policyReady == nil ||
		policyReady.Status != metav1.ConditionFalse || policyReady.Reason != "CompilationFailed" ||
		policyReady.ObservedGeneration != policy.Generation {
		t.Fatalf("GPURemediationPolicy status = %#v, want current failed status", actualPolicy.Status)
	}
}

// A window stored with matchExpressions before the API rejected them fails
// the whole snapshot, not only the windows: until it is fixed, a new per-node
// pause is not published and the controller Deployment does not take a new
// execution mode either. Removing the window publishes both.
func TestStoredWindowWithExpressionsHoldsBackEveryConfigurationChange(t *testing.T) {
	ctx := context.Background()
	scheme := newOperatorScheme(t)
	installation := testKubeNeuron()
	installation.UID = types.UID("fleet-uid")
	playbook, policy := reconcileConfiguration(installation)
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: installation.Spec.Namespace}}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(
			&kubeneuronv1alpha1.KubeNeuron{},
			&kubeneuronv1alpha1.GPUPlaybook{},
			&kubeneuronv1alpha1.GPURemediationPolicy{},
			&kubeneuronv1alpha1.GPUMaintenanceWindow{},
			&kubeneuronv1alpha1.GPUNodeConfig{},
			&appsv1.Deployment{},
			&appsv1.DaemonSet{},
		).
		WithObjects(installation, namespace, playbook, policy).
		Build()
	reconciler := &KubeNeuronReconciler{Client: fakeClient, Scheme: scheme}
	request := ctrl.Request{NamespacedName: types.NamespacedName{Name: installation.Name}}
	if _, err := reconciler.Reconcile(ctx, request); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	runtimeKey := client.ObjectKey{Name: installation.Name + RuntimeConfigSuffix, Namespace: installation.Spec.Namespace}
	deploymentKey := client.ObjectKey{Name: installation.Name + "-controller", Namespace: installation.Spec.Namespace}
	var published corev1.ConfigMap
	if err := fakeClient.Get(ctx, runtimeKey, &published); err != nil {
		t.Fatal(err)
	}

	start := metav1.Now()
	end := metav1.NewTime(start.Add(time.Hour))
	window := &kubeneuronv1alpha1.GPUMaintenanceWindow{
		ObjectMeta: metav1.ObjectMeta{Name: "legacy-window"},
		Spec: kubeneuronv1alpha1.GPUMaintenanceWindowSpec{
			KubeNeuronRef: installation.Name,
			StartsAt:      &start, EndsAt: &end, PauseAutomation: true,
			NodeSelector: metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
				{Key: "maintenance", Operator: metav1.LabelSelectorOpExists},
			}},
		},
	}
	pause := &kubeneuronv1alpha1.GPUNodeConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "node-a"},
		Spec:       kubeneuronv1alpha1.GPUNodeConfigSpec{KubeNeuronRef: installation.Name, NodeName: "node-a", Paused: true},
	}
	for _, obj := range []client.Object{window, pause} {
		if err := fakeClient.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	var root kubeneuronv1alpha1.KubeNeuron
	if err := fakeClient.Get(ctx, client.ObjectKey{Name: installation.Name}, &root); err != nil {
		t.Fatal(err)
	}
	root.Spec.Safety.ExecutionMode = kubeneuronv1alpha1.ExecutionModePaused
	if err := fakeClient.Update(ctx, &root); err != nil {
		t.Fatal(err)
	}

	startPaused := func() bool {
		t.Helper()
		var deployment appsv1.Deployment
		if err := fakeClient.Get(ctx, deploymentKey, &deployment); err != nil {
			t.Fatal(err)
		}
		return slices.Contains(deployment.Spec.Template.Spec.Containers[0].Args, "--start-paused")
	}
	runtimeData := func() map[string]string {
		t.Helper()
		var cm corev1.ConfigMap
		if err := fakeClient.Get(ctx, runtimeKey, &cm); err != nil {
			t.Fatal(err)
		}
		return cm.Data
	}
	versions := func() map[string]string {
		t.Helper()
		out := map[string]string{}
		for _, list := range []client.ObjectList{&corev1.ConfigMapList{}, &appsv1.DeploymentList{}, &appsv1.DaemonSetList{}} {
			if err := fakeClient.List(ctx, list, client.InNamespace(installation.Spec.Namespace)); err != nil {
				t.Fatal(err)
			}
			items, err := meta.ExtractList(list)
			if err != nil {
				t.Fatal(err)
			}
			for _, item := range items {
				obj := item.(client.Object)
				out[fmt.Sprintf("%T %s", obj, obj.GetName())] = obj.GetResourceVersion()
			}
		}
		return out
	}
	before := versions()

	if _, err := reconciler.Reconcile(ctx, request); err != nil {
		t.Fatalf("Reconcile() with the stored window error = %v", err)
	}
	if got := runtimeData(); !reflect.DeepEqual(got, published.Data) {
		t.Fatalf("runtime ConfigMap changed while a window does not compile: %#v, want %#v", got, published.Data)
	}
	if got := versions(); !reflect.DeepEqual(got, before) {
		t.Fatalf("the operator wrote runtime objects while a window does not compile: %v, before %v", got, before)
	}
	if startPaused() {
		t.Fatal("controller Deployment took the new execution mode while a window does not compile")
	}
	if err := fakeClient.Get(ctx, client.ObjectKey{Name: installation.Name}, &root); err != nil {
		t.Fatal(err)
	}
	valid := meta.FindStatusCondition(root.Status.Conditions, "ConfigurationValid")
	if valid == nil || valid.Status != metav1.ConditionFalse || valid.Reason != "ValidationFailed" ||
		!strings.Contains(valid.Message, `maintenance window "legacy-window"`) {
		t.Fatalf("root ConfigurationValid = %#v, want False/ValidationFailed naming the window", valid)
	}
	ready := meta.FindStatusCondition(root.Status.Conditions, "Ready")
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != "ConfigurationInvalid" {
		t.Fatalf("root Ready = %#v, want False/ConfigurationInvalid", ready)
	}
	if err := fakeClient.Get(ctx, client.ObjectKeyFromObject(window), window); err != nil {
		t.Fatal(err)
	}
	if c := meta.FindStatusCondition(window.Status.Conditions, "Ready"); c == nil || c.Status != metav1.ConditionFalse ||
		c.Reason != "CompilationFailed" || !strings.Contains(c.Message, `maintenance window "legacy-window"`) {
		t.Fatalf("window Ready = %#v, want False/CompilationFailed naming the window", c)
	}
	// The siblings say only that the installation did not compile; its own
	// ConfigurationValid condition carries the reason.
	for _, obj := range []client.Object{pause, playbook, policy} {
		if err := fakeClient.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			t.Fatal(err)
		}
		if c := meta.FindStatusCondition(conditionsOf(t, obj), "Ready"); c == nil || c.Status != metav1.ConditionFalse ||
			c.Reason != "CompilationFailed" || c.Message != installationCompileFailed {
			t.Fatalf("%T %s Ready = %#v, want False/CompilationFailed with the installation-level text", obj, obj.GetName(), c)
		}
	}

	if err := fakeClient.Delete(ctx, window); err != nil {
		t.Fatal(err)
	}
	if _, err := reconciler.Reconcile(ctx, request); err != nil {
		t.Fatalf("Reconcile() after removing the window error = %v", err)
	}
	if got := runtimeData()["node-configs.yaml"]; !strings.Contains(got, "node-a") {
		t.Fatalf("node-configs.yaml = %q, want the pause of node-a once the window is gone", got)
	}
	if !startPaused() {
		t.Fatal("controller Deployment lacks --start-paused once the window is gone")
	}
}

// Fix H-F4: PKI renewal must not depend on the configuration compiling. An
// inert config error (e.g. a playbook the compiler rejects) must not freeze
// certificate renewal, or the fleet loses mTLS over a mistake that never
// changed anything at runtime.
func TestReconcilePKIRunsEvenWhenConfigurationIsInvalid(t *testing.T) {
	ctx := context.Background()
	scheme := newOperatorScheme(t)
	installation := testKubeNeuron()
	installation.Spec.TLS.Issuer = kubeneuronv1alpha1.TLSIssuerOperator
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: installation.Spec.Namespace}}
	playbook, policy := reconcileConfiguration(installation)
	// An action the compiler does not know fails CompileSnapshot.
	playbook.Spec.Steps[0].Action = kubeneuronv1alpha1.PlaybookAction("Unsupported")
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(
			&kubeneuronv1alpha1.KubeNeuron{},
			&kubeneuronv1alpha1.GPUPlaybook{},
			&kubeneuronv1alpha1.GPURemediationPolicy{},
		).
		WithObjects(installation, namespace, playbook, policy).
		Build()
	reconciler := &KubeNeuronReconciler{Client: fakeClient, Scheme: scheme}

	result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: installation.Name}})
	if err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if result.RequeueAfter != reconcileRetry {
		t.Fatalf("Reconcile() requeue = %v, want %v (configuration still invalid)", result.RequeueAfter, reconcileRetry)
	}

	// Despite the compile failure, the managed TLS material was issued.
	for _, name := range []string{
		"fleet-controller-server-ca", "fleet-agent-client-ca",
		"fleet-controller-tls", "fleet-agent-tls",
	} {
		var secret corev1.Secret
		if err := fakeClient.Get(ctx, client.ObjectKey{Name: name, Namespace: installation.Spec.Namespace}, &secret); err != nil {
			t.Fatalf("PKI Secret %s must be issued even when configuration is invalid: %v", name, err)
		}
	}
}

// Round-5 finding: the config-list failure path returned before ReconcilePKI,
// so an apiserver blip on a List — unlike an invalid configuration — still
// froze certificate renewal. Both configuration failure modes must leave PKI
// renewal running.
func TestReconcilePKIRunsEvenWhenConfigurationCannotBeListed(t *testing.T) {
	ctx := context.Background()
	scheme := newOperatorScheme(t)
	installation := testKubeNeuron()
	installation.Spec.TLS.Issuer = kubeneuronv1alpha1.TLSIssuerOperator
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: installation.Spec.Namespace}}
	playbook, policy := reconcileConfiguration(installation)
	listErr := errors.New("apiserver unavailable")
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(
			&kubeneuronv1alpha1.KubeNeuron{},
			&kubeneuronv1alpha1.GPUPlaybook{},
			&kubeneuronv1alpha1.GPURemediationPolicy{},
		).
		WithObjects(installation, namespace, playbook, policy).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*kubeneuronv1alpha1.GPUPlaybookList); ok {
					return listErr
				}
				return c.List(ctx, list, opts...)
			},
		}).
		Build()
	reconciler := &KubeNeuronReconciler{Client: fakeClient, Scheme: scheme}

	_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: installation.Name}})
	if err == nil || !strings.Contains(err.Error(), "list GPUPlaybook") {
		t.Fatalf("Reconcile() error = %v, want the list failure reported", err)
	}

	// Despite the list failure, the managed TLS material was issued.
	for _, name := range []string{
		"fleet-controller-server-ca", "fleet-agent-client-ca",
		"fleet-controller-tls", "fleet-agent-tls",
	} {
		var secret corev1.Secret
		if err := fakeClient.Get(ctx, client.ObjectKey{Name: name, Namespace: installation.Spec.Namespace}, &secret); err != nil {
			t.Fatalf("PKI Secret %s must be issued even when configuration cannot be listed: %v", name, err)
		}
	}
}

func TestReconcileClearsStaleReadyWhenTargetNamespaceIsMissing(t *testing.T) {
	ctx := context.Background()
	scheme := newOperatorScheme(t)
	installation := testKubeNeuron()
	installation.UID = types.UID("fleet-uid")
	installation.Generation = 2
	installation.Status = kubeneuronv1alpha1.KubeNeuronStatus{
		ObservedGeneration: 1,
		Conditions: []metav1.Condition{{
			Type:               "Ready",
			Status:             metav1.ConditionTrue,
			Reason:             "RuntimeAvailable",
			Message:            "stale ready state",
			ObservedGeneration: 1,
			LastTransitionTime: metav1.Now(),
		}},
	}
	playbook, policy := reconcileConfiguration(installation)
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(
			&kubeneuronv1alpha1.KubeNeuron{},
			&kubeneuronv1alpha1.GPUPlaybook{},
			&kubeneuronv1alpha1.GPURemediationPolicy{},
		).
		WithObjects(installation, playbook, policy).
		Build()
	reconciler := &KubeNeuronReconciler{Client: fakeClient, Scheme: scheme}

	_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: installation.Name}})
	if err == nil || !strings.Contains(err.Error(), "target namespace") {
		t.Fatalf("Reconcile() error = %v, want missing target namespace", err)
	}
	assertReconcileFailureStatus(t, ctx, fakeClient, installation.Name, installation.Generation, "target namespace")

	var claim corev1.PersistentVolumeClaim
	if err := fakeClient.Get(ctx, client.ObjectKey{Name: installation.Name + "-controller-state", Namespace: installation.Spec.Namespace}, &claim); err == nil {
		t.Fatal("Reconcile() created a PVC without an existing target namespace")
	}
	var namespace corev1.Namespace
	if err := fakeClient.Get(ctx, client.ObjectKey{Name: installation.Spec.Namespace}, &namespace); err == nil {
		t.Fatal("Reconcile() must not create the target namespace")
	}
}

func TestTargetNamespaceExistsUsesUncachedAPIReader(t *testing.T) {
	scheme := newOperatorScheme(t)
	installation := testKubeNeuron()
	apiReader := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: installation.Spec.Namespace}}).
		Build()
	reconciler := &KubeNeuronReconciler{
		Client:    fake.NewClientBuilder().WithScheme(scheme).Build(),
		APIReader: apiReader,
		Scheme:    scheme,
	}

	if err := reconciler.targetNamespaceExists(context.Background(), installation); err != nil {
		t.Fatalf("targetNamespaceExists() error = %v, want uncached API reader namespace", err)
	}
}

func TestReconcileClearsStaleReadyWhenConfigurationListFails(t *testing.T) {
	ctx := context.Background()
	scheme := newOperatorScheme(t)
	installation := testKubeNeuron()
	installation.UID = types.UID("fleet-uid")
	installation.Generation = 4
	installation.Status.Conditions = []metav1.Condition{{
		Type:               "Ready",
		Status:             metav1.ConditionTrue,
		Reason:             "RuntimeAvailable",
		Message:            "stale ready state",
		ObservedGeneration: 3,
		LastTransitionTime: metav1.Now(),
	}}
	baseClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(
			&kubeneuronv1alpha1.KubeNeuron{},
			&kubeneuronv1alpha1.GPUPlaybook{},
			&kubeneuronv1alpha1.GPURemediationPolicy{},
		).
		WithObjects(installation).
		Build()
	failingClient := &listFailingClient{Client: baseClient, err: errors.New("simulated list outage")}
	reconciler := &KubeNeuronReconciler{Client: failingClient, Scheme: scheme}

	_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: installation.Name}})
	if err == nil || !strings.Contains(err.Error(), "simulated list outage") {
		t.Fatalf("Reconcile() error = %v, want list failure", err)
	}
	assertReconcileFailureStatus(t, ctx, baseClient, installation.Name, installation.Generation,
		"list GPURemediationPolicy resources failed; the operator log has the cause")

	var actual kubeneuronv1alpha1.KubeNeuron
	if err := baseClient.Get(ctx, client.ObjectKey{Name: installation.Name}, &actual); err != nil {
		t.Fatal(err)
	}
	configuration := meta.FindStatusCondition(actual.Status.Conditions, "ConfigurationValid")
	if configuration == nil || configuration.Status != metav1.ConditionUnknown || configuration.ObservedGeneration != installation.Generation {
		t.Fatalf("ConfigurationValid = %#v, want current-generation Unknown", configuration)
	}
}

func TestReconcileClearsStaleReadyOnOwnedResourceCollision(t *testing.T) {
	ctx := context.Background()
	scheme := newOperatorScheme(t)
	installation := testKubeNeuron()
	installation.UID = types.UID("fleet-uid")
	installation.Generation = 3
	installation.Status.Conditions = []metav1.Condition{{
		Type:               "Ready",
		Status:             metav1.ConditionTrue,
		Reason:             "RuntimeAvailable",
		Message:            "stale ready state",
		ObservedGeneration: 2,
		LastTransitionTime: metav1.Now(),
	}}
	playbook, policy := reconcileConfiguration(installation)
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: installation.Spec.Namespace}}
	collision := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      installation.Name + RuntimeConfigSuffix,
			Namespace: installation.Spec.Namespace,
		},
		Data: map[string]string{"owner": "someone-else"},
	}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(
			&kubeneuronv1alpha1.KubeNeuron{},
			&kubeneuronv1alpha1.GPUPlaybook{},
			&kubeneuronv1alpha1.GPURemediationPolicy{},
		).
		WithObjects(installation, namespace, playbook, policy, collision).
		Build()
	reconciler := &KubeNeuronReconciler{Client: fakeClient, Scheme: scheme}

	_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: installation.Name}})
	if err == nil || !strings.Contains(err.Error(), "not controlled") {
		t.Fatalf("Reconcile() error = %v, want ownership collision", err)
	}
	assertReconcileFailureStatus(t, ctx, fakeClient, installation.Name, installation.Generation, "not controlled")

	var actual corev1.ConfigMap
	if err := fakeClient.Get(ctx, client.ObjectKeyFromObject(collision), &actual); err != nil {
		t.Fatal(err)
	}
	if actual.Data["owner"] != "someone-else" || len(actual.Data) != 1 {
		t.Fatalf("unowned ConfigMap was mutated: %#v", actual.Data)
	}
}

func TestEnsurePersistentVolumeClaimPreservesBoundFieldsOnGrowth(t *testing.T) {
	ctx := context.Background()
	scheme := newOperatorScheme(t)
	installation := testKubeNeuron()
	installation.UID = types.UID("fleet-uid")
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	reconciler := &KubeNeuronReconciler{Client: fakeClient, Scheme: scheme}

	wanted, err := controllerPVC(installation)
	if err != nil {
		t.Fatal(err)
	}
	if err := reconciler.ensurePersistentVolumeClaim(ctx, installation, wanted); err != nil {
		t.Fatalf("initial ensurePersistentVolumeClaim() error = %v", err)
	}

	var actual corev1.PersistentVolumeClaim
	key := client.ObjectKeyFromObject(wanted)
	if err := fakeClient.Get(ctx, key, &actual); err != nil {
		t.Fatal(err)
	}
	defaultClass := "cluster-default"
	actual.Spec.StorageClassName = &defaultClass
	actual.Spec.VolumeName = "pv-fleet"
	actual.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"disk": "gpu-state"}}
	if err := fakeClient.Update(ctx, &actual); err != nil {
		t.Fatal(err)
	}

	installation.Spec.WorkflowStore.SQLite = &kubeneuronv1alpha1.SQLiteStoreSpec{Size: "10Gi"}
	wanted, err = controllerPVC(installation)
	if err != nil {
		t.Fatal(err)
	}
	if err := reconciler.ensurePersistentVolumeClaim(ctx, installation, wanted); err != nil {
		t.Fatalf("growth ensurePersistentVolumeClaim() error = %v", err)
	}
	if err := fakeClient.Get(ctx, key, &actual); err != nil {
		t.Fatal(err)
	}
	if got := actual.Spec.Resources.Requests[corev1.ResourceStorage]; got.Cmp(resource.MustParse("10Gi")) != 0 {
		t.Fatalf("storage request = %s, want 10Gi", got.String())
	}
	if actual.Spec.StorageClassName == nil || *actual.Spec.StorageClassName != defaultClass {
		t.Fatalf("storageClassName = %v, want preserved %q", actual.Spec.StorageClassName, defaultClass)
	}
	if actual.Spec.VolumeName != "pv-fleet" {
		t.Fatalf("volumeName = %q, want pv-fleet", actual.Spec.VolumeName)
	}
	if actual.Spec.Selector == nil || actual.Spec.Selector.MatchLabels["disk"] != "gpu-state" {
		t.Fatalf("selector = %#v, want preserved selector", actual.Spec.Selector)
	}
}

func TestEnsurePersistentVolumeClaimRejectsStorageClassIntentChangeAfterDefaulting(t *testing.T) {
	ctx := context.Background()
	scheme := newOperatorScheme(t)
	installation := testKubeNeuron()
	installation.UID = types.UID("fleet-uid")
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	reconciler := &KubeNeuronReconciler{Client: fakeClient, Scheme: scheme}

	wanted, err := controllerPVC(installation)
	if err != nil {
		t.Fatal(err)
	}
	if err := reconciler.ensurePersistentVolumeClaim(ctx, installation, wanted); err != nil {
		t.Fatal(err)
	}
	var actual corev1.PersistentVolumeClaim
	key := client.ObjectKeyFromObject(wanted)
	if err := fakeClient.Get(ctx, key, &actual); err != nil {
		t.Fatal(err)
	}
	defaultClass := "cluster-default"
	actual.Spec.StorageClassName = &defaultClass
	if err := fakeClient.Update(ctx, &actual); err != nil {
		t.Fatal(err)
	}

	installation.Spec.WorkflowStore.SQLite.StorageClassName = &defaultClass
	wanted, err = controllerPVC(installation)
	if err != nil {
		t.Fatal(err)
	}
	err = reconciler.ensurePersistentVolumeClaim(ctx, installation, wanted)
	if err == nil || !strings.Contains(err.Error(), "storageClassName is immutable") {
		t.Fatalf("ensurePersistentVolumeClaim() error = %v, want immutable intent error", err)
	}
	if err := fakeClient.Get(ctx, key, &actual); err != nil {
		t.Fatal(err)
	}
	if got := actual.Annotations[storageClassIntentAnnotation]; got != "default" {
		t.Fatalf("storage-class intent = %q, want preserved default", got)
	}
}

func TestEnsurePersistentVolumeClaimRejectsUnsafeUpdates(t *testing.T) {
	tests := []struct {
		name      string
		mutate    func(*kubeneuronv1alpha1.KubeNeuron)
		wantError string
		wantSize  string
		wantClass string
	}{
		{
			name: "decrease",
			mutate: func(installation *kubeneuronv1alpha1.KubeNeuron) {
				class := "fast"
				installation.Spec.WorkflowStore.SQLite = &kubeneuronv1alpha1.SQLiteStoreSpec{
					Size:             "1Gi",
					StorageClassName: &class,
				}
			},
			wantError: "cannot decrease",
			wantSize:  "5Gi",
			wantClass: "fast",
		},
		{
			name: "storage class change",
			mutate: func(installation *kubeneuronv1alpha1.KubeNeuron) {
				class := "slow"
				installation.Spec.WorkflowStore.SQLite = &kubeneuronv1alpha1.SQLiteStoreSpec{
					Size:             "5Gi",
					StorageClassName: &class,
				}
			},
			wantError: "storageClassName is immutable",
			wantSize:  "5Gi",
			wantClass: "fast",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := newOperatorScheme(t)
			installation := testKubeNeuron()
			installation.UID = types.UID("fleet-uid")
			class := "fast"
			installation.Spec.WorkflowStore.SQLite = &kubeneuronv1alpha1.SQLiteStoreSpec{
				Size:             "5Gi",
				StorageClassName: &class,
			}
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
			reconciler := &KubeNeuronReconciler{Client: fakeClient, Scheme: scheme}
			initial, err := controllerPVC(installation)
			if err != nil {
				t.Fatal(err)
			}
			if err := reconciler.ensurePersistentVolumeClaim(ctx, installation, initial); err != nil {
				t.Fatal(err)
			}

			tt.mutate(installation)
			wanted, err := controllerPVC(installation)
			if err != nil {
				t.Fatal(err)
			}
			err = reconciler.ensurePersistentVolumeClaim(ctx, installation, wanted)
			if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Fatalf("ensurePersistentVolumeClaim() error = %v, want %q", err, tt.wantError)
			}

			var actual corev1.PersistentVolumeClaim
			if err := fakeClient.Get(ctx, client.ObjectKeyFromObject(initial), &actual); err != nil {
				t.Fatal(err)
			}
			if got := actual.Spec.Resources.Requests[corev1.ResourceStorage]; got.Cmp(resource.MustParse(tt.wantSize)) != 0 {
				t.Fatalf("storage request = %s, want %s", got.String(), tt.wantSize)
			}
			if actual.Spec.StorageClassName == nil || *actual.Spec.StorageClassName != tt.wantClass {
				t.Fatalf("storageClassName = %v, want %q", actual.Spec.StorageClassName, tt.wantClass)
			}
		})
	}
}

func TestEnsureManagedResourcesRejectsUnownedCollisions(t *testing.T) {
	ctx := context.Background()
	scheme := newOperatorScheme(t)
	installation := testKubeNeuron()
	installation.UID = types.UID("fleet-uid")
	claim, err := controllerPVC(installation)
	if err != nil {
		t.Fatal(err)
	}
	unownedClaim := claim.DeepCopy()
	unownedClaim.Labels = map[string]string{"owner": "someone-else"}
	unownedBinding := controllerClusterRoleBinding(installation, controllerClusterRoles[0], true)
	unownedBinding.Subjects[0].Name = "someone-else"
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(unownedClaim, unownedBinding).
		Build()
	reconciler := &KubeNeuronReconciler{Client: fakeClient, Scheme: scheme}

	if err := reconciler.ensurePersistentVolumeClaim(ctx, installation, claim); err == nil || !strings.Contains(err.Error(), "not controlled") {
		t.Fatalf("ensurePersistentVolumeClaim() error = %v, want ownership conflict", err)
	}
	if _, err := reconciler.ensureControllerAccess(ctx, installation); err == nil || !strings.Contains(err.Error(), "not controlled") {
		t.Fatalf("ensureControllerAccess() error = %v, want ownership conflict", err)
	}

	var actualBinding rbacv1.ClusterRoleBinding
	if err := fakeClient.Get(ctx, client.ObjectKey{Name: unownedBinding.Name}, &actualBinding); err != nil {
		t.Fatal(err)
	}
	if len(actualBinding.Subjects) != 1 || actualBinding.Subjects[0].Name != "someone-else" {
		t.Fatalf("unowned ClusterRoleBinding was mutated: %#v", actualBinding.Subjects)
	}
}

func TestEnsureWorkloadsDeclareAPIDefaultsAndPreserveSystemAnnotations(t *testing.T) {
	scheme := newOperatorScheme(t)
	installation := testKubeNeuron()
	installation.UID = types.UID("fleet-uid")
	snapshot := &Snapshot{Digest: "abc123"}

	t.Run("Deployment", func(t *testing.T) {
		wanted, err := controllerDeployment(installation, snapshot)
		if err != nil {
			t.Fatal(err)
		}
		if wanted.Spec.RevisionHistoryLimit == nil || *wanted.Spec.RevisionHistoryLimit != defaultRevisionHistoryLimit ||
			wanted.Spec.ProgressDeadlineSeconds == nil || *wanted.Spec.ProgressDeadlineSeconds != defaultProgressDeadline {
			t.Fatalf("Deployment API defaults are incomplete: %#v", wanted.Spec)
		}
		assertPodAPIDefaults(t, &wanted.Spec.Template.Spec, installation.Spec.Controller.Image)
		defaulted := wanted.DeepCopy()
		defaulted.Annotations[deploymentSystemAnnotationPrefix+"revision"] = "7"
		if err := setOwner(scheme, installation, defaulted); err != nil {
			t.Fatal(err)
		}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(defaulted).Build()
		reconciler := &KubeNeuronReconciler{Client: fakeClient, Scheme: scheme}

		if err := reconciler.ensureDeployment(context.Background(), installation, wanted); err != nil {
			t.Fatal(err)
		}
		var actual appsv1.Deployment
		if err := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(defaulted), &actual); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(actual.Spec, defaulted.Spec) {
			t.Fatalf("Deployment API defaults were overwritten:\n got: %#v\nwant: %#v", actual.Spec, defaulted.Spec)
		}
		if actual.Annotations[deploymentSystemAnnotationPrefix+"revision"] != "7" {
			t.Fatalf("Deployment system annotations were overwritten: %#v", actual.Annotations)
		}
	})

	t.Run("DaemonSet", func(t *testing.T) {
		wanted := agentDaemonSet(installation, snapshot)
		if wanted.Spec.RevisionHistoryLimit == nil || *wanted.Spec.RevisionHistoryLimit != defaultRevisionHistoryLimit ||
			wanted.Spec.UpdateStrategy.Type != appsv1.RollingUpdateDaemonSetStrategyType ||
			wanted.Spec.UpdateStrategy.RollingUpdate == nil ||
			wanted.Spec.UpdateStrategy.RollingUpdate.MaxUnavailable == nil ||
			wanted.Spec.UpdateStrategy.RollingUpdate.MaxUnavailable.IntValue() != 1 ||
			wanted.Spec.UpdateStrategy.RollingUpdate.MaxSurge == nil ||
			wanted.Spec.UpdateStrategy.RollingUpdate.MaxSurge.IntValue() != 0 {
			t.Fatalf("DaemonSet API defaults are incomplete: %#v", wanted.Spec)
		}
		assertPodAPIDefaults(t, &wanted.Spec.Template.Spec, installation.Spec.Agent.Image)
		defaulted := wanted.DeepCopy()
		defaulted.Annotations[daemonSetSystemAnnotationPrefix+"template.generation"] = "7"
		if err := setOwner(scheme, installation, defaulted); err != nil {
			t.Fatal(err)
		}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(defaulted).Build()
		reconciler := &KubeNeuronReconciler{Client: fakeClient, Scheme: scheme}

		if err := reconciler.ensureDaemonSet(context.Background(), installation, wanted); err != nil {
			t.Fatal(err)
		}
		var actual appsv1.DaemonSet
		if err := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(defaulted), &actual); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(actual.Spec, defaulted.Spec) {
			t.Fatalf("DaemonSet API defaults were overwritten:\n got: %#v\nwant: %#v", actual.Spec, defaulted.Spec)
		}
		if actual.Annotations[daemonSetSystemAnnotationPrefix+"template.generation"] != "7" {
			t.Fatalf("DaemonSet system annotations were overwritten: %#v", actual.Annotations)
		}
	})
}

// A restart asked for with `kubectl rollout restart` lives in one annotation of
// the Pod template: the operator keeps it, and nothing else that is not its own.
func TestEnsureWorkloadsKeepTheRestartMark(t *testing.T) {
	const restartedAt = "2026-01-02T03:04:05Z"
	scheme := newOperatorScheme(t)
	installation := testKubeNeuron()
	installation.UID = types.UID("fleet-uid")
	mark := func(template *corev1.PodTemplateSpec) {
		metav1.SetMetaDataAnnotation(&template.ObjectMeta, restartedAtAnnotation, restartedAt)
		metav1.SetMetaDataAnnotation(&template.ObjectMeta, "example.com/other", "x")
	}
	check := func(t *testing.T, got, wanted corev1.PodTemplateSpec) {
		t.Helper()
		want := wanted.DeepCopy()
		metav1.SetMetaDataAnnotation(&want.ObjectMeta, restartedAtAnnotation, restartedAt)
		if !reflect.DeepEqual(got, *want) {
			t.Fatalf("Pod template:\n got: %#v\nwant: %#v", got, *want)
		}
	}

	t.Run("Deployment", func(t *testing.T) {
		wanted, err := controllerDeployment(installation, &Snapshot{Digest: "abc123"})
		if err != nil {
			t.Fatal(err)
		}
		present := wanted.DeepCopy()
		mark(&present.Spec.Template)
		if err := setOwner(scheme, installation, present); err != nil {
			t.Fatal(err)
		}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(present).Build()
		reconciler := &KubeNeuronReconciler{Client: fakeClient, Scheme: scheme}
		// The second image is a change of the wanted template while the mark is there.
		for _, image := range []string{wanted.Spec.Template.Spec.Containers[0].Image, "example.com/controller:next"} {
			wanted.Spec.Template.Spec.Containers[0].Image = image
			if err := reconciler.ensureDeployment(context.Background(), installation, wanted); err != nil {
				t.Fatal(err)
			}
			var actual appsv1.Deployment
			if err := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(present), &actual); err != nil {
				t.Fatal(err)
			}
			check(t, actual.Spec.Template, wanted.Spec.Template)
		}
	})

	t.Run("DaemonSet", func(t *testing.T) {
		wanted := agentDaemonSet(installation, &Snapshot{Digest: "abc123"})
		present := wanted.DeepCopy()
		mark(&present.Spec.Template)
		if err := setOwner(scheme, installation, present); err != nil {
			t.Fatal(err)
		}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(present).Build()
		reconciler := &KubeNeuronReconciler{Client: fakeClient, Scheme: scheme}
		for _, image := range []string{wanted.Spec.Template.Spec.Containers[0].Image, "example.com/agent:next"} {
			wanted.Spec.Template.Spec.Containers[0].Image = image
			if err := reconciler.ensureDaemonSet(context.Background(), installation, wanted); err != nil {
				t.Fatal(err)
			}
			var actual appsv1.DaemonSet
			if err := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(present), &actual); err != nil {
				t.Fatal(err)
			}
			check(t, actual.Spec.Template, wanted.Spec.Template)
		}
	})
}

func assertPodAPIDefaults(t *testing.T, spec *corev1.PodSpec, image string) {
	t.Helper()
	if spec.RestartPolicy != corev1.RestartPolicyAlways ||
		spec.TerminationGracePeriodSeconds == nil || *spec.TerminationGracePeriodSeconds != defaultTerminationGrace ||
		spec.DNSPolicy != corev1.DNSClusterFirst || spec.SecurityContext == nil ||
		spec.SchedulerName != corev1.DefaultSchedulerName || spec.DeprecatedServiceAccount != spec.ServiceAccountName {
		t.Fatalf("Pod API defaults are incomplete: %#v", spec)
	}
	if len(spec.Containers) != 1 {
		t.Fatalf("containers = %d, want 1", len(spec.Containers))
	}
	container := &spec.Containers[0]
	if container.ImagePullPolicy != defaultImagePullPolicy(image) ||
		container.TerminationMessagePath != corev1.TerminationMessagePathDefault ||
		container.TerminationMessagePolicy != corev1.TerminationMessageReadFile {
		t.Fatalf("Container API defaults are incomplete: %#v", container)
	}
}

func TestRuntimeReadyAgentAvailability(t *testing.T) {
	tests := []struct {
		name     string
		mutate   func(*appsv1.DaemonSet)
		wantText string
	}{
		{
			name: "zero desired",
			mutate: func(agents *appsv1.DaemonSet) {
				agents.Status = appsv1.DaemonSetStatus{ObservedGeneration: agents.Generation}
			},
			wantText: "no desired pods",
		},
		{
			name: "partial",
			mutate: func(agents *appsv1.DaemonSet) {
				agents.Status.NumberAvailable = 1
				agents.Status.NumberUnavailable = 1
			},
			wantText: "not fully available",
		},
		{
			name: "old generation",
			mutate: func(agents *appsv1.DaemonSet) {
				agents.Status.ObservedGeneration = agents.Generation - 1
			},
			wantText: "current generation",
		},
		{
			name:     "fully available",
			wantText: "runtime is available",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			installation := testKubeNeuron()
			claim, deployment, agents := readyRuntimeObjects(installation)
			if tt.mutate != nil {
				tt.mutate(agents)
			}
			ready, message, err := runtimeReadyForObjects(t, installation, claim, deployment, agents)
			if err != nil {
				t.Fatalf("runtimeReady() error = %v", err)
			}
			wantReady := tt.name == "fully available"
			if ready != wantReady || !strings.Contains(message, tt.wantText) {
				t.Fatalf("runtimeReady() = (%v, %q), want ready=%v and message containing %q", ready, message, wantReady, tt.wantText)
			}
		})
	}
}

func TestRuntimeReadyRejectsStaleDeploymentAndPVCState(t *testing.T) {
	tests := []struct {
		name     string
		mutate   func(*corev1.PersistentVolumeClaim, *appsv1.Deployment)
		wantText string
	}{
		{
			name: "pending claim",
			mutate: func(claim *corev1.PersistentVolumeClaim, _ *appsv1.Deployment) {
				claim.Status.Phase = corev1.ClaimPending
			},
			wantText: "not Bound",
		},
		{
			name: "resize capacity pending",
			mutate: func(claim *corev1.PersistentVolumeClaim, _ *appsv1.Deployment) {
				claim.Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse("10Gi")
			},
			wantText: "resize is not complete",
		},
		{
			name: "resize condition active",
			mutate: func(claim *corev1.PersistentVolumeClaim, _ *appsv1.Deployment) {
				claim.Status.Conditions = []corev1.PersistentVolumeClaimCondition{{
					Type:   corev1.PersistentVolumeClaimResizing,
					Status: corev1.ConditionTrue,
				}}
			},
			wantText: "active Resizing condition",
		},
		{
			name: "allocated resize status",
			mutate: func(claim *corev1.PersistentVolumeClaim, _ *appsv1.Deployment) {
				claim.Status.AllocatedResourceStatuses = map[corev1.ResourceName]corev1.ClaimResourceStatus{
					corev1.ResourceStorage: corev1.PersistentVolumeClaimNodeResizePending,
				}
			},
			wantText: "resize status is NodeResizePending",
		},
		{
			name: "deployment old generation",
			mutate: func(_ *corev1.PersistentVolumeClaim, deployment *appsv1.Deployment) {
				deployment.Status.ObservedGeneration = deployment.Generation - 1
			},
			wantText: "current generation",
		},
		{
			name: "deployment old replica",
			mutate: func(_ *corev1.PersistentVolumeClaim, deployment *appsv1.Deployment) {
				deployment.Status.UpdatedReplicas = 0
			},
			wantText: "not fully available",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			installation := testKubeNeuron()
			claim, deployment, agents := readyRuntimeObjects(installation)
			tt.mutate(claim, deployment)
			ready, message, err := runtimeReadyForObjects(t, installation, claim, deployment, agents)
			if err != nil {
				t.Fatalf("runtimeReady() error = %v", err)
			}
			if ready || !strings.Contains(message, tt.wantText) {
				t.Fatalf("runtimeReady() = (%v, %q), want not ready and message containing %q", ready, message, tt.wantText)
			}
		})
	}
}

func readyRuntimeObjects(installation *kubeneuronv1alpha1.KubeNeuron) (*corev1.PersistentVolumeClaim, *appsv1.Deployment, *appsv1.DaemonSet) {
	installation.UID = types.UID("fleet-uid")
	owner := *metav1.NewControllerRef(installation, kubeneuronv1alpha1.GroupVersion.WithKind("KubeNeuron"))
	storage := resource.MustParse(defaultSQLiteStorageSize)
	replicas := int32(1)
	claim := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:            installation.Name + "-controller-state",
			Namespace:       installation.Spec.Namespace,
			OwnerReferences: []metav1.OwnerReference{owner},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{
				corev1.ResourceStorage: storage,
			}},
		},
		Status: corev1.PersistentVolumeClaimStatus{
			Phase: corev1.ClaimBound,
			Capacity: corev1.ResourceList{
				corev1.ResourceStorage: storage,
			},
		},
	}
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:            installation.Name + "-controller",
			Namespace:       installation.Spec.Namespace,
			Generation:      2,
			OwnerReferences: []metav1.OwnerReference{owner},
		},
		Spec: appsv1.DeploymentSpec{Replicas: &replicas},
		Status: appsv1.DeploymentStatus{
			ObservedGeneration:  2,
			Replicas:            1,
			UpdatedReplicas:     1,
			AvailableReplicas:   1,
			UnavailableReplicas: 0,
		},
	}
	agents := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:            installation.Name + "-agent",
			Namespace:       installation.Spec.Namespace,
			Generation:      2,
			OwnerReferences: []metav1.OwnerReference{owner},
		},
		Status: appsv1.DaemonSetStatus{
			ObservedGeneration:     2,
			DesiredNumberScheduled: 2,
			CurrentNumberScheduled: 2,
			UpdatedNumberScheduled: 2,
			NumberAvailable:        2,
		},
	}
	return claim, deployment, agents
}

func runtimeReadyForObjects(
	t *testing.T,
	installation *kubeneuronv1alpha1.KubeNeuron,
	claim *corev1.PersistentVolumeClaim,
	deployment *appsv1.Deployment,
	agents *appsv1.DaemonSet,
) (bool, string, error) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(claim, deployment, agents).
		WithObjects(claim, deployment, agents).
		Build()
	reconciler := &KubeNeuronReconciler{Client: fakeClient, Scheme: scheme}
	return reconciler.runtimeReady(context.Background(), installation)
}

func reconcileConfiguration(installation *kubeneuronv1alpha1.KubeNeuron) (*kubeneuronv1alpha1.GPUPlaybook, *kubeneuronv1alpha1.GPURemediationPolicy) {
	playbook := &kubeneuronv1alpha1.GPUPlaybook{
		ObjectMeta: metav1.ObjectMeta{Name: "observe"},
		Spec: kubeneuronv1alpha1.GPUPlaybookSpec{
			KubeNeuronRef: installation.Name,
			Target:        kubeneuronv1alpha1.PlaybookTargetGPU,
			Steps: []kubeneuronv1alpha1.PlaybookStep{{
				Name:   "observe",
				Action: kubeneuronv1alpha1.ActionObserve,
			}},
		},
	}
	policy := &kubeneuronv1alpha1.GPURemediationPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "observe"},
		Spec: kubeneuronv1alpha1.GPURemediationPolicySpec{
			KubeNeuronRef: installation.Name,
			Match:         kubeneuronv1alpha1.SignalMatch{Class: "test"},
			PlaybookRef:   playbook.Name,
		},
	}
	return playbook, policy
}

func assertReconcileFailureStatus(
	t *testing.T,
	ctx context.Context,
	kubeClient client.Client,
	name string,
	generation int64,
	wantMessage string,
) {
	t.Helper()
	var installation kubeneuronv1alpha1.KubeNeuron
	if err := kubeClient.Get(ctx, client.ObjectKey{Name: name}, &installation); err != nil {
		t.Fatal(err)
	}
	ready := meta.FindStatusCondition(installation.Status.Conditions, "Ready")
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != "ReconciliationFailed" {
		t.Fatalf("Ready condition = %#v, want ReconciliationFailed/False", ready)
	}
	if ready.ObservedGeneration != generation || installation.Status.ObservedGeneration != generation {
		t.Fatalf(
			"observed generations = condition %d/status %d, want %d",
			ready.ObservedGeneration,
			installation.Status.ObservedGeneration,
			generation,
		)
	}
	if !strings.Contains(ready.Message, wantMessage) {
		t.Fatalf("Ready message = %q, want text %q", ready.Message, wantMessage)
	}
}

type listFailingClient struct {
	client.Client
	err error
}

func (c *listFailingClient) List(_ context.Context, _ client.ObjectList, _ ...client.ListOption) error {
	return c.err
}

func newOperatorScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		corev1.AddToScheme,
		appsv1.AddToScheme,
		authorizationv1.AddToScheme,
		policyv1.AddToScheme,
		rbacv1.AddToScheme,
		networkingv1.AddToScheme,
		kubeneuronv1alpha1.AddToScheme,
	} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	return scheme
}

func findVolume(volumes []corev1.Volume, name string) *corev1.Volume {
	for i := range volumes {
		if volumes[i].Name == name {
			return &volumes[i]
		}
	}
	return nil
}

// A transient optimistic-concurrency conflict must requeue silently: no
// reconciler error (slow clusters would flood the error stream and trip
// log-based test gates) and no failure status churn on the installation.
func TestReconcileRequeuesSilentlyOnUpdateConflict(t *testing.T) {
	ctx := context.Background()
	scheme := newOperatorScheme(t)
	installation := testKubeNeuron()
	installation.UID = types.UID("fleet-uid")
	playbook, policy := reconcileConfiguration(installation)
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: installation.Spec.Namespace}}

	conflicts := 0
	armed := false
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(
			&kubeneuronv1alpha1.KubeNeuron{},
			&kubeneuronv1alpha1.GPUPlaybook{},
			&kubeneuronv1alpha1.GPURemediationPolicy{},
			&appsv1.Deployment{},
			&appsv1.DaemonSet{},
		).
		WithObjects(installation, namespace, playbook, policy).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if _, isDeployment := obj.(*appsv1.Deployment); isDeployment && armed {
					conflicts++
					return apierrors.NewConflict(
						appsv1.Resource("deployments"), obj.GetName(),
						fmt.Errorf("the object has been modified"))
				}
				return c.Update(ctx, obj, opts...)
			},
		}).
		Build()
	reconciler := &KubeNeuronReconciler{Client: fakeClient, Scheme: scheme}
	request := ctrl.Request{NamespacedName: types.NamespacedName{Name: installation.Name}}

	// First pass creates everything.
	if _, err := reconciler.Reconcile(ctx, request); err != nil {
		t.Fatalf("first Reconcile() error = %v", err)
	}
	// Drift the managed Deployment so the next pass takes the update branch,
	// then arm the injected conflict for exactly that update.
	var drifted appsv1.Deployment
	deploymentKey := client.ObjectKey{Name: installation.Name + "-controller", Namespace: installation.Spec.Namespace}
	if err := fakeClient.Get(ctx, deploymentKey, &drifted); err != nil {
		t.Fatal(err)
	}
	drifted.Spec.Template.Annotations["kubeneuron.io/config-digest"] = "drifted"
	if err := fakeClient.Update(ctx, &drifted); err != nil {
		t.Fatal(err)
	}
	armed = true
	result, err := reconciler.Reconcile(ctx, request)
	if conflicts == 0 {
		t.Fatal("expected the reconciler to attempt the conflicting Deployment update")
	}
	if err != nil {
		t.Fatalf("conflict must not surface as a reconciler error, got %v", err)
	}
	if result.RequeueAfter <= 0 {
		t.Fatalf("conflict must requeue, got %+v", result)
	}

	var current kubeneuronv1alpha1.KubeNeuron
	if err := fakeClient.Get(ctx, request.NamespacedName, &current); err != nil {
		t.Fatal(err)
	}
	for _, condition := range current.Status.Conditions {
		if condition.Type == "Ready" && condition.Reason == "ReconcileFailed" {
			t.Fatalf("transient conflict flipped Ready to ReconcileFailed: %+v", condition)
		}
	}
}

func TestReconcileOperatorPermissionForReboot(t *testing.T) {
	ctx := context.Background()
	scheme := newOperatorScheme(t)
	root := testKubeNeuron()
	root.UID = "fleet-uid"
	root.Spec.Safety.NodeLevelActions = true
	policies, books := testPolicyFixture()
	book := &books[0]
	book.Spec.Target = kubeneuronv1alpha1.PlaybookTargetNode
	book.Spec.Steps[0].Action = kubeneuronv1alpha1.ActionReboot
	book.Spec.Steps[0].Approval = kubeneuronv1alpha1.ApprovalRequired
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: root.Spec.Namespace}}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(root, book, &policies[0], &appsv1.Deployment{}, &appsv1.DaemonSet{}).
		WithObjects(root, book, &policies[0], ns).Build()
	r := &KubeNeuronReconciler{Client: c, Scheme: scheme}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(root)}
	for _, tc := range []struct {
		operator, installation bool
		reason                 string
	}{{false, true, "OperatorPermissionRequired"}, {true, true, ""}, {true, false, "InstallationOptInRequired"}, {false, false, "InstallationOptInRequired"}} {
		var requested kubeneuronv1alpha1.KubeNeuron
		if err := c.Get(ctx, req.NamespacedName, &requested); err != nil {
			t.Fatal(err)
		}
		requested.Spec.Safety.NodeLevelActions = tc.installation
		if err := c.Update(ctx, &requested); err != nil {
			t.Fatal(err)
		}
		allowed := tc.operator && tc.installation
		r.AllowNodeLevelActions = tc.operator
		if _, err := r.Reconcile(ctx, req); err != nil {
			t.Fatal(err)
		}
		var current kubeneuronv1alpha1.KubeNeuron
		if err := c.Get(ctx, req.NamespacedName, &current); err != nil {
			t.Fatal(err)
		}
		kernelLog := meta.FindStatusCondition(current.Status.Conditions, "KernelLogSource")
		// Unknown either way: /dev/kmsg with node-level actions, the journal
		// (on by default) without.
		wantKernelLog, wantReason := metav1.ConditionUnknown, "JournalAccessUnverified"
		if allowed {
			wantReason = "KernelLogAccessUnverified"
		}
		if kernelLog == nil || kernelLog.Status != wantKernelLog || kernelLog.Reason != wantReason || kernelLog.ObservedGeneration != current.Generation {
			t.Fatalf("permission %v: kernel log condition = %+v", allowed, kernelLog)
		}
		denial := meta.FindStatusCondition(current.Status.Conditions, "NodeLevelActionsAllowed")
		if current.Spec.Safety.NodeLevelActions != tc.installation || (denial != nil) == allowed || (denial != nil && denial.Reason != tc.reason) {
			t.Fatalf("operator permission %v: unexpected installation status %#v", allowed, denial)
		}
		var agents appsv1.DaemonSet
		if err := c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: root.Name + "-agent"}, &agents); err != nil {
			t.Fatal(err)
		}
		pod := agents.Spec.Template.Spec
		security := pod.Containers[0].SecurityContext
		if pod.HostPID != allowed || pod.HostNetwork || pod.HostIPC || security.Privileged == nil || *security.Privileged != allowed {
			t.Fatalf("permission %v: unexpected namespace or privilege settings", allowed)
		}
		if !allowed {
			if security.AllowPrivilegeEscalation == nil || *security.AllowPrivilegeEscalation ||
				security.ReadOnlyRootFilesystem == nil || !*security.ReadOnlyRootFilesystem ||
				security.SeccompProfile == nil || security.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault ||
				security.Capabilities == nil || len(security.Capabilities.Add) != 0 ||
				len(security.Capabilities.Drop) != 1 || security.Capabilities.Drop[0] != "ALL" {
				t.Fatalf("unexpected observation security context: %+v", security)
			}
			stateVolumes := 0
			for _, v := range pod.Volumes {
				if v.HostPath != nil {
					if v.Name != "state" || v.HostPath.Path != "/var/lib/kube-neuron" {
						t.Fatalf("unexpected host volume %s: %s", v.Name, v.HostPath.Path)
					}
					stateVolumes++
				}
			}
			if stateVolumes != 1 {
				t.Fatalf("expected one persistent state volume, got %d", stateVolumes)
			}
		}
		if got := strings.Contains(strings.Join(agents.Spec.Template.Spec.Containers[0].Args, " "), "--enable-node-level-actions"); got != allowed {
			t.Fatalf("operator permission %v: agent enabled = %v", allowed, got)
		}
	}
}

// The kernel log condition informs; an agent without the host kernel log is
// a supported install, so it never holds Ready.
func TestKernelLogSourceNamesTheJournalSwitch(t *testing.T) {
	ctx := context.Background()
	scheme := newOperatorScheme(t)
	root := testKubeNeuron()
	root.Spec.Safety.NodeLevelActions = false
	root.Spec.Agent.KernelLog = &kubeneuronv1alpha1.AgentKernelLogSpec{Journal: &kubeneuronv1alpha1.AgentJournalSpec{Enabled: new(bool)}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(root).WithObjects(root).Build()
	r := &KubeNeuronReconciler{Client: c, Scheme: scheme}
	var installation kubeneuronv1alpha1.KubeNeuron
	if err := c.Get(ctx, client.ObjectKeyFromObject(root), &installation); err != nil {
		t.Fatal(err)
	}
	if err := r.updateStatus(ctx, &installation, &Snapshot{Digest: "d"}, nil, true, ""); err != nil {
		t.Fatal(err)
	}
	kernelLog := meta.FindStatusCondition(installation.Status.Conditions, "KernelLogSource")
	if kernelLog == nil || kernelLog.Status != metav1.ConditionFalse || kernelLog.Reason != "KernelLogDisabled" ||
		!strings.Contains(kernelLog.Message, "spec.agent.kernelLog.journal.enabled is false") {
		t.Fatalf("kernel log condition = %+v", kernelLog)
	}
}

func TestKernelLogSourceDoesNotHoldReady(t *testing.T) {
	ctx := context.Background()
	scheme := newOperatorScheme(t)
	for _, nodeLevel := range []bool{false, true} {
		root := testKubeNeuron()
		root.Spec.Safety.NodeLevelActions = nodeLevel
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(root).WithObjects(root).Build()
		r := &KubeNeuronReconciler{Client: c, Scheme: scheme}
		var installation kubeneuronv1alpha1.KubeNeuron
		if err := c.Get(ctx, client.ObjectKeyFromObject(root), &installation); err != nil {
			t.Fatal(err)
		}
		if err := r.updateStatus(ctx, &installation, &Snapshot{Digest: "d"}, nil, true, ""); err != nil {
			t.Fatal(err)
		}
		kernelLog := meta.FindStatusCondition(installation.Status.Conditions, "KernelLogSource")
		ready := meta.FindStatusCondition(installation.Status.Conditions, "Ready")
		if kernelLog == nil || kernelLog.Status == metav1.ConditionTrue {
			t.Fatalf("node-level %v: kernel log condition %+v, want not true", nodeLevel, kernelLog)
		}
		if ready == nil || ready.Status != metav1.ConditionTrue {
			t.Fatalf("node-level %v: kernel log %s held Ready: %+v", nodeLevel, kernelLog.Status, ready)
		}
	}
}

// On Kubernetes 1.29 the API refuses every write to a stored object that
// breaks a newer admission rule, its status write included. Such an object
// must not hold back TLS renewal or the rollout of an installation whose
// configuration compiles; the refusal is still reported and returned.
func TestReconcileGoesOnPastARefusedChildStatusWrite(t *testing.T) {
	ctx := context.Background()
	scheme := newOperatorScheme(t)
	installation := testKubeNeuron()
	installation.Spec.TLS.Issuer = kubeneuronv1alpha1.TLSIssuerOperator
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: installation.Spec.Namespace}}
	playbook, policy := reconcileConfiguration(installation)
	refusal := errors.New("admission refused the write")
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(
			&kubeneuronv1alpha1.KubeNeuron{},
			&kubeneuronv1alpha1.GPUPlaybook{},
			&kubeneuronv1alpha1.GPURemediationPolicy{},
			&appsv1.Deployment{},
			&appsv1.DaemonSet{},
		).
		WithObjects(installation, namespace, playbook, policy).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subResource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if _, ok := obj.(*kubeneuronv1alpha1.GPUPlaybook); ok {
					return refusal
				}
				return c.SubResource(subResource).Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()
	reconciler := &KubeNeuronReconciler{Client: fakeClient, Scheme: scheme}

	_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: installation.Name}})
	if !errors.Is(err, refusal) {
		t.Fatalf("Reconcile() error = %v, want the refused status write returned", err)
	}

	var runtimeConfig corev1.ConfigMap
	if err := fakeClient.Get(ctx, client.ObjectKey{Name: installation.Name + RuntimeConfigSuffix, Namespace: installation.Spec.Namespace}, &runtimeConfig); err != nil {
		t.Fatalf("runtime ConfigMap must be written past a refused child status write: %v", err)
	}
	for _, name := range []string{
		"fleet-controller-server-ca", "fleet-agent-client-ca",
		"fleet-controller-tls", "fleet-agent-tls",
	} {
		var secret corev1.Secret
		if err := fakeClient.Get(ctx, client.ObjectKey{Name: name, Namespace: installation.Spec.Namespace}, &secret); err != nil {
			t.Fatalf("PKI Secret %s must be issued past a refused child status write: %v", name, err)
		}
	}
	var deployments appsv1.DeploymentList
	if err := fakeClient.List(ctx, &deployments, client.InNamespace(installation.Spec.Namespace)); err != nil || len(deployments.Items) == 0 {
		t.Fatalf("controller Deployment must be rolled past a refused child status write: %v, %d", err, len(deployments.Items))
	}
	var actual kubeneuronv1alpha1.KubeNeuron
	if err := fakeClient.Get(ctx, client.ObjectKey{Name: installation.Name}, &actual); err != nil {
		t.Fatal(err)
	}
	ready := meta.FindStatusCondition(actual.Status.Conditions, "Ready")
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != "ReconciliationFailed" {
		t.Fatalf("root Ready = %#v, want ReconciliationFailed for the refused child status write", ready)
	}
}

// A later step that fails after a refused child status write reports its own
// error; the refusal is joined to it, not put in its place.
func TestReconcileReportsALaterStepPastARefusedChildStatusWrite(t *testing.T) {
	ctx := context.Background()
	scheme := newOperatorScheme(t)
	installation := testKubeNeuron()
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: installation.Spec.Namespace}}
	playbook, policy := reconcileConfiguration(installation)
	refusal := errors.New("admission refused the write")
	createErr := errors.New("ConfigMap create failed")
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(
			&kubeneuronv1alpha1.KubeNeuron{},
			&kubeneuronv1alpha1.GPUPlaybook{},
			&kubeneuronv1alpha1.GPURemediationPolicy{},
		).
		WithObjects(installation, namespace, playbook, policy).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subResource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if _, ok := obj.(*kubeneuronv1alpha1.GPUPlaybook); ok {
					return refusal
				}
				return c.SubResource(subResource).Patch(ctx, obj, patch, opts...)
			},
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*corev1.ConfigMap); ok {
					return createErr
				}
				return c.Create(ctx, obj, opts...)
			},
		}).
		Build()
	reconciler := &KubeNeuronReconciler{Client: fakeClient, Scheme: scheme}

	_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: installation.Name}})
	if !errors.Is(err, createErr) || !errors.Is(err, refusal) {
		t.Fatalf("Reconcile() error = %v, want both the failed step and the refused status write", err)
	}
	var actual kubeneuronv1alpha1.KubeNeuron
	if err := fakeClient.Get(ctx, client.ObjectKey{Name: installation.Name}, &actual); err != nil {
		t.Fatal(err)
	}
	ready := meta.FindStatusCondition(actual.Status.Conditions, "Ready")
	if ready == nil || !strings.Contains(ready.Message, "ConfigMap") {
		t.Fatalf("root Ready = %#v, want the failed ConfigMap step named", ready)
	}
}
