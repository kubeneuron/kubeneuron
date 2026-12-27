// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/approval"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// Audit actions of an incident that waits because its cloud provider did not
// establish that the node may be taken out of service.
const (
	providerRecoveryUnavailable = "provider-recovery-unavailable"
	providerRecoveryAvailable   = "provider-recovery-available"
	// Both names record the notice for a reason code. Neither proves
	// delivery. Read the older name too when rebuilding the hold.
	providerRecoveryNotified = "provider-recovery-notified"
	providerNoticeRecorded   = "provider-recovery-notice-recorded"
)

// Reason codes the controller gives a provider hold itself, beside the
// provider's own (pkg/cloud).
const (
	// holdNoProvider: the ladder recovers the node through a cloud provider,
	// and none is configured.
	holdNoProvider = "provider-not-configured"
	// holdUnmatched: the node is not matched to a cloud instance, and no later
	// check matches it.
	holdUnmatched = "instance-unmatched"
)

// holdPoolBusy is the kind of hold the provider's pool codes share: the pool
// is being changed, and the hold ends once it is not.
const holdPoolBusy = "pool"

// providerHoldFresh is how long a check of a hold stands. A waiting incident
// is checked about once a minute, so a hold not checked for longer has ended,
// or the controller no longer checks it, unless the incident is queued for
// its next check (holdStands).
const providerHoldFresh = 2 * time.Minute

// providerHoldText is what an operator is told about one kind of provider
// hold, the same in the notification and in kubeneuronctl status and the
// panel. It never carries the provider's own text: kubeneuronctl incidents
// show gives the reason in full.
type providerHoldText struct {
	// wait says why the incident waits.
	wait string
	// action says what to do, with {incident} for the incident and {guide}
	// for the page that sets up the cloud provider. A command to run comes
	// last, with no full stop after it.
	action string
	// kind is the notification's kind, "" for a hold that ends without a
	// person: the channels are not told about it.
	kind notify.EventKind
	// withdraw: the step does not run until a person acts, so an approval
	// round asked for it is withdrawn.
	withdraw bool
}

var providerHoldTexts = map[string]providerHoldText{
	cloud.HoldUnconfirmed: {
		wait:   "the cloud provider cannot confirm the node's group",
		action: "Recover the node yourself, or close the incident with kubeneuronctl resolve {incident}",
		kind:   notify.EventNeedsHuman, withdraw: true,
	},
	cloud.HoldPermissionMissing: {
		wait:   "KubeNeuron lacks a cloud permission it needs for the node",
		action: "KubeNeuron checks again in about a minute, or later when checks for other incidents come first. To see which permission to grant ({guide}), run kubeneuronctl incidents show {incident}",
		kind:   notify.EventNeedsHuman, withdraw: true,
	},
	cloud.HoldAPIDisabled: {
		wait:   "a cloud API that KubeNeuron needs is disabled in the cluster's project",
		action: "KubeNeuron checks again in about a minute, or later when checks for other incidents come first. To see which API to enable ({guide}), run kubeneuronctl incidents show {incident}",
		kind:   notify.EventNeedsHuman, withdraw: true,
	},
	cloud.HoldReadFailed: {
		wait:   "KubeNeuron could not read the node's group or its own permissions from the cloud provider",
		action: "KubeNeuron checks again in about a minute, or later when checks for other incidents come first. If this lasts, check the controller's access to the provider's API; to see what failed, run kubeneuronctl incidents show {incident}",
		// It can clear on the next read: a heads-up, and the round stays.
		kind: notify.EventActionTaken,
	},
	holdNoProvider: {
		wait:   "the ladder replaces or restarts the node through a cloud provider, and no cloud provider is configured",
		action: "Set spec.cloud.provider (see docs/install.md), or close the incident with kubeneuronctl resolve {incident}",
		kind:   notify.EventNeedsHuman, withdraw: true,
	},
	holdUnmatched: {
		wait:   "KubeNeuron could not match the node to a cloud instance",
		action: "To see why, run kubeneuronctl incidents show {incident}; then, so that the next fault opens a new incident, close this one with kubeneuronctl resolve {incident}",
		kind:   notify.EventNeedsHuman, withdraw: true,
	},
	cloud.HoldNativeRepair: {
		wait:   "the node pool has the cloud provider's own repair on, and KubeNeuron leaves the node to it",
		action: "Nothing to do. To have only one of the two repair this pool, turn the other off (see {guide}).",
		// Nothing for a person to do: a heads-up.
		kind: notify.EventActionTaken, withdraw: true,
	},
	holdPoolBusy: {
		wait:   "the node pool is being updated or has just changed",
		action: "KubeNeuron checks again in about a minute, or later when checks for other incidents come first.",
	},
	"": {
		wait:   "the cloud provider did not confirm that KubeNeuron may take the node out of service",
		action: "KubeNeuron checks again in about a minute, or later when checks for other incidents come first. To see the reason, run kubeneuronctl incidents show {incident}",
	},
}

