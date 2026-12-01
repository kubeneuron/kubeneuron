// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
	"github.com/kubeneuron/kubeneuron/internal/checkpoint"
	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/inventory"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

func testKubeNeuron() *kubeneuronv1alpha1.KubeNeuron {
	return &kubeneuronv1alpha1.KubeNeuron{
		ObjectMeta: metav1.ObjectMeta{Name: "fleet", UID: "installation-uid"},
		Spec: kubeneuronv1alpha1.KubeNeuronSpec{
			Safety:     kubeneuronv1alpha1.SafetySpec{NodeLevelActions: true}, // paired with the GPU reset fixture
			Namespace:  "kube-neuron-system",
			Controller: kubeneuronv1alpha1.ComponentSpec{Image: "example/controller:v1"},
			Agent:      kubeneuronv1alpha1.AgentSpec{Image: "example/agent:v1"},
			WorkflowStore: kubeneuronv1alpha1.WorkflowStoreSpec{
				Type:   "SQLite",
				SQLite: &kubeneuronv1alpha1.SQLiteStoreSpec{Size: defaultSQLiteStorageSize},
			},
			Observability: kubeneuronv1alpha1.ObservabilitySpec{
				VictoriaMetrics: &kubeneuronv1alpha1.DependencySpec{Mode: kubeneuronv1alpha1.IntegrationModeExternal, Endpoint: "http://vm.example"},
				Alertmanager:    &kubeneuronv1alpha1.DependencySpec{Mode: kubeneuronv1alpha1.IntegrationModeExternal, Endpoint: "http://am.example"},
			},
			Notifications: &kubeneuronv1alpha1.NotificationsSpec{
				OperatorAPIToken: &kubeneuronv1alpha1.SecretReference{Name: "fleet-api-token"},
				WebhookToken:     &kubeneuronv1alpha1.SecretReference{Name: "fleet-webhook-token"},
			},
			TLS: kubeneuronv1alpha1.TLSSpec{
				ServerSecretRef:   &kubeneuronv1alpha1.SecretReference{Name: "fleet-controller-tls"},
				ClientCASecretRef: &kubeneuronv1alpha1.SecretReference{Name: "fleet-agent-client-ca"},
				ClientSecretRef:   &kubeneuronv1alpha1.SecretReference{Name: "fleet-agent-tls"},
				ServerCASecretRef: &kubeneuronv1alpha1.SecretReference{Name: "fleet-controller-server-ca"},
			},
		},
	}
}

func TestCompileSnapshotDefaultsToDryRun(t *testing.T) {
	installation := testKubeNeuron()
	playbooks := []kubeneuronv1alpha1.GPUPlaybook{{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu-reset"},
		Spec: kubeneuronv1alpha1.GPUPlaybookSpec{
			KubeNeuronRef: "fleet",
			Target:        kubeneuronv1alpha1.PlaybookTargetGPU,
			Cooldown:      "30m",
			Steps: []kubeneuronv1alpha1.PlaybookStep{
				{Name: "idle", Action: kubeneuronv1alpha1.ActionIdleCheck, Timeout: "2m"},
				{Name: "reset", Action: kubeneuronv1alpha1.ActionGPUReset, Timeout: "5m"},
			},
		},
	}}
	policies := []kubeneuronv1alpha1.GPURemediationPolicy{{
		ObjectMeta: metav1.ObjectMeta{Name: "gsp"},
		Spec: kubeneuronv1alpha1.GPURemediationPolicySpec{
			KubeNeuronRef: "fleet",
			Priority:      10,
			Match:         kubeneuronv1alpha1.SignalMatch{Class: "gsp-error"},
			PlaybookRef:   "gpu-reset",
		},
	}}

	snapshot, err := CompileSnapshot(installation, policies, playbooks, nil, nil, nil)
	if err != nil {
		t.Fatalf("CompileSnapshot() error = %v", err)
	}
	if !strings.Contains(string(snapshot.PoliciesYAML), "dry_run: true") {
		t.Fatalf("policies must default to dry-run, got:\n%s", snapshot.PoliciesYAML)
	}
	var compiled config.Config
	if err := yaml.Unmarshal(snapshot.PoliciesYAML, &compiled); err != nil {
		t.Fatalf("unmarshal compiled policies: %v", err)
	}
	if compiled.Safety.MaxConcurrentRemediations != 2 || compiled.Safety.MaxConcurrentReboots != 1 {
		t.Fatalf("compiled concurrency defaults = %d/%d, want 2/1", compiled.Safety.MaxConcurrentRemediations, compiled.Safety.MaxConcurrentReboots)
	}
	if compiled.Safety.Flap.Count != 3 || compiled.Safety.Flap.Window.Std() != 24*time.Hour {
		t.Fatalf("compiled flap defaults = %#v, want count 3/window 24h", compiled.Safety.Flap)
	}
	if compiled.Safety.VerifyQuietWindow.Std() != 10*time.Minute {
		t.Fatalf("compiled quiet window = %v, want 10m", compiled.Safety.VerifyQuietWindow.Std())
	}
	if compiled.Approvals.TTL.Std() != 12*time.Hour {
		t.Fatalf("compiled approval TTL = %v, want 12h", compiled.Approvals.TTL.Std())
	}
	if _, ok := snapshot.Playbooks["gpu-reset.yaml"]; !ok {
		t.Fatal("compiled snapshot is missing gpu-reset.yaml")
	}
	if snapshot.Digest == "" {
		t.Fatal("compiled snapshot must have a digest")
	}
}

func TestCompileSnapshotIncludesDeterministicAcceleratorRuntimeProfiles(t *testing.T) {
	installation := testKubeNeuron()
	policies, playbooks := testPolicyFixture()
	profiles := []kubeneuronv1alpha1.AcceleratorRuntimeProfile{
		testAcceleratorRuntimeProfile(installation.Name, "nvidia-h100", "h100", "1"),
		testAcceleratorRuntimeProfile(installation.Name, "nvidia-a100", "a100", "0"),
	}

	snapshot, err := CompileSnapshot(installation, policies, playbooks, nil, nil, nil, profiles)
	if err != nil {
		t.Fatalf("CompileSnapshot() error = %v", err)
	}
	var compiled config.Config
	if err := yaml.Unmarshal(snapshot.PoliciesYAML, &compiled); err != nil {
		t.Fatalf("unmarshal compiled policies: %v", err)
	}
	if len(compiled.AcceleratorProfiles) != 2 {
		t.Fatalf("compiled accelerator profiles = %#v, want two", compiled.AcceleratorProfiles)
	}
	if compiled.AcceleratorProfiles[0].Name != "nvidia-a100" || compiled.AcceleratorProfiles[1].Name != "nvidia-h100" {
		t.Fatalf("compiled profile order = %#v, want name order", compiled.AcceleratorProfiles)
	}
	a100 := compiled.AcceleratorProfiles[0]
	if a100.NodeSelector["pool"] != "a100" || a100.MaxReportAge.Std() != 10*time.Minute ||
		a100.DriverVersion != "570.86.15" || a100.ProfileUID != "uid-nvidia-a100" || a100.ProfileGeneration != 1 ||
		!a100.Allows("reset-device", "physical-device") ||
		!a100.RequiresVerifiedUnpartitionedTopology("reset-device", "physical-device") {
		t.Fatalf("compiled accelerator profile = %#v, want complete server-owned gate", a100)
	}

	// Object list order must not cause a rollout. The profile data is part of
	// policies.yaml, so a real desired-contract change does change the digest.
	reversed := []kubeneuronv1alpha1.AcceleratorRuntimeProfile{profiles[1], profiles[0]}
	reordered, err := CompileSnapshot(installation, policies, playbooks, nil, nil, nil, reversed)
	if err != nil {
		t.Fatal(err)
	}
	if reordered.Digest != snapshot.Digest {
		t.Fatalf("profile list order changed snapshot digest: %q != %q", reordered.Digest, snapshot.Digest)
	}
	profiles[0].Spec.ProfileDigest = "sha256:" + strings.Repeat("f", 64)
	changed, err := CompileSnapshot(installation, policies, playbooks, nil, nil, nil, profiles)
	if err != nil {
		t.Fatal(err)
	}
	if changed.Digest == snapshot.Digest {
		t.Fatal("accelerator profile change must change snapshot digest")
	}
	profiles[0].Spec.ProfileDigest = "sha256:" + strings.Repeat("1", 64)
	profiles[0].Generation = 2
	generationChanged, err := CompileSnapshot(installation, policies, playbooks, nil, nil, nil, profiles)
	if err != nil {
		t.Fatal(err)
	}
	if generationChanged.Digest == snapshot.Digest {
		t.Fatal("accelerator profile generation change must change snapshot digest")
	}
}

func TestCompileSnapshotRejectsOverlappingAcceleratorRuntimeProfiles(t *testing.T) {
	installation := testKubeNeuron()
	policies, playbooks := testPolicyFixture()
	broad := testAcceleratorRuntimeProfile(installation.Name, "nvidia-all", "ignored", "1")
	broad.Spec.NodeSelector.MatchLabels = map[string]string{"accelerator": "nvidia"}
	specific := testAcceleratorRuntimeProfile(installation.Name, "nvidia-a100", "a100", "2")

	_, err := CompileSnapshot(installation, policies, playbooks, nil, nil, nil,
		[]kubeneuronv1alpha1.AcceleratorRuntimeProfile{specific, broad})
	if err == nil || !strings.Contains(err.Error(), "overlapping node selectors") {
		t.Fatalf("overlapping accelerator profiles error = %v, want fail-closed overlap rejection", err)
	}
}

