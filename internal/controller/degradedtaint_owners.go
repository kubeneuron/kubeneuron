// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"slices"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/store"
)

// The degraded taint comes off a node only when this store knows the incidents
// that placed it. A controller with a new store, or one restored from an older
// backup, has no open incident for any node; removing every taint on that
// basis returned nodes with a real fault to the scheduler. Such a taint is
// kept and reported once, like the cordon.

// taintVerdict is what the janitor may do with a taint no open incident holds.
type taintVerdict int

const (
	// taintRemovable: the store knows the incidents behind the taint.
	taintRemovable taintVerdict = iota
	// taintUnknown: the store has no record of one of them. Keep and report.
	taintUnknown
	// taintKept: already kept for a human. Leave it alone, silently.
	taintKept
)

func (c *Controller) taintOwnership() platform.DegradedTaintOwnership {
	ownership, ok := c.platform.(platform.DegradedTaintOwnership)
	if !ok {
		return nil
	}
	return ownership
}

// closedTaintVerdict decides whether the taint on a node may come off. It
// returns the incident the store has no record of, when the record names one.
func (c *Controller) closedTaintVerdict(ctx context.Context, node string) (taintVerdict, string, error) {
	ownership := c.taintOwnership()
	if ownership == nil {
		return taintRemovable, "", nil
	}
	owners, _, unknown, err := ownership.DegradedTaintOwners(ctx, node)
	if err != nil {
		return 0, "", err
	}
	if unknown {
		return taintKept, "", nil
	}
	if len(owners) > 0 {
		for _, id := range owners {
			if _, err := c.store.GetIncident(ctx, id); err != nil {
				if errors.Is(err, store.ErrNotFound) {
					return taintUnknown, id, nil
				}
				return 0, "", err
			}
		}
		return taintRemovable, "", nil
	}
	// A taint placed before owners were recorded. Any record of an incident
	// on the node means this store placed it and that incident has closed.
	known, err := c.storeKnowsNode(ctx, node)
	if err != nil {
		return 0, "", err
	}
	if known {
		return taintRemovable, "", nil
	}
	return taintUnknown, "", nil
}

func (c *Controller) storeKnowsNode(ctx context.Context, node string) (bool, error) {
	incidents, err := c.store.ListIncidents(ctx, store.IncidentFilter{Node: node, Limit: 1})
	if err != nil {
		return false, err
	}
	return len(incidents) > 0, nil
}

// releaseClosedTaint removes the taint from a node no open incident holds, or
// keeps it when the store does not know what placed it.
func (c *Controller) releaseClosedTaint(ctx context.Context, tainter platform.NodeTainter, node, why string) {
	verdict, incidentID, err := c.closedTaintVerdict(ctx, node)
	if err != nil {
		c.log.Warn("cannot tell whether the store knows the incidents behind a degraded taint; leaving it",
			"node", node, "err", err)
		passMissed(ctx)
		return
	}
	switch verdict {
	case taintRemovable:
		c.removeDegradedTaint(ctx, tainter, node, why)
	case taintUnknown:
		c.keepUnknownTaint(ctx, node, incidentID)
	}
}

// keepUnknownTaint marks the taint kept and notifies once. Once is enforced on
// the node, as for the cordon.
func (c *Controller) keepUnknownTaint(ctx context.Context, node, incidentID string) {
	try, done := retryIn(ctx, retryKey{node, retryTaintUnknown})
	if !try {
		return
	}
	marked, err := c.taintOwnership().MarkDegradedTaintUnknown(ctx, node)
	// A notice that was not sent is a failed try too.
	defer func() { done(err) }()
	if err != nil {
		c.degradedTaintChangeFailed("recording a degraded taint kept for an unknown incident failed, will retry", node, err)
		if errors.Is(err, platform.ErrNodeChangeRefused) {
			c.reportUnrecordedUnknownTaint(ctx, node, incidentID)
		}
		return
	}
	if !marked {
		return
	}
	c.log.Warn("keeping a degraded taint whose incident this store has no record of", "node", node, "incident", incidentID)
	if c.notifier == nil {
		return
	}
	if err = c.notifier.Notify(ctx, notify.NotifyEvent{
		Kind: notify.EventNodeKept, Node: node, IncidentID: incidentID, Message: unknownTaintMessage(node),
	}); err != nil {
		// As for the cordon: a notice not sent must not leave the record that
		// stops the next one.
		c.log.Warn("reporting a degraded taint kept for an unknown incident failed, will retry", "node", node, "err", err)
		c.forgetUnknownTaint(ctx, node)
	}
}

