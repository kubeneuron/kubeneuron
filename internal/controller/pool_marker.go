// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/poolmarker"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// On AKS a replacement marks its agent pool with a tag, kubeneuron-successor
// for add-first and kubeneuron-replacing for remove-first, and the provider
// starts no other replacement in the pool while the tag is there. The
// replacement removes its tag before its record ends, except when it hands
// the pool over to an operator. A tag left that way, or one no record names,
// refuses every later replacement in the pool until someone removes it. The
// controller tells such a tag from that of a replacement still running by
// the incident records: the pool then shows why it is unavailable, and the
// next replacement waits before its node is disrupted. It removes such a tag
// itself in one case only, an add-first operation whose delete was recorded
// and which the pool shows finished (removeFinishedSuccessorTag).

// Reason codes of a pool that carries a tag no running replacement owns.
const (
	successorTagLeft = "successor-tag-left"
	replacingTagLeft = "replacing-tag-left"
)

// Distinguish a tag we cleared after hand-over from one already gone
// at the provider's final check.
const (
	successorTagRemovedAction = "successor-tag-removed"
	successorTagAbsentAction  = "successor-tag-absent"
)

// markerOwnerTTL bounds how long the incident found for a left tag is reused
// before every record is read again.
const markerOwnerTTL = 10 * time.Minute

// poolMarks caches what the controller found about pool markers.
type poolMarks struct {
	mu sync.Mutex
	// checks are the left markers per incident attempt, each reused for
	// addFirstCheckTTL as the provider's other answers are.
	checks map[string]poolMarkCheck
	// owners are the incidents found for markers no open replacement
	// owns, by marker.
	owners map[string]markerOwner
	// untag serializes the reread of left markers and their removal, so a
	// tag is removed, and recorded, once.
	untag sync.Mutex
}

// poolMarkCheck is one read of a pool's markers: what was left there, or why
// that is not known.
type poolMarkCheck struct {
	at   time.Time
	left *leftMarker
	err  error
}

type markerOwner struct {
	at time.Time
	id string // "" when no record names the marker
}

// poolMarking is what the markers of one pool say.
type poolMarking struct {
	// left is a marker no open replacement owns.
	left *leftMarker
	// running is the open replacement that owns a marker.
	running *types.Incident
}

// leftMarker is a marker no open replacement owns.
type leftMarker struct {
	marker poolmarker.Marker
	// owner is the incident whose replacement wrote the marker, nil when no
	// record names it.
	owner *types.Incident
}

// leftMarkerOf is a marker no open replacement owns on the pool of inc's
// node, read at most once a minute per attempt. An error means that the
// markers could not be read, which is not the same as a pool without one: it
// is kept for the same minute. A provider that writes no markers leaves none.
func (c *Controller) leftMarkerOf(ctx context.Context, inc *types.Incident) (*leftMarker, error) {
	if inc.CloudIdentity == nil {
		return nil, nil
	}
	key := successorOperation(inc)
	c.poolMarks.mu.Lock()
	entry, cached := c.poolMarks.checks[key]
	c.poolMarks.mu.Unlock()
	if cached && time.Since(entry.at) < addFirstCheckTTL {
		return entry.left, entry.err
	}
	marking, err := answerInTime(ctx, func(ctx context.Context) (poolMarking, error) {
		return c.poolMarking(ctx, *inc.CloudIdentity)
	})
	if err != nil && c.logOnce.first("pool-markers/"+inc.ID+"/"+err.Error()) {
		c.log.Warn("could not read the replacement tags of the node's pool", "incident", inc.ID, "err", stepLogError(err))
	}
	if err == nil {
		c.notePoolMarking(inc.Target.Node, marking.left)
	}
	c.rememberLeftMarker(inc, marking.left, err)
	return marking.left, err
}

// poolTagsUnread is the hold of a replacement when leftMarkerOf fails with
// err. It asks a person for nothing: the tags are read again.
func (c *Controller) poolTagsUnread(inc *types.Incident, err error, suffix string) string {
	return poolHoldMessage("whether an earlier replacement left its tag on the node's pool could not be read: "+c.ownReason(inc.ID, err), suffix)
}

// notePoolMarking has the pools table read the pool of node again when what
// a replacement there has just read of the pool's tags is not what the
// table shows: a tag left on the pool, or removed from it, since.
func (c *Controller) notePoolMarking(node string, left *leftMarker) {
	if row, ok := c.inventory.poolRow(node); ok && markingStale(row, left) {
		c.inventory.poolChanged(row.Pool)
	}
}

