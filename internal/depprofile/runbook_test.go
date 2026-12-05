// SPDX-License-Identifier: Apache-2.0

package depprofile

import (
	"regexp"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/kubeneuron/kubeneuron/internal/impact"
)

// Names an on-call reader acts on in docs/runbooks.md are checked against
// the files and constants that produce them: the alerts a firing
// KubeNeuronControllerDown inhibits, and the reasons of an unavailable
// impact preview.

const runbooksPath = "docs/runbooks.md"

var backticked = regexp.MustCompile("`([^`]+)`")

// shippedAlertNames reads every alert name from the canonical rule files,
// once each: KubeNeuronAgentDown is in two of them.
func shippedAlertNames(t *testing.T) []string {
	t.Helper()
	var names []string
	seen := map[string]bool{}
	for _, f := range []string{"gpu-rules.yaml", "gpu-alert-rules.yaml", "gpu-shadow-rules.yaml", "self-rules.yaml"} {
		var doc struct {
			Groups []struct {
				Rules []struct {
					Alert string `yaml:"alert"`
				} `yaml:"rules"`
			} `yaml:"groups"`
		}
		rel := vmalertRulesDir + "/" + f
		if err := yaml.Unmarshal(readFile(t, rel), &doc); err != nil {
			t.Fatalf("%s: %v", rel, err)
		}
		for _, g := range doc.Groups {
			for _, r := range g.Rules {
				if r.Alert != "" && !seen[r.Alert] {
					seen[r.Alert] = true
					names = append(names, r.Alert)
				}
			}
		}
	}
	if len(names) == 0 {
		t.Fatal("no alert names read; the harness is broken")
	}
	return names
}

// The ControllerDown entry names exactly the alerts the shipped
// Alertmanager inhibits while it fires.
func TestRunbookControllerDownInhibitedAlertsMatchAlertmanager(t *testing.T) {
	cfg := loadAlertmanagerConfig(t)
	var want []string
	for _, name := range shippedAlertNames(t) {
		target := map[string]string{"alertname": name}
		for _, rule := range cfg.InhibitRules {
			if len(rule.SourceMatchers) != 1 ||
				!parseMatcher(t, "inhibit source", rule.SourceMatchers[0]).matches(t, map[string]string{"alertname": "KubeNeuronControllerDown"}) {
				continue
			}
			all := true
			for _, m := range rule.TargetMatchers {
				all = all && parseMatcher(t, "inhibit target", m).matches(t, target)
			}
			if all {
				want = append(want, name)
			}
		}
	}
	if len(want) == 0 {
		t.Fatal("no shipped alert is inhibited by KubeNeuronControllerDown; the harness is broken")
	}

	entry := squash(section(t, string(readFile(t, runbooksPath)), "### KubeNeuronControllerDown"))
	start := strings.Index(entry, " inhibits ")
	if start < 0 {
		t.Fatalf("%s: the KubeNeuronControllerDown entry does not say what it inhibits", runbooksPath)
	}
	sentence := entry[start:]
	sentence = sentence[:strings.IndexAny(sentence, ";.")]
	var got []string
	for _, m := range backticked.FindAllStringSubmatch(sentence, -1) {
		got = append(got, m[1])
	}
	sort.Strings(want)
	sort.Strings(got)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("%s: KubeNeuronControllerDown entry says it inhibits %v; the Alertmanager inhibits %v", runbooksPath, got, want)
	}
}

// The ImpactPreviewUnavailable entry names, as a reason, only codes the
// preview carries, and every code the controller sets. TopologyUnavailable
// and StoreUnavailable are declared but nothing sets them: a failed topology
// read only leaves the topology out of the preview.
func TestRunbookImpactPreviewReasonsAreCodes(t *testing.T) {
	codes := map[string]bool{
		impact.UnavailableListingFailed: true, impact.UnavailableListingTimeout: true,
		impact.UnavailablePayloadTooLarge: true, impact.UnavailableNoPendingStep: true,
		impact.UnavailableTopologyFailed: false, impact.UnavailableStoreMissing: false,
	}
	reasonLike := regexp.MustCompile(`^[A-Z][a-z]+(?:[A-Z][a-z]+)+$`)
	entry := section(t, string(readFile(t, runbooksPath)), "### KubeNeuronImpactPreviewUnavailable")
	named := map[string]bool{}
	for _, m := range backticked.FindAllStringSubmatch(entry, -1) {
		if !reasonLike.MatchString(m[1]) {
			continue
		}
		set, known := codes[m[1]]
		if !known {
			t.Errorf("%s: KubeNeuronImpactPreviewUnavailable names %q, which is no impact preview reason", runbooksPath, m[1])
		} else if !set {
			t.Errorf("%s: KubeNeuronImpactPreviewUnavailable names %q, which the controller does not set", runbooksPath, m[1])
		}
		named[m[1]] = true
	}
	for code, set := range codes {
		if set && !named[code] {
			t.Errorf("%s: KubeNeuronImpactPreviewUnavailable does not name the reason %q", runbooksPath, code)
		}
	}
}
