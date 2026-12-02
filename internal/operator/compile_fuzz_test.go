// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode"

	yamlv3 "gopkg.in/yaml.v3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
	"github.com/kubeneuron/kubeneuron/internal/action"
	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/detect"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
)

// fuzzInputLimit bounds a fuzzed set of resources: what these targets check
// is the compiler, not the YAML decoder's own limits.
const fuzzInputLimit = 64 << 10

// fuzzResources is one installation's custom resources as a person writes
// them: the spec overlays the test installation, so a seed only names what it
// changes.
type fuzzResources struct {
	KubeNeuron *kubeneuronv1alpha1.KubeNeuronSpec `json:"kubeNeuron,omitempty"`
	Policies   []struct {
		Name string                                      `json:"name"`
		Spec kubeneuronv1alpha1.GPURemediationPolicySpec `json:"spec"`
	} `json:"policies,omitempty"`
	Playbooks []struct {
		Name string                             `json:"name"`
		Spec kubeneuronv1alpha1.GPUPlaybookSpec `json:"spec"`
	} `json:"playbooks,omitempty"`
	Mappings []struct {
		Name string                                  `json:"name"`
		Spec kubeneuronv1alpha1.GPUSignalMappingSpec `json:"spec"`
	} `json:"mappings,omitempty"`
	Windows []struct {
		Name string                                      `json:"name"`
		Spec kubeneuronv1alpha1.GPUMaintenanceWindowSpec `json:"spec"`
	} `json:"windows,omitempty"`
	Nodes []struct {
		Name string                               `json:"name"`
		Spec kubeneuronv1alpha1.GPUNodeConfigSpec `json:"spec"`
	} `json:"nodes,omitempty"`
}

