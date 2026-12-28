// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/evidence"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func namedStart(name string) *types.AuditEntry {
	return &types.AuditEntry{Time: time.Now(), Actor: "system", Action: name, FromState: types.StateEvaluating, ToState: types.StateExecuting, Result: auditStepStartResult("platform.drain")}
}

func controlNote(name, result string) *types.AuditEntry {
	return &types.AuditEntry{Time: time.Now(), Actor: "system", Action: name, FromState: types.StateEvaluating, ToState: types.StateEvaluating, Result: result}
}

func nameFixture(t *testing.T) (*Controller, *types.Incident) {
	t.Helper()
	c, st, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
	id := openOn(t, c, "n1")
	return c, mustIncident(t, st, id)
}

func TestStepNameAtVerification(t *testing.T) {
	for _, owner := range []bool{false, true} {
		c, st, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
		b := cordonDrainThen("cloud-recycle", "platform.recycle_node", "cloud-replace")
		b.Steps[len(b.Steps)-1].Name = "verify-owner-replacement"
		c.SetEngine(ladderEngine(t, recoverymode.Automatic, recoverymode.RemoveFirst, true, b, cordonDrainThen("cloud-replace", "platform.replace_node", "")))
		id := openOn(t, c, "n1")
		inc := step(t, c, st, id, 1)
		ctx := t.Context()
		if !owner {
			if err := c.transition(ctx, inc, types.StateExecuting, "system", "verify-owner-replacement", auditStepStartResult("platform.recycle_node"), nil); err != nil {
				t.Fatal(err)
			}
		}
		if err := c.transition(ctx, inc, types.StateVerifying, "system", "verify-owner-replacement", types.PlaybookCompleteNote, nil); err != nil {
			t.Fatal(err)
		}
		inc.LastSignalAt = inc.StateChangedAt.Add(time.Second)
		if err := st.UpdateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
		if err := c.advanceVerifying(ctx, inc); err != nil {
			t.Fatal(err)
		}
		got := mustIncident(t, st, id)
		if owner && got.State != types.StateNeedsHuman || !owner && (got.Attempt != 1 || got.Playbook != "cloud-replace") {
			t.Errorf("owner=%t: state %s attempt %d book %s", owner, got.State, got.Attempt, got.Playbook)
		}
	}
}

