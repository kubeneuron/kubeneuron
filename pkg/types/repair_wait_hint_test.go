// SPDX-License-Identifier: Apache-2.0
package types

import (
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// The hint names what ends the wait only for an incident with a person, and
// the settlement wherever a cloud operation keeps the node.
func TestRepairWaitHintFollowsTheNamedIncident(t *testing.T) {
	open := func(state IncidentState) *Incident {
		return &Incident{ID: "inc-2", State: state, Target: Target{Node: "worker"},
			Successor: &SuccessorRecord{Outcome: SuccessorHandedOver, Successor: cloud.Successor{Operation: "op-1", Pool: "training"}}}
	}
	const settlement = "Repair of node worker is still blocked: the cloud replace operation (operation op-1, pool training) has no confirmed outcome.\n" +
		"Check in your cloud provider which machines are in pool training, its size and its tags. Once you have verified that the operation completed or was canceled, run:\n" +
		`  kubeneuronctl resolve inc-2 --cloud-operation-settled --reason "<what you found>"`
	for _, tc := range []struct {
		name   string
		inc    *Incident
		source string
		want   string
	}{
		{"none", nil, "node-repair", ""},
		{"working", &Incident{ID: "inc-2", State: StateExecuting}, "node-repair", ""},
		{"approval", &Incident{ID: "inc-2", State: StateAwaitingApproval}, "repair-step", ""},
		{"resolved", &Incident{ID: "inc-2", State: StateResolved}, "node-repair", ""},
		{"person, node repair", &Incident{ID: "inc-2", State: StateNeedsHuman}, "node-repair",
			"Incident inc-2 waits for a person (NEEDS_HUMAN) and keeps the repair of this node. This wait ends when inc-2 is closed, for example with kubeneuronctl resolve inc-2."},
		{"person, repair step", &Incident{ID: "inc-2", State: StateNeedsHuman}, "repair-step",
			"Incident inc-2 waits for a person (NEEDS_HUMAN) and holds this repair step. See kubeneuronctl incidents show inc-2."},
		{"person, cloud operation", open(StateNeedsHuman), "node-repair",
			"Incident inc-2 waits for a person (NEEDS_HUMAN) and keeps the repair of this node.\n" + settlement + "\nThis also closes incident inc-2."},
		{"person, cloud operation, repair step", open(StateNeedsHuman), "repair-step",
			"Incident inc-2 waits for a person (NEEDS_HUMAN) and holds this repair step.\n" + settlement + "\nThis also closes incident inc-2."},
		{"working, cloud operation", open(StateExecuting), "node-repair", ""},
		{"resolved, cloud operation", open(StateResolved), "node-repair", settlement},
		{"resolved, cloud operation, repair step", open(StateResolved), "repair-step", settlement},
		{"expired, cloud operation", open(StateExpired), "node-repair", settlement},
		{"superseded, cloud operation", open(StateSuperseded), "node-repair", settlement},
	} {
		if got := tc.inc.RepairWaitHint(tc.source); got != tc.want {
			t.Errorf("%s: hint\n%q\nwant\n%q", tc.name, got, tc.want)
		}
	}
	if got, want := open(StateResolved).RepairWaitHint("node-repair"), open(StateResolved).CloudSettlementHint(); got != want {
		t.Errorf("resolved owner: %q, the resolve command prints %q", got, want)
	}
}