// providerHoldOrder is the order of the status lines, "" last for the holds
// without a code of their own.
var providerHoldOrder = []string{
	cloud.HoldUnconfirmed, cloud.HoldPermissionMissing, cloud.HoldAPIDisabled, cloud.HoldReadFailed,
	holdNoProvider, holdUnmatched, cloud.HoldNativeRepair, holdPoolBusy, "",
}

// providerHoldKind is the kind of hold of a reason code: the code itself,
// holdPoolBusy for the pool's codes, "" for none or one without a text.
func providerHoldKind(code string) string {
	if (&cloud.RecoveryHold{Code: code}).Transient() {
		return holdPoolBusy
	}
	if _, ok := providerHoldTexts[code]; ok {
		return code
	}
	return ""
}

func (t providerHoldText) say(incident, guide string) string {
	return strings.NewReplacer("{incident}", incident, "{guide}", guide).Replace(t.action)
}

// providerHoldMessage is what the channels are told about inc's hold: the
// incident, its node, why it waits with the reason code to search for, and
// what to do, last. withdrawn, when set, says the round asked for its step is
// withdrawn.
func (c *Controller) providerHoldMessage(inc *types.Incident, code, withdrawn string) string {
	t := providerHoldTexts[providerHoldKind(code)]
	msg := fmt.Sprintf("Incident %s on node %s waits: %s%s.", inc.ID, inc.Target.Node, t.wait, reasonCodes([]string{code}))
	if withdrawn != "" {
		msg += " " + withdrawn
	}
	if action := t.say(inc.ID, c.cloudGuide()); action != "" {
		msg += " " + action
	}
	return msg
}

// reasonCodes names the reason codes after the reason: "" for none.
func reasonCodes(codes []string) string {
	codes = slices.DeleteFunc(slices.Clone(codes), func(code string) bool { return code == "" })
	switch len(codes) {
	case 0:
		return ""
	case 1:
		return " (reason code " + codes[0] + ")"
	}
	return " (reason codes " + strings.Join(codes, ", ") + ")"
}

// providerHoldLine is the status line of one kind of hold: how many
// incidents wait in it, why, with the reason codes, which incidents, and what
// to do, last.
func providerHoldLine(kind string, ids, codes []string, guide string) string {
	t := providerHoldTexts[kind]
	line := "1 incident waits"
	incident := ids[0]
	if len(ids) > 1 {
		line = fmt.Sprintf("%d incidents wait", len(ids))
		incident = "<incident>"
	}
	line += ": " + t.wait + reasonCodes(codes) + "."
	shown, more := ids, ""
	if len(ids) > 5 {
		shown, more = ids[:5], fmt.Sprintf(" and %d more", len(ids)-5)
	}
	if len(ids) == 1 {
		line += " Incident: " + ids[0] + "."
	} else {
		line += " Incidents: " + strings.Join(shown, ", ") + more + "."
	}
	if action := t.say(incident, guide); action != "" {
		line += " " + action
	}
	return line
}

