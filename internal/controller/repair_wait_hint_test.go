// SPDX-License-Identifier: Apache-2.0
package controller

import (
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A follower waiting for the repair of its node is told, once the owner is
// with a person, that closing the owner ends the wait; not while the owner
// works, and the wait is gone once the owner is closed.
func TestNodeRepairWaitSaysTheOwnerWaitsForAPerson(t *testing.T) {
	ctx := t.Context()
	p := newSuccessorPlatform()
	c, st, _ := successorFixture(t, recoverymode.Approval, p, recoverymode.RemoveFirst)
	configureRepairClasses(t, c)
	owner := openIncidentFor(t, c, types.ClassFellOffBus)
	parked := drive(t, c, st, owner, types.StateAwaitingApproval)
	sig := signal(types.ClassAcceleratorFault, "n1", "")
	if err := c.IngestSignal(ctx, sig); err != nil {
		t.Fatal(err)
	}
	other, err := st.GetOpenIncident(ctx, sig.Target, sig.Class)
	if err != nil {
		t.Fatal(err)
	}
	follower := other.ID
	step(t, c, st, follower, 8)
	shown := func() (*types.RecoveryAvailability, string) {
		t.Helper()
		waiting := types.RecoveryAvailabilityFromAudit(trail(t, st, follower))
		if waiting == nil || waiting.Source != "node-repair" {
			return waiting, ""
		}
		return waiting, mustIncident(t, st, waiting.OwnerID).RepairWaitHint(waiting.Source)
	}
	waiting, hint := shown()
	if waiting == nil || waiting.Source != "node-repair" || waiting.OwnerID != owner {
		t.Fatalf("follower shows %+v, want the wait for %s", waiting, owner)
	}
	if hint != "" {
		t.Fatalf("hint while the owner works: %q", hint)
	}
	c.SetTimings(0, time.Nanosecond)
	if err := c.advance(ctx, parked); err != nil {
		t.Fatal(err)
	}
	c.SetTimings(0, time.Hour)
	if got := mustIncident(t, st, owner).State; got != types.StateNeedsHuman {
		t.Fatalf("owner after expiry = %s", got)
	}
	step(t, c, st, follower, 8)
	if got := mustIncident(t, st, follower).State; got != types.StateEvaluating {
		t.Fatalf("follower = %s, want it still waiting", got)
	}
	want := "Incident " + owner + " waits for a person (NEEDS_HUMAN) and keeps the repair of this node. This wait ends when " + owner + " is closed, for example with kubeneuronctl resolve " + owner + "."
	if _, hint = shown(); hint != want {
		t.Fatalf("hint with the owner in NEEDS_HUMAN = %q, want %q", hint, want)
	}
	if err := c.ResolveIncident(ctx, owner, "operator", "node checked"); err != nil {
		t.Fatal(err)
	}
	if waiting, hint = shown(); waiting != nil && waiting.Source == "node-repair" || hint != "" {
		t.Fatalf("after the owner is resolved the follower shows %+v %q, want no wait", waiting, hint)
	}
}

// A repair step waiting behind a reboot whose outcome is unknown is told
// that the incident holding it is with a person, with no command: closing
// that incident ends a reboot's hold but not a GPU reset's.
func TestRepairStepWaitSaysTheHolderWaitsForAPerson(t *testing.T) {
	ctx := t.Context()
	c, st, inc := rebootStep(t, "agent.run_diag", &rigAgent{silent: true})
	if inc.State != types.StateNeedsHuman {
		t.Fatalf("state=%v", inc.State)
	}
	if startDrain(t, c, st, "drain") {
		t.Fatal("drain started while the reboot is held")
	}
	waiting := types.RecoveryAvailabilityFromAudit(trail(t, st, "drain"))
	if waiting == nil || waiting.Source != "repair-step" || waiting.OwnerID != inc.ID {
		t.Fatalf("drain shows %+v, want the wait for %s", waiting, inc.ID)
	}
	hint := mustIncident(t, st, inc.ID).RepairWaitHint(waiting.Source)
	if want := "Incident " + inc.ID + " waits for a person (NEEDS_HUMAN) and holds this repair step. See kubeneuronctl incidents show " + inc.ID + "."; hint != want {
		t.Fatalf("hint = %q, want %q", hint, want)
	}
	if err := c.ResolveIncident(ctx, inc.ID, "operator", "node checked"); err != nil {
		t.Fatal(err)
	}
	if hint := mustIncident(t, st, inc.ID).RepairWaitHint(waiting.Source); hint != "" {
		t.Fatalf("hint after the holder is resolved = %q", hint)
	}
	if !startDrain(t, c, st, "drain") {
		t.Fatal("drain did not start after the holder was resolved")
	}
	if waiting := types.RecoveryAvailabilityFromAudit(trail(t, st, "drain")); waiting != nil && waiting.Source == "repair-step" {
		t.Fatalf("drain still shows %+v after it started", waiting)
	}
}

// A repair step waiting behind another incident's step that is under way is
// told nothing more.
func TestRepairStepWaitBehindAWorkingStepAddsNothing(t *testing.T) {
	c, st := stackTestControllerWithActuator(t, wholeDeviceTopologyPlatform(), &hostActuator{})
	if !startDrain(t, c, st, "first") {
		t.Fatal("first drain did not start")
	}
	second := &types.Incident{ID: "second", Class: types.ClassAcceleratorFault, Target: types.Target{Node: "node-a"}, RepairNodeUID: "node-uid-a", State: types.StateEvaluating}
	if err := st.CreateIncident(t.Context(), second); err != nil {
		t.Fatal(err)
	}
	if startDrain(t, c, st, "second") {
		t.Fatal("second drain started beside the first")
	}
	waiting := types.RecoveryAvailabilityFromAudit(trail(t, st, "second"))
	if waiting == nil || waiting.Source != "repair-step" || waiting.OwnerID != "first" {
		t.Fatalf("second shows %+v, want the wait for first", waiting)
	}
	if hint := mustIncident(t, st, "first").RepairWaitHint(waiting.Source); hint != "" {
		t.Fatalf("hint while first is %s = %q", mustIncident(t, st, "first").State, hint)
	}
}

// A GPU reset whose outcome is unknown keeps its step held after a resolve,
// but the settlement of its incident's cloud operation frees it: the repair
// step wait shows that command, and it ends the wait.
func TestRepairStepWaitBehindAnUnsettledOperationEndsWithTheSettlement(t *testing.T) {
	ctx := t.Context()
	c, st := stackTestControllerWithActuator(t, wholeDeviceTopologyPlatform(), &lostDeviceResponse{})
	withResetLadder(t, c)
	inc := resetIncident()
	inc.State, inc.RepairNodeUID, inc.Playbook = types.StateEvaluating, "node-uid-a", "gpu-reset"
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	step := &playbook.Step{Name: "reset", Action: "agent.gpu_reset"}
	if err := c.transitionWithRepairStep(ctx, mustIncident(t, st, inc.ID), types.StateExecuting, "system", step.Name, auditStepStartResult(step.Action), nil, step.Action, false); err != nil {
		t.Fatal(err)
	}
	c.runStep(ctx, c.runtime.Load().Engine, mustIncident(t, st, inc.ID), step)
	held := mustIncident(t, st, inc.ID)
	if held.State != types.StateNeedsHuman {
		t.Fatalf("state=%v", held.State)
	}
	held.Successor = &types.SuccessorRecord{Outcome: types.SuccessorHandedOver, Successor: cloud.Successor{Operation: "op-1", Pool: "training"}}
	if err := st.UpdateIncident(ctx, held); err != nil {
		t.Fatal(err)
	}
	if startDrain(t, c, st, "drain") {
		t.Fatal("drain started beside the reset")
	}
	waiting := types.RecoveryAvailabilityFromAudit(trail(t, st, "drain"))
	if waiting == nil || waiting.Source != "repair-step" || waiting.OwnerID != inc.ID {
		t.Fatalf("drain shows %+v, want the wait for %s", waiting, inc.ID)
	}
	held = mustIncident(t, st, inc.ID)
	want := "Incident " + inc.ID + " waits for a person (NEEDS_HUMAN) and holds this repair step.\n" +
		held.PendingCloudSettlement().Blocked + "\n" + held.PendingCloudSettlement().Check + "\n  " + types.SettlementCommand(inc.ID) +
		"\nThis also closes incident " + inc.ID + "."
	if hint := held.RepairWaitHint(waiting.Source); hint != want {
		t.Fatalf("hint = %q, want %q", hint, want)
	}
	if _, _, err := c.ResolveSettledCloudOperation(ctx, inc.ID, "operator", "checked the pool", 0, "settle-1"); err != nil {
		t.Fatal(err)
	}
	if got := mustIncident(t, st, inc.ID).State; got != types.StateResolved {
		t.Fatalf("holder after the settlement = %s", got)
	}
	if !startDrain(t, c, st, "drain") {
		t.Fatal("the settlement did not free the reset's step")
	}
}
