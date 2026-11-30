// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	sigsyaml "sigs.k8s.io/yaml"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
	"github.com/kubeneuron/kubeneuron/internal/config"
)

// The lightweight docs job reads these rendered names and pod labels without
// compiling the operator. Keep its fixture in sync with the real builders.
func TestKubectlDocsWorkloads(t *testing.T) {
	installation := testKubeNeuron()
	installation.Name = "kubeneuron"
	snapshot := &Snapshot{Digest: "docs"}
	controller, err := controllerDeployment(installation, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	grafana := grafanaDeployment(installation, "grafana", snapshot.Digest)
	agent := agentDaemonSet(installation, snapshot)
	manifest, err := os.ReadFile("../../config/default/operator_deployment.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var operator appsv1.Deployment
	if err := sigsyaml.Unmarshal(manifest, &operator); err != nil {
		t.Fatal(err)
	}
	workloads := map[string]any{
		"operator":     map[string]any{"name": operator.Name, "namespace": operator.Namespace, "pod_labels": operator.Spec.Template.Labels},
		"installation": installation.Name,
		"deployments":  []string{controller.Name, grafana.Name},
		"pod_labels":   []map[string]string{controller.Spec.Template.Labels, grafana.Spec.Template.Labels, agent.Spec.Template.Labels},
	}
	got, err := json.MarshalIndent(workloads, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/kubectl-docs.json")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(want)) != string(got) {
		t.Fatalf("update testdata/kubectl-docs.json with rendered workloads:\n%s", got)
	}
}

func TestControllerRBACTargetsManagedServiceAccount(t *testing.T) {
	installation := testKubeNeuron()
	rules := controllerClusterRules(installation)
	if len(rules) != 10 {
		t.Fatalf("the controller holds %d rules in the whole cluster, want 10", len(rules))
	}
	if !rulesCover(rules, rbacv1.PolicyRule{
		APIGroups: []string{"authentication.k8s.io"}, Resources: []string{"tokenreviews"}, Verbs: []string{"create"},
	}) {
		t.Fatal("the controller cannot create TokenReviews")
	}
	if !rulesCover(rules, rbacv1.PolicyRule{
		APIGroups: []string{"authorization.k8s.io"}, Resources: []string{"subjectaccessreviews"}, Verbs: []string{"create"},
	}) {
		t.Fatal("the controller cannot create SubjectAccessReviews")
	}
	// What the controller reads by name is in its Role in its own namespace.
	role := controllerRoleRules(installation)
	for _, wanted := range []struct {
		apiGroup string
		resource string
		names    []string
		verbs    []string
	}{
		// The agents' and the controllers' own: a PostgreSQL leader checks
		// the standby's pair token against the controller ServiceAccount.
		{apiGroup: "", resource: "serviceaccounts", names: []string{"fleet-agent", "fleet-controller"}, verbs: []string{"get"}},
		// Both agent DaemonSets may own authenticated Pods: the primary and
		// the detection-only companion that exists under Enabled arming.
		{apiGroup: "apps", resource: "daemonsets", names: []string{"fleet-agent", "fleet-agent-detect", "fleet-agent-detect-journal-var", "fleet-agent-detect-journal-run"}, verbs: []string{"get"}},
		// The Lease of the PostgreSQL pair, which carries the store
		// generation too.
		{apiGroup: "coordination.k8s.io", resource: "leases", names: []string{"fleet-controller"}, verbs: []string{"get", "update"}},
	} {
		rule := findRule(role, wanted.apiGroup, wanted.resource)
		if rule == nil || !reflect.DeepEqual(rule.ResourceNames, wanted.names) || !reflect.DeepEqual(rule.Verbs, wanted.verbs) {
			t.Errorf("controller %s rule = %#v, want %v on %v", wanted.resource, rule, wanted.verbs, wanted.names)
		}
	}
	for _, rule := range rules {
		for _, resource := range []string{"serviceaccounts", "daemonsets", "leases"} {
			if containsString(rule.Resources, resource) {
				t.Errorf("the controller holds %s in the whole cluster: %#v", resource, rule)
			}
		}
	}

	for _, clusterRole := range controllerClusterRoles {
		binding := controllerClusterRoleBinding(installation, clusterRole, true)
		if binding.Name != "fleet-controller-"+clusterRole.suffix {
			t.Errorf("binding name = %q, want fleet-controller-%s", binding.Name, clusterRole.suffix)
		}
		if want := (rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "kubeneuron-controller-" + clusterRole.suffix}); binding.RoleRef != want {
			t.Errorf("binding %s RoleRef = %+v, want %+v", binding.Name, binding.RoleRef, want)
		}
		if len(binding.Subjects) != 1 {
			t.Fatalf("binding %s has %d subjects, want 1", binding.Name, len(binding.Subjects))
		}
		if subject := binding.Subjects[0]; subject.Kind != "ServiceAccount" || subject.Name != "fleet-controller" || subject.Namespace != installation.Spec.Namespace {
			t.Errorf("binding %s subject = %#v", binding.Name, subject)
		}
		unbound := controllerClusterRoleBinding(installation, clusterRole, false)
		if unbound.Name != binding.Name || unbound.RoleRef != binding.RoleRef || len(unbound.Subjects) != 0 {
			t.Errorf("unbound %s = %+v, %+v", unbound.Name, unbound.RoleRef, unbound.Subjects)
		}
	}
}

// TestControllerRBACPodPatchFollowsCheckpointPolicy pins the one privilege
// checkpoint coordination costs: `patch` on core pods comes only with the
// checkpoint role, which the controller is bound to ONLY while
// spec.safety.checkpointCoordination is enabled. An omitted block and an
// explicit enabled=false both leave the controller the read-only pod verbs of
// the base role, and the policy changes no other rule in either direction.
func TestControllerRBACPodPatchFollowsCheckpointPolicy(t *testing.T) {
	checkpoint := controllerClusterRoleNamed(t, "checkpoint")
	if want := []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"patch"}}}; !reflect.DeepEqual(checkpoint.rules, want) {
		t.Fatalf("checkpoint role rules = %#v, want exactly %#v", checkpoint.rules, want)
	}
	base := controllerClusterRoleNamed(t, "base")
	if pods := findRule(base.rules, "", "pods"); pods == nil || !reflect.DeepEqual(pods.Verbs, []string{"get", "list", "watch"}) || len(pods.ResourceNames) != 0 {
		t.Fatalf("base pod rule = %#v, want get, list and watch", pods)
	}
	// The eviction subresource is untouched by the policy: it is granted
	// under every policy and never gains a verb.
	if eviction := findRule(base.rules, "", "pods/eviction"); eviction == nil || !reflect.DeepEqual(eviction.Verbs, []string{"create"}) {
		t.Fatalf("pods/eviction rule = %#v, want exactly create", eviction)
	}
	baseline := controllerClusterRules(testKubeNeuron())
	cases := []struct {
		name   string
		policy *kubeneuronv1alpha1.CheckpointCoordinationSpec
		bound  bool
	}{
		{name: "omitted", policy: nil},
		{name: "disabled", policy: &kubeneuronv1alpha1.CheckpointCoordinationSpec{Enabled: false, Namespaces: []string{"ml"}}},
		{name: "enabled", policy: &kubeneuronv1alpha1.CheckpointCoordinationSpec{Enabled: true, Namespaces: []string{"ml"}}, bound: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			installation := testKubeNeuron()
			installation.Spec.Safety.CheckpointCoordination = tc.policy
			if got := checkpoint.needed(installation); got != tc.bound {
				t.Fatalf("checkpoint role bound = %v, want %v", got, tc.bound)
			}
			want := baseline
			if tc.bound {
				want = append(slices.Clone(baseline), checkpoint.rules...)
			}
			if got := controllerClusterRules(installation); !reflect.DeepEqual(got, want) {
				t.Fatalf("controller rules = %#v, want %#v", got, want)
			}
		})
	}
}

func TestAgentServiceAccountDisablesImplicitTokenMount(t *testing.T) {
	account := agentServiceAccount(testKubeNeuron())
	if account.AutomountServiceAccountToken == nil || *account.AutomountServiceAccountToken {
		t.Fatalf("agent automountServiceAccountToken = %v, want false", account.AutomountServiceAccountToken)
	}
}

func TestOperatorRBACCanReconcilePVCAndBindControllerRoles(t *testing.T) {
	installation := testKubeNeuron()
	rbac := loadOperatorRBAC(t, []string{installation.Spec.Namespace}, nil)

	// The operator binds the controller to the cluster roles that come with
	// the install manifest and the chart: it may read and bind them, by name,
	// and holds none of their rules. RBAC escalation prevention lets it make a Role only
	// with rules it holds, so it holds those of the controller's Role, in the
	// installation namespace.
	for _, role := range controllerClusterRoles {
		if !rbac.allows("", "rbac.authorization.k8s.io", "clusterroles", "bind", role.name()) {
			t.Errorf("operator may not bind %s", role.name())
		}
		for _, rule := range role.rules {
			if rbac.grants("", rule) {
				t.Errorf("operator holds the rule %v of %s", permissions([]rbacv1.PolicyRule{rule}), role.name())
			}
		}
	}
	for _, rule := range controllerRoleRules(installation) {
		if !rbac.grants(installation.Spec.Namespace, rule) {
			t.Errorf("operator cannot give the controller %v in its namespace", permissions([]rbacv1.PolicyRule{rule}))
		}
	}
	if !rbac.grants("", rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"namespaces"}, Verbs: []string{"get"}}) {
		t.Error("operator cannot read the namespace an installation names")
	}
	claim := rbacv1.PolicyRule{
		APIGroups: []string{""},
		Resources: []string{"persistentvolumeclaims"},
		Verbs:     []string{"create", "get", "list", "update", "watch"},
	}
	if !rbac.grants(installation.Spec.Namespace, claim) {
		t.Errorf("operator cannot reconcile the controller's claim in the installation namespace: %#v", claim)
	}
	var bindable []string
	for _, role := range controllerClusterRoles {
		bindable = append(bindable, role.name())
	}
	for _, document := range staticRBACDocuments(t) {
		for _, rule := range document.Rules {
			if containsString(rule.Verbs, "escalate") || containsString(rule.Verbs, "impersonate") || containsString(rule.Verbs, "*") {
				t.Errorf("%s %s must not grant escalate, impersonate or every verb: %#v", document.Kind, document.Metadata.Name, rule)
			}
			if containsString(rule.Verbs, "bind") {
				onlyTheControllers := document.Kind == "ClusterRole" && document.Metadata.Name == "kubeneuron-operator" &&
					reflect.DeepEqual(rule.Verbs, []string{"bind", "get"}) && reflect.DeepEqual(rule.Resources, []string{"clusterroles"}) &&
					reflect.DeepEqual(rule.ResourceNames, bindable)
				if !onlyTheControllers {
					t.Errorf("%s %s may bind more than the controller's cluster roles: %#v", document.Kind, document.Metadata.Name, rule)
				}
			}
			if containsString(rule.Resources, "namespaces") {
				for _, forbidden := range []string{"create", "update", "patch", "delete"} {
					if containsString(rule.Verbs, forbidden) || containsString(rule.Verbs, "*") {
						t.Errorf("operator must not manage namespaces with %q: %#v", forbidden, rule)
					}
				}
			}
		}
	}
}

