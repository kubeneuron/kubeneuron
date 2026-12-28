// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/evidence"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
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

// The start row of a replacement step called like the pool record, with the
// label and the pool of the node as params, must not count as the record.
func TestStepNameIsNoPoolRecord(t *testing.T) {
	onStores(t, func(t *testing.T, st switchedStore) {
		ctx := t.Context()
		c, inc := nameFixture(t)
		c = restartWith(t, c, st, labelledNodePlatform{})
		if err := st.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
		step := &playbook.Step{Name: replacementPoolAction, Action: "platform.replace_node",
			Params: map[string]string{"label": poolLabels[0].label, "pool": "gpu"}}
		start := stepRow(controlNote(step.Name, auditStepStartResult(step.Action)))
		start.Params = stepStartParams(inc, step)
		appendRows(t, c, inc, start)

		// The second call finds the record of the first.
		pin := machineOf("n1", "uid-n1")
		for range 2 {
			if err := c.recordReplacementPool(ctx, inc, pin); err != nil {
				t.Fatal(err)
			}
		}
		rows, err := st.AuditTrail(ctx, inc.ID)
		if err != nil {
			t.Fatal(err)
		}
		records := 0
		for _, e := range rows {
			if auditRow(e).Control(replacementPoolAction) && e.Params["pool"] == "gpu" && e.Params["node_uid"] == pin.NodeUID {
				records++
			}
		}
		if records != 1 {
			t.Errorf("%d records of the replaced node's pool, want one", records)
		}
	})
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

// namedStep are the rows a playbook step called name writes: its start, its
// outcome and its end. The params come from the playbook, so any key without
// the reserved prefix can be among them.
func namedStep(name string, params map[string]string) []*types.AuditEntry {
	step := &playbook.Step{Name: name, Action: "platform.drain", Params: params}
	start, outcome, end := namedStart(name), namedStart(name), namedStart(name)
	start.Params = stepStartParams(&types.Incident{ID: "inc"}, step)
	outcome.FromState, outcome.Result = types.StateExecuting, auditStepOutcomeResult(step.Action, false, true)
	end.FromState, end.ToState, end.Result = types.StateExecuting, types.StateEvaluating, "step completed"
	end.Params = withDetail(step.Params, "")
	return []*types.AuditEntry{start, outcome, end}
}

func withParams(e *types.AuditEntry, params map[string]string) *types.AuditEntry {
	e.Params = params
	return e
}

// Each of these writes one row unless the trail has it. A step called like
// the row, with the params the row is matched by, must not stand in for it.
func TestStepNameIsNoEarlierRecord(t *testing.T) {
	inTx := func(ctx context.Context, c *Controller, fn func(store.Tx) error) error {
		return c.store.WithTx(ctx, fn)
	}
	pin := machineOf("n1", "uid-n1")
	sig := types.Signal{Class: types.ClassECCDBE, Source: types.SourceAgentEvent, Target: types.Target{Node: "n1", GPUUUID: "GPU-1", PCIAddr: "0000:01:00.0"}}
	signal := map[string]string{"signal_class": string(sig.Class), "signal_gpu_uuid": sig.Target.GPUUUID, "signal_pci_addr": sig.Target.PCIAddr}
	for name, tc := range map[string]struct {
		params map[string]string
		record func(context.Context, *Controller, *types.Incident) error
	}{
		uncordonFailedAction: {map[string]string{"node": "n1"}, func(ctx context.Context, c *Controller, inc *types.Incident) error {
			return c.recordUncordonFailed(ctx, "n1", inc, true)
		}},
		withdrawnAction: {map[string]string{approvalRoundParam: "1"}, func(ctx context.Context, c *Controller, inc *types.Incident) error {
			inc.ApprovalEpoch = 1
			return c.announceWithdrawal(ctx, inc, "cordon")
		}},
		signalBeforeStepAction: {signal, func(ctx context.Context, c *Controller, inc *types.Incident) error {
			return inTx(ctx, c, func(tx store.Tx) error { return recordSignalBeforeStep(ctx, tx, inc, sig) })
		}},
		"agent-device-signal": {map[string]string{"gpu_uuid": sig.Target.GPUUUID}, func(ctx context.Context, c *Controller, inc *types.Incident) error {
			return inTx(ctx, c, func(tx store.Tx) error { return recordAgentDeviceJoin(ctx, tx, inc, sig) })
		}},
		replacedNodeSignalAction: {signal, func(ctx context.Context, c *Controller, inc *types.Incident) error {
			return inTx(ctx, c, func(tx store.Tx) error {
				inc.RemoveFirst = &types.RemoveFirstRecord{RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: "op-1"}}
				_, err := c.recordReplacedNodeSignal(ctx, tx, inc, sig, signalNode{read: true, identity: &pin, uid: pin.NodeUID}, false, "")
				return err
			})
		}},
		replacedDevicesAction: {map[string]string{"node_uid": pin.NodeUID}, func(ctx context.Context, c *Controller, inc *types.Incident) error {
			return c.recordReplacedNodeDevices(ctx, inc, pin)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			c, inc := nameFixture(t)
			ctx := t.Context()
			appendRows(t, c, inc, namedStep(name, tc.params)...)
			if name == withdrawnAction {
				// The request of such a step names its round by itself.
				request := withParams(namedStart(name), tc.params)
				request.ToState, request.Result = types.StateAwaitingApproval, "step requires human approval"
				appendRows(t, c, inc, request)
			}
			// The second record finds the first.
			for range 2 {
				if err := tc.record(ctx, c, inc); err != nil {
					t.Fatal(err)
				}
			}
			var control int
			rows, err := c.store.AuditTrail(ctx, inc.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range rows {
				if e.Action == name && !auditRow(e).StepNamed() {
					control++
				}
			}
			if control != 1 {
				t.Errorf("%d rows of the controller, want one%s", control, dump(rows))
			}
		})
	}
}

// While the deletion of its machine is not confirmed, a replacement asks a
// person once to check a signal of that machine other than a cloud
// interruption. A step called like the row of that signal, with the params of
// the row, must not leave the notice out.
func TestStepNameKeepsTheNoticeToCheckASignal(t *testing.T) {
	onStores(t, func(t *testing.T, st switchedStore) {
		ctx := t.Context()
		inc := removingFirst(types.StateExecuting, 1, cloud.RemoveFirstDeleting, "", machineOf("node-a", "uid-a"), "i-uid-a")
		c, _, _, _ := replacedNodeFixture(t, inc)
		c = restartWith(t, c, st, c.platform)
		if err := st.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
		sig := eccAlert("node-a", "GPU-1")
		sig.Target.PCIAddr = "0000:01:00.0"
		appendRows(t, c, inc, namedStep(replacedNodeSignalAction, map[string]string{
			"signal_class": string(sig.Class), "signal_gpu_uuid": sig.Target.GPUUUID, "signal_pci_addr": sig.Target.PCIAddr,
		})...)

		// The second report finds the row of the first.
		for range 2 {
			if err := c.ingest(ctx, sig); err != nil {
				t.Fatal(err)
			}
		}
		rec := c.notifier.(*recordingNotifier)
		eventually(t, "one notice to check the signal", func() bool {
			return notifications(rec, inc.ID, notify.EventActionTaken, removalNoticeText("ecc-dbe", "node-a")) == 1
		})
		c.sweepPendingNotices(ctx)
		if kinds := rec.kinds(); len(kinds) != 1 {
			t.Errorf("sent %v, want the notice alone", kinds)
		}
	})
}

// The notice that a replacement waits is stored once for each operation.
func TestStepNameIsNoGrowthNotice(t *testing.T) {
	c, inc := nameFixture(t)
	inc.RemoveFirst = &types.RemoveFirstRecord{RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: "op-1"}, Reason: "held"}
	queued := func() (notice *storedNotice) {
		t.Helper()
		if err := c.store.WithTx(t.Context(), func(tx store.Tx) (err error) {
			notice, err = c.queueGrowthNotice(t.Context(), tx, inc)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return notice
	}
	params := map[string]string{"operation": "op-1"}
	appendRows(t, c, inc, namedStep(growthHoldAction, params)...)
	if queued() == nil {
		t.Error("a step kept the notice from being stored")
	}
	appendRows(t, c, inc, withParams(controlNote(growthHoldAction, "held"), params))
	if queued() != nil {
		t.Error("the notice is stored again after its row")
	}
}

func TestStepNameDropsNoNotice(t *testing.T) {
	params := map[string]string{"operation": "op-1", "pool": "train"}
	poolAlone := map[string]string{"pool": "train"}
	row := func(name string) []*types.AuditEntry {
		return []*types.AuditEntry{withParams(controlNote(name, "size"), params)}
	}
	for name, tc := range map[string]struct {
		rows [][]*types.AuditEntry
		want bool
	}{
		"a step called as the dropped notice":  {[][]*types.AuditEntry{namedStep(successorNoticeDroppedAction, params)}, false},
		"a step called as the unrecorded size": {[][]*types.AuditEntry{namedStep(poolSizeNotSetAction, params), row(poolSizeSetAction)}, false},
		"a step called as the recorded size":   {[][]*types.AuditEntry{row(poolSizeNotSetAction), namedStep(poolSizeSetAction, params)}, false},
		"the same with the pool alone":         {[][]*types.AuditEntry{row(poolSizeNotSetAction), namedStep(poolSizeSetAction, poolAlone)}, false},
		"the dropped notice":                   {[][]*types.AuditEntry{row(successorNoticeDroppedAction)}, true},
		"the size recorded since":              {[][]*types.AuditEntry{row(poolSizeNotSetAction), row(poolSizeSetAction)}, true},
	} {
		t.Run(name, func(t *testing.T) {
			c, inc := nameFixture(t)
			appendRows(t, c, inc, slices.Concat(tc.rows...)...)
			got, err := c.noticeDropped(t.Context(), notify.EventPoolSizeNotRecorded, inc.ID, "op-1", "train")
			if err != nil || got != tc.want {
				t.Errorf("dropped %v, %v, want %v", got, err, tc.want)
			}
		})
	}
}

func TestStepNameIsNoInterruption(t *testing.T) {
	notice, err := json.Marshal(interruptionNotice{Kind: cloud.InterruptionRebalance, Key: "key"})
	if err != nil {
		t.Fatal(err)
	}
	params := map[string]string{"key": "key", "interruption": string(notice)}
	open := withParams(controlNote(InterruptionAction, "the cloud reported it"), params)
	if notices, closed := recordedInterruptions(append(namedStep(InterruptionAction, params), namedStep(interruptionNoticeEndedAction, params)...)); len(notices) != 0 || len(closed) != 0 {
		t.Errorf("steps read as notices %v, ended %v", notices, closed)
	}
	end := withParams(controlNote(interruptionNoticeEndedAction, "the cloud reported its end"), params)
	if notices, closed := recordedInterruptions([]*types.AuditEntry{open, end}); len(notices) != 1 || !closed["key"] {
		t.Errorf("notices %v, ended %v, want one that ended", notices, closed)
	}
}

func TestStepNameIsNoAuthorisedPool(t *testing.T) {
	actor := policyActor("auto")
	rows := namedStep(policyAuthorisedAction, map[string]string{"pool_label": "pool", "pool": "other"})
	rows[0].Actor = actor
	if got := policyStarts(rows)[actor]; !got.authorised || got.pool != nil {
		t.Errorf("start %+v, want a start without a pool", got)
	}
}

func TestStepNameIsNoReplacementRecord(t *testing.T) {
	c, inc := nameFixture(t)
	params := map[string]string{"provider_id": "aws:///zone/i-new"}
	if ownerFoundInstance(inc, namedStep(replacementInstanceAction, params), params["provider_id"]) {
		t.Error("a step names the new instance")
	}
	if !ownerFoundInstance(inc, []*types.AuditEntry{withParams(controlNote(replacementInstanceAction, "the pool"), params)}, params["provider_id"]) {
		t.Error("the row of the new instance is not read")
	}

	pin := machineOf("n1", "uid-n1")
	inc.CloudIdentity = &pin
	outcome := controlNote("replace", auditStepOutcomeResult("platform.replace_node", false, true))
	outcome.FromState, outcome.ToState = types.StateExecuting, types.StateExecuting
	devices := map[string]string{"node_uid": pin.NodeUID, "devices": "false", "device_count": "0"}
	got := cloudReplacementFromTrail(inc, append([]*types.AuditEntry{outcome}, namedStep(replacedDevicesAction, devices)...))
	if got == nil || got.noDevices {
		t.Errorf("replacement %+v, want one that expects devices", got)
	}
	got = cloudReplacementFromTrail(inc, []*types.AuditEntry{outcome, withParams(controlNote(replacedDevicesAction, "the agent"), devices)})
	if got == nil || !got.noDevices {
		t.Errorf("replacement %+v, want one without devices", got)
	}

	// Without a recycle there is nothing to verify.
	pinned := map[string]string{"instance_id": pin.InstanceID, "boot_id": pin.BootID, "previous_boot_id": "before"}
	appendRows(t, c, inc, namedStep("cloud-pin-updated", pinned)...)
	if ok, why := c.verifyRecycledInventory(t.Context(), inc); ok || why != "cloud recovery awaits a verified recycle" {
		t.Errorf("verified %v, %q", ok, why)
	}
}

func TestStepNameAddsNoSignalToAHandOver(t *testing.T) {
	c, inc := nameFixture(t)
	inc.RemoveFirst = &types.RemoveFirstRecord{RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: "op-1"}}
	params := map[string]string{removalParam: removalUnconfirmed, "signal_class": "thermal"}
	appendRows(t, c, inc, namedStep(replacedNodeSignalAction, params)...)
	if note := c.removingSignalNote(t.Context(), inc); note != "" {
		t.Errorf("note %q for a step", note)
	}
	appendRows(t, c, inc, withParams(controlNote(replacedNodeSignalAction, "was reported"), params))
	if note := c.removingSignalNote(t.Context(), inc); !strings.Contains(note, "thermal") {
		t.Errorf("note %q, want the recorded signal", note)
	}
}

// The outcome of a cloud step is written on its own, without a check of the
// incident's state, so a controller held up between the step and that write
// can write it after the next leader found the recycle done and went on to
// verify. In a step called like the note of what verification waits for, that
// row must not make the next leader write the same note again. This order comes
// from reading the code: the test appends the rows, it runs one controller.
func TestLateStepOutcomeDoesNotRepeatTheVerifyWait(t *testing.T) {
	onStores(t, func(t *testing.T, st switchedStore) {
		ctx := t.Context()
		c, inc := nameFixture(t)
		c = restartWith(t, c, st, labelledNodePlatform{})
		inc.State = types.StateVerifying
		if err := st.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
		step := &playbook.Step{Name: verifyWaitAction, Action: "platform.recycle_node"}
		start := stepRow(controlNote(step.Name, auditStepStartResult(step.Action)))
		start.Params = stepStartParams(inc, step)
		verifying := controlNote("recover-confirmed-recycle", "the recycle already ran before the restart")
		verifying.ToState = types.StateVerifying
		appendRows(t, c, inc, start, verifying)

		const reason = "node n1 is not Ready"
		if err := c.noteVerifyWait(ctx, inc, reason); err != nil {
			t.Fatal(err)
		}
		late := stepRow(controlNote(step.Name, auditStepOutcomeResult(step.Action, false, true)))
		late.Params = map[string]string{"action_id": actionID(inc)}
		appendRows(t, c, inc, late)
		if err := c.noteVerifyWait(ctx, inc, reason); err != nil {
			t.Fatal(err)
		}

		rows, err := st.AuditTrail(ctx, inc.ID)
		if err != nil {
			t.Fatal(err)
		}
		notes := 0
		for _, e := range rows {
			if auditRow(e).Control(verifyWaitAction) && e.Result == reason {
				notes++
			}
		}
		if notes != 1 {
			t.Errorf("%d notes of the same wait, want one%s", notes, dump(rows))
		}
	})
}

// The rows as v1.0.0-rc.2 writes them, in every state of an incident with work
// left. An incident of an earlier release keeps them. v1.0.0-rc.1 writes the
// same rows, except that it has none of a replaced node and stores a policy's
// authorisation without parameters.
func TestRecordsOfEarlierReleasesAreRead(t *testing.T) {
	pin := machineOf("n1", "uid-n1")
	sig := types.Signal{Class: types.ClassECCDBE, Source: types.SourceAgentEvent, Severity: types.SeverityCritical,
		Target: types.Target{Node: "n1", GPUUUID: "GPU-1", PCIAddr: "0000:01:00.0"}}
	const health, key = "aws-eventbridge:health/ec2-scheduled-change", "aws-eventbridge:event/i-1"
	notice, err := json.Marshal(interruptionNotice{Kind: cloud.InterruptionScheduledMaintenance, Source: health, Key: key, Once: true,
		Deadline: time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC), SeenAt: time.Date(2026, 1, 2, 0, 1, 0, 0, time.UTC), At: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []types.IncidentState{types.StateEvaluating, types.StateAwaitingApproval, types.StateExecuting, types.StateVerifying} {
		t.Run(string(state), func(t *testing.T) {
			c, inc := nameFixture(t)
			ctx := t.Context()
			inc.State, inc.CloudIdentity = state, &pin
			row := func(actor, action, result string, params map[string]string) *types.AuditEntry {
				return &types.AuditEntry{IncidentID: inc.ID, Time: time.Now(), FromState: state, ToState: state, Actor: actor, Action: action, Result: result, Params: params}
			}
			joined := row("system", "agent-device-signal", "Device signal joined the open node incident for the same class.",
				map[string]string{"gpu_uuid": "GPU-1", "source": "agent-event"})
			signal := row("system", "replaced-node-signal", "ecc-dbe was reported for n1 after this incident removed its machine. It is recorded here and no separate incident was opened",
				map[string]string{"signal_class": string(sig.Class), "signal_source": "agent-event", "signal_severity": "critical", "signal_node_uid": pin.NodeUID, "signal_gpu_uuid": "GPU-1", "signal_pci_addr": sig.Target.PCIAddr})
			devices := row("system", "replaced-node-devices", "the agent on n1 never reported nvidia accelerators; the new node is checked by its readiness and advertised accelerators unless it reports devices",
				map[string]string{"node": "n1", "node_uid": pin.NodeUID, "vendor": "nvidia", "devices": "false", "device_count": "0"})
			wait := row("system", "verify-waiting", "node n1 is not Ready", nil)
			repinned := row("system", "cloud-pin-updated", "pin updated after verified recycle; recovery remains unverified",
				map[string]string{"previous_boot_id": "before", "boot_id": pin.BootID, "instance_id": pin.InstanceID})
			stored := []*types.AuditEntry{joined, signal, devices, wait, repinned}
			appendRows(t, c, inc, stored...)
			before, err := c.store.AuditTrail(ctx, inc.ID)
			if err != nil {
				t.Fatal(err)
			}

			if err := c.store.WithTx(ctx, func(tx store.Tx) error {
				if err := recordAgentDeviceJoin(ctx, tx, inc, sig); err != nil {
					return err
				}
				_, err := c.recordReplacedNodeSignal(ctx, tx, inc, sig, signalNode{read: true, identity: &pin, uid: pin.NodeUID}, false, "")
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if err := c.recordReplacedNodeDevices(ctx, inc, pin); err != nil {
				t.Fatal(err)
			}
			if err := c.noteVerifyWait(ctx, inc, wait.Result); err != nil {
				t.Fatal(err)
			}
			rows, err := c.store.AuditTrail(ctx, inc.ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != len(before) {
				t.Errorf("%d rows, want the %d stored ones%s", len(rows), len(before), dump(rows))
			}
			if ok, why := c.verifyRecycledInventory(ctx, inc); ok || why == "cloud recovery awaits a verified recycle" {
				t.Errorf("verified %v, %q: the recycle is not read", ok, why)
			}

			outcome := controlNote("replace", auditStepOutcomeResult("platform.replace_node", false, true))
			outcome.FromState, outcome.ToState = types.StateExecuting, types.StateExecuting
			if got := cloudReplacementFromTrail(inc, []*types.AuditEntry{outcome, devices}); got == nil || !got.noDevices {
				t.Errorf("replacement %+v, want one without devices", got)
			}
			instance := row("system", "replacement-instance", "the pool of n1 lists one new instance after the resize",
				map[string]string{"node": "n1", "provider_id": "aws:///zone/i-new"})
			if !ownerFoundInstance(inc, []*types.AuditEntry{instance}, "aws:///zone/i-new") {
				t.Error("the row of the new instance is not read")
			}
			open := row("system", "interruption", "the cloud announced scheduled-maintenance (deadline 2026-01-03T00:00:00Z), read from "+health, map[string]string{"interruption": string(notice)})
			end := row("system", "interruption-notice-ended", "the cloud reported the scheduled-maintenance from "+health+" over ("+health+")", map[string]string{"key": key})
			if notices, closed := recordedInterruptions([]*types.AuditEntry{open, end}); len(notices) != 1 || !closed[key] {
				t.Errorf("notices %v, ended %v, want one that ended", notices, closed)
			}
			actor := policyActor("auto")
			start := namedStart("drain")
			start.Actor = actor
			authorised := row(actor, "policy-authorised", "authorised by policy auto: automatic mode declared enabled by an operator at 2026-01-02T00:00:00Z in generation 3, observed at 2026-01-02T00:05:00Z: drain",
				map[string]string{"pool_label": "pool", "pool": "train", "config_digest": "digest"})
			if got := policyStarts([]*types.AuditEntry{start, authorised})[actor]; got.pool == nil || got.pool.pool != "train" {
				t.Errorf("start %+v, want one in the recorded pool", got)
			}
		})
	}
}

// rejectedStep is the row that hands over a step which actor rejected.
// v1.0.0-rc.1 stored it without the decision, with the state of the node at
// most.
func rejectedStep(name, actor string, params map[string]string) *types.AuditEntry {
	return &types.AuditEntry{Time: time.Now(), Actor: actor, Action: name, FromState: types.StateAwaitingApproval,
		ToState: types.StateNeedsHuman, Result: "approval rejected", Params: params}
}

// The person who rejected the step can be called system, like the controller.
func rejectedSteps(name string) map[string]*types.AuditEntry {
	conditions := map[string]string{"node_conditions": "{}"}
	return map[string]*types.AuditEntry{
		"by system":                      rejectedStep(name, "system", nil),
		"by system, with conditions":     rejectedStep(name, "system", conditions),
		"by system, with the decision":   rejectedStep(name, "system", map[string]string{"approval_decision": "rejected"}),
		"by another, without conditions": rejectedStep(name, "Pat", nil),
		"by another, with conditions":    rejectedStep(name, "Pat", conditions),
	}
}

func TestRejectedStepIsNoApprovalExpiry(t *testing.T) {
	expired := rejectedStep("approval-expired", "system", nil)
	expired.Result = "approval of step drain on node n1 expired without a decision, so the step was not run."
	rows := rejectedSteps("approval-expired")
	rows["the expiry"] = expired
	for name, row := range rows {
		t.Run(name, func(t *testing.T) {
			c, inc := nameFixture(t)
			inc.State, inc.ApprovalEpoch = types.StateNeedsHuman, 1
			if err := c.store.UpdateIncident(t.Context(), inc); err != nil {
				t.Fatal(err)
			}
			appendRows(t, c, inc, row)
			want := "changed since"
			if row == expired {
				want = "expired"
			}
			err := c.DecideApproval(t.Context(), inc.ID, "actor", "cli", types.ApprovalApproved, 2, "", "")
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("got %v, want %q", err, want)
			}
		})
	}
}

// A rejected step is no first read that found no Node, so the next read is
// the first one and does not end the incident.
func TestRejectedStepIsNoMissingNode(t *testing.T) {
	for name, row := range rejectedSteps(nodeNotFoundAction) {
		t.Run(name, func(t *testing.T) {
			c, st, p, _, id := awaitingDrain(t)
			inc := mustIncident(t, st, id)
			appendRows(t, c, inc, row)
			inc.State = types.StateNeedsHuman
			if err := st.UpdateIncident(t.Context(), inc); err != nil {
				t.Fatal(err)
			}
			confirmNodeGoneAfter(t, 0)
			p.removeOutside("n1", false)
			c.resolveIncidentsOnVanishedNodes(t.Context())
			inc, entries := mustIncident(t, st, id), trail(t, st, id)
			if inc.State != types.StateNeedsHuman || countActions(entries, nodeNotFoundAction) != 2 {
				t.Fatalf("state = %s, want NEEDS_HUMAN and the first read recorded%s", inc.State, dump(entries))
			}
			c.resolveIncidentsOnVanishedNodes(t.Context())
			if inc := mustIncident(t, st, id); inc.State != types.StateSuperseded {
				t.Errorf("state = %s after the second read, want SUPERSEDED%s", inc.State, dump(trail(t, st, id)))
			}
		})
	}
}
