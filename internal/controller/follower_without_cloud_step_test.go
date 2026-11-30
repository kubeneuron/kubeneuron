// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// followWithoutCloudStep has c repair incidents of class accelerator-fault
// with a ladder that has no cloud step (cordon, drain), while
// fell-off-bus keeps the cloud replacement.
func followWithoutCloudStep(t *testing.T, c *Controller) {
	t.Helper()
	engine := c.runtimeConfig(context.Background()).Engine
	cloudBook, _ := engine.Playbook("cloud-replace")
	reset := &playbook.Playbook{Name: "drain-only", Target: "node", Steps: []playbook.Step{
		{Name: "cordon", Action: "platform.cordon"},
		{Name: "drain", Action: "platform.drain"},
	}}
	a, _ := engine.PolicyFor(types.ClassFellOffBus, "")
	b := a
	b.Name, b.Class, b.Playbook, b.Mode, b.Automatic = "accelerator-fault", types.ClassAcceleratorFault, reset.Name, recoverymode.Approval, nil
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{cloudBook.Name: cloudBook, reset.Name: reset}, []playbook.Policy{a, b})
	if err != nil {
		t.Fatal(err)
	}
	c.SetEngine(engine)
}

// A second incident whose ladder has no cloud step waits for the incident
// that is replacing its node's machine. The replacement removed the machine;
// the owner still verifies the new node. The second incident must not end
// as resolved on its own (node-replaced) while the owner may still fail.
func TestFollowerWithoutCloudStepWaitsForItsOwnerWhenTheMachineIsGone(t *testing.T) {
	ctx := context.Background()
	c, st, p, _ := followerFixture(t, recoverymode.RemoveFirst, "")
	followWithoutCloudStep(t, c)
	owner, follower := removeUnderFollower(t, c, st, p, true, false)
	untilState(t, c, st, owner, func(inc *types.Incident) bool { return inc.State == types.StateVerifying })

	confirmNodeGoneAfter(t, 0)
	c.resolveIncidentsOnVanishedNodes(ctx)
	c.resolveIncidentsOnVanishedNodes(ctx)
	if inc, entries := mustIncident(t, st, follower.ID), trail(t, st, follower.ID); inc.State.Terminal() {
		t.Fatalf("follower state = %s while its owner is %s; want it to wait for the owner%s",
			inc.State, mustIncident(t, st, owner).State, dump(entries))
	}
}

// Once the owner verified its replacement, the second incident ends
// superseded by it, as a follower with a cloud step does.
func TestFollowerWithoutCloudStepIsSupersededByItsVerifiedOwner(t *testing.T) {
	ctx := context.Background()
	c, st, p, notifier := followerFixture(t, recoverymode.RemoveFirst, "")
	followWithoutCloudStep(t, c)
	owner, follower := removeUnderFollower(t, c, st, p, true, false)
	untilState(t, c, st, owner, func(inc *types.Incident) bool { return inc.State == types.StateVerifying })
	verifyOwnerReplacement(t, c, st, owner, poolNodeName)
	confirmNodeGoneAfter(t, 0)
	c.resolveIncidentsOnVanishedNodes(ctx)
	inc := untilState(t, c, st, follower.ID, func(inc *types.Incident) bool { return inc.State.Halted() })
	checkSuperseded(t, c, st, p, notifier, owner, inc, poolNodeName)
}

// When the owner ends without a verified replacement after the machine is
// gone, the second incident goes to a person, naming the owner.
func TestFollowerWithoutCloudStepGoesToAPersonWhenItsOwnerFails(t *testing.T) {
	ctx := context.Background()
	c, st, p, _ := followerFixture(t, recoverymode.RemoveFirst, "")
	followWithoutCloudStep(t, c)
	owner, follower := removeUnderFollower(t, c, st, p, true, false)
	untilState(t, c, st, owner, func(inc *types.Incident) bool { return inc.State == types.StateVerifying })
	if err := c.ResolveIncident(ctx, owner, "alice", "closed manually"); err != nil {
		t.Fatal(err)
	}
	confirmNodeGoneAfter(t, 0)
	c.resolveIncidentsOnVanishedNodes(ctx)
	inc := untilState(t, c, st, follower.ID, func(inc *types.Incident) bool { return inc.State.Halted() })
	if entries := trail(t, st, follower.ID); inc.State != types.StateNeedsHuman || !auditHasParam(entries, "quarantine", "owner_id", owner) {
		t.Fatalf("follower state = %s; want NEEDS_HUMAN naming the owner%s", inc.State, dump(entries))
	}
}

// An owner closed by hand releases the second incident, and retention may then
// delete it. The second incident cannot learn how the repair ended, so it goes
// to a person naming the owner instead of ending as replaced.
func TestFollowerWithoutCloudStepGoesToAPersonWhenRetentionDeletedItsOwner(t *testing.T) {
	ctx := context.Background()
	c, st, p, _ := followerFixture(t, recoverymode.RemoveFirst, "")
	followWithoutCloudStep(t, c)
	owner, follower := removeUnderFollower(t, c, st, p, true, false)
	untilState(t, c, st, owner, func(inc *types.Incident) bool { return inc.State == types.StateVerifying })
	if err := c.ResolveIncident(ctx, owner, "alice", "closed manually"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Prune(ctx, time.Nanosecond, time.Nanosecond); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetIncident(ctx, owner); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("retention kept the owner %s (err %v); this test needs it deleted", owner, err)
	}
	confirmNodeGoneAfter(t, 0)
	c.resolveIncidentsOnVanishedNodes(ctx)
	inc := untilState(t, c, st, follower.ID, func(inc *types.Incident) bool { return inc.State.Halted() })
	if entries := trail(t, st, follower.ID); inc.State != types.StateNeedsHuman || !auditHasParam(entries, "quarantine", "owner_id", owner) {
		t.Fatalf("follower state = %s; want NEEDS_HUMAN naming the owner%s", inc.State, dump(entries))
	}
}

// A controller that restarts while the second incident waits decides the
// same: it keeps waiting while the owner verifies, and ends superseded once
// the owner verified its replacement.
func TestFollowerWithoutCloudStepWaitsAcrossARestart(t *testing.T) {
	ctx := context.Background()
	c, st, p, notifier := followerFixture(t, recoverymode.RemoveFirst, "")
	followWithoutCloudStep(t, c)
	owner, follower := removeUnderFollower(t, c, st, p, true, false)
	untilState(t, c, st, owner, func(inc *types.Incident) bool { return inc.State == types.StateVerifying })
	waitStepDone(t, c, owner)
	r := restartWith(t, c, st, p)
	r.notifier = notifier
	confirmNodeGoneAfter(t, 0)
	r.resolveIncidentsOnVanishedNodes(ctx)
	if inc, entries := mustIncident(t, st, follower.ID), trail(t, st, follower.ID); inc.State.Terminal() {
		t.Fatalf("after a restart, follower state = %s while its owner is %s; want it to wait%s",
			inc.State, mustIncident(t, st, owner).State, dump(entries))
	}
	verifyOwnerReplacement(t, r, st, owner, poolNodeName)
	r.resolveIncidentsOnVanishedNodes(ctx)
	inc := untilState(t, r, st, follower.ID, func(inc *types.Incident) bool { return inc.State.Halted() })
	checkSuperseded(t, r, st, p, notifier, owner, inc, poolNodeName)
}
