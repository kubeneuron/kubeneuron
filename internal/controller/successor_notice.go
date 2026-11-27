// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A successor that an ended operation leaves running is billed, and when the
// incident has ended or gone on to another attempt no handover tells anyone
// about it. Such an operation ends with a notice, which is sent until a
// notification channel accepts it, with the pauses of an approval request.
// Whether it waits is durable (the store's successor_notice_pending); only
// when to send next lives in memory, so after a restart a waiting notice is
// sent on the first pass.
type successorNotices struct {
	mu    sync.Mutex
	slots map[string]*noticeSlot
}

type noticeSlot struct {
	operation string
	attempt   int
	at        time.Time
}

// due reports whether the notice of operation is to be sent now, and if so
// records the send and how many sends came before it in this process.
func (r *successorNotices) due(id, operation string, now time.Time) (bool, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.slots == nil {
		r.slots = map[string]*noticeSlot{}
	}
	s := r.slots[id]
	if s == nil || s.operation != operation {
		s = &noticeSlot{operation: operation}
		r.slots[id] = s
	} else if now.Before(s.at) {
		return false, 0
	}
	s.at = now.Add(jitter(approvalRedeliveryPauses[min(s.attempt, len(approvalRedeliveryPauses)-1)]))
	s.attempt++
	return true, s.attempt - 1
}

func (r *successorNotices) forget(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.slots, id)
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

// sweepSuccessorNotices sends each waiting notice that is due. It runs while
// automation is paused too: it changes nothing in the cluster, and the
// machine it is about is billed meanwhile.
func (c *Controller) sweepSuccessorNotices(ctx context.Context) {
	waiting, err := c.store.ListIncidents(ctx, store.IncidentFilter{SuccessorNotice: true})
	if err != nil {
		c.log.Error("listing successor notices failed", "err", err)
		return
	}
	for _, inc := range waiting {
		if err := c.sendSuccessorNotice(ctx, inc); err != nil {
			c.log.Warn("sending a successor notice failed; retrying", "incident", inc.ID, "err", err)
		}
	}
}

func (c *Controller) sendSuccessorNotice(ctx context.Context, inc *types.Incident) error {
	s := inc.Successor
	if !s.NoticePending() {
		return nil
	}
	if s.Outcome != types.SuccessorHandedOver {
		// An operator settled the operation before any channel took the
		// notice: they know of the machine.
		return c.endSuccessorNotice(ctx, inc.ID, s.Operation, types.SuccessorNoticeDropped, "successor-notice-dropped", "the operation was settled first")
	}
	if len(notify.Channels(c.notifier)) == 0 {
		return c.endSuccessorNotice(ctx, inc.ID, s.Operation, types.SuccessorNoticeSkipped, "successor-notice-skipped", "no notification channel")
	}
	due, before := c.successorNotices.due(inc.ID, s.Operation, time.Now())
	if !due {
		return nil
	}
	if before > 0 {
		metrics.SuccessorNoticeResends.Inc()
		if before == 1 {
			// Once per notice: the metric shows that it keeps failing.
			c.log.Warn("successor notice not accepted by a notification channel yet; sending it again until one does",
				"incident", inc.ID, "operation", s.Operation)
		}
	}
	id, operation := inc.ID, s.Operation
	var once sync.Once
	return notify.NotifyReported(ctx, c.notifier, notify.NotifyEvent{
		Kind: notify.EventSuccessorKept, Incident: inc, Message: s.Notice,
		Delivered: func(channel string) {
			once.Do(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := c.endSuccessorNotice(ctx, id, operation, types.SuccessorNoticeSent, "successor-notice-sent", channel); err != nil {
					// The notice is sent again: a duplicate is the cost,
					// not a lost notice.
					c.log.Warn("could not record that a successor notice was delivered", "incident", id, "channel", channel, "err", err)
				}
			})
		},
	})
}

// endSuccessorNotice records that operation's notice is no longer waiting.
func (c *Controller) endSuccessorNotice(ctx context.Context, id, operation, state, action, result string) error {
	err := c.store.WithTx(ctx, func(tx store.Tx) error {
		inc, err := tx.GetIncident(ctx, id)
		if err != nil {
			return err
		}
		s := inc.Successor
		if !s.NoticePending() || s.Operation != operation {
			return nil
		}
		now := time.Now().UTC()
		s.NoticeState, s.NoticeAt = state, &now
		inc.UpdatedAt = now
		if err := tx.UpdateIncident(ctx, inc); err != nil {
			return err
		}
		return tx.AppendAudit(ctx, &types.AuditEntry{
			IncidentID: id, Time: now, FromState: inc.State, ToState: inc.State, Actor: "system",
			Action: action, Result: result, DryRun: inc.DryRun, Params: map[string]string{"operation": operation},
		})
	})
	if err == nil {
		c.successorNotices.forget(id)
	}
	return err
}
