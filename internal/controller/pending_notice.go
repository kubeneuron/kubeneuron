// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A stored notice waits for one channel to accept it, unless it expires
// or becomes ineligible. Only the retry schedule lives in memory, so
// after a restart a waiting notice is due on the first pass. A notice
// waits behind earlier rows of the incident. Once one channel accepts a
// notice, other channels can still be working on it. A lost reply can
// cause another delivery.
var pendingNoticePauses = []time.Duration{2 * time.Minute, 5 * time.Minute, 15 * time.Minute}

// pendingNoticeKey carries, from the caller that will send a notice to the
// transition that reports its change, the notice to store in that
// transition's transaction.
type pendingNoticeKey struct{}

type storedNotice struct {
	ev         notify.NotifyEvent
	incidentID string
	to         types.IncidentState
	// id is the stored row, set once the transition commits; 0 when the
	// store keeps no notices.
	id       int64
	storeErr error
	// key is the stored row's key, for a notice of a remove-first
	// hand-over, whose record says where the notice stands.
	key string
}

// withNotice returns ctx carrying ev, to be stored by the transition of
// inc to to. The caller sends it with sendNotice once that transition
// commits.
func withNotice(ctx context.Context, inc *types.Incident, to types.IncidentState, ev notify.NotifyEvent) (context.Context, *storedNotice) {
	n := &storedNotice{ev: ev, incidentID: inc.ID, to: to}
	return context.WithValue(ctx, pendingNoticeKey{}, n), n
}

// takeNotice returns the notice the transition of inc to to stores, if the
// caller attached one for that transition.
func takeNotice(ctx context.Context, inc *types.Incident, to types.IncidentState) *storedNotice {
	n, ok := ctx.Value(pendingNoticeKey{}).(*storedNotice)
	if !ok || n.id != 0 || n.incidentID != inc.ID || n.to != to {
		return nil
	}
	return n
}

// row is the stored form of n for inc, which the transaction has just
// written at its new version.
func (n *storedNotice) row(inc *types.Incident) *store.PendingNotice {
	return &store.PendingNotice{
		Kind: string(n.ev.Kind), IncidentID: inc.ID, Node: inc.Target.Node, State: n.to,
		DedupKey: fmt.Sprintf("%s/%s/%d", inc.ID, n.ev.Kind, inc.Version),
		Message:  n.ev.Message,
	}
}

// A conflicting insert leaves delivery to the existing row. Zero is
// reserved for notices without a stored copy, which need a direct send.
const noticeAlreadyWaiting int64 = -1

// addNotice stores n, if the store keeps notices, in tx. It returns the
// row's ID, noticeAlreadyWaiting on conflict or zero without storage.
func (c *Controller) addNotice(ctx context.Context, tx store.Tx, p *store.PendingNotice) (int64, error) {
	if _, ok := c.store.(store.PendingNoticeStore); !ok {
		return 0, nil
	}
	added, err := tx.AddPendingNotice(ctx, p)
	if err != nil {
		return 0, err
	}
	if !added {
		return noticeAlreadyWaiting, nil
	}
	return p.ID, nil
}

// addNoticeAlone stores ev on its own, for a notice that no transaction of
// its incident writes, and returns the ID to send it by.
func (c *Controller) addNoticeAlone(ctx context.Context, inc *types.Incident, label string, ev notify.NotifyEvent) *storedNotice {
	n := &storedNotice{ev: ev, incidentID: inc.ID, to: inc.State}
	ps, ok := c.store.(store.PendingNoticeStore)
	if !ok {
		return n
	}
	p := &store.PendingNotice{
		Kind: string(ev.Kind), IncidentID: inc.ID, Node: inc.Target.Node, State: inc.State,
		DedupKey: fmt.Sprintf("%s/%s/%s", inc.ID, ev.Kind, label),
		Message:  ev.Message,
	}
	added, err := ps.AddPendingNotice(ctx, p)
	if err != nil {
		// A best-effort send is safe only if no earlier row waits.
		older, readErr := ps.OlderPendingNotice(ctx, inc.ID, math.MaxInt64)
		if readErr != nil || older {
			n.storeErr = errors.Join(err, readErr)
			return n
		}
		c.log.Warn("could not store an incident notice; sending it once", "incident", inc.ID, "kind", ev.Kind, "err", err)
		return n
	}
	if !added {
		n.id = noticeAlreadyWaiting
	} else {
		n.id = p.ID
	}
	return n
}

// sendNotice sends n, stored or not. A stored notice waits for the sweep
// while an older notice of its incident waits.
func (c *Controller) sendNotice(ctx context.Context, n *storedNotice) error {
	ps, ok := c.store.(store.PendingNoticeStore)
	if n.storeErr != nil {
		return n.storeErr
	}
	if n.id == noticeAlreadyWaiting {
		return nil
	}
	if n.id == 0 || !ok {
		return c.notify(ctx, c.checkedInQueue(n.ev, n.incidentID, n.key))
	}
	older, err := ps.OlderPendingNotice(ctx, n.incidentID, n.id)
	if err != nil {
		c.log.Warn("could not read the incident's waiting notices; the next pass sends this one", "incident", n.incidentID, "kind", n.ev.Kind, "err", err)
		return nil
	}
	if older {
		return nil
	}
	return c.deliverNotice(ctx, ps, n.id, n.key, n.incidentID, func() notify.NotifyEvent { return n.ev })
}

