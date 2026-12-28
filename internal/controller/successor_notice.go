// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A successor that an ended operation leaves running is billed, and when the
// incident has ended or gone on to another attempt no handover tells anyone
// about it. Such an operation ends with a notice, which is sent until a
// notification channel accepts it, with noticePauses between the sends.
// Whether it waits is durable (the store's successor_notice_pending); only
// when to send next lives in memory, so after a restart a waiting notice is
// sent on the first pass.
type successorNotices struct {
	mu    sync.Mutex
	slots map[noticeKey]*noticeSlot
}

// successorNoticeDroppedAction is the audit row of a notice that is not to be
// sent any more; one that is queued is checked against it.
const successorNoticeDroppedAction = "successor-notice-dropped"

// noticeKey is one notice: an incident can have one of its last operation and
// ones of the operations before, each with its own pauses.
type noticeKey struct{ incident, operation string }

type noticeSlot struct {
	attempt int
	at      time.Time
	// offered is when a channel last took the notice: with too little room for
	// all, the one offered longest ago goes first.
	offered time.Time
}

// due reports whether the notice of operation is to be sent now, and if so
// records the send and how many sends came before it in this process.
func (r *successorNotices) due(id, operation string, now time.Time) (bool, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.slots == nil {
		r.slots = map[noticeKey]*noticeSlot{}
	}
	key := noticeKey{id, operation}
	s := r.slots[key]
	if s == nil {
		s = &noticeSlot{}
		r.slots[key] = s
	} else if now.Before(s.at) {
		return false, 0
	}
	s.at = now.Add(jitter(noticePauses[min(s.attempt, len(noticePauses)-1)]))
	s.attempt++
	return true, s.attempt - 1
}

func (r *successorNotices) forget(id, operation string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.slots, noticeKey{id, operation})
}

// again makes the notice of operation due at once, undoing the send that due
// just recorded.
func (r *successorNotices) again(id, operation string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s := r.slots[noticeKey{id, operation}]; s != nil {
		s.attempt--
		s.at = time.Time{}
	}
}

func (r *successorNotices) offered(id, operation string, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s := r.slots[noticeKey{id, operation}]; s != nil {
		s.offered = now
	}
}

// lastOffers is when a channel last took a notice of each incident.
func (r *successorNotices) lastOffers() map[string]time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	last := map[string]time.Time{}
	for k, s := range r.slots {
		if s.offered.After(last[k.incident]) {
			last[k.incident] = s.offered
		}
	}
	return last
}

