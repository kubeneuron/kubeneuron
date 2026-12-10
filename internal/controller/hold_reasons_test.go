// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// holdRows is the incident's recovery-held rows in audit order.
func holdRows(t *testing.T, st *sqlite.Store, id string) []*types.AuditEntry {
	t.Helper()
	trail, err := st.AuditTrail(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var rows []*types.AuditEntry
	for _, e := range trail {
		if e.Action == "recovery-held" {
			rows = append(rows, e)
		}
	}
	return rows
}

// tickHolds runs n passes of the walk over the incident as the store has it.
func tickHolds(t *testing.T, c *Controller, st *sqlite.Store, id string, n int) {
	t.Helper()
	for range n {
		if err := c.advance(context.Background(), incidentState(t, st, id)); err != nil {
			t.Fatal(err)
		}
	}
}

func requireOneHoldRow(t *testing.T, st *sqlite.Store, id, want string) *types.AuditEntry {
	t.Helper()
	rows := holdRows(t, st, id)
	if len(rows) != 1 {
		var got []string
		for _, r := range rows {
			got = append(got, r.Result)
		}
		t.Fatalf("recovery-held rows = %q, want one %q", got, want)
	}
	if rows[0].Result != want {
		t.Fatalf("recovery-held row = %q, want %q", rows[0].Result, want)
	}
	if inc := incidentState(t, st, id); inc.State != types.StateEvaluating {
		t.Fatalf("state = %s, want the incident held in EVALUATING", inc.State)
	}
	return rows[0]
}

// Each hold that used to be only a metric or a log line writes one row that
// says what holds the incident and what ends the hold, and the passes after it
// write nothing while the same hold stays.
func TestEachHoldWritesOneRowThatSaysWhatEndsIt(t *testing.T) {
	cases := []struct {
		name  string
		gate  safety.Limits
		setup func(t *testing.T, c *Controller, st *sqlite.Store, inc *types.Incident)
		want  string
	}{
		{
			name: "node pause",
			setup: func(t *testing.T, c *Controller, st *sqlite.Store, inc *types.Incident) {
				setNodePaused(t, st, "n1", true)
			},
			want: "playbook prot held: the node is paused, because a GPUNodeConfig for it sets paused to true. This hold ends when that is set to false or the GPUNodeConfig is deleted.",
		},
		{
			name: "unreadable node pause",
			setup: func(t *testing.T, c *Controller, st *sqlite.Store, inc *types.Incident) {
				c.store = &pauseWriteStore{Store: st, getNodeErr: errors.New("store down")}
			},
			want: "playbook prot held: the node's pause setting could not be read, so the step is held as if the node were paused. The setting is read again on every pass.",
		},
		{
			name: "maintenance window",
			setup: func(t *testing.T, c *Controller, st *sqlite.Store, inc *types.Incident) {
				c.SetMaintenanceWindows([]config.MaintenanceWindow{{
					Name: "weekly", StartsAt: time.Now().Add(-time.Hour), EndsAt: time.Now().Add(time.Hour),
				}})
			},
			want: "playbook prot held: maintenance window weekly is open for this node. This hold ends when the window closes or no longer covers this node.",
		},
		{
			name: "playbook cooldown",
			setup: func(t *testing.T, c *Controller, st *sqlite.Store, inc *types.Incident) {
				c.gate.RecordCooldown(inc.Target, playbookCooldownAction(inc.Playbook), time.Hour)
			},
			want: "playbook prot held: a repair by this playbook on this target ended less than the playbook's cooldown ago. This hold ends when the cooldown has passed.",
		},
		{
			name: "action cooldown",
			setup: func(t *testing.T, c *Controller, st *sqlite.Store, inc *types.Incident) {
				c.gate.RecordCooldown(inc.Target, types.ActionType("platform.cordon"), time.Hour)
			},
			want: "cordon held: action platform.cordon is in its cooldown on this target. This hold ends when the cooldown has passed.",
		},
		{
			name: "global pause",
			setup: func(t *testing.T, c *Controller, st *sqlite.Store, inc *types.Incident) {
				c.gate.Pause()
			},
			want: "cordon held: KubeNeuron is paused for all nodes. This hold ends when the pause is lifted, for example with kubeneuronctl resume.",
		},
		{
			name: "remediations cap",
			gate: safety.Limits{MaxConcurrentRemediations: 1, MaxConcurrentReboots: 1},
			setup: func(t *testing.T, c *Controller, st *sqlite.Store, inc *types.Incident) {
				c.gate.OccupyRemediation(types.Target{Node: "someone-else"})
			},
			want: "cordon held: the limit on targets in repair at once is reached (spec.safety.maxConcurrentRemediations: 1). This hold ends when another repair ends or the limit is raised.",
		},
		{
			name: "uncounted repairs",
			setup: func(t *testing.T, c *Controller, st *sqlite.Store, inc *types.Incident) {
				c.gate.SetUncounted(true)
			},
			want: "cordon held: the repairs already in progress are not counted yet, because this controller could not read them from the workflow store when it took the lead. They are read again on every pass.",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gate *safety.Gate
			if tc.gate.MaxConcurrentRemediations > 0 {
				gate = safety.NewGate(tc.gate)
			}
			c, st, inc := protectionFixture(t, disruptivePlaybook(), gate, nil, nil)
			tc.setup(t, c, st, inc)
			tickHolds(t, c, st, inc.ID, 5)
			row := requireOneHoldRow(t, st, inc.ID, tc.want)
			if row.FromState != types.StateEvaluating || row.ToState != types.StateEvaluating || row.Actor != "system" {
				t.Fatalf("row = %+v, want a system row that keeps EVALUATING", row)
			}
			if got := types.CurrentHold(mustTrail(t, st, inc.ID)); got == nil || got.Result != tc.want {
				t.Fatalf("current hold = %+v, want the row just written", got)
			}
		})
	}
}

