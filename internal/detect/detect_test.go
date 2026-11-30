// SPDX-License-Identifier: Apache-2.0

package detect

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func TestClassifyXIDCriticalCodes(t *testing.T) {
	critical := map[int]types.ProblemClass{
		48: types.ClassECCDBE,
		64: types.ClassRowRemapFailure,
		74: types.ClassNVLink,
		79: types.ClassFellOffBus,
		95: types.ClassECCDBE,
	}
	for code, wantClass := range critical {
		info, ok := ClassifyXID(code)
		if !ok {
			t.Fatalf("XID %d must be classified", code)
		}
		if info.Class != wantClass {
			t.Errorf("XID %d class = %s, want %s", code, info.Class, wantClass)
		}
		if info.Severity != types.SeverityCritical {
			t.Errorf("XID %d severity = %s, want critical", code, info.Severity)
		}
		if info.Threshold != 0 {
			t.Errorf("XID %d must act on first occurrence, has threshold %d", code, info.Threshold)
		}
	}
}

func TestClassifyXIDAppLevelHasThreshold(t *testing.T) {
	for _, code := range []int{13, 31} {
		info, ok := ClassifyXID(code)
		if !ok {
			t.Fatalf("XID %d must be classified", code)
		}
		if info.Class != types.ClassXIDApp {
			t.Errorf("XID %d class = %s, want %s", code, info.Class, types.ClassXIDApp)
		}
		if info.Threshold == 0 {
			t.Errorf("XID %d is app-level and must have an occurrence threshold", code)
		}
	}
}

func TestClassifyXIDUnknown(t *testing.T) {
	if _, ok := ClassifyXID(9999); ok {
		t.Error("unknown XID must not be actionable")
	}
}

func TestSignalFromAgentEvent(t *testing.T) {
	ev := types.AgentEvent{
		Node: "node07", GPUIndex: 3, GPUUUID: "GPU-abc",
		XID: 79, Raw: "NVRM: Xid ...", Timestamp: time.Now(),
	}
	sig, ok := SignalFromAgentEvent(ev)
	if !ok {
		t.Fatal("XID 79 must produce a signal")
	}
	if sig.Class != types.ClassFellOffBus || sig.Target.Node != "node07" || sig.Target.GPUUUID != "GPU-abc" {
		t.Errorf("unexpected signal: %+v", sig)
	}
	if sig.Evidence["xid"] != "79" {
		t.Errorf("evidence xid = %q, want 79", sig.Evidence["xid"])
	}
}

// A spoofed or malformed severity label at the webhook must not become an
// authoritative severity that could drive escalation: it is ignored in favor of
// the validated default. A known severity still wins.
func TestSignalFromAlertIgnoresUnknownSeverity(t *testing.T) {
	base := Alert{
		Status: "firing",
		Labels: map[string]string{"alertname": "GpuRowRemapFailure", "node": "n1"},
	}

	base.Labels["severity"] = "emergency" // not a known severity
	sig, ok := SignalFromAlert(base)
	if !ok {
		t.Fatal("a known firing alert must still map even with a bad severity label")
	}
	if sig.Severity != types.SeverityWarning {
		t.Fatalf("unknown severity must fall back to the validated default; got %q", sig.Severity)
	}

	base.Labels["severity"] = "critical" // a known severity is honored
	sig, _ = SignalFromAlert(base)
	if sig.Severity != types.SeverityCritical {
		t.Fatalf("a known severity must be honored; got %q", sig.Severity)
	}
}

func TestSignalFromAlert(t *testing.T) {
	a := Alert{
		Status: "firing",
		Labels: map[string]string{
			"alertname": "GpuRowRemapFailure",
			"severity":  "critical",
			"node":      "node03",
			"UUID":      "GPU-def",
			"gpu":       "5",
		},
		StartsAt: time.Now(),
	}
	sig, ok := SignalFromAlert(a)
	if !ok {
		t.Fatal("known firing alert must produce a signal")
	}
	if sig.Class != types.ClassRowRemapFailure {
		t.Errorf("class = %s, want %s", sig.Class, types.ClassRowRemapFailure)
	}
	if sig.Target.Node != "node03" || sig.Target.GPUUUID != "GPU-def" || sig.Target.GPUIndex != 5 {
		t.Errorf("unexpected target: %+v", sig.Target)
	}

	a.Status = "resolved"
	if _, ok := SignalFromAlert(a); ok {
		t.Error("resolved alerts must not produce signals")
	}

	a.Status = "firing"
	a.Labels["alertname"] = "SomethingUnknown"
	if _, ok := SignalFromAlert(a); ok {
		t.Error("unknown alert names must not produce signals")
	}
}

