// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/utils/ptr"
	sigsyaml "sigs.k8s.io/yaml"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
	"github.com/kubeneuron/kubeneuron/internal/config"
)

func draEnabled() *kubeneuronv1alpha1.TopologyClassifierSpec {
	return &kubeneuronv1alpha1.TopologyClassifierSpec{DRA: &kubeneuronv1alpha1.TopologyClassifierDRASpec{Enabled: true}}
}

// The topology classifier has no switch; only its DRA read is opt-in. An
// omitted block, an empty block and an explicit dra.enabled=false must all
// compile to nothing — and to the SAME digest as an installation that never
// heard of the field — so no controller starts reading resource.k8s.io as a
// side effect of an upgrade.
func TestCompileSnapshotOmitsTopologyClassifierUnlessDRAEnabled(t *testing.T) {
	compile := func(t *testing.T, spec *kubeneuronv1alpha1.TopologyClassifierSpec) (*config.TopologyClassifier, string, string) {
		t.Helper()
		installation := testKubeNeuron()
		installation.Spec.Safety.TopologyClassifier = spec
		policies, playbooks := testPolicyFixture()
		snapshot, err := CompileSnapshot(installation, policies, playbooks, nil, nil, nil)
		if err != nil {
			t.Fatalf("CompileSnapshot() error = %v", err)
		}
		var compiled config.Config
		if err := yaml.Unmarshal(snapshot.PoliciesYAML, &compiled); err != nil {
			t.Fatalf("unmarshal compiled policies: %v", err)
		}
		return compiled.Safety.TopologyClassifier, string(snapshot.PoliciesYAML), snapshot.Digest
	}

	tc, yamlText, baseline := compile(t, nil)
	if tc != nil || strings.Contains(yamlText, "topology_classifier") {
		t.Fatalf("an omitted block must leave no trace in the snapshot:\n%s", yamlText)
	}
	for name, spec := range map[string]*kubeneuronv1alpha1.TopologyClassifierSpec{
		"empty block":  {},
		"dra omitted":  {DRA: nil},
		"dra disabled": {DRA: &kubeneuronv1alpha1.TopologyClassifierDRASpec{Enabled: false}},
	} {
		tc, yamlText, digest := compile(t, spec)
		if tc != nil || strings.Contains(yamlText, "topology_classifier") || strings.Contains(yamlText, "dra") {
			t.Fatalf("%s must leave no trace in the snapshot:\n%s", name, yamlText)
		}
		if digest != baseline {
			t.Fatalf("%s must compile to the same digest as an absent block", name)
		}
	}

	tc, yamlText, enabledDigest := compile(t, draEnabled())
	if tc == nil || !tc.DRA.Enabled {
		t.Fatalf("compiled topology classifier = %+v, want DRA enabled", tc)
	}
	if !strings.Contains(yamlText, "topology_classifier:") || !strings.Contains(yamlText, "enabled: true") {
		t.Fatalf("enabled DRA discovery left no key in the snapshot:\n%s", yamlText)
	}
	if enabledDigest == baseline {
		t.Fatal("enabling DRA discovery must change the digest so the controller rolls")
	}
	if topologyDRADiscoveryEnabled(testKubeNeuron()) {
		t.Fatal("the RBAC predicate must be off by default")
	}
	enabled := testKubeNeuron()
	enabled.Spec.Safety.TopologyClassifier = draEnabled()
	if !topologyDRADiscoveryEnabled(enabled) {
		t.Fatal("the RBAC predicate must follow dra.enabled")
	}
}

var draReadOnlyRule = rbacv1.PolicyRule{APIGroups: []string{"resource.k8s.io"}, Resources: []string{"resourceslices"}, Verbs: []string{"list"}}

// claimReadRule is the base role's one rule of the group: the
// evict_gpu_workload step gets, one by one, the claims the Pods on its node
// reference. Every installation holds it (TestControllerPermissionsAreTheListedOnes).
var claimReadRule = rbacv1.PolicyRule{APIGroups: []string{"resource.k8s.io"}, Resources: []string{"resourceclaims"}, Verbs: []string{"get"}}

