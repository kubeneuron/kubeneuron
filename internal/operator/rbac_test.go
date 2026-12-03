// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	sigsyaml "sigs.k8s.io/yaml"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
)

// operatorServiceAccount is the subject of the operator's bindings.
var operatorServiceAccount = rbacv1.Subject{Kind: "ServiceAccount", Name: "kubeneuron-operator", Namespace: "kube-neuron"}

// rbacDocument is a Role, ClusterRole or binding of config/rbac.
type rbacDocument struct {
	Kind     string              `json:"kind"`
	Metadata metav1.ObjectMeta   `json:"metadata"`
	Rules    []rbacv1.PolicyRule `json:"rules"`
	RoleRef  rbacv1.RoleRef      `json:"roleRef"`
	Subjects []rbacv1.Subject    `json:"subjects"`
}

func staticRBACDocuments(t *testing.T) []rbacDocument {
	t.Helper()
	files, err := filepath.Glob("../../config/rbac/*.yaml")
	if err != nil || len(files) == 0 {
		t.Fatalf("glob config/rbac: %v (%d files)", err, len(files))
	}
	var documents []rbacDocument
	for _, file := range files {
		if filepath.Base(file) == "kustomization.yaml" {
			continue
		}
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, doc := range strings.Split(string(data), "\n---\n") {
			var document rbacDocument
			if err := sigsyaml.Unmarshal([]byte(doc), &document); err != nil {
				t.Fatalf("%s: %v", file, err)
			}
			if document.Kind != "" {
				documents = append(documents, document)
			}
		}
	}
	return documents
}

// operatorRBAC is what config/rbac lets the operator do, as the API server's
// RBAC authorizer decides it. Bindings of kubeneuron-operator-namespace and
// kubeneuron-operator-dcgm-exporter stand for the ones install.sh and the
// chart make in each installation namespace and each namespace where
// dcgm-exporter runs.
type operatorRBAC struct {
	cluster    []rbacv1.PolicyRule
	namespaced map[string][]rbacv1.PolicyRule
}

func loadOperatorRBAC(t *testing.T, installationNamespaces, dcgmExporterNamespaces []string) operatorRBAC {
	t.Helper()
	documents := staticRBACDocuments(t)
	roles := map[string][]rbacv1.PolicyRule{}
	for _, document := range documents {
		switch document.Kind {
		case "ClusterRole":
			roles["ClusterRole/"+document.Metadata.Name] = document.Rules
		case "Role":
			roles["Role/"+document.Metadata.Namespace+"/"+document.Metadata.Name] = document.Rules
		}
	}
	rbac := operatorRBAC{namespaced: map[string][]rbacv1.PolicyRule{}}
	bind := func(namespace string, ref rbacv1.RoleRef) {
		key := "ClusterRole/" + ref.Name
		if ref.Kind == "Role" {
			key = "Role/" + namespace + "/" + ref.Name
		}
		rules, ok := roles[key]
		if !ok {
			t.Fatalf("config/rbac binds the missing %s", key)
		}
		if namespace == "" {
			rbac.cluster = append(rbac.cluster, rules...)
		} else {
			rbac.namespaced[namespace] = append(rbac.namespaced[namespace], rules...)
		}
	}
	for _, document := range documents {
		if !slices.Contains(document.Subjects, operatorServiceAccount) {
			continue
		}
		switch document.Kind {
		case "ClusterRoleBinding":
			bind("", document.RoleRef)
		case "RoleBinding":
			bind(document.Metadata.Namespace, document.RoleRef)
		}
	}
	for _, namespace := range installationNamespaces {
		if namespace != operatorServiceAccount.Namespace {
			bind(namespace, rbacv1.RoleRef{Kind: "ClusterRole", Name: "kubeneuron-operator-namespace"})
		}
	}
	for _, namespace := range dcgmExporterNamespaces {
		bind(namespace, rbacv1.RoleRef{Kind: "ClusterRole", Name: "kubeneuron-operator-dcgm-exporter"})
	}
	return rbac
}