func testAcceleratorRuntimeProfile(installationName, name, pool, digestNibble string) kubeneuronv1alpha1.AcceleratorRuntimeProfile {
	return kubeneuronv1alpha1.AcceleratorRuntimeProfile{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: k8stypes.UID("uid-" + name), Generation: 1},
		Spec: kubeneuronv1alpha1.AcceleratorRuntimeProfileSpec{
			KubeNeuronRef: installationName,
			NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{
				"accelerator": "nvidia",
				"pool":        pool,
			}},
			Vendor:         kubeneuronv1alpha1.AcceleratorRuntimeVendorNVIDIA,
			ProfileDigest:  "sha256:" + strings.Repeat(digestNibble, 64),
			DriverVersion:  "570.86.15",
			RuntimeVersion: "dcgm-4.1",
			MaxReportAge:   metav1.Duration{Duration: 10 * time.Minute},
			AllowedActions: []kubeneuronv1alpha1.AcceleratorRuntimeActionPolicy{{
				Action: kubeneuronv1alpha1.AcceleratorRuntimeActionResetDevice,
				Scopes: []kubeneuronv1alpha1.AcceleratorRuntimeScope{
					kubeneuronv1alpha1.AcceleratorRuntimeScopePhysicalDevice,
				},
				RequireVerifiedUnpartitionedTopology: true,
			}},
		},
	}
}

func TestCompileSnapshotRejectsGPUPlaybookWithNodeActionWithoutEffect(t *testing.T) {
	installation := testKubeNeuron()
	playbooks := []kubeneuronv1alpha1.GPUPlaybook{{
		ObjectMeta: metav1.ObjectMeta{Name: "unsafe-reset"},
		Spec: kubeneuronv1alpha1.GPUPlaybookSpec{
			KubeNeuronRef: "fleet",
			Target:        kubeneuronv1alpha1.PlaybookTargetGPU,
			Steps: []kubeneuronv1alpha1.PlaybookStep{
				{Name: "drain", Action: kubeneuronv1alpha1.ActionDrain},
			},
		},
	}}
	policies := []kubeneuronv1alpha1.GPURemediationPolicy{{
		ObjectMeta: metav1.ObjectMeta{Name: "unsafe"},
		Spec: kubeneuronv1alpha1.GPURemediationPolicySpec{
			KubeNeuronRef: "fleet",
			Match:         kubeneuronv1alpha1.SignalMatch{Class: "ecc-dbe"},
			PlaybookRef:   "unsafe-reset",
		},
	}}

	_, err := CompileSnapshot(installation, policies, playbooks, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "nodeScheduling") {
		t.Fatalf("expected nodeScheduling validation error, got %v", err)
	}
}

func testPolicyFixture() ([]kubeneuronv1alpha1.GPURemediationPolicy, []kubeneuronv1alpha1.GPUPlaybook) {
	playbooks := []kubeneuronv1alpha1.GPUPlaybook{{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu-reset"},
		Spec: kubeneuronv1alpha1.GPUPlaybookSpec{
			KubeNeuronRef: "fleet",
			Target:        kubeneuronv1alpha1.PlaybookTargetGPU,
			Cooldown:      "30m",
			Steps: []kubeneuronv1alpha1.PlaybookStep{
				{Name: "reset", Action: kubeneuronv1alpha1.ActionGPUReset, Timeout: "5m"},
			},
		},
	}}
	policies := []kubeneuronv1alpha1.GPURemediationPolicy{{
		ObjectMeta: metav1.ObjectMeta{Name: "gsp"},
		Spec: kubeneuronv1alpha1.GPURemediationPolicySpec{
			KubeNeuronRef: "fleet",
			Priority:      10,
			Match:         kubeneuronv1alpha1.SignalMatch{Class: "gsp-error"},
			PlaybookRef:   "gpu-reset",
		},
	}}
	return policies, playbooks
}

func TestCompileSnapshotRejectsEnabledWithoutDeclaredNodes(t *testing.T) {
	installation := testKubeNeuron()
	installation.Spec.Safety.ExecutionMode = kubeneuronv1alpha1.ExecutionModeEnabled
	policies, playbooks := testPolicyFixture()

	// A notification channel does not authorise destructive execution.
	// Enabled stays fail-closed until the nodes permitted to run real
	// resets and reboots are declared explicitly.
	installation.Spec.Notifications = &kubeneuronv1alpha1.NotificationsSpec{
		Slack: &kubeneuronv1alpha1.SecretReference{Name: "slack-webhook"},
	}
	_, err := CompileSnapshot(installation, policies, playbooks, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "requires spec.safety.destructiveExecution") {
		t.Fatalf("expected Enabled to fail closed, got %v", err)
	}
}

func TestCompileSnapshotEnabledRejectsBadSlackRef(t *testing.T) {
	installation := testKubeNeuron()
	installation.Spec.Notifications = &kubeneuronv1alpha1.NotificationsSpec{
		Slack:        &kubeneuronv1alpha1.SecretReference{Name: "slack", Namespace: "elsewhere"},
		WebhookToken: &kubeneuronv1alpha1.SecretReference{Name: "fleet-webhook-token"},
	}
	_, err := CompileSnapshot(installation, nil, nil, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "namespace must be omitted") {
		t.Fatalf("expected cross-namespace slack ref rejection, got %v", err)
	}
}

func TestCompileSnapshotPausedCompilesDryRun(t *testing.T) {
	installation := testKubeNeuron()
	installation.Spec.Safety.ExecutionMode = kubeneuronv1alpha1.ExecutionModePaused
	policies, playbooks := testPolicyFixture()
	snapshot, err := CompileSnapshot(installation, policies, playbooks, nil, nil, nil)
	if err != nil {
		t.Fatalf("paused mode must compile: %v", err)
	}
	// Paused keeps compiled dry_run on: the pause gate is the enforcement,
	// dry-run is the belt-and-suspenders default until explicitly Enabled.
	if !strings.Contains(string(snapshot.PoliciesYAML), "dry_run: true") {
		t.Fatalf("paused mode must keep dry_run: true; got:\n%s", snapshot.PoliciesYAML)
	}
}

// §3.3: the degraded-node taint reaches the controller only when an operator
// explicitly asked for it. An omitted block and an explicit enabled=false must
// both compile to nothing at all, so a controller reading a snapshot cannot
// start marking nodes as a side effect of an upgrade.
func TestCompileSnapshotOmitsTheDegradedTaintUnlessEnabled(t *testing.T) {
	compileSafety := func(t *testing.T, taint *kubeneuronv1alpha1.TaintDegradedNodesSpec) (config.Safety, string) {
		t.Helper()
		installation := testKubeNeuron()
		installation.Spec.Safety.TaintDegradedNodes = taint
		policies, playbooks := testPolicyFixture()
		snapshot, err := CompileSnapshot(installation, policies, playbooks, nil, nil, nil)
		if err != nil {
			t.Fatalf("CompileSnapshot() error = %v", err)
		}
		var compiled config.Config
		if err := yaml.Unmarshal(snapshot.PoliciesYAML, &compiled); err != nil {
			t.Fatalf("unmarshal compiled policies: %v", err)
		}
		return compiled.Safety, string(snapshot.PoliciesYAML)
	}

	safety, yamlText := compileSafety(t, nil)
	if safety.TaintDegradedNodes != nil || strings.Contains(yamlText, "taint_degraded_nodes") {
		t.Fatalf("an omitted block must leave no trace in the snapshot:\n%s", yamlText)
	}
	safety, yamlText = compileSafety(t, &kubeneuronv1alpha1.TaintDegradedNodesSpec{
		Enabled: false, Effect: kubeneuronv1alpha1.TaintEffectNoSchedule,
	})
	if safety.TaintDegradedNodes != nil || strings.Contains(yamlText, "taint_degraded_nodes") {
		t.Fatalf("enabled=false must not carry its effect through:\n%s", yamlText)
	}
	safety, _ = compileSafety(t, &kubeneuronv1alpha1.TaintDegradedNodesSpec{
		Enabled: true, Effect: kubeneuronv1alpha1.TaintEffectPreferNoSchedule,
	})
	if safety.TaintDegradedNodes == nil || !safety.TaintDegradedNodes.Enabled ||
		safety.TaintDegradedNodes.Effect != config.TaintEffectPreferNoSchedule {
		t.Fatalf("compiled taint = %+v, want the requested effect carried through", safety.TaintDegradedNodes)
	}
}