// Every shipped CRD with a status subresource is reconciled by this operator.
// Derive the list from the API manifests so a new status writer cannot silently
// inherit a role that only covers yesterday's kinds. The Helm mirror test below
// enforces the same rules for the chart.
func TestOperatorRBACCoversCRDStatusesAndManagedWrites(t *testing.T) {
	const namespace = "kube-neuron-system"
	rbac := loadOperatorRBAC(t, []string{namespace}, nil)
	paths, err := filepath.Glob("../../config/crd/bases/*.yaml")
	if err != nil || len(paths) == 0 {
		t.Fatalf("CRD manifests: %v (%d)", err, len(paths))
	}
	checked := 0
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var crd struct {
			Spec struct {
				Group string `json:"group"`
				Names struct {
					Plural string `json:"plural"`
				} `json:"names"`
				Versions []struct {
					Subresources map[string]any `json:"subresources"`
				} `json:"versions"`
			} `json:"spec"`
		}
		if err := sigsyaml.Unmarshal(raw, &crd); err != nil {
			t.Fatal(err)
		}
		for _, version := range crd.Spec.Versions {
			if _, ok := version.Subresources["status"]; !ok {
				continue
			}
			checked++
			want := rbacv1.PolicyRule{APIGroups: []string{crd.Spec.Group}, Resources: []string{crd.Spec.Names.Plural + "/status"}, Verbs: []string{"get", "patch", "update"}}
			if !rbac.grants("", want) {
				t.Errorf("operator cannot reconcile status in %s: %#v", path, want)
			}
		}
	}
	if checked == 0 {
		t.Fatal("no CRD status subresources checked")
	}
	if !rbac.grants(namespace, rbacv1.PolicyRule{APIGroups: []string{"apps"}, Resources: []string{"daemonsets"}, Verbs: []string{"delete"}}) {
		t.Error("operator cannot remove its owned legacy detect DaemonSet")
	}
	// CreateOrUpdate for these resources is separate from delegated controller
	// privileges. This catches missing operator writes even if the controller
	// does not need the same permission.
	for _, want := range []struct {
		namespace string
		rule      rbacv1.PolicyRule
	}{
		{namespace, rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"configmaps", "secrets", "services", "serviceaccounts", "persistentvolumeclaims"}, Verbs: []string{"create", "get", "update"}}},
		{namespace, rbacv1.PolicyRule{APIGroups: []string{"apps"}, Resources: []string{"deployments", "daemonsets"}, Verbs: []string{"create", "get", "update"}}},
		{namespace, rbacv1.PolicyRule{APIGroups: []string{"policy"}, Resources: []string{"poddisruptionbudgets"}, Verbs: []string{"create", "get", "update"}}},
		{"", rbacv1.PolicyRule{APIGroups: []string{"rbac.authorization.k8s.io"}, Resources: []string{"clusterrolebindings"}, Verbs: []string{"create", "get", "update"}}},
	} {
		if !rbac.grants(want.namespace, want.rule) {
			t.Errorf("operator cannot reconcile managed objects in %q: %#v", want.namespace, want.rule)
		}
	}
	// None of these is the operator's outside the installation namespaces.
	for _, resource := range []string{"configmaps", "secrets", "services"} {
		if rbac.allows("elsewhere", "", resource, "get", "") {
			t.Errorf("operator may read %s outside the installation namespaces", resource)
		}
	}
}

// TestHelmRolesMirrorStaticRBAC mechanically checks the promise the Helm
// template makes in its comments: each Role and ClusterRole of the chart has
// the rules of the one of the same name in config/rbac, in the same order,
// and the chart has no other.
func TestHelmRolesMirrorStaticRBAC(t *testing.T) {
	static := map[string][]rbacv1.PolicyRule{}
	for _, document := range staticRBACDocuments(t) {
		if document.Kind == "Role" || document.Kind == "ClusterRole" {
			static[document.Kind+" "+document.Metadata.Name] = document.Rules
		}
	}
	chart := helmRoleRules(t)
	for key, rules := range static {
		got, ok := chart[key]
		switch {
		case !ok:
			t.Errorf("deploy/helm/kubeneuron/templates/rbac.yaml has no %s", key)
		case !reflect.DeepEqual(got, rules):
			t.Errorf("deploy/helm/kubeneuron/templates/rbac.yaml %s rules differ from config/rbac\nhelm:   %#v\nstatic: %#v", key, got, rules)
		}
	}
	for key := range chart {
		if _, ok := static[key]; !ok {
			t.Errorf("deploy/helm/kubeneuron/templates/rbac.yaml has %s, which config/rbac does not", key)
		}
	}
}

// helmRoleRules are the rules of each Role and ClusterRole of the chart, by
// kind and name, with the default ServiceAccount name. The template's
// metadata carries Go-template expressions, so only each document's kind,
// name and `rules:` block, plain YAML by construction, are read; this is
// deliberately not a Helm render and asserts nothing about chart semantics
// beyond those.
func helmRoleRules(t *testing.T) map[string][]rbacv1.PolicyRule {
	t.Helper()
	helm, err := os.ReadFile("../../deploy/helm/kubeneuron/templates/rbac.yaml")
	if err != nil {
		t.Fatal(err)
	}
	chart := map[string][]rbacv1.PolicyRule{}
	for _, doc := range strings.Split(string(helm), "\n---\n") {
		var kind string
		for _, candidate := range []string{"Role", "ClusterRole"} {
			if strings.Contains(doc, "\nkind: "+candidate+"\n") {
				kind = candidate
			}
		}
		if kind == "" {
			continue
		}
		start := strings.Index(doc, "\n  name: ")
		if start < 0 {
			t.Fatalf("Helm %s document has no name:\n%s", kind, doc)
		}
		name, _, _ := strings.Cut(doc[start+len("\n  name: "):], "\n")
		name = strings.ReplaceAll(name, "{{ .Values.serviceAccount.name }}", "kubeneuron-operator")
		idx := strings.Index(doc, "\nrules:\n")
		if idx < 0 {
			t.Fatalf("Helm %s %s has no rules block:\n%s", kind, name, doc)
		}
		block := doc[idx+1:]
		if strings.Contains(block, "{{") {
			t.Fatalf("Helm %s %s rules must be plain YAML to be checked against config/rbac:\n%s", kind, name, block)
		}
		var parsed struct {
			Rules []rbacv1.PolicyRule `json:"rules"`
		}
		if err := sigsyaml.UnmarshalStrict([]byte(block), &parsed); err != nil {
			t.Fatalf("Helm %s %s: %v", kind, name, err)
		}
		chart[kind+" "+name] = parsed.Rules
	}
	return chart
}