// markingStale reports whether row shows the pool otherwise than left, read
// since: a tag it does not show, another one, or none where it shows one.
// A pool unavailable for another reason shows that reason, tag or not.
func markingStale(row types.PoolAvailability, left *leftMarker) bool {
	shown := row.ReplacementReasonCode == successorTagLeft || row.ReplacementReasonCode == replacingTagLeft
	switch {
	case left == nil:
		return shown
	case shown:
		return row.ReplacementReasonCode != left.code() || row.ReplacementReason != left.reason()
	default:
		return row.ReplacementStatus != "unavailable"
	}
}

// poolReplacementEnded has the pools table read the pool of a replacement
// that ended again: the replacement removed its tag, or left it to an
// operator.
func (c *Controller) poolReplacementEnded(pool string) {
	if reader, ok := c.platform.(platform.PoolMarkerReader); ok && reader.MarksPools() {
		c.inventory.poolChanged(pool)
	}
}

// rememberLeftMarker keeps what the pool's markers say for inc's attempt, or
// the error that kept them from being read.
func (c *Controller) rememberLeftMarker(inc *types.Incident, left *leftMarker, err error) {
	c.poolMarks.mu.Lock()
	defer c.poolMarks.mu.Unlock()
	if c.poolMarks.checks == nil {
		c.poolMarks.checks = map[string]poolMarkCheck{}
	}
	for k, e := range c.poolMarks.checks {
		if time.Since(e.at) >= addFirstCheckTTL {
			delete(c.poolMarks.checks, k)
		}
	}
	c.poolMarks.checks[successorOperation(inc)] = poolMarkCheck{at: time.Now(), left: left, err: err}
}

// poolMarking reads the markers of the pinned node's pool and names their
// replacements.
func (c *Controller) poolMarking(ctx context.Context, pin cloud.NodeIdentity) (poolMarking, error) {
	markers, err := c.readPoolMarkers(ctx, pin)
	if err != nil {
		return poolMarking{}, err
	}
	return c.markingOf(ctx, pin, markers)
}

func (c *Controller) readPoolMarkers(ctx context.Context, pin cloud.NodeIdentity) ([]poolmarker.Marker, error) {
	reader, ok := c.platform.(platform.PoolMarkerReader)
	if !ok {
		return nil, nil
	}
	return reader.PoolMarkers(ctx, pin)
}

// markingOf names the replacements of markers read from the pinned node's
// pool. A marker whose replacement has ended is read again before it counts
// as left: that replacement removed it before its record ended, unless it
// handed the pool over. A left marker the controller may remove is removed
// instead (removeFinishedSuccessorTag).
func (c *Controller) markingOf(ctx context.Context, pin cloud.NodeIdentity, markers []poolmarker.Marker) (poolMarking, error) {
	var marking poolMarking
	var left []*leftMarker
	for _, m := range markers {
		owner, open, err := c.markerOwner(ctx, m)
		if err != nil {
			return poolMarking{}, err
		}
		if open {
			if marking.running == nil {
				marking.running = owner
			}
			continue
		}
		left = append(left, &leftMarker{marker: m, owner: owner})
	}
	if len(left) == 0 {
		return marking, nil
	}
	c.poolMarks.untag.Lock()
	defer c.poolMarks.untag.Unlock()
	// Bounded, as the lock is held: a read that does not answer stops no
	// other pool's check for longer.
	readCtx, cancel := context.WithTimeout(ctx, successorSweepTimeout)
	again, err := c.readPoolMarkers(readCtx, pin)
	cancel()
	if err != nil {
		return poolMarking{}, err
	}
	for _, l := range left {
		if !slices.Contains(again, l.marker) || c.removeFinishedSuccessorTag(ctx, l) {
			continue
		}
		marking.left = l
		break
	}
	return marking, nil
}