// rules are the operator's rules in namespace, or cluster-wide for none.
func (o operatorRBAC) rules(namespace string) []rbacv1.PolicyRule {
	return append(slices.Clone(o.cluster), o.namespaced[namespace]...)
}

func ruleAllows(rule rbacv1.PolicyRule, group, resource, verb, name string) bool {
	match := func(values []string, value string) bool {
		return slices.Contains(values, value) || slices.Contains(values, "*")
	}
	return match(rule.APIGroups, group) && match(rule.Resources, resource) && match(rule.Verbs, verb) &&
		(len(rule.ResourceNames) == 0 || slices.Contains(rule.ResourceNames, name))
}

// allows is the decision for one request. An empty name is a request that
// names no object, such as a list or a create.
func (o operatorRBAC) allows(namespace, group, resource, verb, name string) bool {
	for _, rule := range o.rules(namespace) {
		if ruleAllows(rule, group, resource, verb, name) {
			return true
		}
	}
	return false
}

// grants reports whether the operator holds every permission of rule in
// namespace, as RBAC requires of it to create or bind a role with the rule.
func (o operatorRBAC) grants(namespace string, rule rbacv1.PolicyRule) bool {
	names := rule.ResourceNames
	if len(names) == 0 {
		names = []string{""}
	}
	for _, group := range rule.APIGroups {
		for _, resource := range rule.Resources {
			for _, verb := range rule.Verbs {
				for _, name := range names {
					if !o.allows(namespace, group, resource, verb, name) {
						return false
					}
				}
			}
		}
	}
	return true
}

// permissions lists rules one group, resource and verb at a time.
func permissions(rules []rbacv1.PolicyRule) []string {
	var listed []string
	for _, rule := range rules {
		for _, group := range rule.APIGroups {
			for _, resource := range rule.Resources {
				if group != "" {
					resource = group + "/" + resource
				}
				for _, verb := range rule.Verbs {
					permission := verb + " " + resource
					if len(rule.ResourceNames) > 0 {
						permission += " " + strings.Join(rule.ResourceNames, ",")
					}
					listed = append(listed, permission)
				}
			}
		}
	}
	sort.Strings(listed)
	return slices.Compact(listed)
}

// authorizedClient refuses, as the API server would, a request the
// operator's RBAC does not allow, and records it.
type authorizedClient struct {
	client.Client
	rbac   operatorRBAC
	denied *[]string
}

func (a authorizedClient) authorize(object runtime.Object, verb, subresource, namespace, name string) error {
	gvk, err := apiutil.GVKForObject(object, a.Scheme())
	if err != nil {
		return err
	}
	gvk.Kind = strings.TrimSuffix(gvk.Kind, "List")
	plural, _ := meta.UnsafeGuessKindToResource(gvk)
	resource := plural.Resource
	if subresource != "" {
		resource += "/" + subresource
	}
	if a.rbac.allows(namespace, gvk.Group, resource, verb, name) {
		return nil
	}
	*a.denied = append(*a.denied, fmt.Sprintf("%s %s in %q, name %q", verb, resource, namespace, name))
	return apierrors.NewForbidden(schema.GroupResource{Group: gvk.Group, Resource: resource}, name, errors.New("not allowed by config/rbac"))
}

func (a authorizedClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := a.authorize(obj, "get", "", key.Namespace, key.Name); err != nil {
		return err
	}
	return a.Client.Get(ctx, key, obj, opts...)
}

func (a authorizedClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := a.authorize(list, "list", "", (&client.ListOptions{}).ApplyOptions(opts).Namespace, ""); err != nil {
		return err
	}
	return a.Client.List(ctx, list, opts...)
}

