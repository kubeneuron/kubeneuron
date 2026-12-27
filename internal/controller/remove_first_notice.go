// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// removeFirstOperationParam names, on the audit entry that moves an incident
// to NEEDS_HUMAN, the remove-first operation the move hands over.
const removeFirstOperationParam = "operation"

type removeFirstPreparationKey struct{}

type removeFirstPreparation struct {
	note string
	sent bool
	err  error
}

// prepareRemoveFirstHandover collects the audit and notice data before the
// provider check. Keep it only for this decision, including any settlement
// it needs. A failed notice lookup matters only for a hand-over.
func (c *Controller) prepareRemoveFirstHandover(ctx context.Context, inc *types.Incident) context.Context {
	if ctx.Value(removeFirstPreparationKey{}) != nil {
		return ctx
	}
	if !inc.State.Halted() {
		ctx = c.withDecisionNodeContext(ctx, inc.Target.Node)
	}
	note := c.removingSignalNote(ctx, inc)
	sent, err := c.removeFirstHandoverSent(ctx, inc)
	return context.WithValue(ctx, removeFirstPreparationKey{}, removeFirstPreparation{note, sent, err})
}

// tellRemoveFirstHandover tells an operator about h, the hand-over of inc's
// open remove-first replacement. An incident that has not ended moves to
// NEEDS_HUMAN, and that move's notice says it. One that has ended, as one
// superseded or expired while its removal was open, keeps its state: the
// returned notice is then to be stored with the end of the record, by
// endRemoveFirstHandedOver. The notice is nil when the operator was told.
func (c *Controller) tellRemoveFirstHandover(ctx context.Context, inc *types.Incident, h handover) (*storedNotice, error) {
	ctx = c.prepareRemoveFirstHandover(ctx, inc)
	prep := ctx.Value(removeFirstPreparationKey{}).(removeFirstPreparation)
	if prep.err != nil || prep.sent {
		return nil, prep.err
	}
	return c.sendRemoveFirstHandover(ctx, inc, h.withSignalNote(prep.note))
}

// removeFirstHandoverSent checks whether a move to NEEDS_HUMAN already
// handed this operation to an operator.
func (c *Controller) removeFirstHandoverSent(ctx context.Context, inc *types.Incident) (bool, error) {
	if !inc.State.Halted() {
		return false, nil
	}
	// A controller that stopped between the move to NEEDS_HUMAN and the end
	// of the record, or a channel that refused the notice, leaves the record
	// open for the next turn, which must not tell the operator again.
	trail, err := c.decisionTrail(ctx, inc.ID)
	if err != nil {
		return false, fmt.Errorf("reading whether the hand-over was sent: %w", err)
	}
	for _, e := range trail {
		if e.ToState == types.StateNeedsHuman && e.FromState != types.StateNeedsHuman && e.Params[removeFirstOperationParam] == inc.RemoveFirst.Operation {
			return true, nil
		}
	}
	return false, nil
}

// sendRemoveFirstHandover moves the incident or prepares the notice for an
// ended one. The caller has checked that this hand-over is still needed.
func (c *Controller) sendRemoveFirstHandover(ctx context.Context, inc *types.Incident, h handover) (*storedNotice, error) {
	operation := inc.RemoveFirst.Operation
	if !inc.State.Halted() {
		h.auditParams = map[string]string{removeFirstOperationParam: operation}
		written, err := c.tryQuarantine(ctx, inc, h, false)
		if !written && err == nil {
			return nil, errHandoverUnsaved
		}
		return nil, err
	}
	h = c.withRemovingSignals(ctx, inc, h)
	return &storedNotice{
		ev:         notify.NotifyEvent{Kind: notify.EventRemoveFirstHandover, Incident: inc, Message: endedHandoverNotice(inc, h)},
		incidentID: inc.ID, to: inc.State,
	}, nil
}

