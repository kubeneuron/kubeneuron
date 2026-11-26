// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// An incident whose playbook has a cloud step can lose its Node to someone
// else before any cloud work of its own starts: the cluster autoscaler scales
// the cordoned node down while the step waits for approval, or a person
// deletes it. The cloud step would then wait for the node's live identity
// forever, with the incident holding its remediation slot. Such an incident
// ends superseded once two live reads at least nodeGoneConfirmation apart
// found no Node of its name. The first read is recorded in the audit trail, so
// neither a restart nor a short API outage ends an incident whose node is
// still there.
const (
	// nodeNotFoundAction records the first live read that found no Node.
	nodeNotFoundAction = "node-not-found"
	// nodeFoundAction records that the Node was found again after
	// nodeNotFoundAction: the next read that finds none starts over.
	nodeFoundAction = "node-found"
	// nodeRemovedOutsideAction ends the incident.
	nodeRemovedOutsideAction = "node-removed-outside"
)

// nodeGoneConfirmation is how long after the recorded first read a second
// read that finds no Node ends the incident.
var nodeGoneConfirmation = time.Minute

// nodeMark is the last node-not-found or node-found entry of an incident's
// trail: notFound is the time of a node-not-found still standing, zero when
// there is none, and pool is the pool that entry named.
type nodeMark struct {
	notFound time.Time
	pool     string
}

// lastNodeMark reads the nodeMark of trail.
func lastNodeMark(trail []*types.AuditEntry) nodeMark {
	for i := len(trail) - 1; i >= 0; i-- {
		switch trail[i].Action {
		case nodeNotFoundAction:
			return nodeMark{notFound: trail[i].Time, pool: trail[i].Params["pool"]}
		case nodeFoundAction:
			return nodeMark{}
		}
	}
	return nodeMark{}
}

// nodeMarkOf is inc's nodeMark, read from its trail on the first visit and
// kept since: only the janitor writes it.
func (c *Controller) nodeMarkOf(ctx context.Context, inc *types.Incident) (nodeMark, error) {
	if m, ok := c.nodeMarks.Load(inc.ID); ok {
		return m.(nodeMark), nil
	}
	trail, err := c.store.AuditTrail(ctx, inc.ID)
	if err != nil {
		return nodeMark{}, err
	}
	m := lastNodeMark(trail)
	c.nodeMarks.Store(inc.ID, m)
	return m, nil
}

// forgetNodeMarks drops the marks of incidents no longer open.
func (c *Controller) forgetNodeMarks(open []*types.Incident) {
	ids := make(map[string]bool, len(open))
	for _, inc := range open {
		ids[inc.ID] = true
	}
	c.nodeMarks.Range(func(id, _ any) bool {
		if !ids[id.(string)] {
			c.nodeMarks.Delete(id)
		}
		return true
	})
}

// nodeFoundAgain takes a live read that found inc's Node. After one that
// found none, it is recorded, so the next read that finds none starts over.
func (c *Controller) nodeFoundAgain(ctx context.Context, inc *types.Incident) {
	m, err := c.nodeMarkOf(ctx, inc)
	if err != nil || m.notFound.IsZero() {
		return
	}
	if err := c.appendAudit(ctx, inc, "system", nodeFoundAction,
		fmt.Sprintf("Node %s exists again, so this incident continues", inc.Target.Node)); err != nil {
		c.log.Warn("recording that an incident's node exists again failed", "incident", inc.ID, "err", err)
		return
	}
	c.nodeMarks.Store(inc.ID, nodeMark{})
}

