// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// cordonReasonPrefix and the trailing "(incident-id)" are written by
// cordonReason below. The janitor parses the incident back out of it rather than
// carrying a second annotation, so the format is a contract between the two and
// is pinned by a test.
const cordonReasonPrefix = "kubeneuron: "

// cordonReason is the text recorded on a node when a playbook cordons it.
func cordonReason(inc *types.Incident) string {
	return fmt.Sprintf("%s%s (%s)", cordonReasonPrefix, inc.Class, inc.ID)
}

// cordonOwnerKind says what took one hold of a node's cordon.
type cordonOwnerKind int

const (
	// ownerIncident is an incident's cordon step; the entry is the incident ID.
	ownerIncident cordonOwnerKind = iota + 1
	// ownerLegacy stands for a cordon placed before owner sets existed, which
	// identified itself only by its reason.
	ownerLegacy
	// ownerSuccessorRelease is releaseSuccessor's hold on the successor it
	// removes.
	ownerSuccessorRelease
	// ownerUnowned is the bare-metal Cordon's hold, which names no incident.
	ownerUnowned
)

// cordonOwner is one entry of a node's cordon owner set, parsed.
type cordonOwner struct {
	kind cordonOwnerKind
	// incident is the incident the hold is for; "" for ownerUnowned.
	incident string
}

// cordonOwnerOf parses one entry of a node's cordon owner set. ok is false for
// an entry that names no incident it can read.
//
// An ordinary entry IS the incident ID: the executor writes inc.ID when it takes
// the node's cordon. Every other entry KubeNeuron writes has a form of its own,
// and TestEveryCordonOwnerHasAJanitorBranch keeps them all here: one read as an
// incident ID tells an operator that the store has no record of an incident
// that never existed.
func cordonOwnerOf(owner string) (cordonOwner, bool) {
	if reason, legacy := strings.CutPrefix(owner, platform.LegacyCordonOwnerPrefix); legacy {
		id, ok := incidentFromCordonReason(reason)
		return cordonOwner{kind: ownerLegacy, incident: id}, ok
	}
	if id, release := strings.CutPrefix(owner, successorReleaseOwnerPrefix); release {
		return cordonOwner{kind: ownerSuccessorRelease, incident: id}, id != ""
	}
	if owner == platform.UnownedCordonOwner {
		return cordonOwner{kind: ownerUnowned}, true
	}
	return cordonOwner{kind: ownerIncident, incident: owner}, owner != ""
}

// incidentFromCordonReason extracts the incident ID from a recorded reason.
// Incident IDs contain no ")", so the last parenthesised group is unambiguous.
func incidentFromCordonReason(reason string) (string, bool) {
	if !strings.HasPrefix(reason, cordonReasonPrefix) {
		return "", false
	}
	open := strings.LastIndex(reason, "(")
	close := strings.LastIndex(reason, ")")
	if open < 0 || close < open+2 {
		return "", false
	}
	return reason[open+1 : close], true
}

// reconcileListedCordons clears cordons left behind by playbooks that finished,
// and surfaces the ones a human still owns.
//
// A node cordoned by a remediation that then died is invisible: nothing is
// running to finish the playbook, and the cluster has quietly lost capacity.
// This is the same reasoning as the automatic accelerator-stack restore, and it
// covers every failure path at once rather than each one remembering to clean up
// after itself.
//
// The split matters. A resolved incident means the remediation worked and only
// the final uncordon was missed, so the node goes back into service. An incident
// that ended in NEEDS_HUMAN or expired is *not* uncordoned: something decided
// the node was not fit, and putting it back silently would undo that judgement.
// Those are reported instead, once.
//
// It reports false when it could not list the cordoned nodes, so store
// retention does not take that pass as having seen them.
func (c *Controller) reconcileListedCordons(ctx context.Context, pending failureCounts) bool {
	janitor, ok := c.platform.(platform.CordonJanitor)
	if !ok {
		return true
	}
	nodes, err := janitor.CordonedNodes(ctx)
	if err != nil {
		c.log.Warn("listing cordoned nodes failed, will retry", "err", err)
		c.janitorGaps.missed("cordoned nodes", stepLogError(err))
		return false
	}
	var ids []string
	for _, node := range nodes {
		for _, owner := range node.Holds() {
			delete(pending, releaseHold{node.Name, owner})
			if o, ok := cordonOwnerOf(owner); ok && (o.kind == ownerIncident || o.kind == ownerLegacy) {
				ids = append(ids, o.incident)
			}
		}
	}
	c.failedReleases.forgetMissingHolds(pending)
	slices.Sort(ids)
	active := make(map[string]bool)
	for batch := range slices.Chunk(slices.Compact(ids), 256) {
		rows, err := c.store.ListIncidents(ctx, store.IncidentFilter{IDs: batch})
		if err != nil {
			c.log.Warn("reading node hold owners failed, keeping holds", "err", err)
			c.janitorGaps.missed("incidents of node holds", stepLogError(err))
			return false
		}
		for _, inc := range rows {
			active[inc.ID] = isActiveIncidentState(inc.State)
		}
	}
	c.clearUnknownCordonsReleasedByHand(ctx)
	c.releaseHoldsUncordonedByHand(ctx)
	for _, node := range nodes {
		// Every remediation holding this node, not just the one whose reason is
		// on it. On a multi-GPU node two incidents can hold one cordon, and the
		// reason annotation belongs to whichever cordoned LAST — so judging the
		// node by the reason alone both misses the abandoned hold whose reason
		// was overwritten and judges one incident's cordon by another's verdict.
		//
		// Holds() also covers the node cordoned by a build that predates owner
		// sets, which names its single holder by reason; asking it rather than
		// unfolding that rule here keeps this loop, the held-mark verdict and the
		// release path agreeing about the same node.
		for _, owner := range node.Holds() {
			o, ok := cordonOwnerOf(owner)
			switch {
			case !ok:
				// Cordoned by something else wearing our annotation.
			case o.kind == ownerUnowned:
				// No incident stands behind it, so no verdict about one
				// applies; the bare-metal Uncordon releases it.
			case o.kind == ownerSuccessorRelease:
				c.reconcileSuccessorRelease(ctx, janitor, node, owner, o.incident)
			case !active[o.incident]:
				c.reconcileCordonOwner(ctx, janitor, node, owner, o.incident)
			}
		}
	}
	return true
}