func (a authorizedClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if err := a.authorize(obj, "create", "", obj.GetNamespace(), ""); err != nil {
		return err
	}
	// A SelfSubjectAccessReview is answered from config/rbac, as the RBAC
	// authorizer would, and not stored.
	if review, ok := obj.(*authorizationv1.SelfSubjectAccessReview); ok {
		attributes := review.Spec.ResourceAttributes
		resource := attributes.Resource
		if attributes.Subresource != "" {
			resource += "/" + attributes.Subresource
		}
		review.Status.Allowed = a.rbac.allows(attributes.Namespace, attributes.Group, resource, attributes.Verb, attributes.Name)
		return nil
	}
	return a.Client.Create(ctx, obj, opts...)
}

func (a authorizedClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if err := a.authorize(obj, "update", "", obj.GetNamespace(), obj.GetName()); err != nil {
		return err
	}
	return a.Client.Update(ctx, obj, opts...)
}

func (a authorizedClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if err := a.authorize(obj, "patch", "", obj.GetNamespace(), obj.GetName()); err != nil {
		return err
	}
	return a.Client.Patch(ctx, obj, patch, opts...)
}

func (a authorizedClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if err := a.authorize(obj, "delete", "", obj.GetNamespace(), obj.GetName()); err != nil {
		return err
	}
	return a.Client.Delete(ctx, obj, opts...)
}

func (a authorizedClient) DeleteAllOf(ctx context.Context, obj client.Object, opts ...client.DeleteAllOfOption) error {
	if err := a.authorize(obj, "deletecollection", "", (&client.DeleteAllOfOptions{}).ApplyOptions(opts).Namespace, ""); err != nil {
		return err
	}
	return a.Client.DeleteAllOf(ctx, obj, opts...)
}

func (a authorizedClient) Status() client.SubResourceWriter {
	return authorizedStatus{SubResourceWriter: a.Client.Status(), client: a}
}

type authorizedStatus struct {
	client.SubResourceWriter
	client authorizedClient
}

func (s authorizedStatus) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	if err := s.client.authorize(obj, "update", "status", obj.GetNamespace(), obj.GetName()); err != nil {
		return err
	}
	return s.SubResourceWriter.Update(ctx, obj, opts...)
}

func (s authorizedStatus) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	if err := s.client.authorize(obj, "patch", "status", obj.GetNamespace(), obj.GetName()); err != nil {
		return err
	}
	return s.SubResourceWriter.Patch(ctx, obj, patch, opts...)
}

