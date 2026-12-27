// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/nodehealth"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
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
			want: "playbook prot held: the node's pause setting could not be read, so the step is held as if the node were paused. The setting is read again when KubeNeuron next reaches this check, which a wait for the incident's turn for a check with the cloud provider or another hold on the incident can delay.",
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

func TestAnApprovedStepHeldByAMaintenanceWindow(t *testing.T) {
	book := disruptivePlaybook()
	book.Steps[0].Approval = "required"
	c, st, inc := protectionFixture(t, book, nil, nil, nil)
	approveRound(t, c, st, inc.ID)
	c.SetMaintenanceWindows([]config.MaintenanceWindow{{
		Name: "weekly", StartsAt: time.Now().Add(-time.Hour), EndsAt: time.Now().Add(time.Hour),
	}})
	before := snapshotDeferrals()
	tickHolds(t, c, st, inc.ID, 5)
	assertDeferred(t, before, metrics.DeferMaintenanceWindow)
	const want = "cordon held: maintenance window weekly is open for this node. This hold ends when the window closes or no longer covers this node."
	requireOneHoldRowIn(t, st, inc.ID, types.StateAwaitingApproval, want)
	if got := types.CurrentHold(mustTrail(t, st, inc.ID)); got == nil || got.Result != want {
		t.Fatalf("current hold = %+v, want the window after approval", got)
	}
}