// draRules returns the rules of the group other than the base claim read.
func draRules(rules []rbacv1.PolicyRule) []rbacv1.PolicyRule {
	var out []rbacv1.PolicyRule
	for _, rule := range rules {
		if reflect.DeepEqual(rule, claimReadRule) {
			continue
		}
		if containsString(rule.APIGroups, "resource.k8s.io") || containsString(rule.APIGroups, "*") {
			out = append(out, rule)
		}
	}
	return out
}

// TestControllerRBACDRARuleFollowsTopologyClassifierPolicy pins the one
// privilege DRA discovery costs: the read-only resourceslices rule of the DRA
// role, which the controller is bound to ONLY while the installation
// explicitly enabled spec.safety.topologyClassifier.dra. Every other shape
// holds no rule on the group but the base claim read, and nothing else the
// controller holds changes.
func TestControllerRBACDRARuleFollowsTopologyClassifierPolicy(t *testing.T) {
	baseline := controllerClusterRules(testKubeNeuron())
	if rules := draRules(baseline); len(rules) != 0 {
		t.Fatalf("the default controller's cluster roles hold a resource.k8s.io rule: %#v", rules)
	}
	if n := countRule(baseline, claimReadRule); n != 1 {
		t.Fatalf("the default controller's cluster roles hold the claim read %d times, want once", n)
	}
	for name, spec := range map[string]*kubeneuronv1alpha1.TopologyClassifierSpec{
		"omitted":      nil,
		"empty":        {},
		"dra disabled": {DRA: &kubeneuronv1alpha1.TopologyClassifierDRASpec{Enabled: false}},
	} {
		installation := testKubeNeuron()
		installation.Spec.Safety.TopologyClassifier = spec
		role := controllerClusterRules(installation)
		if !reflect.DeepEqual(role, baseline) {
			t.Fatalf("%s: the controller's cluster rules differ from the default:\n got %#v\nwant %#v", name, role, baseline)
		}
	}

	installation := testKubeNeuron()
	installation.Spec.Safety.TopologyClassifier = draEnabled()
	role := controllerClusterRules(installation)
	if len(role) != len(baseline)+1 {
		t.Fatalf("enabled ClusterRole has %d rules, want %d: exactly one DRA rule is added", len(role), len(baseline)+1)
	}
	for i, rule := range baseline {
		if !reflect.DeepEqual(role[i], rule) {
			t.Fatalf("rule %d changed under DRA discovery: %#v, want %#v", i, role[i], rule)
		}
	}
	got := draRules(role)
	if len(got) != 1 || !reflect.DeepEqual(got[0], draReadOnlyRule) {
		t.Fatalf("DRA rules = %#v, want exactly %#v", got, draReadOnlyRule)
	}
	// The DRA rule is the only thing the policy adds, and the checkpoint
	// policy adds only its own role's rule, so the two compose without
	// touching each other.
	installation.Spec.Safety.CheckpointCoordination = &kubeneuronv1alpha1.CheckpointCoordinationSpec{Enabled: true, Namespaces: []string{"ml"}}
	both := controllerClusterRules(installation)
	if !reflect.DeepEqual(draRules(both), got) || len(both) != len(role)+1 {
		t.Fatalf("checkpoint policy changed the DRA grant: %#v", both)
	}
}

