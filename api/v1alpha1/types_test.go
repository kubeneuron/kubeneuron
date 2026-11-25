// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	sigyaml "sigs.k8s.io/yaml"
)

func TestDeepCopyPreservesCollectionShapeAndOverwritesDestination(t *testing.T) {
	input := &KubeNeuron{
		Spec: KubeNeuronSpec{
			Agent: AgentSpec{
				NodeSelector: map[string]string{},
				Tolerations:  []corev1.Toleration{},
			},
		},
		Status: KubeNeuronStatus{Conditions: []metav1.Condition{}},
	}
	destination := KubeNeuron{
		Spec: KubeNeuronSpec{
			Agent: AgentSpec{
				NodeSelector: map[string]string{"stale": "value"},
			},
		},
	}

	input.DeepCopyInto(&destination)
	if destination.Spec.Agent.NodeSelector == nil || len(destination.Spec.Agent.NodeSelector) != 0 {
		t.Fatalf("DeepCopyInto() node selector = %#v, want non-nil empty map", destination.Spec.Agent.NodeSelector)
	}
	if destination.Status.Conditions == nil || len(destination.Status.Conditions) != 0 {
		t.Fatalf("DeepCopyInto() conditions = %#v, want non-nil empty slice", destination.Status.Conditions)
	}

	copied := input.DeepCopy()
	copied.Spec.Agent.NodeSelector["new"] = "value"
	if len(input.Spec.Agent.NodeSelector) != 0 {
		t.Fatalf("DeepCopy() shares node selector with input: %#v", input.Spec.Agent.NodeSelector)
	}
}

func TestAcceleratorRuntimeProfileDeepCopyPreservesNestedPolicy(t *testing.T) {
	input := &AcceleratorRuntimeProfile{
		Spec: AcceleratorRuntimeProfileSpec{
			KubeNeuronRef: "platform",
			NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{
				"accelerator": "nvidia-h100",
			}},
			Vendor:        AcceleratorRuntimeVendorNVIDIA,
			ProfileDigest: "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			MaxReportAge:  metav1.Duration{Duration: 10 * time.Minute},
			AllowedActions: []AcceleratorRuntimeActionPolicy{{
				Action: AcceleratorRuntimeActionResetDevice,
				Scopes: []AcceleratorRuntimeScope{
					AcceleratorRuntimeScopePhysicalDevice,
				},
				RequireVerifiedUnpartitionedTopology: true,
			}},
		},
		Status: AcceleratorRuntimeProfileStatus{Conditions: []metav1.Condition{}},
	}

	copied := input.DeepCopy()
	copied.Spec.NodeSelector.MatchLabels["pool"] = "a"
	copied.Spec.AllowedActions[0].Scopes[0] = AcceleratorRuntimeScopeNode
	if _, ok := input.Spec.NodeSelector.MatchLabels["pool"]; ok {
		t.Fatalf("DeepCopy() shares node selector: %#v", input.Spec.NodeSelector.MatchLabels)
	}
	if got := input.Spec.AllowedActions[0].Scopes[0]; got != AcceleratorRuntimeScopePhysicalDevice {
		t.Fatalf("DeepCopy() shares policy scopes: %q", got)
	}
	if copied.Status.Conditions == nil {
		t.Fatal("DeepCopy() lost non-nil empty conditions")
	}
}