// Checkpoint coordination reaches the controller only when an operator
// explicitly asked for it. An omitted block and an explicit enabled=false must
// both compile to nothing at all — and to the SAME digest as an installation
// that never heard of the field — so no disruption starts waiting as a side
// effect of an upgrade.
func TestCompileSnapshotOmitsCheckpointCoordinationUnlessEnabled(t *testing.T) {
	compile := func(t *testing.T, spec *kubeneuronv1alpha1.CheckpointCoordinationSpec) (*config.CheckpointCoordination, string, string) {
		t.Helper()
		installation := testKubeNeuron()
		installation.Spec.Safety.CheckpointCoordination = spec
		policies, playbooks := testPolicyFixture()
		snapshot, err := CompileSnapshot(installation, policies, playbooks, nil, nil, nil)
		if err != nil {
			t.Fatalf("CompileSnapshot() error = %v", err)
		}
		var compiled config.Config
		if err := yaml.Unmarshal(snapshot.PoliciesYAML, &compiled); err != nil {
			t.Fatalf("unmarshal compiled policies: %v", err)
		}
		return compiled.Safety.CheckpointCoordination, string(snapshot.PoliciesYAML), snapshot.Digest
	}

	cc, yamlText, baseline := compile(t, nil)
	if cc != nil || strings.Contains(yamlText, "checkpoint_coordination") {
		t.Fatalf("an omitted block must leave no trace in the snapshot:\n%s", yamlText)
	}
	cc, yamlText, disabledDigest := compile(t, &kubeneuronv1alpha1.CheckpointCoordinationSpec{
		Enabled: false, MaxWait: "2h", Namespaces: []string{"training"},
	})
	if cc != nil || strings.Contains(yamlText, "checkpoint_coordination") {
		t.Fatalf("enabled=false must not carry its settings through:\n%s", yamlText)
	}
	if disabledDigest != baseline {
		t.Fatal("a disabled block must compile to the same digest as an absent one")
	}

	cc, _, enabledDigest := compile(t, &kubeneuronv1alpha1.CheckpointCoordinationSpec{
		Enabled:     true,
		Namespaces:  []string{" research ", "training", "research", ""},
		SkipClasses: []string{"gpu-lost", "fell-off-bus", "gpu-lost"},
	})
	if cc == nil || !cc.Enabled {
		t.Fatalf("compiled checkpoint policy = %+v, want enabled", cc)
	}
	if cc.DefaultWait != config.CheckpointDefaultWait || cc.MaxWait != config.CheckpointDefaultMaxWait {
		t.Fatalf("waits = %v/%v, want the CRD defaults 5m/15m", cc.DefaultWait.Std(), cc.MaxWait.Std())
	}
	if got := strings.Join(cc.Namespaces, ","); got != "research,training" {
		t.Fatalf("namespaces = %q, want trimmed, de-duplicated and sorted", got)
	}
	if len(cc.SkipClasses) != 2 || cc.SkipClasses[0] != "fell-off-bus" || cc.SkipClasses[1] != "gpu-lost" {
		t.Fatalf("skip classes = %v, want de-duplicated and sorted", cc.SkipClasses)
	}
	if enabledDigest == baseline {
		t.Fatal("an enabled policy must change the digest so the controller rolls")
	}

	cc, _, _ = compile(t, &kubeneuronv1alpha1.CheckpointCoordinationSpec{
		Enabled: true, DefaultWait: "30s", MaxWait: "30m", Namespaces: []string{"a"},
	})
	if cc.DefaultWait.Std() != 30*time.Second || cc.MaxWait.Std() != 30*time.Minute {
		t.Fatalf("explicit waits = %+v, want 30s/30m carried through", cc)
	}

	// An absent skipClasses compiles to the device-dead defaults; an explicit
	// empty list is "coordinate for every class" and must survive the trip to
	// the controller as an empty list, not vanish and be re-defaulted there.
	cc, _, _ = compile(t, &kubeneuronv1alpha1.CheckpointCoordinationSpec{
		Enabled: true, Namespaces: []string{"a"},
	})
	if !reflect.DeepEqual(cc.SkipClasses, checkpoint.DefaultSkipClasses()) {
		t.Fatalf("absent skipClasses compiled to %v, want the defaults %v", cc.SkipClasses, checkpoint.DefaultSkipClasses())
	}
	cc, yamlText, _ = compile(t, &kubeneuronv1alpha1.CheckpointCoordinationSpec{
		Enabled: true, Namespaces: []string{"a"}, SkipClasses: []string{},
	})
	if cc.SkipClasses == nil || len(cc.SkipClasses) != 0 {
		t.Fatalf("explicit empty skipClasses compiled to %v, want an empty list", cc.SkipClasses)
	}
	if !strings.Contains(yamlText, "skip_classes: []") {
		t.Fatalf("explicit empty skipClasses left no key in the snapshot:\n%s", yamlText)
	}
	cc, _, _ = compile(t, &kubeneuronv1alpha1.CheckpointCoordinationSpec{
		Enabled: true, Namespaces: []string{"a"}, SkipClasses: []string{"ecc-dbe"},
	})
	if len(cc.SkipClasses) != 1 || cc.SkipClasses[0] != "ecc-dbe" {
		t.Fatalf("explicit skipClasses = %v, want it to replace the default, not extend it", cc.SkipClasses)
	}
}

