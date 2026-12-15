// SPDX-License-Identifier: Apache-2.0
package inventory

import (
	"strings"
	"testing"
	"time"
)

func TestParseInventorySummary(t *testing.T) {
	now := time.Now().UTC()
	want := Summary{ObservedAt: now, LastReportAt: now, ReportingNodes: 2, GPUs: 4, ResetConfirmed: true, AdvertisedNodes: 2}
	data := want.Data()
	data["extra"] = "ignored"
	got, err := Parse(data, now)
	if err != nil || got != want {
		t.Fatalf("round trip: %+v, %v", got, err)
	}
	for key, value := range map[string]string{"schemaVersion": "2", "observedAt": now.Add(time.Hour).Format(time.RFC3339Nano), "lastReportAt": "", "gpuCount": "2147483648", "advertisedNodes": "-1", "reportingNodes": "0", "resetConfirmed": "TRUE"} {
		data := want.Data()
		data[key] = value
		if _, err := Parse(data, now); err == nil {
			t.Errorf("accepted %s=%q", key, value)
		}
	}
}

func TestNVIDIANodesAndDiagnosticText(t *testing.T) {
	now := time.Now().UTC()
	want := Summary{ObservedAt: now, LastReportAt: now, ReportingNodes: 2, AdvertisedNodes: 3, NVIDIANodes: 2, Diagnostic: "RuntimeDidNotExposeGPUs"}
	got, err := Parse(want.Data(), now)
	if err != nil || got != want {
		t.Fatalf("round trip: %+v, %v", got, err)
	}
	data := want.Data()
	data["nvidiaNodes"] = "4"
	if _, err := Parse(data, now); err == nil {
		t.Error("accepted more NVIDIA nodes than advertised ones")
	}
	if text := DiagnosticText(want); !strings.HasPrefix(text, "Kubernetes advertises NVIDIA GPUs on 2 nodes, but the agents see none.") ||
		!strings.HasSuffix(text, "not device health.") {
		t.Fatalf("text = %q", text)
	}
	want.NVIDIANodes = 1
	if text := DiagnosticText(want); !strings.HasPrefix(text, "Kubernetes advertises NVIDIA GPUs on 1 node, but") {
		t.Fatalf("text = %q", text)
	}
	if DiagnosticText(Summary{Diagnostic: "DeviceAccessDisabled"}) != "Agents do not inventory GPUs because spec.agent.deviceAccess is None. Node replacement does not depend on this; after a replacement KubeNeuron checks node readiness and advertised capacity, not device health." {
		t.Fatal(DiagnosticText(Summary{Diagnostic: "DeviceAccessDisabled"}))
	}
}

// The RuntimeDidNotExposeGPUs text names the device plugin that gives GPUs
// only to Pods that request them, and the docs section on host tooling, with
// and without a count of nodes.
func TestRuntimeDidNotExposeGPUsText(t *testing.T) {
	const rest = ", but the agents see none. One cause is that the NVIDIA container runtime is not the default runtime on these nodes, so the devices were not exposed to the agent. " +
		"Another is a device plugin that gives GPUs only to Pods that request them, as seen on GKE Container-Optimized OS: there the agent sees GPUs only through host tooling with node-level actions, which runs the agent privileged. " +
		"See docs/operations.md#nvidia-host-tooling-in-the-agent-daemonset. " +
		"Node replacement does not depend on this; after a replacement KubeNeuron checks node readiness and advertised capacity, not device health."
	for _, c := range []struct {
		text, want string
	}{
		{DiagnosticMessage("RuntimeDidNotExposeGPUs"), "Kubernetes advertises NVIDIA GPUs" + rest},
		{DiagnosticText(Summary{Diagnostic: "RuntimeDidNotExposeGPUs"}), "Kubernetes advertises NVIDIA GPUs" + rest},
		{DiagnosticText(Summary{Diagnostic: "RuntimeDidNotExposeGPUs", NVIDIANodes: 1}), "Kubernetes advertises NVIDIA GPUs on 1 node" + rest},
		{DiagnosticText(Summary{Diagnostic: "RuntimeDidNotExposeGPUs", NVIDIANodes: 3}), "Kubernetes advertises NVIDIA GPUs on 3 nodes" + rest},
	} {
		if c.text != c.want {
			t.Errorf("text = %q\nwant   %q", c.text, c.want)
		}
	}
}

// The nodes outside the agent selector are written only when there are
// some, read back, and refused when they are not a count of the advertised
// nodes. Their line says them in the singular and the plural.
func TestUnselectedNodes(t *testing.T) {
	now := time.Now().UTC()
	want := Summary{ObservedAt: now, LastReportAt: now, ReportingNodes: 1, AdvertisedNodes: 3, UnselectedNodes: 2}
	got, err := Parse(want.Data(), now)
	if err != nil || got != want {
		t.Fatalf("round trip: %+v, %v", got, err)
	}
	if _, ok := (Summary{ObservedAt: now, AdvertisedNodes: 3}).Data()["unselectedNodes"]; ok {
		t.Error("wrote a zero count of nodes outside the agent selector")
	}
	for _, value := range []string{"0", "-1", "4", "two", "2147483648"} {
		data := want.Data()
		data["unselectedNodes"] = value
		if _, err := Parse(data, now); err == nil {
			t.Errorf("accepted unselectedNodes=%q", value)
		}
	}
	if got := UnselectedNodesText(1); got != "1 node with GPUs is outside spec.agent.nodeSelector: no agent runs on it and KubeNeuron does not watch it" {
		t.Errorf("text = %q", got)
	}
	if got := UnselectedNodesText(2); got != "2 nodes with GPUs are outside spec.agent.nodeSelector: no agent runs on them and KubeNeuron does not watch them" {
		t.Errorf("text = %q", got)
	}
}

// Where host tooling waits for the installation's opt-in, the text gives both
// ways out: remove the host tooling, or set the two together, with the link
// last and no full stop after it.
func TestInstallationOptInGivesBothWaysOut(t *testing.T) {
	const want = "Host tooling is configured in spec.agent.hostTooling, but the agent cannot mount it until node-level actions are enabled in spec.safety.nodeLevelActions. " +
		"If you do not need node-level actions, remove spec.agent.hostTooling instead. " +
		"Otherwise set them together: see docs/install.md#allow-node-level-actions-on-a-cloud-cluster"
	if got := DiagnosticMessage("InstallationOptInRequired"); got != want {
		t.Fatalf("text = %q", got)
	}
}

func TestAgentReporting(t *testing.T) {
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name     string
		lastSeen time.Time
		want     bool
	}{
		{"never reported", time.Time{}, false},
		{"just now", now, true},
		{"at the bound", now.Add(-AgentFreshness), true},
		{"past the bound", now.Add(-AgentFreshness - time.Second), false},
		{"later than now", now.Add(time.Second), false},
	} {
		if got := AgentReporting(tc.lastSeen, now); got != tc.want {
			t.Errorf("%s: AgentReporting = %v, want %v", tc.name, got, tc.want)
		}
	}
	if AgentFreshness != 3*time.Minute {
		t.Errorf("AgentFreshness = %v, want three inventory intervals of a minute", AgentFreshness)
	}
}