func TestLeaderElectionRoleCanRecordOnlyNamespacedEvents(t *testing.T) {
	data, err := os.ReadFile("../../config/rbac/leader_election_role.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var role rbacv1.Role
	if err := sigsyaml.Unmarshal(data, &role); err != nil {
		t.Fatal(err)
	}
	if role.Namespace != "kube-neuron" {
		t.Fatalf("leader-election Role namespace = %q, want kube-neuron", role.Namespace)
	}
	for _, wanted := range []rbacv1.PolicyRule{
		{APIGroups: []string{""}, Resources: []string{"events"}, Verbs: []string{"create", "patch"}},
		{APIGroups: []string{"coordination.k8s.io"}, Resources: []string{"leases"}, Verbs: []string{"create", "get", "update"}},
	} {
		if !rulesCover(role.Rules, wanted) {
			t.Errorf("leader-election Role does not cover %#v", wanted)
		}
	}
	for _, rule := range role.Rules {
		if containsString(rule.Resources, "leases") {
			for _, unused := range []string{"list", "patch", "watch"} {
				if containsString(rule.Verbs, unused) || containsString(rule.Verbs, "*") {
					t.Errorf("leader-election Role grants unused Lease verb %q: %#v", unused, rule)
				}
			}
		}
	}
}

func rulesCover(rules []rbacv1.PolicyRule, wanted rbacv1.PolicyRule) bool {
	for _, rule := range rules {
		if containsAll(rule.APIGroups, wanted.APIGroups) &&
			containsAll(rule.Resources, wanted.Resources) &&
			containsAll(rule.Verbs, wanted.Verbs) {
			return true
		}
	}
	return false
}

func findRule(rules []rbacv1.PolicyRule, apiGroup, resource string) *rbacv1.PolicyRule {
	for i := range rules {
		if containsString(rules[i].APIGroups, apiGroup) && containsString(rules[i].Resources, resource) {
			return &rules[i]
		}
	}
	return nil
}

func TestControllerPVCDefaultsAndCustomStorage(t *testing.T) {
	installation := testKubeNeuron()
	claim, err := controllerPVC(installation)
	if err != nil {
		t.Fatalf("controllerPVC() error = %v", err)
	}
	if claim.Name != "fleet-controller-state" || claim.Namespace != installation.Spec.Namespace {
		t.Fatalf("claim key = %s/%s", claim.Namespace, claim.Name)
	}
	if len(claim.Spec.AccessModes) != 1 || claim.Spec.AccessModes[0] != corev1.ReadWriteOnce {
		t.Fatalf("access modes = %v, want ReadWriteOnce", claim.Spec.AccessModes)
	}
	if claim.Spec.VolumeMode == nil || *claim.Spec.VolumeMode != corev1.PersistentVolumeFilesystem {
		t.Fatalf("volume mode = %v, want Filesystem", claim.Spec.VolumeMode)
	}
	if got := claim.Spec.Resources.Requests[corev1.ResourceStorage]; got.Cmp(resource.MustParse("5Gi")) != 0 {
		t.Fatalf("default storage request = %s, want 5Gi", got.String())
	}
	if claim.Spec.StorageClassName != nil {
		t.Fatalf("default storageClassName = %v, want nil", claim.Spec.StorageClassName)
	}
	if got := claim.Annotations[storageClassIntentAnnotation]; got != "default" {
		t.Fatalf("default storage-class intent = %q, want default", got)
	}

	noProvisioner := ""
	installation.Spec.WorkflowStore.SQLite = &kubeneuronv1alpha1.SQLiteStoreSpec{
		Size:             "10Gi",
		StorageClassName: &noProvisioner,
	}
	claim, err = controllerPVC(installation)
	if err != nil {
		t.Fatalf("controllerPVC() custom error = %v", err)
	}
	if got := claim.Spec.Resources.Requests[corev1.ResourceStorage]; got.Cmp(resource.MustParse("10Gi")) != 0 {
		t.Fatalf("custom storage request = %s, want 10Gi", got.String())
	}
	if claim.Spec.StorageClassName == nil || *claim.Spec.StorageClassName != "" {
		t.Fatalf("explicit empty storageClassName = %v, want pointer to empty string", claim.Spec.StorageClassName)
	}
	if got := claim.Annotations[storageClassIntentAnnotation]; got != "explicit:" {
		t.Fatalf("explicit empty storage-class intent = %q, want explicit:", got)
	}
}

func TestControllerPVCRejectsInvalidStorageSize(t *testing.T) {
	for _, size := range []string{"not-a-quantity", "0", "-1Gi"} {
		t.Run(size, func(t *testing.T) {
			installation := testKubeNeuron()
			installation.Spec.WorkflowStore.SQLite = &kubeneuronv1alpha1.SQLiteStoreSpec{Size: size}
			if _, err := controllerPVC(installation); err == nil {
				t.Fatalf("controllerPVC() size %q returned nil error", size)
			}
		})
	}
}

func TestSQLiteControllerDeploymentUsesKubeNeuronStatePath(t *testing.T) {
	installation := testKubeNeuron()
	installation.Spec.TLS.ClientCASecretRef.Key = "clients.pem"
	deployment, err := controllerDeployment(installation, &Snapshot{Digest: "abc123"})
	if err != nil {
		t.Fatalf("controllerDeployment() error = %v", err)
	}
	container := deployment.Spec.Template.Spec.Containers[0]
	if !containsString(container.Args, "--db=/var/lib/kube-neuron/kubeneuron.db") {
		t.Fatalf("controller args do not contain KubeNeuron database path: %v", container.Args)
	}
	for _, arg := range []string{
		"--agent-listen=:8443",
		"--agent-tls-cert=/var/run/secrets/kube-neuron/server-tls/tls.crt",
		"--agent-tls-key=/var/run/secrets/kube-neuron/server-tls/tls.key",
		"--agent-client-ca=/var/run/secrets/kube-neuron/client-ca/ca.crt",
		"--agent-token-audience=kubeneuron-controller",
		"--agent-token-namespace=kube-neuron-system",
		"--agent-token-service-account=fleet-agent",
		"--agent-daemonset=fleet-agent,fleet-agent-detect,fleet-agent-detect-journal-var,fleet-agent-detect-journal-run",
		"--installation-name=fleet",
		"--installation-uid=installation-uid",
	} {
		if !containsString(container.Args, arg) {
			t.Errorf("controller args are missing %q: %v", arg, container.Args)
		}
	}
	// A single SQLite replica serves the API on http; the api and pair
	// ports are PostgreSQL's.
	if len(container.Ports) != 2 || container.Ports[0].Name != "http" ||
		container.Ports[1].Name != "agent-mtls" || container.Ports[1].ContainerPort != agentIngressPort {
		t.Fatalf("controller ports = %#v", container.Ports)
	}
	for _, name := range []string{"KUBENEURON_API_LISTEN", "KUBENEURON_PAIR_LISTEN"} {
		if _, i := envValue(container.Env, name); i >= 0 {
			t.Fatalf("SQLite controller sets %s", name)
		}
	}
	serverTLS := findVolume(deployment.Spec.Template.Spec.Volumes, "server-tls")
	if serverTLS == nil || serverTLS.Secret == nil || serverTLS.Secret.SecretName != "fleet-controller-tls" {
		t.Fatalf("server TLS volume = %#v", serverTLS)
	}
	assertSecretProjection(t, serverTLS.Secret, defaultSecretMode, map[string]string{
		corev1.TLSCertKey:       corev1.TLSCertKey,
		corev1.TLSPrivateKeyKey: corev1.TLSPrivateKeyKey,
	})
	clientCA := findVolume(deployment.Spec.Template.Spec.Volumes, "client-ca")
	if clientCA == nil || clientCA.Secret == nil || clientCA.Secret.SecretName != "fleet-agent-client-ca" {
		t.Fatalf("client CA volume = %#v", clientCA)
	}
	assertSecretProjection(t, clientCA.Secret, defaultSecretMode, map[string]string{"clients.pem": "ca.crt"})
	for _, name := range []string{"server-tls", "client-ca"} {
		mount := findVolumeMount(container.VolumeMounts, name)
		if mount == nil || !mount.ReadOnly {
			t.Errorf("controller %s mount = %#v, want read-only", name, mount)
		}
	}
	// The pod template must NOT carry the config-digest: config reloads in
	// place, so stamping the digest here would roll the Deployment on every
	// config change and deadlock under leader election. The digest lives on the
	// Deployment object instead.
	if got := deployment.Spec.Template.Annotations["kubeneuron.io/config-digest"]; got != "" {
		t.Fatalf("pod template config-digest = %q, want it absent so config changes do not roll the controller", got)
	}
	if got := deployment.Annotations["kubeneuron.io/config-digest"]; got != "abc123" {
		t.Fatalf("Deployment config-digest = %q, want abc123 for observability", got)
	}
	if got := deployment.Spec.Template.Annotations[storageRequestAnnotation]; got != "5Gi" {
		t.Fatalf("storage request annotation = %q, want 5Gi", got)
	}
	if deployment.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType {
		t.Fatalf("deployment strategy = %q, want Recreate for single-writer SQLite", deployment.Spec.Strategy.Type)
	}
	stateMount := findVolumeMount(container.VolumeMounts, "state")
	if stateMount == nil || stateMount.MountPath != "/var/lib/kube-neuron" || stateMount.ReadOnly {
		t.Fatalf("controller state mount = %#v", stateMount)
	}
	stateVolume := findVolume(deployment.Spec.Template.Spec.Volumes, "state")
	if stateVolume == nil || stateVolume.PersistentVolumeClaim == nil ||
		stateVolume.PersistentVolumeClaim.ClaimName != "fleet-controller-state" {
		t.Fatalf("controller state volume = %#v", stateVolume)
	}
}

func findPort(ports []corev1.ContainerPort, name string) *corev1.ContainerPort {
	for i := range ports {
		if ports[i].Name == name {
			return &ports[i]
		}
	}
	return nil
}

func findVolumeMount(mounts []corev1.VolumeMount, name string) *corev1.VolumeMount {
	for i := range mounts {
		if mounts[i].Name == name {
			return &mounts[i]
		}
	}
	return nil
}

func assertSecretProjection(t *testing.T, source *corev1.SecretVolumeSource, mode int32, want map[string]string) {
	t.Helper()
	if source.DefaultMode == nil || *source.DefaultMode != mode {
		t.Fatalf("Secret %q defaultMode = %v, want %#o", source.SecretName, source.DefaultMode, mode)
	}
	if len(source.Items) != len(want) {
		t.Fatalf("Secret %q items = %#v, want %#v", source.SecretName, source.Items, want)
	}
	for _, item := range source.Items {
		if path, ok := want[item.Key]; !ok || path != item.Path {
			t.Errorf("Secret %q item = %#v, want %#v", source.SecretName, item, want)
		}
	}
}

func TestControllerDeploymentRejectsUnsupportedRuntimeConfiguration(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*kubeneuronv1alpha1.KubeNeuron)
		want   string
	}{
		{
			name: "enabled execution without notifier",
			mutate: func(installation *kubeneuronv1alpha1.KubeNeuron) {
				installation.Spec.Safety.ExecutionMode = kubeneuronv1alpha1.ExecutionModeEnabled
			},
			want: "requires spec.safety.destructiveExecution",
		},
		{
			name: "Postgres store without a DSN secret",
			mutate: func(installation *kubeneuronv1alpha1.KubeNeuron) {
				installation.Spec.WorkflowStore.Type = "Postgres"
				installation.Spec.WorkflowStore.SQLite = nil
			},
			want: "secretRef is required for Postgres",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			installation := testKubeNeuron()
			tt.mutate(installation)
			_, err := controllerDeployment(installation, &Snapshot{Digest: "abc123"})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("controllerDeployment() error = %v, want error containing %q", err, tt.want)
			}
		})
	}
}

func TestDefaultImagePullPolicyMatchesKubernetesDefaulting(t *testing.T) {
	tests := []struct {
		image string
		want  corev1.PullPolicy
	}{
		{image: "registry.example/repository", want: corev1.PullAlways},
		{image: "registry.example/repository:latest", want: corev1.PullAlways},
		{image: "localhost:5000/repository", want: corev1.PullAlways},
		{image: "registry.example/repository:v1", want: corev1.PullIfNotPresent},
		{image: "registry.example/repository@sha256:abcdef", want: corev1.PullIfNotPresent},
		{image: "registry.example/repository:latest@sha256:abcdef", want: corev1.PullAlways},
		{image: "registry.example/repository:v1@sha256:abcdef", want: corev1.PullIfNotPresent},
	}
	for _, tt := range tests {
		if got := defaultImagePullPolicy(tt.image); got != tt.want {
			t.Errorf("defaultImagePullPolicy(%q) = %q, want %q", tt.image, got, tt.want)
		}
	}
}