// TestDRAGrantsAreReadOnlyEverywhere is the least-privilege pin for Dynamic
// Resource Allocation across the whole deliverable: the operator holds no
// rule of the group, as it binds the controller's DRA role, whose one rule is
// read-only; besides the base role's get on resourceclaims, no role, chart or
// generated rule anywhere grants a write verb, a wildcard, or any other
// resource.k8s.io resource.
func TestDRAGrantsAreReadOnlyEverywhere(t *testing.T) {
	readOnly := map[string]bool{"get": true, "list": true, "watch": true}
	assertReadOnly := func(t *testing.T, where string, rules []rbacv1.PolicyRule) {
		t.Helper()
		for _, rule := range rules {
			if containsString(rule.APIGroups, "*") {
				t.Errorf("%s: wildcard apiGroup rule %#v", where, rule)
			}
			if !containsString(rule.APIGroups, "resource.k8s.io") || reflect.DeepEqual(rule, claimReadRule) {
				continue
			}
			if !reflect.DeepEqual(rule.APIGroups, []string{"resource.k8s.io"}) || !reflect.DeepEqual(rule.Resources, []string{"resourceslices"}) {
				t.Errorf("%s: resource.k8s.io rule must name only resourceslices: %#v", where, rule)
			}
			for _, verb := range rule.Verbs {
				if !readOnly[verb] {
					t.Errorf("%s: resource.k8s.io rule grants non-read verb %q: %#v", where, verb, rule)
				}
			}
			if len(rule.ResourceNames) != 0 || len(rule.NonResourceURLs) != 0 {
				t.Errorf("%s: resource.k8s.io rule has unexpected selectors: %#v", where, rule)
			}
		}
	}

	// The static operator role holds no rule of the group.
	static, err := os.ReadFile("../../config/rbac/operator_role.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var operatorRole rbacv1.ClusterRole
	if err := sigsyaml.Unmarshal(static, &operatorRole); err != nil {
		t.Fatal(err)
	}
	if got := draRules(operatorRole.Rules); len(got) != 0 {
		t.Fatalf("operator ClusterRole DRA rules = %#v, want none", got)
	}
	if dra := controllerClusterRoleNamed(t, "dra"); !reflect.DeepEqual(dra.rules, []rbacv1.PolicyRule{draReadOnlyRule}) {
		t.Fatalf("DRA role rules = %#v, want exactly %#v", dra.rules, draReadOnlyRule)
	}
	enabled := testKubeNeuron()
	enabled.Spec.Safety.TopologyClassifier = draEnabled()
	assertReadOnly(t, "controllerClusterRules(enabled)", controllerClusterRules(enabled))
	assertReadOnly(t, "controllerClusterRules(default)", controllerClusterRules(testKubeNeuron()))

	// Every static RBAC document in the repo, and the Helm operator role.
	files, err := filepath.Glob("../../config/rbac/*.yaml")
	if err != nil || len(files) == 0 {
		t.Fatalf("glob config/rbac: %v (%d files)", err, len(files))
	}
	helm, err := os.ReadFile("../../deploy/helm/kubeneuron/templates/rbac.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, doc := range strings.Split(string(data), "\n---\n") {
			var role struct {
				Rules []rbacv1.PolicyRule `json:"rules"`
			}
			if err := sigsyaml.Unmarshal([]byte(doc), &role); err != nil {
				t.Fatalf("%s: %v", file, err)
			}
			assertReadOnly(t, file, role.Rules)
		}
	}
	// The chart's rules blocks are plain YAML by construction (see
	// TestHelmRolesMirrorStaticRBAC); parse every one of them.
	for _, doc := range strings.Split(string(helm), "\n---\n") {
		idx := strings.Index(doc, "\nrules:\n")
		if idx < 0 {
			continue
		}
		block := doc[idx+1:]
		if strings.Contains(block, "{{") {
			continue
		}
		var role struct {
			Rules []rbacv1.PolicyRule `json:"rules"`
		}
		if err := sigsyaml.UnmarshalStrict([]byte(block), &role); err != nil {
			t.Fatalf("helm rbac.yaml rules block: %v", err)
		}
		assertReadOnly(t, "deploy/helm/kubeneuron/templates/rbac.yaml", role.Rules)
	}

	// Grep-style: wherever the group is spelled in deployable material or in
	// the operator's generator, no write verb, wildcard or other DRA resource
	// is spelled within reach of it.
	forbidden := []string{`"create"`, `"update"`, `"patch"`, `"delete"`, `"deletecollection"`, `"escalate"`, `"bind"`, `"impersonate"`, `"*"`,
		"- create", "- update", "- patch", "- delete", "- escalate", "- bind", "- impersonate", `- "*"`, "resourceclaims", "deviceclasses", "resourceclaimtemplates"}
	sources := append([]string{"../../deploy/helm/kubeneuron/templates/rbac.yaml"}, files...)
	generator, err := filepath.Glob("../../internal/operator/*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range generator {
		if !strings.HasSuffix(file, "_test.go") {
			sources = append(sources, file)
		}
	}
	for _, file := range sources {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(string(data), "\n")
		for i, line := range lines {
			if !strings.Contains(line, "resource.k8s.io") || isClaimReadRule(lines, i) {
				continue
			}
			lo, hi := max(0, i-3), min(len(lines), i+4)
			window := strings.Join(lines[lo:hi], "\n")
			for _, word := range forbidden {
				if strings.Contains(window, word) {
					t.Errorf("%s:%d: %q within reach of resource.k8s.io:\n%s", file, i+1, word, window)
				}
			}
		}
	}
}