func TestStepNameIsNoNodeConfirmation(t *testing.T) {
	c, st, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
	// An incident opened by an alert, before its evidence is recorded.
	inc := &types.Incident{ID: "alert", Target: types.Target{Node: "n1"}, Class: types.ClassECCDBE, State: types.StateEvaluating}
	if err := st.CreateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
	e := namedStart(evidence.ConfirmAction)
	if _, who := evidence.Confirmer([]*types.AuditEntry{e}); who != "" {
		t.Errorf("reported %q", who)
	}
	appendRows(t, c, inc, openRow(inc, types.SourceAlertmanager), e)
	ctx := t.Context()
	for range 2 {
		if err := c.store.WithTx(ctx, func(tx store.Tx) error {
			return recordNodeConfirmation(ctx, tx, inc, types.Signal{Source: types.SourceNodeHealth})
		}); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := c.store.AuditTrail(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if source, _ := evidence.Confirmer(rows); source != string(types.SourceNodeHealth) {
		t.Errorf("confirmation source %q", source)
	}
	count := 0
	for _, row := range rows {
		if row.Action == evidence.ConfirmAction {
			count++
		}
	}
	if count != 2 {
		t.Errorf("got %d rows, want one step and one confirmation", count)
	}
}

func TestStepNameIsNoCloudRequest(t *testing.T) {
	c, inc := nameFixture(t)
	id := actionID(inc)
	params := map[string]string{"action_id": id}
	for _, r := range []cloudRequest{recycleRequest, replaceRequest} {
		request := controlNote(r.requested, "asked")
		request.Params = params
		start := namedStart(r.requested)
		start.Params = params
		if openRequest([]*types.AuditEntry{start}, r, id) != -1 {
			t.Error(r.requested)
		}
		start.Action = r.notAsked
		if openRequest([]*types.AuditEntry{request, start}, r, id) != 0 {
			t.Error(r.notAsked)
		}
	}
	start := namedStart("cloud-pin-updated")
	start.Params = params
	appendRows(t, c, inc, start)
	if pin, _, _, err := c.recycledByThisStep(t.Context(), inc); err != nil || pin != nil {
		t.Errorf("pin=%v err=%v", pin, err)
	}
}

func TestStepNameDoesNotChangeReplacement(t *testing.T) {
	for _, action := range []string{replacementPoolAction, replacementInstanceAction} {
		c, inc := nameFixture(t)
		pool := controlNote(replacementPoolAction, "pool")
		pool.Params = map[string]string{"pool": "workers", "label": "group", "node": "new"}
		instance := controlNote(replacementInstanceAction, "instance")
		instance.Params = map[string]string{"node": "new", "provider_id": "new-id"}
		appendRows(t, c, inc, pool, instance, controlNote("replace", auditStepOutcomeResult("platform.replace_node", false, true)), namedStart(action))
		got, err := c.findCloudReplacement(t.Context(), inc)
		if err != nil || got == nil || got.pool != "workers" || got.instance != "new-id" {
			t.Errorf("%s: got %+v, err %v", action, got, err)
		}
	}
}

func TestStepNameIsNoObservation(t *testing.T) {
	mark := controlNote(nodeNotFoundAction, "missing")
	if !lastNodeMark([]*types.AuditEntry{namedStart(nodeNotFoundAction)}).notFound.IsZero() {
		t.Error("counted a missing node")
	}
	if !lastNodeMark([]*types.AuditEntry{mark, namedStart(nodeFoundAction)}).notFound.Equal(mark.Time) {
		t.Error("erased the observation")
	}
	c, inc := nameFixture(t)
	retry := controlNote("successor-retrying", "retry")
	retry.Params = map[string]string{types.AuditDetailParam: "previous"}
	appendRows(t, c, inc, retry, namedStart("successor-retrying"))
	if got := c.lastSuccessorRetry(t.Context(), inc.ID); got != "previous" {
		t.Errorf("last retry %q", got)
	}
	warn := namedStart(interruptionWarnedAction)
	warn.Params = map[string]string{"warning": "{}"}
	appendRows(t, c, inc, warn, namedStart(interruptionOutcomeAction))
	if _, found, done, err := c.pendingWarning(t.Context(), inc); found || done || err != nil {
		t.Errorf("found=%t done=%t err=%v", found, done, err)
	}
}

func TestStepNameIsNoApprovalExpiry(t *testing.T) {
	c, inc := nameFixture(t)
	inc.ApprovalEpoch = 1
	if err := c.store.UpdateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
	start := namedStart("approval-expired")
	start.FromState = types.StateAwaitingApproval
	appendRows(t, c, inc, start)
	err := c.DecideApproval(t.Context(), inc.ID, "actor", "cli", types.ApprovalApproved, 2, "", "")
	if err == nil || !strings.Contains(err.Error(), "changed since") {
		t.Errorf("got %v, want changed round", err)
	}
}

func TestStepNameIsNoProviderDecision(t *testing.T) {
	held := controlNote(providerRecoveryUnavailable, "held")
	for _, name := range []string{providerRecoveryUnavailable, providerRecoveryAvailable, providerRecoveryNotified, providerNoticeRecorded, withdrawnAction} {
		e := namedStart(name)
		e.Params = map[string]string{"code": "held", "channel": types.ApprovalChannelProviderUnavailable, approvalRoundParam: "1"}
		got := providerHoldFromAudit([]*types.AuditEntry{held, e}, 1)
		if got.last != held || got.notified["held"] || got.withdrawn != "" {
			t.Errorf("%s: %+v", name, got)
		}
	}
	for _, name := range types.HoldSupersedingActions() {
		outcome := controlNote(name, auditStepOutcomeResult("platform.recycle_node", false, true))
		rows := withoutHoldEnds([]*types.AuditEntry{outcome, controlNote(name, "held")})
		if len(rows) != 1 || rows[0] != outcome {
			t.Errorf("%s: lost step outcome", name)
		}
	}
}

func TestStepNameDoesNotChangePolicyHold(t *testing.T) {
	for _, name := range []string{"recovery-unavailable", "recovery-available", "recovery-available-again", "notified", noticeRecorded, "notify-pending"} {
		t.Run(name, func(t *testing.T) {
			c, inc := nameFixture(t)
			ctx := t.Context()
			appendRows(t, c, inc, controlNote("recovery-unavailable", "replace: reason"), controlNote("notified", "message"), namedStart(name))
			if got, err := c.lastPolicyAssessment(ctx, inc.ID); err != nil || got != "replace: reason" {
				t.Errorf("hold %q err=%v", got, err)
			}
			before, err := c.store.AuditTrail(ctx, inc.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := c.notifyAddFirstHold(ctx, inc, "replace", "reason", "message"); err != nil {
				t.Fatal(err)
			}
			after, err := c.store.AuditTrail(ctx, inc.ID)
			if err != nil || len(after) != len(before) {
				t.Errorf("repeated hold or notification: %s err=%v", dump(after), err)
			}
		})
	}
}

// Comparable with TestStartedRungIsEscalatedNotSkipped. Construct the start
// and the hold of a first drain that did not read the checkpoint trail.
func TestStepNameDoesNotSkipAStartedRung(t *testing.T) {
	for _, name := range []string{"ordinary", "recover", "open", "escalate", "recycle-skipped", "quiesce-again", "start-again"} {
		t.Run(name, func(t *testing.T) {
			c, st, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
			b := cordonDrainThen("cloud-recycle", "platform.recycle_node", "cloud-replace")
			b.Steps = b.Steps[1:]
			b.Steps[0].Name = name
			if err := b.Validate(); err != nil {
				t.Fatal(err)
			}
			c.SetEngine(ladderEngine(t, recoverymode.Automatic, recoverymode.RemoveFirst, true, b, cordonDrainThen("cloud-replace", "platform.replace_node", "")))
			c.platform = &autoCloudPlatform{recycleRefused: true}
			id := openOn(t, c, "n1")
			inc := step(t, c, st, id, 1)
			if inc.State != types.StateEvaluating || inc.Playbook != b.Name || inc.StepIndex != 0 {
				t.Fatalf("unexpected first pass: %+v", inc)
			}
			if err := c.transition(t.Context(), inc, types.StateExecuting, "system", name, auditStepStartResult("platform.drain"), map[string]string{"action_id": actionID(inc)}); err != nil {
				t.Fatal(err)
			}
			if err := c.transition(t.Context(), inc, types.StateEvaluating, "system", name, errStepStartUnread.Error(), nil); err != nil {
				t.Fatal(err)
			}
			inc = mustIncident(t, st, id)
			started, err := c.rungStarted(t.Context(), inc, b)
			if err != nil {
				t.Fatal(err)
			}
			runUntil(t, c, st, id, func(inc *types.Incident) bool { return inc.Playbook == "cloud-replace" || inc.State.Halted() })
			got := mustIncident(t, st, id)
			if !started || got.Playbook != "cloud-replace" || got.Attempt != 1 {
				t.Error("expected counted escalation")
			}
		})
	}
}

func TestStepNameDoesNotHideReplacementOutcome(t *testing.T) {
	for _, name := range []string{"replace", "remove-first-delete-confirmed", "remove-first-restored", "successor-replaced"} {
		t.Run(name, func(t *testing.T) {
			c, inc := nameFixture(t)
			ctx := t.Context()
			result := auditStepOutcomeResult("platform.replace_node", false, true)
			outcome := &types.AuditEntry{FromState: types.StateExecuting, ToState: types.StateExecuting, Action: name, Result: result, Params: map[string]string{"action_id": actionID(inc)}}
			appendRows(t, c, inc, outcome)
			if got, err := c.findCloudReplacement(ctx, inc); err != nil || got == nil {
				t.Errorf("missing replacement: %v", err)
			}
			closeRow := &types.AuditEntry{FromState: types.StateVerifying, ToState: types.StateResolved, Actor: "system", Action: "resolve", Params: map[string]string{"infrastructure_evidence": "verified_replacement_node"}}
			trail := []*types.AuditEntry{outcome, closeRow}
			if verifiedResolution(inc, trail) != closeRow {
				t.Error("missing verified resolution")
			}
			claim, followers, err := releasedByClose(inc, closeRow.FromState, closeRow.ToState, closeRow.Action, closeRow.Params, func() ([]*types.AuditEntry, error) { return trail, nil })
			if err != nil || !claim || followers {
				t.Errorf("claim=%t followers=%t err=%v", claim, followers, err)
			}
		})
	}
}
