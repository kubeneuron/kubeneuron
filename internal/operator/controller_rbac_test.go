// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	sigsyaml "sigs.k8s.io/yaml"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
)

// controllerClusterRules are the rules an installation's controller holds in
// the whole cluster: those of the cluster roles the operator binds it to, in
// their order.
func controllerClusterRules(installation *kubeneuronv1alpha1.KubeNeuron) []rbacv1.PolicyRule {
	var rules []rbacv1.PolicyRule
	for _, role := range controllerClusterRoles {
		if role.needed(installation) {
			rules = append(rules, role.rules...)
		}
	}
	return rules
}

func controllerClusterRoleNamed(t *testing.T, suffix string) controllerClusterRole {
	t.Helper()
	for _, role := range controllerClusterRoles {
		if role.suffix == suffix {
			return role
		}
	}
	t.Fatalf("no controller cluster role %q", suffix)
	return controllerClusterRole{}
}

// staticControllerClusterRoles are the controller's cluster roles as the
// install manifest makes them.
func staticControllerClusterRoles(t *testing.T) []*rbacv1.ClusterRole {
	t.Helper()
	data, err := os.ReadFile("../../config/rbac/controller_roles.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var roles []*rbacv1.ClusterRole
	for _, doc := range strings.Split(string(data), "\n---\n") {
		role := &rbacv1.ClusterRole{}
		if err := sigsyaml.UnmarshalStrict([]byte(doc), role); err != nil {
			t.Fatalf("config/rbac/controller_roles.yaml: %v", err)
		}
		roles = append(roles, role)
	}
	return roles
}

// The controller's cluster roles that come with the install manifest, and
// with the chart (TestHelmRolesMirrorStaticRBAC), are the ones the operator
// binds: the same names, in the same order, each with the same rules. No name
// ends in -controller, as the cluster role an earlier operator made for an
// installation does.
func TestStaticControllerClusterRolesAreTheOperators(t *testing.T) {
	roles := staticControllerClusterRoles(t)
	if len(roles) != len(controllerClusterRoles) {
		t.Fatalf("config/rbac/controller_roles.yaml has %d cluster roles, want %d", len(roles), len(controllerClusterRoles))
	}
	for i, role := range roles {
		want := controllerClusterRoles[i]
		if role.Kind != "ClusterRole" || role.Name != want.name() {
			t.Errorf("document %d is %s %s, want ClusterRole %s", i, role.Kind, role.Name, want.name())
		}
		if !reflect.DeepEqual(role.Rules, want.rules) {
			t.Errorf("%s rules differ from the operator's\nyaml: %#v\ngo:   %#v", role.Name, role.Rules, want.rules)
		}
		if role.AggregationRule != nil {
			t.Errorf("%s aggregates other cluster roles", role.Name)
		}
		if role.Labels["app.kubernetes.io/name"] != "kube-neuron" || role.Labels["app.kubernetes.io/component"] != "controller" {
			t.Errorf("%s labels = %v", role.Name, role.Labels)
		}
		if strings.HasSuffix(role.Name, "-controller") {
			t.Errorf("%s ends in -controller", role.Name)
		}
	}
	kustomization, err := os.ReadFile("../../config/rbac/kustomization.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(kustomization), "\n  - controller_roles.yaml\n") {
		t.Error("config/rbac/kustomization.yaml does not make the controller's cluster roles")
	}
}

// The operator may read and bind the controller's cluster roles, by name, and
// make, read and change cluster role bindings, and nothing more on either: it
// may not make, change or delete a cluster role, read or bind any other, or
// list, watch or delete a binding. So it cannot delete the cluster role and
// binding fleet-controller that an earlier operator made.
func TestOperatorMayOnlyReadAndBindTheControllerClusterRoles(t *testing.T) {
	const group = "rbac.authorization.k8s.io"
	installation := testKubeNeuron()
	rbac := loadOperatorRBAC(t, []string{installation.Spec.Namespace}, nil)
	for _, namespace := range []string{"", installation.Spec.Namespace} {
		for _, role := range controllerClusterRoles {
			for _, verb := range []string{"get", "bind"} {
				if !rbac.allows(namespace, group, "clusterroles", verb, role.name()) {
					t.Errorf("in %q the operator may not %s %s", namespace, verb, role.name())
				}
			}
			for _, verb := range []string{"list", "watch", "create", "update", "patch", "delete", "escalate"} {
				if rbac.allows(namespace, group, "clusterroles", verb, role.name()) {
					t.Errorf("in %q the operator may %s the cluster role %s", namespace, verb, role.name())
				}
			}
		}
		for _, other := range []string{"", "cluster-admin", "admin", "edit", "view", "fleet-controller", "kubeneuron-controller", "kubeneuron-operator"} {
			for _, verb := range []string{"get", "list", "watch", "bind", "escalate", "create", "update", "patch", "delete", "deletecollection"} {
				if rbac.allows(namespace, group, "clusterroles", verb, other) {
					t.Errorf("in %q the operator may %s the cluster role %q", namespace, verb, other)
				}
			}
		}
		for _, verb := range []string{"create", "get", "update"} {
			if !rbac.allows(namespace, group, "clusterrolebindings", verb, "fleet-controller-base") {
				t.Errorf("in %q the operator may not %s a cluster role binding", namespace, verb)
			}
		}
		for _, verb := range []string{"list", "watch", "patch", "delete", "deletecollection"} {
			for _, name := range []string{"", "fleet-controller-base", "fleet-controller"} {
				if rbac.allows(namespace, group, "clusterrolebindings", verb, name) {
					t.Errorf("in %q the operator may %s the cluster role binding %q", namespace, verb, name)
				}
			}
		}
	}
}

// Two installations share the controller's cluster roles. The operator binds
// each one's controller to the base role and to the role of each feature its
// own installation enables, with bindings <name>-controller-<suffix> of its
// own, and gives it its Role in its own namespace. A binding to a role the
// installation stops needing stays, with no subject; a role it never needed
// gets no binding.
func TestControllerAccessFollowsEachInstallationsFeatures(t *testing.T) {
	ctx := context.Background()
	scheme := newOperatorScheme(t)
	plain := testKubeNeuron()
	plain.UID = "plain-uid"
	wide := everyOptIn()
	wide.Name, wide.UID, wide.Spec.Namespace = "wide", "wide-uid", "wide-system"
	wide.Spec.Safety.ImpactPreview.WorkloadContext = &kubeneuronv1alpha1.ImpactWorkloadContextSpec{BatchJobs: true}
	objects := []client.Object{plain.DeepCopy(), wide.DeepCopy()}
	for _, role := range staticControllerClusterRoles(t) {
		objects = append(objects, role)
	}
	api := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	reconciler := &KubeNeuronReconciler{Client: api, Scheme: scheme}
	reconcile := func() {
		t.Helper()
		for _, installation := range []*kubeneuronv1alpha1.KubeNeuron{plain, wide} {
			if missing, err := reconciler.ensureControllerAccess(ctx, installation); err != nil || len(missing) > 0 {
				t.Fatalf("ensureControllerAccess(%s) = %q, %v", installation.Name, missing, err)
			}
		}
	}
	check := func(installation *kubeneuronv1alpha1.KubeNeuron, bound, emptied []string) {
		t.Helper()
		account := rbacv1.Subject{Kind: "ServiceAccount", Name: installation.Name + "-controller", Namespace: installation.Spec.Namespace}
		for _, role := range controllerClusterRoles {
			var binding rbacv1.ClusterRoleBinding
			err := api.Get(ctx, client.ObjectKey{Name: installation.Name + "-controller-" + role.suffix}, &binding)
			if !slices.Contains(bound, role.suffix) && !slices.Contains(emptied, role.suffix) {
				if !apierrors.IsNotFound(err) {
					t.Errorf("%s: binding to %s = %v, %v; want none", installation.Name, role.name(), binding.Subjects, err)
				}
				continue
			}
			if err != nil {
				t.Errorf("%s: binding to %s: %v", installation.Name, role.name(), err)
				continue
			}
			if want := (rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role.name()}); binding.RoleRef != want {
				t.Errorf("%s: binding %s refers to %+v, want %+v", installation.Name, binding.Name, binding.RoleRef, want)
			}
			if !metav1.IsControlledBy(&binding, installation) {
				t.Errorf("%s: binding %s is not the installation's: %+v", installation.Name, binding.Name, binding.OwnerReferences)
			}
			want := []rbacv1.Subject{account}
			if slices.Contains(emptied, role.suffix) {
				want = nil
			}
			if !reflect.DeepEqual(binding.Subjects, want) {
				t.Errorf("%s: binding %s binds %+v, want %+v", installation.Name, binding.Name, binding.Subjects, want)
			}
		}
		var role rbacv1.Role
		if err := api.Get(ctx, client.ObjectKey{Namespace: installation.Spec.Namespace, Name: installation.Name + "-controller"}, &role); err != nil {
			t.Fatalf("%s: controller Role: %v", installation.Name, err)
		}
		if !reflect.DeepEqual(role.Rules, controllerRoleRules(installation)) {
			t.Errorf("%s: controller Role rules = %#v", installation.Name, role.Rules)
		}
		var roleBinding rbacv1.RoleBinding
		if err := api.Get(ctx, client.ObjectKey{Namespace: installation.Spec.Namespace, Name: installation.Name + "-controller"}, &roleBinding); err != nil {
			t.Fatalf("%s: controller RoleBinding: %v", installation.Name, err)
		}
		if roleBinding.RoleRef.Kind != "Role" || roleBinding.RoleRef.Name != role.Name || !reflect.DeepEqual(roleBinding.Subjects, []rbacv1.Subject{account}) {
			t.Errorf("%s: controller RoleBinding = %+v, %+v", installation.Name, roleBinding.RoleRef, roleBinding.Subjects)
		}
	}

	reconcile()
	check(plain, []string{"base"}, nil)
	check(wide, []string{"base", "checkpoint", "dra", "context-batch"}, nil)

	wide.Spec.Safety.CheckpointCoordination = nil
	wide.Spec.Safety.ImpactPreview.WorkloadContext = &kubeneuronv1alpha1.ImpactWorkloadContextSpec{}
	plain.Spec.Safety.ImpactPreview = &kubeneuronv1alpha1.ImpactPreviewSpec{Enabled: ptr.To(true), WorkloadContext: &kubeneuronv1alpha1.ImpactWorkloadContextSpec{Kueue: true}}
	reconcile()
	check(plain, []string{"base", "context-kueue"}, nil)
	check(wide, []string{"base", "dra"}, []string{"checkpoint", "context-batch"})

	wide.Spec.Safety.CheckpointCoordination = &kubeneuronv1alpha1.CheckpointCoordinationSpec{Enabled: true, Namespaces: []string{"ml"}}
	reconcile()
	check(wide, []string{"base", "checkpoint", "dra"}, []string{"context-batch"})
}