// A window that is only taken to cover the node, because the node's labels
// could not be read, is not reported as open for the node. A read that then
// answers gives the hold its usual text, or ends it.
func TestAHoldForAWindowThatWasNotReadSaysSo(t *testing.T) {
	const (
		noLabels = "the node's labels could not be read, so the step is held as if "
		ends     = " covered this node. This hold ends when the window closes, or when the labels can be read and the window does not cover this node."
		read     = "maintenance window rack is open for this node. This hold ends when the window closes or no longer covers this node."
	)
	for _, approved := range []bool{false, true} {
		subject, state := "playbook prot held: ", types.StateEvaluating
		if approved {
			subject, state = "cordon held: ", types.StateAwaitingApproval
		}
		for _, tc := range []struct {
			name, window string
			labels       map[string]string // what the later read answers
			unread, then string
		}{
			{"covers", "rack", map[string]string{"rack": "a"}, noLabels + "maintenance window rack" + ends, read},
			{"does not cover", "rack", map[string]string{"rack": "b"}, noLabels + "maintenance window rack" + ends, ""},
			{"without a name", "", map[string]string{"rack": "b"}, noLabels + "an open maintenance window" + ends, ""},
		} {
			t.Run(fmt.Sprintf("approved %v, %s", approved, tc.name), func(t *testing.T) {
				book := disruptivePlaybook()
				if approved {
					book.Steps[0].Approval = "required"
				}
				c, st, inc := protectionFixture(t, book, nil, nil, nil)
				if approved {
					approveRound(t, c, st, inc.ID)
				}
				c.SetMaintenanceWindows([]config.MaintenanceWindow{{
					Name: tc.window, StartsAt: time.Now().Add(-time.Hour), EndsAt: time.Now().Add(time.Hour),
					MatchLabels: map[string]string{"rack": "a"},
				}})
				platform := &basePlatform{}
				c.platform = &failedLabelLookup{labelerPlatform{Platform: platform}}
				tickHolds(t, c, st, inc.ID, 5)
				requireOneHoldRowIn(t, st, inc.ID, state, subject+tc.unread)

				c.platform = &labelerPlatform{Platform: platform, labels: tc.labels}
				row, _ := c.holds.last(inc.ID)
				row.at = time.Now().Add(-holdRowInterval)
				c.holds.remember(inc.ID, row)
				tickHolds(t, c, st, inc.ID, 1)
				waitStepDone(t, c, inc.ID)
				rows, started := holdRows(t, st, inc.ID), stepStarted(mustTrail(t, st, inc.ID), "cordon")
				if started != (tc.then == "") {
					t.Fatalf("cordon started = %v after the labels were read, want %v", started, !started)
				}
				if started {
					return
				}
				if len(rows) != 2 || rows[1].Result != subject+tc.then {
					t.Fatalf("rows = %+v, want a second one %q", rows, subject+tc.then)
				}
			})
		}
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
		unreadable = "playbook prot held: the node's pause setting could not be read, so the step is held as if the node were paused. The setting is read again when KubeNeuron next reaches this check, which a wait for the incident's turn for a check with the cloud provider or another hold on the incident can delay."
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

// Refusals counted under the labels of the checks that hold write no hold
// row: each has its own record.
func TestOtherDeferralsWriteNoHoldRow(t *testing.T) {
	t.Run("node outside the selector", func(t *testing.T) {
		c, st, inc := protectionFixture(t, disruptivePlaybook(), nil, nil, nil)
		c.SetDestructiveNodeSelector(map[string]string{"pool": "canary"})
		before := snapshotDeferrals()
		tickHolds(t, c, st, inc.ID, 3)
		assertDeferred(t, before, metrics.DeferConfinement)
		if rows := holdRows(t, st, inc.ID); len(rows) != 0 {
			t.Fatalf("rows = %+v, want none for a confinement refusal", rows)
		}
	})
	t.Run("profile refuses the step", func(t *testing.T) {
		book := &playbook.Playbook{Name: "prot", Target: "node", Steps: []playbook.Step{
			{Name: "reboot", Action: "agent.reboot", Approval: "required"},
		}}
		plat := &listedNodePlatform{nodes: []types.Node{{Name: "n1", UID: "n1-uid", Labels: map[string]string{"accelerator": "nvidia-h100"}}}}
		c, st, inc := protectionFixture(t, book, nil, plat, nil)
		if err := c.SetAcceleratorRuntimeProfiles([]config.AcceleratorRuntimeProfile{observeOnlyProfile()}); err != nil {
			t.Fatal(err)
		}
		tickHolds(t, c, st, inc.ID, 3)
		if rows := holdRows(t, st, inc.ID); len(rows) != 0 {
			t.Fatalf("rows = %+v, want none for a profile refusal", rows)
		}
		if got := incidentState(t, st, inc.ID).State; got == types.StateEvaluating {
			t.Fatalf("state = %s, want the refused step handed on", got)
		}
	})
	t.Run("agent not armed past the grace", func(t *testing.T) {
		c, st, inc := protectionFixture(t, rebootPlaybook(), nil, nil, nil)
		c.SetDestructiveNodeSelector(map[string]string{"pool": "prod"})
		if err := st.UpsertAgentRegistration(context.Background(), &types.Node{
			Name: "n1", AgentLastSeen: time.Now(), AgentArming: types.AgentArmingUnarmed,
		}); err != nil {
			t.Fatal(err)
		}
		c.armingHoldMu.Lock()
		c.armingHoldSince[inc.ID] = time.Now().Add(-armingPropagationGrace - time.Minute)
		c.armingHoldMu.Unlock()
		before := snapshotDeferrals()
		tickHolds(t, c, st, inc.ID, 1)
		assertDeferred(t, before, metrics.DeferUnarmedAgent)
		if rows := holdRows(t, st, inc.ID); len(rows) != 0 {
			t.Fatalf("rows = %+v, want none for an arming refusal", rows)
		}
		if got := incidentState(t, st, inc.ID).State; got == types.StateEvaluating {
			t.Fatalf("state = %s, want the refusal escalated", got)
		}
	})
}

// healthHoldFixture is protectionFixture with one accelerator health source,
// read or not, and what it last said about node n1.
func healthHoldFixture(t *testing.T, book *playbook.Playbook, read bool, h nodehealth.NodeHealth) (*Controller, *sqlite.Store, *types.Incident, string) {
	t.Helper()
	plat := &sliceHealthPlatform{recyclePlatform{stackPlatform: stackPlatform{Platform: &basePlatform{}}, configured: true, nodeReady: true}}
	c, st, inc := protectionFixture(t, book, nil, plat, nil)
	name := c.healthSources()[0].name()
	c.health.mu.Lock()
	c.health.read = map[string]bool{name: read}
	h.Node = "n1"
	c.health.latest = map[string]nodehealth.NodeHealth{name + "/n1": h}
	c.health.mu.Unlock()
	return c, st, inc, name
}

// The two sources of uncertainty about another repairer hold every step
// that takes a node out of service. A slice holds only recycle and replace.
func TestEachHealthHoldWritesOneRowThatSaysWhatEndsIt(t *testing.T) {
	for _, step := range []playbook.Step{
		{Name: "cordon", Action: "platform.cordon"},
		{Name: "drain", Action: "platform.drain"},
		{Name: "evict", Action: "platform.evict_gpu_workload"},
		{Name: "recycle", Action: "platform.recycle_node", Approval: "required"},
		{Name: "replace", Action: "platform.replace_node", Approval: "required"},
	} {
		for _, tc := range []struct {
			name   string
			read   bool
			health nodehealth.NodeHealth
			want   string
		}{
			{"unread source", false, nodehealth.NodeHealth{}, "accelerator health from SOURCE has not been read since this controller took the lead, so it is not known yet whether the node carries another repairer's taint. This hold ends when SOURCE has been read."},
			{"other repairers", true, nodehealth.NodeHealth{OtherRepairers: []string{"karpenter", "amd-gpu-operator"}}, "the node carries the taint of another repairer (amd-gpu-operator, karpenter), and KubeNeuron only observes such a node. This hold ends when the node no longer carries that taint."},
			{"slice", true, nodehealth.NodeHealth{Slice: "tpu-pool"}, "the node is one host of the multi-host TPU slice in node pool tpu-pool. KubeNeuron does not recycle or replace one host of a slice alone and has no repair for a whole slice; the step does not start. To end the repair, run kubeneuronctl resolve inc-prot."},
		} {
			t.Run(step.Name+"/"+tc.name, func(t *testing.T) {
				book := &playbook.Playbook{Name: "prot", Target: "node", Steps: []playbook.Step{step}}
				c, st, inc, source := healthHoldFixture(t, book, tc.read, tc.health)
				state := types.StateEvaluating
				if step.Approval == "required" {
					engine, err := playbook.NewEngine(map[string]*playbook.Playbook{book.Name: book},
						[]playbook.Policy{{Class: inc.Class, Playbook: book.Name, RecycleEnabled: true, ReplacementStrategy: recoverymode.RemoveFirst}})
					if err != nil {
						t.Fatal(err)
					}
					c.SetEngine(engine)
					inc.CloudIdentity = recycleTestPin()
					inc.CloudIdentity.Node = inc.Target.Node
					if err := st.UpdateIncident(t.Context(), inc); err != nil {
						t.Fatal(err)
					}
					approveRound(t, c, st, inc.ID)
					state = types.StateAwaitingApproval
				} else if tc.health.Slice != "" {
					tickHolds(t, c, st, inc.ID, 1)
					waitStepDone(t, c, inc.ID)
					if rows := holdRows(t, st, inc.ID); len(rows) != 0 {
						t.Fatalf("rows = %+v, want no hold on a slice host", rows)
					}
					if !auditHas(mustTrail(t, st, inc.ID), step.Name, auditStepStartResult(step.Action)) {
						t.Fatalf("%s did not start on a slice host", step.Name)
					}
					return
				}
				before := snapshotDeferrals()
				tickHolds(t, c, st, inc.ID, 5)
				assertDeferred(t, before, metrics.DeferRecoveryUnavailable)
				want := step.Name + " held: " + strings.ReplaceAll(tc.want, "SOURCE", source)
				requireOneHoldRowIn(t, st, inc.ID, state, want)
				if got := types.CurrentHold(mustTrail(t, st, inc.ID)); got == nil || got.Result != want {
					t.Fatalf("current hold = %+v, want %q", got, want)
				}
				if p := c.platform.(*sliceHealthPlatform); p.recycled != "" || p.replaced != "" {
					t.Fatal("the platform acted despite the hold")
				}
			})
		}
	}
}

// sliceHealthPlatform is a cloud platform with an accelerator health source.
type sliceHealthPlatform struct{ recyclePlatform }

func (p *sliceHealthPlatform) NodeHealth(context.Context) ([]types.NodeHealthSnapshot, error) {
	return nil, nil
}

// A dry-run incident is not held by the node's health, so it gets no health
// hold row.
func TestADryRunIsNotHeldByHealth(t *testing.T) {
	c, st, inc, _ := healthHoldFixture(t, disruptivePlaybook(), false, nodehealth.NodeHealth{})
	cur := incidentState(t, st, inc.ID)
	cur.DryRun = true
	if err := st.UpdateIncident(context.Background(), cur); err != nil {
		t.Fatal(err)
	}
	// The step is not held, so this pass starts it; the next pass would race
	// the step's own write, so the test waits for the step instead.
	tickHolds(t, c, st, inc.ID, 1)
	waitStepDone(t, c, inc.ID)
	if rows := holdRows(t, st, inc.ID); len(rows) != 0 {
		t.Fatalf("rows = %+v, want none for a dry-run incident", rows)
	}
	if got := incidentState(t, st, inc.ID); got.State == types.StateEvaluating && got.StepIndex == 0 {
		t.Fatalf("incident still at its first step in EVALUATING, want the simulated step run")
	}
}

// A new approval round can end the previous hold without a state change.
// The step name is arbitrary. Keep the same restart decision as a full trail.
func TestHoldAfterSameStateApprovalRequest(t *testing.T) {
	c, st, inc := protectionFixture(t, disruptivePlaybook(), nil, nil, nil)
	ctx := t.Context()
	inc.State = types.StateAwaitingApproval
	for _, row := range []*types.AuditEntry{
		{Action: recoveryHeldAction, Result: "waiting", Params: map[string]string{types.HeldForParam: "impact-preview"}},
		{Action: "arbitrary-step", Result: "re-parking: different step"},
	} {
		row.IncidentID, row.Actor, row.Time = inc.ID, "system", time.Now()
		row.FromState, row.ToState = inc.State, inc.State
		if err := st.AppendAudit(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	trail, err := st.AuditTrail(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	c.holds.reset()
	c.holds.note(inc.ID, heldNote{text: "another hold"})
	c.recordHold(ctx, inc, inc.State)
	wrote := len(holdRows(t, st, inc.ID)) == 2
	if want := types.CurrentHold(trail) == nil; wrote != want {
		t.Fatalf("after a new round, wrote another hold = %v, full trail says %v", wrote, want)
	}
}
