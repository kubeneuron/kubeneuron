// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"os"
	"regexp"
	"strings"
	"testing"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
	"sigs.k8s.io/yaml"
)

// docs/playbook-authoring.md shows a worked example and a cloud policy for an
// installation named fleet. A reader copies them as written, so they must
// load into the CRD types strictly and compile with what the page says they
// need beside them.

const playbookAuthoringPath = "../../docs/playbook-authoring.md"

// playbookAuthoringExamples returns the GPUPlaybooks and GPURemediationPolicies
// of the page's yaml blocks, decoded strictly.
func playbookAuthoringExamples(t *testing.T) ([]kubeneuronv1alpha1.GPUPlaybook, []kubeneuronv1alpha1.GPURemediationPolicy) {
	t.Helper()
	src, err := os.ReadFile(playbookAuthoringPath)
	if err != nil {
		t.Fatal(err)
	}
	var books []kubeneuronv1alpha1.GPUPlaybook
	var policies []kubeneuronv1alpha1.GPURemediationPolicy
	for _, block := range regexp.MustCompile("(?ms)^```yaml\n(.*?)^```$").FindAllStringSubmatch(string(src), -1) {
		for _, doc := range splitYAMLDocuments(block[1]) {
			var head struct {
				APIVersion string `json:"apiVersion"`
				Kind       string `json:"kind"`
			}
			if err := yaml.Unmarshal([]byte(doc), &head); err != nil || head.APIVersion != kubeneuronv1alpha1.GroupVersion.String() {
				continue // a fragment or another API's object
			}
			switch head.Kind {
			case "GPUPlaybook":
				var book kubeneuronv1alpha1.GPUPlaybook
				if err := yaml.UnmarshalStrict([]byte(doc), &book); err != nil {
					t.Fatalf("%s: GPUPlaybook %v", playbookAuthoringPath, err)
				}
				books = append(books, book)
			case "GPURemediationPolicy":
				var policy kubeneuronv1alpha1.GPURemediationPolicy
				if err := yaml.UnmarshalStrict([]byte(doc), &policy); err != nil {
					t.Fatalf("%s: GPURemediationPolicy %v", playbookAuthoringPath, err)
				}
				policies = append(policies, policy)
			}
		}
	}
	return books, policies
}

// The worked example: a GPU-target drain-and-reset with the quiesce steps,
// escalating to a playbook named reboot, for the installation fleet.
func TestPlaybookAuthoringWorkedExampleCompiles(t *testing.T) {
	books, policies := playbookAuthoringExamples(t)
	var example []kubeneuronv1alpha1.GPURemediationPolicy
	for _, p := range policies {
		if p.Spec.PlaybookRef == "drain-and-reset" {
			example = append(example, p)
		}
	}
	if len(books) != 1 || books[0].Name != "drain-and-reset" || len(example) != 1 {
		t.Fatalf("expected the worked example's drain-and-reset playbook and its policy in %s, found %d playbooks and %d policies for it",
			playbookAuthoringPath, len(books), len(example))
	}
	reboot := kubeneuronv1alpha1.GPUPlaybook{}
	reboot.Name = "reboot"
	reboot.Spec = kubeneuronv1alpha1.GPUPlaybookSpec{
		KubeNeuronRef: "fleet",
		Target:        "Node",
		Steps:         []kubeneuronv1alpha1.PlaybookStep{{Name: "cordon", Action: "Cordon"}},
	}
	compile := func(nodeLevel bool, withReboot bool) error {
		installation := testKubeNeuron()
		installation.Spec.Safety.NodeLevelActions = nodeLevel
		all := []kubeneuronv1alpha1.GPUPlaybook{*books[0].DeepCopy()}
		if withReboot {
			all = append(all, *reboot.DeepCopy())
		}
		_, err := CompileSnapshot(installation, []kubeneuronv1alpha1.GPURemediationPolicy{*example[0].DeepCopy()}, all, nil, nil, nil)
		return err
	}
	if err := compile(true, true); err != nil {
		t.Fatalf("the worked example does not compile with nodeLevelActions and a reboot playbook: %v", err)
	}
	// The page names both conditions; each is needed.
	if err := compile(false, true); err == nil {
		t.Error("the worked example compiled without spec.safety.nodeLevelActions; the page says it needs it")
	}
	if err := compile(true, false); err == nil {
		t.Error("the worked example compiled without a playbook named reboot; the page says it needs one")
	}
}

// The cloud policy names the installer's cloud ladder for the installation
// fleet, so it compiles beside the playbooks install.sh writes for that name.
func TestPlaybookAuthoringCloudPolicyCompilesBesideTheInstallersPack(t *testing.T) {
	_, policies := playbookAuthoringExamples(t)
	var cloud []kubeneuronv1alpha1.GPURemediationPolicy
	for _, p := range policies {
		if strings.Contains(p.Spec.PlaybookRef, "cloud") {
			cloud = append(cloud, p)
		}
	}
	if len(cloud) != 1 {
		t.Fatalf("expected one cloud policy example in %s, found %d", playbookAuthoringPath, len(cloud))
	}
	script, err := os.ReadFile(installScript)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.ReplaceAll(string(script), "$NAME", "fleet")
	var books []kubeneuronv1alpha1.GPUPlaybook
	for _, heredoc := range regexp.MustCompile(`(?ms)^\s*cat\b[^\n]*<<EOF\n(.*?)^EOF$`).FindAllStringSubmatch(text, -1) {
		for _, book := range decodeGPUPlaybooks(t, installScript, heredoc[1]) {
			if book.Labels["kubeneuron.io/policy-pack"] == "cloud" {
				books = append(books, book)
			}
		}
	}
	if len(books) == 0 {
		t.Fatalf("found no cloud pack playbooks in %s", installScript)
	}
	installation := testKubeNeuron()
	installation.Spec.Safety.NodeLevelActions = false // the installation default
	for _, provider := range []string{"aws", "azure", "gcp"} {
		installation.Spec.Cloud = &kubeneuronv1alpha1.CloudSpec{Provider: provider}
		if _, err := CompileSnapshot(installation, cloud, books, nil, nil, nil); err != nil {
			t.Errorf("%s: the cloud policy example does not compile beside the installer's playbooks for fleet: %v", provider, err)
		}
	}
}
