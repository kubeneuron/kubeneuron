// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/checkpoint"
	"github.com/kubeneuron/kubeneuron/internal/interruption"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// Audit actions of a cloud-interruption incident.
const (
	// InterruptionAction records one notice the cloud announced: its kind,
	// deadline, source and key. The cloud's message text is never recorded.
	InterruptionAction = "interruption"
	// interruptionWarnedAction records the checkpoint warning sent: how many
	// workloads were asked and the deadline they were given.
	interruptionWarnedAction = "interruption-warned"
	// interruptionOutcomeAction records how the warned workloads answered by
	// the deadline.
	interruptionOutcomeAction = "interruption-outcome"
	// interruptionEndedAction closes an incident whose notice is gone from a
	// node that is still there.
	interruptionEndedAction = "interruption-ended"
	// interruptionNoticeEndedAction records that the cloud reported one
	// queued notice over; the incident closes once all of them are.
	interruptionNoticeEndedAction = "interruption-notice-ended"
)

const (
	// interruptionMargin is kept between the deadline a workload is given and
	// the cloud's, so a checkpoint finished at its deadline is written before
	// the instance stops.
	interruptionMargin = 30 * time.Second
	// interruptionOverdue is how long after its deadline a cloud-interruption
	// incident may wait for the cloud. A node that is still there with the
	// notice still on it is handed to a person, cordon kept: the signal may
	// be stuck.
	interruptionOverdue = time.Hour
)

// interruptionReader is the platform side: the interruptions announced on
// the cluster's nodes.
type interruptionReader interface {
	NodeInterruptions(ctx context.Context) ([]interruption.Notice, error)
}

// cloudInterruptionQueue is the platform side of a cloud provider that reads
// announced interruptions from a queue (cloud.InterruptionQueue): it delivers
// each notice once, and deletes it only when acknowledged.
type cloudInterruptionQueue interface {
	CloudInterruptionQueueConfigured() bool
	CloudInterruptions(ctx context.Context) ([]interruption.Notice, error)
	ReceiveCloudInterruptions(ctx context.Context) (bool, error)
	AckCloudInterruption(ctx context.Context, key string) error
}

// interruptionQueueRetry is how long the receive loop waits after a failed
// receive.
const interruptionQueueRetry = 10 * time.Second

// receiveCloudInterruptions long-polls the provider's interruption queue
// until ctx ends, which it does when this controller stops leading, and wakes
// the interruption pass as soon as a notice arrives.
func (c *Controller) receiveCloudInterruptions(ctx context.Context, q cloudInterruptionQueue) {
	for ctx.Err() == nil {
		fresh, err := q.ReceiveCloudInterruptions(ctx)
		if fresh {
			select {
			case c.interruptionWake <- struct{}{}:
			default:
			}
		}
		if err == nil {
			continue
		}
		if ctx.Err() != nil {
			return
		}
		if c.logOnce.first("interruption-queue") {
			c.log.Warn("could not read the cloud's interruption queue")
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interruptionQueueRetry):
		}
	}
}

// interruptionState is what the poller remembers between passes: the keys it
// has recorded, so a notice read on every pass is recorded once. A key lost
// to a restart is harmless: the incident's trail is checked before a notice
// is recorded again.
type interruptionState struct {
	mu   sync.Mutex
	keys map[string]bool
	// settled are the open incidents whose warning outcome is recorded, or
	// whose warning asked nobody, so their trail is not read again.
	settled map[string]bool
}

// interruptionNotice is a recorded notice, as the audit row keeps it.
type interruptionNotice struct {
	Kind     cloud.InterruptionKind `json:"kind"`
	Deadline time.Time              `json:"deadline,omitempty"`
	Source   string                 `json:"source"`
	Key      string                 `json:"key"`
	// SeenAt is when KubeNeuron first read the notice; a notice without a
	// deadline is timed from it.
	SeenAt time.Time `json:"seen_at"`
	// Once marks a notice from a source that delivers it once: the incident
	// does not end when it is no longer read.
	Once bool `json:"once,omitempty"`
	// At is when the cloud sent the notice, when its source says.
	At time.Time `json:"at,omitempty"`
	// Replacement owns the cordon and the delete. For a linked notice
	// Key holds the receipt digest, never the provider's event key.
	Replacement string `json:"replacement,omitempty"`
}

// due is when the cloud acts, as far as KubeNeuron can tell.
func (n interruptionNotice) due() time.Time {
	if !n.Deadline.IsZero() {
		return n.Deadline
	}
	return n.SeenAt.Add(interruption.AssumedNotice(n.Source))
}

// provider names the cloud of a notice's source, for the metric.
func (n interruptionNotice) provider() string {
	switch {
	case strings.HasPrefix(n.Source, "gke:"):
		return "gcp"
	case strings.HasPrefix(n.Source, "aks:"):
		return "azure"
	case strings.HasPrefix(n.Source, "aws-node-termination-handler:"), strings.HasPrefix(n.Source, "aws-eventbridge:"):
		return "aws"
	}
	return "unknown"
}

