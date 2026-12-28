// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"maps"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/impact"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// An approval request that a configured channel has not accepted is sent to
// that channel again while its round waits for a decision. The pauses grow to
// a ceiling. The first is shorter than one item can take in a delivery queue
// (four tries of up to 10 s with their pauses, about 61 s), so a resend can
// come while the queue still tries the round; a channel that still holds the
// round in its queue does not queue it twice.
var approvalRedeliveryPauses = []time.Duration{time.Minute, 2 * time.Minute, 5 * time.Minute, 15 * time.Minute}

// approvalRedelivery is the in-memory schedule of those sends, by incident.
// Which channels accepted a round is durable (the store's approval_notified);
// only when to try next lives here, so after a restart a round some channel
// has not accepted is sent on the first pass.
type approvalRedelivery struct {
	mu    sync.Mutex
	slots map[string]*redeliverySlot
}

type redeliverySlot struct {
	epoch    int
	attempt  int
	at       time.Time
	deadline time.Time
	accepted map[string]bool
	// unsent are the channels whose queue had no room for the request. They
	// get it as soon as there is room, whatever the pause of the others.
	unsent map[string]bool
	// handed are the channels that took the request from this process and
	// have not refused it since.
	handed map[string]bool
	// before is what due changed last, for again.
	before struct {
		attempt int
		at      time.Time
		unsent  map[string]bool
	}
	// postponed: at the last check a queue had room, but the request could
	// not be built.
	postponed bool
	// holdChecked: the trail does not show the request as waiting to be sent.
	holdChecked bool
}

func jitter(d time.Duration) time.Duration {
	return d + time.Duration((rand.Float64()*0.2-0.1)*float64(d))
}

func (r *approvalRedelivery) slot(id string, epoch int, deadline time.Time) *redeliverySlot {
	if r.slots == nil {
		r.slots = map[string]*redeliverySlot{}
	}
	s := r.slots[id]
	if s == nil || s.epoch != epoch {
		s = &redeliverySlot{epoch: epoch, deadline: deadline, accepted: map[string]bool{}, unsent: map[string]bool{}, handed: map[string]bool{}}
		r.slots[id] = s
	}
	return s
}

// sent records the request of round epoch as just sent, so the next send is
// due only after the first pause.
func (r *approvalRedelivery) sent(id string, epoch int, deadline, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.slot(id, epoch, deadline).at = now.Add(jitter(approvalRedeliveryPauses[0]))
}

// again undoes what due just recorded, when that send could not be built, so
// the round is due on the next pass.
func (r *approvalRedelivery) again(id string, epoch int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s := r.slots[id]; s != nil && s.epoch == epoch {
		s.attempt, s.at = s.before.attempt, s.before.at
		maps.Copy(s.unsent, s.before.unsent)
		s.postponed = true
	}
}

func (r *approvalRedelivery) queueFull(id string, epoch int) func(string) {
	return func(channel string) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if s := r.slots[id]; s != nil && s.epoch == epoch {
			s.unsent[channel] = true
			delete(s.handed, channel)
		}
	}
}

// took is the callback for a channel that was handed the request of round
// epoch. A stopped queue and one that still holds the request do not call it.
func (r *approvalRedelivery) took(id string, epoch int) func(string) {
	return func(channel string) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if s := r.slots[id]; s != nil && s.epoch == epoch {
			s.handed[channel] = true
		}
	}
}

// queued reports whether a queue of want took the request, and whether it is
// in none because each was full. Neither is so for a request not offered yet.
// holdChecked: the trail is known not to show the second.
func (r *approvalRedelivery) queued(id string, epoch int, want []string) (taken, allFull, holdChecked bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.slots[id]
	if s == nil || s.epoch != epoch {
		return false, false, true // the store records no acceptance: no such hold
	}
	allFull = len(want) > 0 && !s.postponed
	for _, ch := range want {
		taken = taken || s.accepted[ch] || s.handed[ch]
		allFull = allFull && s.unsent[ch] && !s.accepted[ch]
	}
	return taken, allFull, s.holdChecked
}

