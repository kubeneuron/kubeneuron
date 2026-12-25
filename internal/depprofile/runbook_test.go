// SPDX-License-Identifier: Apache-2.0

package depprofile

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/kubeneuron/kubeneuron/internal/impact"
)

// Names an on-call reader acts on in docs/runbooks.md are checked against
// the files and constants that produce them: the alerts a firing
// KubeNeuronControllersAllDown inhibits, and the reasons of an unavailable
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

// mutedBy says whether the shipped Alertmanager mutes an alert with the labels
// of target while one with the labels of source is active.
func (cfg amConfig) mutedBy(t *testing.T, target, source map[string]string) bool {
	t.Helper()
	all := func(where string, matchers []string, labels map[string]string) bool {
		for _, m := range matchers {
			if !parseMatcher(t, where, m).matches(t, labels) {
				return false
			}
		}
		return true
	}
	for _, rule := range cfg.InhibitRules {
		equal := true
		for _, name := range rule.Equal {
			// Alertmanager takes a missing label for an empty one.
			equal = equal && source[name] == target[name]
		}
		if equal && all("inhibit source", rule.SourceMatchers, source) && all("inhibit target", rule.TargetMatchers, target) {
			return true
		}
	}
	return false
}

// The alerts that need a controller are muted while no controller of their own
// installation and cluster answers, and not for one of two replicas or for an
// outage elsewhere.
func TestAlertmanagerMutesOnlyWhatNoControllerCanHandle(t *testing.T) {
	type labels = map[string]string
	const allDown, down = "KubeNeuronControllersAllDown", "KubeNeuronControllerDown"
	target := func(name string, l labels) labels {
		out := labels{"alertname": name, "job": "kubeneuron-controller", "instance": "192.0.2.9:8080", "node": "node-1"}
		for k, v := range l {
			out[k] = v
		}
		return out
	}
	cfg := loadAlertmanagerConfig(t)
	for _, tc := range []struct {
		name   string
		source labels
		target labels
		muted  bool
	}{
		{"all controllers of the installation are down", labels{"alertname": allDown, "installation": "a"}, labels{"installation": "a"}, true},
		{"the same in one of several clusters", labels{"alertname": allDown, "installation": "a", "cluster": "east"}, labels{"installation": "a", "cluster": "east"}, true},
		{"a scrape that sets neither label", labels{"alertname": allDown}, labels{}, true},
		{"another installation is down", labels{"alertname": allDown, "installation": "b"}, labels{"installation": "a"}, false},
		{"another cluster is down", labels{"alertname": allDown, "installation": "a", "cluster": "west"}, labels{"installation": "a", "cluster": "east"}, false},
		{"only the outage names an installation", labels{"alertname": allDown, "installation": "a"}, labels{}, false},
		{"only the outage names a cluster", labels{"alertname": allDown, "installation": "a", "cluster": "east"}, labels{"installation": "a"}, false},
		{"one controller target is down", target(down, labels{"installation": "a"}), labels{"installation": "a"}, false},
		{"one controller target is down in a scrape without the labels", target(down, nil), labels{}, false},
		{"no controller target is left", labels{"alertname": down, "job": "kubeneuron-controller"}, labels{"installation": "a"}, true},
		{"no controller target is left and only the alerts name a cluster", labels{"alertname": down, "job": "kubeneuron-controller"}, labels{"installation": "a", "cluster": "east"}, false},
		{"nobody leads, or the scrape does not see who does", labels{"alertname": "KubeNeuronControllerNoLeader", "installation": "a"}, labels{"installation": "a"}, false},
	} {
		for _, name := range []string{"KubeNeuronAgentDown", "KubeNeuronSignalsDropped", "KubeNeuronNotificationsDropped", "KubeNeuronAgentSpoolBacklog", "KubeNeuronIncidentNeedsHuman"} {
			if got := cfg.mutedBy(t, target(name, tc.target), tc.source); got != tc.muted {
				t.Errorf("%s: %s muted = %v, want %v", tc.name, name, got, tc.muted)
			}
		}
	}

	// One page for the outage itself, and never none: the mute of the others
	// comes with a page of the same installation.
	if !cfg.mutedBy(t, labels{"alertname": allDown, "installation": "a"}, target(down, labels{"installation": "a"})) {
		t.Errorf("%s is not muted while %s of the same installation fires", allDown, down)
	}
	if cfg.mutedBy(t, labels{"alertname": allDown, "installation": "a"}, target(down, labels{"installation": "b"})) {
		t.Errorf("%s is muted by %s of another installation", allDown, down)
	}
	for _, source := range shippedAlertNames(t) {
		if cfg.mutedBy(t, target(down, labels{"installation": "a"}), labels{"alertname": source, "installation": "a"}) {
			t.Errorf("%s is muted by %s", down, source)
		}
	}
}