func TestCompileSnapshotRejectsInvalidCheckpointCoordination(t *testing.T) {
	for name, tc := range map[string]struct {
		spec    kubeneuronv1alpha1.CheckpointCoordinationSpec
		wantErr string
	}{
		"no namespaces":     {kubeneuronv1alpha1.CheckpointCoordinationSpec{Enabled: true}, "namespaces must name"},
		"blank namespaces":  {kubeneuronv1alpha1.CheckpointCoordinationSpec{Enabled: true, Namespaces: []string{" ", ""}}, "namespaces must name"},
		"malformed default": {kubeneuronv1alpha1.CheckpointCoordinationSpec{Enabled: true, Namespaces: []string{"a"}, DefaultWait: "soon"}, "checkpointCoordination.defaultWait"},
		"malformed max":     {kubeneuronv1alpha1.CheckpointCoordinationSpec{Enabled: true, Namespaces: []string{"a"}, MaxWait: "5"}, "checkpointCoordination.maxWait"},
		"zero default":      {kubeneuronv1alpha1.CheckpointCoordinationSpec{Enabled: true, Namespaces: []string{"a"}, DefaultWait: "0s"}, "must be positive"},
		"negative max":      {kubeneuronv1alpha1.CheckpointCoordinationSpec{Enabled: true, Namespaces: []string{"a"}, MaxWait: "-1m"}, "must be positive"},
		"max above ceiling": {kubeneuronv1alpha1.CheckpointCoordinationSpec{Enabled: true, Namespaces: []string{"a"}, MaxWait: "31m"}, "exceeds the 30m0s ceiling"},
		"default above max": {kubeneuronv1alpha1.CheckpointCoordinationSpec{Enabled: true, Namespaces: []string{"a"}, DefaultWait: "20m"}, "defaultWait 20m0s exceeds maxWait 15m0s"},
		"default above 30m": {kubeneuronv1alpha1.CheckpointCoordinationSpec{Enabled: true, Namespaces: []string{"a"}, DefaultWait: "1h", MaxWait: "30m"}, "exceeds maxWait"},
	} {
		t.Run(name, func(t *testing.T) {
			installation := testKubeNeuron()
			spec := tc.spec
			installation.Spec.Safety.CheckpointCoordination = &spec
			policies, playbooks := testPolicyFixture()
			_, err := CompileSnapshot(installation, policies, playbooks, nil, nil, nil)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("CompileSnapshot() error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestCompileSnapshotRejectsMissingWebhookTokenAndPausedAPIAuthentication(t *testing.T) {
	installation := testKubeNeuron()
	installation.Spec.Notifications.WebhookToken = nil
	if _, err := CompileSnapshot(installation, nil, nil, nil, nil, nil); err == nil || !strings.Contains(err.Error(), "webhookToken is required") {
		t.Fatalf("missing webhook token error = %v", err)
	}

	installation = testKubeNeuron()
	installation.Spec.Safety.ExecutionMode = kubeneuronv1alpha1.ExecutionModePaused
	installation.Spec.Notifications.OperatorAPIToken = nil
	if _, err := CompileSnapshot(installation, nil, nil, nil, nil, nil); err == nil || !strings.Contains(err.Error(), "operatorAPIToken is required") {
		t.Fatalf("missing paused API token error = %v", err)
	}
}

func TestCompileSnapshotRequiresApprovalForReboot(t *testing.T) {
	installation := testKubeNeuron()
	playbooks := []kubeneuronv1alpha1.GPUPlaybook{{
		ObjectMeta: metav1.ObjectMeta{Name: "reboot"},
		Spec: kubeneuronv1alpha1.GPUPlaybookSpec{
			KubeNeuronRef: installation.Name,
			Target:        kubeneuronv1alpha1.PlaybookTargetNode,
			Steps: []kubeneuronv1alpha1.PlaybookStep{{
				Name:   "reboot",
				Action: kubeneuronv1alpha1.ActionReboot,
			}},
		},
	}}
	_, err := CompileSnapshot(installation, nil, playbooks, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "Reboot requires approval Required") {
		t.Fatalf("expected reboot approval validation error, got %v", err)
	}
}

func TestCompileSnapshotPostgresWorkflowStore(t *testing.T) {
	installation := testKubeNeuron()
	installation.Spec.WorkflowStore = kubeneuronv1alpha1.WorkflowStoreSpec{
		Type: "Postgres",
		SecretRef: &kubeneuronv1alpha1.SecretReference{
			Name: "workflow-store",
		},
	}
	book, policy := reconcileConfiguration(installation)
	if _, err := CompileSnapshot(installation,
		[]kubeneuronv1alpha1.GPURemediationPolicy{*policy},
		[]kubeneuronv1alpha1.GPUPlaybook{*book}, nil, nil, nil); err != nil {
		t.Fatalf("Postgres store with a DSN secret must compile, got %v", err)
	}

	// Fail-closed variants.
	for name, mutate := range map[string]func(*kubeneuronv1alpha1.KubeNeuron){
		"missing secretRef": func(k *kubeneuronv1alpha1.KubeNeuron) {
			k.Spec.WorkflowStore.SecretRef = nil
		},
		"cross-namespace secretRef": func(k *kubeneuronv1alpha1.KubeNeuron) {
			k.Spec.WorkflowStore.SecretRef.Namespace = "other"
		},
		"sqlite settings on postgres": func(k *kubeneuronv1alpha1.KubeNeuron) {
			k.Spec.WorkflowStore.SQLite = &kubeneuronv1alpha1.SQLiteStoreSpec{}
		},
	} {
		broken := testKubeNeuron()
		broken.Spec.WorkflowStore = kubeneuronv1alpha1.WorkflowStoreSpec{
			Type:      "Postgres",
			SecretRef: &kubeneuronv1alpha1.SecretReference{Name: "workflow-store"},
		}
		mutate(broken)
		brokenBook, brokenPolicy := reconcileConfiguration(broken)
		if _, err := CompileSnapshot(broken,
			[]kubeneuronv1alpha1.GPURemediationPolicy{*brokenPolicy},
			[]kubeneuronv1alpha1.GPUPlaybook{*brokenBook}, nil, nil, nil); err == nil {
			t.Fatalf("%s: expected compile rejection", name)
		}
	}
}

func TestValidateInstallationRequiresStableSQLiteSettings(t *testing.T) {
	installation := testKubeNeuron()
	installation.Spec.WorkflowStore.SQLite = nil
	if err := validateInstallation(installation); err == nil || !strings.Contains(err.Error(), "sqlite is required") {
		t.Fatalf("validateInstallation() error = %v, want required sqlite settings", err)
	}
}

func TestValidateInstallationDependencyContract(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*kubeneuronv1alpha1.KubeNeuron)
		wantErr string
	}{
		{
			name: "omitted archive",
		},
		{
			// The installer writes no Alertmanager: the Managed store sends
			// metric alerts to the controller itself.
			name: "omitted alertmanager",
			mutate: func(installation *kubeneuronv1alpha1.KubeNeuron) {
				installation.Spec.Observability.Alertmanager = nil
			},
		},
		{
			name: "disabled archive",
			mutate: func(installation *kubeneuronv1alpha1.KubeNeuron) {
				installation.Spec.Archive = &kubeneuronv1alpha1.ArchiveSpec{
					ClickHouse: &kubeneuronv1alpha1.DependencySpec{Mode: kubeneuronv1alpha1.IntegrationModeDisabled},
				}
			},
		},
		{
			name: "disabled archive with endpoint",
			mutate: func(installation *kubeneuronv1alpha1.KubeNeuron) {
				installation.Spec.Archive = &kubeneuronv1alpha1.ArchiveSpec{
					ClickHouse: &kubeneuronv1alpha1.DependencySpec{
						Mode:     kubeneuronv1alpha1.IntegrationModeDisabled,
						Endpoint: "http://ignored.example",
					},
				}
			},
			wantErr: "disabled clickHouse",
		},
		{
			name: "external archive",
			mutate: func(installation *kubeneuronv1alpha1.KubeNeuron) {
				installation.Spec.Archive = &kubeneuronv1alpha1.ArchiveSpec{
					ClickHouse: &kubeneuronv1alpha1.DependencySpec{
						Mode:     kubeneuronv1alpha1.IntegrationModeExternal,
						Endpoint: "http://clickhouse.example",
					},
				}
			},
			wantErr: "archive ingestion is not implemented",
		},
		{
			name: "managed victoria metrics",
			mutate: func(installation *kubeneuronv1alpha1.KubeNeuron) {
				installation.Spec.Observability.VictoriaMetrics = &kubeneuronv1alpha1.DependencySpec{
					Mode: kubeneuronv1alpha1.IntegrationModeManaged,
				}
			},
			wantErr: "mode Managed is not supported",
		},
		{
			name: "unknown alertmanager mode",
			mutate: func(installation *kubeneuronv1alpha1.KubeNeuron) {
				installation.Spec.Observability.Alertmanager.Mode = kubeneuronv1alpha1.IntegrationMode("Surprise")
			},
			wantErr: "unsupported mode",
		},
		{
			name: "whitespace endpoint",
			mutate: func(installation *kubeneuronv1alpha1.KubeNeuron) {
				installation.Spec.Observability.VictoriaMetrics.Endpoint = " \t "
			},
			wantErr: "requires a non-empty endpoint",
		},
		{
			name: "ignored credentials",
			mutate: func(installation *kubeneuronv1alpha1.KubeNeuron) {
				installation.Spec.Observability.Alertmanager.SecretRef = &kubeneuronv1alpha1.SecretReference{Name: "alertmanager"}
			},
			wantErr: "secretRef is not supported",
		},
		{
			name: "incomplete TLS references",
			mutate: func(installation *kubeneuronv1alpha1.KubeNeuron) {
				installation.Spec.TLS.ClientSecretRef = nil
			},
			wantErr: "spec.tls.clientSecretRef is required",
		},
		{
			name: "cross namespace TLS reference",
			mutate: func(installation *kubeneuronv1alpha1.KubeNeuron) {
				installation.Spec.TLS.ServerCASecretRef.Namespace = "other"
			},
			wantErr: "namespace must be omitted",
		},
		{
			name: "key selected from key-pair Secret",
			mutate: func(installation *kubeneuronv1alpha1.KubeNeuron) {
				installation.Spec.TLS.ServerSecretRef.Key = "tls.crt"
			},
			wantErr: "key is not supported for a TLS key-pair Secret",
		},
		{
			name: "custom CA keys",
			mutate: func(installation *kubeneuronv1alpha1.KubeNeuron) {
				installation.Spec.TLS.ClientCASecretRef.Key = "clients.pem"
				installation.Spec.TLS.ServerCASecretRef.Key = "servers.pem"
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			installation := testKubeNeuron()
			if tt.mutate != nil {
				tt.mutate(installation)
			}
			err := validateInstallation(installation)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("validateInstallation() error = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("validateInstallation() error = %v, want error containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestCompileSnapshotIgnoresOtherInstallationsResources(t *testing.T) {
	installation := testKubeNeuron()
	policies, playbooks := testPolicyFixture()
	// Resources selecting another installation are ignored, not rejected —
	// even shapes this installation would fail closed on.
	_, err := CompileSnapshot(installation, policies, playbooks,
		[]kubeneuronv1alpha1.GPUSignalMapping{{
			ObjectMeta: metav1.ObjectMeta{Name: "foreign"},
			Spec:       kubeneuronv1alpha1.GPUSignalMappingSpec{KubeNeuronRef: "another-installation", Source: "dmesg"},
		}},
		[]kubeneuronv1alpha1.GPUMaintenanceWindow{{
			ObjectMeta: metav1.ObjectMeta{Name: "foreign"},
			Spec:       kubeneuronv1alpha1.GPUMaintenanceWindowSpec{KubeNeuronRef: "another-installation"},
		}},
		[]kubeneuronv1alpha1.GPUNodeConfig{{
			ObjectMeta: metav1.ObjectMeta{Name: "foreign"},
			Spec: kubeneuronv1alpha1.GPUNodeConfigSpec{
				KubeNeuronRef: "another-installation", NodeName: "n1",
				SSHSecretRef: &kubeneuronv1alpha1.SecretReference{Name: "ssh"},
			},
		}})
	if err != nil {
		t.Fatalf("resources for another installation must be ignored, got %v", err)
	}
}

func TestCompileMaintenanceWindows(t *testing.T) {
	installation := testKubeNeuron()
	policies, playbooks := testPolicyFixture()
	starts := metav1.NewTime(time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC))
	ends := metav1.NewTime(time.Date(2026, 8, 1, 6, 0, 0, 0, time.UTC))

	windows := []kubeneuronv1alpha1.GPUMaintenanceWindow{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "rack-42"},
			Spec: kubeneuronv1alpha1.GPUMaintenanceWindowSpec{
				KubeNeuronRef:   "fleet",
				NodeSelector:    metav1.LabelSelector{MatchLabels: map[string]string{"rack": "42"}},
				StartsAt:        &starts,
				EndsAt:          &ends,
				PauseAutomation: true,
			},
		},
		{
			// Selects a different installation: ignored, not rejected.
			ObjectMeta: metav1.ObjectMeta{Name: "other"},
			Spec:       kubeneuronv1alpha1.GPUMaintenanceWindowSpec{KubeNeuronRef: "someone-else"},
		},
	}
	snapshot, err := CompileSnapshot(installation, policies, playbooks, nil, windows, nil)
	if err != nil {
		t.Fatalf("CompileSnapshot() error = %v", err)
	}
	compiled, err := config.LoadWindowsFromBytes(snapshot.WindowsYAML)
	if err != nil {
		t.Fatalf("compiled windows must load: %v", err)
	}
	if len(compiled) != 1 || compiled[0].Name != "rack-42" || compiled[0].MatchLabels["rack"] != "42" {
		t.Fatalf("compiled windows = %+v", compiled)
	}

	// The digest must change when a window changes.
	windows[0].Spec.NodeSelector.MatchLabels["rack"] = "43"
	snapshot2, err := CompileSnapshot(installation, policies, playbooks, nil, windows, nil)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot2.Digest == snapshot.Digest {
		t.Fatal("digest must include maintenance windows")
	}
}

func TestCompileMaintenanceWindowsFailClosed(t *testing.T) {
	installation := testKubeNeuron()
	policies, playbooks := testPolicyFixture()
	starts := metav1.NewTime(time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC))
	ends := metav1.NewTime(time.Date(2026, 8, 1, 6, 0, 0, 0, time.UTC))

	for name, mutate := range map[string]func(*kubeneuronv1alpha1.GPUMaintenanceWindow){
		"missing times": func(w *kubeneuronv1alpha1.GPUMaintenanceWindow) { w.Spec.StartsAt = nil },
		"pause false":   func(w *kubeneuronv1alpha1.GPUMaintenanceWindow) { w.Spec.PauseAutomation = false },
		"match expressions": func(w *kubeneuronv1alpha1.GPUMaintenanceWindow) {
			w.Spec.NodeSelector.MatchExpressions = []metav1.LabelSelectorRequirement{
				{Key: "rack", Operator: metav1.LabelSelectorOpExists},
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			window := kubeneuronv1alpha1.GPUMaintenanceWindow{
				ObjectMeta: metav1.ObjectMeta{Name: "w"},
				Spec: kubeneuronv1alpha1.GPUMaintenanceWindowSpec{
					KubeNeuronRef:   "fleet",
					StartsAt:        &starts,
					EndsAt:          &ends,
					PauseAutomation: true,
				},
			}
			mutate(&window)
			_, err := CompileSnapshot(installation, policies, playbooks, nil,
				[]kubeneuronv1alpha1.GPUMaintenanceWindow{window}, nil)
			if err == nil {
				t.Fatal("unsupported window shape must fail closed")
			}
		})
	}
}

func TestCompileSignalMappingsAndNodeConfigs(t *testing.T) {
	installation := testKubeNeuron()
	policies, playbooks := testPolicyFixture()

	mappings := []kubeneuronv1alpha1.GPUSignalMapping{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "xid-45"},
			Spec: kubeneuronv1alpha1.GPUSignalMappingSpec{
				KubeNeuronRef: "fleet", Source: "xid", XIDCodes: []int32{45},
				Class: "xid-app", Severity: "info",
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "vendor-alert"},
			Spec: kubeneuronv1alpha1.GPUSignalMappingSpec{
				KubeNeuronRef: "fleet", Source: "alertmanager", AlertName: "VendorGpuFault",
				Class: "driver-hang", Severity: "critical",
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "quiet-dbe"},
			Spec: kubeneuronv1alpha1.GPUSignalMappingSpec{
				KubeNeuronRef: "fleet", Source: "fault",
				Faults: []kubeneuronv1alpha1.FaultCodeSelector{{Vendor: "nvidia", Code: "ecc-dbe"}},
				Class:  "ecc-contained", Severity: "warning",
			},
		},
	}
	nodeConfigs := []kubeneuronv1alpha1.GPUNodeConfig{{
		ObjectMeta: metav1.ObjectMeta{Name: "n1-paused"},
		Spec:       kubeneuronv1alpha1.GPUNodeConfigSpec{KubeNeuronRef: "fleet", NodeName: "n1", Paused: true},
	}}

	snapshot, err := CompileSnapshot(installation, policies, playbooks, mappings, nil, nodeConfigs)
	if err != nil {
		t.Fatalf("CompileSnapshot() error = %v", err)
	}
	overrides, err := config.LoadSignalOverridesFromBytes(snapshot.MappingsYAML)
	if err != nil || len(overrides) != 3 {
		t.Fatalf("compiled overrides = %+v, %v", overrides, err)
	}
	var faultOverride *config.SignalOverride
	for i := range overrides {
		if overrides[i].Name == "quiet-dbe" {
			faultOverride = &overrides[i]
		}
	}
	if faultOverride == nil || len(faultOverride.Faults) != 1 ||
		faultOverride.Faults[0] != (config.FaultOverride{Vendor: "nvidia", Code: "ecc-dbe"}) {
		t.Fatalf("fault mapping survived compile as %+v, want nvidia/ecc-dbe", faultOverride)
	}
	nodes, err := config.LoadNodeConfigsFromBytes(snapshot.NodeConfigsYAML)
	if err != nil || len(nodes) != 1 || !nodes[0].Paused || nodes[0].NodeName != "n1" {
		t.Fatalf("compiled node configs = %+v, %v", nodes, err)
	}

	// Digest covers both inputs.
	nodeConfigs[0].Spec.Paused = false
	snapshot2, err := CompileSnapshot(installation, policies, playbooks, mappings, nil, nodeConfigs)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot2.Digest == snapshot.Digest {
		t.Fatal("digest must include node configs")
	}
}

func TestCompileSignalMappingsFailClosed(t *testing.T) {
	installation := testKubeNeuron()
	policies, playbooks := testPolicyFixture()

	for name, spec := range map[string]kubeneuronv1alpha1.GPUSignalMappingSpec{
		"labels unsupported": {
			KubeNeuronRef: "fleet", Source: "xid", XIDCodes: []int32{45},
			Labels: map[string]string{"gpu": "0"}, Class: "x", Severity: "info",
		},
		"bad source": {
			KubeNeuronRef: "fleet", Source: "dmesg", XIDCodes: []int32{45},
			Class: "x", Severity: "info",
		},
		"source mismatch": {
			KubeNeuronRef: "fleet", Source: "xid", AlertName: "A",
			Class: "x", Severity: "info",
		},
		"fault source without faults": {
			KubeNeuronRef: "fleet", Source: "fault", XIDCodes: []int32{45},
			Class: "x", Severity: "info",
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := CompileSnapshot(installation, policies, playbooks,
				[]kubeneuronv1alpha1.GPUSignalMapping{{
					ObjectMeta: metav1.ObjectMeta{Name: "m"}, Spec: spec,
				}}, nil, nil)
			if err == nil {
				t.Fatal("unsupported mapping shape must fail closed")
			}
		})
	}

	// Overriding the same XID twice fails at compile time.
	duplicate := kubeneuronv1alpha1.GPUSignalMappingSpec{
		KubeNeuronRef: "fleet", Source: "xid", XIDCodes: []int32{45}, Class: "x", Severity: "info",
	}
	_, err := CompileSnapshot(installation, policies, playbooks,
		[]kubeneuronv1alpha1.GPUSignalMapping{
			{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: duplicate},
			{ObjectMeta: metav1.ObjectMeta{Name: "b"}, Spec: duplicate},
		}, nil, nil)
	if err == nil {
		t.Fatal("duplicate XID overrides must fail closed")
	}
}