// pollInterruptions reads the announced interruptions and records each new
// one: it opens a cloud-interruption incident for the node, or adds the notice
// to the one already open. Incidents whose notices are all gone are closed,
// unless a notice came from a queue, which delivers it once; those close when
// the queue says the interruption ended. A queued notice is acknowledged only
// once it is recorded, so one that could not be is delivered again. A failed
// read changes nothing. A linked response also ends when its
// machine disappears, changes or is confirmed removed.
func (c *Controller) pollInterruptions(ctx context.Context) {
	reader, ok := c.platform.(interruptionReader)
	if !ok {
		return
	}
	notices, err := reader.NodeInterruptions(ctx)
	if err != nil {
		c.log.Warn("could not read announced interruptions", "err", err)
		passMissed(ctx)
		return
	}
	queue, queued := c.platform.(cloudInterruptionQueue)
	if queued && queue.CloudInterruptionQueueConfigured() {
		fromQueue, err := queue.CloudInterruptions(ctx)
		if err != nil && c.logOnce.first("interruption-queue-read") {
			c.log.Warn("could not read the notices of the cloud's interruption queue")
		}
		notices = append(notices, fromQueue...)
	} else {
		queued = false
	}
	ack := func(n interruption.Notice) {
		if !queued || !n.Once {
			return
		}
		if err := queue.AckCloudInterruption(ctx, n.Key); err != nil && c.logOnce.first("interruption-ack/"+interruptionReceipt(n)) {
			c.log.Warn("could not acknowledge a notice on the cloud's interruption queue", "node", n.Node)
		}
	}
	current := map[string]bool{}
	displaced := map[string]bool{}
	// awaited are the incidents that have to close before a notice is taken.
	awaited := map[string]soonNotice{}
	recorded := map[string]bool{}
	// ended are the queue's reports that an interruption is over, by node.
	ended := map[string][]interruption.Notice{}
	for _, n := range c.leastTimeFirst(ctx, notices) {
		if n.Ended {
			ended[n.Node] = append(ended[n.Node], n)
			continue
		}
		// A Node name and the value of a taint can both be reused.
		pollKey := interruptionPollKey(n)
		if _, err := c.store.GetNode(ctx, n.Node); err != nil {
			recorded[pollKey] = c.interruptions.seen(pollKey)
			if !errors.Is(err, store.ErrNotFound) {
				// The store could not say: the notice stays in force, so
				// the node's incident is not closed on a failed read. It
				// is not written either, so it is not acknowledged: the
				// queue keeps it for the next pass.
				current[n.Node] = true
				if c.logOnce.first("interruption-node/" + n.Node + "/" + err.Error()) {
					c.log.Warn("could not read the node of an announced interruption", "node", n.Node, "err", err)
				}
				continue
			}
			// Not a node KubeNeuron manages.
			ack(n)
			continue
		}
		// A queued notice is read again only when it was delivered again or
		// changed, so it is checked against the trail every time.
		if !n.Once && c.interruptions.seen(pollKey) {
			current[n.Node] = true
			recorded[pollKey] = true
			ack(n)
			continue
		}
		replay, err := c.recordInterruption(ctx, n)
		// A receipt from an earlier response is enough to acknowledge
		// redelivery, but cannot keep a different incident open, neither
		// when it is read nor while it waits to be read again. Failed
		// reads and writes still count until we can retry the notice.
		if !n.Once || !replay || err != nil && !errors.Is(err, errRetryLater) {
			current[n.Node] = true
		}
		if err != nil {
			recorded[pollKey] = false
			if errors.Is(err, errRetryLater) {
				continue // the try that failed was logged
			}
			var previous displacedInterruption
			if errors.As(err, &previous) {
				// The name is in use again. End its old incident below,
				// then take the new machine's notice on the next poll.
				displaced[string(previous)] = true
				await(awaited, string(previous), n)
				continue
			}
			var prior priorInterruptionResponse
			if errors.As(err, &prior) {
				await(awaited, string(prior), n)
			}
			// Tried again as retrySoon says; logged once per notice.
			if !n.Once {
				if c.logOnce.first("interruption-record/" + n.Key + "/" + err.Error()) {
					c.log.Warn("could not record an announced interruption", "node", n.Node, "source", n.Source, "err", err)
				}
			} else if c.logOnce.first("interruption-record/" + interruptionReceipt(n)) {
				c.log.Warn("could not record an announced interruption", "node", n.Node)
			}
			continue
		}
		recorded[pollKey] = true
		ack(n)
	}
	c.interruptions.keep(recorded)
	for node, reports := range ended {
		if err := c.endNotices(ctx, node, reports); err != nil {
			if c.logOnce.first("interruption-end/" + node + "/" + err.Error()) {
				c.log.Warn("could not record the end of an announced interruption", "node", node, "err", err)
			}
			continue
		}
		for _, n := range reports {
			ack(n)
		}
	}
	pending := c.failedReleases.pendingRefusals(endedInterruptionRefusals)
	incidents, err := c.openInterruptionIncidents(ctx)
	if err != nil {
		c.log.Warn("could not list the open cloud-interruption incidents", "err", err)
		passMissed(ctx)
		return
	}
	for _, inc := range incidents {
		delete(pending, releaseHold{inc.Target.Node, endedInterruptionRefusals + inc.ID})
	}
	for k := range pending {
		c.forgetCordonReported(interruptionKeptAction+"/"+k.node, strings.TrimPrefix(k.owner, endedInterruptionRefusals))
	}
	c.failedReleases.forgetMissingRefusals(endedInterruptionRefusals, pending)
	c.endInterruptions(ctx, incidents, current, displaced, awaited)
	c.observeInterruptionWarnings(ctx, incidents)
}

// endNotices records, on the node's open cloud-interruption incident, which
// of its queued notices the cloud's end reports close. A report with a kind
// (AWS Health closing its event) ends the notice of the same key. One without
// (the instance is running again) ends the maintenance notices sent before
// it: a queue does not keep order, so an older report ends nothing newer, and
// a spot reclaim or rebalance hint ends only with the node. A report that
// matches nothing changes nothing.
func (c *Controller) endNotices(ctx context.Context, node string, reports []interruption.Notice) error {
	inc, err := c.openIncidentFor(ctx, types.Target{Node: node}, types.ClassCloudInterruption)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	notices, closed, err := c.interruptionRecord(ctx, inc)
	if err != nil {
		return err
	}
	for _, r := range reports {
		for _, n := range notices {
			if !n.Once || closed[n.Key] || !reportEnds(r, n) {
				continue
			}
			if err := c.store.AppendAudit(ctx, &types.AuditEntry{
				IncidentID: inc.ID, Time: time.Now(), Actor: "system", Action: interruptionNoticeEndedAction,
				FromState: inc.State, ToState: inc.State, DryRun: inc.DryRun,
				Result: fmt.Sprintf("the cloud reported the %s from %s over (%s)", n.Kind, n.Source, r.Source),
				Params: map[string]string{"key": n.Key},
			}); err != nil {
				return err
			}
			closed[n.Key] = true
		}
	}
	return nil
}

// reportEnds reports whether the end report r closes the recorded notice n.
func reportEnds(r interruption.Notice, n interruptionNotice) bool {
	if r.Kind != "" {
		return r.Key == n.Key || n.Replacement != "" && n.Key == interruptionReceipt(r)
	}
	if n.Kind != cloud.InterruptionScheduledMaintenance && n.Kind != cloud.InterruptionHostMaintenance {
		return false
	}
	return !n.At.IsZero() && !r.At.IsZero() && n.At.Before(r.At)
}

// openInterruptionIncidents are the open cloud-interruption incidents, read
// once per pass.
func (c *Controller) openInterruptionIncidents(ctx context.Context) ([]*types.Incident, error) {
	all, err := c.store.ListIncidents(ctx, store.IncidentFilter{States: openStates, Class: types.ClassCloudInterruption})
	if err != nil {
		return nil, err
	}
	var out []*types.Incident
	for _, inc := range all {
		if inc.Class == types.ClassCloudInterruption {
			out = append(out, inc)
		}
	}
	return out, nil
}

// soonNoticeOf is n for retrySoon.
func soonNoticeOf(n interruption.Notice) soonNotice {
	return soonNotice{key: interruptionPollKey(n), deadline: n.Deadline, assumed: interruption.AssumedNotice(n.Source)}
}

// await notes that n is not taken before incident id closes. Of several notices
// the first counts: leastTimeFirst put them in order.
func await(awaited map[string]soonNotice, id string, n interruption.Notice) {
	if _, ok := awaited[id]; !ok {
		awaited[id] = soonNoticeOf(n)
	}
}

// leastTimeFirst is notices in the order in which the time of the pass goes to
// them: once one could not be taken, the one whose deadline is nearest comes
// first, and one whose deadline is over last.
func (c *Controller) leastTimeFirst(ctx context.Context, notices []interruption.Notice) []interruption.Notice {
	began := firstTries(ctx, retryTakeNotice)
	if len(began) == 0 {
		return notices
	}
	now := c.janitorTurns.time()
	due := func(n interruption.Notice) time.Time {
		first, ok := began[interruptionPollKey(n)]
		if !ok {
			first = now
		}
		return soonNoticeOf(n).due(first)
	}
	ordered := slices.Clone(notices)
	slices.SortStableFunc(ordered, func(a, b interruption.Notice) int {
		x, y := due(a), due(b)
		if x.After(now) != y.After(now) {
			if x.After(now) {
				return -1
			}
			return 1
		}
		return x.Compare(y)
	})
	return ordered
}

func interruptionPollKey(n interruption.Notice) string {
	return n.Node + "\x00" + n.InstanceID + "\x00" + n.Key
}

// There may have been a gap while the controller was down. If a successful
// poll saw the warning absent, a later warning starts a new window. An
// unsuccessful attempt to record a present warning does not count as a gap.
func (s *interruptionState) mayRepeat(n interruption.Notice) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, present := s.keys[interruptionPollKey(n)]
	return s.keys == nil || present
}

