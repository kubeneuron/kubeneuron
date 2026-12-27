// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"time"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// noticeRecorded closes a notify-pending intent. It says only that the
// intent was recorded. No audit entry here proves channel acceptance.
const noticeRecorded = "notice-recorded"

func recoveryHoldKey(incident string, auditID int64) string {
	return fmt.Sprintf("%s/%s/recovery-hold/%d", incident, notify.EventNeedsHuman, auditID)
}

// notifyAddFirstHold records the hold reason in the audit and sends msg, the
// text the channels get, once while the node is held. It records the intent before
// dispatch. A crash after Notify but before its acknowledgement can repeat
// the notification on the next tick.
func (c *Controller) notifyAddFirstHold(ctx context.Context, inc *types.Incident, step, reason, msg string) error {
	// A concurrent tick can retry once this incident's dispatch has finished.
	if _, busy := c.holdDispatches.LoadOrStore(inc.ID, struct{}{}); busy {
		return nil
	}
	defer c.holdDispatches.Delete(inc.ID)
	result := step + ": " + reason
	c.policyAssessedMu.Lock()
	newHold := false
	send := false
	recordOnly := false
	var noticeID int64
	err := c.store.WithTx(ctx, func(tx store.Tx) error {
		trail, err := tx.AuditEntries(ctx, inc.ID, "recovery-unavailable", "recovery-available", "recovery-available-again", "notified", noticeRecorded, "notify-pending")
		if err != nil {
			return err
		}

		rowFor := func(action, message string) *types.AuditEntry {
			return &types.AuditEntry{IncidentID: inc.ID, Time: time.Now(), Actor: "system", Action: action, Result: message, FromState: inc.State, ToState: inc.State, DryRun: inc.DryRun, Params: markRecoveryHeld(action, nil)}
		}
		start := len(trail)
		for start > 0 {
			e := trail[start-1]
			if auditRow(e).Control("recovery-unavailable", "recovery-available", "recovery-available-again") {
				break
			}
			start--
		}
		newHold = start == 0 || trail[start-1].Action != "recovery-unavailable" || trail[start-1].Result != result
		if newHold {
			if err := tx.AppendAudit(ctx, rowFor("recovery-unavailable", result)); err != nil {
				return err
			}
		}
		// A new reason that reads the same in the channels as the last
		// notification is not sent again while the node stays held: the
		// operator would get the same text with nothing new in it. The audit
		// has the new reason above.
		for i := len(trail) - 1; i >= 0; i-- {
			e := trail[i]
			row := auditRow(e)
			if row.Control("recovery-available", "recovery-available-again") {
				break
			}
			if !row.Control("notified", noticeRecorded, "notify-pending") {
				continue
			}
			// Earlier releases saved just the reason under "notified",
			// even when the channel message also included advice.
			if e.Action == "notified" && e.Result == reason {
				return nil
			}
			if e.Result != msg {
				break // the channels were last told something else
			}
			if e.Action != "notify-pending" { // includes legacy "notified"
				return nil
			}
			send = true
			if _, durable := c.store.(store.PendingNoticeStore); durable {
				// Retry a matching row in order. An absent key can mean
				// delivery, expiry or an older key still in the sweep.
				// None of these warrants another direct send.
				noticeID, err = tx.PendingNoticeID(ctx, recoveryHoldKey(inc.ID, e.ID))
				if err != nil {
					return err
				}
				recordOnly = noticeID == 0
			}
			return nil
		}
		send = true
		auditID, err := tx.AppendAuditWithID(ctx, rowFor("notify-pending", msg))
		if err != nil {
			return err
		}
		noticeID, err = c.addNotice(ctx, tx, &store.PendingNotice{
			Kind: string(notify.EventNeedsHuman), IncidentID: inc.ID, Node: inc.Target.Node, State: inc.State,
			DedupKey: recoveryHoldKey(inc.ID, auditID),
			Message:  msg,
		})
		return err
	})
	if err == nil {
		delete(c.policyAssessed, inc.ID)
	}
	c.policyAssessedMu.Unlock()
	if err != nil {
		return err
	}
	if newHold {
		c.log.Warn("step held: recovery unavailable", "incident", inc.ID, "step", step, "reason", reason)
	}
	if !send {
		return nil
	}
	if !recordOnly {
		notice := &storedNotice{ev: notify.NotifyEvent{Incident: inc, Kind: notify.EventNeedsHuman, Message: msg}, incidentID: inc.ID, to: inc.State, id: noticeID}
		if err := c.sendNotice(ctx, notice); err != nil && noticeID == 0 {
			return err
		}
	}
	return c.appendAudit(ctx, inc, "system", noticeRecorded, msg)
}

func holdNotificationMessage(reason, action string) string {
	action = strings.TrimSpace(action)
	if action == "" {
		return reason
	}
	first, size := utf8.DecodeRuneInString(action)
	return strings.TrimRight(reason, ".") + ". " + string(unicode.ToUpper(first)) + strings.TrimRight(action[size:], ".") + "."
}