// A step a human approved that the reboot cap then holds says so in the
// approved round.
func TestAnApprovedStepHeldByTheRebootCapSaysSo(t *testing.T) {
	gate := safety.NewGate(safety.Limits{MaxConcurrentRemediations: 4, MaxConcurrentReboots: 1})
	book := &playbook.Playbook{Name: "prot", Target: "node", Steps: []playbook.Step{
		{Name: "reboot", Action: "agent.reboot"},
	}}
	c, st, inc := protectionFixture(t, book, gate, nil, nil)
	ctx := context.Background()
	tickHolds(t, c, st, inc.ID, 1)
	if got := incidentState(t, st, inc.ID).State; got != types.StateAwaitingApproval {
		t.Fatalf("state = %s, want the reboot to wait for approval", got)
	}
	gate.OccupyStep(types.Target{Node: "someone-else"}, types.ActionReboot)
	if err := c.DecideApproval(ctx, inc.ID, "human", "cli", types.ApprovalApproved, 0, "", ""); err != nil {
		t.Fatal(err)
	}
	tickHolds(t, c, st, inc.ID, 5)
	rows := holdRows(t, st, inc.ID)
	const want = "reboot held: the limit on reboot-class steps at once is reached (spec.safety.maxConcurrentReboots: 1). This hold ends when another such step ends or the limit is raised."
	if len(rows) != 1 || rows[0].Result != want {
		t.Fatalf("rows = %+v, want one %q", rows, want)
	}
	if got := incidentState(t, st, inc.ID).State; got != types.StateAwaitingApproval {
		t.Fatalf("state = %s, want the approved round held", got)
	}
	if got := types.CurrentHold(mustTrail(t, st, inc.ID)); got == nil || got.Result != want {
		t.Fatalf("current hold = %+v, want the row after the approval", got)
	}
}

