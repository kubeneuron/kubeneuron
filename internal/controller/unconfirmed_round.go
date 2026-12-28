// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/approval"
	"github.com/kubeneuron/kubeneuron/internal/auditrows"
	"github.com/kubeneuron/kubeneuron/internal/evidence"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const (
	// parkKindParam names, on the audit entry of a park, why the round was
	// asked when the reason is one the controller acts on itself.
	parkKindParam = "park_kind"
	// parkKindUnconfirmed: only a metric alert reported the fault.
	parkKindUnconfirmed = "unconfirmed-alert"
	// approvalRoundParam is the round a park or a withdrawal belongs to.
	approvalRoundParam = auditrows.ApprovalRoundParam
	// withdrawnAction is the audit action of a withdrawn round.
	withdrawnAction = "approval-withdrawn"
)

// unconfirmedPark says whether the incident's current round was asked only
// because a metric alert alone reported the fault. A round asked for any
// other reason, a limit, a cooldown or the node's profile among them, stays
// with the person.
func unconfirmedPark(trail []*types.AuditEntry, round int) bool {
	for _, entry := range trail {
		if auditRow(entry).AsksForApproval() && entry.Params[parkKindParam] == parkKindUnconfirmed &&
			entry.Params[approvalRoundParam] == strconv.Itoa(round) {
			return true
		}
	}
	return false
}

// withdrawUnconfirmedRound withdraws the undecided current round when it
// was asked only because a metric alert alone reported the fault and the
// node has since confirmed it. The withdrawal is the round's decision: of it
// and a person's approve or reject, the one written first is final. It
// returns that decision, or nil when the round is not withdrawn.
func (c *Controller) withdrawUnconfirmedRound(ctx context.Context, inc *types.Incident) (*types.Approval, error) {
	trail, err := c.decisionTrail(ctx, inc.ID)
	if err != nil {
		return nil, err
	}
	if !unconfirmedPark(trail, inc.ApprovalEpoch) {
		return nil, nil
	}
	if ev := evidence.Latest(trail); ev == nil || ev.Location.Location != types.LocationThisNode {
		return nil, nil
	}
	request, err := c.store.GetApprovalRequest(ctx, inc.ID, inc.ApprovalEpoch)
	if err != nil {
		return nil, nil // the resume below re-parks a round without a request
	}
	withdrawal := &types.Approval{
		IncidentID: inc.ID, StepName: request.StepName, Decision: types.ApprovalWithdrawn,
		Actor: "system", Channel: "system", At: time.Now(),
		PlaybookName: request.PlaybookName, StepAction: request.StepAction, StepHash: request.StepHash,
		ParkEpoch: inc.ApprovalEpoch,
	}
	entry, notice := withdrawalAnnouncement(trail, inc, request.StepName)
	var decided approval.AlreadyDecided
	err = c.store.WithTx(ctx, func(tx store.Tx) error {
		if err := approval.Record(ctx, tx, withdrawal, entry); err != nil {
			return err
		}
		return c.saveWithdrawalNotice(ctx, tx, notice)
	})
	switch {
	case errors.As(err, &decided):
		return decided.Prior, nil
	case err != nil:
		return nil, err
	}
	c.logOnce.forget(stepHeldKey(inc.ID, request.StepName))
	c.sendWithdrawalNotice(ctx, inc, notice)
	return withdrawal, nil
}

// resumeWithdrawnRound records and announces the withdrawal once, then
// passes the step through the whole automatic gate again: the policy runs
// it, holds it at a limit, or asks a person in a new round for the reason
// it gives now.
func (c *Controller) resumeWithdrawnRound(ctx context.Context, inc *types.Incident, step *playbook.Step) error {
	request, err := c.store.GetApprovalRequest(ctx, inc.ID, inc.ApprovalEpoch)
	if err != nil {
		return c.parkForApproval(ctx, inc, step,
			"re-parking: this park predates approval rounds and has no request record; a fresh approval is required")
	}
	if err := c.announceWithdrawal(ctx, inc, request.StepName); err != nil {
		return err
	}
	if reason := requestMismatch(request, inc.Playbook, step); reason != "" {
		return c.parkForApproval(ctx, inc, step, "not executing the withdrawn round's step: "+reason)
	}
	pol, automatic := c.automaticPolicyFor(ctx, inc)
	if !automatic {
		return c.parkForApproval(ctx, inc, step, "step requires human approval")
	}
	return c.authorizeAutomatic(ctx, inc, step, pol)
}