// reconcileCordonOwner decides what to do about ONE remediation's hold on a
// cordoned node: leave it alone, release it, or record that a human owns it.
func (c *Controller) reconcileCordonOwner(ctx context.Context, janitor platform.CordonJanitor, node platform.CordonedNode, owner, incidentID string) {
	inc, err := c.store.GetIncident(ctx, incidentID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		// A store outage is not proof that the remediation has gone away.
		// Releasing this cordon would put an unverified node back into service.
		c.log.Warn("reading a cordon incident failed, keeping the node cordoned", "node", node.Name, "incident", incidentID, "err", err)
		passMissed(ctx)
		return
	}
	if errors.Is(err, store.ErrNotFound) || inc == nil {
		// The incident is gone but its cordon is not.
		//
		// Absence is not proof of abandonment. Retention prunes RESOLVED
		// and EXPIRED incidents alike, so an incident that timed out
		// awaiting approval — whose cordon this janitor deliberately
		// REFUSED to release while the row existed — was released the
		// moment that row was swept, inverting the rule stated at the top
		// of this file. A store restored from backup does the same for
		// every held cordon at once.
		//
		// The held mark lives on the node and outlives the row, so an
		// unreadable incident can no longer be mistaken for a resolved one.
		//
		// Asked about THIS hold, never about the node. A node-scoped answer says
		// "a human owns this" for every other remediation on the machine too, so
		// one halted remediation made every abandoned hold beside it permanent:
		// the owner set could never empty, and the mark blocking it is only
		// cleared when it does. The node deadlocks out of the fleet with no
		// incident row left to explain it.
		if node.HeldBy(owner) {
			c.log.Info("keeping a held cordon whose incident row is gone",
				"node", node.Name, "incident", incidentID)
			return
		}
		// Nor is it proof that the remediation finished. A store that never
		// held the row — a reinstall with a new store, a backup taken before the
		// incident opened — looks exactly like one that pruned it, and
		// releasing on that basis returned machines with real faults to the
		// scheduler. A live controller releases a resolved incident's cordon on
		// its next pass, long before retention prunes the row, so a missing row
		// with the cordon still in place is the unknown case: keep it and tell a
		// human.
		c.keepUnknownCordon(ctx, janitor, node, owner, incidentID)
		return
	}
	if isActiveIncidentState(inc.State) {
		return
	}
	if inc.State == types.StateResolved {
		c.uncordonAbandoned(ctx, node, owner, inc, "its incident resolved without reaching the uncordon step")
		return
	}
	// Halted but not resolved: a human owns this hold. Mark it, so the
	// decision survives the incident row that retention will prune.
	if !node.HeldBy(owner) {
		c.markCordonHeld(ctx, janitor, node, owner)
	}
	c.reportStuckCordon(ctx, node.Name, inc)
}

// releasedSuccessorNodeGrace is how long the Node of a successor may stay after
// the cloud accepted the removal of its machine before an operator is told.
// The cloud deletes the machine within minutes, and its node lifecycle
// controller deletes the Node once it has gone NotReady, about a minute after
// its machine.
const releasedSuccessorNodeGrace = 10 * time.Minute

// reconcileSuccessorRelease decides about the hold releaseSuccessor takes on
// the successor it removes. That hold is part of the successor operation, not
// a verdict about a node, so the operation's outcome decides it, whatever the
// incident's state:
//
//   - While the operation is open, the removal is under way: the hold is left
//     alone and nothing is said.
//   - Once the successor stays in the pool, the hold is released, as
//     releaseSuccessor's own handovers release it. The person who decides
//     about the successor was told with its handover, and a node kept for the
//     pool but left cordoned is capacity nobody can use.
//   - Once the cloud accepted the removal of its machine, the Node leaves the
//     cluster with the machine. A Node still there releasedSuccessorNodeGrace
//     later keeps the cordon and is reported once; the hold is marked held,
//     so that a pruned incident row does not make it the cordon of an
//     unknown incident.
func (c *Controller) reconcileSuccessorRelease(ctx context.Context, janitor platform.CordonJanitor, node platform.CordonedNode, owner, incidentID string) {
	inc, err := c.store.GetIncident(ctx, incidentID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		c.log.Warn("reading the incident of a replacement's removal failed, keeping the node cordoned", "node", node.Name, "incident", incidentID, "err", err)
		passMissed(ctx)
		return
	}
	if errors.Is(err, store.ErrNotFound) || inc == nil {
		// As for an incident's own hold: the store never held the incident,
		// or retention pruned it before this hold was decided.
		if !node.HeldBy(owner) {
			c.keepUnknownCordon(ctx, janitor, node, owner, incidentID)
		}
		return
	}
	s := inc.Successor
	if s.Open() {
		return
	}
	stays, known := false, false
	if s != nil {
		stays, known = successorStays(s.Outcome)
	}
	switch {
	case !known:
		// The outcome does not change on its own: say it once, not on every pass.
		if c.logOnce.first("successor-release-unknown/" + node.Name + "/" + incidentID) {
			c.log.Warn("keeping the cordon of a replacement whose operation ended in an unknown way", "node", node.Name, "incident", incidentID)
		}
	case stays:
		c.uncordonAbandoned(ctx, node, owner, inc, "the replacement it was removing stays in the pool")
	case s.EndedAt != nil && time.Since(*s.EndedAt) < releasedSuccessorNodeGrace:
		// The Node is on its way out with its machine.
	default:
		if !node.HeldBy(owner) {
			c.markCordonHeld(ctx, janitor, node, owner)
		}
		c.reportRemovedSuccessorNode(ctx, node.Name, inc)
	}
}

// successorStays reports whether the successor of an operation that ended
// with outcome stays in the pool. known is false for an outcome it was not
// told about; TestEverySuccessorOutcomeIsKnownToTheJanitor keeps it told.
func successorStays(outcome string) (stays, known bool) {
	switch outcome {
	case types.SuccessorReplaced, types.SuccessorHandedOver, settledByOperator:
		// It took over from the old node, or it was left to a person.
		return true, true
	case types.SuccessorReleased, types.SuccessorCapacityDenied, types.SuccessorNotCreated:
		// The cloud accepted the removal of its machine, or none was created.
		return false, true
	}
	return false, false
}

// reportRemovedSuccessorNode tells an operator once that the Node of a
// successor is still there after the cloud accepted the removal of its
// machine. Once is kept in memory, as for reportStuckCordon.
func (c *Controller) reportRemovedSuccessorNode(ctx context.Context, node string, inc *types.Incident) {
	key := successorReleaseOwner(inc.ID)
	if c.notifier == nil || !c.markCordonReported(node, key) {
		return
	}
	c.log.Warn("the node of a replacement is still registered after the cloud accepted the removal of its machine", "node", node, "incident", inc.ID)
	if err := c.notifier.Notify(ctx, notify.NotifyEvent{
		Kind: notify.EventNeedsHuman, Incident: inc, Message: removedSuccessorNodeMessage(node, inc),
	}); err != nil {
		c.log.Warn("reporting the still registered node of a replacement failed", "node", node, "err", err)
		c.forgetCordonReported(node, key)
	}
}