// unrecordedUnknownTaintAction keys the in-memory record of a notice about a
// kept taint whose mark the Kubernetes API refused.
const unrecordedUnknownTaintAction = "unknown-taint-unrecorded"

// reportUnrecordedUnknownTaint tells an operator about a degraded taint kept
// for an unknown incident whose mark on the node the Kubernetes API refused.
//
// The mark is what sends the notice only once, so without it the notice is
// remembered in memory, as for the cordon: once per controller start or change
// of leader. Once the mark is written, the notice for the kept taint follows.
func (c *Controller) reportUnrecordedUnknownTaint(ctx context.Context, node, incidentID string) {
	key := unrecordedUnknownTaintAction + "/" + node
	if c.notifier == nil || !c.markCordonReported(key, incidentID) {
		return
	}
	if err := c.notifier.Notify(ctx, notify.NotifyEvent{
		Kind: notify.EventNodeKept, Node: node, IncidentID: incidentID,
		Message: unrecordedUnknownTaintMessage(node),
	}); err != nil {
		c.log.Warn("reporting a degraded taint kept for an unknown incident failed, will retry",
			"node", node, "incident", incidentID, "err", err)
		c.forgetCordonReported(key, incidentID)
	}
}

// degradedTaintChangeFailed logs a change for the degraded taint, or for its
// records on the node, that did not go through; it is tried again later.
//
// A refusal (platform.ErrNodeChangeRefused) comes back each time until its
// cause is removed, and the API server's answer can be an admission policy's
// own message, so it is logged once per node per controller start or change of
// leader. Any other error is logged each time.
func (c *Controller) degradedTaintChangeFailed(msg, node string, err error, attrs ...any) {
	if errors.Is(err, platform.ErrNodeChangeRefused) && !c.logOnce.first("degraded-taint/"+msg+"/"+node) {
		return
	}
	c.log.Warn(msg, append(append([]any{"node", node}, attrs...), "err", err)...)
}

func (c *Controller) forgetUnknownTaint(ctx context.Context, node string) {
	if err := c.taintOwnership().ForgetDegradedTaintUnknown(ctx, node); err != nil {
		c.log.Warn("clearing the record of an unreported kept taint failed", "node", node, "err", err)
	}
}

// keepTaintWithCordon marks the node's taint kept along with a cordon kept for
// the same unknown incident, so the one cordon notice covers both. It reports
// whether it did.
func (c *Controller) keepTaintWithCordon(ctx context.Context, node, incidentID string) bool {
	ownership := c.taintOwnership()
	if ownership == nil {
		return false
	}
	owners, _, unknown, err := ownership.DegradedTaintOwners(ctx, node)
	if err != nil || unknown {
		return false
	}
	if len(owners) > 0 {
		if !slices.Contains(owners, incidentID) {
			return false
		}
	} else if known, err := c.storeKnowsNode(ctx, node); err != nil || known {
		return false
	}
	// A refused mark is logged and the cordon notice goes without the taint;
	// the janitor's pass over tainted nodes keeps trying the mark and reports
	// it on its own.
	marked, err := ownership.MarkDegradedTaintUnknown(ctx, node)
	if err != nil {
		c.degradedTaintChangeFailed("recording a degraded taint kept for an unknown incident failed, will retry", node, err)
	}
	return marked
}

