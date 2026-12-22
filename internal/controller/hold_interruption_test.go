// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/interruption"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// requireOneInterruptionHold requires one hold row, the incident's current
// hold, with the text want, and the incident still kept as held.
func requireOneInterruptionHold(t *testing.T, c *Controller, st *sqlite.Store, id, want string) {
	t.Helper()
	requireOneHoldRow(t, st, id, want)
	trail, err := st.AuditTrail(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if cur := types.CurrentHold(trail); cur == nil || cur.Result != want {
		t.Fatalf("current hold = %+v, want %q", cur, want)
	}
	if row, ok := c.holds.last(id); !ok || row.text != want {
		t.Fatalf("trail kept %+v (%v), want the hold written", row, ok)
	}
}

// A cloud-interruption step that waits writes one hold row over many passes,
// and counts no deferral.
func TestAnInterruptionHoldWritesOneHoldRow(t *testing.T) {
	t.Run("rebalance hint only", func(t *testing.T) {
		c, st, plat, _ := interruptionFixture(t, interruptionEngine(t, recoverymode.Automatic, autoSettings()), liveLimits(), 1)
		n := spotNotice("n1", time.Time{})
		n.Kind, n.Key = cloud.InterruptionRebalance, "rebalance/n1"
		plat.announce(n)
		before := snapshotDeferrals()
		c.pollInterruptions(context.Background())
		inc := settle(t, c, st, interruptionIncident(t, st, "n1").ID)
		assertNoDeferrals(t, before)
		requireOneInterruptionHold(t, c, st, inc.ID,
			"warn held: KubeNeuron has read only a rebalance hint for this node and no interruption notice; no job is asked and KubeNeuron does not cordon the node. The node's notices are read again on every pass.")
	})
	t.Run("deadline beyond the lead", func(t *testing.T) {
		c, st, plat, _ := interruptionFixture(t, interruptionEngine(t, recoverymode.Automatic, autoSettings()), liveLimits(), 1)
		due := time.Now().Add(2 * time.Hour).Truncate(time.Second)
		plat.announce(spotNotice("n1", due))
		before := snapshotDeferrals()
		c.pollInterruptions(context.Background())
		inc := settle(t, c, st, interruptionIncident(t, st, "n1").ID)
		assertNoDeferrals(t, before)
		start := due.Add(-10 * time.Minute)
		requireOneInterruptionHold(t, c, st, inc.ID,
			"warn held: the interruption deadline "+due.UTC().Format(time.RFC3339)+" is further away than the lead this installation sets (spec.interruption.lead). The step is not started before "+start.UTC().Format(time.RFC3339)+" while this deadline and lead stand.")
	})
	t.Run("cordon left to another incident", func(t *testing.T) {
		other := playbook.Policy{Name: "fell-off-bus", Class: types.ClassFellOffBus, Playbook: "cloud-replace", Mode: recoverymode.Approval}
		c, st, plat, _ := interruptionFixture(t, interruptionEngine(t, recoverymode.Automatic, autoSettings(), other), liveLimits(), 1)
		ctx := context.Background()
		if err := c.ingest(ctx, signal(types.ClassFellOffBus, "n1", "GPU-n1")); err != nil {
			t.Fatal(err)
		}
		first, err := st.ListIncidents(ctx, store.IncidentFilter{Node: "n1"})
		if err != nil || len(first) != 1 {
			t.Fatalf("incidents %d, err %v", len(first), err)
		}
		waitSettled(t, c, st, first[0].ID, func(i *types.Incident) bool { return i.State == types.StateAwaitingApproval })
		plat.announce(spotNotice("n1", time.Time{}))
		c.pollInterruptions(ctx)
		inc := settle(t, c, st, interruptionIncident(t, st, "n1").ID)
		requireOneInterruptionHold(t, c, st, inc.ID,
			"cordon held: incident "+first[0].ID+" of this node is open, and the cordon is left to it. This step does not start while that incident is open.")
	})
}

// A decision ends the previous hold for readers. If the same incident still
// owns the cordon, the first pass after approval must say so again.
func TestAnInterruptionHoldIsWrittenAgainAfterApproval(t *testing.T) {
	other := playbook.Policy{Name: "fell-off-bus", Class: types.ClassFellOffBus, Playbook: "cloud-replace", Mode: recoverymode.Approval}
	c, st, plat, _ := interruptionFixture(t, interruptionEngine(t, recoverymode.Approval, nil, other), liveLimits(), 1)
	ctx := context.Background()
	plat.announce(spotNotice("n1", time.Time{}))
	c.pollInterruptions(ctx)
	inc := settle(t, c, st, interruptionIncident(t, st, "n1").ID)
	if inc.State != types.StateAwaitingApproval {
		t.Fatalf("state = %s, want the cordon parked", inc.State)
	}
	if err := c.ingest(ctx, signal(types.ClassFellOffBus, "n1", "GPU-n1")); err != nil {
		t.Fatal(err)
	}
	tickHolds(t, c, st, inc.ID, 3)
	before := types.CurrentHold(mustTrail(t, st, inc.ID))
	if before == nil || len(holdRows(t, st, inc.ID)) != 1 {
		t.Fatalf("want one hold before the decision, got %+v", before)
	}
	if err := c.DecideApproval(ctx, inc.ID, "human", "cli", types.ApprovalApproved, 0, "", ""); err != nil {
		t.Fatal(err)
	}
	if got := types.CurrentHold(mustTrail(t, st, inc.ID)); got != nil {
		t.Fatalf("the decision did not clear the earlier hold: %+v", got)
	}
	tickHolds(t, c, st, inc.ID, 3)
	if got := types.CurrentHold(mustTrail(t, st, inc.ID)); got == nil || got.Result != before.Result || len(holdRows(t, st, inc.ID)) != 2 {
		t.Fatalf("hold after approval = %+v, want one new row with %q", got, before.Result)
	}
	if got := incidentState(t, st, inc.ID).State; got != types.StateAwaitingApproval || len(plat.cordoned()) != 0 {
		t.Fatalf("state = %s, want the approved cordon still held", got)
	}
}

// A new notice that moves the deadline writes a new hold row once the last
// one is a minute old, not before.
func TestAMovedInterruptionDeadlineWritesANewHoldRow(t *testing.T) {
	c, st, plat, _ := interruptionFixture(t, interruptionEngine(t, recoverymode.Automatic, autoSettings()), liveLimits(), 1)
	ctx := context.Background()
	held := func(due time.Time) string {
		return "warn held: the interruption deadline " + due.UTC().Format(time.RFC3339) +
			" is further away than the lead this installation sets (spec.interruption.lead). The step is not started before " +
			due.Add(-10*time.Minute).UTC().Format(time.RFC3339) + " while this deadline and lead stand."
	}
	first := time.Now().Add(3 * time.Hour).Truncate(time.Second)
	plat.announce(spotNotice("n1", first))
	c.pollInterruptions(ctx)
	inc := settle(t, c, st, interruptionIncident(t, st, "n1").ID)
	requireOneInterruptionHold(t, c, st, inc.ID, held(first))

	moved := first.Add(-time.Hour)
	again := spotNotice("n1", moved)
	again.Key = interruption.SourceNTHSpot + "/n1/event-2"
	plat.announce(again)
	c.pollInterruptions(ctx)
	settle(t, c, st, inc.ID)
	requireOneInterruptionHold(t, c, st, inc.ID, held(first))

	ageHoldRow(c, inc.ID, holdRowInterval)
	settle(t, c, st, inc.ID)
	rows := holdRows(t, st, inc.ID)
	if len(rows) != 2 || rows[1].Result != held(moved) {
		t.Fatalf("rows = %+v, want a second row for the moved deadline", rows)
	}
	trail, err := st.AuditTrail(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cur := types.CurrentHold(trail); cur == nil || cur.Result != held(moved) {
		t.Fatalf("current hold = %+v, want the moved deadline", cur)
	}
}

// A notice with no deadline holds against the deadline assumed for it.
func TestAnInterruptionHoldSaysWhenItsDeadlineIsAssumed(t *testing.T) {
	due := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	h := interruptionHold{kind: interruptionLeadNotReached, due: due, start: due.Add(-10 * time.Minute), assumed: true}
	want := "the interruption deadline assumed for this notice, 2026-12-09T12:00:00Z, is further away than the lead this installation sets (spec.interruption.lead). The step is not started before 2026-12-09T11:50:00Z while this deadline and lead stand."
	if got := h.text(); got != want {
		t.Fatalf("text = %q\nwant   %q", got, want)
	}
}