// providerHoldState is what the controller knows of one incident's provider
// hold. It is read from the incident's audit once when the incident enters
// the hold, and kept while the hold is checked.
type providerHoldState struct {
	// last is the incident's last provider-recovery-unavailable or
	// -available audit row, nil when it has none.
	last *types.AuditEntry
	// notified holds the reason codes with a recorded notice.
	notified map[string]bool
	// round is the approval round withdrawn while the incident waits, and
	// withdrawn the sentence that says so until the channels are told.
	round     int
	withdrawn string
	// at is when the hold was last checked.
	at time.Time
}

func (s *providerHoldState) held() bool {
	return s.last != nil && s.last.Action == providerRecoveryUnavailable
}

// providerHoldFromAudit reads an incident's provider hold from its audit:
// the last provider-recovery row, the codes with a recorded notice,
// and whether round, its current approval round, was withdrawn for the hold
// before the notice was recorded.
func providerHoldFromAudit(trail []*types.AuditEntry, round int) *providerHoldState {
	s := &providerHoldState{notified: map[string]bool{}}
	for _, e := range trail {
		row := auditRow(e)
		switch {
		case row.Control(providerRecoveryUnavailable, providerRecoveryAvailable):
			s.last = e
		case row.Control(providerRecoveryNotified, providerNoticeRecorded):
			s.notified[e.Params["code"]] = true
			s.withdrawn = ""
		case row.Control(withdrawnAction):
			if round > 0 && e.Params["channel"] == types.ApprovalChannelProviderUnavailable && e.Params[approvalRoundParam] == strconv.Itoa(round) {
				s.round, s.withdrawn = round, e.Result
			}
		}
	}
	return s
}

// providerHoldLocked is inc's hold as the controller knows it. It reads the
// incident's audit only when the controller knows of no hold that stands
// (holdStands): when the incident enters the hold, and on the first
// check after a restart or a change of leader. providerHoldMu must be held.
func (c *Controller) providerHoldLocked(ctx context.Context, inc *types.Incident, now time.Time) (*providerHoldState, error) {
	if c.providerHolds == nil {
		c.providerHolds = map[string]*providerHoldState{}
	}
	if now.Sub(c.providerHoldSwept) > time.Minute {
		for id, s := range c.providerHolds {
			if !c.holdStands(id, s, now) {
				delete(c.providerHolds, id)
			}
		}
		c.providerHoldSwept = now
	}
	if s := c.providerHolds[inc.ID]; s != nil && c.holdStands(inc.ID, s, now) {
		return s, nil
	}
	trail, err := c.store.AuditMatches(ctx, inc.ID, store.AuditFilter{Actions: []string{providerRecoveryUnavailable, providerRecoveryAvailable, providerRecoveryNotified, providerNoticeRecorded, withdrawnAction}})
	if err != nil {
		return nil, err
	}
	s := providerHoldFromAudit(trail, inc.ApprovalEpoch)
	c.providerHolds[inc.ID] = s
	return s, nil
}