// fuzzSeeds are made-up installations: each changes the test installation
// in one way a person might.
var fuzzSeeds = []string{
	``,
	`
policies: [{name: gsp, spec: {kubeNeuronRef: fleet, match: {class: gsp-error}, playbookRef: gpu-reset}}]
playbooks: [{name: gpu-reset, spec: {kubeNeuronRef: fleet, target: GPU, steps: [{name: reset, action: GPUReset}]}}]
mappings: [{name: m, spec: {kubeNeuronRef: fleet, source: xid, xidCodes: [79], class: fell-off-bus, severity: critical}}]
windows: [{name: w, spec: {kubeNeuronRef: fleet, startsAt: "2026-01-01T00:00:00Z", endsAt: "2026-01-02T00:00:00Z", pauseAutomation: true, nodeSelector: {matchLabels: {pool: gpu}}}}]
nodes: [{name: n1, spec: {kubeNeuronRef: fleet, nodeName: gpu-1, paused: true}}]
`,
	`
policies: [{name: gsp, spec: {kubeNeuronRef: fleet, priority: 10, match: {class: gsp-error}, playbookRef: gpu-reset}}]
playbooks: [{name: gpu-reset, spec: {kubeNeuronRef: fleet, target: GPU, cooldown: 30m, steps: [{name: idle, action: IdleCheck, timeout: 2m}, {name: reset, action: GPUReset, timeout: 5m}]}}]
`,
	`
kubeNeuron: {safety: {nodeLevelActions: true, executionMode: Enabled, destructiveExecution: {nodeSelector: {pool: gpu}, acknowledgement: "I understand these nodes may be reset, rebooted, or destroyed"}}}
policies: [{name: dbe, spec: {kubeNeuronRef: fleet, match: {class: ecc-dbe}, playbookRef: drain}}]
playbooks: [{name: drain, spec: {kubeNeuronRef: fleet, target: Node, effects: [nodeScheduling], steps: [{name: c, action: Cordon}, {name: d, action: Drain, timeout: 10m}, {name: r, action: Reboot, approval: Required}]}}]
`,
	`
kubeNeuron: {safety: {executionMode: Enabled, destructiveExecution: {nodeSelector: {}, acknowledgement: "I understand these nodes may be reset, rebooted, or destroyed"}}}
policies: [{name: dbe, spec: {kubeNeuronRef: fleet, match: {class: ecc-dbe}, playbookRef: drain}}]
playbooks: [{name: drain, spec: {kubeNeuronRef: fleet, target: Node, steps: [{name: c, action: Cordon}]}}]
`,
	`
policies: [{name: dbe, spec: {kubeNeuronRef: fleet, match: {class: ecc-dbe}, playbookRef: a}}]
playbooks:
  - {name: a, spec: {kubeNeuronRef: fleet, target: Node, cooldown: -1s, steps: [{name: c, action: Cordon}], onFailure: {playbookRef: b}}}
  - {name: b, spec: {kubeNeuronRef: fleet, target: Node, steps: [{name: r, action: Reboot}], onFailure: {playbookRef: a}}}
`,
	`
kubeNeuron: {safety: {flapWindow: -1h, verifyQuietWindow: 0s, flapCount: -3}, approvals: {ttl: -1m}}
policies: [{name: gsp, spec: {kubeNeuronRef: fleet, match: {class: gsp-error}, playbookRef: gpu-reset}}]
playbooks: [{name: gpu-reset, spec: {kubeNeuronRef: fleet, target: GPU, steps: [{name: reset, action: GPUReset, timeout: 9999999999h}]}}]
`,
	`
policies: [{name: gsp, spec: {kubeNeuronRef: fleet, match: {class: gsp-error}, playbookRef: gpu-reset}}]
playbooks: [{name: gpu-reset, spec: {kubeNeuronRef: fleet, target: GPU, steps: [{name: reset, action: GPUReset}]}}]
mappings:
  - {name: m1, spec: {kubeNeuronRef: fleet, source: xid, xidCodes: [79], class: fell-off-bus, severity: critical}}
  - {name: m2, spec: {kubeNeuronRef: fleet, source: xid, xidCodes: [79], class: ecc-dbe, severity: critical}}
  - {name: m3, spec: {kubeNeuronRef: fleet, source: fault, faults: [{vendor: nvidia, code: ecc-dbe}], class: x, severity: info}}
  - {name: m4, spec: {kubeNeuronRef: fleet, source: alertmanager, alertName: GpuHot, class: thermal, severity: warning, labels: {a: b}}}
`,
	`
policies: [{name: gsp, spec: {kubeNeuronRef: fleet, match: {class: gsp-error}, playbookRef: gpu-reset}}]
playbooks: [{name: gpu-reset, spec: {kubeNeuronRef: fleet, target: GPU, steps: [{name: reset, action: GPUReset}]}}]
windows:
  - {name: w, spec: {kubeNeuronRef: fleet, startsAt: "2026-01-01T00:00:00Z", endsAt: "2026-01-02T00:00:00Z", pauseAutomation: true, nodeSelector: {matchLabels: {pool: gpu}}}}
  - {name: v, spec: {kubeNeuronRef: fleet, startsAt: "2026-01-02T00:00:00+05:00", endsAt: "2026-01-01T00:00:00Z", pauseAutomation: true}}
nodes:
  - {name: n1, spec: {kubeNeuronRef: fleet, nodeName: gpu-1, paused: true}}
  - {name: n2, spec: {kubeNeuronRef: fleet, nodeName: gpu-1}}
`,
}