func TestGeneratedAcceleratorRuntimeProfileCRDIsFailClosed(t *testing.T) {
	data, err := os.ReadFile("../../config/crd/bases/kubeneuron.io_acceleratorruntimeprofiles.yaml")
	if err != nil {
		t.Fatal(err)
	}
	schema := string(data)
	for _, want := range []string{
		"kind: AcceleratorRuntimeProfile",
		"plural: acceleratorruntimeprofiles",
		"pattern: ^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$",
		"pattern: ^sha256:[a-f0-9]{64}$",
		"format: duration",
		"message: maxReportAge must be a positive duration",
		"message: nodeSelector.matchLabels is required and cannot select every",
		"message: nodeSelector supports matchLabels only",
		"message: reset-device only supports physical-device scope and",
		"requires requireVerifiedUnpartitionedTopology=true",
		"message: requireVerifiedUnpartitionedTopology is only valid for",
		"x-kubernetes-list-map-keys:",
		"- action",
		"- physical-device",
		"- partition",
	} {
		if !strings.Contains(schema, want) {
			t.Errorf("generated AcceleratorRuntimeProfile CRD is missing %q", want)
		}
	}
	for _, field := range []string{"driverVersion", "kubeNeuronRef", "maxReportAge", "nodeSelector", "profileDigest", "vendor"} {
		if !strings.Contains(schema, "            - "+field) {
			t.Errorf("generated AcceleratorRuntimeProfile CRD does not require %q", field)
		}
	}
	if strings.Contains(schema, "executionMode:") {
		t.Fatal("AcceleratorRuntimeProfile must not introduce an executionMode field")
	}
}

func TestGeneratedKubeNeuronCRDContainsFailClosedTransitionRules(t *testing.T) {
	data, err := os.ReadFile("../../config/crd/bases/kubeneuron.io_kubeneurons.yaml")
	if err != nil {
		t.Fatal(err)
	}
	schema := string(data)
	for _, want := range []string{
		"message: sqlite settings are required for SQLite",
		"message: size must be a positive Kubernetes quantity",
		"quantity(self).compareTo(quantity('0'))",
		"message: size cannot decrease",
		"quantity(self.size).compareTo(quantity(oldSelf.size))",
		"message: workflow store type is immutable",
		"message: storageClassName is immutable",
		"message: victoriaMetrics currently supports only External mode",
		"message: alertmanager currently supports only External mode",
		"message: clickHouse currently supports only Disabled mode",
		"message: Disabled dependencies cannot set endpoint or secretRef",
		"message: serverSecretRef, clientCASecretRef, clientSecretRef, and",
		"serverCASecretRef are required",
		"message: TLS key-pair Secret references cannot select one key",
		"message: TLS Secret references must omit namespace and use spec.namespace",
		// Enabled is no longer unreachable, but it is unreachable without a
		// declared set of nodes and a verbatim acknowledgement. Guard both
		// halves: dropping either would quietly re-open fleet-wide
		// destructive execution.
		"executionMode Enabled requires spec.safety.destructiveExecution",
		"message: acknowledgement text must match exactly",
		"notifications.webhookToken is required",
		"notifications.operatorAPIToken is required for Paused mode",
		"operatorAPIToken",
		"webhookToken",
	} {
		if !strings.Contains(schema, want) {
			t.Errorf("generated KubeNeuron CRD is missing %q", want)
		}
	}
	if !strings.Contains(schema, "required:\n                    - size") {
		t.Error("generated KubeNeuron CRD does not require the defaulted SQLite size")
	}
	if !strings.Contains(schema, "            - tls") {
		t.Error("generated KubeNeuron CRD does not require TLS configuration")
	}
	for _, field := range []string{"clientCASecretRef", "clientSecretRef", "serverCASecretRef", "serverSecretRef"} {
		if !strings.Contains(schema, "                - "+field) {
			t.Errorf("generated KubeNeuron CRD does not structurally require TLS field %q", field)
		}
	}
	if got := strings.Count(schema, "message: TLS Secret references must omit namespace and use spec.namespace"); got != 1 {
		t.Errorf("generated KubeNeuron CRD has %d TLS namespace rules, want 1", got)
	}
}

