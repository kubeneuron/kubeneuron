// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"context"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const (
	asyncQueueSize   = 256
	asyncSendTimeout = 10 * time.Second
	// Delivery retries: 4 attempts of up to asyncSendTimeout each, with 1s,
	// 4s and 16s backoff between them, so one item can take ~61s. A
	// transient notifier blip is absorbed; a real outage dead-letters the
	// item to the log with a metric and moves on — the audit trail, not the
	// notification channel, is the system of record.
	asyncMaxAttempts   = 4
	asyncFirstBackoff  = time.Second
	asyncBackoffFactor = 4
)

// Async decouples notification delivery from the caller: Notify and
// RequestApproval enqueue and return immediately, and a single worker
// delivers in order. A slow or down notifier (Slack outage) can then never
// stall signal ingestion or the reconcile walk. What the queue has no room for
// (see limit) is dropped with a counted log line — the audit trail, not Slack,
// is the system of record — except a notice that waits in the store.
type Async struct {
	// Channel names this channel in delivery reports (slack, webhook,
	// pagerduty).
	Channel string
	// Drops, when set, counts what this channel loses, next to the metric.
	Drops *Drops
	inner Notifier
	log   *slog.Logger
	queue chan asyncItem
	// pending holds approval rounds and durable notices from enqueue through
	// the last attempt and its callback, independently for each channel.
	mu      sync.Mutex
	pending map[string]bool
	stopped bool
	// sleep is time.Sleep in production; tests inject a recorder. It must
	// remain interruptible by ctx in the worker loop.
	sleep func(ctx context.Context, d time.Duration)
}

type asyncItem struct {
	key      string
	event    *NotifyEvent
	incident *incidentApproval
}

type incidentApproval struct {
	incident *types.Incident
	stepName string
	context  ApprovalContext
}

// NewAsync wraps inner; Start must be called to begin delivery.
func NewAsync(inner Notifier, log *slog.Logger) *Async {
	return &Async{
		inner: inner, log: log, queue: make(chan asyncItem, asyncQueueSize), pending: map[string]bool{},
		sleep: func(ctx context.Context, d time.Duration) {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
			case <-t.C:
			}
		},
	}
}

// Start runs the delivery worker until ctx is done.
func (a *Async) Start(ctx context.Context) {
	go func() {
		defer a.stop()
		for ctx.Err() == nil {
			select {
			case <-ctx.Done():
				return
			case item := <-a.queue:
				a.deliver(ctx, item)
			}
		}
	}()
}

// deliver attempts one queued item with bounded retries. Retrying blocks
// the in-order queue on purpose: during a notifier outage the queue fills,
// new items are dropped with a metric, and this worker keeps the channel's
// ordering guarantees instead of reordering around failures.
func (a *Async) deliver(ctx context.Context, item asyncItem) {
	if item.key != "" {
		defer a.release(item.key)
	}
	var err error
	accepted := false
	if item.event != nil && item.event.directDone != nil {
		defer func() { item.event.directDone(ctx, accepted && ctx.Err() == nil, err) }()
	}
	parent := context.Background()
	if item.event != nil && (item.key != "" || item.event.directDone != nil) {
		// The next worker can recover a durable notice. A direct alert
		// is offered again if its condition still holds.
		parent = ctx
	}
	backoff := asyncFirstBackoff
	for attempt := 1; attempt <= asyncMaxAttempts; attempt++ {
		if parent.Err() != nil {
			return
		}
		sendCtx, cancel := context.WithTimeout(parent, asyncSendTimeout)
		if item.event != nil {
			ev := *item.event
			ev.QueueKey = ""
			ev.directDone, ev.offer = nil, nil
			ev.Delivered = nil // reported below, once, after the attempt that succeeded
			ev.Dropped = nil
			dropped := false
			if item.event.Dropped != nil {
				dropped, err = item.event.Dropped(sendCtx)
			}
			if dropped {
				cancel()
				a.log.Info("queued notification dropped before it was sent", "channel", a.ChannelName(), "kind", ev.Kind, "incident", incidentID(ev.Incident))
				return
			}
			if item.event.Dropped == nil || err == nil {
				err = a.inner.Notify(sendCtx, ev)
			}
		} else if item.incident != nil {
			ac := item.incident.context
			ac.Delivered = nil               // reported below, once, after the attempt that succeeded
			ac.Sent, ac.QueueFull = nil, nil // reported when offered
			err = RequestApprovalWithContext(sendCtx, a.inner, item.incident.incident, item.incident.stepName, ac)
		}
		cancel()
		if err == nil {
			accepted = true
			if item.event != nil && item.event.Delivered != nil {
				item.event.Delivered(a.ChannelName())
			}
			if item.incident != nil && item.incident.context.Delivered != nil {
				item.incident.context.Delivered(a.ChannelName())
			}
			return
		}
		// The bundled notifiers already redact; an inner notifier written
		// elsewhere may not, and this line repeats on every retry.
		err = RedactError(err)
		if attempt == asyncMaxAttempts || ctx.Err() != nil {
			break
		}
		a.log.Warn("notification delivery failed; retrying",
			"channel", a.ChannelName(), "attempt", attempt, "backoff", backoff, "err", err)
		a.sleep(ctx, backoff)
		backoff *= asyncBackoffFactor
	}
	// Dead letter: the full payload lands in the log stream so an operator
	// can replay it by hand; the metric drives the alert.
	metrics.NotificationsDropped.WithLabelValues("dead_letter").Inc()
	a.Drops.deadLetterOn(a.ChannelName(), item.incident != nil)
	if item.event != nil {
		a.log.Error("notification dead-lettered after retries",
			"channel", a.ChannelName(), "kind", item.event.Kind, "incident", incidentID(item.event.Incident),
			"message", item.event.Message, "err", err)
		return
	}
	a.log.Error("approval request dead-lettered after retries",
		"channel", a.ChannelName(), "incident", incidentID(item.incident.incident),
		"step", item.incident.stepName, "err", err)
}

