// SPDX-License-Identifier: Apache-2.0

package decision

import (
	"reflect"
	"testing"
	"time"
)

// healthCheckAgentNeverText is the explanation of a Quick or Extended health
// check on a node from which no agent has reported, as product wrote it.
func healthCheckAgentNeverText(node string) string {
	return "No agent has reported from node " + node + ", so a Quick or Extended health check cannot run there. " +
		"A Passive check still completes: it records what KubeNeuron already knows about the node. " +
		"To see when the node's agent last reported: kubeneuronctl nodes, column AGENT LAST SEEN"
}

// healthCheckAgentSilentText is the same explanation for a node whose agent
// reported before and has not since at.
func healthCheckAgentSilentText(node, at string) string {
	return "The agent on node " + node + " has not reported since " + at + ", so a Quick or Extended health check cannot run there. " +
		"A Passive check still completes: it records what KubeNeuron already knows about the node. " +
		"To see whether the agent reports again: kubeneuronctl nodes, column AGENT LAST SEEN"
}

// A Quick or Extended health check refused because the node's agent does not
// report says so, in one text for an agent that never reported and one for
// an agent that stopped; the reason code and state stay as they were.
func TestAHealthCheckOnANodeWithoutAReportingAgentIsExplained(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	seen := time.Date(2026, 12, 16, 13, 0, 0, 0, time.FixedZone("UTC+2", 2*60*60))
	for _, tc := range []struct {
		name string
		seen time.Time
		want string
	}{
		{"never reported", time.Time{}, healthCheckAgentNeverText("gpu-a")},
		{"stopped reporting", seen, healthCheckAgentSilentText("gpu-a", "2026-12-16T11:00:00Z")},
	} {
		for _, request := range []Request{
			{Class: ActionDiagnostic},
			{Class: ActionDiagnostic, TargetDeviceID: "GPU-a"},
		} {
			s := testSnapshot(now)
			s.Request, s.Node.AgentLastSeen = request, tc.seen
			got := Evaluate(s)
			if got.State != StateUnknown || len(got.ReasonCodes) != 1 || got.ReasonCodes[0] != ReasonNoHealthyAgent ||
				!reflect.DeepEqual(got.RequiredActions, []string{"refresh_evidence"}) {
				t.Errorf("%s, device %q: %s %v %v, want Unknown [NoHealthyAgent] [refresh_evidence]", tc.name, request.TargetDeviceID, got.State, got.ReasonCodes, got.RequiredActions)
			}
			if got.Explanation != tc.want || got.HumanSummary != "Unknown: NoHealthyAgent — "+tc.want {
				t.Errorf("%s, device %q: summary = %q\nwant %q", tc.name, request.TargetDeviceID, got.HumanSummary, "Unknown: NoHealthyAgent — "+tc.want)
			}
		}
	}
}

// refusedSMIMissingText is the start refusal of an agent that could not find
// nvidia-smi, as the decision explains it.
const refusedSMIMissingText = "the agent on this node does not start: it could not find nvidia-smi in the host tooling set in spec.agent.hostTooling. " +
	"KubeNeuron runs no step on this node that needs the agent. Check that nvidia-smi is at that place on this node. " +
	"If this node's image differs from the others, keep the agent off this node with spec.agent.nodeSelector; otherwise correct spec.agent.hostTooling"

