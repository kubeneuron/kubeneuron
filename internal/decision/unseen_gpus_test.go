// SPDX-License-Identifier: Apache-2.0

package decision

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/inventory"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A node that shows NVIDIA GPUs and whose agent, which reports, registered
// none stays Unknown with EvidenceStale when it is observed or a Quick or
// Extended health check asks. Both say that the agent does not see the GPUs
// and why, in the words of the
// GPUVisibility condition, and asks to check how the agent reads them rather
// than for fresh evidence, which such an agent cannot send. Any other request
// finds no evidence, exactly as before, and an agent that no longer reports
// is said to be silent.
func TestReadinessSaysWhyTheAgentSeesNoGPUs(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	const unseen = "this node shows NVIDIA GPUs, but its agent registered none and has sent no accelerator report. "
	gpuNode := func(request Request, reason string) Snapshot {
		s := testSnapshot(now)
		s.Report, s.Profile, s.Request = nil, nil, request
		s.AcceleratorPresence, s.GPUVisibilityReason = AcceleratorPresenceUnseen, reason
		return s
	}
	for _, tc := range []struct{ reason, explanation string }{
		{"HostToolingNotConfigured", unseen + "Node-level actions are on (spec.safety.nodeLevelActions). " +
			"With them the agent reads NVIDIA GPUs only through the host tooling named in spec.agent.hostTooling, which is not set, " +
			"so agents running with this setting report no NVIDIA GPUs. " +
			"Set spec.agent.hostTooling for the node image (see docs/operations.md#nvidia-host-tooling-in-the-agent-daemonset). If its binDir or libDirs exist only on the nodes with NVIDIA GPUs, first keep agents off the other nodes with spec.agent.nodeSelector: an agent Pod does not start on a node that lacks a directory it mounts, and the installation stops being Ready. If you do not need node-level actions, turn them off instead"},
		{"RuntimeDidNotExposeGPUs", unseen + strings.TrimSuffix(inventory.DiagnosticMessage("RuntimeDidNotExposeGPUs"), ".")},
		{"DeviceAccessDisabled", unseen + strings.TrimSuffix(inventory.DiagnosticMessage("DeviceAccessDisabled"), ".")},
		{"", unseen + "Check how the agent reads the GPUs (spec.agent.deviceAccess, and spec.agent.hostTooling with node-level actions; " +
			"see docs/operations.md#nvidia-host-tooling-in-the-agent-daemonset) and the agent log on this node"},
	} {
		for _, request := range []Request{{}, {Class: ActionObserve}, {Class: ActionDiagnostic}} {
			got := Evaluate(gpuNode(request, tc.reason))
			if got.State != StateUnknown || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonEvidenceStale}) ||
				!reflect.DeepEqual(got.RequiredActions, []string{"check_agent_gpu_access"}) || got.Permitted() {
				t.Errorf("%q, %q: %s %v %v, permitted %v", tc.reason, request.Class, got.State, got.ReasonCodes, got.RequiredActions, got.Permitted())
			}
			if got.Explanation != tc.explanation || got.HumanSummary != "Unknown: EvidenceStale — "+tc.explanation {
				t.Errorf("%q, %q explains %q / %q", tc.reason, request.Class, got.Explanation, got.HumanSummary)
			}
		}
	}

	reset := Request{
		Class: ActionRemediate, AcceleratorAction: types.AcceleratorActionResetDevice,
		Scope: types.AcceleratorScopePhysicalDevice, TargetDeviceID: "GPU-a",
	}
	simulate, autonomous := reset, reset
	simulate.Class, autonomous.Class = ActionSimulate, ActionAutonomous
	for _, request := range []Request{collectDiagnostics, reset, simulate, autonomous} {
		before := gpuNode(request, "")
		before.AcceleratorPresence = ""
		if got, want := Evaluate(gpuNode(request, "HostToolingNotConfigured")), Evaluate(before); !reflect.DeepEqual(got, want) {
			t.Errorf("%q reads the presence:\n got %#v\nwant %#v", request.Class, got, want)
		}
	}

	s := gpuNode(Request{Class: ActionObserve}, "HostToolingNotConfigured")
	s.Node.AgentLastSeen = now.Add(-time.Hour)
	if got := Evaluate(s); got.State != StateUnknown || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonNoHealthyAgent}) ||
		!reflect.DeepEqual(got.RequiredActions, []string{"refresh_evidence"}) || strings.Contains(got.Explanation, "NVIDIA") {
		t.Errorf("silent agent: %s %v %v %q", got.State, got.ReasonCodes, got.RequiredActions, got.Explanation)
	}
}