// isClaimReadRule reports whether line i of a source spells the base claim
// read and nothing else: the Go literal on one line, or the YAML rule whose
// group, resource and verb lists each hold one item. The parsed roles above
// pin its content.
func isClaimReadRule(lines []string, i int) bool {
	if strings.TrimSpace(lines[i]) == `{APIGroups: []string{"resource.k8s.io"}, Resources: []string{"resourceclaims"}, Verbs: []string{"get"}},` {
		return true
	}
	want := []string{"- resource.k8s.io", "resources:", "- resourceclaims", "verbs:", "- get"}
	if i == 0 || i+len(want) >= len(lines) || strings.TrimSpace(lines[i-1]) != "- apiGroups:" {
		return false
	}
	for k, w := range want {
		if strings.TrimSpace(lines[i+k]) != w {
			return false
		}
	}
	// No further verb follows the one get.
	next := strings.TrimSpace(lines[i+len(want)])
	return next == "- apiGroups:" || !strings.HasPrefix(next, "- ")
}

func countRule(rules []rbacv1.PolicyRule, want rbacv1.PolicyRule) int {
	n := 0
	for _, rule := range rules {
		if reflect.DeepEqual(rule, want) {
			n++
		}
	}
	return n
}

// TestDRADiscoveryDetectsClaimsThroughTheExistingPodRead pins the other half
// of the least-privilege design: ResourceClaim use is detected from the
// spec.resourceClaims of the Pods on a node, which the core pods
// get/list/watch rule already covers, so enabling discovery adds no rule
// naming resourceclaims, resourceclaimtemplates or deviceclasses in any
// group, and does not change the pod verbs at all. The base role's get on
// resourceclaims, for the evict_gpu_workload step, is the same with and
// without discovery.
func TestDRADiscoveryDetectsClaimsThroughTheExistingPodRead(t *testing.T) {
	claimResources := map[string]bool{"resourceclaims": true, "resourceclaimtemplates": true, "deviceclasses": true, "resourceclaims/status": true}
	podsRule := func(rules []rbacv1.PolicyRule) *rbacv1.PolicyRule {
		for i := range rules {
			if containsString(rules[i].APIGroups, "") && containsString(rules[i].Resources, "pods") {
				return &rules[i]
			}
		}
		return nil
	}
	enabled := testKubeNeuron()
	enabled.Spec.Safety.TopologyClassifier = draEnabled()
	for name, installation := range map[string]*kubeneuronv1alpha1.KubeNeuron{"default": testKubeNeuron(), "dra enabled": enabled} {
		role := controllerClusterRules(installation)
		if n := countRule(role, claimReadRule); n != 1 {
			t.Errorf("%s: the controller's cluster roles hold the claim read %d times, want once", name, n)
		}
		for _, rule := range role {
			if reflect.DeepEqual(rule, claimReadRule) {
				continue
			}
			for _, resource := range rule.Resources {
				if claimResources[strings.ToLower(resource)] || resource == "*" {
					t.Errorf("%s: the controller's cluster roles grant %q: %#v", name, resource, rule)
				}
			}
		}
		pods := podsRule(role)
		if pods == nil {
			t.Fatalf("%s: the controller's cluster roles have no core pods rule", name)
		}
		for _, verb := range []string{"get", "list", "watch"} {
			if !containsString(pods.Verbs, verb) {
				t.Errorf("%s: core pods rule lacks %q, which claim detection relies on: %#v", name, verb, pods)
			}
		}
	}
	if !reflect.DeepEqual(podsRule(controllerClusterRules(enabled)), podsRule(controllerClusterRules(testKubeNeuron()))) {
		t.Fatal("DRA discovery changed the core pods rule")
	}
}