func TestAgentDaemonSetReportsRegistrationReadiness(t *testing.T) {
	installation := testKubeNeuron()
	installation.Spec.Safety.NodeLevelActions = false
	installation.Spec.TLS.ServerCASecretRef.Key = "servers.pem"
	agents := agentDaemonSet(installation, &Snapshot{Digest: "abc123"})
	if len(agents.Spec.Template.Spec.Containers) != 1 {
		t.Fatalf("agent containers = %d, want 1", len(agents.Spec.Template.Spec.Containers))
	}
	container := agents.Spec.Template.Spec.Containers[0]
	wantArgs := []string{
		"--controller=https://fleet-controller.kube-neuron-system.svc:8443",
		"--token-file=/var/run/secrets/kube-neuron/identity/token",
		"--tls-ca=/var/run/secrets/kube-neuron/server-ca/ca.crt",
		"--tls-cert=/var/run/secrets/kube-neuron/client-tls/tls.crt",
		"--tls-key=/var/run/secrets/kube-neuron/client-tls/tls.key",
		"--node=$(NODE_NAME)",
		"--spool=/var/lib/kube-neuron/spool.jsonl",
		"--health-listen=:9402",
		"--registration-interval=30s",
		"--registration-stale-after=90s",
		"--nvidia-observation",
		"--nvidia-controller-profile",
		"--nvidia-runtime-devices",
	}
	if strings.Join(container.Args, "\n") != strings.Join(wantArgs, "\n") {
		t.Fatalf("agent args = %q, want %q", container.Args, wantArgs)
	}
	if len(container.Ports) != 1 {
		t.Fatalf("agent ports = %#v, want one health port", container.Ports)
	}
	port := container.Ports[0]
	if port.Name != "health" || port.ContainerPort != agentPort || port.Protocol != corev1.ProtocolTCP {
		t.Fatalf("agent health port = %#v, want named TCP port health:%d", port, agentPort)
	}
	assertHTTPProbe(t, container.LivenessProbe, "/livez", "health", 3)
	assertHTTPProbe(t, container.ReadinessProbe, "/readyz", "health", 1)
	if agents.Spec.Template.Spec.AutomountServiceAccountToken != nil {
		t.Fatalf("Pod automountServiceAccountToken = %v, want inherited false from the managed ServiceAccount", *agents.Spec.Template.Spec.AutomountServiceAccountToken)
	}
	for _, name := range []string{"client-tls", "server-ca", "identity"} {
		mount := findVolumeMount(container.VolumeMounts, name)
		if mount == nil || !mount.ReadOnly {
			t.Errorf("agent %s mount = %#v, want read-only", name, mount)
		}
	}
	identity := findVolume(agents.Spec.Template.Spec.Volumes, "identity")
	if identity == nil || identity.Projected == nil || len(identity.Projected.Sources) != 1 ||
		identity.Projected.Sources[0].ServiceAccountToken == nil {
		t.Fatalf("identity projected volume = %#v", identity)
	}
	projection := identity.Projected.Sources[0].ServiceAccountToken
	if projection.Audience != agentTokenAudience || projection.Path != "token" ||
		projection.ExpirationSeconds == nil || *projection.ExpirationSeconds != 1200 {
		t.Fatalf("identity token projection = %#v", projection)
	}
	if identity.Projected.DefaultMode == nil || *identity.Projected.DefaultMode != defaultSecretMode {
		t.Fatalf("identity defaultMode = %v, want %#o", identity.Projected.DefaultMode, defaultSecretMode)
	}
	clientTLS := findVolume(agents.Spec.Template.Spec.Volumes, "client-tls")
	if clientTLS == nil || clientTLS.Secret == nil || clientTLS.Secret.SecretName != "fleet-agent-tls" {
		t.Fatalf("client TLS volume = %#v", clientTLS)
	}
	assertSecretProjection(t, clientTLS.Secret, defaultSecretMode, map[string]string{
		corev1.TLSCertKey:       corev1.TLSCertKey,
		corev1.TLSPrivateKeyKey: corev1.TLSPrivateKeyKey,
	})
	serverCA := findVolume(agents.Spec.Template.Spec.Volumes, "server-ca")
	if serverCA == nil || serverCA.Secret == nil || serverCA.Secret.SecretName != "fleet-controller-server-ca" {
		t.Fatalf("server CA volume = %#v", serverCA)
	}
	assertSecretProjection(t, serverCA.Secret, defaultSecretMode, map[string]string{"servers.pem": "ca.crt"})
}

func TestControllerServiceSeparatesPublicAndAgentPorts(t *testing.T) {
	service := controllerService(testKubeNeuron())
	if len(service.Spec.Ports) != 2 {
		t.Fatalf("service ports = %#v, want two", service.Spec.Ports)
	}
	if service.Spec.Ports[0].Name != "http" || service.Spec.Ports[0].Port != controllerPort ||
		service.Spec.Ports[0].Protocol != corev1.ProtocolTCP || service.Spec.Ports[0].TargetPort.StrVal != "http" ||
		service.Spec.Ports[1].Name != "agent-mtls" || service.Spec.Ports[1].Port != agentIngressPort ||
		service.Spec.Ports[1].Protocol != corev1.ProtocolTCP || service.Spec.Ports[1].TargetPort.StrVal != "agent-mtls" {
		t.Fatalf("service ports = %#v", service.Spec.Ports)
	}
}

func assertHTTPProbe(t *testing.T, probe *corev1.Probe, path, port string, failureThreshold int32) {
	t.Helper()
	if probe == nil || probe.HTTPGet == nil {
		t.Fatalf("probe = %#v, want HTTP GET %s on %s", probe, path, port)
	}
	if probe.HTTPGet.Path != path || probe.HTTPGet.Port.StrVal != port ||
		probe.HTTPGet.Port.Type != intstr.String || probe.HTTPGet.Scheme != corev1.URISchemeHTTP {
		t.Fatalf("probe HTTP GET = %#v, want HTTP %s on named port %s", probe.HTTPGet, path, port)
	}
	if probe.InitialDelaySeconds != 0 || probe.TimeoutSeconds != 1 || probe.PeriodSeconds != 10 ||
		probe.SuccessThreshold != 1 || probe.FailureThreshold != failureThreshold || probe.TerminationGracePeriodSeconds != nil {
		t.Fatalf("probe API defaults = %#v", probe)
	}
}

func TestRuntimeReadyTreatsMissingWorkloadsAsNotReady(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	client := fake.NewClientBuilder().WithScheme(scheme).Build()
	reconciler := &KubeNeuronReconciler{Client: client, Scheme: scheme}

	ready, message, err := reconciler.runtimeReady(context.Background(), testKubeNeuron())
	if err != nil {
		t.Fatalf("runtimeReady() error = %v", err)
	}
	if ready || !strings.Contains(message, "not found") {
		t.Fatalf("runtimeReady() = (%v, %q), want not ready/not found", ready, message)
	}
}

func TestRuntimeConfigMapPublishesAllConsumedInputs(t *testing.T) {
	configMap := runtimeConfigMap(testKubeNeuron(), &Snapshot{
		PoliciesYAML:    []byte("policies: []\n"),
		WindowsYAML:     []byte("windows: []\n"),
		MappingsYAML:    []byte("overrides: []\n"),
		NodeConfigsYAML: []byte("nodes: []\n"),
		Digest:          "abc123",
	})
	want := []string{"policies.yaml", "windows.yaml", "signal-mappings.yaml", "node-configs.yaml", "config-digest"}
	if len(configMap.Data) != len(want) {
		t.Fatalf("runtime ConfigMap keys = %#v, want %v", configMap.Data, want)
	}
	for _, key := range want {
		if _, ok := configMap.Data[key]; !ok {
			t.Fatalf("runtime ConfigMap is missing %q: %#v", key, configMap.Data)
		}
	}
}