// pendingNoticeSchedule is when each waiting notice is to be sent next, by
// row.
type pendingNoticeSchedule struct {
	mu    sync.Mutex
	slots map[int64]*noticeSlot
}

// due reports whether row id is to be sent now, and if so records the send
// and how many sends came before it in this process.
func (r *pendingNoticeSchedule) due(id int64, now time.Time) (bool, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.slots == nil {
		r.slots = map[int64]*noticeSlot{}
	}
	s := r.slots[id]
	if s == nil {
		s = &noticeSlot{}
		r.slots[id] = s
	} else if now.Before(s.at) {
		return false, 0
	}
	s.at = now.Add(jitter(pendingNoticePauses[min(s.attempt, len(pendingNoticePauses)-1)]))
	s.attempt++
	return true, s.attempt - 1
}

func (r *pendingNoticeSchedule) forget(id int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.slots, id)
}

// again makes row id due at once, undoing the send that due just recorded.
func (r *pendingNoticeSchedule) again(id int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s := r.slots[id]; s != nil {
		s.attempt--
		s.at = time.Time{}
	}
}

// known returns the rows with a recorded send.
func (r *pendingNoticeSchedule) known() []int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Collect(maps.Keys(r.slots))
}

// deliverNotice sends row id, if due, and deletes it when a channel accepts
// it. With no channel but the log, the row is deleted once the log has it.
// The sender of a notice and the sweep can both come here with the same row,
// read or written before the other one sent and deleted it, so the row is read
// again once due has recorded this send: from then on, and until the pause is
// over, no one else in this process sends it.
// event builds the notice only when it is sent, so a pass with nothing due
// reads no incident.
func (c *Controller) deliverNotice(ctx context.Context, ps store.PendingNoticeStore, id int64, key, incident string, event func() notify.NotifyEvent) error {
	due, before := c.pendingNotices.due(id, time.Now())
	if !due {
		return nil
	}
	waits, err := ps.PendingNoticeWaits(ctx, id)
	if err != nil {
		c.pendingNotices.again(id)
		c.log.Warn("could not read whether an incident notice still waits; the next pass sends it if it does", "incident", incident, "err", err)
		return nil
	}
	if !waits {
		c.pendingNotices.forget(id)
		return nil
	}
	ev := event()
	if len(notify.Channels(c.notifier)) == 0 {
		err := c.notify(ctx, ev)
		c.dropNotice(ps, id, key, incident, ev.Kind, "")
		// If the row could not be deleted, the next pass logs it again.
		c.pendingNotices.again(id)
		return err
	}
	if before == 1 {
		// Once per notice.
		c.log.Warn("incident notice not accepted by a notification channel yet; sending it again until one does",
			"incident", incident, "kind", ev.Kind)
	}
	// Start this callback's continuation only after offering the current
	// notice to every channel. A concurrent sender can already see the
	// row gone after the first acceptance.
	var (
		once     sync.Once
		mu       sync.Mutex
		returned bool
		next     bool
	)
	ev = c.checkedInQueue(ev, incident, key)
	ev.QueueKey = fmt.Sprintf("row/%d", id)
	ev.Delivered = func(channel string) {
		once.Do(func() {
			c.dropNotice(ps, id, key, incident, ev.Kind, channel)
			mu.Lock()
			if !returned {
				next = true
				mu.Unlock()
				return
			}
			mu.Unlock()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			c.sendIncidentNotices(ctx, ps, incident)
		})
	}
	err = notify.NotifyReported(ctx, c.notifier, ev)
	mu.Lock()
	returned = true
	sendNext := next
	mu.Unlock()
	if sendNext {
		c.sendIncidentNotices(ctx, ps, incident)
	}
	return err
}

// dropNotice deletes row id, once the record of a remove-first hand-over
// says how its notice went. When either fails the notice is sent again: a
// duplicate is the cost, not a lost notice.
func (c *Controller) dropNotice(ps store.PendingNoticeStore, id int64, key, incident string, kind notify.EventKind, channel string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if kind == notify.EventRemoveFirstHandover {
		state, result := types.SuccessorNoticeSent, channel
		if channel == "" {
			state, result = types.SuccessorNoticeSkipped, "no notification channel"
		}
		if err := c.endRemoveFirstNotice(ctx, incident, key, state, result); err != nil {
			c.log.Warn("could not record that a hand-over notice was sent", "incident", incident, "channel", channel, "err", err)
			return
		}
	}
	if err := ps.DeletePendingNotice(ctx, id); err != nil {
		c.log.Warn("could not record that an incident notice was sent", "incident", incident, "kind", kind, "channel", channel, "err", err)
		return
	}
	c.pendingNotices.forget(id)
}