// Where the agent Pod is known to refuse to start, the explanation of a Quick
// or Extended check joins the start refusal and the health-check text for
// the case the node is in: never reported, or not since its last report. A
// last report ahead of the clock adds no text, and leaves no empty part.
func TestAHealthCheckWhereTheAgentDoesNotStartJoinsBothTexts(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		seen time.Time
		want string
	}{
		{"never reported", time.Time{}, "Unknown: NoHealthyAgent — " +
			"the agent on this node does not start: it could not find nvidia-smi in the host tooling set in spec.agent.hostTooling. " +
			"KubeNeuron runs no step on this node that needs the agent. Check that nvidia-smi is at that place on this node. " +
			"If this node's image differs from the others, keep the agent off this node with spec.agent.nodeSelector; otherwise correct spec.agent.hostTooling. " +
			"No agent has reported from node gpu-a, so a Quick or Extended health check cannot run there. " +
			"A Passive check still completes: it records what KubeNeuron already knows about the node. " +
			"To see when the node's agent last reported: kubeneuronctl nodes, column AGENT LAST SEEN"},
		{"not reported lately", now.Add(-time.Hour), "Unknown: NoHealthyAgent — " +
			"the agent on this node does not start: it could not find nvidia-smi in the host tooling set in spec.agent.hostTooling. " +
			"KubeNeuron runs no step on this node that needs the agent. Check that nvidia-smi is at that place on this node. " +
			"If this node's image differs from the others, keep the agent off this node with spec.agent.nodeSelector; otherwise correct spec.agent.hostTooling. " +
			"The agent on node gpu-a has not reported since 2026-12-16T11:00:00Z, so a Quick or Extended health check cannot run there. " +
			"A Passive check still completes: it records what KubeNeuron already knows about the node. " +
			"To see whether the agent reports again: kubeneuronctl nodes, column AGENT LAST SEEN"},
		{"last report ahead of the clock", now.Add(time.Minute), "Unknown: NoHealthyAgent — " + refusedSMIMissingText},
	} {
		s := refusedSnapshot(now, "SMIMissing")
		s.Request, s.Node.AgentLastSeen = Request{Class: ActionDiagnostic}, tc.seen
		if got := Evaluate(s).HumanSummary; got != tc.want {
			t.Errorf("%s: summary = %q\nwant %q", tc.name, got, tc.want)
		}
	}
}

// A last report later than the evaluation time, as after the controller's
// clock stepped back, gets no health-check text: "has not reported since"
// would name a time still to come. The decision stays as it was.
func TestAHealthCheckWithALastReportAheadOfTheClockNamesNoTime(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	for _, request := range []Request{
		{Class: ActionDiagnostic},
		{Class: ActionDiagnostic, TargetDeviceID: "GPU-a"},
	} {
		s := testSnapshot(now)
		s.Request, s.Node.AgentLastSeen = request, now.Add(time.Minute)
		got := Evaluate(s)
		if got.State != StateUnknown || len(got.ReasonCodes) != 1 || got.ReasonCodes[0] != ReasonNoHealthyAgent ||
			!reflect.DeepEqual(got.RequiredActions, []string{"refresh_evidence"}) {
			t.Errorf("device %q: %s %v %v, want Unknown [NoHealthyAgent] [refresh_evidence]", request.TargetDeviceID, got.State, got.ReasonCodes, got.RequiredActions)
		}
		if got.Explanation != "" || got.HumanSummary != "Unknown: NoHealthyAgent" {
			t.Errorf("device %q: explanation %q, summary %q; want none and %q", request.TargetDeviceID, got.Explanation, got.HumanSummary, "Unknown: NoHealthyAgent")
		}
	}
}

// Observing a node whose last report is later than the evaluation time, as
// after the controller's clock stepped back, names no time either: "has not
// reported since" would name one still to come. The decision stays as it
// was, on a GPU node and on one with no accelerator detected: an agent
// whose last report is ahead of the clock has not registered by then, so
// the node is not taken for one with nothing to assess.
func TestObservingWithALastReportAheadOfTheClockNamesNoTime(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	gpu := testSnapshot(now)
	noGPU := testSnapshot(now)
	noGPU.Node.Name, noGPU.Node.UID = "cpu-a", "uid-cpu-a"
	noGPU.Report, noGPU.Profile, noGPU.AcceleratorPresence = nil, nil, AcceleratorPresenceNone
	for _, tc := range []struct {
		name string
		s    Snapshot
		want string
	}{
		{"GPU node", gpu, "Unknown: NoHealthyAgent"},
		{"no accelerator detected", noGPU, "Unknown: NoHealthyAgent"},
	} {
		for _, request := range []Request{{}, {Class: ActionObserve}} {
			s := tc.s
			s.Request, s.Node.AgentLastSeen = request, now.Add(time.Minute)
			got := Evaluate(s)
			if got.State != StateUnknown || len(got.ReasonCodes) != 1 || got.ReasonCodes[0] != ReasonNoHealthyAgent ||
				!reflect.DeepEqual(got.RequiredActions, []string{"refresh_evidence"}) {
				t.Errorf("%s, %q: %s %v %v, want Unknown [NoHealthyAgent] [refresh_evidence]", tc.name, request.Class, got.State, got.ReasonCodes, got.RequiredActions)
			}
			if got.HumanSummary != tc.want {
				t.Errorf("%s, %q: summary = %q\nwant %q", tc.name, request.Class, got.HumanSummary, tc.want)
			}
		}
	}
}