func (s *interruptionState) seen(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.keys[key]
}

// keep replaces the remembered keys with the ones announced now, so the set
// is never larger than the notices in force.
func (s *interruptionState) keep(keys map[string]bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.keys = keys
}

func (s *interruptionState) isSettled(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settled[id]
}

// settle remembers that incident id's warning needs no more reading. open
// are the open incidents; any other remembered one is forgotten.
func (s *interruptionState) settle(id string, open []*types.Incident) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := map[string]bool{}
	for _, inc := range open {
		if s.settled[inc.ID] || inc.ID == id {
			next[inc.ID] = true
		}
	}
	s.settled = next
}

// recordInterruption opens the node's cloud-interruption incident, or finds
// the open one, and appends the notice to it unless it is already there.
// It reports a replay when the takeover record already covers the notice; for a
// notice that waits, when its last try found that.
func (c *Controller) recordInterruption(ctx context.Context, n interruption.Notice) (bool, error) {
	target := types.Target{Node: n.Node}
	if n.Once {
		// A queued notice read again is a redelivery or the cloud's update
		// of it: only a moved deadline is recorded, and the incident's
		// signal is not counted again.
		done, err := c.updateQueuedNotice(ctx, target, n)
		if err != nil || done {
			return false, err
		}
	}
	sig := types.Signal{
		Target: target, Class: types.ClassCloudInterruption, Severity: types.SeverityWarning,
		Source: types.SourceCloudNotice, ObservedAt: time.Now(),
		Evidence: map[string]string{"kind": string(n.Kind), "source": n.Source},
	}
	key := retryKey{interruptionPollKey(n), retryTakeNotice}
	try, done := retrySoon(ctx, key, soonNoticeOf(n))
	if !try {
		return errors.Is(lastFailure(ctx, key), errInterruptionStands), errRetryLater
	}
	replay, err := c.takeInterruption(ctx, sig, n)
	if err == nil && replay {
		// The queue still has a notice that is recorded: its
		// acknowledgement did not go through.
		done(errInterruptionStands)
	} else {
		done(err)
	}
	return replay, err
}

// takeInterruption is the try of recordInterruption: it reads the node and
// records the notice.
func (c *Controller) takeInterruption(ctx context.Context, sig types.Signal, n interruption.Notice) (bool, error) {
	target := sig.Target
	if taken, replay, err := c.ingestInterruption(ctx, sig, n); err != nil || taken {
		return replay, err
	}
	inc, err := c.openIncidentFor(ctx, target, types.ClassCloudInterruption)
	if err != nil {
		return false, err
	}
	recorded, err := c.interruptionNotices(ctx, inc)
	if err != nil {
		return false, err
	}
	for _, r := range recorded {
		if r.Key == n.Key {
			return false, nil
		}
	}
	notice := interruptionNotice{Kind: n.Kind, Deadline: n.Deadline, Source: n.Source, Key: n.Key, SeenAt: c.checkpointNowFunc()().UTC(), Once: n.Once, At: n.At}
	if err := c.appendNotice(ctx, inc, notice, interruptionSummary(notice)); err != nil {
		return false, err
	}
	metrics.CloudInterruptions.WithLabelValues(notice.provider(), string(notice.Kind), "announced").Inc()
	c.noteInterruptionOnOtherIncidents(ctx, inc, notice)
	return false, nil
}

const interruptionTakenOver = "interruption-taken-over"

// A key can contain an instance ID. Store only a digest. The source's key
// stays the same across redelivery, including an updated deadline.
func interruptionReceipt(n interruption.Notice) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%q/%q/%q", n.Source, n.Key, n.Node))
	return fmt.Sprintf("%x", sum)
}

// Node notices carry the full provider ID. A queue reports the provider's
// instance ID. Compare each to the corresponding field of the same machine.
func noticeMatchesMachine(n interruption.Notice, pin *cloud.NodeIdentity) bool {
	if n.Node != pin.Node || n.InstanceID == "" {
		return false
	}
	if n.Once {
		return n.InstanceID == pin.InstanceID
	}
	return n.InstanceID == pin.ProviderID
}

func sameInterruptionMachine(a, b *cloud.NodeIdentity) bool {
	return a != nil && b != nil && a.Node == b.Node && a.NodeUID == b.NodeUID &&
		a.InstanceID == b.InstanceID && a.ProviderID == b.ProviderID
}

// A Node can announce an interruption even without a cloud provider set.
// If a replacement could own it, wait for a live identity before deciding.
func (c *Controller) interruptionReplacement(ctx context.Context, tx store.Tx, sig types.Signal, node signalNode, n interruption.Notice) (*types.Incident, error) {
	unverified := errors.New("could not confirm the machine of the interruption notice")
	if node.identity == nil && !node.deleted {
		if _, ok := c.platform.(platform.CloudNodeObserver); ok && n.Once {
			return nil, unverified
		}
		active, err := tx.ListIncidents(ctx, store.IncidentFilter{Node: n.Node, States: replacingStates})
		if err != nil {
			return nil, err
		}
		for _, inc := range active {
			if signalMachine(inc) != nil {
				return nil, unverified
			}
		}
		return nil, nil
	}
	if node.identity != nil && !noticeMatchesMachine(n, node.identity) {
		return nil, unverified
	}
	owner, err := replacingIncidentTx(ctx, tx, sig, node)
	if err != nil || owner == nil {
		return nil, err
	}
	pin := signalMachine(owner)
	if !noticeMatchesMachine(n, pin) || (!node.deleted && !sameInterruptionMachine(node.identity, pin)) {
		return nil, unverified
	}
	return owner, nil
}

// displacedInterruption identifies an ordinary incident pinned to the
// previous occupant. Never release its cordon on the new machine.
type displacedInterruption string

func (displacedInterruption) Error() string {
	return "the previous machine's interruption must close first"
}

// priorInterruptionResponse identifies the incident of a replacement's earlier
// response, which cannot take the notice of another machine.
type priorInterruptionResponse string

func (priorInterruptionResponse) Error() string {
	return "the prior interruption response must close first"
}

// Only an event ID or a timestamp can suppress a warning after restart.
// For a bare taint the same digest locates an earlier incident for context.
type nodeWarning struct {
	field, digest string
}

func nodeWarningMark(n interruption.Notice, pin *cloud.NodeIdentity) nodeWarning {
	if n.Once || pin == nil {
		return nodeWarning{}
	}
	value, ok := strings.CutPrefix(n.Key, n.Source+"/"+n.Node+"/")
	field := "bare_warning"
	if ok && value != "" {
		switch n.Source {
		case interruption.SourceNTHSpot, interruption.SourceNTHRebalance, interruption.SourceNTHScheduled, interruption.SourceGKEMaintenanceLabel:
			field = "node_event"
		case interruption.SourceAKSScheduledEvent:
			if value != "0001-01-01T00:00:00Z" {
				field = "node_event"
			}
		}
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "%q/%q/%q/%q", pin.NodeUID, pin.ProviderID, n.Source, n.Key))
	return nodeWarning{field, fmt.Sprintf("%x", sum)}
}

