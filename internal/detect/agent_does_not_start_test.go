// SPDX-License-Identifier: Apache-2.0

package detect

import "testing"

// An agent-down incident whose agent does not start says why in the code's
// own words, for each start refusal the controller reads from the exit code
// of the agent Pod. Any other value says nothing, and the incident says what
// ObserveOnly says.
func TestAgentDoesNotStartNamesTheCause(t *testing.T) {
	for _, tc := range []struct {
		refusal, reason, advice string
	}{
		{"SMIMissing",
			"no data from the node because the agent on this node does not start: it could not find nvidia-smi in the host tooling set in spec.agent.hostTooling",
			"Check that nvidia-smi is at that place on this node. If this node's image differs from the others, keep the agent off this node with spec.agent.nodeSelector; otherwise correct spec.agent.hostTooling."},
		{"DriverUnavailable",
			"no data from the node because the agent on this node does not start: it found nvidia-smi but could not read the NVIDIA GPUs with it",
			"The kubelet restarts the agent, and it starts once nvidia-smi can read the GPUs. If the agent still does not start, check the NVIDIA driver on this node."},
	} {
		reason, advice, ok := AgentDoesNotStart(tc.refusal)
		if !ok || reason != tc.reason || advice != tc.advice {
			t.Errorf("%s: %q, %q, %v; want %q, %q", tc.refusal, reason, advice, ok, tc.reason, tc.advice)
		}
	}
	for _, refusal := range []string{"", "Ready", "smimissing", "SMIMissing "} {
		if reason, advice, ok := AgentDoesNotStart(refusal); ok || reason != "" || advice != "" {
			t.Errorf("%q: %q, %q, %v; want nothing", refusal, reason, advice, ok)
		}
	}
}