// holdForProvider records that inc waits for its cloud provider: a
// provider-recovery-unavailable row when the reason is new, with cause, the
// provider's error, in the log. For a reason a person has to act on, the
// channels are told once for each reason code over the incident's life, and
// an approval round open for the step is withdrawn: the step cannot run
// until then. A withdrawal stores its notice with the decision. Otherwise
// stopping before the audit marker can cause a repeat.
func (c *Controller) holdForProvider(ctx context.Context, inc *types.Incident, reason, code string, cause error) error {
	c.providerHoldMu.Lock()
	defer c.providerHoldMu.Unlock()
	now := time.Now()
	s, err := c.providerHoldLocked(ctx, inc, now)
	if err != nil {
		return err
	}
	if !s.held() || s.last.Result != reason || s.last.Params["code"] != code {
		if cause != nil && c.log != nil {
			// The raw provider error goes to the log, once per new reason.
			c.log.Warn("cloud recovery held", "incident", inc.ID, "reason", reason, "err", stepLogError(cause))
		}
		row := &types.AuditEntry{
			IncidentID: inc.ID, Time: now, FromState: inc.State, ToState: inc.State,
			Actor: "system", Action: providerRecoveryUnavailable, Result: reason, DryRun: inc.DryRun,
		}
		if code != "" {
			row.Params = map[string]string{"code": code}
		}
		row.Params = markRecoveryHeld(row.Action, row.Params)
		if err := c.store.AppendAudit(ctx, row); err != nil {
			return err
		}
		s.last = row
	}
	s.at = now
	text := providerHoldTexts[providerHoldKind(code)]
	if text.withdraw && inc.State == types.StateAwaitingApproval && inc.ApprovalEpoch > 0 && s.round != inc.ApprovalEpoch {
		if err := c.withdrawHeldRound(ctx, inc, s, code); err != nil {
			return err
		}
	}
	tell := text.kind != "" && !s.notified[code]
	// A simulated incident tells no one, as an add-first hold does not: the
	// status lines count it. It is told once it runs for real.
	if (!tell && s.withdrawn == "") || c.notifier == nil || c.simulating(ctx, inc) {
		return nil
	}
	kind := text.kind
	if !tell {
		// Only the withdrawal is news: the channels were told about the
		// reason before, or it ends without a person. It pages nobody again.
		kind = notify.EventActionTaken
	}
	msg := c.providerHoldMessage(inc, code, s.withdrawn)
	// Sent under providerHoldMu because c.notify does not wait for a
	// channel: each external channel is behind its own notify.Async, whose
	// Notify only queues the event, or drops it when the queue is full, and
	// the log channel writes one line. A slow channel holds up neither the
	// status lines nor the checks of other incidents.
	// Once stored, retries belong to the sweep.
	label := "provider-hold/" + code
	if s.withdrawn != "" {
		label += "/withdrawal/" + strconv.Itoa(s.round)
	}
	notice := c.addNoticeAlone(ctx, inc, label, notify.NotifyEvent{Incident: inc, Kind: kind, Message: msg})
	if err := c.sendNotice(ctx, notice); err != nil && notice.id == 0 {
		// Not recorded as told: the next check sends it again.
		if c.log != nil {
			c.log.Warn("provider hold notification failed", "incident", inc.ID, "err", err)
		}
		return nil
	}
	if err := c.store.AppendAudit(ctx, providerNoticeEntry(inc, code, msg)); err != nil {
		return err
	}
	s.notified[code], s.withdrawn = true, ""
	return nil
}

func providerNoticeEntry(inc *types.Incident, code, msg string) *types.AuditEntry {
	return &types.AuditEntry{
		IncidentID: inc.ID, Time: time.Now(), FromState: inc.State, ToState: inc.State,
		Actor: "system", Action: providerNoticeRecorded, Result: msg, DryRun: inc.DryRun,
		Params: map[string]string{"code": code},
	}
}

