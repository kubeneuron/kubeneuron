// SPDX-License-Identifier: Apache-2.0
package controller

import (
	"context"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/decision"
)

// The node list names why a node's agent does not start from the reading
// that readiness names it from, so both say the same, and the agent Pods are
// read once for both. A controller that does not read them names no node.
func TestNodeListNamesTheCauseThatReadinessNames(t *testing.T) {
	if got := (&Controller{}).NodesAgentStartRefusals(t.Context()); got != nil {
		t.Fatalf("without a reading: %v", got)
	}
	reads := 0
	c := refusalSnapshotController(t, &Controller{agentStartRefusals: func(context.Context) (map[string]string, error) {
		reads++
		return map[string]string{"n1": "SMIMissing", "n2": "DriverUnavailable"}, nil
	}})
	listed := c.NodesAgentStartRefusals(t.Context())
	for _, node := range []string{"n1", "n2"} {
		snapshot, err := c.BuildDecisionSnapshot(t.Context(), node, decision.Request{Class: decision.ActionObserve})
		if err != nil {
			t.Fatal(err)
		}
		if listed[node] == "" || listed[node] != snapshot.AgentStartRefusal {
			t.Errorf("%s: node list %q, readiness %q", node, listed[node], snapshot.AgentStartRefusal)
		}
	}
	if reads != 1 {
		t.Fatalf("the node list and readiness read the agent Pods %d times", reads)
	}
}