// announceWithdrawal writes the withdrawal's audit entry and sends its
// notice where the round has no entry yet: a round withdrawn by a release
// that wrote the entry after the withdrawal, and stopped between the two. A
// round withdrawn now has its entry from the withdrawal's transaction, and
// its notice was stored with it.
func (c *Controller) announceWithdrawal(ctx context.Context, inc *types.Incident, stepName string) error {
	var notice *storedNotice
	if err := c.store.WithTx(ctx, func(tx store.Tx) error {
		if err := tx.LockApprovalRound(ctx, inc.ID, inc.ApprovalEpoch); err != nil {
			return err
		}
		trail, err := tx.AuditEntries(ctx, inc.ID, withdrawnAction, evidence.ConfirmAction)
		if err != nil {
			return err
		}
		round := strconv.Itoa(inc.ApprovalEpoch)
		for _, entry := range trail {
			if auditRow(entry).Control(withdrawnAction) && entry.Params[approvalRoundParam] == round {
				return nil
			}
		}
		var entry *types.AuditEntry
		entry, notice = withdrawalAnnouncement(trail, inc, stepName)
		if err := tx.AppendAudit(ctx, entry); err != nil {
			return err
		}
		return c.saveWithdrawalNotice(ctx, tx, notice)
	}); err != nil {
		return err
	}
	if notice != nil {
		c.sendWithdrawalNotice(ctx, inc, notice)
	}
	return nil
}

// withdrawalAnnouncement is the audit entry and the notice of the withdrawal
// of inc's current round.
func withdrawalAnnouncement(trail []*types.AuditEntry, inc *types.Incident, stepName string) (*types.AuditEntry, *storedNotice) {
	source, who := evidence.Confirmer(trail)
	msg := fmt.Sprintf("The approval request for step %s of incident %s is withdrawn: %s confirmed the fault on node %s, so the Automatic policy decides the step again.",
		stepName, inc.ID, who, inc.Target.Node)
	notice := msg + " You do not need to answer the request; if the policy still needs a person, a new request follows. To follow the incident, run kubeneuronctl incidents show " + inc.ID
	return &types.AuditEntry{
		IncidentID: inc.ID, Time: time.Now(), FromState: inc.State, ToState: inc.State,
		Actor: "system", Action: withdrawnAction, DryRun: inc.DryRun, Result: msg,
		Params: map[string]string{approvalRoundParam: strconv.Itoa(inc.ApprovalEpoch), "source": source},
	}, withdrawalNotice(inc, notify.EventActionTaken, notice)
}

func withdrawalNotice(inc *types.Incident, kind notify.EventKind, msg string) *storedNotice {
	return &storedNotice{ev: notify.NotifyEvent{Kind: kind, Incident: inc, Message: msg}, incidentID: inc.ID, to: inc.State}
}

// The first decision wins, so a round has at most one withdrawal,
// whether the node confirmed the fault or the provider held the step.
func (c *Controller) saveWithdrawalNotice(ctx context.Context, tx store.Tx, n *storedNotice) error {
	inc := n.ev.Incident
	row := n.row(inc)
	row.DedupKey = fmt.Sprintf("%s/%s/withdrawal/%d", inc.ID, n.ev.Kind, inc.ApprovalEpoch)
	id, err := c.addNotice(ctx, tx, row)
	n.id = id
	return err
}

func (c *Controller) sendWithdrawalNotice(ctx context.Context, inc *types.Incident, n *storedNotice) {
	if err := c.sendNotice(ctx, n); err != nil {
		c.log.Warn("withdrawal notice failed", "incident", inc.ID, "round", inc.ApprovalEpoch, "err", err)
	}
}