// operationNoticeWaits reports whether the notice of operation still waits on
// incident id's record.
func (c *Controller) operationNoticeWaits(ctx context.Context, id, operation string) (bool, error) {
	inc, err := c.store.GetIncident(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	s := inc.Successor
	return s.NoticePending() && s.Operation == operation ||
		s != nil && slices.ContainsFunc(s.EarlierNotices, func(n types.EarlierNotice) bool { return n.Operation == operation }), nil
}

// keptSuccessorNotice is the notice of the successor that h is about, for an
// incident that has ended or gone on to another attempt: it says so first.
// The settlement command closes only an earlier attempt's operation of an
// open incident, so it leads the operator nowhere wrong in either case.
func keptSuccessorNotice(inc *types.Incident, h handover) string {
	state := fmt.Sprintf("Incident %s goes on with another attempt.", inc.ID)
	switch {
	case inc.State == types.StateNeedsHuman:
		state = fmt.Sprintf("Incident %s waits for an operator.", inc.ID)
	case inc.State.Halted():
		state = fmt.Sprintf("Incident %s ended as %s.", inc.ID, inc.State)
	}
	return state + " " + h.What + " " + h.Check + " " + settlementCommand(inc.ID)
}

// goneNodeSuccessorHandover names what is known of the successor kept because
// the node it was to replace is gone: its node once registered, its machine
// once created, or else the request.
func goneNodeSuccessorHandover(inc *types.Incident) handover {
	s := inc.Successor
	const kept = " KubeNeuron kept it, because removing it could leave the pool a node short; it is a running machine that your cloud bills."
	var what, check string
	switch machine := machineName(s.ProviderID); {
	case s.Node != "":
		what = fmt.Sprintf("KubeNeuron added node %s to pool %s as a replacement for node %s.", s.Node, s.Pool, inc.Target.Node) + kept
		check = fmt.Sprintf("Check node %s and whether pool %s needs it, and remove the node if it does not. Then run", s.Node, s.Pool)
	case machine != "":
		what = fmt.Sprintf("KubeNeuron created machine %s in pool %s as a replacement for node %s.", machine, s.Pool, inc.Target.Node) + kept
		check = fmt.Sprintf("Check machine %s in pool %s and whether the pool needs it, and remove the machine if it does not. Then run", machine, s.Pool)
	case s.ProviderID != "":
		what = fmt.Sprintf("KubeNeuron created a new machine in pool %s as a replacement for node %s.", s.Pool, inc.Target.Node) + kept
		check = fmt.Sprintf("Check the machines of pool %s and whether the pool needs the new one, and remove the new machine if it does not. Then run", s.Pool)
	default:
		what = fmt.Sprintf("KubeNeuron asked pool %s for a replacement for node %s. KubeNeuron did not take back its request, because that could leave the pool a node short; a machine the pool creates for it is billed by your cloud.", s.Pool, inc.Target.Node)
		check = fmt.Sprintf("Check the machines and the size of pool %s, and remove the extra machine if the pool does not need it. Then run", s.Pool)
	}
	return handover{What: what, Check: check, Command: settlementCommand(inc.ID)}
}

// operationNoticeTurns lists the incidents with a waiting operation notice.
func (c *Controller) operationNoticeTurns(ctx context.Context) []noticeTurn {
	try, done := c.turns.repeat(retryKey{place: retryOperationList})
	if !try {
		c.turns.missedNoticeList(retryOperationNotice)
		return nil
	}
	waiting, err := c.store.ListIncidents(ctx, store.IncidentFilter{SuccessorNotice: true})
	done(err)
	if err != nil {
		c.turns.missedNoticeList(retryOperationNotice)
		c.log.Error("listing successor notices failed", "err", err)
		return nil
	}
	last := c.successorNotices.lastOffers()
	turns := make([]noticeTurn, 0, len(waiting))
	for _, inc := range waiting {
		at := last[inc.ID]
		if s := inc.Successor; at.IsZero() && s != nil && s.EndedAt != nil {
			at = *s.EndedAt
		}
		turns = append(turns, noticeTurn{at, func() {
			if err := c.sendSuccessorNotices(ctx, inc); err != nil {
				c.log.Warn("sending a successor notice failed; retrying", "incident", inc.ID, "err", err)
			}
		}})
	}
	return turns
}

// earlierNotices is what a record of operation keeps of old, the record it is
// written over: the notices that still wait there and, when operation is a new
// one, old's own about its pool's size. No later notice tells what that one
// says. (A machine that old left running refuses a new operation until it is
// settled, so the other kind of notice cannot wait here.)
func earlierNotices(old *types.SuccessorRecord, operation string) []types.EarlierNotice {
	if old == nil {
		return nil
	}
	out := slices.Clone(old.EarlierNotices)
	if old.Operation != operation && old.NoticePending() && old.PoolSize.NotSet() {
		out = append(out, types.EarlierNotice{
			Operation: old.Operation, Pool: old.Pool,
			// First, before the commands: a channel cuts a long message at its end.
			Notice: "KubeNeuron started another replacement for this incident after this message was written, so check the pool's size before you act on it. " + old.Notice,
		})
	}
	return out
}

// dropEarlierNotices takes the waiting notices about the size of s's own pool
// off s, and returns their operations.
func dropEarlierNotices(s *types.SuccessorRecord) []string {
	var dropped []string
	s.EarlierNotices = slices.DeleteFunc(s.EarlierNotices, func(n types.EarlierNotice) bool {
		if n.Pool != s.Pool {
			return false
		}
		dropped = append(dropped, n.Operation)
		return true
	})
	return dropped
}

// sendEarlierNotice sends the notice of an operation before inc's last one.
// It waits until that one ended with its pool's size settled: a resize before
// would work against the replacement.
func (c *Controller) sendEarlierNotice(ctx context.Context, inc *types.Incident, earlier types.EarlierNotice) error {
	s := inc.Successor
	if s.Open() || s.PoolSize.Open() || c.isInFlight(inc.ID) {
		return nil
	}
	// The event is about the earlier operation, and carries only what is kept
	// of it: nothing of the last one is about this notice.
	about := *inc
	about.Successor = &types.SuccessorRecord{Successor: cloud.Successor{Operation: earlier.Operation, Pool: earlier.Pool}}
	return c.sendOperationNotice(ctx, &about, notify.EventPoolSizeNotRecorded, earlier.Operation, earlier.Notice, func(ctx context.Context, _, action, result string) error {
		return c.endEarlierNotice(ctx, inc.ID, earlier.Operation, action, result)
	})
}

// sendSuccessorNotices sends each waiting notice of inc that is due. One that
// no channel accepts holds up no other.
func (c *Controller) sendSuccessorNotices(ctx context.Context, inc *types.Incident) error {
	if inc.Successor == nil {
		return nil
	}
	var errs []error
	for _, earlier := range inc.Successor.EarlierNotices {
		errs = append(errs, c.sendEarlierNotice(ctx, inc, earlier))
	}
	return errors.Join(append(errs, c.sendSuccessorNotice(ctx, inc))...)
}

func (c *Controller) sendSuccessorNotice(ctx context.Context, inc *types.Incident) error {
	s := inc.Successor
	if !s.NoticePending() {
		return nil
	}
	kind := notify.EventSuccessorKept
	if s.PoolSize.NotSet() {
		kind = notify.EventPoolSizeNotRecorded
	} else if s.Outcome != types.SuccessorHandedOver {
		// An operator settled the operation before any channel took the
		// notice: they know of the machine.
		try, done := c.operationNoticeTurn(inc.ID, s.Operation)
		if !try {
			return nil
		}
		err := c.endSuccessorNotice(ctx, inc.ID, s.Operation, types.SuccessorNoticeDropped, successorNoticeDroppedAction, "the operation was settled first")
		done(err)
		return err
	}
	return c.sendOperationNotice(ctx, inc, kind, s.Operation, s.Notice, func(ctx context.Context, state, action, result string) error {
		return c.endSuccessorNotice(ctx, inc.ID, s.Operation, state, action, result)
	})
}

// A wait belongs to one operation, never the next replacement of the node.
func (c *Controller) operationNoticeTurn(id, op string) (bool, func(error)) {
	return c.turns.repeat(retryKey{fmt.Sprintf("%q/%q", id, op), retryOperationNotice})
}

// sendOperationNotice sends operation's notice when it is due, and calls end once a
// channel accepted it. With no channel but the log, it calls end once the log
// has the notice; when end fails, a later pass logs it again.
func (c *Controller) sendOperationNotice(ctx context.Context, inc *types.Incident, kind notify.EventKind, operation, message string,
	end func(ctx context.Context, state, action, result string) error) error {
	if inc == nil {
		return errors.New("cannot send an operation notice without its incident")
	}
	try, done := c.operationNoticeTurn(inc.ID, operation)
	if !try {
		return nil
	}
	var storeErr error
	defer func() { done(storeErr) }()
	if len(notify.Channels(c.notifier)) == 0 {
		if err := c.notify(ctx, notify.NotifyEvent{Kind: kind, Incident: inc, Message: message}); err != nil {
			return err
		}
		storeErr = end(ctx, types.SuccessorNoticeSkipped, "successor-notice-skipped", "no notification channel")
		return storeErr
	}
	if !notify.NoticeRoom(c.notifier) {
		return nil // it stays in the store, and its pause is not used up
	}
	due, before := c.successorNotices.due(inc.ID, operation, time.Now())
	if !due {
		return nil
	}
	// A channel can have accepted an earlier send since inc was read.
	waits, err := c.operationNoticeWaits(ctx, inc.ID, operation)
	if err != nil {
		storeErr = err
		c.successorNotices.again(inc.ID, operation)
		return fmt.Errorf("read whether the notice still waits: %w", err)
	}
	if !waits {
		c.successorNotices.forget(inc.ID, operation)
		return nil
	}
	id, pool := inc.ID, inc.Successor.Pool
	var once sync.Once
	taken, err := notify.OfferNotice(ctx, c.notifier, notify.NotifyEvent{
		QueueKey: fmt.Sprintf("operation/%q/%q", id, operation),
		Kind:     kind, Incident: c.noticeIncident(ctx, inc), Message: message,
		Dropped: func(ctx context.Context) (bool, error) { return c.noticeDropped(ctx, kind, id, operation, pool) },
		Delivered: func(channel string) {
			once.Do(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := end(ctx, types.SuccessorNoticeSent, "successor-notice-sent", channel); err != nil {
					// The notice is sent again: a duplicate is the cost,
					// not a lost notice.
					c.log.Warn("could not record that a successor notice was delivered", "incident", id, "channel", channel, "err", err)
				}
			})
		},
	})
	if !taken {
		c.successorNotices.again(id, operation)
		return err
	}
	c.successorNotices.offered(id, operation, time.Now())
	if before > 0 {
		metrics.SuccessorNoticeResends.Inc()
		if before == 1 {
			// Once per notice: the metric shows that it keeps failing.
			c.log.Warn("successor notice not accepted by a notification channel yet; sending it again until one does",
				"incident", id, "operation", operation)
		}
	}
	return err
}

