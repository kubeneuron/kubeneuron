// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
)

// The controller's permissions, one by one, as the operator grants them to an
// installation with every option on: the rules of its Roles and of the cluster
// roles of the install manifest it is bound to. A permission added to any of
// them fails here until this list is updated, as
// TestOperatorClusterPermissionsAreTheListedOnes does for the operator. Every
// binding the operator makes names the controller and no one else, so the
// agent and the managed observability Pods get nothing, and the agent mounts
// no ServiceAccount token.
func TestControllerPermissionsAreTheListedOnes(t *testing.T) {
	everyInstallation := []string{
		"cluster: /nodes: get list patch watch",
		"cluster: /persistentvolumeclaims: get",
		"cluster: /persistentvolumes: get",
		"cluster: /pods/eviction: create",
		"cluster: /pods: get list watch",
		"cluster: authentication.k8s.io/tokenreviews: create",
		"cluster: authorization.k8s.io/subjectaccessreviews: create",
		"cluster: batch/jobs: get",
		"cluster: jobset.x-k8s.io/jobsets: get",
		"cluster: ray.io/rayclusters: get",
		"cluster: ray.io/rayjobs: get",
		"kube-neuron-system: /configmaps fleet-inventory-summary: get patch update",
		"kube-neuron-system: /configmaps fleet-runtime: get",
		"kube-neuron-system: /serviceaccounts fleet-agent,fleet-controller: get",
		"kube-neuron-system: /serviceaccounts: list watch",
		"kube-neuron-system: apps/daemonsets fleet-agent,fleet-agent-detect,fleet-agent-detect-journal-run,fleet-agent-detect-journal-var: get",
		"kube-neuron-system: apps/daemonsets: list watch",
		"kube-neuron-system: coordination.k8s.io/leases fleet-controller: get update",
		"kube-neuron-system: coordination.k8s.io/leases: create",
	}
	options := []string{
		// spec.safety.checkpointCoordination
		"cluster: /pods: patch",
		// DRA in spec.safety.topologyClassifier or spec.safety.acceleratorHealth
		"cluster: resource.k8s.io/resourceslices: get list watch",
		// spec.safety.impactPreview.workloadContext
		"cluster: batch/jobs: get list watch",
		"cluster: kueue.x-k8s.io/clusterqueues: get list watch",
		"cluster: kueue.x-k8s.io/localqueues: get list watch",
		"cluster: kueue.x-k8s.io/workloads: get list watch",
		"cluster: ray.io/rayclusters: get list watch",
		"cluster: ray.io/rayjobs: get list watch",
	}
	for _, test := range []struct {
		cloud *kubeneuronv1alpha1.CloudSpec
		own   string
	}{
		{&kubeneuronv1alpha1.CloudSpec{Provider: "aws"}, "kube-system: /configmaps cluster-autoscaler-status: get"},
		{azureInstallation().Spec.Cloud, "default: /events: list"},
	} {
		t.Run(test.cloud.Provider, func(t *testing.T) {
			ctx := context.Background()
			kn := everyOptIn()
			kn.Spec.Cloud = test.cloud
			var objects []client.Object
			for _, role := range staticControllerClusterRoles(t) {
				objects = append(objects, role)
			}
			api, reconciler := reconcileObservabilityFixture(t, kn, objects...)
			if _, err := reconciler.Reconcile(ctx, fleetRequest); err != nil {
				t.Fatalf("Reconcile() error = %v", err)
			}
			got := controllerPermissions(t, api, kn)
			want := slices.Sorted(slices.Values(append(append(slices.Clone(everyInstallation), options...), test.own)))
			if !slices.Equal(got, want) {
				t.Errorf("the controller's permissions changed\ngot:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			var agent corev1.ServiceAccount
			if err := api.Get(ctx, client.ObjectKey{Namespace: kn.Spec.Namespace, Name: kn.Name + "-agent"}, &agent); err != nil {
				t.Fatal(err)
			}
			if agent.AutomountServiceAccountToken == nil || *agent.AutomountServiceAccountToken {
				t.Errorf("the agent's ServiceAccount mounts a token: %v", agent.AutomountServiceAccountToken)
			}
		})
	}
}

// controllerPermissions lists every rule granted to the installation's
// controller, one line per group, resource and rule, as "<namespace or
// cluster>: <group>/<resource>[ <names>]: <verbs>". It fails the test for a
// binding that names anyone else or refers to a role it cannot resolve.
func controllerPermissions(t *testing.T, api client.Client, kn *kubeneuronv1alpha1.KubeNeuron) []string {
	t.Helper()
	ctx := context.Background()
	account := rbacv1.Subject{Kind: "ServiceAccount", Name: kn.Name + "-controller", Namespace: kn.Spec.Namespace}
	clusterRoles := map[string]*rbacv1.ClusterRole{}
	for _, role := range staticControllerClusterRoles(t) {
		clusterRoles[role.Name] = role
	}
	var lines []string
	add := func(scope string, rules []rbacv1.PolicyRule) {
		for _, rule := range rules {
			names := ""
			if len(rule.ResourceNames) > 0 {
				names = " " + strings.Join(slices.Sorted(slices.Values(rule.ResourceNames)), ",")
			}
			verbs := strings.Join(slices.Sorted(slices.Values(rule.Verbs)), " ")
			for _, group := range rule.APIGroups {
				for _, resource := range rule.Resources {
					lines = append(lines, fmt.Sprintf("%s: %s/%s%s: %s", scope, group, resource, names, verbs))
				}
			}
		}
	}
	named := func(kind, name string, subjects []rbacv1.Subject) bool {
		for _, subject := range subjects {
			if subject != account {
				t.Errorf("%s %s names %+v, not the controller", kind, name, subject)
			}
		}
		return slices.Contains(subjects, account)
	}
	var clusterBindings rbacv1.ClusterRoleBindingList
	if err := api.List(ctx, &clusterBindings); err != nil {
		t.Fatal(err)
	}
	for _, binding := range clusterBindings.Items {
		if !named("ClusterRoleBinding", binding.Name, binding.Subjects) {
			continue
		}
		role, ok := clusterRoles[binding.RoleRef.Name]
		if binding.RoleRef.Kind != "ClusterRole" || !ok {
			t.Errorf("ClusterRoleBinding %s refers to %+v, not a cluster role of the install manifest", binding.Name, binding.RoleRef)
			continue
		}
		add("cluster", role.Rules)
	}
	var bindings rbacv1.RoleBindingList
	if err := api.List(ctx, &bindings); err != nil {
		t.Fatal(err)
	}
	for _, binding := range bindings.Items {
		if !named("RoleBinding", binding.Namespace+"/"+binding.Name, binding.Subjects) {
			continue
		}
		var role rbacv1.Role
		if binding.RoleRef.Kind != "Role" {
			t.Errorf("RoleBinding %s/%s refers to %+v, not a Role", binding.Namespace, binding.Name, binding.RoleRef)
			continue
		}
		if err := api.Get(ctx, client.ObjectKey{Namespace: binding.Namespace, Name: binding.RoleRef.Name}, &role); err != nil {
			t.Errorf("RoleBinding %s/%s: %v", binding.Namespace, binding.Name, err)
			continue
		}
		add(binding.Namespace, role.Rules)
	}
	slices.Sort(lines)
	return lines
}