// RBAC lets the operator bind a cluster role that does not exist, as when the
// install manifest was applied only in part, and the binding then gives the
// controller nothing. ensureControllerAccess still makes the bindings, and
// returns the roles the installation needs that do not exist, and only those.
func TestEnsureControllerAccessReturnsTheMissingRoles(t *testing.T) {
	ctx := context.Background()
	scheme := newOperatorScheme(t)
	installation := everyOptIn()
	installation.UID = "fleet-uid"
	installation.Spec.Safety.ImpactPreview.WorkloadContext.KubeRay = false
	absent := []string{"kubeneuron-controller-base", "kubeneuron-controller-dra", "kubeneuron-controller-context-ray"}
	objects := []client.Object{installation.DeepCopy()}
	for _, role := range staticControllerClusterRoles(t) {
		if !slices.Contains(absent, role.Name) {
			objects = append(objects, role)
		}
	}
	api := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	reconciler := &KubeNeuronReconciler{Client: api, Scheme: scheme}
	if controllerClusterRoleNamed(t, "context-ray").needed(installation) || !controllerClusterRoleNamed(t, "dra").needed(installation) {
		t.Fatal("the installation does not need the roles this test leaves out")
	}
	missing, err := reconciler.ensureControllerAccess(ctx, installation)
	if err != nil {
		t.Fatalf("ensureControllerAccess() error = %v", err)
	}
	if want := absent[:2]; !slices.Equal(missing, want) {
		t.Fatalf("missing roles = %q, want %q", missing, want)
	}
	var binding rbacv1.ClusterRoleBinding
	if err := api.Get(ctx, client.ObjectKey{Name: "fleet-controller-base"}, &binding); err != nil || len(binding.Subjects) != 1 {
		t.Fatalf("the binding to the missing base role was not made: %+v, %v", binding.Subjects, err)
	}

	if got, want := missingControllerClusterRolesMessage(missing), "The ClusterRoles kubeneuron-controller-base and kubeneuron-controller-dra, "+
		"to which the operator binds the controller, do not exist, so the bindings give the controller nothing. They come with the install manifest "+
		"and the Helm chart: with install.sh, run it again as for an upgrade; with Helm, run helm upgrade; with the install manifest, apply it again."; got != want {
		t.Errorf("message = %q\nwant %q", got, want)
	}
	if got, want := missingControllerClusterRolesMessage(missing[:1]), "The ClusterRole kubeneuron-controller-base, "+
		"to which the operator binds the controller, does not exist, so the binding gives the controller nothing. It comes with the install manifest "+
		"and the Helm chart: with install.sh, run it again as for an upgrade; with Helm, run helm upgrade; with the install manifest, apply it again."; got != want {
		t.Errorf("message = %q\nwant %q", got, want)
	}
}