// noticeDropped reports whether operation's queued notice is not true any
// more. Each channel asks right before it sends, so the answer is read from
// the store then: a notice that another channel took is not waiting any more,
// and nothing else would mark it.
func (c *Controller) noticeDropped(ctx context.Context, kind notify.EventKind, id, operation, pool string) (bool, error) {
	if kind == notify.EventSuccessorKept {
		inc, err := c.store.GetIncident(ctx, id)
		if err != nil {
			return false, err
		}
		s := inc.Successor
		return s == nil || s.Operation != operation || s.Outcome != types.SuccessorHandedOver, nil
	}
	rows, err := c.decisionTrail(ctx, id)
	if err != nil {
		return false, err
	}
	reported := false
	for _, e := range rows {
		row, about := auditRow(e), e.Params["operation"]
		switch {
		case about == operation && row.Control(successorNoticeDroppedAction):
			return true, nil
		case about == operation && row.Control(poolSizeNotSetAction):
			reported = true
		case reported && row.Control(poolSizeSetAction) && e.Params["pool"] == pool:
			return true, nil
		}
	}
	return false, nil
}

// endSuccessorNotice records that operation's notice is no longer waiting.
func (c *Controller) endSuccessorNotice(ctx context.Context, id, operation, state, action, result string) error {
	return c.endNotice(ctx, id, operation, action, result, func(s *types.SuccessorRecord, now time.Time) bool {
		if s != nil && s.Operation != operation {
			// Another attempt started while the notice was being sent.
			return removeEarlierNotice(s, operation)
		}
		if !s.NoticePending() {
			return false
		}
		s.NoticeState, s.NoticeAt = state, &now
		return true
	})
}