// endIfNodeRemovedOutside takes a live read that found no Node of inc's
// name; inc's playbook has a cloud step. inc ends superseded on the second
// such read, at least nodeGoneConfirmation after the recorded first, when no
// cloud work of its own started and no other incident replaced its machine.
// An incident with cloud work of its own is left to its recovery
// verification, and one whose machine another incident replaced ends with
// that one.
func (c *Controller) endIfNodeRemovedOutside(ctx context.Context, inc *types.Incident) {
	trail, err := c.store.AuditTrail(ctx, inc.ID)
	if err != nil {
		c.log.Warn("reading the history of an incident whose node is gone failed", "incident", inc.ID, "err", err)
		return
	}
	if ownCloudOperation(inc, trail) {
		c.log.Info("node disappeared; awaiting cloud recovery confirmation", "incident", inc.ID)
		return
	}
	if owner, _, err := c.machineReplacer(ctx, inc); err != nil || owner != nil {
		return
	}
	mark := lastNodeMark(trail)
	if mark.notFound.IsZero() {
		pool := c.lastKnownPool(ctx, inc)
		entry := &types.AuditEntry{
			IncidentID: inc.ID, Time: time.Now(), FromState: inc.State, ToState: inc.State,
			Actor: "system", Action: nodeNotFoundAction, DryRun: inc.DryRun,
			Result: fmt.Sprintf("KubeNeuron found no Node %s. If it is still missing a minute from now, this incident ends: the node was removed outside KubeNeuron", inc.Target.Node),
		}
		if pool != "" {
			entry.Params = map[string]string{"pool": pool}
		}
		if err := c.store.AppendAudit(ctx, entry); err != nil {
			c.log.Warn("recording that an incident's node is gone failed", "incident", inc.ID, "err", err)
			return
		}
		c.nodeMarks.Store(inc.ID, nodeMark{notFound: entry.Time, pool: pool})
		return
	}
	c.nodeMarks.Store(inc.ID, mark)
	if time.Since(mark.notFound) < nodeGoneConfirmation {
		return
	}
	pool := mark.pool
	if pool == "" {
		pool = c.lastKnownPool(ctx, inc)
	}
	message := nodeRemovedOutsideMessage(inc, pool)
	var params map[string]string
	if pool != "" {
		params = map[string]string{"pool": pool}
	}
	c.log.Info("closing an incident whose node was removed outside KubeNeuron", "incident", inc.ID, "node", inc.Target.Node)
	if err := c.transition(ctx, inc, types.StateSuperseded, "system", nodeRemovedOutsideAction, message, params); err != nil {
		c.log.Warn("closing an incident whose node was removed outside KubeNeuron failed", "incident", inc.ID, "err", err)
		return
	}
	c.nodeMarks.Delete(inc.ID)
	if err := c.notify(ctx, notify.NotifyEvent{Kind: notify.EventResolved, Incident: inc, Message: message}); err != nil {
		c.log.Warn("notifying the end of an incident whose node was removed outside KubeNeuron failed", "incident", inc.ID, "err", err)
	}
}

// nodeRemovedOutsideMessage says that inc ends because someone else deleted
// its Node; pool is "" when unknown.
func nodeRemovedOutsideMessage(inc *types.Incident, pool string) string {
	message := fmt.Sprintf("Node %s no longer exists and KubeNeuron did not remove it: the cluster autoscaler or a person deleted it. This incident ends without a recovery", inc.Target.Node)
	approval := inc.State == types.StateAwaitingApproval
	if approval {
		message += ", and its approval request no longer applies"
	}
	message += "; KubeNeuron did not replace the node"
	switch {
	case pool != "":
		message += fmt.Sprintf(", so check that pool %s has the capacity you need", pool)
	case approval:
		message += ", so check that the pool has the capacity you need"
	}
	return message
}

// A Node deleted and registered again under its name is another object, with
// another UID: the kubelet registers again after kubectl delete node, or the
// cloud brings the machine back under the same name. An incident opened on
// the earlier object ends at once when no cloud work of its own started and
// no other incident's replacement removed its machine: a live read saw the
// other object.
const nodeRecreatedOutsideAction = "node-recreated-outside"