// Notify implements Notifier: enqueue and return. The incident is deep-copied
// before it crosses into the delivery goroutine — the reconcile loop keeps
// mutating its own copy (StepIndex, State) after this call returns.
func (a *Async) Notify(ctx context.Context, ev NotifyEvent) error {
	ev.Incident = ev.Incident.Clone()
	got := a.enqueue(asyncItem{key: ev.QueueKey, event: &ev})
	switch {
	case ev.offer == nil:
		if got == itemRefused {
			a.eventLost(ev)
		}
	case got == itemRefused:
		ev.offer.full = append(ev.offer.full, a)
	case got == itemQueued, got == itemHeld:
		ev.offer.taken = true
	}
	if got != itemQueued && ev.directDone != nil {
		ev.directDone(ctx, false, nil)
	}
	return nil
}

func (a *Async) eventLost(ev NotifyEvent) {
	metrics.NotificationsDropped.WithLabelValues("event").Inc()
	a.Drops.queueFullOn(a.ChannelName(), false)
	a.log.Warn("no room in the notification queue for this kind of message, dropping", "channel", a.ChannelName(), "kind", ev.Kind, "incident", incidentID(ev.Incident))
}

// RequestApproval implements Notifier: enqueue and return. The incident is
// deep-copied for the same reason as in Notify.
func (a *Async) RequestApproval(ctx context.Context, inc *types.Incident, stepName string) error {
	return a.RequestApprovalWithContext(ctx, inc, stepName, ApprovalContext{})
}

var _ ContextualNotifier = (*Async)(nil)

func roundKey(inc *types.Incident) string {
	if inc == nil {
		return ""
	}
	return "approval/" + inc.ID + "#" + strconv.Itoa(inc.ApprovalEpoch)
}

// admission is what enqueue did with an item.
type admission int

const (
	itemQueued  admission = iota
	itemHeld              // the queue has an item with its key already
	itemRefused           // no room for its kind
	itemStopped           // the worker has ended: neither queued nor lost to a full queue
)

// enqueue reserves the key only for items actually put on this worker's
// queue. A duplicate is neither a fresh submission nor a queue overflow.
func (a *Async) enqueue(item asyncItem) admission {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.stopped {
		return itemStopped
	}
	if a.pending[item.key] {
		return itemHeld
	}
	// Only the worker takes items out, and only this lock lets one in, so the
	// send below cannot block.
	if len(a.queue) >= item.limit() {
		return itemRefused
	}
	a.queue <- item
	if item.key != "" {
		a.pending[item.key] = true
	}
	return itemQueued
}

func (a *Async) release(key string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.pending, key)
}

// stop drops the remaining copies without acknowledging them. No submitter
// can leave a new claim behind after the worker exits.
func (a *Async) stop() {
	a.mu.Lock()
	a.stopped = true
	clear(a.pending)
	a.mu.Unlock()
	// No new item can enter. Report failures outside the lock.
	for len(a.queue) > 0 {
		if item := <-a.queue; item.event != nil && item.event.directDone != nil {
			item.event.directDone(context.Background(), false, nil)
		}
	}
}

// ChannelName implements NamedChannel.
func (a *Async) ChannelName() string {
	if a.Channel != "" {
		return a.Channel
	}
	return channelName(a.inner)
}

// reportsDelivery marks Async as reporting the delivery of an event or an
// approval request after its own attempts, not when it is queued.
func (a *Async) reportsDelivery() {}

// RequestApprovalWithContext implements ContextualNotifier: the context rides
// along in the queue item.
func (a *Async) RequestApprovalWithContext(_ context.Context, inc *types.Incident, stepName string, ac ApprovalContext) error {
	got := a.enqueue(asyncItem{key: roundKey(inc), incident: &incidentApproval{incident: inc.Clone(), stepName: stepName, context: ac}})
	if got == itemQueued && ac.Sent != nil {
		ac.Sent(a.ChannelName())
	}
	if got == itemRefused {
		metrics.NotificationsDropped.WithLabelValues("approval_request").Inc()
		a.Drops.queueFullOn(a.ChannelName(), true)
		a.log.Warn("notification queue full, dropping approval request", "channel", a.ChannelName(), "incident", incidentID(inc))
		if ac.QueueFull != nil {
			ac.QueueFull(a.ChannelName())
		}
	}
	return nil
}

func incidentID(inc *types.Incident) string {
	if inc == nil {
		return "<none>"
	}
	return inc.ID
}