// recordTaintOwner adds an incident to the owners of the taint it placed.
func (c *Controller) recordTaintOwner(ctx context.Context, node, incidentID string) {
	ownership := c.taintOwnership()
	if ownership == nil {
		return
	}
	if err := ownership.UpdateDegradedTaintOwners(ctx, node, []string{incidentID}, nil); err != nil {
		c.degradedTaintChangeFailed("recording the incident behind a degraded taint failed, will retry",
			node, err, "incident", incidentID)
	}
}

// syncTaintOwners makes the recorded owners of a tainted node under an open
// incident match the store: every open incident on the node is added, which
// also backfills a taint placed before owners were recorded, and every owner
// the store knows has halted is dropped. An owner the store has no record of
// stays, so the taint is kept for a human once the open incidents close.
//
// Dropping matters for retention: a halted owner left in the record would be
// pruned while another incident keeps the taint, and then read as unknown.
func (c *Controller) syncTaintOwners(ctx context.Context, node string) {
	ownership := c.taintOwnership()
	if ownership == nil {
		return
	}
	owners, _, _, err := ownership.DegradedTaintOwners(ctx, node)
	if err != nil {
		c.log.Warn("reading the incidents behind a degraded taint failed, will retry", "node", node, "err", err)
		passMissed(ctx)
		return
	}
	open, err := c.store.ListIncidents(ctx, store.IncidentFilter{Node: node, States: activeIncidentStates()})
	if err != nil {
		c.log.Warn("reading open incidents failed, will retry", "node", node, "err", err)
		passMissed(ctx)
		return
	}
	var add, drop []string
	for _, inc := range open {
		if holdsDegradedMark(inc) {
			add = append(add, inc.ID)
		}
	}
	for _, id := range owners {
		if slices.Contains(add, id) {
			continue
		}
		inc, err := c.store.GetIncident(ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			c.log.Warn("reading an incident behind a degraded taint failed, will retry", "node", node, "incident", id, "err", err)
			passMissed(ctx)
			return
		}
		if !isActiveIncidentState(inc.State) {
			drop = append(drop, id)
		}
	}
	// The read above comes from the node cache; the write re-reads live, so
	// it is made only when the record would change.
	if !slices.ContainsFunc(add, func(id string) bool { return !slices.Contains(owners, id) }) && len(drop) == 0 {
		return
	}
	try, done := retryIn(ctx, retryKey{node, retryTaintOwners})
	if !try {
		return
	}
	err = ownership.UpdateDegradedTaintOwners(ctx, node, add, drop)
	done(err)
	if err != nil {
		c.degradedTaintChangeFailed("recording the incidents behind a degraded taint failed, will retry", node, err)
	}
}

// clearDegradedTaintRecords removes the records from nodes whose taint a
// human removed.
func (c *Controller) clearDegradedTaintRecords(ctx context.Context) {
	ownership := c.taintOwnership()
	if ownership == nil {
		return
	}
	pending := c.failedReleases.pendingRefusals(degradedRecordsKey)
	// A node that waits still has its records, and its refusals still count.
	waiting := func(node string) { delete(pending, releaseHold{node, degradedRecordsKey}) }
	cleared, made, err := retryNodes(ctx, retryTaintRecords, waiting, ownership.ClearDegradedTaintRecords)
	if !made {
		return
	}
	for _, node := range cleared {
		c.log.Info("cleared the record of a degraded taint removed by hand", "node", node)
		c.failedReleases.reset(node, degradedRecordsKey)
		c.forgetCordonReported(degradedRecordsKeptAction+"/"+node, "")
	}
	// The platform continues past named refusals but can stop on any
	// other error. A partial pass alone cannot establish absence.
	complete := !stoppedEarly(err)
	for _, err := range joinedErrors(err) {
		var refused platform.NodeChangeRefused
		if errors.As(err, &refused) {
			delete(pending, releaseHold{refused.Node, degradedRecordsKey})
			c.clearingDegradedRecordsRefused(ctx, refused.Node, refused.Err)
			continue
		}
		c.log.Warn("clearing the records of degraded taints removed by hand failed, will retry", "err", err)
	}
	if !complete && len(pending) > 0 {
		// A write can stop the sweep before it reaches a node. Only
		// forget missing records if we have the full list for this pass.
		snapshot, ok := ownership.(interface {
			SnapshotStaleDegradedRecords(context.Context) ([]string, bool)
		})
		if !ok {
			return
		}
		stale, ok := snapshot.SnapshotStaleDegradedRecords(ctx)
		if !ok {
			return
		}
		for _, node := range stale {
			delete(pending, releaseHold{node, degradedRecordsKey})
		}
	}
	c.failedReleases.forgetMissingRefusals(degradedRecordsKey, pending)
}