func TestCompileNodeConfigsFailClosed(t *testing.T) {
	installation := testKubeNeuron()
	policies, playbooks := testPolicyFixture()

	// Credential references are not consumed by any actuator yet.
	_, err := CompileSnapshot(installation, policies, playbooks, nil, nil,
		[]kubeneuronv1alpha1.GPUNodeConfig{{
			ObjectMeta: metav1.ObjectMeta{Name: "n1"},
			Spec: kubeneuronv1alpha1.GPUNodeConfigSpec{
				KubeNeuronRef: "fleet", NodeName: "n1",
				SSHSecretRef: &kubeneuronv1alpha1.SecretReference{Name: "ssh"},
			},
		}})
	if err == nil {
		t.Fatal("ssh secret ref must fail closed")
	}

	// Two configs for one node conflict.
	_, err = CompileSnapshot(installation, policies, playbooks, nil, nil,
		[]kubeneuronv1alpha1.GPUNodeConfig{
			{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: kubeneuronv1alpha1.GPUNodeConfigSpec{KubeNeuronRef: "fleet", NodeName: "n1"}},
			{ObjectMeta: metav1.ObjectMeta{Name: "b"}, Spec: kubeneuronv1alpha1.GPUNodeConfigSpec{KubeNeuronRef: "fleet", NodeName: "n1", Paused: true}},
		})
	if err == nil {
		t.Fatal("duplicate node configs must fail closed")
	}
}

// RecycleNode and ReplaceNode restart or destroy the whole VM, so the compiler
// must force approval on them exactly as it does for Reboot.
func TestCompileSnapshotRequiresApprovalForCloudActions(t *testing.T) {
	for _, action := range []kubeneuronv1alpha1.PlaybookAction{
		kubeneuronv1alpha1.ActionRecycleNode,
		kubeneuronv1alpha1.ActionReplaceNode,
	} {
		installation := testKubeNeuron()
		playbooks := []kubeneuronv1alpha1.GPUPlaybook{{
			ObjectMeta: metav1.ObjectMeta{Name: "cloud"},
			Spec: kubeneuronv1alpha1.GPUPlaybookSpec{
				KubeNeuronRef: installation.Name,
				Target:        kubeneuronv1alpha1.PlaybookTargetNode,
				Steps:         []kubeneuronv1alpha1.PlaybookStep{{Name: "act", Action: action}},
			},
		}}
		_, err := CompileSnapshot(installation, nil, playbooks, nil, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "requires approval Required") {
			t.Fatalf("%s without approval: got %v, want an approval error", action, err)
		}
	}
}