// TestAlertMapMatchesShippedRules cross-checks alertClassMap against the
// alert names defined in configs/vmalert/gpu-rules.yaml so code and rules
// cannot drift apart silently.
func TestAlertMapMatchesShippedRules(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "configs", "vmalert", "gpu-rules.yaml"))
	if err != nil {
		t.Fatalf("reading shipped rules: %v", err)
	}
	re := regexp.MustCompile(`(?m)^\s*- alert:\s*(\S+)`)
	shipped := map[string]bool{}
	for _, m := range re.FindAllStringSubmatch(string(data), -1) {
		shipped[m[1]] = true
	}
	if len(shipped) == 0 {
		t.Fatal("no alerts found in shipped rules — parsing broken?")
	}
	for name := range shipped {
		if _, ok := alertClassMap[name]; !ok {
			t.Errorf("shipped alert %q has no class mapping in alertClassMap", name)
		}
	}
	for _, name := range KnownAlertNames() {
		if !shipped[name] {
			t.Errorf("alertClassMap entry %q has no shipped vmalert rule", name)
		}
	}
}

func TestXID92HasDedicatedClass(t *testing.T) {
	info, ok := ClassifyXID(92)
	if !ok {
		t.Fatal("XID 92 must be classified")
	}
	if info.Class == types.ClassECCDBE {
		t.Fatal("XID 92 (corrected SBE rate) must not share the critical DBE class")
	}
	if info.Class != types.ClassECCSBERate {
		t.Fatalf("XID 92 class = %s, want %s", info.Class, types.ClassECCSBERate)
	}
}

func TestSignalFromAlertNormalizesInstanceToHost(t *testing.T) {
	for _, tc := range []struct {
		labels map[string]string
		want   string
	}{
		// node label wins untouched.
		{map[string]string{"alertname": "GpuExporterDown", "node": "gpu-node-1", "instance": "10.0.0.5:9400"}, "gpu-node-1"},
		// Hostname (dcgm-exporter) preferred over instance.
		{map[string]string{"alertname": "GpuExporterDown", "Hostname": "gpu-node-2", "instance": "10.0.0.5:9400"}, "gpu-node-2"},
		// instance fallback loses its port.
		{map[string]string{"alertname": "GpuExporterDown", "instance": "gpu-node-3:9400"}, "gpu-node-3"},
		// bare-host instance passes through.
		{map[string]string{"alertname": "GpuExporterDown", "instance": "gpu-node-4"}, "gpu-node-4"},
	} {
		sig, ok := SignalFromAlert(Alert{Status: "firing", Labels: tc.labels})
		if !ok {
			t.Fatalf("alert %v must map to a signal", tc.labels)
		}
		if sig.Target.Node != tc.want {
			t.Errorf("labels %v: node = %q, want %q", tc.labels, sig.Target.Node, tc.want)
		}
	}
}

// The catalog's occurrence thresholds are enforced through ObservePolicy,
// not merely documented: XID 13 (3/1h) must surface, an override must win,
// and classes without thresholds must report ok=false.
func TestCatalogObservePolicy(t *testing.T) {
	// XIDs 13/31 (3/1h) and 43 (10/24h) share ClassXIDApp; the largest
	// threshold wins as the fail-closed direction.
	threshold, window, ok := (*Catalog)(nil).ObservePolicy(types.ClassXIDApp)
	if !ok || threshold != 10 || window != 24*time.Hour {
		t.Fatalf("built-in xid-app policy = %d/%s ok=%v, want 10/24h true", threshold, window, ok)
	}
	if _, _, ok := (*Catalog)(nil).ObservePolicy(types.ClassECCDBE); ok {
		t.Fatal("classes without a catalog threshold must report ok=false")
	}

	over, err := NewCatalog([]config.SignalOverride{{
		Name: "xid13-override", XIDCodes: []int{13},
		Class: types.ProblemClass("custom-13"), Severity: types.SeverityWarning,
	}})
	if err != nil {
		t.Fatal(err)
	}
	// The override replaces XID 13 entirely (no threshold declared); the
	// class threshold must now come only from the remaining built-ins.
	if threshold, _, ok := over.ObservePolicy(types.ClassXIDApp); !ok || threshold != 10 {
		t.Fatalf("post-override xid-app threshold = %d ok=%v, want 10 from XIDs 31/43", threshold, ok)
	}
}