func (r *approvalRedelivery) setHoldChecked(id string, epoch int, checked bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s := r.slots[id]; s != nil && s.epoch == epoch {
		s.holdChecked = checked
	}
}

func (r *approvalRedelivery) accept(id string, epoch int, channel string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s := r.slots[id]; s != nil && s.epoch == epoch {
		s.accepted[channel] = true
	}
}

// due returns the channels the round should be sent to now, out of want,
// and which resend this is; nil when nothing is due. stored are the channels
// the store recorded as having accepted. A round this process has no record
// of is due at once. A channel whose queue had no room for the request gets it
// once it is not in full any more, which moves no pause.
func (r *approvalRedelivery) due(id string, epoch int, deadline, now time.Time, want []string, stored, full map[string]bool) (map[string]bool, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for other, s := range r.slots {
		if !now.Before(s.deadline) {
			delete(r.slots, other)
		}
	}
	s := r.slot(id, epoch, deadline)
	s.postponed = false
	for ch := range stored {
		s.accepted[ch] = true
	}
	resend, first := !now.Before(s.at), false
	missing := false
	skip := maps.Clone(s.accepted)
	for _, ch := range want {
		switch {
		case s.accepted[ch]:
		case s.unsent[ch] && !full[ch]:
			first = true
		case s.unsent[ch] || !resend:
			skip[ch] = true
		default:
			missing = true
		}
	}
	if !missing && !first {
		return nil, 0
	}
	s.before.attempt, s.before.at, s.before.unsent = s.attempt, s.at, maps.Clone(s.unsent)
	for ch := range s.unsent {
		if !skip[ch] {
			delete(s.unsent, ch)
		}
	}
	if missing {
		s.attempt++
		s.at = now.Add(jitter(approvalRedeliveryPauses[min(s.attempt, len(approvalRedeliveryPauses)-1)]))
	}
	return skip, s.attempt
}

// approvalDelivered returns the callback a channel calls once it accepted the
// request of round epoch. It runs on the channel's delivery goroutine.
func (c *Controller) approvalDelivered(id string, epoch int) func(string) {
	marker, ok := c.store.(store.ApprovalNotificationStore)
	if !ok {
		return nil
	}
	return func(channel string) {
		c.approvalRetry.accept(id, epoch, channel)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := marker.MarkApprovalNotified(ctx, id, epoch, channel); err != nil {
			// The channel gets the request again after this process
			// restarts; a duplicate request is the cost, not a lost one.
			c.log.Warn("could not record that an approval request was delivered",
				"incident", id, "round", epoch, "channel", channel, "err", err)
		}
	}
}

// approvalSendHold is the hold of a round whose request no channel has,
// because the queue of each was full.
const approvalSendHold = "At the check that recorded this hold, the approval request for this step was not in a notification queue: no channel's queue had room for it. KubeNeuron checks again when it next reaches this request."

// The audit rows that end that hold: a queue took the request, or no channel
// is configured any more.
const (
	approvalQueuedAction    = "approval-request-queued"
	approvalNoChannelAction = "approval-request-no-channel"
)

// redeliverApprovalRequest sends the request of the incident's current round
// again where it is due, and shows a request that no queue had room for as a
// hold. It is called only for a round that is still undecided and not
// expired.
func (c *Controller) redeliverApprovalRequest(ctx context.Context, inc *types.Incident, deadline time.Time) {
	if inc.ApprovalEpoch <= 0 {
		return
	}
	c.resendApprovalRequest(ctx, inc, deadline)
	id, epoch := inc.ID, inc.ApprovalEpoch
	channels := notify.Channels(c.notifier)
	taken, allFull, checked := c.approvalRetry.queued(id, epoch, channels)
	switch {
	case allFull:
		c.approvalRetry.setHoldChecked(id, epoch, false)
		if c.holds.met(id) == nil {
			c.holds.note(id, heldNote{text: approvalSendHold})
		}
	case (taken || len(channels) == 0) && !checked:
		action, result := approvalQueuedAction, "the approval request was placed in a notification queue; this entry does not say that it was delivered"
		if len(channels) == 0 {
			action, result = approvalNoChannelAction, "no notification channel is configured, so the approval request does not wait for room in a notification queue"
		}
		if err := c.endApprovalSendHold(ctx, inc, action, result); err != nil {
			c.log.Warn("could not record that an approval request no longer waits for a notification queue; a later pass tries again",
				"incident", id, "round", epoch, "err", err)
			return
		}
		c.approvalRetry.setHoldChecked(id, epoch, true)
	}
}