// degradedRecordsKeptAction keys the in-memory record of the notice about a
// node whose degraded taint a human removed and whose records KubeNeuron
// could not remove; degradedRecordsKey counts those refusals in
// failedReleases.
const (
	degradedRecordsKeptAction = "degraded-records-kept"
	degradedRecordsKey        = "degraded-records-removed-by-hand"
)

// clearingDegradedRecordsRefused handles a pass in which the Kubernetes API
// refused the removal of the records of a degraded taint a human removed: the
// records stay, and while they do, a later degraded taint on the node can be
// kept and not removed. A later pass tries again.
//
// As for the holds on a node a human uncordoned: after
// abandonedReleaseNoticeAfter refused tries in a row an operator is told,
// once per controller start or change of leader, and again after a removal
// that went through is followed by as many refused passes.
func (c *Controller) clearingDegradedRecordsRefused(ctx context.Context, node string, err error) {
	c.degradedTaintChangeFailed("clearing the records of a degraded taint removed by hand failed, will retry", node, err)
	if c.failedReleases.add(node, degradedRecordsKey) < abandonedReleaseNoticeAfter {
		return
	}
	key := degradedRecordsKeptAction + "/" + node
	if c.notifier == nil || !c.markCordonReported(key, "") {
		return
	}
	c.log.Warn("KubeNeuron's records stay on a node whose degraded taint was removed by hand", "node", node, "err", err)
	if err := c.notifier.Notify(ctx, notify.NotifyEvent{
		Kind: notify.EventNodeKept, Node: node, Message: degradedRecordsKeptMessage(node),
	}); err != nil {
		c.log.Warn("reporting KubeNeuron's records left on a node whose degraded taint was removed by hand failed, will retry",
			"node", node, "err", err)
		c.forgetCordonReported(key, "")
	}
}

// degradedRecordsKeptMessage is the notice for a node whose degraded taint a
// human removed and whose records KubeNeuron could not remove.
func degradedRecordsKeptMessage(node string) string {
	return "The taint kubeneuron.io/degraded was removed from node " + node + " outside KubeNeuron, but " +
		"KubeNeuron could not remove from the node its records of that taint. While they are on the node, " +
		"KubeNeuron can keep a later degraded taint on it and not remove it. KubeNeuron tries again on every " +
		"pass. Find out why KubeNeuron's change to the Node does not go through (the controller log has the " +
		"last answer of the API server) and remove the cause. Do not edit the annotations by hand."
}

func unknownTaintMessage(node string) string {
	return "Node " + node + " carries the KubeNeuron taint kubeneuron.io/degraded, but this controller's store has no " +
		"record of an incident for it (for example after a reinstall or after restoring an older backup). " +
		"KubeNeuron keeps the taint and will not remove it. Check the node; when it can return to service, " +
		"run kubectl taint nodes " + node + " kubeneuron.io/degraded-"
}

// unrecordedUnknownTaintMessage is the notice for a kept taint whose mark on
// the node could not be written.
func unrecordedUnknownTaintMessage(node string) string {
	return "Node " + node + " carries the KubeNeuron taint kubeneuron.io/degraded, but this controller's store has no " +
		"record of an incident for it (for example after a reinstall or after restoring an older backup). " +
		"KubeNeuron keeps the taint and will not remove it. KubeNeuron could not write its mark for this on the " +
		"node (the controller log has the answer of the API server), so it sends this notice again after a " +
		"controller restart or a change of leader. Check the node; when it can return to service, " +
		"run kubectl taint nodes " + node + " kubeneuron.io/degraded-"
}