// kubeNeuronSignalAlerts are the KubeNeuron* alerts of the deployed VMRule
// that are not self-health alerts: Alertmanager sends KubeNeuronAgentDown to
// the controller webhook, which opens an incident from it, so its canonical
// file is gpu-rules.yaml, and self-rules.yaml must not hold it.
var kubeNeuronSignalAlerts = map[string]bool{"KubeNeuronAgentDown": true}

// TestDeployedSelfRulesMirrorCanonicalAlerts pins the deployed VMRule to the
// canonical SELF-health rules: an operator running their own Prometheus loads
// configs/vmalert/self-rules.yaml directly, and the two must not fork. Every
// canonical rule ships in the deployed VMRule word for word (expression,
// duration, labels and annotations), and every KubeNeuron* alert of the
// deployed VMRule is a canonical self rule, except the signals above, which
// are in gpu-rules.yaml.
func TestDeployedSelfRulesMirrorCanonicalAlerts(t *testing.T) {
	deployed := map[string]alertRule{}
	for _, g := range loadDeployedVMRuleGroups(t, legacyVMRuleName) {
		for _, r := range g.Rules {
			if strings.HasPrefix(r.Alert, "KubeNeuron") {
				deployed[r.Alert] = r
			}
		}
	}
	canonical := map[string]alertRule{}
	for _, g := range loadRuleGroups(t, "configs/vmalert/self-rules.yaml") {
		for _, r := range g.Rules {
			canonical[r.Alert] = r
			got, ok := deployed[r.Alert]
			switch {
			case kubeNeuronSignalAlerts[r.Alert]:
				t.Errorf("%s is a signal for the controller; it does not belong in the self rules", r.Alert)
			case !ok:
				t.Errorf("canonical self alert %q is missing from the deployed VMRule", r.Alert)
			case !reflect.DeepEqual(got, r):
				t.Errorf("canonical self alert %q differs from the deployed one:\n%+v\ndeployed:\n%+v", r.Alert, r, got)
			}
		}
	}
	if len(canonical) == 0 {
		t.Fatal("no alerts found in the canonical self rules — parsing broken?")
	}
	signals := map[string]bool{}
	for _, g := range loadRuleGroups(t, "configs/vmalert/gpu-rules.yaml") {
		for _, r := range g.Rules {
			signals[r.Alert] = true
		}
	}
	for name := range deployed {
		switch {
		case kubeNeuronSignalAlerts[name] && !signals[name]:
			t.Errorf("%s is listed as a signal but is not in configs/vmalert/gpu-rules.yaml", name)
		case !kubeNeuronSignalAlerts[name] && canonical[name].Alert == "":
			t.Errorf("deployed self alert %q is missing from configs/vmalert/self-rules.yaml", name)
		}
	}
}

// TestDeployedRulesContainCanonicalAlerts pins the deployed VMRule
// (deploy/kubernetes/dependencies/observability/rules.yaml) to the canonical
// vmalert rules file: every canonical signal alert must ship in the deployed
// profile, so the two files cannot fork silently again.
func TestDeployedRulesContainCanonicalAlerts(t *testing.T) {
	canonical, err := os.ReadFile(filepath.Join("..", "..", "configs", "vmalert", "gpu-rules.yaml"))
	if err != nil {
		t.Fatalf("reading canonical rules: %v", err)
	}
	deployed, err := os.ReadFile(filepath.Join("..", "..", "deploy", "kubernetes", "dependencies", "observability", "rules.yaml"))
	if err != nil {
		t.Fatalf("reading deployed rules: %v", err)
	}
	re := regexp.MustCompile(`(?m)^\s*- alert:\s*(\S+)`)
	deployedNames := map[string]bool{}
	for _, m := range re.FindAllStringSubmatch(string(deployed), -1) {
		deployedNames[m[1]] = true
	}
	canonicalCount := 0
	for _, m := range re.FindAllStringSubmatch(string(canonical), -1) {
		canonicalCount++
		if !deployedNames[m[1]] {
			t.Errorf("canonical alert %q is missing from the deployed VMRule", m[1])
		}
	}
	if canonicalCount == 0 {
		t.Fatal("no alerts found in canonical rules — parsing broken?")
	}
}

