// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/owntext"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/store"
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
		row := auditRow(trail[i])
		switch {
		case row.Control(nodeNotFoundAction):
			return nodeMark{notFound: trail[i].Time, pool: trail[i].Params["pool"]}
		case row.Control(nodeFoundAction):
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
	trail, err := c.store.AuditMatches(ctx, inc.ID, store.AuditFilter{Actions: []string{nodeFoundAction, nodeNotFoundAction}})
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
		c.log.Warn("recording that an incident's node exists again failed", "incident", inc.ID, "err", stepLogError(err))
		return
	}
	c.nodeMarks.Store(inc.ID, nodeMark{})
}

// endIfNodeRemovedOutside takes a read of this sweep that found no Node of
// inc's name; inc's playbook has a cloud step. It reads again right before it
// records the first such read and right before it ends inc. inc ends
// superseded on a read at least nodeGoneConfirmation after the recorded
// first, when no cloud work of its own started and no other incident
// replaced its machine.
// An incident with cloud work of its own is left to its recovery
// verification, and one whose machine another incident replaced ends with
// that one. One that waits with a kept successor (keptSuccessor) has only its
// first read recorded here: the reconcile pass ends it from what the pool
// shows (followKeptSuccessor).
// It returns the read or write that failed.
func (c *Controller) endIfNodeRemovedOutside(ctx context.Context, inc *types.Incident, nodes *nodePresenceReads) error {
	trail, err := c.store.AuditMatches(ctx, inc.ID, cloudStepEvidence())
	if err != nil {
		c.log.Warn("reading the history of an incident whose node is gone failed", "incident", inc.ID, "err", stepLogError(err))
		return err
	}
	kept := keptSuccessor(inc) && !cloudStepStarted(trail)
	if !kept && ownCloudOperation(inc, trail) {
		c.log.Info("node disappeared; awaiting cloud recovery confirmation", "incident", inc.ID)
		return nil
	}
	if owner, _, err := c.machineReplacer(ctx, inc); err != nil || owner != nil {
		return err
	}
	mark := lastNodeMark(trail)
	if mark.notFound.IsZero() {
		pool := c.lastKnownPool(ctx, inc)
		result := fmt.Sprintf("KubeNeuron found no Node %s. If it is still missing a minute from now, this incident ends: the node was removed outside KubeNeuron", inc.Target.Node)
		if kept {
			pool, result = inc.Successor.Pool, keptNodeNotFoundMessage(inc)
		}
		if gone, err := c.stillGone(ctx, nodes, inc); !gone {
			return err
		}
		entry := &types.AuditEntry{
			IncidentID: inc.ID, Time: time.Now(), FromState: inc.State, ToState: inc.State,
			Actor: "system", Action: nodeNotFoundAction, DryRun: inc.DryRun, Result: result,
		}
		if pool != "" {
			entry.Params = map[string]string{"pool": pool}
		}
		if err := c.store.AppendAudit(ctx, entry); err != nil {
			c.log.Warn("recording that an incident's node is gone failed", "incident", inc.ID, "err", stepLogError(err))
			return err
		}
		c.nodeMarks.Store(inc.ID, nodeMark{notFound: entry.Time, pool: pool})
		return nil
	}
	c.nodeMarks.Store(inc.ID, mark)
	if kept || time.Since(mark.notFound) < nodeGoneConfirmation {
		return nil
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
	endCtx := c.withDecisionNodeContext(ctx, inc.Target.Node)
	// Like any read that finds the Node, this one starts the count over.
	if exists, err := nodes.read(ctx, inc.Target.Node); err != nil {
		c.nodePresenceUnknown(inc, err)
		return err
	} else if exists {
		c.nodeFoundAgain(ctx, inc)
		return nil
	}
	c.log.Info("closing an incident whose node was removed outside KubeNeuron", "incident", inc.ID, "node", inc.Target.Node)
	nctx, notice := withNotice(endCtx, inc, types.StateSuperseded, notify.NotifyEvent{Kind: notify.EventResolved, Incident: inc, Message: message})
	if err := c.transition(nctx, inc, types.StateSuperseded, "system", nodeRemovedOutsideAction, message, params); err != nil {
		c.log.Warn("closing an incident whose node was removed outside KubeNeuron failed", "incident", inc.ID, "err", stepLogError(err))
		return err
	}
	c.nodeMarks.Delete(inc.ID)
	if err := c.sendNotice(ctx, notice); err != nil {
		c.log.Warn("notifying the end of an incident whose node was removed outside KubeNeuron failed", "incident", inc.ID, "err", stepLogError(err))
	}
	return nil
}

// nodeRemovedOutsideMessage says that inc ends because someone else deleted
// its Node; pool is "" when unknown.
func nodeRemovedOutsideMessage(inc *types.Incident, pool string) string {
	message := fmt.Sprintf("Node %s no longer exists and KubeNeuron did not remove it; the cluster autoscaler, the cloud provider or a person may have. This incident ends without a recovery", inc.Target.Node)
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
	ended, _, err := c.checkNodeRecreated(ctx, inc, nodeRecreatedMessage)
	return ended, err
}

const verifyNodeUnconfirmed = "the node identity could not be confirmed"

// errNoEvidence is the outcome of a read that answered, but not what the
// incident waits for: the next one is spaced as after a failure.
var errNoEvidence = owntext.Errorf("the read did not settle what the incident waits for")

// checkNodeRecreated also tells verification when the current Node could not
// be matched to the original. A cached heartbeat is not evidence in that case.
// Our own cloud steps have separate checks for the machine that came back.
func (c *Controller) checkNodeRecreated(ctx context.Context, inc *types.Incident, closingMessage func(*types.Incident) string) (ended bool, waitReason string, err error) {
	live, ok := c.platform.(platform.NodeCreationObserver)
	opened := repairNodeUID(inc)
	if !ok || opened == "" {
		return false, "", nil
	}
	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	uid, created, found, readErr := live.LiveNodeCreated(readCtx, inc.Target.Node)
	cancel()
	if readErr != nil {
		c.log.Warn("reading which object an incident's node is failed", "incident", inc.ID, "node", inc.Target.Node, "err", stepLogError(readErr))
	} else if found && uid == opened {
		return false, "", nil
	}
	trail, err := c.store.AuditMatches(ctx, inc.ID, cloudStepEvidence())
	if err != nil {
		c.log.Warn("reading the history of an incident whose node was registered again failed", "incident", inc.ID, "err", stepLogError(err))
		return false, "cloud recovery history is unavailable", nil
	}
	if ownCloudOperation(inc, trail) {
		return false, "", nil
	}
	if readErr != nil || !found || uid == "" || inc.CloudIdentity == nil && !created.After(inc.OpenedAt) {
		return false, verifyNodeUnconfirmed, nil
	}
	if owner, _, err := c.machineReplacer(ctx, inc); err != nil || owner != nil {
		return false, verifyNodeUnconfirmed, nil
	}
	message := closingMessage(inc)
	c.log.Info("closing an incident whose node was registered again as another object", "incident", inc.ID, "node", inc.Target.Node)
	nctx, notice := withNotice(ctx, inc, types.StateSuperseded, notify.NotifyEvent{Kind: notify.EventResolved, Incident: inc, Message: message})
	if err := c.transition(nctx, inc, types.StateSuperseded, "system", nodeRecreatedOutsideAction, message, nil); err != nil {
		return true, "", err
	}
	if err := c.sendNotice(ctx, notice); err != nil {
		c.log.Warn("notifying the end of an incident whose node was registered again failed", "incident", inc.ID, "err", stepLogError(err))
	}
	return true, "", nil
}

func verificationNodeRecreatedMessage(inc *types.Incident) string {
	return fmt.Sprintf("Node %s was registered again with a different UID before KubeNeuron could verify the recovery, so the recovery was not verified. This incident ends without a recovery. Check the node for the fault. If the fault is reported again, a new incident can open", inc.Target.Node)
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
	return cloudStepStarted(trail)
}

// cloudStepStarted reports whether trail records a recycle or replace step
// that started, outside a simulation.
func cloudStepStarted(trail []*types.AuditEntry) bool {
	for _, entry := range trail {
		if entry.DryRun || !auditRow(entry).StepRecord() {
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

// An add-first successor is accepted before the node it is to replace is
// cordoned, and that node is deleted only by the replace step. While the
// incident waits before that step, held or for approval, the cluster
// autoscaler can scale the cordoned node down, or a person can delete it.
// The successor then serves in its place and stays: nothing is released or
// deleted. Once a live read at least nodeGoneConfirmation after the recorded
// first still finds no Node, the pool says how the incident ends. Without
// the machine, the operation closes as a replacement and the incident ends
// superseded. With the machine still serving, only its Node was deleted, and
// the pool has a machine more than planned: a person decides which one
// stays. A pool that does not show the machine gone within
// removeFirstDeadline of the first read goes to a person too.

// keptSuccessor reports whether inc waits, held or for approval, with the
// accepted successor of its current attempt open, and with nothing recorded
// that could delete the node it was to replace.
func keptSuccessor(inc *types.Incident) bool {
	s := inc.Successor
	return (inc.State == types.StateEvaluating || inc.State == types.StateAwaitingApproval) && inc.RemoveFirst == nil &&
		s.Open() && s.Operation == successorOperation(inc) && s.ReadyAt != nil && s.DeleteIntentAt == nil
}

// keptSuccessorDeadline is when followKeptSuccessor hands inc's replacement to
// an operator unless its pool has settled; zero while no read found the Node
// gone, or when the history cannot be read.
func (c *Controller) keptSuccessorDeadline(ctx context.Context, inc *types.Incident) time.Time {
	trail, err := c.decisionTrail(ctx, inc.ID)
	if err != nil {
		return time.Time{}
	}
	mark := lastNodeMark(trail)
	if mark.notFound.IsZero() {
		return time.Time{}
	}
	return mark.notFound.Add(removeFirstDeadline)
}

// followKeptSuccessor ends inc, which keptSuccessor holds for, from what the
// pool shows, once its Node is confirmed gone: the janitor recorded the first
// read that found none, which it does only when no other incident's
// replacement removed the machine, a read after the others finds none either,
// and no recycle or replace step of inc's started. It runs on the reconcile
// pass, which starts inc's steps, so no step starts meanwhile. It returns
// nil when the replacement is closed or not followed yet, and an error while
// it needs another look: the read or write that failed, or errNotSettled.
func (c *Controller) followKeptSuccessor(ctx context.Context, inc *types.Incident) error {
	ctx, cancel := context.WithTimeout(ctx, successorSweepTimeout)
	defer cancel()
	presence, ok := c.platform.(platform.NodePresence)
	trail, err := c.store.AuditMatches(ctx, inc.ID, cloudStepEvidence())
	if err != nil {
		c.warnSuccessor(ctx, inc, "reading the history of a kept successor failed", err)
		return err
	}
	if !ok || cloudStepStarted(trail) {
		return nil
	}
	mark := lastNodeMark(trail)
	if mark.notFound.IsZero() || time.Since(mark.notFound) < nodeGoneConfirmation {
		return nil
	}
	// What the writes need is read first: the observation of the node for the
	// audit, then the pool. The Node is read after them: before a hand-over,
	// and before the provider closes the replacement. One found again is the
	// janitor's to record; a failed read neither ends inc nor starts the count
	// over.
	ctx = c.withDecisionNodeContext(ctx, inc.Target.Node)
	stillGone := func() bool {
		exists, err := presence.NodeExists(ctx, inc.Target.Node)
		c.warnSuccessor(ctx, inc, "checking the original node of a kept successor failed", err)
		return err == nil && !exists
	}
	handOver := func(h handover) error {
		if !stillGone() {
			return nil
		}
		return c.restsOnGoneNode(inc, inc.Target.Node, c.handOverSuccessorCleanup(ctx, inc, h))
	}
	observed, err := c.observeSuccessorDelete(ctx, inc)
	overdue := time.Since(mark.notFound) > removeFirstDeadline
	switch {
	case err == nil && observed == addfirst.Settled:
		if err = c.finishSuccessorDeleteIf(ctx, inc, stillGone); err == nil {
			c.endWithKeptSuccessor(ctx, inc)
			return nil
		}
		if errors.Is(err, errOldNodeNotGone) {
			return errNotSettled
		}
		if h, ok := oldInstanceHandover(inc, err, overdue); ok {
			err = handOver(h)
		} else if overdue {
			c.warnSuccessor(ctx, inc, "closing an add-first replacement whose original machine is gone failed", err)
			err = handOver(keptSuccessorNotClosedHandover(inc))
		}
	case err == nil && observed == addfirst.ListedDeallocate:
		err = handOver(aksRemovalHandover(inc, aksStillListed))
	case overdue && providerOf(inc) == "azure" && observed != addfirst.Untouched:
		err = handOver(aksRemovalHandover(inc, aksUnconfirmed))
	case err == nil && observed == addfirst.Untouched:
		err = handOver(machineStillInPoolHandover(inc))
	case overdue:
		c.warnSuccessor(ctx, inc, "following the successor of a node removed outside KubeNeuron failed", err)
		err = handOver(unconfirmedMachineRemovalHandover(inc))
	}
	// Going, a pool the operation does not explain or one not read: read
	// again by the next look. A failure is logged once per reason.
	if err != nil && c.logOnce.first("kept-successor/"+inc.ID+"/"+err.Error()) {
		c.warnSuccessor(ctx, inc, "following the successor of a node removed outside KubeNeuron failed", err)
	}
	if err == nil && inc.Successor.Open() {
		return errNotSettled
	}
	return err
}

// endWithKeptSuccessor ends inc, whose operation closed with its successor
// serving in place of the machine someone else removed, superseded.
func (c *Controller) endWithKeptSuccessor(ctx context.Context, inc *types.Incident) {
	message := keptSuccessorMessage(inc)
	c.log.Info("closing an incident whose node was removed outside KubeNeuron after its successor was added", "incident", inc.ID, "node", inc.Target.Node, "successor", inc.Successor.Node)
	nctx, notice := withNotice(ctx, inc, types.StateSuperseded, notify.NotifyEvent{Kind: notify.EventResolved, Incident: inc, Message: message})
	if err := c.transition(nctx, inc, types.StateSuperseded, "system", nodeRemovedOutsideAction, message, map[string]string{"pool": inc.Successor.Pool}); err != nil {
		c.warnSuccessor(ctx, inc, "closing an incident whose node was removed outside KubeNeuron failed", err)
		return
	}
	c.nodeMarks.Delete(inc.ID)
	if err := c.sendNotice(ctx, notice); err != nil {
		c.warnSuccessor(ctx, inc, "notifying the end of an incident whose node was removed outside KubeNeuron failed", err)
	}
}

// keptNodeNotFoundMessage records the first read that found no Node of an
// incident with a kept successor.
func keptNodeNotFoundMessage(inc *types.Incident) string {
	s := inc.Successor
	return fmt.Sprintf("KubeNeuron found no Node %s. If it is still missing a minute from now, KubeNeuron checks whether its machine is still in pool %s; node %s, which KubeNeuron added as its replacement, stays", inc.Target.Node, s.Pool, s.Node)
}

// keptSuccessorMessage says that inc ends because someone else deleted its
// Node after KubeNeuron had added its successor, which stays.
func keptSuccessorMessage(inc *types.Incident) string {
	s := inc.Successor
	message := fmt.Sprintf("Node %s no longer exists and KubeNeuron did not remove it; the cluster autoscaler, the cloud provider or a person may have. KubeNeuron had already added node %s to pool %s as its replacement, and that node stays. This incident ends without further steps", inc.Target.Node, s.Node, s.Pool)
	if inc.State == types.StateAwaitingApproval {
		message += ", and its approval request no longer applies"
	}
	return message + fmt.Sprintf("; check that pool %s has the number of nodes you need", s.Pool)
}

// machineStillInPoolHandover is a kept successor whose original machine the
// pool still serves: only its Node was deleted.
func machineStillInPoolHandover(inc *types.Incident) handover {
	s := inc.Successor
	return handover{
		What:    fmt.Sprintf("Node %s was deleted from the cluster, not by KubeNeuron, but its machine is still in pool %s, and KubeNeuron had already added node %s as its replacement. The pool has one machine more than planned.", inc.Target.Node, s.Pool, s.Node),
		Check:   "KubeNeuron deletes neither of them; decide which one to keep, then remove the other. Then run",
		Command: settlementCommand(inc.ID),
	}
}

// keptSuccessorNotClosedHandover is a kept successor whose original machine
// left the pool, but whose operation did not close within
// removeFirstDeadline of the first read that found no Node.
func keptSuccessorNotClosedHandover(inc *types.Incident) handover {
	s := inc.Successor
	return handover{
		What:    fmt.Sprintf("Node %s was deleted from the cluster, not by KubeNeuron, and its machine has left pool %s. %s was kept, and the pool has the planned number of nodes, but KubeNeuron could not close its replacement operation within an hour.", inc.Target.Node, s.Pool, keptMachine(s)),
		Check:   "Check that the new node is Ready, then run",
		Command: settlementCommand(inc.ID),
	}
}

// unconfirmedMachineRemovalHandover is a kept successor whose original
// machine the pool did not show gone within removeFirstDeadline of the first
// read that found no Node.
func unconfirmedMachineRemovalHandover(inc *types.Incident) handover {
	s := inc.Successor
	return handover{
		What:    fmt.Sprintf("Node %s was deleted from the cluster, not by KubeNeuron, and KubeNeuron had already added node %s to pool %s as its replacement. KubeNeuron could not confirm within an hour whether the machine of node %s left the pool, so it deletes neither machine.", inc.Target.Node, s.Node, s.Pool, inc.Target.Node),
		Check:   fmt.Sprintf("Check that pool %s has the machines you expect, then run", s.Pool),
		Command: settlementCommand(inc.ID),
	}
}

func cloudStepEvidence() store.AuditFilter {
	const wire = "platform.recycle_node"
	return store.AuditFilter{Actions: []string{nodeFoundAction, nodeNotFoundAction}, Replacement: true,
		Results: []string{auditStepStartResult(wire), auditExecutingResult(wire), auditStepOutcomeResult(wire, false, true), auditStepOutcomeResult(wire, false, false)}}
}