// endIfNodeRecreated ends inc superseded when a live read finds the Node of
// its name to be another object than the one inc opened on, and reports
// whether it took inc; err is then that of ending it. Without a pinned
// identity, inc names that object by the UID the inventory had when inc
// opened, which can be the UID of a Node deleted before then: only a Node
// created after inc opened is another object then. A failed read, the same
// object or none, cloud work of inc's own and another incident's replacement
// leave inc to the caller.
func (c *Controller) endIfNodeRecreated(ctx context.Context, inc *types.Incident) (bool, error) {
	live, ok := c.platform.(platform.NodeCreationObserver)
	opened := repairNodeUID(inc)
	if !ok || opened == "" {
		return false, nil
	}
	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	uid, created, found, err := live.LiveNodeCreated(readCtx, inc.Target.Node)
	cancel()
	if err != nil {
		c.log.Warn("reading which object an incident's node is failed", "incident", inc.ID, "node", inc.Target.Node, "err", err)
		return false, nil
	}
	if !found || uid == "" || uid == opened || inc.CloudIdentity == nil && !created.After(inc.OpenedAt) {
		return false, nil
	}
	trail, err := c.store.AuditTrail(ctx, inc.ID)
	if err != nil {
		c.log.Warn("reading the history of an incident whose node was registered again failed", "incident", inc.ID, "err", err)
		return false, nil
	}
	if ownCloudOperation(inc, trail) {
		return false, nil
	}
	if owner, _, err := c.machineReplacer(ctx, inc); err != nil || owner != nil {
		return false, nil
	}
	message := nodeRecreatedMessage(inc)
	c.log.Info("closing an incident whose node was registered again as another object", "incident", inc.ID, "node", inc.Target.Node)
	if err := c.transition(ctx, inc, types.StateSuperseded, "system", nodeRecreatedOutsideAction, message, nil); err != nil {
		return true, err
	}
	if err := c.notify(ctx, notify.NotifyEvent{Kind: notify.EventResolved, Incident: inc, Message: message}); err != nil {
		c.log.Warn("notifying the end of an incident whose node was registered again failed", "incident", inc.ID, "err", err)
	}
	return true, nil
}

// nodeRecreatedMessage says that inc ends because its Node is another object
// now.
func nodeRecreatedMessage(inc *types.Incident) string {
	message := fmt.Sprintf("Node %s was deleted and registered again as a new Node object; KubeNeuron did not remove it. This incident ends without a recovery", inc.Target.Node)
	if inc.State == types.StateAwaitingApproval {
		message += ", and its approval request no longer applies"
	}
	return message + ". If the fault is reported again, a new incident opens for the new Node"
}

// lastKnownPool is the pool the store's labels of inc's Node name say, while
// they are of the node inc opened on; "" when unknown.
func (c *Controller) lastKnownPool(ctx context.Context, inc *types.Incident) string {
	uid := repairNodeUID(inc)
	node, err := c.store.GetNode(ctx, inc.Target.Node)
	if err != nil || uid == "" || node.UID != uid {
		return ""
	}
	for _, l := range poolLabels {
		if pool := node.Labels[l.label]; pool != "" {
			return pool
		}
	}
	return ""
}

// ownCloudOperation reports whether inc started cloud work of its own that
// may have removed its machine or may still act on it: a remove-first
// record, an add-first successor that may exist, or a recycle or replace step
// that started. A step starts only after a live read of the node, so one held
// because the node was already gone never counts.
func ownCloudOperation(inc *types.Incident, trail []*types.AuditEntry) bool {
	if inc.RemoveFirst != nil {
		return true
	}
	if s := inc.Successor; s != nil {
		switch {
		case s.Outcome == types.SuccessorNotCreated, s.Outcome == types.SuccessorReleased, s.Outcome == types.SuccessorCapacityDenied:
			// Nothing of it is left, and the old machine was not touched.
		case s.Open() && (s.Phase == "" || s.UnrequestedPlan()):
			// Planned for the approval round, nothing asked of the cloud:
			// once the incident ends, the plan ends as not created.
		default:
			return true
		}
	}
	for _, entry := range trail {
		if entry.DryRun {
			continue
		}
		for _, wire := range []string{"platform.recycle_node", "platform.replace_node"} {
			switch entry.Result {
			case auditStepStartResult(wire), auditExecutingResult(wire),
				auditStepOutcomeResult(wire, false, true), auditStepOutcomeResult(wire, false, false):
				return true
			}
		}
	}
	return false
}