// With approval set, a RecycleNode step compiles to the platform action the
// controller executes.
func TestCompileSnapshotRecycleNodeCompiles(t *testing.T) {
	installation := testKubeNeuron()
	// Use a declared capable provider while testing action approval rules.
	installation.Spec.Cloud = &kubeneuronv1alpha1.CloudSpec{Provider: fauxFullCloud}
	playbooks := []kubeneuronv1alpha1.GPUPlaybook{{
		ObjectMeta: metav1.ObjectMeta{Name: "recycle"},
		Spec: kubeneuronv1alpha1.GPUPlaybookSpec{
			KubeNeuronRef: installation.Name,
			Target:        kubeneuronv1alpha1.PlaybookTargetNode,
			Steps: []kubeneuronv1alpha1.PlaybookStep{{
				Name:     "recycle",
				Action:   kubeneuronv1alpha1.ActionRecycleNode,
				Approval: kubeneuronv1alpha1.ApprovalRequired,
			}},
		},
	}}
	policies := []kubeneuronv1alpha1.GPURemediationPolicy{{
		ObjectMeta: metav1.ObjectMeta{Name: "p"},
		Spec: kubeneuronv1alpha1.GPURemediationPolicySpec{
			KubeNeuronRef: installation.Name,
			Priority:      1,
			Match:         kubeneuronv1alpha1.SignalMatch{Class: "fell-off-bus"},
			PlaybookRef:   "recycle",
		},
	}}
	snapshot, err := CompileSnapshot(installation, policies, playbooks, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(snapshot.Playbooks["recycle.yaml"]); !strings.Contains(got, "platform.recycle_node") {
		t.Fatalf("compiled playbook = %q, want platform.recycle_node", got)
	}
}

// The capability gate is proven with in-package test-double providers, never
// AWS: the seam is provider-agnostic, so a provider is just a name plus a
// declared capability set. These register once under unique names.
//
//	fauxFullCloud   — declares both primitives (a fully-capable provider)
//	fauxReplaceOnly — can Replace but not ReinitializeInPlace
//	fauxNoPrimitive — declares nothing (a provider with no safe primitive)
const (
	fauxFullCloud    = "faux-full"
	fauxReplaceOnly  = "faux-replace-only"
	fauxNoPrimitive  = "faux-none"
	fauxUnregistered = "faux-unregistered"
)

func init() {
	// The factory is never called by the capability gate (it queries the static
	// declaration), but Register requires a non-nil one.
	unusedFactory := func(context.Context, cloud.Config) (cloud.Provider, error) {
		return nil, nil
	}
	cloud.Register(fauxFullCloud, cloud.Capabilities{ReinitializeInPlace: true, Replace: true}, unusedFactory)
	cloud.Register(fauxReplaceOnly, cloud.Capabilities{Replace: true}, unusedFactory)
	cloud.Register(fauxNoPrimitive, cloud.Capabilities{}, unusedFactory)
}

// cloudPlaybookInstallation builds a valid installation pinned to a cloud
// provider, plus a policy and a single-step node playbook using the given
// action, so CompileSnapshot exercises the capability gate.
func cloudPlaybookInstallation(provider string, act kubeneuronv1alpha1.PlaybookAction) (*kubeneuronv1alpha1.KubeNeuron, []kubeneuronv1alpha1.GPURemediationPolicy, []kubeneuronv1alpha1.GPUPlaybook) {
	installation := testKubeNeuron()
	installation.Spec.Cloud = &kubeneuronv1alpha1.CloudSpec{Provider: provider}
	playbooks := []kubeneuronv1alpha1.GPUPlaybook{{
		ObjectMeta: metav1.ObjectMeta{Name: "cloud"},
		Spec: kubeneuronv1alpha1.GPUPlaybookSpec{
			KubeNeuronRef: installation.Name,
			Target:        kubeneuronv1alpha1.PlaybookTargetNode,
			Steps: []kubeneuronv1alpha1.PlaybookStep{{
				Name:     "act",
				Action:   act,
				Approval: kubeneuronv1alpha1.ApprovalRequired,
			}},
		},
	}}
	policies := []kubeneuronv1alpha1.GPURemediationPolicy{{
		ObjectMeta: metav1.ObjectMeta{Name: "p"},
		Spec: kubeneuronv1alpha1.GPURemediationPolicySpec{
			KubeNeuronRef: installation.Name,
			Priority:      1,
			Match:         kubeneuronv1alpha1.SignalMatch{Class: "fell-off-bus"},
			PlaybookRef:   "cloud",
		},
	}}
	return installation, policies, playbooks
}

// TestCloudCapabilityGateFailsClosed proves the operator rejects a playbook
// whose cloud action the configured provider cannot perform, and admits one it
// can — the whole point of the provider-neutral capability declaration.
func TestCloudCapabilityGateFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name     string
		provider string
		action   kubeneuronv1alpha1.PlaybookAction
		wantErr  string // substring; empty means compile must succeed
	}{
		{
			name:     "fully capable provider admits recycle",
			provider: fauxFullCloud,
			action:   kubeneuronv1alpha1.ActionRecycleNode,
		},
		{
			name:     "fully capable provider admits replace",
			provider: fauxFullCloud,
			action:   kubeneuronv1alpha1.ActionReplaceNode,
		},
		{
			name:     "replace-only provider rejects recycle",
			provider: fauxReplaceOnly,
			action:   kubeneuronv1alpha1.ActionRecycleNode,
			wantErr:  "reinitialize-in-place",
		},
		{
			name:     "replace-only provider admits replace",
			provider: fauxReplaceOnly,
			action:   kubeneuronv1alpha1.ActionReplaceNode,
		},
		{
			name:     "no-primitive provider rejects replace",
			provider: fauxNoPrimitive,
			action:   kubeneuronv1alpha1.ActionReplaceNode,
			wantErr:  "replace",
		},
		{
			name:     "unregistered provider fails closed",
			provider: fauxUnregistered,
			action:   kubeneuronv1alpha1.ActionRecycleNode,
			wantErr:  "not a known provider",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installation, policies, playbooks := cloudPlaybookInstallation(tc.provider, tc.action)
			_, err := CompileSnapshot(installation, policies, playbooks, nil, nil, nil)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("provider %q + %s: got error %v, want a clean compile", tc.provider, tc.action, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("provider %q + %s: got %v, want an error containing %q", tc.provider, tc.action, err, tc.wantErr)
			}
		})
	}
}

// --- Fix 6: an escalation cycle is rejected at compile time ---

// Two playbooks that escalate to each other (A->B->A) pass a per-playbook
// existence check but, under a persistent fault, would let the ladder repeat its
// destructive rungs forever. The compiler must reject the cycle.
func TestCompileSnapshotRejectsEscalationCycle(t *testing.T) {
	installation := testKubeNeuron()
	step := []kubeneuronv1alpha1.PlaybookStep{{Name: "reset", Action: kubeneuronv1alpha1.ActionGPUReset}}
	playbooks := []kubeneuronv1alpha1.GPUPlaybook{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "a"},
			Spec: kubeneuronv1alpha1.GPUPlaybookSpec{
				KubeNeuronRef: installation.Name, Target: kubeneuronv1alpha1.PlaybookTargetGPU,
				Steps: step, OnFailure: &kubeneuronv1alpha1.PlaybookFailure{PlaybookRef: "b"},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "b"},
			Spec: kubeneuronv1alpha1.GPUPlaybookSpec{
				KubeNeuronRef: installation.Name, Target: kubeneuronv1alpha1.PlaybookTargetGPU,
				Steps: step, OnFailure: &kubeneuronv1alpha1.PlaybookFailure{PlaybookRef: "a"},
			},
		},
	}
	policies := []kubeneuronv1alpha1.GPURemediationPolicy{{
		ObjectMeta: metav1.ObjectMeta{Name: "p"},
		Spec: kubeneuronv1alpha1.GPURemediationPolicySpec{
			KubeNeuronRef: installation.Name, Priority: 1,
			Match: kubeneuronv1alpha1.SignalMatch{Class: "fell-off-bus"}, PlaybookRef: "a",
		},
	}}
	_, err := CompileSnapshot(installation, policies, playbooks, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("A->B->A escalation must fail compile with a cycle error, got %v", err)
	}
}

// --- Fix 14: negative (and zero) durations are rejected at compile ---

// A negative flapWindow silently disables flap quarantine rather than tightening
// it; a negative/zero window or TTL diverges from the declared intent. These
// must fail compile, not compile into a snapshot that behaves nothing like the
// configuration.
func TestCompileSnapshotRejectsNonPositiveDurations(t *testing.T) {
	playbooks := []kubeneuronv1alpha1.GPUPlaybook{{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu-reset"},
		Spec: kubeneuronv1alpha1.GPUPlaybookSpec{
			KubeNeuronRef: "fleet", Target: kubeneuronv1alpha1.PlaybookTargetGPU,
			Steps: []kubeneuronv1alpha1.PlaybookStep{{Name: "reset", Action: kubeneuronv1alpha1.ActionGPUReset}},
		},
	}}
	policies := []kubeneuronv1alpha1.GPURemediationPolicy{{
		ObjectMeta: metav1.ObjectMeta{Name: "p"},
		Spec: kubeneuronv1alpha1.GPURemediationPolicySpec{
			KubeNeuronRef: "fleet", Priority: 1,
			Match: kubeneuronv1alpha1.SignalMatch{Class: "fell-off-bus"}, PlaybookRef: "gpu-reset",
		},
	}}

	for _, tc := range []struct {
		name string
		set  func(*kubeneuronv1alpha1.KubeNeuron)
		want string
	}{
		{"negative flap window", func(k *kubeneuronv1alpha1.KubeNeuron) { k.Spec.Safety.FlapWindow = "-24h" }, "flapWindow"},
		{"zero verify quiet window", func(k *kubeneuronv1alpha1.KubeNeuron) { k.Spec.Safety.VerifyQuietWindow = "0s" }, "verifyQuietWindow"},
		{"negative approval ttl", func(k *kubeneuronv1alpha1.KubeNeuron) { k.Spec.Approvals.TTL = "-1h" }, "ttl"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installation := testKubeNeuron()
			tc.set(installation)
			_, err := CompileSnapshot(installation, policies, playbooks, nil, nil, nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want an error mentioning %q", err, tc.want)
			}
		})
	}
}