// ingestInterruption joins both sources on the machine being removed.
// Queue receipts survive hand-over and node name reuse. Node event IDs
// belong to one machine, even if the same Node name is used again.
func (c *Controller) ingestInterruption(ctx context.Context, sig types.Signal, n interruption.Notice) (taken, replay bool, err error) {
	node := c.captureCloudIdentity(ctx, sig, true)
	receipt := interruptionReceipt(n)
	mark := nodeWarningMark(n, node.identity)
	var recorded *interruptionNotice
	var responseIncident *types.Incident
	var outcome ingestOutcome
	err = c.store.WithTx(ctx, func(tx store.Tx) error {
		// Only effects of the final attempt may escape a retried transaction.
		outcome, taken, replay, recorded, responseIncident = ingestOutcome{}, false, false, nil, nil
		if n.Once {
			id, err := tx.LastNodeAuditIncident(ctx, sig.Target.Node, interruptionTakenOver, "receipt", receipt)
			if err == nil && id == "" {
				// The warning can outlive the replacement's audit trail.
				id, err = tx.LastNodeAuditIncident(ctx, sig.Target.Node, InterruptionAction, "receipt", receipt)
			}
			seen := id != ""
			if err != nil || seen {
				taken, replay = seen, seen
				return err
			}
		}
		owner, err := c.interruptionReplacement(ctx, tx, sig, node, n)
		if err != nil {
			return err
		}
		inc, err := tx.GetOpenIncident(ctx, sig.Target, sig.Class)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		var earlier, linked string
		if err != nil && (mark.field == "node_event" || mark.field == "bare_warning" && owner == nil && c.interruptions.mayRepeat(n)) {
			id, readErr := tx.LastNodeAuditIncident(ctx, n.Node, InterruptionAction, mark.field, mark.digest)
			if readErr != nil {
				return readErr
			}
			if id != "" && mark.field == "node_event" {
				taken, replay = true, true
				return nil
			}
			earlier = id
		}
		if err == nil {
			// Do not turn an ordinary interruption (which may own a
			// cordon) into a companion, or credit a new machine's notice
			// to the last machine's response while it is closing.
			trail, err := tx.AuditEntries(ctx, inc.ID, InterruptionAction, interruptionNoticeEndedAction)
			if err != nil {
				return err
			}
			previous, _ := recordedInterruptions(trail)
			id := interruptionOwner(previous)
			if id == "" && inc.CloudIdentity != nil {
				if node.identity != nil && !sameInterruptionMachine(inc.CloudIdentity, node.identity) {
					return displacedInterruption(inc.ID)
				}
				if !noticeMatchesMachine(n, inc.CloudIdentity) {
					return errors.New("could not confirm the machine of the earlier interruption")
				}
			}
			if id == "" && (owner == nil || removedMachine(owner) == nil) {
				outcome, err = c.ingestTx(ctx, tx, sig, node)
				return err
			}
			if !n.Once && id != "" && sameInterruptionMachine(inc.CloudIdentity, node.identity) {
				for _, r := range previous {
					if r.Key == receipt {
						// A restart lost the in-memory key. Keep the original
						// observation time for a warning with no deadline.
						taken, replay = true, true
						return nil
					}
				}
			}
			// The original replacement may have ended or passed retention.
			// A new source can still join this warning on the same machine.
			// Attribute the new signal to a later replacement if one is active.
			if id != "" {
				originalGone := node.deleted && owner != nil && owner.ID == id
				if !originalGone && !sameInterruptionMachine(inc.CloudIdentity, node.identity) {
					return priorInterruptionResponse(inc.ID)
				}
				linked = id
				if owner == nil {
					prior, readErr := tx.GetIncident(ctx, id)
					if readErr != nil && !errors.Is(readErr, store.ErrNotFound) {
						return readErr
					}
					if readErr == nil && removedMachine(prior) != nil {
						// A confirmed removal that did not match the replacement
						// window cannot take a new signal through this link.
						return priorInterruptionResponse(inc.ID)
					}
					if readErr == nil && !prior.State.Terminal() {
						owner = prior
					}
				}
			}
		}
		if owner == nil && linked == "" {
			outcome.opened, outcome.notice, err = c.openIncidentTx(ctx, tx, sig, node, "")
			if err != nil || earlier == "" {
				return err
			}
			// Never open without the reference, even if the controller stops
			// between the transaction and delivery of the opening notice.
			taken = true
			responseIncident = outcome.opened
			recorded = &interruptionNotice{Kind: n.Kind, Deadline: n.Deadline, Source: n.Source, Key: n.Key, SeenAt: c.checkpointNowFunc()().UTC(), At: n.At}
			result := interruptionSummary(*recorded) + ". Incident " + earlier + " closed earlier on this machine. This may be the same warning."
			return appendInterruptionNotice(ctx, tx, outcome.opened, *recorded, result, mark)
		}
		taken = true
		var response string
		if owner == nil || removedMachine(owner) == nil && !node.deleted {
			if owner != nil {
				linked = owner.ID
			}
			// A delete in progress does not give the workloads their
			// warning. Commit the normal policy's interruption, its deadline
			// and the link to the replacement together with the receipt.
			outcome.replacement = linked
			if inc == nil {
				inc, outcome.notice, err = c.openIncidentTx(ctx, tx, sig, node, linked)
				if err != nil {
					return err
				}
				outcome.opened = inc
			}
			response = inc.ID
			notice := interruptionNotice{
				Kind: n.Kind, Deadline: n.Deadline, Source: n.Source, Key: receipt,
				SeenAt: c.checkpointNowFunc()().UTC(), Once: n.Once, At: n.At, Replacement: linked,
			}
			recorded, responseIncident = &notice, inc
			message := interruptionSummary(notice)
			if outcome.opened != nil {
				message += ". " + openingNotice(inc, sig, "", linked)
			}
			if err := appendInterruptionNotice(ctx, tx, inc, notice, message, mark); err != nil {
				return err
			}
		}
		if owner == nil {
			return nil
		}
		report, err := c.recordReplacedNodeSignal(ctx, tx, owner, sig, node, false, response)
		if err != nil {
			return err
		}
		outcome.removingNotice = report.removingNotice
		if !n.Once {
			return nil
		}
		result := "The replacement took this queued interruption notice. KubeNeuron did not start a separate interruption response."
		if response != "" {
			result = "Incident " + response + " handles the interruption only. This incident handles removal of the machine."
		}
		return tx.AppendAudit(ctx, &types.AuditEntry{
			IncidentID: owner.ID, Time: time.Now(), FromState: owner.State, ToState: owner.State,
			Actor: "system", Action: interruptionTakenOver, DryRun: owner.DryRun,
			Params: map[string]string{"receipt": receipt}, Result: result,
		})
	})
	if err != nil {
		return false, false, err
	}
	if replay {
		return true, true, nil
	}
	if recorded != nil {
		metrics.CloudInterruptions.WithLabelValues(recorded.provider(), string(recorded.Kind), "announced").Inc()
		c.noteInterruptionOnOtherIncidents(ctx, responseIncident, *recorded)
	}
	return taken, false, c.afterSignalCommitted(ctx, sig, outcome)
}

// updateQueuedNotice handles a queued notice already recorded on the node's
// open incident: a moved deadline is recorded as the notice's new row, which
// supersedes the old one. done is false when the notice is not recorded yet.
func (c *Controller) updateQueuedNotice(ctx context.Context, target types.Target, n interruption.Notice) (bool, error) {
	inc, err := c.openIncidentFor(ctx, target, types.ClassCloudInterruption)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	notices, _, err := c.interruptionRecord(ctx, inc)
	if err != nil {
		return false, err
	}
	if inc.CloudIdentity != nil && !noticeMatchesMachine(n, inc.CloudIdentity) {
		return false, nil
	}
	for _, r := range notices {
		if r.Key != n.Key && (r.Replacement == "" || r.Key != interruptionReceipt(n)) {
			continue
		}
		if r.Deadline.Equal(n.Deadline) {
			return true, nil
		}
		r.Deadline, r.At = n.Deadline, n.At
		when := "no time"
		if !r.Deadline.IsZero() {
			when = r.Deadline.UTC().Format(time.RFC3339)
		}
		return true, c.appendNotice(ctx, inc, r, fmt.Sprintf("the cloud moved the deadline of the %s read from %s to %s", r.Kind, r.Source, when))
	}
	return false, nil
}