// LegacyControllerRole is set while the cluster role binding <name>-controller
// that an earlier operator made for the installation exists, with a Warning
// Event when it is first set, and goes once the binding is gone. It is not set
// while the controller is not bound to the cluster roles of this release,
// with bound false, as its message names the command that deletes the earlier
// ones. A binding of that name that is not the installation's is not taken
// for the earlier release's.
func TestLegacyControllerRoleFollowsTheEarlierBinding(t *testing.T) {
	ctx := context.Background()
	scheme := newOperatorScheme(t)
	installation := testKubeNeuron()
	installation.UID = "fleet-uid"
	installation.Generation = 3
	earlier := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "fleet-controller"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "fleet-controller"},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: "fleet-controller", Namespace: installation.Spec.Namespace}},
	}
	if err := controllerutil.SetControllerReference(installation, earlier, scheme); err != nil {
		t.Fatal(err)
	}
	api := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&kubeneuronv1alpha1.KubeNeuron{}).
		WithObjects(installation.DeepCopy(), earlier.DeepCopy()).
		Build()
	recorder := record.NewFakeRecorder(10)
	reconciler := &KubeNeuronReconciler{Client: api, Scheme: scheme, Recorder: recorder}
	condition := func(bound bool) *metav1.Condition {
		t.Helper()
		var current kubeneuronv1alpha1.KubeNeuron
		if err := api.Get(ctx, client.ObjectKey{Name: installation.Name}, &current); err != nil {
			t.Fatal(err)
		}
		if err := reconciler.setLegacyControllerRole(ctx, &current, bound); err != nil {
			t.Fatalf("setLegacyControllerRole() error = %v", err)
		}
		if err := api.Get(ctx, client.ObjectKey{Name: installation.Name}, &current); err != nil {
			t.Fatal(err)
		}
		return meta.FindStatusCondition(current.Status.Conditions, legacyControllerRoleCondition)
	}

	message := legacyControllerRoleMessage(installation)
	if !strings.HasSuffix(message, ": kubectl delete clusterrolebinding,clusterrole fleet-controller --ignore-not-found") {
		t.Fatalf("message does not end with the command: %q", message)
	}
	// install.sh deletes the two only when it runs for this installation.
	if want := "install.sh deletes them when you run it for this installation (--name fleet --namespace " +
		installation.Spec.Namespace + "); otherwise run: "; !strings.Contains(message, want) {
		t.Fatalf("message does not name the install.sh flags %q: %q", want, message)
	}
	if got := condition(false); got != nil {
		t.Fatalf("%s before the controller is bound: %+v", legacyControllerRoleCondition, got)
	}
	set := func() {
		t.Helper()
		for range 2 {
			got := condition(true)
			if got == nil || got.Status != metav1.ConditionTrue || got.Reason != "EarlierReleaseBinding" || got.Message != message || got.ObservedGeneration != 3 {
				t.Fatalf("%s = %+v", legacyControllerRoleCondition, got)
			}
		}
		if len(recorder.Events) != 1 {
			t.Fatalf("%d events, want one", len(recorder.Events))
		}
		if event := <-recorder.Events; event != "Warning "+legacyControllerRoleCondition+" "+message {
			t.Fatalf("event = %q", event)
		}
	}
	set()
	// A cluster role of this release that goes missing takes the condition
	// with it, and it comes back with the role.
	if got := condition(false); got != nil {
		t.Fatalf("%s stays while the controller is not bound: %+v", legacyControllerRoleCondition, got)
	}
	set()

	if err := api.Delete(ctx, earlier.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	if got := condition(true); got != nil {
		t.Fatalf("%s stays without the binding: %+v", legacyControllerRoleCondition, got)
	}
	foreign := earlier.DeepCopy()
	foreign.OwnerReferences = nil
	if err := api.Create(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	if got := condition(true); got != nil {
		t.Fatalf("%s for a binding that is not the installation's: %+v", legacyControllerRoleCondition, got)
	}
	if len(recorder.Events) != 0 {
		t.Fatalf("%d more events", len(recorder.Events))
	}
}

// earlierControllerRoleFixture is an installation whose controller an
// earlier operator bound with the cluster role and binding fleet-controller,
// on a fake API server that has the controller's cluster roles of this
// release except those named in absent, and an operator that reads it as the
// manager does. deleted lists each cluster role or binding the operator
// deletes.
func earlierControllerRoleFixture(t *testing.T, absent ...string) (api client.Client, operator *KubeNeuronReconciler, deleted *[]string) {
	t.Helper()
	kn := operatorIssued(testKubeNeuron())
	kn.UID = "fleet-uid"
	scheme := newOperatorScheme(t)
	earlierRole := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: "fleet-controller"},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"nodes"}, Verbs: []string{"get", "list", "watch", "patch"}}},
	}
	earlierBinding := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "fleet-controller"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "fleet-controller"},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: "fleet-controller", Namespace: kn.Spec.Namespace}},
	}
	objects := []client.Object{earlierRole, earlierBinding}
	for _, object := range objects {
		if err := controllerutil.SetControllerReference(kn, object, scheme); err != nil {
			t.Fatal(err)
		}
	}
	for _, role := range staticControllerClusterRoles(t) {
		if !slices.Contains(absent, role.Name) {
			objects = append(objects, role)
		}
	}
	api, fixture := reconcileObservabilityFixture(t, kn, objects...)
	deleted = &[]string{}
	record := func(object client.Object) {
		switch object.(type) {
		case *rbacv1.ClusterRole, *rbacv1.ClusterRoleBinding:
			*deleted = append(*deleted, fmt.Sprintf("%T %s", object, object.GetName()))
		}
	}
	recorded := interceptor.NewClient(api.(client.WithWatch), interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, object client.Object, opts ...client.DeleteOption) error {
			record(object)
			return c.Delete(ctx, object, opts...)
		},
		DeleteAllOf: func(ctx context.Context, c client.WithWatch, object client.Object, opts ...client.DeleteAllOfOption) error {
			record(object)
			return c.DeleteAllOf(ctx, object, opts...)
		},
	})
	namespaces := []string{kn.Spec.Namespace}
	live := &liveReads{reads: map[string]int{}}
	operator = &KubeNeuronReconciler{
		Client:                 newManagerClient(t, recorded, fixture.Scheme, live, namespaces, grantNamespaces),
		APIReader:              apiReader{Reader: recorded, scheme: fixture.Scheme, live: live},
		Scheme:                 fixture.Scheme,
		OperatorNamespace:      fixture.OperatorNamespace,
		InstallationNamespaces: namespaces,
		DCGMExporterNamespaces: fixture.DCGMExporterNamespaces,
	}
	return api, operator, deleted
}