// A negative cooldown on a playbook is likewise rejected.
func TestCompileSnapshotRejectsNegativePlaybookCooldown(t *testing.T) {
	installation := testKubeNeuron()
	playbooks := []kubeneuronv1alpha1.GPUPlaybook{{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu-reset"},
		Spec: kubeneuronv1alpha1.GPUPlaybookSpec{
			KubeNeuronRef: installation.Name, Target: kubeneuronv1alpha1.PlaybookTargetGPU,
			Cooldown: "-1h",
			Steps:    []kubeneuronv1alpha1.PlaybookStep{{Name: "reset", Action: kubeneuronv1alpha1.ActionGPUReset}},
		},
	}}
	policies := []kubeneuronv1alpha1.GPURemediationPolicy{{
		ObjectMeta: metav1.ObjectMeta{Name: "p"},
		Spec: kubeneuronv1alpha1.GPURemediationPolicySpec{
			KubeNeuronRef: installation.Name, Priority: 1,
			Match: kubeneuronv1alpha1.SignalMatch{Class: "fell-off-bus"}, PlaybookRef: "gpu-reset",
		},
	}}
	_, err := CompileSnapshot(installation, policies, playbooks, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "negative") {
		t.Fatalf("negative cooldown must fail compile, got %v", err)
	}
}

// Missing provider configuration must not disable detection by rejecting the
// entire snapshot. Execution eligibility is checked before the first cordon.
func TestCloudPackCompilesWithoutProviderForObservation(t *testing.T) {
	for _, act := range []kubeneuronv1alpha1.PlaybookAction{
		kubeneuronv1alpha1.ActionRecycleNode,
		kubeneuronv1alpha1.ActionReplaceNode,
	} {
		_, policies, playbooks := cloudPlaybookInstallation(fauxFullCloud, act)
		installation := testKubeNeuron() // no spec.cloud
		_, err := CompileSnapshot(installation, policies, playbooks, nil, nil, nil)
		if err != nil {
			t.Fatalf("%s with no provider must preserve the observation snapshot: %v", act, err)
		}
	}
}

func TestCompileSnapshotEmitsCheckpointAdvisoryOnlyWhenEnabled(t *testing.T) {
	compile := func(t *testing.T, spec *kubeneuronv1alpha1.CheckpointCoordinationSpec) (*config.CheckpointCoordination, string, error) {
		t.Helper()
		installation := testKubeNeuron()
		installation.Spec.Safety.CheckpointCoordination = spec
		policies, playbooks := testPolicyFixture()
		snapshot, err := CompileSnapshot(installation, policies, playbooks, nil, nil, nil)
		if err != nil {
			return nil, "", err
		}
		var compiled config.Config
		if err := yaml.Unmarshal(snapshot.PoliciesYAML, &compiled); err != nil {
			t.Fatalf("unmarshal compiled policies: %v", err)
		}
		return compiled.Safety.CheckpointCoordination, snapshot.Digest, nil
	}
	base := &kubeneuronv1alpha1.CheckpointCoordinationSpec{Enabled: true, Namespaces: []string{"training"}}

	cc, baseline, err := compile(t, base)
	if err != nil || cc == nil || cc.Advisory != nil {
		t.Fatalf("no advisory block: cc=%+v err=%v, want no advisory key", cc, err)
	}
	off := *base
	off.Advisory = &kubeneuronv1alpha1.CheckpointAdvisorySpec{Enabled: false, Budget: "30s"}
	cc, offDigest, err := compile(t, &off)
	if err != nil || cc.Advisory != nil {
		t.Fatalf("advisory enabled=false: cc=%+v err=%v, want no advisory key", cc, err)
	}
	if offDigest != baseline {
		t.Fatal("a disabled advisory must compile to the same digest as an absent one")
	}
	on := *base
	on.Advisory = &kubeneuronv1alpha1.CheckpointAdvisorySpec{Enabled: true}
	cc, onDigest, err := compile(t, &on)
	if err != nil || cc.Advisory == nil || !cc.Advisory.Enabled || cc.Advisory.Budget != config.CheckpointAdvisoryDefaultBudget {
		t.Fatalf("advisory enabled: cc=%+v err=%v, want enabled with the 10s default", cc.Advisory, err)
	}
	if onDigest == baseline {
		t.Fatal("an enabled advisory must change the digest")
	}
	over := *base
	over.Advisory = &kubeneuronv1alpha1.CheckpointAdvisorySpec{Enabled: true, Budget: "2m"}
	if _, _, err := compile(t, &over); err == nil {
		t.Fatal("a budget above the 60s ceiling must be rejected by the compiler")
	}
	// The compiler, like the CEL rule, never carries an advisory out of a
	// disabled block.
	disabled := &kubeneuronv1alpha1.CheckpointCoordinationSpec{Enabled: false, Advisory: &kubeneuronv1alpha1.CheckpointAdvisorySpec{Enabled: true}}
	cc, disabledDigest, err := compile(t, disabled)
	if err != nil || cc != nil {
		t.Fatalf("advisory inside a disabled block: cc=%+v err=%v, want nothing compiled", cc, err)
	}
	if _, absent, _ := compile(t, nil); disabledDigest != absent {
		t.Fatal("a disabled block with an advisory must compile to the absent digest")
	}
}

func TestCompileSnapshotEmitsImpactPreviewOnlyWhenEnabled(t *testing.T) {
	compile := func(t *testing.T, spec *kubeneuronv1alpha1.ImpactPreviewSpec) (*config.ImpactPreview, string, error) {
		t.Helper()
		installation := testKubeNeuron()
		installation.Spec.Safety.ImpactPreview = spec
		policies, playbooks := testPolicyFixture()
		snapshot, err := CompileSnapshot(installation, policies, playbooks, nil, nil, nil)
		if err != nil {
			return nil, "", err
		}
		var compiled config.Config
		if err := yaml.Unmarshal(snapshot.PoliciesYAML, &compiled); err != nil {
			t.Fatalf("unmarshal compiled policies: %v", err)
		}
		return compiled.Safety.ImpactPreview, snapshot.Digest, nil
	}
	ip, baseline, err := compile(t, nil)
	if err != nil || ip == nil || !ip.Enabled || ip.RequireForApproval || ip.WorkloadContext != (config.ImpactWorkloadContext{}) {
		t.Fatalf("absent: ip=%+v err=%v", ip, err)
	}
	ip, offDigest, err := compile(t, &kubeneuronv1alpha1.ImpactPreviewSpec{Enabled: ptr.To(false), Budget: "30s", MaxItems: 50})
	if err != nil || ip != nil || offDigest == baseline {
		t.Fatalf("disabled must have a distinct digest: ip=%+v err=%v same=%v", ip, err, offDigest == baseline)
	}
	ip, onDigest, err := compile(t, &kubeneuronv1alpha1.ImpactPreviewSpec{Enabled: ptr.To(true)})
	if err != nil || ip == nil || !ip.Enabled || ip.Budget != config.ImpactPreviewDefaultBudget || ip.MaxItems != config.ImpactPreviewDefaultItems || ip.RequireForApproval {
		t.Fatalf("enabled: ip=%+v err=%v, want the defaults", ip, err)
	}
	if onDigest != baseline {
		t.Fatal("explicit true must match the default")
	}
	ip, _, err = compile(t, &kubeneuronv1alpha1.ImpactPreviewSpec{Enabled: ptr.To(true), Budget: "20s", MaxItems: 500, RequireForApproval: true})
	if err != nil || ip.Budget.Std() != 20*time.Second || ip.MaxItems != 500 || !ip.RequireForApproval {
		t.Fatalf("explicit: ip=%+v err=%v", ip, err)
	}
	for name, spec := range map[string]*kubeneuronv1alpha1.ImpactPreviewSpec{
		"budget above the ceiling": {Enabled: ptr.To(true), Budget: "2m"},
		"items out of range":       {Enabled: ptr.To(true), MaxItems: 5},
		"require without enabled":  {Enabled: ptr.To(false), RequireForApproval: true},
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, err := compile(t, spec); err == nil {
				t.Fatalf("the compiler accepted %+v", spec)
			}
		})
	}
}

func TestCompileSnapshotEmitsCheckpointGroupsOnlyWhenEnabled(t *testing.T) {
	compile := func(t *testing.T, spec *kubeneuronv1alpha1.CheckpointCoordinationSpec) (*config.CheckpointCoordination, error) {
		t.Helper()
		installation := testKubeNeuron()
		installation.Spec.Safety.CheckpointCoordination = spec
		policies, playbooks := testPolicyFixture()
		snapshot, err := CompileSnapshot(installation, policies, playbooks, nil, nil, nil)
		if err != nil {
			return nil, err
		}
		var compiled config.Config
		if err := yaml.Unmarshal(snapshot.PoliciesYAML, &compiled); err != nil {
			t.Fatalf("unmarshal compiled policies: %v", err)
		}
		return compiled.Safety.CheckpointCoordination, nil
	}
	base := kubeneuronv1alpha1.CheckpointCoordinationSpec{Enabled: true, Namespaces: []string{"training"}}
	off := base
	off.Groups = &kubeneuronv1alpha1.CheckpointGroupsSpec{Enabled: false, MaxGroupSize: 9}
	cc, err := compile(t, &off)
	if err != nil || cc.Groups != nil {
		t.Fatalf("groups off: cc.Groups=%+v err=%v", cc.Groups, err)
	}
	on := base
	on.Groups = &kubeneuronv1alpha1.CheckpointGroupsSpec{Enabled: true}
	cc, err = compile(t, &on)
	if err != nil || cc.Groups == nil || !cc.Groups.Enabled || cc.Groups.MaxGroupSize != checkpoint.DefaultMaxGroupSize || cc.Groups.CrossNode {
		t.Fatalf("groups on: cc.Groups=%+v err=%v, want the defaults", cc.Groups, err)
	}
	explicit := base
	explicit.Groups = &kubeneuronv1alpha1.CheckpointGroupsSpec{Enabled: true, MaxGroupSize: 8, CrossNode: true}
	cc, err = compile(t, &explicit)
	if err != nil || cc.Groups.MaxGroupSize != 8 || !cc.Groups.CrossNode {
		t.Fatalf("explicit: cc.Groups=%+v err=%v", cc.Groups, err)
	}
	over := base
	over.Groups = &kubeneuronv1alpha1.CheckpointGroupsSpec{Enabled: true, MaxGroupSize: 600}
	if _, err := compile(t, &over); err == nil {
		t.Fatal("a group size above the ceiling must be rejected by the compiler")
	}
}