func TestControllerPDBKeepsSingleReplicaAvailable(t *testing.T) {
	pdb := controllerPDB(testKubeNeuron())
	if pdb.Spec.MinAvailable == nil || pdb.Spec.MinAvailable.IntValue() != 1 {
		t.Fatalf("MinAvailable = %v, want 1", pdb.Spec.MinAvailable)
	}
	if pdb.Spec.MaxUnavailable != nil {
		t.Fatalf("MaxUnavailable = %v, want nil", pdb.Spec.MaxUnavailable)
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func containsAll(values, wanted []string) bool {
	for _, item := range wanted {
		if !containsString(values, item) && !containsString(values, "*") {
			return false
		}
	}
	return true
}

func TestControllerDeploymentWiresNotificationsAndPause(t *testing.T) {
	// Slack is useful for dry-run notifications as well; it must not unlock
	// unsupported Enabled execution.
	installation := testKubeNeuron()
	installation.Spec.Notifications = &kubeneuronv1alpha1.NotificationsSpec{
		Slack:            &kubeneuronv1alpha1.SecretReference{Name: "fleet-slack"},
		OperatorAPIToken: &kubeneuronv1alpha1.SecretReference{Name: "fleet-api"},
		WebhookToken:     &kubeneuronv1alpha1.SecretReference{Name: "fleet-webhook"},
	}
	deployment, err := controllerDeployment(installation, &Snapshot{Digest: "abc123"})
	if err != nil {
		t.Fatalf("controllerDeployment() error = %v", err)
	}
	args := strings.Join(deployment.Spec.Template.Spec.Containers[0].Args, " ")
	if !strings.Contains(args, "--slack-webhook-file=/var/run/secrets/kube-neuron/notifications-slack/webhook-url") {
		t.Fatalf("args missing slack webhook flag: %s", args)
	}
	if strings.Contains(args, "--start-paused") {
		t.Fatalf("dry-run notification deployment must not start paused: %s", args)
	}
	foundVolume := false
	for _, v := range deployment.Spec.Template.Spec.Volumes {
		if v.Name == "notifications-slack" && v.Secret != nil && v.Secret.SecretName == "fleet-slack" {
			foundVolume = true
			if len(v.Secret.Items) != 1 || v.Secret.Items[0].Key != "webhook-url" {
				t.Fatalf("slack secret items = %#v", v.Secret.Items)
			}
		}
	}
	if !foundVolume {
		t.Fatal("notifications-slack volume missing")
	}
	for name, secret := range map[string]string{"operator-api-token": "fleet-api", "webhook-token": "fleet-webhook"} {
		volume := findVolume(deployment.Spec.Template.Spec.Volumes, name)
		if volume == nil || volume.Secret == nil || volume.Secret.SecretName != secret || len(volume.Secret.Items) != 1 || volume.Secret.Items[0].Path != "token" {
			t.Fatalf("%s volume = %#v", name, volume)
		}
		if mount := findVolumeMount(deployment.Spec.Template.Spec.Containers[0].VolumeMounts, name); mount == nil || !mount.ReadOnly {
			t.Fatalf("%s mount = %#v, want read-only", name, mount)
		}
	}
	if !strings.Contains(args, "--api-token-file=/var/run/secrets/kube-neuron/operator-api-token/token") || !strings.Contains(args, "--webhook-token-file=/var/run/secrets/kube-neuron/webhook-token/token") {
		t.Fatalf("args missing API/webhook token flags: %s", args)
	}

	// Paused: the controller starts with the gate closed.
	paused := testKubeNeuron()
	paused.Spec.Safety.ExecutionMode = kubeneuronv1alpha1.ExecutionModePaused
	deployment, err = controllerDeployment(paused, &Snapshot{Digest: "abc123"})
	if err != nil {
		t.Fatalf("paused controllerDeployment() error = %v", err)
	}
	args = strings.Join(deployment.Spec.Template.Spec.Containers[0].Args, " ")
	if !strings.Contains(args, "--start-paused") {
		t.Fatalf("paused mode must pass --start-paused: %s", args)
	}

	// Custom Secret key maps onto the fixed mounted filename.
	custom := testKubeNeuron()
	custom.Spec.Notifications = &kubeneuronv1alpha1.NotificationsSpec{
		Slack:        &kubeneuronv1alpha1.SecretReference{Name: "fleet-slack", Key: "url"},
		WebhookToken: &kubeneuronv1alpha1.SecretReference{Name: "fleet-webhook"},
	}
	deployment, err = controllerDeployment(custom, &Snapshot{Digest: "abc123"})
	if err != nil {
		t.Fatalf("custom-key controllerDeployment() error = %v", err)
	}
	for _, v := range deployment.Spec.Template.Spec.Volumes {
		if v.Name == "notifications-slack" {
			if v.Secret.Items[0].Key != "url" || v.Secret.Items[0].Path != "webhook-url" {
				t.Fatalf("custom key mapping = %#v", v.Secret.Items)
			}
		}
	}
}

// Optional public TLS: the reference must wire the cert/key flags, mount the
// Secret, and switch the probes to HTTPS; omitting it keeps plain HTTP.
func TestControllerDeploymentPublicTLS(t *testing.T) {
	plain := testKubeNeuron()
	deployment, err := controllerDeployment(plain, &Snapshot{Digest: "d"})
	if err != nil {
		t.Fatal(err)
	}
	container := deployment.Spec.Template.Spec.Containers[0]
	for _, arg := range container.Args {
		if strings.Contains(arg, "public-tls") {
			t.Fatalf("plain-HTTP install must not pass public TLS args: %v", container.Args)
		}
	}
	if container.ReadinessProbe.HTTPGet.Scheme != corev1.URISchemeHTTP {
		t.Fatalf("plain install probe scheme = %v, want HTTP", container.ReadinessProbe.HTTPGet.Scheme)
	}

	withTLS := testKubeNeuron()
	withTLS.Spec.TLS.PublicServerSecretRef = &kubeneuronv1alpha1.SecretReference{Name: "fleet-public-tls"}
	deployment, err = controllerDeployment(withTLS, &Snapshot{Digest: "d"})
	if err != nil {
		t.Fatal(err)
	}
	container = deployment.Spec.Template.Spec.Containers[0]
	for _, arg := range []string{
		"--public-tls-cert=/var/run/secrets/kube-neuron/public-tls/tls.crt",
		"--public-tls-key=/var/run/secrets/kube-neuron/public-tls/tls.key",
	} {
		if !containsString(container.Args, arg) {
			t.Errorf("controller args missing %q: %v", arg, container.Args)
		}
	}
	volume := findVolume(deployment.Spec.Template.Spec.Volumes, "public-tls")
	if volume == nil || volume.Secret == nil || volume.Secret.SecretName != "fleet-public-tls" {
		t.Fatalf("public TLS volume = %#v", volume)
	}
	mount := findVolumeMount(container.VolumeMounts, "public-tls")
	if mount == nil || !mount.ReadOnly {
		t.Fatalf("public TLS mount = %#v, want read-only", mount)
	}
	if container.ReadinessProbe.HTTPGet.Scheme != corev1.URISchemeHTTPS ||
		container.LivenessProbe.HTTPGet.Scheme != corev1.URISchemeHTTPS ||
		container.StartupProbe.HTTPGet.Scheme != corev1.URISchemeHTTPS {
		t.Fatal("probes must use HTTPS when the public listener serves TLS")
	}
}

// Liveness waits for a start that migrates a large store: a restart rolls the
// migration back, and the next start builds its indexes again from the
// beginning. The startup probe allows at least 30 minutes, many times an
// index build on a full default volume, and asks what liveness asks, so an
// image that passes liveness, an earlier release's included, passes it too.
func TestControllerStartupProbeOutlastsAStoreMigration(t *testing.T) {
	postgres := testKubeNeuron()
	postgres.Spec.WorkflowStore = kubeneuronv1alpha1.WorkflowStoreSpec{
		Type:      "Postgres",
		SecretRef: &kubeneuronv1alpha1.SecretReference{Name: "fleet-postgres-dsn"},
	}
	withTLS := testKubeNeuron()
	withTLS.Spec.TLS.PublicServerSecretRef = &kubeneuronv1alpha1.SecretReference{Name: "fleet-public-tls"}
	for name, installation := range map[string]*kubeneuronv1alpha1.KubeNeuron{
		"sqlite": testKubeNeuron(), "postgres": postgres, "public TLS": withTLS,
	} {
		t.Run(name, func(t *testing.T) {
			deployment, err := controllerDeployment(installation, &Snapshot{Digest: "d"})
			if err != nil {
				t.Fatal(err)
			}
			container := deployment.Spec.Template.Spec.Containers[0]
			startup, liveness := container.StartupProbe, container.LivenessProbe
			if startup == nil || liveness == nil {
				t.Fatalf("startup probe %#v, liveness probe %#v", startup, liveness)
			}
			if !reflect.DeepEqual(startup.ProbeHandler, liveness.ProbeHandler) || startup.TimeoutSeconds != liveness.TimeoutSeconds {
				t.Fatalf("startup probe %#v asks other than liveness %#v", startup, liveness)
			}
			if budget := time.Duration(startup.FailureThreshold*startup.PeriodSeconds) * time.Second; budget < 30*time.Minute {
				t.Fatalf("startup probe allows %v, want at least 30m", budget)
			}
		})
	}
}

// A migration that builds an index on a large SQLite store sorts in temporary
// files. They go in the directory of the store, whose volume the controller
// checks for space first, whatever the image has at /var/tmp or /tmp.
func TestControllerSortsOnTheStoreVolume(t *testing.T) {
	deployment, err := controllerDeployment(testKubeNeuron(), &Snapshot{Digest: "d"})
	if err != nil {
		t.Fatal(err)
	}
	container := deployment.Spec.Template.Spec.Containers[0]
	tmp, _ := envValue(container.Env, "SQLITE_TMPDIR")
	var db string
	for _, arg := range container.Args {
		if value, ok := strings.CutPrefix(arg, "--db="); ok {
			db = value
		}
	}
	if tmp.Value == "" || tmp.Value != filepath.Dir(db) {
		t.Fatalf("SQLITE_TMPDIR = %q, want the directory of the store %q", tmp.Value, db)
	}

	postgres := testKubeNeuron()
	postgres.Spec.WorkflowStore = kubeneuronv1alpha1.WorkflowStoreSpec{
		Type:      "Postgres",
		SecretRef: &kubeneuronv1alpha1.SecretReference{Name: "fleet-postgres-dsn"},
	}
	deployment, err = controllerDeployment(postgres, &Snapshot{Digest: "d"})
	if err != nil {
		t.Fatal(err)
	}
	if tmp, i := envValue(deployment.Spec.Template.Spec.Containers[0].Env, "SQLITE_TMPDIR"); i >= 0 {
		t.Fatalf("PostgreSQL controller sets %v", tmp)
	}
}

func TestTLSRevisionRollsControllerAndAgents(t *testing.T) {
	installation := testKubeNeuron()
	revision := "tls-material-digest"
	deployment, err := controllerDeployment(installation, &Snapshot{Digest: "config"}, revision)
	if err != nil {
		t.Fatal(err)
	}
	agents := agentDaemonSet(installation, &Snapshot{Digest: "config"}, revision)
	if got := deployment.Spec.Template.Annotations["kubeneuron.io/tls-digest"]; got != revision {
		t.Fatalf("controller TLS digest = %q, want %q", got, revision)
	}
	if got := agents.Spec.Template.Annotations["kubeneuron.io/tls-digest"]; got != revision {
		t.Fatalf("agent TLS digest = %q, want %q", got, revision)
	}
}

// The controller runs as the distroless nonroot user; without fsGroup the
// SQLite store cannot write CSI-provisioned volumes (EBS mounts root-owned).
// Found on the first real EKS deployment — kind's permissive local-path
// storage masked it.
func TestControllerDeploymentNonRootWithFSGroup(t *testing.T) {
	deployment, err := controllerDeployment(testKubeNeuron(), &Snapshot{Digest: "d"})
	if err != nil {
		t.Fatal(err)
	}
	sc := deployment.Spec.Template.Spec.SecurityContext
	if sc == nil || sc.FSGroup == nil || *sc.FSGroup != 65532 ||
		sc.RunAsNonRoot == nil || !*sc.RunAsNonRoot ||
		sc.RunAsUser == nil || *sc.RunAsUser != 65532 {
		t.Fatalf("controller pod SecurityContext = %+v, want nonroot 65532 with fsGroup", sc)
	}
}

// A Postgres installation is stateless: DSN comes from a mounted Secret,
// there is no state PVC, and the DSN never appears in argv.
func TestControllerDeploymentPostgresStore(t *testing.T) {
	installation := testKubeNeuron()
	installation.Spec.WorkflowStore = kubeneuronv1alpha1.WorkflowStoreSpec{
		Type:      "Postgres",
		SecretRef: &kubeneuronv1alpha1.SecretReference{Name: "fleet-postgres-dsn"},
	}
	installation.Spec.TrainingReports = true
	service := controllerService(installation)
	if service.Spec.PublishNotReadyAddresses {
		t.Fatal("training Service publishes standby addresses")
	}
	if target := service.Spec.Ports[0].TargetPort.StrVal; target != "api" {
		t.Fatalf("PostgreSQL Service sends the API to %q, want api", target)
	}
	deployment, err := controllerDeployment(installation, &Snapshot{Digest: "d"})
	if err != nil {
		t.Fatal(err)
	}
	container := deployment.Spec.Template.Spec.Containers[0]
	if probe := container.ReadinessProbe; probe == nil || probe.HTTPGet == nil || probe.HTTPGet.Path != "/readyz" {
		t.Fatal("Postgres controller readiness must follow the leader check")
	}
	for _, arg := range []string{
		"--store=postgres",
		"--leader-elect",
		"--training-report-listen=:8444",
		"--postgres-dsn-file=/var/run/secrets/kube-neuron/postgres-dsn/dsn",
	} {
		if !containsString(container.Args, arg) {
			t.Errorf("controller args missing %q: %v", arg, container.Args)
		}
	}
	for _, arg := range container.Args {
		if strings.Contains(arg, "postgres://") {
			t.Fatalf("DSN leaked into argv: %v", container.Args)
		}
	}
	if findVolume(deployment.Spec.Template.Spec.Volumes, "state") != nil {
		t.Fatal("Postgres deployment must not mount a state PVC")
	}
	// Pair mode: both replicas take traffic, the standby carries it to the
	// leader with a token of the pair audience and checks the leader
	// against the server CA.
	// Environment, not flags, so an older controller image ignores them.
	for name, value := range map[string]string{
		"KUBENEURON_API_LISTEN":          ":8090",
		"KUBENEURON_PAIR_LISTEN":         ":9444",
		"KUBENEURON_PAIR_TOKEN_FILE":     "/var/run/secrets/kube-neuron/pair/token",
		"KUBENEURON_PAIR_SERVER_CA_FILE": "/var/run/secrets/kube-neuron/server-ca/ca.crt",
	} {
		if env, i := envValue(container.Env, name); i < 0 || env.Value != value {
			t.Errorf("controller env %s = %q, want %q", name, env.Value, value)
		}
	}
	for _, arg := range container.Args {
		if strings.HasPrefix(arg, "--api-listen") || strings.HasPrefix(arg, "--pair-") {
			t.Errorf("controller arg %q: an older controller image exits on it", arg)
		}
	}
	if port := findPort(container.Ports, "api"); port == nil || port.ContainerPort != controllerAPIPort {
		t.Fatalf("api port = %#v", port)
	}
	if port := findPort(container.Ports, "pair"); port == nil || port.ContainerPort != controllerPairPort {
		t.Fatalf("pair port = %#v", port)
	}
	if container.ReadinessProbe.TimeoutSeconds < 3 {
		t.Fatalf("readiness timeout %ds is shorter than the standby's store check", container.ReadinessProbe.TimeoutSeconds)
	}
	token := findVolume(deployment.Spec.Template.Spec.Volumes, "pair-token")
	if token == nil || token.Projected == nil || len(token.Projected.Sources) != 1 ||
		token.Projected.Sources[0].ServiceAccountToken == nil ||
		token.Projected.Sources[0].ServiceAccountToken.Audience != "kubeneuron-controller-pair" ||
		!reflect.DeepEqual(token.Projected.Sources[0].ServiceAccountToken.ExpirationSeconds, ptr.To(int64(3600))) {
		t.Fatalf("pair token volume = %#v", token)
	}
	serverCA := findVolume(deployment.Spec.Template.Spec.Volumes, "server-ca")
	if serverCA == nil || serverCA.Secret == nil || serverCA.Secret.SecretName != installation.Spec.TLS.ServerCASecretRef.Name {
		t.Fatalf("server CA volume = %#v", serverCA)
	}
	for _, mount := range []string{"pair-token", "server-ca"} {
		if m := findVolumeMount(container.VolumeMounts, mount); m == nil || !m.ReadOnly {
			t.Fatalf("mount %s = %#v", mount, m)
		}
	}
	dsn := findVolume(deployment.Spec.Template.Spec.Volumes, "postgres-dsn")
	if dsn == nil || dsn.Secret == nil || dsn.Secret.SecretName != "fleet-postgres-dsn" {
		t.Fatalf("postgres DSN volume = %#v", dsn)
	}
	if _, ok := deployment.Spec.Template.Annotations[storageRequestAnnotation]; ok {
		t.Fatal("Postgres deployment must not carry the SQLite storage annotation")
	}
	// The two properties that together prevented config changes from ever
	// applying on a real HA cluster: a RollingUpdate under leader election
	// deadlocks (only the leader is Ready), and the config-digest on the pod
	// template is what triggered that rollout.
	if deployment.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType {
		t.Fatalf("Postgres controller strategy = %q, want Recreate so an image upgrade cannot deadlock under leader election", deployment.Spec.Strategy.Type)
	}
	if got := deployment.Spec.Template.Annotations["kubeneuron.io/config-digest"]; got != "" {
		t.Fatalf("Postgres pod template config-digest = %q, want it absent so config changes reload in place instead of rolling", got)
	}
}

func TestAgentDaemonSetHostToolingMounts(t *testing.T) {
	installation := testKubeNeuron()
	installation.Spec.Agent.HostTooling = &kubeneuronv1alpha1.HostToolingSpec{
		ScriptsDir: "/etc/kube-neuron-host/scripts",
	}
	agents := agentDaemonSet(installation, &Snapshot{Digest: "abc123"})
	container := agents.Spec.Template.Spec.Containers[0]

	joined := strings.Join(container.Args, "\n")
	for _, want := range []string{"--require-real-driver", "--scripts-dir=/etc/kube-neuron/scripts"} {
		if !strings.Contains(joined, want) {
			t.Errorf("agent args missing %q: %q", want, container.Args)
		}
	}

	envByName := map[string]string{}
	for _, env := range container.Env {
		envByName[env.Name] = env.Value
	}
	if !strings.HasPrefix(envByName["PATH"], "/host/nvidia/bin:") {
		t.Errorf("PATH = %q, want /host/nvidia/bin first", envByName["PATH"])
	}
	if envByName["LD_LIBRARY_PATH"] != "/host/nvidia/lib/0" {
		t.Errorf("LD_LIBRARY_PATH = %q, want default single lib mount", envByName["LD_LIBRARY_PATH"])
	}

	for name, hostPath := range map[string]string{
		"nvidia-bin":   "/usr/bin",
		"nvidia-lib-0": "/usr/lib64",
		"scripts":      "/etc/kube-neuron-host/scripts",
	} {
		mount := findVolumeMount(container.VolumeMounts, name)
		if mount == nil || !mount.ReadOnly {
			t.Fatalf("host-tooling mount %s = %#v, want read-only", name, mount)
		}
		volume := findVolume(agents.Spec.Template.Spec.Volumes, name)
		if volume == nil || volume.HostPath == nil || volume.HostPath.Path != hostPath {
			t.Fatalf("host-tooling volume %s = %#v, want hostPath %s", name, volume, hostPath)
		}
		if volume.HostPath.Type == nil || *volume.HostPath.Type != corev1.HostPathDirectory {
			t.Fatalf("host-tooling volume %s type = %v, want Directory (fail loud on a wrong AMI)", name, volume.HostPath.Type)
		}
	}

	loaderMounts := 0
	for _, mount := range container.VolumeMounts {
		if mount.Name == "nvidia-lib-0" && mount.MountPath == "/lib64" && mount.ReadOnly {
			loaderMounts++
		}
	}
	if loaderMounts != 1 {
		t.Fatalf("ELF-loader mount of nvidia-lib-0 at /lib64 = %d, want 1 (exec of a dynamic nvidia-smi needs PT_INTERP)", loaderMounts)
	}

	// Without hostTooling the DaemonSet is byte-identical to before: no
	// extra args, env, mounts, or volumes on CPU-only installs.
	plain := agentDaemonSet(testKubeNeuron(), &Snapshot{Digest: "abc123"})
	plainContainer := plain.Spec.Template.Spec.Containers[0]
	if strings.Contains(strings.Join(plainContainer.Args, "\n"), "require-real-driver") {
		t.Error("plain install unexpectedly requires the real driver")
	}
	for _, env := range plainContainer.Env {
		if env.Name == "PATH" || env.Name == "LD_LIBRARY_PATH" {
			t.Errorf("plain install sets %s", env.Name)
		}
	}
	for _, name := range []string{"nvidia-bin", "nvidia-lib-0", "scripts"} {
		if findVolume(plain.Spec.Template.Spec.Volumes, name) != nil {
			t.Errorf("plain install carries host-tooling volume %s", name)
		}
	}
}

func TestControllerDeploymentNotificationChannelWiring(t *testing.T) {
	installation := testKubeNeuron()
	installation.Spec.Notifications.Webhook = &kubeneuronv1alpha1.SecretReference{Name: "notify-hook"}
	installation.Spec.Notifications.PagerDuty = &kubeneuronv1alpha1.SecretReference{Name: "pd-key"}
	deployment, err := controllerDeployment(installation, &Snapshot{Digest: "abc123"})
	if err != nil {
		t.Fatal(err)
	}
	container := deployment.Spec.Template.Spec.Containers[0]
	joined := strings.Join(container.Args, "\n")
	for _, want := range []string{
		"--notify-webhook-url-file=/var/run/secrets/kube-neuron/notifications-webhook/url",
		"--notify-webhook-token-file=/var/run/secrets/kube-neuron/notifications-webhook/token",
		"--pagerduty-routing-key-file=/var/run/secrets/kube-neuron/notifications-pagerduty/routing-key",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("controller args missing %q", want)
		}
	}
	for volume, secret := range map[string]string{
		"notifications-webhook":   "notify-hook",
		"notifications-pagerduty": "pd-key",
	} {
		mount := findVolumeMount(container.VolumeMounts, volume)
		if mount == nil || !mount.ReadOnly {
			t.Fatalf("mount %s = %#v, want read-only", volume, mount)
		}
		vol := findVolume(deployment.Spec.Template.Spec.Volumes, volume)
		if vol == nil || vol.Secret == nil || vol.Secret.SecretName != secret {
			t.Fatalf("volume %s = %#v, want Secret %s", volume, vol, secret)
		}
	}

	// Without the references there are no mounts and no flags.
	plain, err := controllerDeployment(testKubeNeuron(), &Snapshot{Digest: "abc123"})
	if err != nil {
		t.Fatal(err)
	}
	plainJoined := strings.Join(plain.Spec.Template.Spec.Containers[0].Args, "\n")
	if strings.Contains(plainJoined, "notify-webhook") || strings.Contains(plainJoined, "pagerduty") {
		t.Fatalf("plain install carries notification-channel flags: %s", plainJoined)
	}
}

func TestControllerDeploymentAuthWiring(t *testing.T) {
	installation := testKubeNeuron()
	installation.Spec.Auth = &kubeneuronv1alpha1.AuthSpec{
		Users: &kubeneuronv1alpha1.SecretReference{Name: "panel-users"},
		OIDC: &kubeneuronv1alpha1.OIDCSpec{
			IssuerURL: "https://sso.example.com/realms/prod",
			ClientID:  "kubeneuron-panel",
			ClientSecretRef: kubeneuronv1alpha1.SecretReference{
				Name: "oidc-client",
			},
			RedirectURL:         "https://panel.example.com/api/v1/auth/oidc/callback",
			AllowedEmailDomains: []string{"example.com"},
		},
	}
	deployment, err := controllerDeployment(installation, &Snapshot{Digest: "abc123"})
	if err != nil {
		t.Fatal(err)
	}
	container := deployment.Spec.Template.Spec.Containers[0]
	joined := strings.Join(container.Args, "\n")
	for _, want := range []string{
		"--auth-users-dir=/var/run/secrets/kube-neuron/auth-users",
		"--oidc-issuer=https://sso.example.com/realms/prod",
		"--oidc-client-id=kubeneuron-panel",
		"--oidc-redirect-url=https://panel.example.com/api/v1/auth/oidc/callback",
		"--oidc-client-secret-file=/var/run/secrets/kube-neuron/oidc/client-secret",
		"--oidc-allowed-email-domains=example.com",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("controller args missing %q", want)
		}
	}
	for volume, secret := range map[string]string{
		"auth-users":  "panel-users",
		"oidc-client": "oidc-client",
	} {
		mount := findVolumeMount(container.VolumeMounts, volume)
		if mount == nil || !mount.ReadOnly {
			t.Fatalf("mount %s = %#v, want read-only", volume, mount)
		}
		vol := findVolume(deployment.Spec.Template.Spec.Volumes, volume)
		if vol == nil || vol.Secret == nil || vol.Secret.SecretName != secret {
			t.Fatalf("volume %s = %#v, want Secret %s", volume, vol, secret)
		}
	}

	plain, err := controllerDeployment(testKubeNeuron(), &Snapshot{Digest: "abc123"})
	if err != nil {
		t.Fatal(err)
	}
	plainJoined := strings.Join(plain.Spec.Template.Spec.Containers[0].Args, "\n")
	if strings.Contains(plainJoined, "auth-users") || strings.Contains(plainJoined, "oidc") {
		t.Fatalf("plain install carries auth flags: %s", plainJoined)
	}
}