func (c *Controller) appendNotice(ctx context.Context, inc *types.Incident, n interruptionNotice, result string) error {
	return appendInterruptionNotice(ctx, c.store, inc, n, result, nodeWarning{})
}

type interruptionAuditor interface {
	AppendAudit(context.Context, *types.AuditEntry) error
}

func appendInterruptionNotice(ctx context.Context, dst interruptionAuditor, inc *types.Incident, n interruptionNotice, result string, mark nodeWarning) error {
	data, err := json.Marshal(n)
	if err != nil {
		return err
	}
	params := map[string]string{"interruption": string(data)}
	if n.Once && n.Replacement != "" {
		// Index the same digest for replay checks after the response ends,
		// even when retention already removed the replacement.
		params["receipt"] = n.Key
	}
	if mark.field != "" {
		params[mark.field] = mark.digest
	}
	return dst.AppendAudit(ctx, &types.AuditEntry{
		IncidentID: inc.ID, Time: time.Now(), Actor: "system", Action: InterruptionAction,
		FromState: inc.State, ToState: inc.State, DryRun: inc.DryRun,
		Result: result, Params: params,
	})
}

func interruptionSummary(n interruptionNotice) string {
	when := "no time given; treated as imminent"
	if !n.Deadline.IsZero() {
		when = "deadline " + n.Deadline.UTC().Format(time.RFC3339)
	}
	return fmt.Sprintf("the cloud announced %s (%s), read from %s", n.Kind, when, n.Source)
}

func (c *Controller) openIncidentFor(ctx context.Context, target types.Target, class types.ProblemClass) (*types.Incident, error) {
	var inc *types.Incident
	err := c.store.WithTx(ctx, func(tx store.Tx) error {
		var err error
		inc, err = tx.GetOpenIncident(ctx, target, class)
		return err
	})
	return inc, err
}

// noteInterruptionOnOtherIncidents adds the notice to every other open
// incident of the node, so a person working on it sees that the cloud will
// take the node. Those incidents are not changed otherwise.
func (c *Controller) noteInterruptionOnOtherIncidents(ctx context.Context, inc *types.Incident, n interruptionNotice) {
	others, err := c.otherOpenIncidents(ctx, inc)
	if err != nil {
		c.log.Warn("could not read the node's other incidents", "incident", inc.ID, "err", err)
		return
	}
	for _, other := range others {
		if other.ID == n.Replacement {
			continue // The takeover already recorded the signal on the replacement.
		}
		if err := c.appendAudit(ctx, other, "system", InterruptionAction,
			interruptionSummary(n)+"; see incident "+inc.ID); err != nil {
			c.log.Warn("could not note the interruption on another incident", "incident", other.ID, "err", err)
		}
	}
}

// otherOpenIncidents are the node's open incidents other than inc.
func (c *Controller) otherOpenIncidents(ctx context.Context, inc *types.Incident) ([]*types.Incident, error) {
	all, err := c.store.ListIncidents(ctx, store.IncidentFilter{Node: inc.Target.Node, States: openStates})
	if err != nil {
		return nil, err
	}
	var out []*types.Incident
	for _, other := range all {
		if other.ID != inc.ID && other.Class != types.ClassCloudInterruption {
			out = append(out, other)
		}
	}
	return out, nil
}

// openStates are the states of an incident that is not over.
var openStates = []types.IncidentState{
	types.StateOpen, types.StateObserving, types.StateEvaluating,
	types.StateAwaitingApproval, types.StateExecuting, types.StateVerifying,
	types.StateNeedsHuman,
}

// interruptionNotices are the notices recorded on inc, oldest first.
func (c *Controller) interruptionNotices(ctx context.Context, inc *types.Incident) ([]interruptionNotice, error) {
	notices, _, err := c.interruptionRecord(ctx, inc)
	return notices, err
}

// interruptionRecord reads inc's trail: its notices in the order first
// recorded, each as its latest row says (a moved deadline supersedes the
// earlier one), and the keys of the queued notices the cloud reported over.
func (c *Controller) interruptionRecord(ctx context.Context, inc *types.Incident) ([]interruptionNotice, map[string]bool, error) {
	trail, err := c.store.AuditMatches(ctx, inc.ID, store.AuditFilter{Actions: []string{InterruptionAction, interruptionNoticeEndedAction}})
	if err != nil {
		return nil, nil, err
	}
	notices, closed := recordedInterruptions(trail)
	return notices, closed, nil
}

func recordedInterruptions(trail []*types.AuditEntry) ([]interruptionNotice, map[string]bool) {
	var out []interruptionNotice
	at := map[string]int{}
	closed := map[string]bool{}
	for _, e := range trail {
		row := auditRow(e)
		switch {
		case row.Control(interruptionNoticeEndedAction) && e.Params["key"] != "":
			closed[e.Params["key"]] = true
		case row.Control(InterruptionAction) && e.Params["interruption"] != "":
			var n interruptionNotice
			if err := json.Unmarshal([]byte(e.Params["interruption"]), &n); err != nil {
				continue
			}
			if i, ok := at[n.Key]; ok {
				out[i] = n
				continue
			}
			at[n.Key] = len(out)
			out = append(out, n)
		}
	}
	return out, closed
}

// urgentNotice is the notice that decides the incident's timing: any notice
// that will take the node before a rebalance hint, and among those the one
// due first. ok is false when only rebalance hints are recorded.
func urgentNotice(notices []interruptionNotice) (interruptionNotice, bool) {
	var best interruptionNotice
	found := false
	for _, n := range notices {
		if n.Kind == cloud.InterruptionRebalance {
			continue
		}
		if !found || n.due().Before(best.due()) {
			best, found = n, true
		}
	}
	return best, found
}

func interruptionOwner(notices []interruptionNotice) string {
	for _, n := range notices {
		if n.Replacement != "" {
			return n.Replacement
		}
	}
	return ""
}

// Check the original machine, including on the first pass after a restart.
// A failed read grants neither permission to warn nor evidence of removal.
func (c *Controller) interruptionResponseEnded(ctx context.Context, inc *types.Incident, owner string) (bool, error) {
	// Resolution and retention say nothing about a machine still in service.
	// A later replacement may confirm its deletion without another notice.
	candidates, err := c.store.ListIncidents(ctx, store.IncidentFilter{Node: inc.Target.Node, ActiveSince: inc.OpenedAt})
	if err != nil {
		return false, err
	}
	for _, candidate := range candidates {
		if candidate.ID != owner && candidate.State.Terminal() && stoppedAt(candidate).Before(inc.OpenedAt) {
			continue
		}
		if sameInterruptionMachine(inc.CloudIdentity, removedMachine(candidate)) {
			return true, nil
		}
	}
	node := c.captureCloudIdentity(ctx, types.Signal{Target: inc.Target}, true)
	if node.deleted {
		return true, nil
	}
	if node.identity == nil {
		return false, errors.New("could not verify the machine of the interruption")
	}
	return !sameInterruptionMachine(node.identity, inc.CloudIdentity), nil
}