// shippedResources reads a shipped policy pack as resources of the test
// installation.
func shippedResources(f *testing.F, dir string) []byte {
	f.Helper()
	var r fuzzResources
	for _, file := range []string{"playbooks.yaml", "policies.yaml"} {
		data, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			f.Fatal(err)
		}
		for _, doc := range strings.Split(string(data), "\n---") {
			var head struct {
				Kind     string `json:"kind"`
				Metadata struct {
					Name string `json:"name"`
				} `json:"metadata"`
			}
			if err := yaml.Unmarshal([]byte(doc), &head); err != nil {
				f.Fatal(err)
			}
			switch head.Kind {
			case "GPUPlaybook":
				var o kubeneuronv1alpha1.GPUPlaybook
				if err := yaml.Unmarshal([]byte(doc), &o); err != nil {
					f.Fatal(err)
				}
				o.Spec.KubeNeuronRef = "fleet"
				r.Playbooks = append(r.Playbooks, struct {
					Name string                             `json:"name"`
					Spec kubeneuronv1alpha1.GPUPlaybookSpec `json:"spec"`
				}{o.Name, o.Spec})
			case "GPURemediationPolicy":
				var o kubeneuronv1alpha1.GPURemediationPolicy
				if err := yaml.Unmarshal([]byte(doc), &o); err != nil {
					f.Fatal(err)
				}
				o.Spec.KubeNeuronRef = "fleet"
				r.Policies = append(r.Policies, struct {
					Name string                                      `json:"name"`
					Spec kubeneuronv1alpha1.GPURemediationPolicySpec `json:"spec"`
				}{o.Name, o.Spec})
			}
		}
	}
	if len(r.Playbooks) == 0 || len(r.Policies) == 0 {
		f.Fatalf("%s: no playbooks or policies read", dir)
	}
	out, err := yaml.Marshal(r)
	if err != nil {
		f.Fatal(err)
	}
	return out
}

// fuzzObjects decodes resources into the objects CompileSnapshot takes.
func fuzzObjects(r fuzzResources) (
	*kubeneuronv1alpha1.KubeNeuron,
	[]kubeneuronv1alpha1.GPURemediationPolicy,
	[]kubeneuronv1alpha1.GPUPlaybook,
	[]kubeneuronv1alpha1.GPUSignalMapping,
	[]kubeneuronv1alpha1.GPUMaintenanceWindow,
	[]kubeneuronv1alpha1.GPUNodeConfig,
) {
	installation := testKubeNeuron()
	if r.KubeNeuron != nil {
		installation.Spec = *r.KubeNeuron
	}
	policies := make([]kubeneuronv1alpha1.GPURemediationPolicy, len(r.Policies))
	for i, p := range r.Policies {
		policies[i] = kubeneuronv1alpha1.GPURemediationPolicy{ObjectMeta: metav1.ObjectMeta{Name: p.Name}, Spec: p.Spec}
	}
	books := make([]kubeneuronv1alpha1.GPUPlaybook, len(r.Playbooks))
	for i, p := range r.Playbooks {
		books[i] = kubeneuronv1alpha1.GPUPlaybook{ObjectMeta: metav1.ObjectMeta{Name: p.Name}, Spec: p.Spec}
	}
	mappings := make([]kubeneuronv1alpha1.GPUSignalMapping, len(r.Mappings))
	for i, m := range r.Mappings {
		mappings[i] = kubeneuronv1alpha1.GPUSignalMapping{ObjectMeta: metav1.ObjectMeta{Name: m.Name}, Spec: m.Spec}
	}
	windows := make([]kubeneuronv1alpha1.GPUMaintenanceWindow, len(r.Windows))
	for i, w := range r.Windows {
		windows[i] = kubeneuronv1alpha1.GPUMaintenanceWindow{ObjectMeta: metav1.ObjectMeta{Name: w.Name}, Spec: w.Spec}
	}
	nodes := make([]kubeneuronv1alpha1.GPUNodeConfig, len(r.Nodes))
	for i, n := range r.Nodes {
		nodes[i] = kubeneuronv1alpha1.GPUNodeConfig{ObjectMeta: metav1.ObjectMeta{Name: n.Name}, Spec: n.Spec}
	}
	return installation, policies, books, mappings, windows, nodes
}