// TestEveryAgentEventEncodingCarriesTheNormalizedDeviceAddress pins the one
// rule that lets a kernel fault and a vendor tool's later report be recognized
// as the same physical GPU.
//
// The kernel names an off-the-bus device by PCI address and nothing else, so
// the incident it opens can be addressed only that way. The store then matches
// the vendor tool's UUID-bearing report against that address to PROMOTE the
// incident onto the real device. If either signal builder drops the address, or
// carries it in the source's own spelling, the match fails: the incident stays
// unattributed, an empty GPU UUID is read as a permanent infeasibility, and a
// node that has already been cordoned and drained is parked for a human
// although the exact device was identified seconds after the fault.
//
// Both encodings are checked because they are two builders of one thing, and
// the vendor key has already been added to one of them and not the other.
func TestEveryAgentEventEncodingCarriesTheNormalizedDeviceAddress(t *testing.T) {
	for _, tc := range []struct {
		name string
		ev   types.AgentEvent
	}{
		// The address is nvidia-smi's spelling of the slot the kernel printed
		// as "0000:3b:00"; both must reduce to one comparable identity.
		{"genuine XID", types.AgentEvent{
			Node: "node07", GPUIndex: -1, PCIAddr: "00000000:3B:00.0", XID: 79,
		}},
		{"neutral fault envelope", types.AgentEvent{
			Node: "node07", GPUIndex: -1, PCIAddr: "00000000:3B:00.0",
			Fault: &types.FaultSignal{Vendor: "nvidia", Source: "nvidia-smi", Code: "ecc-dbe"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sig, ok := SignalFromAgentEvent(tc.ev)
			if !ok {
				t.Fatalf("the %s must be actionable; the test would otherwise prove nothing", tc.name)
			}
			if sig.Target.PCIAddr != "0000:3b:00" {
				t.Fatalf("the %s produced a target addressed %q, want %q: an incident opened from a kernel "+
					"fault can be matched to its device ONLY by this address, so a dropped or unnormalized "+
					"one leaves the incident permanently unattributed — the node is cordoned, drained and "+
					"parked for a human with no reset possible",
					tc.name, sig.Target.PCIAddr, "0000:3b:00")
			}
			// The catalog-aware builder is the copy the controller actually
			// calls, and the two have drifted before.
			viaCatalog, ok := (*Catalog)(nil).SignalFromAgentEvent(tc.ev)
			if !ok || viaCatalog.Target != sig.Target {
				t.Fatalf("Catalog.SignalFromAgentEvent produced target %+v (ok=%v), want %+v: the builder the "+
					"controller uses must not carry a different device identity from the package-level one",
					viaCatalog.Target, ok, sig.Target)
			}
		})
	}
}

// The evidence of an alert keeps only the annotations the shipped rules
// write, each cut to a bounded length: the rest is whatever the poster of
// the webhook chose, and it goes into the audit trail.
func TestAlertEvidenceKeepsOnlyKnownAnnotations(t *testing.T) {
	long := strings.Repeat("é", maxAlertEvidence)
	sig, ok := SignalFromAlert(Alert{Status: "firing", Labels: map[string]string{"alertname": "GpuNvlinkCrcErrors", "Hostname": "n1"},
		Annotations: map[string]string{"summary": "NVLink CRC errors", "description": long, "runbook_url": "https://example.test/rb", "token": "secret", "note": "x"}})
	if !ok {
		t.Fatal("the alert made no signal")
	}
	if len(sig.Evidence) != 4 || sig.Evidence["alertname"] != "GpuNvlinkCrcErrors" || sig.Evidence["summary"] != "NVLink CRC errors" || sig.Evidence["runbook_url"] != "https://example.test/rb" {
		t.Fatalf("evidence = %v", sig.Evidence)
	}
	if d := sig.Evidence["description"]; len(d) > maxAlertEvidence+len("…") || !utf8.ValidString(d) || !strings.HasSuffix(d, "…") {
		t.Fatalf("description of %d bytes, valid UTF-8 %v", len(d), utf8.ValidString(d))
	}
}