// removedSuccessorNodeMessage is the notice of reportRemovedSuccessorNode.
func removedSuccessorNodeMessage(node string, inc *types.Incident) string {
	s := inc.Successor
	removed := ""
	if s.EndedAt != nil {
		removed = " at " + s.EndedAt.UTC().Format(time.RFC3339)
	}
	return fmt.Sprintf("Node %s is still registered, although the cloud accepted the removal of its machine from pool %s%s. "+
		"The node was a replacement for node %s, and incident %s did not need it in the end; KubeNeuron keeps it cordoned. "+
		"Check that the machine is gone from pool %s: if it still runs, your cloud bills it, so remove it from the pool. "+
		"Then run kubectl delete node %s",
		node, s.Pool, removed, inc.Target.Node, inc.ID, s.Pool, node)
}

// keepUnknownCordon keeps a cordon whose incident this store has no record of,
// marks the hold held, and notifies once.
//
// Once is enforced on the node, not in memory: the platform reports a write
// only the first time it records this hold as unknown, so a restart does not
// repeat the notice.
func (c *Controller) keepUnknownCordon(ctx context.Context, janitor platform.CordonJanitor, node platform.CordonedNode, owner, incidentID string) {
	keeper, ok := c.platform.(platform.UnknownCordonKeeper)
	if !ok {
		// Fail closed all the same: the held mark alone stops every later pass
		// from releasing this hold.
		c.markCordonHeld(ctx, janitor, node, owner)
		return
	}
	try, done := retryIn(ctx, holdRetry(node.Name, owner, retryHoldUnknown))
	if !try {
		return
	}
	marked, err := keeper.MarkCordonUnknownIfOwner(ctx, node.Name, owner)
	// A notice that was not sent is a failed try too.
	defer func() { done(err) }()
	if err != nil {
		c.janitorRecordFailed("recording a cordon kept for an unknown incident failed, will retry",
			node.Name, owner, err, "incident", incidentID)
		if errors.Is(err, platform.ErrNodeChangeRefused) {
			c.reportUnrecordedUnknownCordon(ctx, node.Name, incidentID)
		}
		return
	}
	if !marked {
		return
	}
	withTaint := c.keepTaintWithCordon(ctx, node.Name, incidentID)
	c.log.Warn("keeping a cordon whose incident this store has no record of",
		"node", node.Name, "incident", incidentID)
	if c.notifier == nil {
		return
	}
	if err = c.notifier.Notify(ctx, notify.NotifyEvent{
		Kind: notify.EventNodeKept, Node: node.Name, IncidentID: incidentID,
		Message: unknownCordonMessage(node.Name, incidentID, withTaint),
	}); err != nil {
		// The record is what stops a second notice, so a notice that was not
		// sent must not leave it: forget it, and a later pass tries again.
		// The cordon stays either way.
		if ferr := keeper.ForgetUnknownCordon(ctx, node.Name, owner); ferr != nil {
			c.log.Warn("reporting a cordon kept for an unknown incident failed; its record could not be "+
				"cleared, so the notice is not sent again",
				"node", node.Name, "incident", incidentID, "err", err, "clear_err", ferr)
		} else {
			c.log.Warn("reporting a cordon kept for an unknown incident failed, will retry",
				"node", node.Name, "incident", incidentID, "err", err)
		}
		if withTaint {
			c.forgetUnknownTaint(ctx, node.Name)
		}
	}
}

// unknownCordonMessage is the notice for a kept cordon. withTaint covers a
// degraded taint kept for the same incident, so one notice names both.
func unknownCordonMessage(node, incidentID string, withTaint bool) string {
	release := "kubectl uncordon " + node
	if withTaint {
		release += " and kubectl taint nodes " + node + " kubeneuron.io/degraded-"
	}
	return fmt.Sprintf("Node %s carries a KubeNeuron cordon for incident %s, but this controller's store has no "+
		"record of that incident (for example after a reinstall or after restoring an older backup). "+
		"KubeNeuron keeps the cordon and will not remove it. Check the node; when it can return to service, "+
		"run %s", node, incidentID, release)
}

// unrecordedUnknownCordonAction keys the in-memory record of a notice about a
// kept cordon whose record the Kubernetes API refused.
const unrecordedUnknownCordonAction = "unknown-cordon-unrecorded"

// reportUnrecordedUnknownCordon tells an operator about a cordon kept for an
// unknown incident whose record on the node the Kubernetes API refused.
//
// The record is what sends the notice only once, so without it the notice is
// remembered in memory, as for a stuck cordon: once per controller start or
// change of leader. The degraded taint is not marked kept along with it, so
// the notice names only the cordon.
func (c *Controller) reportUnrecordedUnknownCordon(ctx context.Context, node, incidentID string) {
	key := unrecordedUnknownCordonAction + "/" + node
	if c.notifier == nil || !c.markCordonReported(key, incidentID) {
		return
	}
	if err := c.notifier.Notify(ctx, notify.NotifyEvent{
		Kind: notify.EventNodeKept, Node: node, IncidentID: incidentID,
		Message: unrecordedUnknownCordonMessage(node, incidentID),
	}); err != nil {
		c.log.Warn("reporting a cordon kept for an unknown incident failed, will retry",
			"node", node, "incident", incidentID, "err", err)
		c.forgetCordonReported(key, incidentID)
	}
}

// unrecordedUnknownCordonMessage is the notice for a kept cordon whose record
// on the node could not be written.
func unrecordedUnknownCordonMessage(node, incidentID string) string {
	return unknownCordonMessage(node, incidentID, false) + ". KubeNeuron could not write its mark for this on " +
		"the node (the controller log has the answer of the API server), so it sends this notice again after a " +
		"controller restart or a change of leader."
}

// janitorRecordFailed logs a write of the janitor's own records on a node that
// did not go through; a later pass tries again.
//
// A refusal (platform.ErrNodeChangeRefused) comes back with every try until
// its cause is removed, and the API server's answer can be an admission
// policy's own message, so it is logged once per node and hold and goes
// nowhere else. Any other error is logged each time.
func (c *Controller) janitorRecordFailed(msg, node, hold string, err error, attrs ...any) {
	if errors.Is(err, platform.ErrNodeChangeRefused) && !c.logOnce.first("janitor-record/"+msg+"/"+node+"/"+hold) {
		return
	}
	c.log.Warn(msg, append(append([]any{"node", node}, attrs...), "err", err)...)
}