// FuzzCompileSnapshot: a set of custom resources either fails to compile
// with a printable error, or compiles into files the controller loads with
// its own loaders, unchanged, with the same guarantees: a live configuration
// names its nodes, every step has a supported action and the approval it
// needs, and a compile of the same resources gives the same digest.
func FuzzCompileSnapshot(f *testing.F) {
	for _, s := range fuzzSeeds {
		f.Add([]byte(s))
	}
	for _, dir := range []string{"../../config/policies", "../../config/cloud-policies"} {
		f.Add(shippedResources(f, dir))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > fuzzInputLimit {
			return
		}
		r := fuzzResources{}
		// The base installation is overlaid, not replaced: decode its spec
		// first, then the document over it.
		base := testKubeNeuron().Spec
		r.KubeNeuron = &base
		if err := yaml.Unmarshal(data, &r); err != nil {
			return
		}
		installation, policies, books, mappings, windows, nodes := fuzzObjects(r)
		snap, err := CompileSnapshot(installation, policies, books, mappings, windows, nodes)
		if err != nil {
			assertPrintable(t, err)
			return
		}
		again, err := CompileSnapshot(fuzzObjects(r))
		if err != nil || again.Digest != snap.Digest {
			t.Fatalf("a second compile differs: %v", err)
		}

		dir := t.TempDir()
		path := filepath.Join(dir, "policies.yaml")
		if err := os.WriteFile(path, snap.PoliciesYAML, 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(path)
		if err != nil {
			t.Fatalf("the controller refuses the compiled configuration: %v\n%s", err, snap.PoliciesYAML)
		}
		written, err := yamlv3.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(written, snap.PoliciesYAML) {
			t.Fatalf("the loaded configuration differs from the compiled one:\n%s\n%s", snap.PoliciesYAML, written)
		}
		s := cfg.Safety
		if !s.DryRun && len(s.DestructiveExecutionNodeSelector) == 0 && !s.DestructiveExecutionAllNodes {
			t.Fatal("live configuration without a node selector compiled")
		}

		bookDir := filepath.Join(dir, "playbooks")
		if err := os.Mkdir(bookDir, 0o700); err != nil {
			t.Fatal(err)
		}
		for name, data := range snap.Playbooks {
			if err := os.WriteFile(filepath.Join(bookDir, name), data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		loaded, err := playbook.LoadRuntimeDir(bookDir, s.NodeLevelActions)
		if err != nil {
			t.Fatalf("the controller refuses the compiled playbooks: %v", err)
		}
		for _, book := range loaded {
			if book.Cooldown < 0 {
				t.Fatalf("playbook %q: negative cooldown compiled", book.Name)
			}
			for _, step := range book.Steps {
				def, ok := action.ByWire(step.Action)
				if !ok || !action.Supported(step.Action) {
					t.Fatalf("playbook %q step %q: unknown action %q compiled", book.Name, step.Name, step.Action)
				}
				if step.Timeout < 0 {
					t.Fatalf("playbook %q step %q: negative timeout compiled", book.Name, step.Name)
				}
				if def.ForcesApproval && !step.NeedsApproval() {
					t.Fatalf("playbook %q step %q: %s compiled without approval", book.Name, step.Name, step.Action)
				}
			}
		}
		for _, p := range cfg.Policies {
			if loaded[p.Playbook] == nil {
				t.Fatalf("policy for %s names playbook %q, which was not compiled", p.Match.Class, p.Playbook)
			}
		}

		overrides, err := config.LoadSignalOverridesFromBytes(snap.MappingsYAML)
		if err != nil {
			t.Fatalf("the controller refuses the compiled mappings: %v\n%s", err, snap.MappingsYAML)
		}
		if _, err := detect.NewCatalog(overrides); err != nil {
			t.Fatalf("the compiled mappings do not build a catalog: %v", err)
		}
		if _, err := config.LoadWindowsFromBytes(snap.WindowsYAML); err != nil {
			t.Fatalf("the controller refuses the compiled windows: %v\n%s", err, snap.WindowsYAML)
		}
		if _, err := config.LoadNodeConfigsFromBytes(snap.NodeConfigsYAML); err != nil {
			t.Fatalf("the controller refuses the compiled node configs: %v\n%s", err, snap.NodeConfigsYAML)
		}
	})
}

// assertPrintable fails when an error text carries a character that a
// terminal or a log reader acts on.
func assertPrintable(t *testing.T, err error) {
	t.Helper()
	for _, r := range err.Error() {
		if r == unicode.ReplacementChar || !unicode.IsPrint(r) && r != ' ' && r != '\n' {
			t.Fatalf("error text carries %U: %q", r, err.Error())
		}
	}
}