// reconcileFleet runs one reconcile of fleet and returns its conditions.
func reconcileFleet(t *testing.T, api client.Client, operator *KubeNeuronReconciler) (ready, legacy *metav1.Condition) {
	t.Helper()
	result, err := operator.Reconcile(context.Background(), fleetRequest)
	if err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	// The operator reconciles the installation again by itself.
	if result.RequeueAfter <= 0 || result.RequeueAfter > settledRequeue(testKubeNeuron()) {
		t.Fatalf("RequeueAfter = %v", result.RequeueAfter)
	}
	var installation kubeneuronv1alpha1.KubeNeuron
	if err := api.Get(context.Background(), fleetRequest.NamespacedName, &installation); err != nil {
		t.Fatal(err)
	}
	return meta.FindStatusCondition(installation.Status.Conditions, "Ready"),
		meta.FindStatusCondition(installation.Status.Conditions, legacyControllerRoleCondition)
}

// The operator never deletes the cluster role and binding <name>-controller
// that an earlier operator made for an installation: config/rbac does not let
// it (TestOperatorMayOnlyReadAndBindTheControllerClusterRoles), and it does
// not try. LegacyControllerRole names the command that does. Once someone
// has run it, the next reconcile of the same operator, which it makes by
// itself, removes the condition: nothing has to start the operator again.
func TestOnlySomeoneElseDeletesTheEarlierControllerRole(t *testing.T) {
	ctx := context.Background()
	api, operator, deleted := earlierControllerRoleFixture(t)
	earlier := []client.Object{
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "fleet-controller"}},
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "fleet-controller"}},
	}
	for range 2 {
		_, legacy := reconcileFleet(t, api, operator)
		if legacy == nil || legacy.Status != metav1.ConditionTrue || legacy.Reason != "EarlierReleaseBinding" ||
			legacy.Message != legacyControllerRoleMessage(testKubeNeuron()) {
			t.Fatalf("%s = %+v", legacyControllerRoleCondition, legacy)
		}
		for _, object := range earlier {
			if err := api.Get(ctx, client.ObjectKeyFromObject(object), object); err != nil {
				t.Fatalf("%T fleet-controller: %v", object, err)
			}
		}
	}

	// Someone runs the command the condition names.
	for _, object := range earlier {
		if err := api.Delete(ctx, object); err != nil {
			t.Fatal(err)
		}
	}
	if _, legacy := reconcileFleet(t, api, operator); legacy != nil {
		t.Fatalf("%s stays after the earlier role and binding were deleted: %+v", legacyControllerRoleCondition, legacy)
	}
	if len(*deleted) > 0 {
		t.Fatalf("the operator deleted %q", *deleted)
	}
}