var contextReadOnlyRules = []rbacv1.PolicyRule{
	{APIGroups: []string{"batch"}, Resources: []string{"jobs"}, Verbs: []string{"get", "list", "watch"}},
	{APIGroups: []string{"kueue.x-k8s.io"}, Resources: []string{"workloads"}, Verbs: []string{"list"}},
	{APIGroups: []string{"ray.io"}, Resources: []string{"rayclusters", "rayjobs"}, Verbs: []string{"get", "list", "watch"}},
}

func contextRules(rules []rbacv1.PolicyRule) []rbacv1.PolicyRule {
	var out []rbacv1.PolicyRule
	for _, rule := range rules {
		if reflect.DeepEqual(rule.Verbs, []string{"get"}) {
			continue
		}
		if containsString(rule.APIGroups, "batch") || containsString(rule.APIGroups, "kueue.x-k8s.io") || containsString(rule.APIGroups, "ray.io") {
			out = append(out, rule)
		}
	}
	return out
}

// Each resolver's read-only role is bound exactly while the preview is
// enabled and that resolver selected; nothing else the controller holds
// moves.
func TestControllerRBACContextRulesFollowImpactPreviewPolicy(t *testing.T) {
	baseline := controllerClusterRules(testKubeNeuron())
	if got := contextRules(baseline); len(got) != 0 {
		t.Fatalf("the default controller's cluster roles hold a context rule: %#v", got)
	}
	for name, spec := range map[string]*kubeneuronv1alpha1.ImpactPreviewSpec{
		"omitted":                  nil,
		"enabled, no context":      {Enabled: ptr.To(true)},
		"disabled with context":    {Enabled: ptr.To(false), WorkloadContext: &kubeneuronv1alpha1.ImpactWorkloadContextSpec{BatchJobs: true, Kueue: true, KubeRay: true}},
		"enabled, context all off": {Enabled: ptr.To(true), WorkloadContext: &kubeneuronv1alpha1.ImpactWorkloadContextSpec{}},
	} {
		installation := testKubeNeuron()
		installation.Spec.Safety.ImpactPreview = spec
		if role := controllerClusterRules(installation); !reflect.DeepEqual(role, baseline) {
			t.Fatalf("%s: the controller's cluster rules differ from the default:\n got %#v\nwant %#v", name, role, baseline)
		}
	}
	for i, selection := range []kubeneuronv1alpha1.ImpactWorkloadContextSpec{{BatchJobs: true}, {Kueue: true}, {KubeRay: true}} {
		installation := testKubeNeuron()
		installation.Spec.Safety.ImpactPreview = &kubeneuronv1alpha1.ImpactPreviewSpec{Enabled: ptr.To(true), WorkloadContext: &selection}
		role := controllerClusterRules(installation)
		got := contextRules(role)
		if len(got) != 1 || !reflect.DeepEqual(got[0], contextReadOnlyRules[i]) {
			t.Fatalf("selection %+v: context rules = %#v, want exactly %#v", selection, got, contextReadOnlyRules[i])
		}
		if len(role) != len(baseline)+1 {
			t.Fatalf("selection %+v: %d rules, want %d", selection, len(role), len(baseline)+1)
		}
		for j, rule := range baseline {
			if !reflect.DeepEqual(role[j], rule) {
				t.Fatalf("rule %d changed under a context selection: %#v", j, role[j])
			}
		}
	}
	installation := testKubeNeuron()
	installation.Spec.Safety.ImpactPreview = &kubeneuronv1alpha1.ImpactPreviewSpec{Enabled: ptr.To(true), WorkloadContext: &kubeneuronv1alpha1.ImpactWorkloadContextSpec{BatchJobs: true, Kueue: true, KubeRay: true}}
	all := controllerClusterRules(installation)
	if got := contextRules(all); !reflect.DeepEqual(got, contextReadOnlyRules) {
		t.Fatalf("all selected: %#v", got)
	}
}

