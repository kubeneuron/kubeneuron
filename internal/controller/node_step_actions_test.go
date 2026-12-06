// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// Readiness names a profile's node-level entries as checked when a playbook
// starts (decision.NodeStepAction). They must be exactly the actions the step
// check needs at scope node.
func TestReadinessNodeLevelEntriesAreTheStepCheckActions(t *testing.T) {
	needed := map[types.AcceleratorAction]bool{}
	for _, a := range profileActions {
		needed[a] = true
	}
	for _, a := range wireProfileActions {
		needed[a] = true
	}
	for _, a := range []types.AcceleratorAction{
		types.AcceleratorActionEvacuateWorkloads, types.AcceleratorActionQuarantineNode,
		types.AcceleratorActionResetDevice, types.AcceleratorActionRestartRuntime,
		types.AcceleratorActionRebootNode, types.AcceleratorActionCollectDiagnostics,
		types.AcceleratorActionVerifyHealth, types.AcceleratorActionReplaceNode,
	} {
		if got := decision.NodeStepAction(a); got != needed[a] {
			t.Errorf("decision.NodeStepAction(%s) = %v, the step check needs it: %v", a, got, needed[a])
		}
	}
}