// While a cluster role the installation needs does not exist, Ready is False
// and names it, and LegacyControllerRole is not set: the earlier cluster role
// still gives the controller its access, and the condition's command would
// take that away. The next reconcile after the role is made again sets it.
func TestAMissingControllerRoleHoldsTheEarlierRoleCondition(t *testing.T) {
	ctx := context.Background()
	api, operator, deleted := earlierControllerRoleFixture(t, "kubeneuron-controller-base")
	ready, legacy := reconcileFleet(t, api, operator)
	if legacy != nil {
		t.Fatalf("%s while kubeneuron-controller-base does not exist: %+v", legacyControllerRoleCondition, legacy)
	}
	if want := missingControllerClusterRolesMessage([]string{"kubeneuron-controller-base"}); ready == nil ||
		ready.Status != metav1.ConditionFalse || ready.Reason != "RuntimeUnavailable" || ready.Message != want {
		t.Fatalf("Ready = %+v\nwant False, RuntimeUnavailable, %q", ready, want)
	}

	for _, role := range staticControllerClusterRoles(t) {
		if role.Name == "kubeneuron-controller-base" {
			if err := api.Create(ctx, role); err != nil {
				t.Fatal(err)
			}
		}
	}
	ready, legacy = reconcileFleet(t, api, operator)
	if legacy == nil || legacy.Status != metav1.ConditionTrue || legacy.Reason != "EarlierReleaseBinding" {
		t.Fatalf("%s = %+v", legacyControllerRoleCondition, legacy)
	}
	if ready == nil || strings.Contains(ready.Message, "kubeneuron-controller-base") {
		t.Fatalf("Ready = %+v", ready)
	}
	if len(*deleted) > 0 {
		t.Fatalf("the operator deleted %q", *deleted)
	}
}