// removeFinishedSuccessorTag removes the kubeneuron-successor tag a handed-over
// add-first operation left, in one case only: the operation recorded the
// delete of the old machine, and the pool shows that machine gone, the
// successor in the pool and the pool Succeeded at the node count in the tag.
// The provider closes the operation as at the end of its replacement, and
// changes neither the pool's size nor its machines. The owner's audit trail
// records whether this call removed the tag or found it absent. The incident
// and operation stay as they are. Both outcomes let the pool check proceed.
func (c *Controller) removeFinishedSuccessorTag(ctx context.Context, l *leftMarker) bool {
	owner, m := l.owner, l.marker
	if owner == nil || m.Successor == "" {
		return false
	}
	rec := owner.Successor
	if owned, _ := ownsMarker(owner, m); !owned || rec.Outcome != types.SuccessorHandedOver || rec.DeleteIntentAt == nil {
		return false
	}
	plat, ok := c.platform.(platform.SuccessorDeleteRecorder)
	if !ok {
		return false
	}
	// A write once asked for is not cut short by the caller's deadline: a
	// removal the audit trail does not record would read as an operator's.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), successorSweepTimeout)
	defer cancel()
	removed, err := plat.FinishSuccessorReplacement(ctx, rec.Successor)
	if err != nil {
		if c.logOnce.first("successor-tag/" + owner.ID + "/" + err.Error()) {
			c.log.Info("the tag of a handed-over add-first replacement stays on its pool", "incident", owner.ID, "operation", rec.Operation, "reason", stepLogError(err))
		}
		return false
	}
	action := successorTagRemovedAction
	result := fmt.Sprintf("the pool shows add-first operation %s finished (the old machine gone, the successor in the pool, and the pool back at the node count it had before it grew)", rec.Operation)
	if removed {
		result += ", so KubeNeuron removed its kubeneuron-successor tag"
	} else {
		action = successorTagAbsentAction
		result += ", and the pool no longer carries the kubeneuron-successor tag. KubeNeuron did not remove it"
	}
	if err := c.store.AppendAudit(ctx, &types.AuditEntry{
		IncidentID: owner.ID, Time: time.Now(), FromState: owner.State, ToState: owner.State,
		Actor: "system", Action: action, Result: result, DryRun: owner.DryRun,
		Params: map[string]string{"operation": rec.Operation, "pool": m.Pool},
	}); err != nil {
		c.log.Error("recording the successor tag check failed", "action", action, "incident", owner.ID, "operation", rec.Operation, "err", stepLogError(err))
	}
	return true
}

// markerOwner finds the incident whose replacement wrote m, and whether that
// replacement is still open. Open replacements are looked at first; every
// record only for a marker none of them owns.
func (c *Controller) markerOwner(ctx context.Context, m poolmarker.Marker) (*types.Incident, bool, error) {
	open, err := c.store.ListIncidents(ctx, store.IncidentFilter{OpenSuccessor: m.Successor != "", OpenRemoveFirst: m.Successor == ""})
	if err != nil {
		return nil, false, err
	}
	for _, inc := range open {
		if owned, running := ownsMarker(inc, m); owned {
			return inc, running, nil
		}
	}
	key := m.Tag + "/" + m.Pool + "/" + m.Value
	c.poolMarks.mu.Lock()
	cached, ok := c.poolMarks.owners[key]
	c.poolMarks.mu.Unlock()
	if ok && time.Since(cached.at) < markerOwnerTTL {
		if cached.id == "" {
			return nil, false, nil
		}
		inc, err := c.store.GetIncident(ctx, cached.id)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, false, err
		}
		if err == nil {
			if owned, running := ownsMarker(inc, m); owned {
				return inc, running, nil
			}
		}
	}
	// Newest first: the latest replacement to write the marker.
	all, err := c.store.ListIncidents(ctx, store.IncidentFilter{})
	if err != nil {
		return nil, false, err
	}
	var owner *types.Incident
	running := false
	for _, inc := range all {
		if owned, open := ownsMarker(inc, m); owned {
			owner, running = inc, open
			break
		}
	}
	c.poolMarks.mu.Lock()
	defer c.poolMarks.mu.Unlock()
	if c.poolMarks.owners == nil {
		c.poolMarks.owners = map[string]markerOwner{}
	}
	for k, e := range c.poolMarks.owners {
		if time.Since(e.at) >= markerOwnerTTL {
			delete(c.poolMarks.owners, k)
		}
	}
	entry := markerOwner{at: time.Now()}
	if owner != nil {
		entry.id = owner.ID
	}
	c.poolMarks.owners[key] = entry
	return owner, running, nil
}

// ownsMarker reports whether inc's replacement wrote m, and whether that
// replacement is still open. A successor marker names its add-first
// operation; a replacing marker is the value a remove-first grow recorded.
func ownsMarker(inc *types.Incident, m poolmarker.Marker) (owned, open bool) {
	if m.Successor != "" {
		s := inc.Successor
		// A tag copied to another pool cannot authorise a write to the saved pool.
		return s != nil && s.Pool != "" && strings.EqualFold(s.Pool, m.Pool) &&
			poolmarker.SuccessorToken(s.Operation) == m.Successor, s.Open()
	}
	r := inc.RemoveFirst
	return r != nil && strings.EqualFold(r.Pool, m.Pool) && strings.EqualFold(r.State[stateMarker], m.Value), r.Open()
}

// operatorSection is where the operator learns to remove a tag.
const operatorSection = `remove the tag as described under "When a pool needs an operator" in docs/cloud-azure.md`

func (l *leftMarker) code() string {
	if l.marker.Successor != "" {
		return successorTagLeft
	}
	return replacingTagLeft
}