// clearUnknownCordonsReleasedByHand finishes what a human's `kubectl uncordon`
// started on a node whose cordon was kept for an unknown incident.
func (c *Controller) clearUnknownCordonsReleasedByHand(ctx context.Context) {
	keeper, ok := c.platform.(platform.UnknownCordonKeeper)
	if !ok {
		return
	}
	try, done := retryIn(ctx, retryKey{place: retryUnknownCleared})
	if !try {
		return
	}
	cleared, err := keeper.ClearUnknownCordonsReleasedByHand(ctx)
	done(err)
	for _, node := range cleared {
		c.log.Info("removed the cordon bookkeeping from a node a human uncordoned", "node", node)
	}
	for _, err := range joinedErrors(err) {
		var refused platform.NodeChangeRefused
		if errors.As(err, &refused) {
			c.janitorRecordFailed("clearing the cordon bookkeeping of a node a human uncordoned failed, will retry",
				refused.Node, "unknown", refused.Err)
			continue
		}
		c.log.Warn("clearing the cordon bookkeeping of uncordoned nodes failed, will retry", "err", err)
	}
}

// joinedErrors returns the errors err joins, err alone if it joins none, and
// nothing for nil.
func joinedErrors(err error) []error {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		return joined.Unwrap()
	}
	if err == nil {
		return nil
	}
	return []error{err}
}

// releaseHoldsUncordonedByHand finishes what a human's `kubectl uncordon`
// started on a node whose holds belong to incidents that no longer run.
//
// The pass over cordoned nodes does not see such a node. A hold left there by
// an incident that halted, or resolved without its own uncordon step, stayed
// on it with KubeNeuron's Karpenter pin, and the next incident to cordon the
// node joined that hold and kept the node cordoned after its own release.
// Holds of incidents that still run stay: their own uncordon step releases
// them.
func (c *Controller) releaseHoldsUncordonedByHand(ctx context.Context) {
	releaser, ok := c.platform.(platform.HandUncordonReleaser)
	if !ok {
		return
	}
	pending := c.failedReleases.pendingRefusals(droppedHoldsKey)
	nodes, err := releaser.UncordonedByHand(ctx)
	if err != nil {
		c.log.Warn("listing uncordoned nodes that keep KubeNeuron holds failed, will retry", "err", err)
		passMissed(ctx)
		return
	}
	for _, node := range nodes {
		delete(pending, releaseHold{node.Name, droppedHoldsKey})
	}
	c.failedReleases.forgetMissingRefusals(droppedHoldsKey, pending)
	for _, node := range nodes {
		var ended []string
		for _, owner := range node.Holds() {
			if c.holdEnded(ctx, node.Name, owner) {
				ended = append(ended, owner)
			}
		}
		if len(ended) == 0 {
			continue
		}
		try, done := retryIn(ctx, retryKey{node.Name, retryHoldsDropped})
		if !try {
			continue
		}
		dropped, err := releaser.DropHoldsUncordonedByHand(ctx, node.Name, ended)
		done(err)
		if err != nil {
			c.droppingHoldsFailed(ctx, node.Name, ended, err)
			continue
		}
		c.failedReleases.reset(node.Name, droppedHoldsKey)
		c.forgetCordonReported(handUncordonKeptAction+"/"+node.Name, "")
		if !dropped {
			continue
		}
		c.log.Info("removed the cordon bookkeeping of ended incidents from a node a human uncordoned",
			"node", node.Name, "holds", ended)
		for _, owner := range ended {
			// A NEEDS_HUMAN incident can run again. If it cordons this node
			// again and halts, that cordon is new and is reported again.
			key := owner
			if o, _ := cordonOwnerOf(owner); o.kind == ownerLegacy {
				key = o.incident
			}
			c.forgetCordonReported(node.Name, key)
		}
	}
}

// handUncordonKeptAction keys the in-memory record of the notice about a node
// a human uncordoned whose ended holds the Kubernetes API keeps refusing to
// remove; droppedHoldsKey counts those refusals in failedReleases.
const (
	handUncordonKeptAction = "hand-uncordon-kept"
	droppedHoldsKey        = "holds-uncordoned-by-hand"
)

// droppingHoldsFailed handles a pass that could not remove ended holds from a
// node a human uncordoned: the node is in service, but KubeNeuron's records and
// its Karpenter pin stay, and a later pass tries again.
//
// Only refusals count here. After abandonedReleaseNoticeAfter refusals
// the operator is notified once per controller start or change of leader.
func (c *Controller) droppingHoldsFailed(ctx context.Context, node string, ended []string, err error) {
	c.janitorRecordFailed("removing ended holds from a node a human uncordoned failed, will retry",
		node, strings.Join(ended, ","), err)
	if !errors.Is(err, platform.ErrNodeChangeRefused) ||
		c.failedReleases.add(node, droppedHoldsKey) < abandonedReleaseNoticeAfter {
		return
	}
	key := handUncordonKeptAction + "/" + node
	if c.notifier == nil || !c.markCordonReported(key, "") {
		return
	}
	c.log.Warn("KubeNeuron's records stay on a node a human uncordoned", "node", node, "holds", ended, "err", err)
	if err := c.notifier.Notify(ctx, notify.NotifyEvent{
		Kind: notify.EventNodeKept, Node: node, Message: handUncordonKeptMessage(node),
	}); err != nil {
		c.log.Warn("reporting KubeNeuron's records left on a node a human uncordoned failed, will retry",
			"node", node, "err", err)
		c.forgetCordonReported(key, "")
	}
}

// handUncordonKeptMessage is the notice for a node a human uncordoned whose
// ended holds could not be removed.
func handUncordonKeptMessage(node string) string {
	return fmt.Sprintf("Node %s was uncordoned by hand, but KubeNeuron could not remove from it the annotations "+
		"of incidents that have ended. While they are on the node, the `karpenter.sh/do-not-disrupt` annotation "+
		"may stay too, and the next incident that cordons the node can leave it cordoned after its own release. "+
		"KubeNeuron tries again on every pass. Find out why KubeNeuron's change to the Node does not go through "+
		"(the controller log has the last answer of the API server) and remove the cause. Do not edit the "+
		"annotations by hand.", node)
}

// holdEnded reports whether a hold on a node a human uncordoned belongs to an
// incident that no longer runs: one that halted, or that this store has no
// record of. A hold taken to remove a replacement ends with that removal. A
// store error ends nothing.
func (c *Controller) holdEnded(ctx context.Context, node, owner string) bool {
	o, ok := cordonOwnerOf(owner)
	if !ok || o.kind == ownerUnowned {
		return false
	}
	inc, err := c.store.GetIncident(ctx, o.incident)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		c.log.Warn("reading the incident of a hold on an uncordoned node failed, keeping the hold",
			"node", node, "incident", o.incident, "err", err)
		passMissed(ctx)
		return false
	}
	if errors.Is(err, store.ErrNotFound) || inc == nil {
		return true
	}
	if o.kind == ownerSuccessorRelease {
		return !inc.Successor.Open()
	}
	return !isActiveIncidentState(inc.State)
}