// withdrawHeldRound withdraws inc's open approval round while inc waits for
// a person to act on its provider hold: the step cannot run, and a person
// asked to approve it would approve nothing. Of the withdrawal and a
// person's decision, the one written first is final, so a round a person
// decided first keeps that decision. When the provider lets the step run,
// it is decided again, and a new round is asked if it still needs one.
func (c *Controller) withdrawHeldRound(ctx context.Context, inc *types.Incident, s *providerHoldState, code string) error {
	request, err := c.store.GetApprovalRequest(ctx, inc.ID, inc.ApprovalEpoch)
	if errors.Is(err, store.ErrNotFound) {
		// A round without a request is asked again when the step can run.
		s.round = inc.ApprovalEpoch
		return nil
	}
	if err != nil {
		return err
	}
	msg := fmt.Sprintf("The approval request for step %s is withdrawn: the step cannot run while the incident waits. You do not need to answer it; when the step can run, a new request follows if it still needs approval.",
		request.StepName)
	withdrawal := &types.Approval{
		IncidentID: inc.ID, StepName: request.StepName, Decision: types.ApprovalWithdrawn,
		Actor: "system", Channel: types.ApprovalChannelProviderUnavailable, At: time.Now(),
		PlaybookName: request.PlaybookName, StepAction: request.StepAction, StepHash: request.StepHash,
		ParkEpoch: inc.ApprovalEpoch,
	}
	entry := &types.AuditEntry{
		IncidentID: inc.ID, Time: withdrawal.At, FromState: inc.State, ToState: inc.State,
		Actor: "system", Action: withdrawnAction, DryRun: inc.DryRun, Result: msg,
		Params: map[string]string{approvalRoundParam: strconv.Itoa(inc.ApprovalEpoch), "channel": types.ApprovalChannelProviderUnavailable},
	}
	// A withdrawal and the provider reason share one message. Store it
	// and its audit marker with the decision so neither can be lost or
	// generated a second time on restart.
	var notice *storedNotice
	if _, durable := c.store.(store.PendingNoticeStore); durable && c.notifier != nil && !c.simulating(ctx, inc) {
		kind := providerHoldTexts[providerHoldKind(code)].kind
		if kind == "" || s.notified[code] {
			kind = notify.EventActionTaken
		}
		notice = withdrawalNotice(inc, kind, c.providerHoldMessage(inc, code, msg))
	}
	err = c.store.WithTx(ctx, func(tx store.Tx) error {
		if err := approval.Record(ctx, tx, withdrawal, entry); err != nil || notice == nil {
			return err
		}
		if err := c.saveWithdrawalNotice(ctx, tx, notice); err != nil {
			return err
		}
		return tx.AppendAudit(ctx, providerNoticeEntry(inc, code, notice.ev.Message))
	})
	var decided approval.AlreadyDecided
	switch {
	case errors.As(err, &decided):
		s.round = inc.ApprovalEpoch
		return nil
	case err != nil:
		return err
	}
	if c.log != nil {
		c.log.Info("approval request withdrawn: the incident waits for its cloud provider",
			"incident", inc.ID, "round", inc.ApprovalEpoch, "step", request.StepName)
	}
	s.round, s.withdrawn = inc.ApprovalEpoch, msg
	if notice != nil {
		s.notified[code], s.withdrawn = true, ""
		c.sendWithdrawalNotice(ctx, inc, notice)
	}
	return nil
}

// leaveProviderHold records that the provider lets inc's step run again,
// when inc waited for it.
func (c *Controller) leaveProviderHold(ctx context.Context, inc *types.Incident) error {
	c.providerHoldMu.Lock()
	defer c.providerHoldMu.Unlock()
	now := time.Now()
	s, err := c.providerHoldLocked(ctx, inc, now)
	if err != nil {
		return err
	}
	s.at = now
	return c.endProviderHoldLocked(ctx, inc, s)
}

func (c *Controller) endProviderHoldLocked(ctx context.Context, inc *types.Incident, s *providerHoldState) error {
	if !s.held() {
		return nil
	}
	row := &types.AuditEntry{
		IncidentID: inc.ID, Time: time.Now(), FromState: inc.State, ToState: inc.State,
		Actor: "system", Action: providerRecoveryAvailable, DryRun: inc.DryRun,
		Result: "provider eligibility restored for the pinned identity; step authorization still required",
	}
	if err := c.store.AppendAudit(ctx, row); err != nil {
		return err
	}
	s.last = row
	return nil
}

// forgetProviderHold drops what the controller knows of inc's hold. Called
// on every committed transition: the incident no longer waits where it did,
// and if it waits again, the check reads its audit again.
func (c *Controller) forgetProviderHold(id string) {
	c.providerHoldMu.Lock()
	delete(c.providerHolds, id)
	c.providerHoldMu.Unlock()
}

// holdStands reports whether the hold last checked at s.at is still the
// incident's: it was checked within providerHoldFresh, or the incident waits
// for its next check.
func (c *Controller) holdStands(id string, s *providerHoldState, now time.Time) bool {
	return now.Sub(s.at) <= providerHoldFresh || c.turns.waiting(id)
}