// endApprovalSendHold ends approvalSendHold when inc's trail still shows it.
// An earlier process or round can have written it.
func (c *Controller) endApprovalSendHold(ctx context.Context, inc *types.Incident, action, result string) error {
	trail, err := c.decisionTrail(ctx, inc.ID)
	if err != nil {
		return err
	}
	if held := types.CurrentHold(trail); held == nil || held.Result != approvalSendHold {
		return nil
	}
	return c.store.AppendAudit(ctx, &types.AuditEntry{
		IncidentID: inc.ID, Time: time.Now(), FromState: inc.State, ToState: inc.State,
		Actor: "system", Action: action, Result: result, DryRun: inc.DryRun,
	})
}

// resendApprovalRequest sends the request to the configured channels that have
// not accepted it, when the next send is due, and to those whose queue was
// full, once it has room.
func (c *Controller) resendApprovalRequest(ctx context.Context, inc *types.Incident, deadline time.Time) {
	delivered := c.approvalDelivered(inc.ID, inc.ApprovalEpoch)
	if delivered == nil {
		return
	}
	skip, attempt := c.approvalRetry.due(inc.ID, inc.ApprovalEpoch, deadline, time.Now(), notify.Channels(c.notifier), inc.ApprovalNotified.Accepted(inc.ApprovalEpoch), notify.ApprovalQueuesFull(c.notifier))
	if skip == nil {
		return
	}
	request, err := c.store.GetApprovalRequest(ctx, inc.ID, inc.ApprovalEpoch)
	if err != nil {
		c.approvalRetry.again(inc.ID, inc.ApprovalEpoch)
		c.log.Warn("approval request resend postponed: could not read the round's request",
			"incident", inc.ID, "round", inc.ApprovalEpoch, "err", err)
		return
	}
	if request.StepName == "" {
		return
	}
	// The request carries the round's stored preview, so the digest in its
	// approve command is the one this round binds to; nothing is recomputed.
	// A round without a stored preview is sent without one, as at the park;
	// a preview that cannot be read postpones the resend rather than send a
	// request that differs from the round's first.
	var ac notify.ApprovalContext
	if previews, ok := c.impactStore(); ok {
		rec, err := previews.LatestImpactPreview(ctx, inc.ID, inc.ApprovalEpoch)
		var p impact.Preview
		if err == nil {
			p, err = impact.Parse(rec)
		}
		switch {
		case err == nil:
			ac = approvalContext(&p)
		case !errors.Is(err, store.ErrNotFound):
			c.approvalRetry.again(inc.ID, inc.ApprovalEpoch)
			c.log.Warn("approval request resend postponed: could not read the round's impact preview",
				"incident", inc.ID, "round", inc.ApprovalEpoch, "err", err)
			return
		}
	}
	ac.Deadline = deadline
	ac.Delivered = delivered
	ac.Skip = skip
	ac.QueueFull = c.approvalRetry.queueFull(inc.ID, inc.ApprovalEpoch)
	took := c.approvalRetry.took(inc.ID, inc.ApprovalEpoch)
	ac.Sent = func(channel string) {
		took(channel)
		metrics.ApprovalRequestRedeliveries.Inc()
		c.log.Warn("approval request not accepted by a notification channel yet; sending it again",
			"incident", inc.ID, "round", inc.ApprovalEpoch, "step", request.StepName, "channel", channel, "resend", attempt)
	}
	if err := notify.RequestApprovalWithContext(ctx, c.notifier, c.noticeIncident(ctx, inc), request.StepName, ac); err != nil {
		c.log.Warn("approval request resend failed", "incident", inc.ID, "round", inc.ApprovalEpoch, "err", err)
	}
}