// Everything the operator asks of the API server while it makes an
// installation with every option on, and then switches the options off
// again, is allowed by config/rbac with kubeneuron-operator-namespace bound in
// the installation namespace and kubeneuron-operator-dcgm-exporter where
// dcgm-exporter runs; so is what its informers list and watch. Every Role it
// makes is one it may grant, and every ClusterRoleBinding binds a role it may
// bind. The fake API server enforces neither, so this test stands for it.
func TestStaticRBACAllowsWhatTheOperatorDoes(t *testing.T) {
	for _, provider := range []string{"aws", "azure"} {
		t.Run(provider, func(t *testing.T) {
			ctx := context.Background()
			kn := operatorIssued(managedObservability(everyOptIn()))
			kn.Spec.Observability.Grafana = &kubeneuronv1alpha1.GrafanaSpec{Mode: kubeneuronv1alpha1.IntegrationModeManaged}
			kn.Spec.Cloud = &kubeneuronv1alpha1.CloudSpec{Provider: provider}
			objects := dcgmFixtureObjects("gpu-operator", "gpu-ng")
			// The install manifest makes the controller's cluster roles.
			for _, role := range staticControllerClusterRoles(t) {
				objects = append(objects, role)
			}
			api, fixture := reconcileObservabilityFixture(t, kn, objects...)
			namespaces := []string{kn.Spec.Namespace}
			var denied []string
			authorized := authorizedClient{Client: api, rbac: loadOperatorRBAC(t, namespaces, fixture.DCGMExporterNamespaces), denied: &denied}
			live := &liveReads{reads: map[string]int{}}
			start := func() *KubeNeuronReconciler {
				manager := newManagerClient(t, authorized, fixture.Scheme, live, namespaces, grantNamespaces)
				manager.store = api
				return &KubeNeuronReconciler{
					Client:                 manager,
					APIReader:              apiReader{Reader: authorized, scheme: fixture.Scheme, live: live},
					Scheme:                 fixture.Scheme,
					OperatorNamespace:      fixture.OperatorNamespace,
					InstallationNamespaces: namespaces,
					DCGMExporterNamespaces: fixture.DCGMExporterNamespaces,
				}
			}
			if _, err := start().Reconcile(ctx, fleetRequest); err != nil {
				t.Fatalf("Reconcile() error = %v", err)
			}
			if !scrapes(t, api, kn) {
				t.Fatal("the managed collector found no dcgm-exporter to scrape: the discovery is not checked")
			}
			checkGrants(t, api, authorized.rbac)

			// Switched off, the operator removes what it made for the options.
			var stored kubeneuronv1alpha1.KubeNeuron
			if err := api.Get(ctx, client.ObjectKeyFromObject(kn), &stored); err != nil {
				t.Fatal(err)
			}
			stored.Spec.Observability = kubeneuronv1alpha1.ObservabilitySpec{}
			stored.Spec.Cloud = nil
			if err := api.Update(ctx, &stored); err != nil {
				t.Fatal(err)
			}
			if _, err := start().Reconcile(ctx, fleetRequest); err != nil {
				t.Fatalf("Reconcile() switched off error = %v", err)
			}
			checkGrants(t, api, authorized.rbac)
			if len(denied) > 0 {
				t.Errorf("config/rbac does not allow:\n%s", strings.Join(denied, "\n"))
			}
		})
	}

	rbac := loadOperatorRBAC(t, []string{"kube-neuron-system"}, nil)
	options := CacheOptions([]string{"kube-neuron-system"}, grantNamespaces)
	scheme := newOperatorScheme(t)
	check := func(object client.Object, namespace string) {
		gvk, err := apiutil.GVKForObject(object, scheme)
		if err != nil {
			t.Fatal(err)
		}
		plural, _ := meta.UnsafeGuessKindToResource(gvk)
		for _, verb := range []string{"list", "watch"} {
			if !rbac.allows(namespace, gvk.Group, plural.Resource, verb, "") {
				t.Errorf("the informer of %s in %q cannot %s", gvk.Kind, namespace, verb)
			}
		}
	}
	for object, by := range options.ByObject {
		namespaces := by.Namespaces
		if namespaces == nil {
			namespaces = options.DefaultNamespaces
		}
		for namespace := range namespaces {
			check(object, namespace)
		}
	}
	for _, object := range append([]client.Object{&kubeneuronv1alpha1.KubeNeuron{}, &kubeneuronv1alpha1.GPUAutonomyPlan{}}, configurationObjects()...) {
		check(object, "")
	}
}