// markCordonHeld records that a human owns this node's cordon, scoped to the
// hold the verdict was actually reached about.
//
// The scoping is the point, in both forms. The listing came from an informer
// cache, so a hold that has gone since then is not a missed one — it is a hold
// that has been RELEASED, and the held mark deliberately outlives the incident
// row, so a mark written from a stale verdict keeps a GPU node out of the fleet
// permanently once the row that explains it is pruned.
//
// On a shared cordon the reason cannot serve as that scope. It belongs to
// whichever incident cordoned LAST and stays on the node when any OTHER holder
// leaves, so it still matches long after the hold this verdict was reached about
// has gone — the write lands and nothing about the reason says it should not.
// The hold itself is the only thing that can be tested here.
func (c *Controller) markCordonHeld(ctx context.Context, janitor platform.CordonJanitor, node platform.CordonedNode, owner string) {
	try, done := retryIn(ctx, holdRetry(node.Name, owner, retryHoldMark))
	if !try {
		return
	}
	var err error
	if node.Tracked() {
		_, err = janitor.MarkCordonHeldIfOwner(ctx, node.Name, owner)
	} else {
		_, err = janitor.MarkCordonHeldIfReason(ctx, node.Name, node.Reason)
	}
	done(err)
	if err != nil {
		c.janitorRecordFailed("recording a held cordon failed, will retry", node.Name, owner, err)
	}
}

// nodePresenceReads keeps the last answer one sweep got about each node, so
// that the incidents of one node share one read.
//
// A kept answer only leaves an incident as it is. What is written because a
// node was not found needs an answer of its own, read right before the write
// (stillGone): the node can be registered again while the sweep works on the
// incidents before it.
type nodePresenceReads struct {
	presence platform.NodePresence
	last     map[string]nodePresenceAnswer
}

type nodePresenceAnswer struct {
	exists bool
	err    error
}

func newNodePresenceReads(presence platform.NodePresence) *nodePresenceReads {
	return &nodePresenceReads{presence: presence, last: map[string]nodePresenceAnswer{}}
}

// exists is the sweep's last answer about node, read now if there is none. A
// failed read stays a failed read.
func (r *nodePresenceReads) exists(ctx context.Context, node string) (bool, error) {
	if answer, ok := r.last[node]; ok {
		return answer.exists, answer.err
	}
	return r.read(ctx, node)
}

// read asks the platform about node now. The incidents after this one get
// the new answer.
func (r *nodePresenceReads) read(ctx context.Context, node string) (bool, error) {
	exists, err := r.presence.NodeExists(ctx, node)
	if err != nil {
		exists = false
	}
	r.last[node] = nodePresenceAnswer{exists: exists, err: err}
	return exists, err
}

// stillGone reads inc's node again, right before a write that rests on the
// node being gone. After a read that finds the node or fails, nothing is
// written and the next sweep decides. endIfNodeRemovedOutside reads for
// itself before it ends inc: there, a node found again is recorded.
//
// What the write needs from the API or the trail is read before this, the
// node observation of its audit entry too (withDecisionNodeContext): the node
// can be registered again during those reads.
func (c *Controller) stillGone(ctx context.Context, nodes *nodePresenceReads, inc *types.Incident) (bool, error) {
	exists, err := nodes.read(ctx, inc.Target.Node)
	if err != nil {
		c.nodePresenceUnknown(inc, err)
		return false, err
	}
	return !exists, nil
}

func (c *Controller) nodePresenceUnknown(inc *types.Incident, err error) {
	c.log.Warn("checking whether an incident node exists failed, keeping the incident open", "incident", inc.ID, "node", inc.Target.Node, "err", err)
}

// resolveIncidentsOnVanishedNodes closes non-cloud incidents whose node no
// longer exists. Cloud recovery must instead verify the replacement: losing
// the old node alone says nothing about restored accelerator capacity. An
// incident whose playbook has a cloud step but whose own cloud work never
// started ends once the node is confirmed gone (endIfNodeRemovedOutside).
func (c *Controller) resolveIncidentsOnVanishedNodes(ctx context.Context) {
	presence, ok := c.platform.(platform.NodePresence)
	if !ok {
		// A filtered inventory cannot establish deletion. Platforms without an
		// authoritative lookup leave incidents for a human rather than resolving
		// live hardware by mistake.
		return
	}
	incidents, err := c.store.ListIncidents(ctx, store.IncidentFilter{
		States: []types.IncidentState{
			types.StateOpen, types.StateObserving, types.StateEvaluating,
			types.StateAwaitingApproval, types.StateExecuting, types.StateVerifying,
			// NEEDS_HUMAN too: an incident parked for a human whose node has
			// since been deleted has nothing left to act on. Measured live — a
			// recycle on a managed node group left a NEEDS_HUMAN incident on a
			// node the ASG then replaced, and it sat there forever.
			types.StateNeedsHuman,
		},
	})
	if err != nil {
		passMissed(ctx)
		return
	}
	c.forgetNodeMarks(incidents)
	nodes := newNodePresenceReads(presence)
	for _, inc := range incidents {
		if inc.Target.Node == "" {
			continue
		}
		if c.isInFlight(inc.ID) {
			// A step goroutine still owns this incident. If the node is really
			// gone the step will fail against it and route the incident itself;
			// closing it from under a running step would only race that write.
			continue
		}
		exists, err := nodes.exists(ctx, inc.Target.Node)
		if err != nil {
			c.nodePresenceUnknown(inc, err)
			passMissed(ctx)
			continue
		}
		if exists {
			c.nodeFoundAgain(ctx, inc)
			// The walk does not look at an incident waiting for a person:
			// one whose Node was registered again as another object ends
			// here.
			if inc.State == types.StateNeedsHuman && c.playbookHasCloudStep(ctx, inc) {
				c.endParkedIfNodeRecreated(ctx, inc)
			}
			continue
		}
		try, done := retryIn(ctx, retryKey{inc.ID, retryGoneNode})
		if !try {
			continue
		}
		done(c.endOnGoneNode(ctx, inc, nodes))
	}
}