// holdInterruptionStep decides, before a cloud-interruption step is
// authorised, whether it waits: while only a rebalance hint is recorded, and
// while the deadline is further away than the policy's lead. A cordon also
// waits while another incident of the node is open; that incident owns the
// node. Holding changes nothing and is logged once.
func (c *Controller) holdInterruptionStep(ctx context.Context, inc *types.Incident, step *playbook.Step) (bool, error) {
	if inc.Class != types.ClassCloudInterruption {
		return false, nil
	}
	notices, err := c.interruptionNotices(ctx, inc)
	if err != nil {
		return true, err
	}
	hold := func(reason string, cause interruptionHold) (bool, error) {
		key := fmt.Sprintf("interruption-hold/%s/%s/%s", inc.ID, step.Name, reason)
		if c.logOnce.first(key) {
			c.log.Info("cloud-interruption step waits", "incident", inc.ID, "step", step.Name, "reason", reason)
		}
		c.holds.note(inc.ID, heldNote{step: step.Name, action: step.Action, cause: holdCause{interruption: &cause}})
		return true, nil
	}
	owner := interruptionOwner(notices)
	if owner != "" && step.Action != playbook.CheckpointWarningAction {
		// A change in the deadline can only affect the warning. No
		// other step runs here, even after the replacement ends.
		cause := interruptionHold{kind: interruptionWarningOnly, other: owner}
		return hold(cause.text(), cause)
	}
	notice, ok := urgentNotice(notices)
	if !ok {
		return hold("only a rebalance hint is announced; nothing is asked of the workloads and the node is not cordoned",
			interruptionHold{kind: interruptionRebalanceOnly})
	}
	lead := interruption.EffectiveLead(c.incidentPolicy(ctx, inc).InterruptionLead)
	if start := notice.due().Add(-lead); time.Now().Before(start) {
		return hold(fmt.Sprintf("the deadline %s is more than %s away; the step starts at %s",
			notice.due().UTC().Format(time.RFC3339), lead, start.UTC().Format(time.RFC3339)),
			interruptionHold{kind: interruptionLeadNotReached, due: notice.due(), start: start, assumed: notice.Deadline.IsZero()})
	}
	if owner != "" {
		// The incident of a response that ended waits for the janitor, and a
		// machine still in service is read again while something else holds
		// the step: neither is a failure, and both repeat like one.
		try, done := retrySoon(ctx, retryKey{inc.ID, retryResponseEnded},
			soonNotice{key: inc.ID, deadline: notice.due()})
		if !try {
			return true, errRetryLater
		}
		ended, err := c.interruptionResponseEnded(ctx, inc, owner)
		done(cmp.Or(err, errInterruptionStands))
		return ended || err != nil, err
	}
	if step.Action == "platform.cordon" {
		others, err := c.otherOpenIncidents(ctx, inc)
		if err != nil {
			return true, err
		}
		if len(others) > 0 {
			return hold("incident "+others[0].ID+" of the node is open and owns its cordon",
				interruptionHold{kind: interruptionCordonLeft, other: others[0].ID})
		}
	}
	return false, nil
}

// warnCheckpoint is the checkpoint warning step: it asks the workloads the
// node's interruption would stop to checkpoint before the deadline the cloud
// announced, less a margin. It only stamps the requests; the answers are read
// by the interruption poller until that deadline. It never fails the step: a
// warning that reached nobody is recorded as such, and one that cannot read the
// incident's audit trail is held and tried again.
func (c *Controller) warnCheckpoint(ctx context.Context, inc *types.Incident) (*types.ActionResult, error) {
	trail, _, err := c.stepTrail(ctx, inc)
	if err != nil {
		return nil, stepNotStarted{err}
	}
	notices, _ := recordedInterruptions(trail)
	notice, ok := urgentNotice(notices)
	if !ok {
		return okResult(inc, "no interruption that takes the node is announced; nothing was asked"), nil
	}
	now := c.checkpointNowFunc()()
	deadline := notice.due().Add(-interruptionMargin)
	if notice.Deadline.IsZero() && !deadline.After(now) {
		// The notice gives no time and the assumed one leaves no room for
		// the margin: the workloads are asked at once, against the cloud's
		// assumed deadline itself, rather than not at all.
		deadline = notice.due()
	}
	outcome := func(label, text string) (*types.ActionResult, error) {
		metrics.CloudInterruptions.WithLabelValues(notice.provider(), string(notice.Kind), label).Inc()
		c.recordWarning(ctx, inc, notice, now, deadline, 0, text)
		return okResult(inc, text), nil
	}
	if !deadline.After(now) {
		return outcome("missed", "the cloud's deadline leaves no time for a checkpoint; nothing was asked")
	}
	policy := c.runtimeConfig(ctx).Checkpoint
	if !policy.Enabled {
		return outcome("not-asked", "checkpoint coordination is not enabled; no workload was asked")
	}
	checkpointer, ok := c.platform.(platform.WorkloadCheckpointer)
	if !ok {
		return outcome("not-asked", "platform "+c.platform.Name()+" does not support checkpoint coordination; no workload was asked")
	}
	candidates, listed, _, err := c.checkpointCandidates(ctx, policy, inc, "drain", true, "checkpoint warning")
	if err != nil {
		c.log.Warn("checkpoint warning: workload listing failed", "incident", inc.ID, "node", inc.Target.Node, "err", err)
		return outcome("not-asked", "the node's workloads could not be listed; no workload was asked")
	}
	if len(candidates) == 0 {
		return outcome("no-jobs", fmt.Sprintf("no workload on %s takes part in checkpoint coordination; %d listed", inc.Target.Node, listed))
	}
	earlierStart := earlierReleaseStart(trail, inc)
	asked := 0
	var names []string
	for _, w := range candidates {
		req := checkpoint.Request{
			IncidentID: inc.ID, RequestedAt: now, DeadlineAt: deadline,
			Reason: inc.Class, NextAction: "cloud." + string(notice.Kind), Step: actionID(inc),
		}
		if _, got := c.requestCheckpoint(ctx, checkpointer, policy, inc, inc.Target.Node, w, req, earlierStart); got == "" {
			asked++
			names = append(names, checkpointWorkloadID(w))
		}
	}
	metrics.CloudInterruptions.WithLabelValues(notice.provider(), string(notice.Kind), "warned").Inc()
	ahead := "at the cloud's assumed deadline"
	if margin := notice.due().Sub(deadline); margin > 0 {
		ahead = margin.String() + " ahead of the cloud's deadline"
	}
	text := fmt.Sprintf("asked %d of %d workload(s) %s to checkpoint before %s, %s",
		asked, len(candidates), checkpointJoin(names), deadline.UTC().Format(time.RFC3339), ahead)
	c.recordWarning(ctx, inc, notice, now, deadline, asked, text)
	return okResult(inc, text), nil
}

// interruptionWarning is the warning a step sent, as its audit row keeps it.
type interruptionWarning struct {
	Kind        cloud.InterruptionKind `json:"kind"`
	Source      string                 `json:"source"`
	RequestedAt time.Time              `json:"requested_at"`
	DeadlineAt  time.Time              `json:"deadline_at"`
	Asked       int                    `json:"asked"`
}

