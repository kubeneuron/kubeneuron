// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// An incident opened on a node whose machine another incident then replaced
// has nothing left to repair: its fault was on the removed machine. It ends
// with that incident. When the other incident resolved after verifying its
// replacement, this one is superseded and closes what it announced; when the
// other ended any other way, or its replacement failed after the machine was
// gone, this one goes to a person. Until the other incident ends, this one
// holds.
const machineReplacedAction = "machine-replaced-by-incident"

// removedThisMachine reports whether removed is the machine inc opened on:
// the same Node object and, for an incident pinned to an instance, the same
// instance. A Node created later under the same name is never that machine.
func removedThisMachine(inc *types.Incident, removed *cloud.NodeIdentity) bool {
	if removed == nil || removed.NodeUID == "" || removed.Node != inc.Target.Node {
		return false
	}
	if pin := inc.CloudIdentity; pin != nil {
		return pin.Node == removed.Node && pin.NodeUID == removed.NodeUID && pin.InstanceID == removed.InstanceID
	}
	return inc.RepairNodeUID == removed.NodeUID
}

// replacedMachine is the machine owner's replacement removed, or nil. A
// remove-first replacement that terminates the instance and leaves the new
// node to the autoscaler records no plan: once its live replacement step
// succeeded, the pinned machine is the one it removed.
func replacedMachine(owner *types.Incident, trail []*types.AuditEntry) *cloud.NodeIdentity {
	if removed := removedMachine(owner); removed != nil {
		return removed
	}
	for _, entry := range trail {
		if successfulReplacement(entry) {
			return owner.CloudIdentity
		}
	}
	return nil
}

// startedReplacement includes unmatched live starts that may have sent a request.
func startedReplacement(trail []*types.AuditEntry) bool {
	for i := range trail {
		if cloudStepMayHaveRun(trail[i:], "platform.replace_node") {
			return true
		}
	}
	return false
}

// machineReplacer is the incident whose replacement removed the machine inc
// opened on, with its trail. When no incident recorded removing it, it is the
// newest incident pinned to that machine that started a live replacement
// step, which may have removed it without recording so. It is nil when no
// incident did either.
func (c *Controller) machineReplacer(ctx context.Context, inc *types.Incident) (*types.Incident, []*types.AuditEntry, error) {
	uid := inc.RepairNodeUID
	if inc.CloudIdentity != nil {
		uid = inc.CloudIdentity.NodeUID
	}
	if uid == "" {
		// removedThisMachine requires a nonempty UID.
		return nil, nil, nil
	}
	others, err := c.store.ListIncidents(ctx, store.IncidentFilter{Node: inc.Target.Node, MachineUID: uid})
	if err != nil {
		return nil, nil, err
	}
	var started *types.Incident
	var startedTrail []*types.AuditEntry
	for _, other := range others {
		if other.ID == inc.ID || other.DryRun ||
			!removedThisMachine(inc, removedMachine(other)) && !removedThisMachine(inc, other.CloudIdentity) {
			continue
		}
		trail, err := c.store.AuditMatches(ctx, other.ID, replacementStepEvidence())
		if err != nil {
			return nil, nil, err
		}
		if removedThisMachine(inc, replacedMachine(other, trail)) {
			return other, trail, nil
		}
		if started == nil && removedThisMachine(inc, other.CloudIdentity) && startedReplacement(trail) {
			started, startedTrail = other, trail
		}
	}
	return started, startedTrail, nil
}

// verifiedResolution is the entry of owner's trail that resolved it after the
// verification of its live replacement, or nil.
func verifiedResolution(owner *types.Incident, trail []*types.AuditEntry) *types.AuditEntry {
	replaced := false
	for _, entry := range trail {
		if replacedByStep(owner, entry) {
			replaced = true
		}
		if replaced && auditRow(entry).VerificationResolution() && !entry.DryRun {
			switch entry.Params["infrastructure_evidence"] {
			case "verified_replacement_node", "verified_recycle_inventory":
				return entry
			}
		}
	}
	return nil
}

// unpinnedNodeGone reports whether no Node of inc's name exists while inc,
// opened before its cloud instance could be matched, still waits for the
// match: the Node UID recorded at open then names its machine.
func (c *Controller) unpinnedNodeGone(ctx context.Context, inc *types.Incident, matchReason string) bool {
	presence, ok := c.platform.(platform.NodePresence)
	if !ok || inc.CloudIdentity != nil || inc.RepairNodeUID == "" || matchReason != waitingForCloudIdentity {
		return false
	}
	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	exists, err := presence.NodeExists(readCtx, inc.Target.Node)
	return err == nil && !exists
}

