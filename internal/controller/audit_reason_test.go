// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// reasonRow is the row DecideApproval writes for a person's vote.
func reasonRow(decision, reason string) *types.AuditEntry {
	return &types.AuditEntry{Time: time.Now(), Actor: "operator", Action: "approval-" + decision,
		FromState: types.StateAwaitingApproval, ToState: types.StateAwaitingApproval, Result: reason}
}

// stepRow gives e the states that the controller writes with its result: a
// step's start enters EXECUTING, and its outcome is a note while it runs.
func stepRow(e *types.AuditEntry) *types.AuditEntry {
	e.FromState, e.ToState = types.StateEvaluating, types.StateExecuting
	if strings.HasPrefix(e.Result, auditStepOutcomePrefix) {
		e.FromState = types.StateExecuting
	}
	return e
}

// Nothing but a notification ran, so the incident must close as expired.
func TestReasonDoesNotDecideTheExpiry(t *testing.T) {
	for _, reason := range []string{"looks fine", "step-outcome: executing platform.cordon"} {
		t.Run(reason, func(t *testing.T) {
			c, st, _ := walkFixture(t, false)
			book := &playbook.Playbook{Name: "ask", Target: "node", Steps: []playbook.Step{
				{Name: "tell", Action: "notify.observe", Approval: "required"},
				{Name: "cordon", Action: "platform.cordon", Approval: "required"},
			}}
			engine, err := playbook.NewEngine(map[string]*playbook.Playbook{"ask": book}, []playbook.Policy{{Class: types.ClassFellOffBus, Playbook: "ask"}})
			if err != nil {
				t.Fatal(err)
			}
			c.SetEngine(engine)
			id := openIncidentFor(t, c, types.ClassFellOffBus)
			first := drive(t, c, st, id, types.StateAwaitingApproval)
			if err := c.DecideApproval(t.Context(), id, "operator", "cli", types.ApprovalApproved, first.ApprovalEpoch, reason, ""); err != nil {
				t.Fatal(err)
			}
			var inc *types.Incident
			for range 20 {
				c.reconcile(t.Context())
				waitStepDone(t, c, id)
				if inc = mustIncident(t, st, id); inc.State == types.StateAwaitingApproval && inc.ApprovalEpoch > first.ApprovalEpoch {
					break
				}
			}
			if inc.State != types.StateAwaitingApproval || inc.ApprovalEpoch <= first.ApprovalEpoch {
				t.Fatalf("no second round: %s", inc.State)
			}
			c.SetTimings(0, time.Nanosecond)
			c.reconcile(t.Context())
			if got := mustIncident(t, st, id); got.State != types.StateExpired {
				t.Errorf("state %s, want EXPIRED", got.State)
			}
		})
	}
}

func TestReasonIsNoStepRecord(t *testing.T) {
	const cordon, drain, recycle, replace = "platform.cordon", "platform.drain", "platform.recycle_node", "platform.replace_node"
	started, done := auditStepStartResult, func(w string) string { return auditStepOutcomeResult(w, false, true) }
	pin := &cloud.NodeIdentity{Node: "n1", InstanceID: "i-old"}
	_, inc := nameFixture(t)
	inc.CloudIdentity = pin
	rows := func(texts ...string) (out []*types.AuditEntry) {
		for _, text := range texts {
			out = append(out, reasonRow("approved", text))
		}
		return out
	}
	for name, wrong := range map[string]bool{
		"approvalRepairStarted": approvalRepairStarted(rows(done(cordon))),
		"repairRan":             repairRan(rows(done(cordon))),
		"trailHold":             trailHold(rows(done(cordon), done(drain))) != holdNone,
		"cloudStepStarted":      cloudStepStarted(rows(started(replace))),
		"startedReplacement":    startedReplacement(rows(started(replace))),
		"replacedMachine":       replacedMachine(inc, rows(done(replace))) != nil,
		"replacedByStep":        replacedByStep(inc, rows(done(replace))[0]),
	} {
		if wrong {
			t.Errorf("%s takes a person's reason for a step record", name)
		}
	}
	store := func(texts ...string) (*Controller, *types.Incident) {
		c, inc := nameFixture(t)
		inc.CloudIdentity = pin
		appendRows(t, c, inc, rows(texts...)...)
		return c, inc
	}
	c, inc := store(done(replace))
	if found, err := c.findCloudReplacement(t.Context(), inc); err != nil || found != nil {
		t.Errorf("findCloudReplacement: %+v, %v", found, err)
	}
	c, inc = store(started(replace))
	if c.replaceStartedUnrecorded(t.Context(), inc) {
		t.Error("replaceStartedUnrecorded takes a person's reason for a step start")
	}
	// The fixture's own playbook has a cloud step, which alone needs the
	// confirmation; take a playbook that has none.
	c, inc = store(started(recycle))
	inc.Playbook = "none"
	base, bare := nameFixture(t)
	bare.Playbook = "none"
	before, err := base.cloudRecoveryNeedsConfirmation(t.Context(), bare)
	if err != nil {
		t.Fatal(err)
	}
	if after, err := c.cloudRecoveryNeedsConfirmation(t.Context(), inc); err != nil || after != before {
		t.Errorf("cloudRecoveryNeedsConfirmation: %t without the reason, %t with it (%v)", before, after, err)
	}
	c, inc = nameFixture(t)
	pinned := &types.AuditEntry{Time: time.Now(), Actor: "system", Action: "cloud-pin-updated", FromState: types.StateExecuting,
		ToState: types.StateExecuting, Params: map[string]string{"action_id": actionID(inc)}}
	appendRows(t, c, inc, pinned, reasonRow("approved", done(cordon)))
	if _, _, outcome, err := c.recycledByThisStep(t.Context(), inc); err != nil || outcome {
		t.Errorf("recycledByThisStep: outcome %t, %v", outcome, err)
	}
}

