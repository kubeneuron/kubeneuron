// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// countedSuccessor counts the questions to the provider about each node and
// about its pool.
type countedSuccessor struct {
	*successorPlatform
	mu    sync.Mutex
	asked map[string]int
	pools int
}

func (p *countedSuccessor) RecoveryEligibility(ctx context.Context, pin cloud.NodeIdentity) (cloud.RecoveryEligibility, error) {
	p.mu.Lock()
	p.asked[pin.Node]++
	p.mu.Unlock()
	return p.successorPlatform.RecoveryEligibility(ctx, pin)
}

func (p *countedSuccessor) RemoveFirstAvailable(ctx context.Context, pin cloud.NodeIdentity) error {
	p.mu.Lock()
	p.pools++
	p.mu.Unlock()
	return p.successorPlatform.RemoveFirstAvailable(ctx, pin)
}

func turnNode(i int) string { return fmt.Sprintf("node-%03d", i) }

// approvedBehindOneSlot is n incidents whose first step a person approved,
// while the one remediation slot belongs to the incident on n1.
func approvedBehindOneSlot(t *testing.T, n int) (*Controller, *sqlite.Store, *successorPlatform, []string) {
	t.Helper()
	ctx := context.Background()
	platform := newSuccessorPlatform()
	c, st, _ := successorFixture(t, recoverymode.Approval, platform, recoverymode.RemoveFirst)
	book := &playbook.Playbook{Name: "cloud-replace", Target: "node", Steps: []playbook.Step{
		{Name: "cordon", Action: "platform.cordon", Approval: "required"},
		{Name: "drain", Action: "platform.drain", Approval: "required"},
		{Name: "replace", Action: "platform.replace_node", Approval: "required"},
	}}
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{book.Name: book}, []playbook.Policy{{
		Name: autoPolicy, Class: types.ClassFellOffBus, Playbook: book.Name, Mode: recoverymode.Approval,
		ReplacementStrategy: recoverymode.RemoveFirst}})
	if err != nil {
		t.Fatal(err)
	}
	config := *c.runtimeConfig(ctx)
	config.SafetyLimits, config.Engine = &safety.Limits{MaxConcurrentRemediations: 1, MaxConcurrentReboots: 1}, engine
	if err := c.InstallRuntimeConfig(config); err != nil {
		t.Fatal(err)
	}
	parkedAt(t, c, st, openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA), "drain")
	ids := make([]string, n)
	for i := range n {
		node := turnNode(i)
		if err := st.UpsertNode(ctx, &types.Node{Name: node, Labels: map[string]string{"pool": "train"}}); err != nil {
			t.Fatal(err)
		}
		ids[i] = openVendorIncident(t, c, node, types.AcceleratorVendorNVIDIA)
		waitSettled(t, c, st, ids[i], func(inc *types.Incident) bool { return inc.State == types.StateAwaitingApproval })
		if err := c.DecideApproval(ctx, ids[i], "bob", "test", types.ApprovalApproved, 0, "ok", ""); err != nil {
			t.Fatal(err)
		}
	}
	c.reconcile(ctx)
	return c, st, platform, ids
}

// requireHeldForTheSlot is that every incident of approvedBehindOneSlot shows
// that it waits for the slot, and that none of the nodes was touched.
func requireHeldForTheSlot(t *testing.T, st *sqlite.Store, platform *successorPlatform, ids []string) {
	t.Helper()
	platform.mu.Lock()
	defer platform.mu.Unlock()
	for i, id := range ids {
		hold := types.CurrentHold(trail(t, st, id))
		if hold == nil || !strings.Contains(hold.Result, "the limit on targets in repair at once is reached") {
			t.Errorf("incident %s does not show that it waits for the remediation limit\n%s", id, dump(trail(t, st, id)))
		}
		if len(platform.cordoned[turnNode(i)]) > 0 {
			t.Errorf("%s was cordoned without a slot", turnNode(i))
		}
	}
}

// The check right before a step is made only for a step that the safety gate
// would admit: approved incidents that wait for the one remediation slot do
// not ask the provider pass after pass.
func TestApprovedIncidentsBehindOneSlotDoNotAskOnEveryPass(t *testing.T) {
	c, st, platform, ids := approvedBehindOneSlot(t, 8)
	counted := &countedSuccessor{successorPlatform: platform, asked: map[string]int{}}
	c.platform = counted
	c.removeFirst.mu.Lock()
	clear(c.removeFirst.entries) // no remembered answer about a pool hides a question
	c.removeFirst.mu.Unlock()
	for range 20 {
		c.reconcile(context.Background())
	}
	for i := range ids {
		if n := counted.asked[turnNode(i)]; n != 0 {
			t.Errorf("the provider was asked %d times about %s, want none: the last answer is younger than a minute", n, turnNode(i))
		}
	}
	if counted.pools != 0 {
		t.Errorf("the provider was asked %d times about the nodes' pool, want none", counted.pools)
	}
	requireHeldForTheSlot(t, st, platform, ids)
}

// An incident that holds its remediation slot is asked for as one that holds
// it: while the slots are not counted its next step is admitted, except a
// reboot. A checkpoint warning needs no slot, and its start looks at a pause
// itself.
func TestGateWouldDenyAsksForTheStepAsItWouldStart(t *testing.T) {
	const denied, admitted = true, false
	for name, tc := range map[string]struct {
		holdsSlot bool
		action    string
		prepare   func(*safety.Gate)
		want      bool
	}{
		"first step, a slot free":            {action: "platform.cordon", want: admitted},
		"first step, no slot free":           {action: "platform.cordon", prepare: occupyOnlySlot, want: denied},
		"first step, slots not counted":      {action: "platform.cordon", prepare: slotsNotCounted, want: denied},
		"later step, slots not counted":      {holdsSlot: true, action: "platform.drain", prepare: slotsNotCounted, want: admitted},
		"later reboot, slots not counted":    {holdsSlot: true, action: "agent.reboot", prepare: slotsNotCounted, want: denied},
		"later step, paused":                 {holdsSlot: true, action: "platform.drain", prepare: (*safety.Gate).Pause, want: denied},
		"checkpoint warning, no slot free":   {action: playbook.CheckpointWarningAction, prepare: occupyOnlySlot, want: admitted},
		"checkpoint warning, while paused":   {action: playbook.CheckpointWarningAction, prepare: (*safety.Gate).Pause, want: admitted},
		"checkpoint warning, not counted":    {action: playbook.CheckpointWarningAction, prepare: slotsNotCounted, want: admitted},
		"restore without a recorded quiesce": {holdsSlot: true, action: "platform.restore_accelerator_stack", prepare: (*safety.Gate).Pause, want: denied},
	} {
		t.Run(name, func(t *testing.T) {
			c, _, gate := gateCountFixture(t, 0, safety.Limits{MaxConcurrentRemediations: 1, MaxConcurrentReboots: 1}, nil)
			if tc.prepare != nil {
				tc.prepare(gate)
			}
			inc := &types.Incident{ID: "inc-a", Target: types.Target{Node: "node-a"}, RemediationSlotHeld: tc.holdsSlot}
			err := c.gateWouldDeny(context.Background(), inc, &playbook.Step{Name: "step", Action: tc.action})
			if (err != nil) != tc.want {
				t.Errorf("gateWouldDeny = %v, want denied %v", err, tc.want)
			}
		})
	}
}

func occupyOnlySlot(g *safety.Gate) { g.OccupyRemediation(types.Target{Node: "node-b"}) }

func slotsNotCounted(g *safety.Gate) { g.SetUncounted(true) }