func (c *Controller) recordWarning(ctx context.Context, inc *types.Incident, n interruptionNotice, at, deadline time.Time, asked int, text string) {
	data, err := json.Marshal(interruptionWarning{Kind: n.Kind, Source: n.Source, RequestedAt: at, DeadlineAt: deadline, Asked: asked})
	if err != nil {
		return
	}
	if err := c.store.AppendAudit(ctx, &types.AuditEntry{
		IncidentID: inc.ID, Time: time.Now(), Actor: "system", Action: interruptionWarnedAction,
		FromState: inc.State, ToState: inc.State, DryRun: inc.DryRun,
		Result: text, Params: map[string]string{"warning": string(data)},
	}); err != nil {
		c.log.Warn("could not record the checkpoint warning", "incident", inc.ID, "err", err)
	}
}

// observeInterruptionWarnings reads, for each warning whose outcome is not
// recorded yet, how the asked workloads answered. The outcome is recorded once
// every one has answered, or at the deadline. incidents are the pass's open
// cloud-interruption incidents.
func (c *Controller) observeInterruptionWarnings(ctx context.Context, incidents []*types.Incident) {
	checkpointer, ok := c.platform.(platform.WorkloadCheckpointer)
	if !ok {
		return
	}
	policy := c.runtimeConfig(ctx).Checkpoint
	for _, inc := range incidents {
		if c.interruptions.isSettled(inc.ID) {
			continue
		}
		warning, found, done, err := c.pendingWarning(ctx, inc)
		if err != nil {
			passMissed(ctx)
			continue
		}
		if !found {
			continue
		}
		if done || warning.Asked == 0 {
			c.interruptions.settle(inc.ID, incidents)
			continue
		}
		now := c.checkpointNowFunc()()
		// Up to the deadline an answer can come at any time. After it only a
		// record that could not be written is left to repeat.
		tried := func(error) {}
		if !now.Before(warning.DeadlineAt) {
			var try bool
			if try, tried = retryIn(ctx, retryKey{inc.ID, retryWarningOutcome}); !try {
				continue
			}
		}
		workloads, err := c.platform.NodeWorkloads(ctx, inc.Target.Node)
		if err != nil {
			if now.Before(warning.DeadlineAt) {
				continue
			}
			// Nothing is said of workloads that were not read.
			text := fmt.Sprintf("the workloads on %s could not be read at the deadline %s; how the %d asked workload(s) answered is unknown",
				inc.Target.Node, warning.DeadlineAt.UTC().Format(time.RFC3339), warning.Asked)
			tried(c.recordWarningOutcome(ctx, inc, warning, "unknown", text, incidents))
			continue
		}
		inForce := checkpoint.Request{IncidentID: inc.ID, DeadlineAt: warning.DeadlineAt}
		counts := map[checkpoint.Outcome]int{}
		pending := 0
		for _, w := range workloads {
			obs := checkpointer.ObserveCheckpoint(ctx, policy, inc.Target.Node, w)
			if req, ok := checkpoint.ParseRequest(obs.Annotations); !obs.Found || !ok || req.IncidentID != inc.ID {
				continue
			}
			switch outcome := checkpoint.Classify(now, inForce, w.Checkpoint(), obs); {
			case outcome.Settled():
				counts[outcome]++
			default:
				pending++
			}
		}
		if pending > 0 && now.Before(warning.DeadlineAt) {
			continue
		}
		answered := counts[checkpoint.OutcomeAcknowledged] + counts[checkpoint.OutcomeExited]
		label := "checkpointed-in-time"
		if answered < warning.Asked {
			label = "missed"
		}
		text := fmt.Sprintf("%d of %d asked workload(s) reported a checkpoint or finished before %s", answered, warning.Asked, warning.DeadlineAt.UTC().Format(time.RFC3339))
		tried(c.recordWarningOutcome(ctx, inc, warning, label, text, incidents))
	}
}

// recordWarningOutcome writes the outcome of a warning and then counts it, so
// one that has to be written again is counted once.
func (c *Controller) recordWarningOutcome(ctx context.Context, inc *types.Incident, warning interruptionWarning, outcome, text string, open []*types.Incident) error {
	if err := c.appendAudit(ctx, inc, "system", interruptionOutcomeAction, text); err != nil {
		c.log.Warn("could not record the checkpoint warning outcome", "incident", inc.ID, "err", err)
		return err
	}
	provider := interruptionNotice{Source: warning.Source}.provider()
	metrics.CloudInterruptions.WithLabelValues(provider, string(warning.Kind), outcome).Inc()
	c.interruptions.settle(inc.ID, open)
	return nil
}

// pendingWarning is the incident's last warning, whether one was sent, and
// whether its outcome is already recorded.
func (c *Controller) pendingWarning(ctx context.Context, inc *types.Incident) (interruptionWarning, bool, bool, error) {
	trail, err := c.store.AuditMatches(ctx, inc.ID, store.AuditFilter{Actions: []string{interruptionWarnedAction, interruptionOutcomeAction}})
	if err != nil {
		return interruptionWarning{}, false, false, err
	}
	var w interruptionWarning
	found, done := false, false
	for _, e := range trail {
		row := auditRow(e)
		switch {
		case row.Control(interruptionWarnedAction):
			if err := json.Unmarshal([]byte(e.Params["warning"]), &w); err == nil {
				found, done = true, false
			}
		case row.Control(interruptionOutcomeAction):
			done = true
		}
	}
	return w, found, done, nil
}

// endInterruptions closes the cloud-interruption incidents of nodes that no
// longer carry any notice and are still there. KubeNeuron cannot tell a
// cancelled notice from maintenance completed in place (a reboot, a frozen
// VM, a VM restarted under the same Node), so the incident ends without
// saying which. A notice from a queue is delivered once, so its absence ends
// nothing: an incident with one closes when the cloud has reported each of
// them over (endNotices), a rebalance hint counting as over once no notice
// that takes the node has followed it for interruptionOverdue. Only the
// incident's own cordon is released. A node that is gone is closed by the
// vanished-node janitor instead. incidents are the pass's open
// cloud-interruption incidents. One that a notice waits for (awaited) is tried
// like the notice: what an earlier try found may be over with the old machine.
func (c *Controller) endInterruptions(ctx context.Context, incidents []*types.Incident, current, displaced map[string]bool, awaited map[string]soonNotice) {
	now := c.checkpointNowFunc()()
	for _, inc := range incidents {
		node := inc.Target.Node
		// A linked response always opens pinned to the old machine.
		// An ordinary unpinned incident need not read the trail while
		// the node still reports its interruption.
		if current[node] && inc.CloudIdentity == nil || c.isInFlight(inc.ID) {
			continue
		}
		notices, closed, err := c.interruptionRecord(ctx, inc)
		if err != nil {
			passMissed(ctx)
			continue
		}
		queued, open := false, false
		for _, n := range notices {
			if !n.Once {
				continue
			}
			queued = true
			stale := n.Kind == cloud.InterruptionRebalance && now.After(n.SeenAt.Add(interruptionOverdue))
			if !closed[n.Key] && !stale {
				open = true
			}
		}
		end := interruptionEnd{notices: notices, owner: interruptionOwner(notices),
			stands: current[node] || open, displaced: displaced[inc.ID], queued: queued, reported: len(closed) > 0}
		if end.owner == "" && !end.displaced && end.stands {
			continue
		}
		key := retryKey{inc.ID, retryInterruptionEnd}
		var try bool
		var done func(error)
		if notice, waits := awaited[inc.ID]; waits {
			try, done = retrySoon(ctx, key, notice)
		} else {
			try, done = retryIn(ctx, key)
		}
		if !try {
			continue
		}
		done(c.endInterruption(ctx, inc, end))
	}
}