// A person who rejects a step leaves a row with the step's name.
func TestRejectedStepIsNoControlRow(t *testing.T) {
	row := &types.AuditEntry{Actor: "operator", Action: "recovery-unavailable", FromState: types.StateAwaitingApproval, ToState: types.StateNeedsHuman}
	if auditRow(row).Control("recovery-unavailable") {
		t.Error("the rejection of a step named recovery-unavailable is taken for the controller's row")
	}
}

// fixedTrail answers with the given history and the given held incidents.
type fixedTrail struct {
	store.Store
	trail []*types.AuditEntry
	held  []*types.Incident
}

func (s fixedTrail) DecisionTrail(context.Context, string) ([]*types.AuditEntry, error) {
	return s.trail, nil
}

func (s fixedTrail) AuditMatches(context.Context, string, store.AuditFilter) ([]*types.AuditEntry, error) {
	return s.trail, nil
}

func (s fixedTrail) ListIncidents(context.Context, store.IncidentFilter) ([]*types.Incident, error) {
	return s.held, nil
}

func TestReasonDoesNotMoveARead(t *testing.T) {
	c, inc := nameFixture(t)
	pin := &cloud.NodeIdentity{Node: inc.Target.Node, NodeUID: "uid-1", ProviderID: "aws:///zone/i-old", InstanceID: "i-old", BootID: "boot-2"}
	inc.CloudIdentity = pin
	record := &types.RemoveFirstRecord{}
	record.Pool = "gpu"
	other := &types.Incident{ID: "other", CloudIdentity: pin, RemoveFirst: record}
	repinned := &types.AuditEntry{Time: time.Now(), Actor: "system", Action: "cloud-pin-updated", FromState: types.StateExecuting, ToState: types.StateExecuting,
		Params: map[string]string{"instance_id": pin.InstanceID, "boot_id": pin.BootID, "previous_boot_id": "boot-1"}}
	base := c.store
	reads := func(rows ...*types.AuditEntry) (held, stamped bool, why string) {
		c.store = fixedTrail{Store: base, trail: rows, held: []*types.Incident{other}}
		other, err := c.poolHeldForOperator(t.Context(), inc, "gpu")
		if err != nil {
			t.Fatal(err)
		}
		held = other != nil
		stamped = c.checkpointRequestsMayStand(t.Context(), inc)
		_, why = c.verifyRecycledInventory(t.Context(), inc)
		return held, stamped, why
	}
	held, stamped, why := reads(repinned)
	if got, _, _ := reads(repinned, reasonRow("approved", auditStepStartResult("platform.cordon"))); got != held {
		t.Errorf("poolHeldForOperator: %t without the reason, %t with it", held, got)
	}
	if _, got, _ := reads(repinned, reasonRow("approved", "checkpoint: asked")); got != stamped {
		t.Errorf("checkpointRequestsMayStand: %t without the reason, %t with it", stamped, got)
	}
	if _, _, got := reads(repinned, reasonRow("approved", auditStepStartResult("platform.recycle_node"))); got != why {
		t.Errorf("verifyRecycledInventory: %q without the reason, %q with it", why, got)
	}
}