// endOnGoneNode decides what becomes of inc, whose node this sweep did not
// find. It returns the read or write that failed, which leaves inc open; a
// node found again, and an incident that has to wait, are no failure.
func (c *Controller) endOnGoneNode(ctx context.Context, inc *types.Incident, nodes *nodePresenceReads) error {
	if pending, err := c.cloudRecoveryNeedsConfirmation(ctx, inc); err != nil || pending {
		// Deletion is not proof of a ready replacement. Leave the incident
		// to recovery verification, including when history cannot be read,
		// unless no cloud work of its own started.
		if err != nil {
			c.log.Info("node disappeared; awaiting cloud recovery confirmation", "incident", inc.ID, "err", stepLogError(err))
			return err
		}
		return c.endIfNodeRemovedOutside(ctx, inc, nodes)
	}
	// Another incident replaced the machine this one opened on: this one
	// ends with that one, whatever its own ladder (endWithRemovedMachine),
	// and holds while that one still verifies its replacement.
	if owner, _, err := c.machineReplacer(ctx, inc); err != nil || owner != nil {
		if err == nil {
			var readErr error
			if _, err = c.endWithRemovedMachineIf(ctx, inc, func() (gone bool) {
				gone, readErr = c.stillGone(ctx, nodes, inc)
				return gone
			}); err != nil {
				c.log.Warn("ending an incident whose machine another incident replaced failed", "incident", inc.ID, "err", err)
			} else {
				err = readErr
			}
		}
		return err
	}
	// It waited on another incident's repair of this node, and retention
	// has since deleted that incident: nothing says how its repair ended.
	if ownerID, err := c.deletedRepairOwner(ctx, inc); err != nil || ownerID != "" {
		if err == nil {
			h := handover{
				What:        fmt.Sprintf("Incident %s was repairing this node and is no longer in the store, so KubeNeuron cannot tell how its repair ended; the Node no longer exists.", ownerID),
				Check:       "Check that the pool has the node you expect, then run",
				Command:     resolveCommand(inc.ID),
				auditParams: map[string]string{"owner_id": ownerID},
			}.withSignalNote(c.removingSignalNote(ctx, inc))
			endCtx := c.withDecisionNodeContext(ctx, inc.Target.Node)
			if gone, err := c.stillGone(ctx, nodes, inc); !gone {
				return err
			}
			err = c.quarantine(endCtx, inc, h)
		}
		if err != nil {
			c.log.Warn("ending an incident whose repair owner was deleted failed", "incident", inc.ID, "err", err)
		}
		return err
	}
	message := fmt.Sprintf("node %s no longer exists; the incident cannot be remediated and is closed as replaced", inc.Target.Node)
	action := "node-replaced"
	if inc.RepairNodeUID == "" {
		// No inventory row named the node when the incident opened (a
		// mistyped or made-up name, or a node nothing had reported), so
		// nothing says it existed and was replaced.
		message = fmt.Sprintf("node %s is not in the cluster, and KubeNeuron had no record of it when the incident opened; the incident cannot be remediated and is closed", inc.Target.Node)
		action = "node-unknown"
	}
	endCtx := c.withDecisionNodeContext(ctx, inc.Target.Node)
	if gone, err := c.stillGone(ctx, nodes, inc); !gone {
		return err
	}
	c.log.Info("closing an incident whose node is not in the cluster", "incident", inc.ID, "node", inc.Target.Node)
	// The walk advances the same incidents on the same tick. When it wrote
	// first, this snapshot is stale and the write is refused; the next
	// pass closes the incident from where the walk left it.
	closeFailed := func(err error) {
		if errors.Is(err, store.ErrConflict) {
			c.log.Info("closing an incident whose node is not in the cluster: the incident changed after this pass read it, and the next pass closes it",
				"incident", inc.ID, "node", inc.Target.Node)
			return
		}
		c.log.Warn("closing a replaced-node incident failed", "incident", inc.ID, "err", err)
	}
	// EXECUTING has no direct edge to RESOLVED in the state machine, and an
	// orphaned EXECUTING incident (no running step goroutine, skipped above)
	// on a deleted node would otherwise fail this transition and re-log the
	// rejection on every reconcile tick. Route it back through EVALUATING —
	// a valid edge — first, so the closure completes on a legal path.
	if inc.State == types.StateExecuting {
		if err := c.transition(endCtx, inc, types.StateEvaluating, "system", action,
			"node deleted while a step was orphaned mid-flight; abandoning it to close the incident", nil); err != nil {
			closeFailed(err)
			return err
		}
	}
	nctx, notice := withNotice(endCtx, inc, types.StateResolved, notify.NotifyEvent{
		Kind: notify.EventResolved, Incident: inc, Message: message,
	})
	if err := c.transition(nctx, inc, types.StateResolved, "system", action, message, nil); err != nil {
		closeFailed(err)
		return err
	}
	if c.flap != nil {
		c.flap.RecordResolved(inc.Target, inc.Class)
	}
	_ = c.sendNotice(ctx, notice)
	return nil
}

// endParkedIfNodeRecreated is endIfNodeRecreated for an incident waiting for a
// person. A read that finds the same Node, or does not tell which object the
// Node is, leaves it there and is made again a minute later.
func (c *Controller) endParkedIfNodeRecreated(ctx context.Context, inc *types.Incident) {
	try, done := retryIn(ctx, retryKey{inc.ID, retryNodeRecreated})
	if !try {
		return
	}
	ended, _, err := c.checkNodeRecreated(ctx, inc, nodeRecreatedMessage)
	if err != nil {
		c.log.Warn("closing an incident whose node was registered again failed", "incident", inc.ID, "err", err)
	} else if !ended {
		err = errNoEvidence
	}
	done(err)
}

// uncordonAbandoned drops one finished remediation's hold on a node, and returns
// the node to service only if that was the last hold on it.
//
// The listing this decision came from is served from an informer cache. A
// stale entry is not a missed cordon — it is a cordon that has since been
// REPLACED: a node that resolved and immediately faulted again is cordoned by a
// NEW incident while the old reason is still cached, and releasing on that
// basis hands the scheduler a machine in the middle of its own drain. The
// sibling taint janitor already refuses to act on a two-read snapshot for
// exactly this reason and says so; this one had neither the re-read nor the
// conditional write.
//
// The same staleness argument is why the owner-set release is compare-and-swap
// rather than a read-modify-write, and why an owner that is no longer on the
// node is a silent no-op: this janitor runs on every reconcile tick and must be
// able to say the same thing twice without consequence.
func (c *Controller) uncordonAbandoned(ctx context.Context, node platform.CordonedNode, owner string, inc *types.Incident, why string) {
	incidentID := inc.ID
	{
		// Counting holders is required of every platform now, so this asks for
		// nothing extra. It used to assert platform.CordonOwnership, which also
		// demands MarkCordonHeldIfOwner — so an adapter that implemented the
		// required pair but not the held mark fell through to the reason-only
		// release and lost owner counting entirely. The janitor would then
		// release one resolved hold and make a node schedulable while another
		// GPU remediation still owned it: the P0 this whole mechanism exists to
		// prevent, reachable through a capability check that no longer matched
		// what the code needs.
		if c.platform == nil {
			// Only reachable from a test fixture that builds a controller
			// without one. Stated explicitly because the type assertion this
			// replaced used to absorb it: an assertion on a nil interface
			// simply reports "not supported", so removing the assertion also
			// removed a guard nobody had written down.
			return
		}
		try, done := retryIn(ctx, holdRetry(node.Name, owner, retryHoldRelease))
		if !try {
			return
		}
		released, remaining, err := c.platform.ReleaseCordonOwners(ctx, node.Name, []string{owner})
		done(err)
		if err != nil {
			c.abandonedReleaseFailed(ctx, node.Name, owner, inc, err)
			return
		}
		c.failedReleases.released(node.Name, owner)
		if !released {
			// Either the hold was already gone (a replaced cordon, or a release
			// that has since landed) or other remediations still hold this node.
			// Both mean the node stays cordoned, which is the fail-closed answer.
			c.log.Info("did not return a node to service: it is still held",
				"node", node.Name, "incident", incidentID, "remaining_holders", remaining)
			return
		}
		c.log.Info("uncordoned a node left behind by a finished playbook",
			"node", node.Name, "incident", incidentID, "reason", why)
		return
	}
}

