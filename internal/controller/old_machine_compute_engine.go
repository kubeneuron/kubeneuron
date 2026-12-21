// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// onComputeEngine reports whether inc's node was pinned to a Compute Engine
// instance.
func onComputeEngine(inc *types.Incident) bool { return providerOf(inc) == "gce" }

// computeEngineOldMachine says what Compute Engine showed of the old machine
// of node, which its pool no longer lists and which is not deleted; false
// while it is to be read again. A read that failed, and a machine that is
// being stopped or deleted, are read again until overdue. A stopped machine
// is still there, with its disks: Compute Engine calls it terminated, so
// these texts do not use that word.
func computeEngineOldMachine(node, pool string, state addfirst.InstanceState, overdue bool) (string, bool) {
	lead := fmt.Sprintf("Pool %s no longer lists the old machine of node %s, ", pool, node)
	const billed = " It may still be running and billed."
	switch state {
	case addfirst.NotRead:
		return lead + "and KubeNeuron could not read from the cloud provider whether the machine is deleted." + billed, overdue
	case addfirst.Ending:
		return lead + "but the machine is not deleted yet: the cloud provider shows it as being stopped or deleted. It may still be billed.", overdue
	case addfirst.Stopped:
		return lead + "but the machine is stopped, not deleted. Its disks can still be billed.", true
	case addfirst.OtherState:
		return lead + "but the cloud provider does not show the machine as deleted." + billed, true
	}
	return lead + fmt.Sprintf("but the machine is not deleted: the cloud provider shows it as %s.", state) + billed, true
}