// reason says which tag the pool carries and what left it.
func (l *leftMarker) reason() string {
	const blocks = "; no replacement starts in this pool while the tag is there"
	m := l.marker
	switch {
	case m.Successor != "" && l.owner != nil:
		return fmt.Sprintf("agent pool %s carries the %s tag of add-first operation %s (incident %s, %s), which ended without removing it",
			m.Pool, m.Tag, l.owner.Successor.Operation, l.owner.ID, l.owner.State) + blocks
	case m.Successor != "":
		return fmt.Sprintf("agent pool %s carries the %s tag %s with no matching add-first operation on record for this pool", m.Pool, m.Tag, m.Value) + blocks
	case l.owner != nil:
		return fmt.Sprintf("agent pool %s carries the %s tag %s of the remove-first replacement of incident %s (%s), which ended without removing it",
			m.Pool, m.Tag, m.Value, l.owner.ID, l.owner.State) + blocks
	default:
		return fmt.Sprintf("agent pool %s carries the %s tag %s with no matching remove-first replacement on record for this pool", m.Pool, m.Tag, m.Value) + blocks
	}
}

// poolAction is what the pools table asks of the operator.
func (l *leftMarker) poolAction() string {
	if l.owner != nil {
		return "check the pool's size and machines against that incident, then " + operatorSection
	}
	return "check the pool's size and machines, then " + operatorSection
}

// holdAction is what the notification of a replacement held by the tag asks
// of the operator; held is a replacement in the pool left for an operator
// whose outcome is not recorded, which holds the pool too, or nil.
func (l *leftMarker) holdAction(held *types.Incident) string {
	continues := "This replacement continues once the tag is gone; KubeNeuron checks again in about a minute, or later when checks for other incidents come first. "
	if held != nil {
		continues = "This replacement continues once the tag is gone and the outcome of incident " + held.ID + " is recorded with " +
			settlementCommand(held.ID) + "; KubeNeuron checks again in about a minute, or later when checks for other incidents come first. "
	}
	if l.owner != nil {
		return continues + "Check the pool's size and machines against incident " + l.owner.ID + ", then " + operatorSection
	}
	return continues + "Check the pool's size and machines, then " + operatorSection
}

// runningNote is the pools table's note on a replacement running in the
// pool, or "".
func (m poolMarking) runningNote() string {
	if m.running == nil {
		return ""
	}
	return "a replacement for incident " + m.running.ID + " is running in this pool; the next one waits for it"
}

// holdSuccessorRequest takes back a request the provider refused for a
// marker no open replacement owns. Nothing was asked of the cloud, so the
// plan is unrequested again: neither the successor's timeout nor the sweep
// counts the wait. The incident goes back to the hold before its node is
// touched.
func (c *Controller) holdSuccessorRequest(ctx context.Context, inc *types.Incident, left *leftMarker) error {
	c.notePoolMarking(inc.Target.Node, left)
	c.rememberLeftMarker(inc, left, nil)
	rec := inc.Successor.Clone()
	rec.RequestedAt = time.Time{}
	if err := c.saveSuccessor(ctx, inc, rec, "successor-not-requested", fmt.Sprintf("operation %s: %s", rec.Operation, left.reason())); err != nil {
		return fmt.Errorf("add-first replacement: %w", err)
	}
	return fmt.Errorf("%w: %s; "+stepLeftNode, errCloudRecoveryUnavailable, left.reason(), inc.Target.Node)
}

// markerChecker reads the markers of a pool through its representative node;
// nil without a cloud provider or with one that marks no pool. Besides the
// marker no replacement owns and the note of a running one, it says why it
// did not read the markers: "" when it did, else a types.PoolTags reason.
func (c *Controller) markerChecker(ctx context.Context) func(types.Node) (*leftMarker, string, string) {
	if p, ok := c.platform.(interface{ CloudRecyclingConfigured() bool }); ok && !p.CloudRecyclingConfigured() {
		return nil
	}
	reader, ok := c.platform.(interface {
		platform.CloudNodeObserver
		platform.PoolMarkerReader
	})
	if !ok || !reader.MarksPools() {
		return nil
	}
	return func(n types.Node) (*leftMarker, string, string) {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		ref, err := reader.CloudNode(ctx, n.Name)
		if err == nil && (n.UID == "" || ref.Identity.NodeUID != n.UID) {
			err = errors.New("pool node identity changed")
		}
		if err != nil {
			if c.logOnce.first("pool-markers-node/" + n.Name + "/" + err.Error()) {
				c.log.Warn("could not find the cloud machine of a node, so the replacement tags of its pool were not read", "node", n.Name, "err", stepLogError(err))
			}
			return nil, "", types.PoolTagsMachineUnknown
		}
		marking, err := c.poolMarking(ctx, ref.Identity)
		if err != nil {
			if c.logOnce.first("pool-markers/" + n.Name + "/" + err.Error()) {
				c.log.Warn("could not read the replacement tags of a pool", "node", n.Name, "err", stepLogError(err))
			}
			return nil, "", types.PoolTagsReadFailed
		}
		return marking.left, marking.runningNote(), ""
	}
}