// Round-8 (N4 retirement): arming is controller-served data, never rendered
// into the DaemonSet. An Enabled install arms nothing at the workload level —
// no --enable-destructive-actions arg, no blast-radius narrowing — because
// the agent adopts the controller's per-node arming answer at registration,
// and ONE DaemonSet covers the whole fleet.
func TestEnabledInstallRendersNoWorkloadLevelArming(t *testing.T) {
	installation := testKubeNeuron()
	installation.Spec.Agent.NodeSelector = map[string]string{"gpu": "true"}
	installation.Spec.Safety.ExecutionMode = kubeneuronv1alpha1.ExecutionModeEnabled
	installation.Spec.Safety.DestructiveExecution = &kubeneuronv1alpha1.DestructiveExecutionSpec{
		NodeSelector:    map[string]string{"kubeneuron.io/destructive": "true"},
		Acknowledgement: "I understand these nodes may be reset, rebooted, or destroyed",
	}
	ds := agentDaemonSet(installation, &Snapshot{Digest: "abc123"})
	if strings.Contains(strings.Join(ds.Spec.Template.Spec.Containers[0].Args, "\n"), "enable-destructive-actions") {
		t.Fatal("arming must be controller-served, never a DaemonSet arg")
	}
	if len(ds.Spec.Template.Spec.NodeSelector) != 1 || ds.Spec.Template.Spec.NodeSelector["gpu"] != "true" {
		t.Fatalf("node selector = %v, want ONLY the base agent selector (no blast-radius narrowing)", ds.Spec.Template.Spec.NodeSelector)
	}
	if ds.Spec.Template.Spec.Affinity != nil {
		t.Fatalf("affinity = %+v, want none — one DaemonSet covers the whole fleet", ds.Spec.Template.Spec.Affinity)
	}
}