// sweepPendingNotices sends the waiting notices that are due, each after the
// older ones of its incident. It runs while automation is paused too: it changes
// nothing in the cluster.
func (c *Controller) sweepPendingNotices(ctx context.Context) {
	ps, ok := c.store.(store.PendingNoticeStore)
	if !ok {
		return
	}
	c.sendWaitingNotices(ctx, ps, "", true)
}

// sendIncidentNotices sends the oldest waiting notice of incident, if due,
// by the same rules as the sweep.
func (c *Controller) sendIncidentNotices(ctx context.Context, ps store.PendingNoticeStore, incident string) {
	c.sendWaitingNotices(ctx, ps, incident, false)
}

// sendWaitingNotices goes through the waiting notices, oldest first, and
// drops those older than the events retention window. An incident's later
// notices wait while an older one is sent, or cannot be checked or dropped.
func (c *Controller) sendWaitingNotices(ctx context.Context, ps store.PendingNoticeStore, only string, sweep bool) {
	// Read before the list: a notice stored and sent after the list is not
	// in it, and is not to be sent again while a channel still tries it.
	known := c.pendingNotices.known()
	waiting, err := ps.ListPendingNotices(ctx)
	if err != nil {
		c.log.Error("listing waiting incident notices failed", "err", err)
		return
	}
	window := c.StoreRetention(ctx).Events
	ids := make(map[int64]bool, len(waiting))
	first := map[string]bool{}
	for _, p := range waiting {
		ids[p.ID] = true
		if only != "" && p.IncidentID != only {
			continue
		}
		if first[p.IncidentID] {
			continue
		}
		event, gone, err := c.waitingNotice(ctx, ps, p, window)
		if gone {
			c.pendingNotices.forget(p.ID)
			continue
		}
		first[p.IncidentID] = true
		if err != nil {
			c.log.Error("checking a waiting incident notice failed; it and the incident's later notices wait for the next pass",
				"incident", p.IncidentID, "kind", p.Kind, "err", err)
			continue
		}
		if err := c.deliverNotice(ctx, ps, p.ID, p.DedupKey, p.IncidentID, event); err != nil {
			c.log.Warn("sending a waiting incident notice failed; retrying", "incident", p.IncidentID, "kind", p.Kind, "err", err)
		}
	}
	if sweep {
		for _, id := range known {
			if !ids[id] {
				c.pendingNotices.forget(id)
			}
		}
	}
}

// waitingNotice returns what builds the notice of row p, or gone when it has
// dropped the row: the row is older than window, or it is a hand-over that no
// longer waits for an operator. A hand-over's notice is built from the same
// read of its incident that showed it still waits, so its text never goes out
// with another replacement's operation.
func (c *Controller) waitingNotice(ctx context.Context, ps store.PendingNoticeStore, p *store.PendingNotice, window time.Duration) (event func() notify.NotifyEvent, gone bool, err error) {
	handover := p.Kind == string(notify.EventRemoveFirstHandover)
	expired := window > 0 && time.Since(p.CreatedAt) > window
	event = func() notify.NotifyEvent {
		inc, err := c.store.GetIncident(ctx, p.IncidentID)
		if err != nil {
			inc = &types.Incident{ID: p.IncidentID, Target: types.Target{Node: p.Node}}
		}
		return waitingEvent(p, inc)
	}
	if handover && !expired {
		inc, err := c.store.GetIncident(ctx, p.IncidentID)
		if err != nil {
			return nil, false, err
		}
		if !removeFirstHandoverWaits(inc, p.DedupKey) {
			if err := c.endRemoveFirstNotice(ctx, p.IncidentID, p.DedupKey, types.SuccessorNoticeDropped, "the operation was settled first"); err != nil {
				return nil, false, err
			}
			if err := ps.DeletePendingNotice(ctx, p.ID); err != nil {
				return nil, false, err
			}
			c.log.Info("dropped a waiting hand-over notice: the incident no longer records that replacement as left for an operator", "incident", p.IncidentID)
			return nil, true, nil
		}
		// The record can say so while the row is still there: deleting the
		// row failed, and the window has been made longer since.
		expired = inc.RemoveFirst.NoticeState == types.RemoveFirstNoticeExpired
		event = func() notify.NotifyEvent { return waitingEvent(p, inc) }
	}
	if !expired {
		return event, false, nil
	}
	if handover {
		if err := c.endRemoveFirstNotice(ctx, p.IncidentID, p.DedupKey, types.RemoveFirstNoticeExpired, "no notification channel accepted it in time"); err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, false, err
		}
	}
	if err := ps.DeletePendingNotice(ctx, p.ID); err != nil {
		return nil, false, err
	}
	c.log.Warn("dropped an incident notice that no notification channel accepted within the events retention window",
		"incident", p.IncidentID, "kind", p.Kind, "created", p.CreatedAt.UTC().Format(time.RFC3339))
	return nil, true, nil
}

// waitingEvent is the notice of row p about inc, in the state the notice was
// written in.
func waitingEvent(p *store.PendingNotice, inc *types.Incident) notify.NotifyEvent {
	if p.State != "" {
		inc.State = p.State
	}
	return notify.NotifyEvent{Kind: notify.EventKind(p.Kind), Incident: inc, Message: p.Message}
}