// An exporter that is down mutes the per-GPU alerts of its own node, and none
// of a node with the same name in another cluster. A cluster label on one of
// the two alerts only mutes nothing.
func TestAlertmanagerMutesPerGPUAlertsOfTheSameNodeOnly(t *testing.T) {
	type labels = map[string]string
	cfg := loadAlertmanagerConfig(t)
	for _, tc := range []struct {
		name           string
		source, target labels
		muted          bool
	}{
		{"the same node in a store without cluster labels", labels{"node": "n1"}, labels{"node": "n1"}, true},
		{"the same node of the same cluster", labels{"node": "n1", "cluster": "east"}, labels{"node": "n1", "cluster": "east"}, true},
		{"another node", labels{"node": "n2"}, labels{"node": "n1"}, false},
		{"another node of the same cluster", labels{"node": "n2", "cluster": "east"}, labels{"node": "n1", "cluster": "east"}, false},
		{"a node of the same name in another cluster", labels{"node": "n1", "cluster": "west"}, labels{"node": "n1", "cluster": "east"}, false},
		{"only the exporter alert names a cluster", labels{"node": "n1", "cluster": "east"}, labels{"node": "n1"}, false},
		{"only the GPU alert names a cluster", labels{"node": "n1"}, labels{"node": "n1", "cluster": "east"}, false},
	} {
		tc.source["alertname"] = "GpuExporterDown"
		tc.target["gpu"], tc.target["UUID"] = "0", "GPU-1"
		for _, name := range []string{"GpuRemappedRowsHigh", "GpuPcieReplayHigh", "GpuThermalThrottle", "GpuTempCritical", "GpuPowerBrake"} {
			tc.target["alertname"] = name
			if got := cfg.mutedBy(t, tc.target, tc.source); got != tc.muted {
				t.Errorf("%s: %s muted = %v, want %v", tc.name, name, got, tc.muted)
			}
		}
	}
}

// One notification never mixes two installations, two clusters or two nodes.
func TestAlertmanagerGroupsByInstallationAndCluster(t *testing.T) {
	want := []string{"alertname", "installation", "cluster", "node", "UUID"}
	var walk func(where string, r amRoute)
	walk = func(where string, r amRoute) {
		if len(r.GroupBy) != 0 || where == "route" {
			if !slices.Equal(r.GroupBy, want) {
				t.Errorf("%s: group_by = %v, want %v", where, r.GroupBy, want)
			}
		}
		for i, child := range r.Routes {
			walk(fmt.Sprintf("%s.routes[%d]", where, i), child)
		}
	}
	walk("route", loadAlertmanagerConfig(t).Route)
}

// The ControllersAllDown entry names exactly the alerts the shipped
// Alertmanager inhibits while it fires.
func TestRunbookControllersAllDownInhibitedAlertsMatchAlertmanager(t *testing.T) {
	cfg := loadAlertmanagerConfig(t)
	var want []string
	for _, name := range shippedAlertNames(t) {
		if cfg.mutedBy(t, map[string]string{"alertname": name}, map[string]string{"alertname": "KubeNeuronControllersAllDown"}) {
			want = append(want, name)
		}
	}
	if len(want) == 0 {
		t.Fatal("no shipped alert is inhibited by KubeNeuronControllersAllDown; the harness is broken")
	}

	entry := squash(section(t, string(readFile(t, runbooksPath)), "### KubeNeuronControllersAllDown"))
	start := strings.Index(entry, " inhibits ")
	if start < 0 {
		t.Fatalf("%s: the KubeNeuronControllersAllDown entry does not say what it inhibits", runbooksPath)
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
		t.Errorf("%s: KubeNeuronControllersAllDown entry says it inhibits %v; the Alertmanager inhibits %v", runbooksPath, got, want)
	}
}

// The ImpactPreviewUnavailable entry names, as a reason, only codes the
// preview carries, and every code the controller sets.
func TestRunbookImpactPreviewReasonsAreCodes(t *testing.T) {
	codes := map[string]bool{
		impact.UnavailableListingFailed: true, impact.UnavailableListingTimeout: true,
		impact.UnavailablePayloadTooLarge: true, impact.UnavailableNoPendingStep: true,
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