func TestEnabledRequiresDeclaredDestructiveNodes(t *testing.T) {
	base := func() *kubeneuronv1alpha1.KubeNeuron {
		k := testKubeNeuron()
		k.Spec.Safety.ExecutionMode = kubeneuronv1alpha1.ExecutionModeEnabled
		return k
	}
	ack := "I understand these nodes may be reset, rebooted, or destroyed"

	for _, tt := range []struct {
		name    string
		mutate  func(*kubeneuronv1alpha1.KubeNeuron)
		wantErr string
	}{
		{"no block at all", func(k *kubeneuronv1alpha1.KubeNeuron) {}, "requires spec.safety.destructiveExecution"},
		{"empty selector", func(k *kubeneuronv1alpha1.KubeNeuron) {
			k.Spec.Safety.DestructiveExecution = &kubeneuronv1alpha1.DestructiveExecutionSpec{Acknowledgement: ack}
		}, "must name the permitted nodes"},
		{"wrong acknowledgement", func(k *kubeneuronv1alpha1.KubeNeuron) {
			k.Spec.Safety.DestructiveExecution = &kubeneuronv1alpha1.DestructiveExecutionSpec{
				NodeSelector: map[string]string{"lab": "true"}, Acknowledgement: "yes",
			}
		}, "must read exactly"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := base()
			tt.mutate(k)
			err := validateRuntimeSupport(k)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want one containing %q", err, tt.wantErr)
			}
		})
	}

	// Fully declared: accepted, and the compiled snapshot leaves dry-run.
	k := base()
	k.Spec.Safety.DestructiveExecution = &kubeneuronv1alpha1.DestructiveExecutionSpec{
		NodeSelector: map[string]string{"kubeneuron.io/destructive": "true"}, Acknowledgement: ack,
	}
	if err := validateRuntimeSupport(k); err != nil {
		t.Fatalf("fully declared install rejected: %v", err)
	}
	policies, playbooks := testPolicyFixture()
	snapshot, err := CompileSnapshot(k, policies, playbooks, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(snapshot.PoliciesYAML), "dry_run: false") {
		t.Fatalf("compiled safety did not leave dry-run:\n%s", snapshot.PoliciesYAML)
	}
	// The controller refuses a live file config without a blast radius (#43);
	// the operator's compiled snapshot must always carry one and load.
	path := filepath.Join(t.TempDir(), "policies.yaml")
	if err := os.WriteFile(path, snapshot.PoliciesYAML, 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.Load(path)
	if err != nil {
		t.Fatalf("the controller rejects the operator's live snapshot: %v", err)
	}
	if loaded.Safety.DryRun || loaded.Safety.DestructiveExecutionNodeSelector["kubeneuron.io/destructive"] != "true" || loaded.Safety.DestructiveExecutionAllNodes {
		t.Fatalf("compiled safety = %+v, want live and confined to the declared selector", loaded.Safety)
	}
}

func TestHostToolingPassesTheDCGMEndpoint(t *testing.T) {
	installation := testKubeNeuron()
	installation.Spec.Agent.HostTooling = &kubeneuronv1alpha1.HostToolingSpec{
		DCGMEndpoint: "nvidia-dcgm.gpu-operator.svc:5555",
	}
	armed := agentDaemonSet(installation, &Snapshot{Digest: "abc123"})
	if !strings.Contains(strings.Join(armed.Spec.Template.Spec.Containers[0].Args, "\n"),
		"--nvidia-dcgm-endpoint=nvidia-dcgm.gpu-operator.svc:5555") {
		t.Fatalf("agent args missing the DCGM endpoint: %v", armed.Spec.Template.Spec.Containers[0].Args)
	}

	// Host tooling without an endpoint leaves the probe local: the flag is
	// absent rather than empty, so dcgmi keeps its own default.
	plain := testKubeNeuron()
	plain.Spec.Agent.HostTooling = &kubeneuronv1alpha1.HostToolingSpec{}
	local := agentDaemonSet(plain, &Snapshot{Digest: "abc123"})
	if strings.Contains(strings.Join(local.Spec.Template.Spec.Containers[0].Args, "\n"), "nvidia-dcgm-endpoint") {
		t.Fatal("agent carries a DCGM endpoint flag without one configured")
	}
}

// The operator must translate spec.cloud into the controller flags and the
// IRSA annotation, or node recycling cannot be enabled through the CR.
func TestControllerCloudWiring(t *testing.T) {
	installation := testKubeNeuron()
	installation.Spec.Cloud = &kubeneuronv1alpha1.CloudSpec{
		Provider: "aws",
		AWS: &kubeneuronv1alpha1.AWSCloudSpec{
			ClusterName: "training",
			Region:      "us-east-1",
			IAMRoleARN:  "arn:aws:iam::123:role/kubeneuron-recycle",
		},
	}
	deployment, err := controllerDeployment(installation, &Snapshot{Digest: "d"})
	if err != nil {
		t.Fatal(err)
	}
	container := deployment.Spec.Template.Spec.Containers[0]
	found := false
	for _, env := range container.Env {
		if env.Name == "KUBENEURON_EKS_CLUSTER" && env.Value == "training" {
			found = true
		}
	}
	if !found {
		t.Fatal("controller missing configured EKS cluster")
	}
	args := container.Args
	for _, want := range []string{"--cloud-provider=aws", "--cloud-region=us-east-1"} {
		if !containsString(args, want) {
			t.Fatalf("controller args %v missing %q", args, want)
		}
	}
	sa := controllerServiceAccount(installation)
	if got := sa.Annotations["eks.amazonaws.com/role-arn"]; got != "arn:aws:iam::123:role/kubeneuron-recycle" {
		t.Fatalf("SA IRSA annotation = %q, want the role ARN", got)
	}
}