func mustTrail(t *testing.T, st *sqlite.Store, id string) []*types.AuditEntry {
	t.Helper()
	trail, err := st.AuditTrail(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return trail
}

// Two holds that alternate on every pass write one row per holdRowInterval at
// most, and the hold in force when the interval has passed is the one written.
func TestAlternatingHoldsWriteAtMostOneRowPerInterval(t *testing.T) {
	c, st, inc := protectionFixture(t, disruptivePlaybook(), nil, nil, nil)
	setNodePaused(t, st, "n1", true)
	flaky := &pauseWriteStore{Store: st}
	c.store = flaky
	const (
		paused     = "playbook prot held: the node is paused, because a GPUNodeConfig for it sets paused to true. This hold ends when that is set to false or the GPUNodeConfig is deleted."
		unreadable = "playbook prot held: the node's pause setting could not be read, so the step is held as if the node were paused. The setting is read again on every pass."
	)
	tick := func(i int) {
		flaky.getNodeErr = nil
		if i%2 == 1 {
			flaky.getNodeErr = errors.New("store down")
		}
		tickHolds(t, c, st, inc.ID, 1)
	}
	for i := range 50 {
		tick(i)
	}
	requireOneHoldRow(t, st, inc.ID, paused)

	// The interval passes; the next pass meets the unreadable pause, which is
	// written, and the passes after it inside the new interval write nothing.
	ageHoldRow(c, inc.ID, holdRowInterval)
	for i := 1; i < 50; i++ {
		tick(i)
	}
	rows := holdRows(t, st, inc.ID)
	if len(rows) != 2 || rows[1].Result != unreadable {
		t.Fatalf("rows after the interval = %d (%+v), want the unreadable pause written once", len(rows), rows)
	}

	// The same hold as the last row writes nothing after the interval either.
	ageHoldRow(c, inc.ID, holdRowInterval)
	tick(1)
	if got := len(holdRows(t, st, inc.ID)); got != 2 {
		t.Fatalf("rows = %d, want the unchanged hold not written again", got)
	}
}

// ageHoldRow moves the incident's last written hold back by d.
func ageHoldRow(c *Controller, id string, d time.Duration) {
	c.holds.mu.Lock()
	defer c.holds.mu.Unlock()
	row := c.holds.written[id]
	row.at = row.at.Add(-d)
	c.holds.written[id] = row
}

// The rows a controller wrote are not written again by the next one: a restart
// or a new leader reads the incident's current hold once.
func TestANewLeaderDoesNotRewriteTheCurrentHold(t *testing.T) {
	c, st, inc := protectionFixture(t, disruptivePlaybook(), nil, nil, nil)
	setNodePaused(t, st, "n1", true)
	tickHolds(t, c, st, inc.ID, 3)
	c.holds.reset()
	tickHolds(t, c, st, inc.ID, 3)
	requireOneHoldRow(t, st, inc.ID, "playbook prot held: the node is paused, because a GPUNodeConfig for it sets paused to true. This hold ends when that is set to false or the GPUNodeConfig is deleted.")

	// A different hold after the restart waits out the interval from the
	// row in the trail, then is written once.
	c.holds.reset()
	c.SetMaintenanceWindows([]config.MaintenanceWindow{{
		Name: "weekly", StartsAt: time.Now().Add(-time.Hour), EndsAt: time.Now().Add(time.Hour),
	}})
	setNodePaused(t, st, "n1", false)
	tickHolds(t, c, st, inc.ID, 3)
	if rows := holdRows(t, st, inc.ID); len(rows) != 1 {
		t.Fatalf("rows = %+v, want no second row within a minute of the first", rows)
	}
	ageHoldRow(c, inc.ID, holdRowInterval)
	tickHolds(t, c, st, inc.ID, 3)
	if rows := holdRows(t, st, inc.ID); len(rows) != 2 || !strings.Contains(rows[1].Result, "maintenance window weekly") {
		t.Fatalf("rows = %+v, want the window written once after the interval", rows)
	}
}

// What the controller remembers per incident lives only while the incident
// waits in EVALUATING or AWAITING_APPROVAL.
func TestHoldMemoryEndsWithTheHeldStates(t *testing.T) {
	c, st, inc := protectionFixture(t, disruptivePlaybook(), nil, nil, nil)
	ctx := context.Background()
	setNodePaused(t, st, "n1", true)
	c.reconcile(ctx)
	if _, ok := c.holds.last(inc.ID); !ok {
		t.Fatal("the hold written by the walk is not remembered")
	}
	cur := incidentState(t, st, inc.ID)
	cur.State = types.StateResolved
	now := time.Now()
	cur.ResolvedAt = &now
	if err := st.UpdateIncident(ctx, cur); err != nil {
		t.Fatal(err)
	}
	c.reconcile(ctx)
	c.holds.mu.Lock()
	defer c.holds.mu.Unlock()
	if len(c.holds.written) != 0 || len(c.holds.pending) != 0 {
		t.Fatalf("hold memory = %v / %v, want none once the incident ended", c.holds.written, c.holds.pending)
	}
}

// A dry-run incident says why it waits too; the hold is still not counted as
// protection, and no other side effect is added.
func TestADryRunHoldIsRecordedAndNotCounted(t *testing.T) {
	c, st, inc := protectionFixture(t, disruptivePlaybook(), nil, nil, nil)
	cur := incidentState(t, st, inc.ID)
	cur.DryRun = true
	if err := st.UpdateIncident(context.Background(), cur); err != nil {
		t.Fatal(err)
	}
	c.gate.Pause()
	before := snapshotDeferrals()
	tickHolds(t, c, st, inc.ID, 3)
	assertNoDeferrals(t, before)
	row := requireOneHoldRow(t, st, inc.ID, "cordon held: KubeNeuron is paused for all nodes. This hold ends when the pause is lifted, for example with kubeneuronctl resume.")
	if !row.DryRun {
		t.Fatal("the hold row of a dry-run incident is not marked dry-run")
	}
}

// Deferrals that already have their own record write no hold row.
func TestOtherDeferralsWriteNoHoldRow(t *testing.T) {
	c, st, inc := protectionFixture(t, disruptivePlaybook(), nil, nil, nil)
	c.SetDestructiveNodeSelector(map[string]string{"pool": "canary"})
	before := snapshotDeferrals()
	tickHolds(t, c, st, inc.ID, 3)
	assertDeferred(t, before, metrics.DeferConfinement)
	if rows := holdRows(t, st, inc.ID); len(rows) != 0 {
		t.Fatalf("rows = %+v, want none for a confinement hold", rows)
	}
}