// abandonedReleaseNoticeAfter is the number of counted failures of the
// same hold before the janitor tells an operator.
const abandonedReleaseNoticeAfter = 3

// uncordonFailedAction is the audit action of a resolved incident whose
// cordon the janitor could not release.
const uncordonFailedAction = "uncordon-failed"

// Count every error from ReleaseCordonOwners, including a failed read
// and a write whose answer never arrived. A successful call resets the
// count even when another owner keeps the node. The first attempt can
// be made at hand-over, before the janitor's next pass.
//
// Keep the error in the log. A node_kept notice can be sent again after a
// restart or a change of leader. Using needs_human for a resolved incident
// would reopen its PagerDuty alert without anything to resolve it.
func (c *Controller) abandonedReleaseFailed(ctx context.Context, node, owner string, inc *types.Incident, err error) {
	if c.logOnce.first("abandoned-release/" + node + "/" + owner) {
		c.log.Warn("releasing an abandoned remediation's hold on a node failed, will retry",
			"node", node, "incident", inc.ID, "err", err)
	}
	// Settling an earlier attempt, an expired incident or a superseded
	// incident leaves its state unchanged. Keep counting the same hold
	// across settlement. Only a resolved incident gets the audit below.
	successor := owner == successorReleaseOwner(inc.ID)
	if s := inc.Successor; successor && s != nil && (s.Outcome == types.SuccessorHandedOver ||
		(s.Outcome == settledByOperator && inc.State != types.StateResolved)) {
		if c.failedReleases.failedHold(node, owner) >= abandonedReleaseNoticeAfter {
			c.reportSuccessorKept(ctx, inc, node, false, err)
		}
		return
	}
	if inc.State != types.StateResolved || c.failedReleases.failedHold(node, owner) < abandonedReleaseNoticeAfter {
		return
	}
	key := uncordonFailedAction + "/" + node
	if !c.markCordonReported(key, inc.ID) {
		return
	}
	refused := errors.Is(err, platform.ErrNodeChangeRefused)
	if err := c.recordUncordonFailed(ctx, node, inc, refused); err != nil {
		c.log.Warn("recording a node that could not be uncordoned failed, will retry",
			"node", node, "incident", inc.ID, "err", err)
		c.forgetCordonReported(key, inc.ID)
		return
	}
	// An operator can settle the incident while this same replacement
	// hold is still failing. Record the failure on the resolved incident,
	// but share the notice with the release attempts before settlement.
	if successor && !c.markCordonReported(successorReleaseKeptAction+"/"+node, inc.ID) {
		return
	}
	line, message := unconfirmedReleaseLog, unconfirmedReleaseMessage(node, inc.ID)
	if refused {
		line, message = "node left cordoned by a resolved incident", uncordonFailedMessage(node, inc.ID)
	}
	c.log.Warn(line, "node", node, "incident", inc.ID, "err", err)
	if c.notifier == nil {
		return
	}
	if err := c.notifier.Notify(ctx, notify.NotifyEvent{
		Kind: notify.EventNodeKept, Node: node, IncidentID: inc.ID,
		Message: message,
	}); err != nil {
		c.log.Warn("reporting a node that could not be uncordoned failed", "node", node, "incident", inc.ID, "err", err)
		if successor {
			c.forgetCordonReported(successorReleaseKeptAction+"/"+node, inc.ID)
		}
		c.forgetCordonReported(key, inc.ID)
	}
}

const unconfirmedReleaseLog = "could not confirm the release of a hold on a node"

func unconfirmedReleaseMessage(node, incidentID string) string {
	return fmt.Sprintf("KubeNeuron could not confirm the release of its hold on node %s for incident %s. "+
		"The node can still be cordoned. Check the controller log and which holds remain before you uncordon it.", node, incidentID)
}

// uncordonFailedMessage is the notice of a resolved incident's cordon that the
// janitor could not release.
func uncordonFailedMessage(node, incidentID string) string {
	return fmt.Sprintf("Incident %s is closed, but KubeNeuron could not uncordon node %s, and it stays cordoned. "+
		"KubeNeuron tries again on every pass. Find out why KubeNeuron's change to the Node does not go "+
		"through (the controller log has the last answer of the API server) and remove the cause; KubeNeuron "+
		"then releases this incident's hold and removes its annotations from the node, and the node returns "+
		"to service unless another incident still holds it. If the incident's records are deleted by "+
		"retention before that, KubeNeuron keeps the node cordoned and no longer tries to uncordon it; "+
		"then run `kubectl uncordon %s` when the node can return to service. "+
		"Do not edit the annotations by hand.", incidentID, node, node)
}

// recordUncordonFailed adds the uncordon-failed entry for node to the trail of
// inc, unless the trail has it already.
func (c *Controller) recordUncordonFailed(ctx context.Context, node string, inc *types.Incident, refused bool) error {
	trail, err := c.decisionTrail(ctx, inc.ID)
	if err != nil {
		return err
	}
	for _, entry := range trail {
		if entry.Action == uncordonFailedAction && entry.Params["node"] == node {
			return nil
		}
	}
	result := "KubeNeuron could not confirm the release of its hold on node " + node +
		" after the incident closed. The node can still be cordoned."
	if refused {
		result = "node " + node + " could not be uncordoned after the incident closed and stays cordoned; " +
			"KubeNeuron tries again on every pass"
	}
	return c.store.AppendAudit(ctx, &types.AuditEntry{
		IncidentID: inc.ID, Time: time.Now(), FromState: inc.State, ToState: inc.State,
		Actor: "system", Action: uncordonFailedAction, Params: map[string]string{"node": node},
		Result: result,
		DryRun: inc.DryRun,
	})
}

// A listing can retire only the counts for the work it enumerates.
// Keep abandoned holds separate: they count every failure, whereas the
// five other cleanup paths count only refusals.
type failedReleases struct {
	mu       sync.Mutex
	holds    failureCounts
	refusals map[string]failureCounts
}

type releaseHold struct{ node, owner string }

type holdFailures struct{ count int }