// interruptionEnd is what a poll knows about an interruption before it reads
// the node.
type interruptionEnd struct {
	notices []interruptionNotice
	owner   string // the replacement incident of a linked response
	// stands is whether a notice is still in force.
	stands    bool
	displaced bool // another machine has the Node name
	queued    bool // a notice came from the queue
	reported  bool // the cloud reported one of them over
}

// errInterruptionStands is the outcome of a try that left the incident open
// without a failure, for the time of the next one.
var errInterruptionStands = errors.New("the interruption did not end")

// endInterruption closes one incident of endInterruptions, or reports why it
// stays open.
func (c *Controller) endInterruption(ctx context.Context, inc *types.Incident, end interruptionEnd) error {
	node := inc.Target.Node
	ended := end.displaced
	if end.owner != "" {
		var err error
		if ended, err = c.interruptionResponseEnded(ctx, inc, end.owner); err != nil {
			return err
		}
		if !ended && end.stands {
			return errInterruptionStands
		}
	}
	if end.owner == "" && !ended {
		if presence, ok := c.platform.(platform.NodePresence); ok {
			// A node that is gone was taken, not spared: that is the
			// vanished-node janitor's to close. One that cannot be read waits.
			if exists, err := presence.NodeExists(ctx, node); err != nil || !exists {
				return errors.Join(errInterruptionStands, err)
			}
		}
		if _, _, err := c.platform.ReleaseCordonOwners(ctx, node, []string{inc.ID}); err != nil {
			c.endedInterruptionReleaseFailed(ctx, node, inc, err)
			return err
		}
		c.failedReleases.reset(node, endedInterruptionRefusals+inc.ID)
		c.forgetCordonReported(interruptionKeptAction+"/"+node, inc.ID)
	}
	endCtx := ctx
	if ended && end.owner != "" {
		// The response can have ended because no Node of the name exists,
		// and the node can be registered again since that read. The
		// lookup for the audit entry comes first, then the check again.
		endCtx = c.withDecisionNodeContext(ctx, node)
		if still, err := c.interruptionResponseEnded(endCtx, inc, end.owner); err != nil || !still {
			return errors.Join(errInterruptionStands, err)
		}
	}
	if inc.State == types.StateExecuting {
		if err := c.transition(endCtx, inc, types.StateEvaluating, "system", interruptionEndedAction,
			"the announced interruption ended while a step was orphaned", nil); err != nil {
			return err
		}
	}
	message := "the notice is no longer present on " + node + ": cancelled or completed; the incident is closed as ended"
	switch {
	case end.displaced:
		message = "A different machine now has the Node name. The interruption of the previous machine is closed."
	case ended:
		message = "The interruption response ended. It opened alongside replacement incident " + end.owner + " and ran no repair."
	case end.queued && end.reported:
		message = "the cloud reported each announced interruption of " + node + " over; the incident is closed as ended"
	case end.queued:
		message = "no notice that takes " + node + " followed the rebalance hint within " + interruptionOverdue.String() + "; the incident is closed as ended"
	}
	if err := c.transition(endCtx, inc, types.StateResolved, "system", interruptionEndedAction, message, nil); err != nil {
		if !errors.Is(err, store.ErrConflict) {
			c.log.Warn("closing an ended interruption failed", "incident", inc.ID, "err", err)
		}
		return err
	}
	for _, n := range end.notices {
		metrics.CloudInterruptions.WithLabelValues(n.provider(), string(n.Kind), "ended").Inc()
	}
	return nil
}

// endedInterruptionRefusals prefixes the incident ID under which failedReleases
// counts the passes in a row in which the Kubernetes API refused to release
// an ended interruption's cordon.
const endedInterruptionRefusals = "interruption-ended/"

// interruptionKeptAction is the key of the notice of endedInterruptionReleaseFailed.
const interruptionKeptAction = "interruption-kept"

// endedInterruptionReleaseFailed handles a pass that could not release the
// cordon of an interruption that ended: the incident stays open and a later
// pass tries again.
//
// The API server's answer is logged once
// per node and incident when the API refused the release, and with every try
// otherwise. Only a refusal counts: after abandonedReleaseNoticeAfter refused
// tries in a row an operator is told, once per controller start or change of
// leader, that the node stays cordoned.
func (c *Controller) endedInterruptionReleaseFailed(ctx context.Context, node string, inc *types.Incident, err error) {
	refused := errors.Is(err, platform.ErrNodeChangeRefused)
	if !refused || c.logOnce.first("interruption-ended/"+node+"/"+inc.ID) {
		c.log.Warn("could not release an ended interruption's cordon", "incident", inc.ID, "err", err)
	}
	if !refused || c.failedReleases.add(node, endedInterruptionRefusals+inc.ID) < abandonedReleaseNoticeAfter {
		return
	}
	key := interruptionKeptAction + "/" + node
	report := c.claimAlert(key, inc.ID)
	if report == nil {
		return
	}
	c.log.Warn("node left cordoned by an ended interruption", "node", node, "incident", inc.ID, "err", err)
	report(ctx, notify.NotifyEvent{
		Kind: notify.EventNodeKept, Node: node, IncidentID: inc.ID,
		Message: interruptionKeptMessage(node, inc.ID),
	})
}

// interruptionKeptMessage is the notice of an ended interruption whose cordon
// could not be released.
func interruptionKeptMessage(node, incidentID string) string {
	return "The cloud interruption behind incident " + incidentID + " has ended, but " + nodeStaysCordoned{node: node}.Error() + ". " +
		"The incident stays open. KubeNeuron tries again. " +
		"Find out why KubeNeuron's change to the Node does not go through (the controller log has the last answer of the API server) and remove the cause; " +
		"KubeNeuron then tries the release again and closes the incident when it goes through."
}

// overdueInterruption hands a VERIFYING cloud-interruption incident to a
// person when the cloud has not taken the node an hour after the deadline
// although the node is there and the notice is still on it: the signal may be
// stuck, and the cordon is kept rather than released on a guess. It reports
// whether the incident was handed over.
func (c *Controller) overdueInterruption(ctx context.Context, inc *types.Incident) (bool, error) {
	notices, err := c.interruptionNotices(ctx, inc)
	if err != nil {
		return false, err
	}
	notice, ok := urgentNotice(notices)
	if !ok || interruptionOwner(notices) != "" || time.Now().Before(notice.due().Add(interruptionOverdue)) {
		return false, nil
	}
	var outcome error
	if presence, ok := c.platform.(platform.NodePresence); ok {
		// A node that is gone, or cannot be read, is the janitors' to close.
		try, done := c.turns.retry(retryKey{inc.ID, retryOverdueInterrupt})
		if !try {
			return false, nil
		}
		defer func() { done(outcome) }()
		exists, err := presence.NodeExists(ctx, inc.Target.Node)
		if err != nil || !exists {
			outcome = errors.Join(errOverdueNodeNotRead, err)
			return false, nil
		}
	}
	outcome = c.quarantine(ctx, inc, handover{
		What:        fmt.Sprintf("The cloud announced %s for node %s, but %s after the deadline the node is still there and the notice is still on it. KubeNeuron keeps its cordon on the node until this incident is closed.", notice.Kind, inc.Target.Node, interruptionOverdue),
		Check:       "Check the instance with the cloud provider. Then run",
		Command:     resolveCommand(inc.ID),
		auditParams: map[string]string{"deadline": notice.due().UTC().Format(time.RFC3339)},
	})
	return true, outcome
}

// errOverdueNodeNotRead is the outcome of a read that did not find the node of
// an overdue interruption, for the time of the next read.
var errOverdueNodeNotRead = errors.New("the node of an overdue interruption was not found or not read")