// endRemoveFirstHandedOver ends inc's record for an operator with reason,
// stores notice, when there is one, with it, and sends the notice.
func (c *Controller) endRemoveFirstHandedOver(ctx context.Context, inc *types.Incident, reason string, notice *storedNotice) error {
	wasOpen := inc.RemoveFirst.Open()
	if err := c.endRemoveFirstNoticed(ctx, inc, types.RemoveFirstNeedsOperator, reason, notice); err != nil {
		return err
	}
	if notice == nil || !wasOpen {
		return nil
	}
	if err := c.sendNotice(ctx, notice); err != nil {
		// The record has ended, so no pass comes back to it: a stored
		// notice is sent again by its own sweep.
		c.log.Warn("sending the hand-over notice of an ended incident failed", "incident", inc.ID, "stored", notice.id != 0, "err", err)
	}
	return nil
}

// endedHandoverNotice is the text of h for an incident that has ended. It
// says the incident's state first: h is about its replacement.
func endedHandoverNotice(inc *types.Incident, h handover) string {
	state := fmt.Sprintf("Incident %s ended as %s.", inc.ID, inc.State)
	if inc.State == types.StateNeedsHuman {
		state = fmt.Sprintf("Incident %s waits for an operator.", inc.ID)
	}
	return state + " " + h.message()
}

// removeFirstNoticeRow is the stored hand-over notice of inc's current
// remove-first record. Its key names the operation, so a later attempt's
// hand-over has its own.
func removeFirstNoticeRow(inc *types.Incident, message string) *store.PendingNotice {
	return &store.PendingNotice{
		Kind: string(notify.EventRemoveFirstHandover), IncidentID: inc.ID, Node: inc.Target.Node, State: inc.State,
		DedupKey: removeFirstNoticeKey(inc), Message: message,
	}
}

func removeFirstNoticeKey(inc *types.Incident) string {
	return fmt.Sprintf("%s/%s/%s", inc.ID, notify.EventRemoveFirstHandover, inc.RemoveFirst.Operation)
}

// removeFirstHandoverWaits reports whether inc still records the replacement
// that the hand-over notice with key is about as left for an operator.
func removeFirstHandoverWaits(inc *types.Incident, key string) bool {
	r := inc.RemoveFirst
	return r != nil && r.Outcome == types.RemoveFirstNeedsOperator && removeFirstNoticeKey(inc) == key
}

// handoverNoticeDropped reports whether the queued hand-over notice with key
// is not to be sent any more: its replacement is no longer left for an
// operator, or the record says that no channel took the notice in time. Each
// channel asks right before it sends. That another channel took the notice is
// no reason to keep it from this one.
func (c *Controller) handoverNoticeDropped(ctx context.Context, incident, key string) (bool, error) {
	inc, err := c.store.GetIncident(ctx, incident)
	if errors.Is(err, store.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return !removeFirstHandoverWaits(inc, key) || inc.RemoveFirst.NoticeState == types.RemoveFirstNoticeExpired, nil
}

// checkedInQueue returns ev, which a channel's queue then holds against
// incident's record before it sends, if ev is a hand-over notice. key is its
// key, whether or not the store keeps the notice.
func (c *Controller) checkedInQueue(ev notify.NotifyEvent, incident, key string) notify.NotifyEvent {
	if ev.Kind == notify.EventRemoveFirstHandover {
		ev.Dropped = func(ctx context.Context) (bool, error) { return c.handoverNoticeDropped(ctx, incident, key) }
	}
	return ev
}

// endRemoveFirstNotice records on incident id's remove-first record, with an
// audit row, that its notice with key no longer waits. A record that another
// attempt has replaced, or whose notice has ended, is left as it is.
func (c *Controller) endRemoveFirstNotice(ctx context.Context, id, key, state, result string) error {
	return c.store.WithTx(ctx, func(tx store.Tx) error {
		inc, err := tx.GetIncident(ctx, id)
		if err != nil {
			return err
		}
		r := inc.RemoveFirst
		if r == nil || r.NoticeState != types.SuccessorNoticePending || removeFirstNoticeKey(inc) != key {
			return nil
		}
		now := time.Now().UTC()
		r.NoticeState, r.NoticeAt = state, &now
		inc.UpdatedAt = now
		if err := tx.UpdateIncident(ctx, inc); err != nil {
			return err
		}
		return tx.AppendAudit(ctx, &types.AuditEntry{
			IncidentID: id, Time: now, FromState: inc.State, ToState: inc.State, Actor: "system",
			Action: "remove-first-notice-" + state, Result: result, DryRun: inc.DryRun,
			Params: map[string]string{removeFirstOperationParam: r.Operation},
		})
	})
}