// endEarlierNotice is endSuccessorNotice for a notice of an operation before
// the incident's last one: the audit keeps what became of it.
func (c *Controller) endEarlierNotice(ctx context.Context, id, operation, action, result string) error {
	return c.endNotice(ctx, id, operation, action, result, func(s *types.SuccessorRecord, _ time.Time) bool {
		return s != nil && removeEarlierNotice(s, operation)
	})
}

// removeEarlierNotice takes operation's notice off the ones that wait in s,
// and reports whether it was there.
func removeEarlierNotice(s *types.SuccessorRecord, operation string) bool {
	i := slices.IndexFunc(s.EarlierNotices, func(n types.EarlierNotice) bool { return n.Operation == operation })
	if i < 0 {
		return false
	}
	s.EarlierNotices = slices.Delete(s.EarlierNotices, i, i+1)
	return true
}

// endNotice saves what end does to the incident's record, with one audit row,
// unless end finds nothing to do.
func (c *Controller) endNotice(ctx context.Context, id, operation, action, result string, end func(*types.SuccessorRecord, time.Time) bool) error {
	err := c.store.WithTx(ctx, func(tx store.Tx) error {
		inc, err := tx.GetIncident(ctx, id)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		if !end(inc.Successor, now) {
			return nil
		}
		inc.UpdatedAt = now
		if err := tx.UpdateIncident(ctx, inc); err != nil {
			return err
		}
		return tx.AppendAudit(ctx, noticeEntry(inc, now, operation, action, result))
	})
	if err == nil {
		c.successorNotices.forget(id, operation)
	}
	return err
}

// noticeEntry is the audit row of what became of operation's notice.
func noticeEntry(inc *types.Incident, now time.Time, operation, action, result string) *types.AuditEntry {
	return &types.AuditEntry{
		IncidentID: inc.ID, Time: now, FromState: inc.State, ToState: inc.State, Actor: "system",
		Action: action, Result: result, DryRun: inc.DryRun, Params: map[string]string{"operation": operation},
	}
}