func TestCompileSnapshotCarriesWorkloadContextOnlyWithThePreview(t *testing.T) {
	compile := func(spec *kubeneuronv1alpha1.ImpactPreviewSpec) *config.ImpactPreview {
		installation := testKubeNeuron()
		installation.Spec.Safety.ImpactPreview = spec
		policies, playbooks := testPolicyFixture()
		snapshot, err := CompileSnapshot(installation, policies, playbooks, nil, nil, nil)
		if err != nil {
			t.Fatalf("CompileSnapshot: %v", err)
		}
		var compiled config.Config
		if err := yaml.Unmarshal(snapshot.PoliciesYAML, &compiled); err != nil {
			t.Fatal(err)
		}
		return compiled.Safety.ImpactPreview
	}
	if ip := compile(&kubeneuronv1alpha1.ImpactPreviewSpec{Enabled: ptr.To(false), WorkloadContext: &kubeneuronv1alpha1.ImpactWorkloadContextSpec{Kueue: true}}); ip != nil {
		t.Fatalf("a disabled preview carried its context: %+v", ip)
	}
	ip := compile(&kubeneuronv1alpha1.ImpactPreviewSpec{Enabled: ptr.To(true), WorkloadContext: &kubeneuronv1alpha1.ImpactWorkloadContextSpec{BatchJobs: true, KubeRay: true}})
	if ip == nil || !ip.WorkloadContext.BatchJobs || ip.WorkloadContext.Kueue || !ip.WorkloadContext.KubeRay {
		t.Fatalf("context = %+v", ip)
	}
	b, k, r := impactContextSelection(func() *kubeneuronv1alpha1.KubeNeuron {
		i := testKubeNeuron()
		i.Spec.Safety.ImpactPreview = &kubeneuronv1alpha1.ImpactPreviewSpec{Enabled: ptr.To(true), WorkloadContext: &kubeneuronv1alpha1.ImpactWorkloadContextSpec{Kueue: true}}
		return i
	}())
	if b || !k || r {
		t.Fatalf("selection = %v %v %v", b, k, r)
	}
}

func TestCompileSnapshotManualRecoveryBaseline(t *testing.T) {
	policies, playbooks := testPolicyFixture()
	for _, value := range []string{"bad", "0s", "-1h", "720h1ms", "", "1ms", "720h"} {
		t.Run(value, func(t *testing.T) {
			installation := testKubeNeuron()
			installation.Spec.ManualRecoveryBaseline = value
			_, err := CompileSnapshot(installation, policies, playbooks, nil, nil, nil)
			switch value {
			case "", "1ms", "720h":
				if err != nil {
					t.Fatal(err)
				}
			default:
				if err == nil || (!strings.Contains(err.Error(), "manualRecoveryBaseline") && !strings.Contains(err.Error(), "manual_recovery_baseline")) {
					t.Fatalf("expected a baseline error, got %v", err)
				}
			}
		})
	}
}

func TestDisabledNodeLevelActionsRejectResetPlaybook(t *testing.T) {
	installation := testKubeNeuron()
	installation.Spec.Safety.NodeLevelActions = false
	_, books := testPolicyFixture()
	_, err := compilePlaybookIndex(installation, books)
	if err == nil || !strings.Contains(err.Error(), "spec.safety.nodeLevelActions is disabled") {
		t.Fatalf("expected disabled node-level action error, got %v", err)
	}
}

func TestOperatorDeniesRebootAndKeepsInstallationCompilable(t *testing.T) {
	installation := testKubeNeuron()
	policies, books := testPolicyFixture()
	books[0].Spec.Target = kubeneuronv1alpha1.PlaybookTargetNode
	books[0].Spec.Steps[0].Action = kubeneuronv1alpha1.ActionReboot
	installation.Spec.Safety.NodeLevelActions = false
	observeDeniedPlaybooks(installation.Name, books, "InstallationOptInRequired", "Node-level actions are off in spec.safety.nodeLevelActions on this installation. To turn them on, follow docs/install.md#allow-node-level-actions-on-a-cloud-cluster")
	if len(books[0].Spec.Steps) != 1 || books[0].Spec.Steps[0].Action != kubeneuronv1alpha1.ActionObserve {
		t.Fatal("denied reboot must reduce the playbook to observation")
	}
	if _, err := CompileSnapshot(installation, policies, books, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
}

// The observe step that takes the place of a denied playbook says why, in the
// words of the NodeLevelActionsAllowed condition for each cause, and the
// compiled playbook keeps that note for the controller.
func TestDeniedPlaybookStepSaysWhy(t *testing.T) {
	const prefix = "Node-level actions are not allowed for this installation, so this step did not run; the incident is only observed. "
	for _, tc := range []struct{ reason, message, step string }{
		{"OperatorPermissionRequired", inventory.DiagnosticMessage("OperatorPermissionRequired"), "operator-permission-required"},
		{"InstallationOptInRequired", inventory.DiagnosticMessage("InstallationOptInRequired"), "installation-opt-in-required"},
		{"InstallationOptInRequired", "Node-level actions are off in spec.safety.nodeLevelActions on this installation. To turn them on, follow docs/install.md#allow-node-level-actions-on-a-cloud-cluster", "installation-opt-in-required"},
	} {
		installation := testKubeNeuron()
		policies, books := testPolicyFixture()
		books[0].Spec.Target = kubeneuronv1alpha1.PlaybookTargetNode
		books[0].Spec.Steps[0].Action = kubeneuronv1alpha1.ActionReboot
		installation.Spec.Safety.NodeLevelActions = false
		observeDeniedPlaybooks(installation.Name, books, tc.reason, tc.message)
		step := books[0].Spec.Steps[0]
		if tc.message == "" || step.Name != tc.step || step.Params["note"] != prefix+tc.message {
			t.Fatalf("%s: step %q note %q", tc.reason, step.Name, step.Params["note"])
		}
		snap, err := CompileSnapshot(installation, policies, books, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, content := range snap.Playbooks {
			if text := string(content); strings.Contains(text, "notify.observe") && strings.Contains(text, tc.step) && strings.Contains(text, "did not run") {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s: the compiled playbooks lack the note: %v", tc.reason, snap.Playbooks)
		}
	}
}

func TestControllerDeploymentCarriesHostToolingPermission(t *testing.T) {
	for _, tc := range []struct {
		name, condition string
		tooling         *kubeneuronv1alpha1.HostToolingSpec
		wantReason      string
		wantPath        bool
	}{
		{"default", "InstallationOptInRequired", nil, "", false},
		{"operator refused", "OperatorPermissionRequired", nil, "OperatorPermissionRequired", false},
		{"endpoint only", "InstallationOptInRequired", &kubeneuronv1alpha1.HostToolingSpec{DCGMEndpoint: "localhost:5555"}, "InstallationOptInRequired", false},
		{"allowed without path", "", nil, "", false},
		{"allowed with path", "", &kubeneuronv1alpha1.HostToolingSpec{BinDir: "/usr/bin", DCGMIPath: "/usr/bin/dcgmi"}, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := testKubeNeuron()
			root.Spec.Agent.HostTooling = tc.tooling
			root.Spec.Safety.NodeLevelActions = tc.condition == ""
			if tc.condition != "" {
				root.Status.Conditions = []metav1.Condition{{Type: "NodeLevelActionsAllowed", Status: metav1.ConditionFalse, Reason: tc.condition, ObservedGeneration: root.Generation}}
			}
			policies, books := testPolicyFixture()
			observeDeniedPlaybooks(root.Name, books, tc.condition, inventory.DiagnosticMessage(tc.condition))
			snap, err := CompileSnapshot(root, policies, books, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			deployment, err := controllerDeployment(root, snap)
			if err != nil {
				t.Fatal(err)
			}
			values := map[string]string{}
			for _, env := range deployment.Spec.Template.Spec.Containers[0].Env {
				values[env.Name] = env.Value
			}
			if values["KUBENEURON_NODE_LEVEL_DENIAL"] != tc.wantReason || (values["KUBENEURON_DCGMI_PATH_SET"] == "true") != tc.wantPath {
				t.Fatalf("denial=%q path set=%q", values["KUBENEURON_NODE_LEVEL_DENIAL"], values["KUBENEURON_DCGMI_PATH_SET"])
			}
		})
	}
}