// Without its RoleBinding in kube-system the operator still reconciles an
// installation on AWS, and without the one in default an installation on
// Azure: it makes no grant for the controller there and reads nothing there,
// as its cache does not cover the namespace. CloudRecoveryAvailable says what
// that leaves of cloud recovery and how to get the RoleBinding back.
// config/rbac decides here, as in TestStaticRBACAllowsWhatTheOperatorDoes.
func TestOperatorWithoutAGrantNamespaceReconcilesTheInstallation(t *testing.T) {
	const fix = "with install.sh, run it again as for an upgrade; with Helm, run helm upgrade; with the install manifest, apply it again. " +
		"The operator notices them within a minute. To check, run: kubectl auth can-i list roles -n "
	for _, tc := range []struct {
		cloud             *kubeneuronv1alpha1.CloudSpec
		namespace, usable string
		status            metav1.ConditionStatus
		message           string
	}{
		{cloud: &kubeneuronv1alpha1.CloudSpec{Provider: "aws"}, namespace: metav1.NamespaceSystem, usable: "default", status: metav1.ConditionUnknown,
			message: "The operator cannot give the controller access to the cluster autoscaler's status in namespace kube-system: the operator does not have the permissions it needs there. " +
				"Without that access, add-first replacement on EKS is unavailable; remove-first works. The operator's Role and RoleBinding kubeneuron-operator-autoscaler-status there come with " +
				"the install manifest and the Helm chart: " + fix + "kube-system --as=system:serviceaccount:kubeneuron-operator:kubeneuron-operator"},
		{cloud: azureInstallation().Spec.Cloud, namespace: "default", usable: metav1.NamespaceSystem, status: metav1.ConditionFalse,
			message: "The operator cannot give the controller access to node events in namespace default: the operator does not have the permissions it needs there. " +
				"Without that access, KubeNeuron cannot tell whether AKS is repairing a node by itself, so it holds cloud recovery on every node. The operator's Role and RoleBinding kubeneuron-operator-node-events there come with " +
				"the install manifest and the Helm chart: " + fix + "default --as=system:serviceaccount:kubeneuron-operator:kubeneuron-operator"},
	} {
		t.Run(tc.cloud.Provider, func(t *testing.T) {
			ctx := context.Background()
			kn := operatorIssued(testKubeNeuron())
			kn.Spec.Cloud = tc.cloud
			api, fixture := reconcileObservabilityFixture(t, kn)
			namespaces := []string{kn.Spec.Namespace}
			var denied []string
			rbac := loadOperatorRBAC(t, namespaces, fixture.DCGMExporterNamespaces)
			delete(rbac.namespaced, tc.namespace)
			authorized := authorizedClient{Client: api, rbac: rbac, denied: &denied}
			live := &liveReads{reads: map[string]int{}}
			start := func(unusable map[string]string) *KubeNeuronReconciler {
				manager := newManagerClient(t, authorized, fixture.Scheme, live, namespaces, []string{tc.usable})
				manager.store = api
				return &KubeNeuronReconciler{
					Client:                  manager,
					APIReader:               apiReader{Reader: authorized, scheme: fixture.Scheme, live: live},
					Scheme:                  fixture.Scheme,
					OperatorNamespace:       fixture.OperatorNamespace,
					InstallationNamespaces:  namespaces,
					DCGMExporterNamespaces:  fixture.DCGMExporterNamespaces,
					UnusableGrantNamespaces: unusable,
				}
			}
			// An operator that does not know the namespace is not usable
			// fails, so this test sees what it checks.
			if _, err := start(nil).Reconcile(ctx, fleetRequest); err == nil {
				t.Fatalf("Reconcile() made the grants in %s, which the cache does not cover, without an error", tc.namespace)
			}
			denied = nil
			if _, err := start(map[string]string{tc.namespace: "the operator may not list roles there"}).Reconcile(ctx, fleetRequest); err != nil {
				t.Fatalf("Reconcile() error = %v", err)
			}
			if len(denied) > 0 {
				t.Errorf("config/rbac does not allow:\n%s", strings.Join(denied, "\n"))
			}
			var roles rbacv1.RoleList
			if err := api.List(ctx, &roles, client.InNamespace(tc.namespace)); err != nil {
				t.Fatal(err)
			}
			if len(roles.Items) > 0 {
				t.Errorf("%d Roles in %s", len(roles.Items), tc.namespace)
			}
			var controller appsv1.Deployment
			if err := api.Get(ctx, client.ObjectKey{Namespace: kn.Spec.Namespace, Name: kn.Name + "-controller"}, &controller); err != nil {
				t.Errorf("the controller was not made: %v", err)
			}
			var got kubeneuronv1alpha1.KubeNeuron
			if err := api.Get(ctx, fleetRequest.NamespacedName, &got); err != nil {
				t.Fatal(err)
			}
			if ready := meta.FindStatusCondition(got.Status.Conditions, "Ready"); ready == nil || ready.Reason == namespaceNotPermitted {
				t.Errorf("Ready = %+v", ready)
			}
			recovery := meta.FindStatusCondition(got.Status.Conditions, "CloudRecoveryAvailable")
			if recovery == nil || recovery.Status != tc.status || recovery.Reason != namespaceNotPermitted || recovery.Message != tc.message {
				t.Errorf("CloudRecoveryAvailable = %+v\nwant %s, %s, %q", recovery, tc.status, namespaceNotPermitted, tc.message)
			}
		})
	}
}