type failureCounts map[releaseHold]*holdFailures

// Replace the entry on every increment. If work starts again while a
// listing is in flight, even a new count of one survives the older list.
func (counts failureCounts) increment(key releaseHold) int {
	next := &holdFailures{count: 1}
	if prev := counts[key]; prev != nil {
		next.count += prev.count
	}
	counts[key] = next
	return next.count
}

func (counts failureCounts) forgetMissing(missing failureCounts) {
	for key, last := range missing {
		if counts[key] == last {
			delete(counts, key)
		}
	}
}

func (f *failedReleases) failedHold(node, owner string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.holds == nil {
		f.holds = make(failureCounts)
	}
	return f.holds.increment(releaseHold{node, owner})
}

func (f *failedReleases) released(node, owner string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.holds, releaseHold{node, owner})
}

func (f *failedReleases) pendingHolds() failureCounts {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.holds)
}

func (f *failedReleases) forgetMissingHolds(missing failureCounts) {
	if len(missing) == 0 {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.holds.forgetMissing(missing)
}

// An interruption has a different owner per incident. One list of open
// interruptions covers them all, including several on the same node.
func refusalGroup(owner string) string {
	if strings.HasPrefix(owner, endedInterruptionRefusals) {
		return endedInterruptionRefusals
	}
	return owner
}

func (f *failedReleases) add(node, owner string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.refusals == nil {
		f.refusals = make(map[string]failureCounts)
	}
	group := refusalGroup(owner)
	if f.refusals[group] == nil {
		f.refusals[group] = make(failureCounts)
	}
	return f.refusals[group].increment(releaseHold{node, owner})
}

func (f *failedReleases) reset(node, owner string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.refusals[refusalGroup(owner)], releaseHold{node, owner})
}

// Take the candidates before a read. Only a complete pass can establish
// absence. A skipped item still belongs to the list, even if no write ran.
func (f *failedReleases) pendingRefusals(group string) failureCounts {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.refusals[group])
}

func (f *failedReleases) forgetMissingRefusals(group string, missing failureCounts) {
	if len(missing) == 0 {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	counts := f.refusals[group]
	counts.forgetMissing(missing)
	if len(counts) == 0 {
		delete(f.refusals, group)
	}
}

// reportStuckCordon tells an operator once that a node is out of service.
//
// Repeating it on every reconcile tick would train people to ignore it, so the
// notice is remembered in memory. A controller restart repeats it, which is the
// right way round: better a duplicate than a node nobody knows about.
func (c *Controller) reportStuckCordon(ctx context.Context, node string, inc *types.Incident) {
	if c.notifier == nil || !c.markCordonReported(node, inc.ID) {
		return
	}
	message := fmt.Sprintf(
		"node %s is still cordoned: incident %s ended in %s and was not uncordoned. "+
			"Uncordon it once the node is fit, or resolve the incident.",
		node, inc.ID, inc.State)
	c.log.Warn("node left cordoned by an unresolved incident", "node", node, "incident", inc.ID, "state", inc.State)
	if err := c.notifier.Notify(ctx, notify.NotifyEvent{
		Kind: notify.EventNeedsHuman, Incident: inc, Message: message,
	}); err != nil {
		c.log.Warn("reporting a stuck cordon failed", "node", node, "err", err)
		c.forgetCordonReported(node, inc.ID)
	}
}

// cordonReportedKeys remembers which stuck cordons have already been reported.
type cordonReportedKeys struct {
	mu   sync.Mutex
	seen map[string]bool
}

func (c *Controller) markCordonReported(node, incidentID string) bool {
	c.cordonReported.mu.Lock()
	defer c.cordonReported.mu.Unlock()
	if c.cordonReported.seen == nil {
		c.cordonReported.seen = map[string]bool{}
	}
	key := node + "/" + incidentID
	if c.cordonReported.seen[key] {
		return false
	}
	c.cordonReported.seen[key] = true
	return true
}

func (c *Controller) forgetCordonReported(node, incidentID string) {
	c.cordonReported.mu.Lock()
	defer c.cordonReported.mu.Unlock()
	delete(c.cordonReported.seen, node+"/"+incidentID)
}

// cloudRecoveryNeedsConfirmation prevents janitor cleanup from standing in for
// recovery verification. A durable start is enough to require confirmation:
// a controller crash may leave the cloud request's outcome unknown. Historical
// audit records keep this protection when a playbook is changed or removed.
func (c *Controller) cloudRecoveryNeedsConfirmation(ctx context.Context, inc *types.Incident) (bool, error) {
	if c.playbookHasCloudStep(ctx, inc) {
		return true, nil
	}
	trail, err := c.decisionTrail(ctx, inc.ID)
	if err != nil {
		return true, err
	}
	for _, entry := range trail {
		if !auditRow(entry).StepRecord() {
			continue
		}
		for _, wire := range []string{"platform.recycle_node", "platform.replace_node"} {
			if entry.Result == auditStepStartResult(wire) ||
				entry.Result == auditExecutingResult(wire) ||
				entry.Result == auditStepOutcomeResult(wire, false, true) ||
				entry.Result == auditStepOutcomeResult(wire, false, false) {
				return true, nil
			}
		}
	}
	return false, nil
}

// playbookHasCloudStep reports whether inc's playbook, as configured now, has
// a cloud recycle or replace step.
func (c *Controller) playbookHasCloudStep(ctx context.Context, inc *types.Incident) bool {
	engine := c.runtimeConfig(ctx).Engine
	if inc.Playbook == "" || engine == nil {
		return false
	}
	book, ok := engine.Playbook(inc.Playbook)
	if !ok {
		return false
	}
	for _, step := range book.Steps {
		if cloudRecoveryAction(step.Action) {
			return true
		}
	}
	return false
}

func cloudRecoveryAction(wire string) bool {
	return wire == "platform.recycle_node" || wire == "platform.replace_node"
}

// deletedRepairOwner is the incident inc last waited on for the repair of its
// node when that incident is no longer in the store, or "". An incident that
// ran a step of its own after the wait repaired the node itself.
func (c *Controller) deletedRepairOwner(ctx context.Context, inc *types.Incident) (string, error) {
	entries, err := c.decisionTrail(ctx, inc.ID)
	if err != nil {
		return "", err
	}
	owner := ""
	for _, entry := range entries {
		switch {
		case auditRow(entry).Control("wait-for-node-repair") && entry.Params["owner_id"] != "":
			owner = entry.Params["owner_id"]
		case entry.ToState == types.StateExecuting:
			owner = ""
		}
	}
	if owner == "" {
		return "", nil
	}
	if _, err := c.store.GetIncident(ctx, owner); errors.Is(err, store.ErrNotFound) {
		return owner, nil
	} else if err != nil {
		return "", err
	}
	return "", nil
}
