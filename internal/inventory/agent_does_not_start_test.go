// SPDX-License-Identifier: Apache-2.0
package inventory

import (
	"testing"
	"time"
)

// Agents that do not start on some nodes are published with the keys and
// values that operators read since rc.2, and said with those nodes; without
// a count, as an earlier controller publishes them, they read as before.
func TestAgentsThatDoNotStartOnSomeNodes(t *testing.T) {
	now := time.Now().UTC()
	for _, tc := range []struct {
		diagnostic string
		nodes      int
		want       string
	}{
		{"SMIMissing", 2, "The managed agent does not start on 2 nodes: it could not find nvidia-smi in the host tooling set in spec.agent.hostTooling. " +
			"Check that nvidia-smi is at that place on those nodes. If a node's image differs from the others, keep the agent off it with spec.agent.nodeSelector; " +
			"otherwise correct spec.agent.hostTooling. Until then faults that only the agent detects are not detected on those nodes."},
		{"SMIMissing", 1, "The managed agent does not start on 1 node: it could not find nvidia-smi in the host tooling set in spec.agent.hostTooling. " +
			"Check that nvidia-smi is at that place on that node. If a node's image differs from the others, keep the agent off it with spec.agent.nodeSelector; " +
			"otherwise correct spec.agent.hostTooling. Until then faults that only the agent detects are not detected on that node."},
		{"DriverUnavailable", 1, "The managed agent does not start on 1 node: it found nvidia-smi but could not read the NVIDIA GPUs with it. " +
			"The kubelet restarts the agent, and it starts once nvidia-smi can read the GPUs. If the message stays, check the NVIDIA driver on that node. " +
			"Until then faults that only the agent detects are not detected on that node."},
		{"DriverUnavailable", 3, "The managed agent does not start on 3 nodes: it found nvidia-smi but could not read the NVIDIA GPUs with it. " +
			"The kubelet restarts the agent, and it starts once nvidia-smi can read the GPUs. If the message stays, check the NVIDIA driver on those nodes. " +
			"Until then faults that only the agent detects are not detected on those nodes."},
		{"SMIMissing", 0, "The managed agent could not find nvidia-smi in the configured host tools."},
		{"DriverUnavailable", 0, "The managed agent found nvidia-smi but could not initialize the NVIDIA driver inventory."},
	} {
		want := Summary{ObservedAt: now, LastReportAt: now, ReportingNodes: 2, AdvertisedNodes: 4, GPUs: 8, Diagnostic: tc.diagnostic, DiagnosticNodes: tc.nodes}
		got, err := Parse(want.Data(), now)
		if err != nil || got != want {
			t.Fatalf("round trip: %+v, %v", got, err)
		}
		if text := DiagnosticText(got); text != tc.want {
			t.Errorf("%s on %d nodes:\n got %q\nwant %q", tc.diagnostic, tc.nodes, text, tc.want)
		}
	}
}