// scrapes reports whether the managed collector of kn scrapes a
// dcgm-exporter target.
func scrapes(t *testing.T, api client.Client, kn *kubeneuronv1alpha1.KubeNeuron) bool {
	t.Helper()
	var installation kubeneuronv1alpha1.KubeNeuron
	if err := api.Get(context.Background(), client.ObjectKeyFromObject(kn), &installation); err != nil {
		t.Fatal(err)
	}
	condition := meta.FindStatusCondition(installation.Status.Conditions, gpuMetricsCondition)
	return condition != nil && condition.Reason == "Scraping"
}

// checkGrants fails for a Role on the API server with a rule the operator may
// not grant, for a ClusterRoleBinding to a role it may not bind, and for a
// ClusterRole other than the controller's, which come with the install
// manifest, as the operator makes none.
func checkGrants(t *testing.T, api client.Client, rbac operatorRBAC) {
	t.Helper()
	var roles rbacv1.RoleList
	var clusterRoles rbacv1.ClusterRoleList
	var bindings rbacv1.ClusterRoleBindingList
	for _, list := range []client.ObjectList{&roles, &clusterRoles, &bindings} {
		if err := api.List(context.Background(), list); err != nil {
			t.Fatal(err)
		}
	}
	if len(roles.Items) == 0 || len(bindings.Items) == 0 {
		t.Fatalf("%d Roles and %d ClusterRoleBindings to check", len(roles.Items), len(bindings.Items))
	}
	for _, role := range roles.Items {
		for _, rule := range role.Rules {
			if !rbac.grants(role.Namespace, rule) {
				t.Errorf("Role %s/%s: the operator may not grant %v", role.Namespace, role.Name, permissions([]rbacv1.PolicyRule{rule}))
			}
		}
	}
	for _, role := range clusterRoles.Items {
		if !slices.ContainsFunc(controllerClusterRoles, func(controller controllerClusterRole) bool { return controller.name() == role.Name }) {
			t.Errorf("ClusterRole %s: the operator makes no cluster role", role.Name)
		}
	}
	for _, binding := range bindings.Items {
		if binding.RoleRef.Kind != "ClusterRole" || !rbac.allows("", rbacv1.GroupName, "clusterroles", "bind", binding.RoleRef.Name) {
			t.Errorf("ClusterRoleBinding %s: the operator may not bind %s %s", binding.Name, binding.RoleRef.Kind, binding.RoleRef.Name)
		}
	}
}

// The operator's permissions in an installation namespace, one by one, as
// docs/data-and-privacy.md lists them: a permission added to the ClusterRole
// kubeneuron-operator-namespace fails here until both are updated.
func TestOperatorNamespacePermissionsAreTheListedOnes(t *testing.T) {
	const namespace = "kube-neuron-system"
	listed := map[string]string{
		"secrets":                                "create get update",
		"pods":                                   "list",
		"coordination.k8s.io/leases":             "create get update",
		"persistentvolumeclaims":                 "create get list update watch",
		"policy/poddisruptionbudgets":            "create get list update watch",
		"rbac.authorization.k8s.io/roles":        "create get list update watch",
		"rbac.authorization.k8s.io/rolebindings": "create get list update watch",
	}
	for _, resource := range []string{"configmaps", "serviceaccounts", "services", "apps/deployments",
		"apps/daemonsets", "networking.k8s.io/networkpolicies"} {
		listed[resource] = "create delete get list update watch"
	}
	var want []string
	for resource, verbs := range listed {
		for _, verb := range strings.Fields(verbs) {
			want = append(want, verb+" "+resource)
		}
	}
	sort.Strings(want)
	got := permissions(loadOperatorRBAC(t, []string{namespace}, nil).namespaced[namespace])
	if !slices.Equal(got, want) {
		t.Fatalf("permissions in an installation namespace differ from the listed ones\n got: %q\nwant: %q", got, want)
	}
}