// ProviderHolds is one line for each kind of provider hold that incidents
// wait in, with how many wait in it, for kubeneuronctl status and the panel.
// It counts the holds that stand (holdStands) and never reads the store,
// which would take a query for every incident on every call: after a restart
// or a change of leader, an incident is counted from its first check, which
// comes later when many incidents wait for one.
func (c *Controller) ProviderHolds(context.Context) []types.ProviderHoldLine {
	type group struct{ ids, codes []string }
	groups := map[string]*group{}
	now := time.Now()
	c.providerHoldMu.Lock()
	for id, s := range c.providerHolds {
		if !s.held() || !c.holdStands(id, s, now) {
			continue
		}
		code := s.last.Params["code"]
		kind := providerHoldKind(code)
		g := groups[kind]
		if g == nil {
			g = &group{}
			groups[kind] = g
		}
		g.ids = append(g.ids, id)
		if code != "" && !slices.Contains(g.codes, code) {
			g.codes = append(g.codes, code)
		}
	}
	c.providerHoldMu.Unlock()
	guide := c.cloudGuide()
	var lines []types.ProviderHoldLine
	for _, kind := range providerHoldOrder {
		g := groups[kind]
		if g == nil {
			continue
		}
		slices.Sort(g.ids)
		slices.Sort(g.codes)
		lines = append(lines, types.ProviderHoldLine{Codes: g.codes, Incidents: g.ids, Line: providerHoldLine(kind, g.ids, g.codes, guide)})
	}
	return lines
}

// providerHoldCode is the reason code of a hold on inc's step, "" when it
// has none of its own. matchReason is why inc is not matched to its cloud
// instance, when that is why it waits.
func (c *Controller) providerHoldCode(inc *types.Incident, v cloud.RecoveryEligibility, err error, matchReason string) string {
	var hold *cloud.RecoveryHold
	switch {
	case matchReason == waitingForCloudIdentity:
		return "" // matched on a later check
	case matchReason != "":
		return holdUnmatched
	case errors.As(err, &hold):
		return hold.Code
	case errors.Is(err, errProviderNoAnswer):
		return cloud.HoldReadFailed
	case v.Mode == cloud.RepairOn:
		return cloud.HoldNativeRepair
	case inc.CloudIdentity == nil && err == nil:
		if !c.cloudProviderConfigured() {
			return holdNoProvider
		}
		return holdUnmatched
	}
	return ""
}

// providerRefusal is a refusal of requireCloudRecovery by the cloud provider.
// Its text never carries the provider's message, which can name a cloud
// account or role: cause keeps it for errors.Is and the log, and the text
// says where to find it.
type providerRefusal struct {
	reason, code string
	cause        error
}

func (r *providerRefusal) Error() string {
	if r.cause != nil {
		return errCloudRecoveryUnavailable.Error() + ": " + r.reason + cloudLogHint
	}
	return errCloudRecoveryUnavailable.Error() + ": " + r.reason
}

func (r *providerRefusal) Unwrap() []error {
	if r.cause != nil {
		return []error{errCloudRecoveryUnavailable, r.cause}
	}
	return []error{errCloudRecoveryUnavailable}
}

// holdAtAdmission records a refusal by the provider at step admission like
// the hold before authorization, so that the incident says why its step does
// not start. A refusal for the node's health gets a recovery-held row instead.
func (c *Controller) holdAtAdmission(ctx context.Context, inc *types.Incident, err error) error {
	var refusal *providerRefusal
	if !errors.As(err, &refusal) {
		return nil
	}
	// requireCloudRecovery has logged the provider's message.
	return c.holdForProvider(ctx, inc, refusal.reason, refusal.code, nil)
}

// leaveHoldAtAdmission ends a hold once the provider lets the step start at
// admission. It reads no audit: the assessment before authorization, which
// checks every step admission asks the provider about, read the incident's
// hold within the last minute.
func (c *Controller) leaveHoldAtAdmission(ctx context.Context, inc *types.Incident) error {
	c.providerHoldMu.Lock()
	defer c.providerHoldMu.Unlock()
	s := c.providerHolds[inc.ID]
	if s == nil {
		return nil
	}
	return c.endProviderHoldLocked(ctx, inc, s)
}
