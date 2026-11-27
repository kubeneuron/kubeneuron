// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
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

// The operator may bind the controller's cluster roles, by name, and make,
// read and change cluster role bindings, and nothing more on either: it may
// not make, change or delete a cluster role, bind any other, or list, watch
// or delete a binding.
func TestOperatorMayOnlyBindTheControllerClusterRoles(t *testing.T) {
	const group = "rbac.authorization.k8s.io"
	installation := testKubeNeuron()
	rbac := loadOperatorRBAC(t, []string{installation.Spec.Namespace}, nil)
	for _, namespace := range []string{"", installation.Spec.Namespace} {
		for _, role := range controllerClusterRoles {
			if !rbac.allows(namespace, group, "clusterroles", "bind", role.name()) {
				t.Errorf("in %q the operator may not bind %s", namespace, role.name())
			}
			for _, verb := range []string{"get", "list", "watch", "create", "update", "patch", "delete", "escalate"} {
				if rbac.allows(namespace, group, "clusterroles", verb, role.name()) {
					t.Errorf("in %q the operator may %s the cluster role %s", namespace, verb, role.name())
				}
			}
		}
		for _, other := range []string{"", "cluster-admin", "admin", "edit", "view", "fleet-controller", "kubeneuron-controller", "kubeneuron-operator"} {
			for _, verb := range []string{"bind", "escalate", "create", "update", "patch", "delete"} {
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
			if rbac.allows(namespace, group, "clusterrolebindings", verb, "") || rbac.allows(namespace, group, "clusterrolebindings", verb, "fleet-controller-base") {
				t.Errorf("in %q the operator may %s cluster role bindings", namespace, verb)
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
	api := fake.NewClientBuilder().WithScheme(scheme).WithObjects(plain.DeepCopy(), wide.DeepCopy()).Build()
	reconciler := &KubeNeuronReconciler{Client: api, Scheme: scheme}
	reconcile := func() {
		t.Helper()
		for _, installation := range []*kubeneuronv1alpha1.KubeNeuron{plain, wide} {
			if err := reconciler.ensureControllerAccess(ctx, installation); err != nil {
				t.Fatalf("ensureControllerAccess(%s) error = %v", installation.Name, err)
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

// LegacyControllerRole is set while the cluster role binding <name>-controller
// that an earlier operator made for the installation exists, with a Warning
// Event when it is first set, and goes once the binding is gone. A binding of
// that name that is not the installation's is not taken for the earlier
// release's.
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
	condition := func() *metav1.Condition {
		t.Helper()
		var current kubeneuronv1alpha1.KubeNeuron
		if err := api.Get(ctx, client.ObjectKey{Name: installation.Name}, &current); err != nil {
			t.Fatal(err)
		}
		if err := reconciler.setLegacyControllerRole(ctx, &current); err != nil {
			t.Fatalf("setLegacyControllerRole() error = %v", err)
		}
		if err := api.Get(ctx, client.ObjectKey{Name: installation.Name}, &current); err != nil {
			t.Fatal(err)
		}
		return meta.FindStatusCondition(current.Status.Conditions, legacyControllerRoleCondition)
	}

	message := legacyControllerRoleMessage("fleet-controller")
	for range 2 {
		got := condition()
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

	if err := api.Delete(ctx, earlier.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	if got := condition(); got != nil {
		t.Fatalf("%s stays without the binding: %+v", legacyControllerRoleCondition, got)
	}
	foreign := earlier.DeepCopy()
	foreign.OwnerReferences = nil
	if err := api.Create(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	if got := condition(); got != nil {
		t.Fatalf("%s for a binding that is not the installation's: %+v", legacyControllerRoleCondition, got)
	}
	if len(recorder.Events) != 0 {
		t.Fatalf("%d more events", len(recorder.Events))
	}
}