// The interruption queue reaches the controller only when it is set.
func TestControllerInterruptionQueueWiring(t *testing.T) {
	const url = "https://sqs.us-east-1.amazonaws.com/123456789012/kubeneuron-interruptions"
	queueEnv := func(aws *kubeneuronv1alpha1.AWSCloudSpec) string {
		installation := testKubeNeuron()
		installation.Spec.Cloud = &kubeneuronv1alpha1.CloudSpec{Provider: "aws", AWS: aws}
		deployment, err := controllerDeployment(installation, &Snapshot{Digest: "d"})
		if err != nil {
			t.Fatal(err)
		}
		for _, env := range deployment.Spec.Template.Spec.Containers[0].Env {
			if env.Name == "KUBENEURON_AWS_INTERRUPTION_QUEUE_URL" {
				return env.Value
			}
		}
		return ""
	}
	if got := queueEnv(&kubeneuronv1alpha1.AWSCloudSpec{ClusterName: "training", InterruptionQueueURL: url}); got != url {
		t.Fatalf("queue env = %q, want %q", got, url)
	}
	if got := queueEnv(&kubeneuronv1alpha1.AWSCloudSpec{ClusterName: "training"}); got != "" {
		t.Fatalf("queue env without a queue = %q, want none", got)
	}
}

// With no cloud configured the flags and annotation must be absent — recycling
// stays off and fails closed at execution.
func TestControllerNoCloudByDefault(t *testing.T) {
	deployment, err := controllerDeployment(testKubeNeuron(), &Snapshot{Digest: "d"})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range deployment.Spec.Template.Spec.Containers[0].Args {
		if strings.HasPrefix(a, "--cloud-provider") {
			t.Fatalf("cloud must be off by default, found %q", a)
		}
	}
	if _, ok := controllerServiceAccount(testKubeNeuron()).Annotations["eks.amazonaws.com/role-arn"]; ok {
		t.Fatal("no IRSA annotation without spec.cloud")
	}
}

func TestTrainingReportPortOptIn(t *testing.T) {
	installation := testKubeNeuron()
	for _, enabled := range []bool{false, true, false} {
		installation.Spec.TrainingReports = enabled
		deployment, err := controllerDeployment(installation, &Snapshot{Digest: "config"})
		if err != nil {
			t.Fatal(err)
		}
		container := deployment.Spec.Template.Spec.Containers[0]
		listens := false
		for _, arg := range container.Args {
			if arg == "--training-report-listen=:8444" {
				listens = true
			}
		}
		exposed := false
		for _, port := range container.Ports {
			if port.Name == "training-https" && port.ContainerPort == 8444 {
				exposed = true
			}
		}
		routed := false
		for _, port := range controllerService(installation).Spec.Ports {
			if port.Port == 8444 && port.TargetPort == intstr.FromString("training-https") {
				routed = true
			}
		}
		if listens != enabled || exposed != enabled || routed != enabled {
			t.Fatalf("enabled=%v listens=%v containerPort=%v servicePort=%v", enabled, listens, exposed, routed)
		}
	}
}

// The agent reads the GPUs through the NVIDIA container runtime, unprivileged
// and without host paths, unless deviceAccess is None. A privileged agent,
// with node-level actions, gets a real driver only from the host tooling its
// owner declared, never from the runtime.
// A RuntimeClass the owner names reaches every agent Pod, with or without
// node-level actions, and changes nothing else; unset, the Pods have none.
func TestAgentRuntimeClassName(t *testing.T) {
	for _, nodeActions := range []bool{false, true} {
		for _, name := range []string{"", "nvidia"} {
			t.Run(fmt.Sprintf("node-level actions %t, runtime class %q", nodeActions, name), func(t *testing.T) {
				installation := testKubeNeuron()
				installation.Spec.Safety.NodeLevelActions = nodeActions
				base := agentDaemonSets(installation, &Snapshot{})
				installation.Spec.Agent.RuntimeClassName = name
				for i, ds := range agentDaemonSets(installation, &Snapshot{}) {
					pod := ds.Spec.Template.Spec
					if got := ptr.Deref(pod.RuntimeClassName, ""); got != name || name == "" && pod.RuntimeClassName != nil {
						t.Fatalf("%s: runtimeClassName = %v, want %q", ds.Name, pod.RuntimeClassName, name)
					}
					pod.RuntimeClassName = nil
					if !equality.Semantic.DeepEqual(pod, base[i].Spec.Template.Spec) {
						t.Fatalf("%s: the RuntimeClass changed more than the Pod's runtimeClassName", ds.Name)
					}
				}
			})
		}
	}
}

// A deliberate contract: with node-level actions the agent runs privileged and
// may act on the GPUs, so it reads them only through the host tooling its owner
// declared, which arms --require-real-driver. Without spec.agent.hostTooling it
// gets no GPU from the container runtime either, whatever deviceAccess says,
// and reports none; the operator names that from the spec. Giving such an
// agent the runtime's GPUs is a design change, not a fix of this render.
func TestNodeLevelActionsWithoutHostToolingGiveTheAgentNoGPU(t *testing.T) {
	for _, access := range []kubeneuronv1alpha1.AgentDeviceAccess{"", kubeneuronv1alpha1.DeviceAccessNvidiaRuntime, kubeneuronv1alpha1.DeviceAccessNone} {
		installation := testKubeNeuron()
		installation.Spec.Safety.NodeLevelActions = true
		installation.Spec.Agent.HostTooling = nil
		installation.Spec.Agent.DeviceAccess = access
		for _, ds := range agentDaemonSets(installation, &Snapshot{Digest: "abc123"}) {
			c := ds.Spec.Template.Spec.Containers[0]
			if !*c.SecurityContext.Privileged || !slices.Contains(c.Args, "--enable-node-level-actions") {
				t.Fatalf("deviceAccess %q, %s: not the privileged node-level agent: %v %+v", access, ds.Name, c.Args, c.SecurityContext)
			}
			for _, arg := range c.Args {
				if arg == "--nvidia-runtime-devices" || arg == "--require-real-driver" || arg == "--fake-gpu" {
					t.Fatalf("deviceAccess %q, %s: argument %s", access, ds.Name, arg)
				}
			}
			for _, e := range c.Env {
				if strings.HasPrefix(e.Name, "NVIDIA_") {
					t.Fatalf("deviceAccess %q, %s: asks the container runtime for GPUs with %s=%s", access, ds.Name, e.Name, e.Value)
				}
			}
			for _, m := range c.VolumeMounts {
				if strings.HasPrefix(m.MountPath, "/host/nvidia") || m.MountPath == "/lib64" {
					t.Fatalf("deviceAccess %q, %s: mounts host tooling at %s", access, ds.Name, m.MountPath)
				}
			}
		}
	}
}

func TestAgentDeviceAccess(t *testing.T) {
	cases := []struct {
		name        string
		access      kubeneuronv1alpha1.AgentDeviceAccess
		nodeActions bool
		hostTooling bool
		runtime     bool
		hostMounts  bool
	}{
		{"default", "", false, false, true, false},
		{"NvidiaRuntime", kubeneuronv1alpha1.DeviceAccessNvidiaRuntime, false, false, true, false},
		{"NvidiaRuntime, host tooling without node-level actions", kubeneuronv1alpha1.DeviceAccessNvidiaRuntime, false, true, true, false},
		{"NvidiaRuntime, node-level actions", kubeneuronv1alpha1.DeviceAccessNvidiaRuntime, true, false, false, false},
		{"NvidiaRuntime, node-level actions and host tooling", kubeneuronv1alpha1.DeviceAccessNvidiaRuntime, true, true, false, true},
		{"None", kubeneuronv1alpha1.DeviceAccessNone, false, false, false, false},
		{"None, host tooling without node-level actions", kubeneuronv1alpha1.DeviceAccessNone, false, true, false, false},
		{"None, node-level actions and host tooling", kubeneuronv1alpha1.DeviceAccessNone, true, true, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			installation := testKubeNeuron()
			installation.Spec.Safety.NodeLevelActions = tc.nodeActions
			installation.Spec.Agent.DeviceAccess = tc.access
			if tc.hostTooling {
				installation.Spec.Agent.HostTooling = &kubeneuronv1alpha1.HostToolingSpec{}
			}
			for _, ds := range agentDaemonSets(installation, &Snapshot{}) {
				pod := ds.Spec.Template.Spec
				c := pod.Containers[0]
				env := map[string]string{}
				for _, e := range c.Env {
					env[e.Name] = e.Value
				}
				runtime := slices.Contains(c.Args, "--nvidia-runtime-devices")
				if runtime != tc.runtime || (env["NVIDIA_VISIBLE_DEVICES"] == "all") != tc.runtime ||
					(env["NVIDIA_DRIVER_CAPABILITIES"] == "utility") != tc.runtime {
					t.Fatalf("%s: runtime devices = %t, env %v, want %t", ds.Name, runtime, env, tc.runtime)
				}
				var hostMounts bool
				for _, m := range c.VolumeMounts {
					hostMounts = hostMounts || strings.HasPrefix(m.MountPath, "/host/nvidia") || m.MountPath == "/lib64"
				}
				if hostMounts != tc.hostMounts || slices.Contains(c.Args, "--require-real-driver") != tc.hostMounts {
					t.Fatalf("%s: host tooling mounted = %t, want %t", ds.Name, hostMounts, tc.hostMounts)
				}
				if !tc.nodeActions && (*c.SecurityContext.Privileged || pod.HostPID || !*c.SecurityContext.ReadOnlyRootFilesystem) {
					t.Fatalf("%s: agent is not unprivileged with a read-only root: %+v", ds.Name, c.SecurityContext)
				}
			}
		})
	}
}