// endWithRemovedMachine ends inc, whose Node is gone, once the incident that
// replaced its machine has ended and settled its cloud operation. It reports
// false, and inc holds, while that incident is still at work or when no
// incident replaced the machine.
//
// The Node is read again right before inc ends, because it can be registered
// again since the caller's read. When that read finds the Node or fails,
// nothing is written, and the result is true as well: this pass is done with
// inc, and a later one decides.
func (c *Controller) endWithRemovedMachine(ctx context.Context, inc *types.Incident) (bool, error) {
	presence, ok := c.platform.(platform.NodePresence)
	if !ok {
		return false, nil
	}
	withheld := false
	ended, err := c.endWithRemovedMachineIf(ctx, inc, func() bool {
		readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		exists, err := presence.NodeExists(readCtx, inc.Target.Node)
		if err != nil {
			c.nodePresenceUnknown(inc, err)
		}
		withheld = err != nil || exists
		return !withheld
	})
	return ended || withheld, err
}

// endWithRemovedMachineIf is endWithRemovedMachine with the caller's own last
// read of the Node: it asks stillGone right before it ends inc, and reports
// false when that says no.
func (c *Controller) endWithRemovedMachineIf(ctx context.Context, inc *types.Incident, stillGone func() bool) (bool, error) {
	owner, trail, err := c.machineReplacer(ctx, inc)
	if err != nil || owner == nil {
		return false, err
	}
	if !owner.State.Terminal() || cloudOperationUnsettled(owner) {
		return false, nil
	}
	ctx = c.withDecisionNodeContext(c.changeNodeContext(ctx, inc, inc.State, "removed-machine"), inc.Target.Node)
	if resolution := verifiedResolution(owner, trail); owner.State == types.StateResolved && resolution != nil &&
		removedThisMachine(inc, replacedMachine(owner, trail)) {
		if !stillGone() {
			return false, nil
		}
		return true, c.supersedeByOwner(ctx, inc, owner.ID, resolution.Params["replacement_node"])
	}
	h := handover{
		What:        fmt.Sprintf("Incident %s ended as %s with no confirmed replacement on record. The Node no longer exists.", owner.ID, owner.State),
		Check:       "Check that the pool has the node you expect, then run",
		Command:     resolveCommand(inc.ID),
		auditParams: map[string]string{"owner_id": owner.ID},
	}.withSignalNote(c.removingSignalNote(ctx, inc))
	if !stillGone() {
		return false, nil
	}
	return true, c.quarantine(ctx, inc, h)
}

// supersedeByOwner ends inc as superseded by ownerID, which replaced the
// machine inc's fault was on and verified its replacement, and closes what inc
// announced when it opened. inc claims no recovery of its own.
func (c *Controller) supersedeByOwner(ctx context.Context, inc *types.Incident, ownerID, replacement string) error {
	message := fmt.Sprintf("Incident %s replaced the machine of this node and resolved. This incident ends without a recovery of its own: its fault was on the removed machine.", ownerID)
	params := map[string]string{"owner_id": ownerID}
	if replacement != "" {
		message += " Replacement node: " + replacement
		params["replacement_node"] = replacement
	}
	nctx, notice := withNotice(ctx, inc, types.StateSuperseded, notify.NotifyEvent{Kind: notify.EventResolved, Incident: inc, Message: message})
	if err := c.transition(nctx, inc, types.StateSuperseded, "system", machineReplacedAction, message, params); err != nil {
		return err
	}
	return c.sendNotice(ctx, notice)
}

func replacementActions() []string {
	return []string{
		"remove-first-" + types.RemoveFirstDeleteConfirmed,
		"remove-first-" + types.RemoveFirstRestored,
		"successor-" + types.SuccessorReplaced,
	}
}

// A closed owner's claim depends on the successful outcome or completed
// operation and the closing transition. Admission alone does not suffice.
func replacementEvidence(state types.IncidentState) store.AuditFilter {
	return store.AuditFilter{Entered: state, Actions: replacementActions(),
		Results: []string{auditStepOutcomeResult("platform.replace_node", false, true)}}
}

func ownerEvidence(state types.IncidentState) store.AuditFilter {
	f := replacementEvidence(state)
	f.Actions = append(f.Actions, replacementInstanceAction)
	return f
}

// To decide whether a replacement may have started we also need the
// boundaries and outcomes of attempts that did not succeed.
func replacementStepEvidence() store.AuditFilter {
	f := stepEvidence()
	f.Actions = replacementActions()
	return f
}