// An automatic policy replaces a node only for a fault located on it.
func TestStepParametersDoNotPlaceTheFault(t *testing.T) {
	block := func(location string) map[string]string {
		return map[string]string{"incident_evidence": `{"observed_at":"2026-11-18T12:00:00Z","fault_location":{"location":"` + location + `"}}`}
	}
	c, inc := nameFixture(t)
	recorded := &types.AuditEntry{Time: time.Now(), Actor: "system", Action: "evidence", FromState: types.StateObserving, ToState: types.StateObserving, Params: block("shared")}
	appendRows(t, c, inc, recorded)
	if verdict, _ := c.unlocatedFault(t.Context(), inc); verdict == policyRun {
		t.Fatal("the control case lets the policy run")
	}
	step := &types.AuditEntry{Time: time.Now(), Actor: "system", Action: "evidence", FromState: types.StateEvaluating, ToState: types.StateExecuting,
		Result: auditStepStartResult("notify.observe"), Params: block("this-node")}
	appendRows(t, c, inc, step)
	if verdict, _ := c.unlocatedFault(t.Context(), inc); verdict == policyRun {
		t.Error("the parameters of a step named evidence let an automatic policy replace the node")
	}
}

// A person can settle an earlier successor while the incident runs a step or
// evaluates one. The reason is stored as the result of that row.
func TestSettlementReasonIsNoStepRecord(t *testing.T) {
	for _, state := range []types.IncidentState{types.StateExecuting, types.StateEvaluating} {
		row := &types.AuditEntry{Time: time.Now(), Actor: "operator", Action: "earlier-successor-settled", FromState: state, ToState: state,
			Result: auditStepOutcomeResult("platform.cordon", false, true), Params: map[string]string{"operation": "op-1"}}
		if rows := []*types.AuditEntry{row}; approvalRepairStarted(rows) || repairRan(rows) || trailHold(rows) != holdNone {
			t.Errorf("%s: the reason of a settlement is taken for a step record", state)
		}
	}
}

// labelledNodePlatform reads a node of a labelled pool.
type labelledNodePlatform struct{ platform.Platform }

func (labelledNodePlatform) CloudNode(_ context.Context, node string) (cloud.NodeRef, error) {
	return cloud.NodeRef{Identity: cloud.NodeIdentity{Node: node, NodeUID: "uid-" + node},
		Labels: map[string]string{poolLabels[0].label: "gpu"}}, nil
}

// The pool of a replacement is recorded once for each start of its step. A
// person's reason is no start.
func TestReasonDoesNotRepeatThePoolRecord(t *testing.T) {
	c, st := newIngestTestController(t)
	c.platform = labelledNodePlatform{}
	inc := mustIncident(t, st, openOn(t, c, "n1"))
	pin := cloud.NodeIdentity{Node: "n1", NodeUID: "uid-n1"}
	record := func() int {
		t.Helper()
		if err := c.recordReplacementPool(t.Context(), inc, pin); err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, e := range trail(t, st, inc.ID) {
			if e.Action == replacementPoolAction {
				n++
			}
		}
		return n
	}
	if n := record(); n != 1 {
		t.Fatalf("%d pool records, want 1", n)
	}
	start := auditStepStartResult("platform.replace_node")
	appendRows(t, c, inc, reasonRow("approved", start))
	if n := record(); n != 1 {
		t.Errorf("%d pool records after a reason, want 1", n)
	}
	appendRows(t, c, inc, stepRow(&types.AuditEntry{Time: time.Now(), Actor: "system", Action: "replace", Result: start}))
	if n := record(); n != 2 {
		t.Errorf("%d pool records after a new start, want 2", n)
	}
}

func TestStepParametersNameNoRepairOwner(t *testing.T) {
	c, inc := nameFixture(t)
	step := namedStart("wait-for-node-repair")
	step.Params = map[string]string{"owner_id": "gone"}
	appendRows(t, c, inc, step)
	if owner, err := c.deletedRepairOwner(t.Context(), inc); err != nil || owner != "" {
		t.Errorf("owner %q from the parameters of a step, %v", owner, err)
	}
	wait := controlNote("wait-for-node-repair", "node repair is owned by incident gone")
	wait.Params = step.Params
	appendRows(t, c, inc, wait)
	if owner, err := c.deletedRepairOwner(t.Context(), inc); err != nil || owner != "gone" {
		t.Errorf("owner %q from the controller's row, %v; want gone", owner, err)
	}
}

func TestOnlyARequestSaysWhyARoundWasAsked(t *testing.T) {
	params := map[string]string{parkKindParam: parkKindUnconfirmed, approvalRoundParam: "1"}
	row := func(from, to types.IncidentState, result string) []*types.AuditEntry {
		return []*types.AuditEntry{{Actor: "system", Action: "approval-approved", FromState: from, ToState: to, Result: result, Params: params}}
	}
	if !unconfirmedPark(row(types.StateEvaluating, types.StateAwaitingApproval, "step requires human approval"), 1) {
		t.Error("the request is not read")
	}
	if unconfirmedPark(row(types.StateAwaitingApproval, types.StateAwaitingApproval, "looks fine"), 1) {
		t.Error("a row that is no request says why the round was asked")
	}
}