// The operator's permissions in the whole cluster, one by one. The list is
// in docs/data-and-privacy.md as well, and a permission added to the cluster
// role, or a new ClusterRoleBinding, fails here until both are updated.
// Everything else the operator may do is bound to a namespace.
func TestOperatorClusterPermissionsAreTheListedOnes(t *testing.T) {
	var bindings []string
	for _, document := range staticRBACDocuments(t) {
		if document.Kind == "ClusterRoleBinding" {
			bindings = append(bindings, document.Metadata.Name+" → "+document.RoleRef.Kind+"/"+document.RoleRef.Name)
		}
	}
	if want := []string{"kubeneuron-operator → ClusterRole/kubeneuron-operator"}; !slices.Equal(bindings, want) {
		t.Fatalf("ClusterRoleBindings = %q, want %q", bindings, want)
	}
	read := "get list watch"
	listed := map[string]string{}
	for _, kind := range []string{"kubeneurons", "gpuremediationpolicies", "gpuplaybooks", "gpusignalmappings",
		"gpumaintenancewindows", "gpunodeconfigs", "acceleratorruntimeprofiles", "gpuautonomyplans"} {
		listed["kubeneuron.io/"+kind] = read
		listed["kubeneuron.io/"+kind+"/status"] = "patch"
	}
	for resource, verbs := range map[string]string{
		// The autonomy plan reconciler replaces its status with update.
		"kubeneuron.io/gpuautonomyplans/status":         "patch update",
		"kubeneuron.io/kubeneurons/finalizers":          "update",
		"namespaces":                                    "get",
		"authorization.k8s.io/selfsubjectaccessreviews": "create",
		"rbac.authorization.k8s.io/clusterrolebindings": "create get update",
		// For the node pools of dcgm-exporter targets.
		"nodes": "list",
	} {
		listed[resource] = verbs
	}
	var want []string
	for resource, verbs := range listed {
		for _, verb := range strings.Fields(verbs) {
			want = append(want, verb+" "+resource)
		}
	}
	// The controller's cluster roles, by name, to see that they exist and to
	// bind them.
	var bindable []string
	for _, role := range controllerClusterRoles {
		bindable = append(bindable, role.name())
	}
	for _, verb := range []string{"bind", "get"} {
		want = append(want, verb+" rbac.authorization.k8s.io/clusterroles "+strings.Join(bindable, ","))
	}
	sort.Strings(want)
	got := permissions(loadOperatorRBAC(t, nil, nil).cluster)
	if !slices.Equal(got, want) {
		t.Fatalf("cluster permissions differ from the listed ones\n got: %q\nwant: %q", got, want)
	}
}

// config/rbac lets the operator update the status of GPUAutonomyPlans alone,
// so it writes every other status with a patch. This holds the status writes
// that no test reconciles against config/rbac, such as those of rare
// conditions, to that.
func TestOnlyThePlanReconcilerUpdatesAStatus(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var writes []string
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			method, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || method.Sel.Name == "Patch" {
				return true
			}
			if status, ok := method.X.(*ast.CallExpr); ok && len(status.Args) == 0 {
				if writer, ok := status.Fun.(*ast.SelectorExpr); ok && writer.Sel.Name == "Status" {
					writes = append(writes, path+": Status()."+method.Sel.Name)
				}
			}
			return true
		})
	}
	if want := []string{"autonomy_plan.go: Status().Update"}; !slices.Equal(writes, want) {
		t.Errorf("status writes other than a patch = %q, want %q", writes, want)
	}
}