// No write verb on batch, Kueue or Ray objects exists anywhere: the
// controller's roles under every selection, and every role of config/rbac and
// of the chart. The operator holds none of these rules: it binds the
// controller's roles.
func TestContextGrantsAreReadOnlyEverywhere(t *testing.T) {
	readOnly := map[string]bool{"get": true, "list": true, "watch": true}
	assertReadOnly := func(t *testing.T, where string, rules []rbacv1.PolicyRule) {
		t.Helper()
		for _, rule := range contextRules(rules) {
			for _, verb := range rule.Verbs {
				if !readOnly[verb] {
					t.Errorf("%s: rule grants non-read verb %q: %#v", where, verb, rule)
				}
			}
			if containsString(rule.Resources, "*") || containsString(rule.APIGroups, "*") {
				t.Errorf("%s: wildcard in context rule %#v", where, rule)
			}
		}
	}
	static, err := os.ReadFile("../../config/rbac/operator_role.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var operatorRole rbacv1.ClusterRole
	if err := sigsyaml.Unmarshal(static, &operatorRole); err != nil {
		t.Fatal(err)
	}
	if got := contextRules(operatorRole.Rules); len(got) != 0 {
		t.Errorf("operator ClusterRole holds the context rules %#v", got)
	}
	installation := testKubeNeuron()
	installation.Spec.Safety.ImpactPreview = &kubeneuronv1alpha1.ImpactPreviewSpec{Enabled: ptr.To(true), WorkloadContext: &kubeneuronv1alpha1.ImpactWorkloadContextSpec{BatchJobs: true, Kueue: true, KubeRay: true}}
	assertReadOnly(t, "controllerClusterRules(all)", controllerClusterRules(installation))
	for _, document := range staticRBACDocuments(t) {
		assertReadOnly(t, "config/rbac "+document.Kind+" "+document.Metadata.Name, document.Rules)
	}
	for key, rules := range helmRoleRules(t) {
		assertReadOnly(t, "deploy/helm/kubeneuron/templates/rbac.yaml "+key, rules)
	}
}

func TestDefaultTrainingOwnerGrants(t *testing.T) {
	var got []rbacv1.PolicyRule
	for _, r := range controllerClusterRules(testKubeNeuron()) {
		for _, g := range r.APIGroups {
			switch g {
			case "batch", "jobset.x-k8s.io", "ray.io", "kueue.x-k8s.io":
				got = append(got, r)
			}
		}
	}
	want := []rbacv1.PolicyRule{
		{APIGroups: []string{"batch"}, Resources: []string{"jobs"}, Verbs: []string{"get"}},
		{APIGroups: []string{"jobset.x-k8s.io"}, Resources: []string{"jobsets"}, Verbs: []string{"get"}},
		{APIGroups: []string{"ray.io"}, Resources: []string{"rayclusters", "rayjobs"}, Verbs: []string{"get"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("owner grants = %#v", got)
	}
}

// The DRA health source costs the same one read-only rule, granted only when
// it is enabled; with the topology classifier's DRA read on as well, the rule
// is still one.
func TestControllerRBACDRARuleFollowsHealthPolicy(t *testing.T) {
	baseline := controllerClusterRules(testKubeNeuron())
	for name, spec := range map[string]*kubeneuronv1alpha1.AcceleratorHealthSpec{
		"omitted": nil, "empty": {}, "disabled": {DRA: &kubeneuronv1alpha1.AcceleratorHealthDRASpec{}},
		// Acting on the AWS Neuron sysfs read needs no permission.
		"aws neuron sysfs": {AWSNeuronSysfs: &kubeneuronv1alpha1.AcceleratorHealthAWSNeuronSysfsSpec{Enabled: true}},
	} {
		installation := testKubeNeuron()
		installation.Spec.Safety.AcceleratorHealth = spec
		if role := controllerClusterRules(installation); !reflect.DeepEqual(role, baseline) {
			t.Fatalf("%s: the controller's cluster rules differ from the default: %#v", name, role)
		}
	}
	installation := testKubeNeuron()
	installation.Spec.Safety.AcceleratorHealth = &kubeneuronv1alpha1.AcceleratorHealthSpec{DRA: &kubeneuronv1alpha1.AcceleratorHealthDRASpec{Enabled: true}}
	role := controllerClusterRules(installation)
	if got := draRules(role); len(got) != 1 || !reflect.DeepEqual(got[0], draReadOnlyRule) || len(role) != len(baseline)+1 {
		t.Fatalf("DRA rules = %#v, want exactly %#v added", got, draReadOnlyRule)
	}
	installation.Spec.Safety.TopologyClassifier = draEnabled()
	if got := draRules(controllerClusterRules(installation)); len(got) != 1 {
		t.Fatalf("both opt-ins hold %d DRA rules, want one", len(got))
	}
}

// An absent or disabled acceleratorHealth block compiles to the digest of an
// installation that never heard of it; enabling DRA emits the key.
func TestCompileSnapshotOmitsAcceleratorHealthUnlessEnabled(t *testing.T) {
	compile := func(t *testing.T, spec *kubeneuronv1alpha1.AcceleratorHealthSpec) (*config.AcceleratorHealth, string, string) {
		t.Helper()
		installation := testKubeNeuron()
		installation.Spec.Safety.AcceleratorHealth = spec
		policies, playbooks := testPolicyFixture()
		snapshot, err := CompileSnapshot(installation, policies, playbooks, nil, nil, nil)
		if err != nil {
			t.Fatalf("CompileSnapshot() error = %v", err)
		}
		var compiled config.Config
		if err := yaml.Unmarshal(snapshot.PoliciesYAML, &compiled); err != nil {
			t.Fatalf("unmarshal compiled policies: %v", err)
		}
		return compiled.Safety.AcceleratorHealth, string(snapshot.PoliciesYAML), snapshot.Digest
	}
	_, _, baseline := compile(t, nil)
	for name, spec := range map[string]*kubeneuronv1alpha1.AcceleratorHealthSpec{
		"empty": {}, "disabled": {DRA: &kubeneuronv1alpha1.AcceleratorHealthDRASpec{}},
		"aws neuron sysfs disabled": {AWSNeuronSysfs: &kubeneuronv1alpha1.AcceleratorHealthAWSNeuronSysfsSpec{}},
	} {
		got, text, digest := compile(t, spec)
		if got != nil || strings.Contains(text, "accelerator_health") || digest != baseline {
			t.Fatalf("%s left a trace in the snapshot:\n%s", name, text)
		}
	}
	got, _, digest := compile(t, &kubeneuronv1alpha1.AcceleratorHealthSpec{DRA: &kubeneuronv1alpha1.AcceleratorHealthDRASpec{Enabled: true}})
	if got == nil || !got.DRA.Enabled || digest == baseline {
		t.Fatalf("enabled: %+v, digest unchanged %v", got, digest == baseline)
	}
	// DRA alone compiles as it did before the AWS Neuron sysfs key existed.
	if _, text, _ := compile(t, &kubeneuronv1alpha1.AcceleratorHealthSpec{DRA: &kubeneuronv1alpha1.AcceleratorHealthDRASpec{Enabled: true}}); strings.Contains(text, "aws_neuron_sysfs") {
		t.Fatalf("DRA alone carries the AWS Neuron sysfs key:\n%s", text)
	}
	got, _, digest = compile(t, &kubeneuronv1alpha1.AcceleratorHealthSpec{AWSNeuronSysfs: &kubeneuronv1alpha1.AcceleratorHealthAWSNeuronSysfsSpec{Enabled: true}})
	if got == nil || got.DRA.Enabled || !got.AWSNeuronSysfs.Enabled || digest == baseline {
		t.Fatalf("aws neuron sysfs enabled: %+v, digest unchanged %v", got, digest == baseline)
	}
}