// Checkpoint coordination is opt-in, allowlisted, and bounded. The generated
// schema is parsed rather than string-matched, because controller-gen folds
// long rules and messages across lines and doubles quote literals, and a
// formatting change must not be mistaken for a lost rule. What is asserted is
// the actual CEL, the actual defaults, and the actual structural shape.
func TestGeneratedKubeNeuronCRDCheckpointCoordinationIsOptInAllowlistedAndBounded(t *testing.T) {
	data, err := os.ReadFile("../../config/crd/bases/kubeneuron.io_kubeneurons.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var crd map[string]any
	if err := sigyaml.Unmarshal(data, &crd); err != nil {
		t.Fatalf("parse generated CRD: %v", err)
	}
	safety := schemaProperty(t, servedSchema(t, crd), "spec", "safety")
	if required, _ := safety["required"].([]any); slices.Contains(required, any("checkpointCoordination")) {
		t.Fatal("spec.safety must not require checkpointCoordination: an absent block is the default")
	}
	block := schemaProperty(t, safety, "checkpointCoordination")
	if block["type"] != "object" {
		t.Fatalf("checkpointCoordination type = %v, want object", block["type"])
	}
	if _, ok := block["required"]; ok {
		t.Errorf("checkpointCoordination must have no structurally required field, got required=%v", block["required"])
	}

	// Defaults: off, 5m/15m, and the device-dead classes skipped.
	for field, want := range map[string]any{
		"enabled":     false,
		"defaultWait": "5m",
		"maxWait":     "15m",
		"skipClasses": []any{"fell-off-bus", "gpu-lost"},
	} {
		if got := schemaProperty(t, block, field)["default"]; !reflect.DeepEqual(got, want) {
			t.Errorf("checkpointCoordination.%s default = %#v, want %#v", field, got, want)
		}
	}
	if _, ok := schemaProperty(t, block, "namespaces")["default"]; ok {
		t.Error("namespaces must have no default: the allowlist is a decision the operator makes explicitly")
	}

	// Both lists are sets of non-blank strings; namespaces are DNS labels.
	for _, field := range []string{"skipClasses", "namespaces"} {
		prop := schemaProperty(t, block, field)
		if prop["type"] != "array" || prop["x-kubernetes-list-type"] != "set" {
			t.Errorf("%s: type=%v listType=%v, want a string set", field, prop["type"], prop["x-kubernetes-list-type"])
		}
		items, _ := prop["items"].(map[string]any)
		if items == nil || items["type"] != "string" || !reflect.DeepEqual(items["minLength"], float64(1)) {
			t.Errorf("%s items = %v, want non-empty strings", field, prop["items"])
		}
	}
	namespaceItems := schemaProperty(t, block, "namespaces")["items"].(map[string]any)
	if namespaceItems["pattern"] != `^[a-z0-9]([-a-z0-9]*[a-z0-9])?$` || !reflect.DeepEqual(namespaceItems["maxLength"], float64(63)) {
		t.Errorf("namespaces items = %v, want DNS-label constrained", namespaceItems)
	}

	// The admission rules, by exact CEL: an enabled block without an
	// allowlist, a non-positive wait, a maxWait above the 30m ceiling, or a
	// defaultWait above maxWait must all be refused.
	rules := xValidations(t, block)
	for _, want := range []struct{ rule, message string }{
		{
			rule:    "!self.enabled || (has(self.namespaces) && self.namespaces.size() > 0)",
			message: "checkpointCoordination.enabled requires a non-empty namespaces allowlist",
		},
		{
			rule:    "!has(self.defaultWait) || duration(self.defaultWait) > duration('0s')",
			message: "defaultWait must be a positive duration",
		},
		{
			rule:    "!has(self.maxWait) || (duration(self.maxWait) > duration('0s') && duration(self.maxWait) <= duration('30m'))",
			message: "maxWait must be a positive duration of at most 30m",
		},
		{
			rule:    "!has(self.defaultWait) || !has(self.maxWait) || duration(self.defaultWait) <= duration(self.maxWait)",
			message: "defaultWait must not exceed maxWait",
		},
		{
			rule:    "!has(self.advisory) || !self.advisory.enabled || self.enabled",
			message: "checkpointCoordination.advisory.enabled requires checkpointCoordination.enabled",
		},
		{
			rule:    "!has(self.groups) || !self.groups.enabled || self.enabled",
			message: "checkpointCoordination.groups.enabled requires checkpointCoordination.enabled",
		},
	} {
		message, ok := rules[want.rule]
		if !ok {
			t.Errorf("checkpointCoordination is missing x-kubernetes-validation rule %q; have %v", want.rule, slices.Sorted(maps.Keys(rules)))
			continue
		}
		if !strings.HasPrefix(message, want.message) {
			t.Errorf("rule %q has message %q, want prefix %q", want.rule, message, want.message)
		}
	}
	if len(rules) != 6 {
		t.Errorf("checkpointCoordination has %d x-kubernetes-validations, want exactly the 6 documented rules: %v", len(rules), slices.Sorted(maps.Keys(rules)))
	}

	// The groups sub-block: optional, off by default, size 1..512 with 64
	// as the default, crossNode false by default.
	groups := schemaProperty(t, block, "groups")
	if groups["type"] != "object" {
		t.Fatalf("groups type = %v, want object", groups["type"])
	}
	if _, ok := groups["required"]; ok {
		t.Errorf("groups must have no structurally required field, got required=%v", groups["required"])
	}
	for field, want := range map[string]any{"enabled": false, "maxGroupSize": float64(64), "crossNode": false} {
		if got := schemaProperty(t, groups, field)["default"]; !reflect.DeepEqual(got, want) {
			t.Errorf("groups.%s default = %#v, want %#v", field, got, want)
		}
	}
	size := schemaProperty(t, groups, "maxGroupSize")
	if !reflect.DeepEqual(size["minimum"], float64(1)) || !reflect.DeepEqual(size["maximum"], float64(512)) {
		t.Errorf("maxGroupSize bounds = %v/%v, want 1/512", size["minimum"], size["maximum"])
	}

	// The advisory sub-block: optional, off by default, a 10s budget bounded
	// to 60s by its own CEL rule, and no structurally required field.
	advisory := schemaProperty(t, block, "advisory")
	if advisory["type"] != "object" {
		t.Fatalf("advisory type = %v, want object", advisory["type"])
	}
	if _, ok := advisory["required"]; ok {
		t.Errorf("advisory must have no structurally required field, got required=%v", advisory["required"])
	}
	if got := schemaProperty(t, advisory, "enabled")["default"]; got != false {
		t.Errorf("advisory.enabled default = %#v, want false", got)
	}
	if got := schemaProperty(t, advisory, "budget")["default"]; got != "10s" {
		t.Errorf("advisory.budget default = %#v, want 10s", got)
	}
	advisoryRules := xValidations(t, advisory)
	if message, ok := advisoryRules["!has(self.budget) || (duration(self.budget) > duration('0s') && duration(self.budget) <= duration('60s'))"]; !ok || !strings.HasPrefix(message, "advisory.budget must be a positive duration of at most 60s") {
		t.Errorf("advisory is missing its budget rule; have %v", slices.Sorted(maps.Keys(advisoryRules)))
	}
	if len(advisoryRules) != 1 {
		t.Errorf("advisory has %d x-kubernetes-validations, want 1", len(advisoryRules))
	}
}

// Both retention windows are optional, have no default (the controller keeps
// its own), and are durations of at least a day. A value that is not a
// duration in hours, such as the days the VictoriaMetrics retention takes,
// gets the hint and not the minimum.
func TestGeneratedKubeNeuronCRDStoreRetentionIsOptionalAndAtLeastADay(t *testing.T) {
	data, err := os.ReadFile("../../config/crd/bases/kubeneuron.io_kubeneurons.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var crd map[string]any
	if err := sigyaml.Unmarshal(data, &crd); err != nil {
		t.Fatalf("parse generated CRD: %v", err)
	}
	store := schemaProperty(t, servedSchema(t, crd), "spec", "workflowStore")
	if required, _ := store["required"].([]any); slices.Contains(required, any("retention")) {
		t.Fatal("spec.workflowStore must not require retention")
	}
	retention := schemaProperty(t, store, "retention")
	if retention["type"] != "object" {
		t.Fatalf("retention type = %v, want object", retention["type"])
	}
	if _, ok := retention["required"]; ok {
		t.Errorf("retention must have no required field, got required=%v", retention["required"])
	}
	if rules := xValidations(t, retention); len(rules) != 0 {
		t.Errorf("retention has x-kubernetes-validations %v, want them on its windows", slices.Sorted(maps.Keys(rules)))
	}
	const hours = `self.matches('^([0-9]+([.][0-9]+)?(ms|s|m|h))+$')`
	for _, field := range []string{"incidents", "events"} {
		window := schemaProperty(t, retention, field)
		if window["type"] != "string" || window["pattern"] != `^([0-9]+(\.[0-9]+)?(ms|s|m|h))+$` {
			t.Errorf("%s: type=%v pattern=%v, want a duration string", field, window["type"], window["pattern"])
		}
		if _, ok := window["default"]; ok {
			t.Errorf("%s must have no default: an omitted window keeps the controller's", field)
		}
		rules := xValidations(t, window)
		for rule, message := range map[string]string{
			hours: "use hours, for example 720h for 30 days",
			"!" + hours + " || duration(self) >= duration('24h')": field + " must be at least 24h",
		} {
			if got, ok := rules[rule]; !ok || got != message {
				t.Errorf("%s rule %q has message %q (present %t), want %q", field, rule, got, ok, message)
			}
		}
		if len(rules) != 2 {
			t.Errorf("%s has %d x-kubernetes-validations, want 2: %v", field, len(rules), slices.Sorted(maps.Keys(rules)))
		}
	}
}

// servedSchema returns the openAPIV3Schema of the single served version of a
// parsed CRD document.
func servedSchema(t *testing.T, crd map[string]any) map[string]any {
	t.Helper()
	spec, _ := crd["spec"].(map[string]any)
	versions, _ := spec["versions"].([]any)
	var served []map[string]any
	for _, v := range versions {
		version, _ := v.(map[string]any)
		if version["served"] == true {
			served = append(served, version)
		}
	}
	if len(served) != 1 {
		t.Fatalf("CRD has %d served versions, want 1", len(served))
	}
	schema, _ := served[0]["schema"].(map[string]any)
	root, _ := schema["openAPIV3Schema"].(map[string]any)
	if root == nil {
		t.Fatal("served version has no openAPIV3Schema")
	}
	return root
}

// schemaProperty descends through nested object properties by name.
func schemaProperty(t *testing.T, schema map[string]any, path ...string) map[string]any {
	t.Helper()
	for _, name := range path {
		properties, _ := schema["properties"].(map[string]any)
		next, _ := properties[name].(map[string]any)
		if next == nil {
			t.Fatalf("schema has no property %q (path %v)", name, path)
		}
		schema = next
	}
	return schema
}

// xValidations returns a schema node's CEL rules keyed by rule text.
func xValidations(t *testing.T, schema map[string]any) map[string]string {
	t.Helper()
	raw, _ := schema["x-kubernetes-validations"].([]any)
	out := make(map[string]string, len(raw))
	for _, r := range raw {
		entry, _ := r.(map[string]any)
		rule, _ := entry["rule"].(string)
		message, _ := entry["message"].(string)
		if rule == "" {
			t.Fatalf("x-kubernetes-validations entry without a rule: %v", r)
		}
		out[rule] = message
	}
	return out
}

func TestGeneratedKubeNeuronCRDImpactPreviewIsEnabledAndBounded(t *testing.T) {
	data, err := os.ReadFile("../../config/crd/bases/kubeneuron.io_kubeneurons.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var crd map[string]any
	if err := sigyaml.Unmarshal(data, &crd); err != nil {
		t.Fatalf("parse generated CRD: %v", err)
	}
	safety := schemaProperty(t, servedSchema(t, crd), "spec", "safety")
	if required, _ := safety["required"].([]any); slices.Contains(required, any("impactPreview")) {
		t.Fatal("spec.safety must not require impactPreview: an absent block is the default")
	}
	block := schemaProperty(t, safety, "impactPreview")
	if block["type"] != "object" {
		t.Fatalf("impactPreview type = %v, want object", block["type"])
	}
	if _, ok := block["required"]; ok {
		t.Errorf("impactPreview must have no structurally required field, got required=%v", block["required"])
	}
	for field, want := range map[string]any{
		"enabled":            true,
		"budget":             "15s",
		"maxItems":           float64(200),
		"requireForApproval": false,
	} {
		if got := schemaProperty(t, block, field)["default"]; !reflect.DeepEqual(got, want) {
			t.Errorf("impactPreview.%s default = %#v, want %#v", field, got, want)
		}
	}
	items := schemaProperty(t, block, "maxItems")
	if !reflect.DeepEqual(items["minimum"], float64(10)) || !reflect.DeepEqual(items["maximum"], float64(1000)) {
		t.Errorf("maxItems bounds = %v/%v, want 10/1000", items["minimum"], items["maximum"])
	}
	rules := xValidations(t, block)
	for _, want := range []struct{ rule, message string }{
		{rule: "!has(self.requireForApproval) || !self.requireForApproval || self.enabled", message: "impactPreview.requireForApproval requires impactPreview.enabled"},
		{rule: "!has(self.budget) || (duration(self.budget) > duration('0s') && duration(self.budget) <= duration('60s'))", message: "impactPreview.budget must be a positive duration of at most 60s"},
	} {
		message, ok := rules[want.rule]
		if !ok {
			t.Errorf("impactPreview is missing x-kubernetes-validation rule %q; have %v", want.rule, slices.Sorted(maps.Keys(rules)))
			continue
		}
		if !strings.HasPrefix(message, want.message) {
			t.Errorf("rule %q has message %q, want prefix %q", want.rule, message, want.message)
		}
	}
	if len(rules) != 2 {
		t.Errorf("impactPreview has %d x-kubernetes-validations, want 2", len(rules))
	}
	wc := schemaProperty(t, block, "workloadContext")
	if _, ok := wc["required"]; ok {
		t.Errorf("workloadContext must have no structurally required field")
	}
	for _, field := range []string{"batchJobs", "kueue", "kuberay"} {
		if got := schemaProperty(t, wc, field)["default"]; got != false {
			t.Errorf("workloadContext.%s default = %#v, want false", field, got)
		}
	}
}

// The installer writes no Alertmanager: the Managed store delivers metric
// alerts to the controller without one. The field stays optional, and its
// rules hold only when it is set.
func TestGeneratedKubeNeuronCRDObservabilityIsOptional(t *testing.T) {
	data, err := os.ReadFile("../../config/crd/bases/kubeneuron.io_kubeneurons.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var crd map[string]any
	if err := sigyaml.Unmarshal(data, &crd); err != nil {
		t.Fatalf("parse generated CRD: %v", err)
	}
	spec := schemaProperty(t, servedSchema(t, crd), "spec")
	if required, _ := spec["required"].([]any); slices.Contains(required, any("observability")) {
		t.Fatal("spec must not require observability: left out, it is Disabled")
	}
	observability := schemaProperty(t, servedSchema(t, crd), "spec", "observability")
	if required, _ := observability["required"].([]any); slices.Contains(required, any("alertmanager")) {
		t.Fatal("spec.observability must not require alertmanager")
	}
	rules := xValidations(t, observability)
	for _, rule := range []string{
		"!has(self.alertmanager) || self.alertmanager.mode == 'External'",
		"!has(self.alertmanager) || !has(self.alertmanager.secretRef)",
	} {
		if _, ok := rules[rule]; !ok {
			t.Errorf("spec.observability is missing the rule %q", rule)
		}
	}
}
