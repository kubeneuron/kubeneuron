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

// blockedResetText is what a request refused for ResetUnavailable says
// before what keeps DCGM diagnostics from the node.
const blockedResetText = "the GPUs on this node cannot be reset: no device reset is available for them, and this request is refused for that reason. " +
	"On such a node KubeNeuron refuses every simulation and every request that names an accelerator action. " +
	"A health check is not refused for this reason. A playbook that replaces the node is not decided here"

// The reset text depends on the decision: a request that only observes the
// node is told that nothing is refused for the reset, one refused for it is
// told so. The text of an agent that does not start goes before either, the
// denial or the DCGM client sentence after.
func TestResetUnavailableExplanationFollowsTheDecision(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	simulate := func(action types.AcceleratorAction) Request {
		return Request{Class: ActionSimulate, AcceleratorAction: action, Scope: types.AcceleratorScopeNode}
	}
	const dcgm = "DCGM diagnostics are not set up on this node: the agent has no DCGM client. " +
		"To run them, install DCGM on the node and set spec.agent.hostTooling.dcgmiPath to its dcgmi client"
	permission := inventory.DiagnosticMessage("OperatorPermissionRequired")
	denied := func(s *Snapshot) { noClient(s); s.NodeLevelDenial = "OperatorPermissionRequired" }
	refused := func(s *Snapshot) { s.AgentStartRefusal = "SMIMissing" }
	for _, tc := range []struct {
		name    string
		request Request
		change  func(*Snapshot)
		state   State
		want    string
	}{
		{"readiness", Request{Class: ActionObserve}, nil, StateObservedOnly, resetText},
		{"passive health check", Request{}, nil, StateObservedOnly, resetText},
		{"readiness without a DCGM client", Request{Class: ActionObserve}, noClient, StateObservedOnly, resetText + ". " + dcgm},
		{"readiness under a node-level denial", Request{Class: ActionObserve}, denied, StateObservedOnly, resetText + ". " + permission},
		{"verify-health simulation", simulate(types.AcceleratorActionVerifyHealth), nil, StateBlocked, blockedResetText},
		{"collect-diagnostics simulation", simulate(types.AcceleratorActionCollectDiagnostics), nil, StateBlocked, blockedResetText},
		{"replace-node simulation", simulate(types.AcceleratorActionReplaceNode), nil, StateBlocked, blockedResetText},
		{"simulation without a DCGM client", simulate(types.AcceleratorActionVerifyHealth), noClient, StateBlocked, blockedResetText + ". " + dcgm},
		{"simulation under a node-level denial", simulate(types.AcceleratorActionVerifyHealth), denied, StateBlocked, blockedResetText + ". " + permission},
		{"simulation where the agent does not start", simulate(types.AcceleratorActionVerifyHealth), refused, StateBlocked, smiMissing + ". " + blockedResetText},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := resetlessSnapshot(now, tc.request)
			if tc.change != nil {
				tc.change(&s)
			}
			got := Evaluate(s)
			if got.State != tc.state || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonResetUnavailable}) {
				t.Fatalf("Evaluate = %s %v, want %s [ResetUnavailable] (%s)", got.State, got.ReasonCodes, tc.state, got.HumanSummary)
			}
			if got.Explanation != tc.want {
				t.Errorf("explanation:\n got %q\nwant %q", got.Explanation, tc.want)
			}
		})
	}

	// A health check is not refused for the reset: it runs, and says
	// nothing of it.
	got := Evaluate(resetlessSnapshot(now, Request{Class: ActionDiagnostic}))
	if got.State != StateEligible || strings.Contains(got.HumanSummary, "cannot be reset") {
		t.Errorf("health check = %s %v %q, want Eligible with no reset text", got.State, got.ReasonCodes, got.HumanSummary)
	}
}
