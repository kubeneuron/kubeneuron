// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const (
	evidenceHeld = "reset held: the node has no fresh accelerator report yet that matches its runtime profile and shows that the GPU reset can run. KubeNeuron checks the evidence again when it next reaches this check, which another hold on the incident can delay; if the step is still held at a check made after the evidence deadline has passed, the incident goes to NEEDS_HUMAN, unless the check of the configuration that KubeNeuron makes before that hand-over holds it."
	labelsHeld   = "cordon held: the node's labels could not be read, so it is not known whether the node is among those where this installation allows disruptive actions (spec.safety.destructiveExecution.nodeSelector). They are read again when KubeNeuron next reaches this check, which another hold on the incident can delay; if they still cannot be read at a check made after the evidence deadline has passed, the incident goes to NEEDS_HUMAN, unless the check of the configuration that KubeNeuron makes before that hand-over holds it."
	profileHeld  = " held: it cannot be told yet whether the runtime profiles that select the node allow this step's action. This is checked again when KubeNeuron next reaches this check, which another hold on the incident can delay; if it still cannot be told at a check made after the evidence deadline has passed, the incident goes to NEEDS_HUMAN, unless the check of the configuration that KubeNeuron makes before that hand-over holds it."
	armingHeld   = "reboot held: the node's agent still registers as not armed for disruptive actions, although the node is among those where this installation allows them (spec.safety.destructiveExecution.nodeSelector). The agent's registration is read again when KubeNeuron next reaches this check, which another hold on the incident can delay; if it still registers as not armed at a check made after a grace period, the step is refused, and the incident moves on to the next playbook or goes to NEEDS_HUMAN."
)

// approveRound parks the incident's step for approval and approves it.
func approveRound(t *testing.T, c *Controller, st *sqlite.Store, id string) {
	t.Helper()
	tickHolds(t, c, st, id, 1)
	if got := incidentState(t, st, id).State; got != types.StateAwaitingApproval {
		t.Fatalf("state = %s, want the step parked for approval", got)
	}
	if err := c.DecideApproval(context.Background(), id, "human", "cli", types.ApprovalApproved, 0, "", ""); err != nil {
		t.Fatal(err)
	}
}

// requireOneHoldRowIn is requireOneHoldRow for an incident held in state.
func requireOneHoldRowIn(t *testing.T, st *sqlite.Store, id string, state types.IncidentState, want string) {
	t.Helper()
	rows := holdRows(t, st, id)
	if len(rows) != 1 || rows[0].Result != want {
		var got []string
		for _, r := range rows {
			got = append(got, r.Result)
		}
		t.Fatalf("recovery-held rows = %q, want one %q", got, want)
	}
	if inc := incidentState(t, st, id); inc.State != state {
		t.Fatalf("state = %s, want the incident held in %s", inc.State, state)
	}
}

func resetStepPlaybook() *playbook.Playbook {
	return &playbook.Playbook{Name: "prot", Target: "node", Steps: []playbook.Step{
		{Name: "reset", Action: "agent.gpu_reset", Approval: "required"},
	}}
}

// A check that cannot answer yet whether the step may run on the node says
// so in one row, written once while it stays unanswered.
func TestEachUndecidedCheckWritesOneHoldRow(t *testing.T) {
	t.Run("accelerator evidence in EVALUATING", func(t *testing.T) {
		// The walk always parks a GPU reset for approval. Exercise the
		// admission check directly while the incident is still evaluating.
		book := resetStepPlaybook()
		c, st, inc := protectionFixture(t, book, nil, nil, nil)
		allowResetOnProtectionNode(t, c)
		before := snapshotDeferrals()
		for range 5 {
			if err := c.startStep(t.Context(), inc, &book.Steps[0], "test-approver"); err != nil {
				t.Fatal(err)
			}
			c.recordHold(t.Context(), inc, types.StateEvaluating)
		}
		assertDeferred(t, before, metrics.DeferAcceleratorEvidence)
		requireOneHoldRow(t, st, inc.ID, evidenceHeld)
	})
	t.Run("runtime profile in EVALUATING", func(t *testing.T) {
		c, st, inc := protectionFixture(t, disruptivePlaybook(), nil, &listedNodePlatform{err: errors.New("list failed")}, nil)
		if err := c.SetAcceleratorRuntimeProfiles([]config.AcceleratorRuntimeProfile{observeOnlyProfile()}); err != nil {
			t.Fatal(err)
		}
		before := snapshotDeferrals()
		tickHolds(t, c, st, inc.ID, 5)
		assertDeferred(t, before, metrics.DeferProfileAction)
		requireOneHoldRow(t, st, inc.ID, "cordon"+profileHeld)
	})
	t.Run("accelerator evidence", func(t *testing.T) {
		c, st, inc := protectionFixture(t, resetStepPlaybook(), nil, nil, nil)
		approveRound(t, c, st, inc.ID)
		before := snapshotDeferrals()
		tickHolds(t, c, st, inc.ID, 5)
		assertDeferred(t, before, metrics.DeferAcceleratorEvidence)
		requireOneHoldRowIn(t, st, inc.ID, types.StateAwaitingApproval, evidenceHeld)
	})
	t.Run("node labels", func(t *testing.T) {
		book := &playbook.Playbook{Name: "prot", Target: "node", Steps: []playbook.Step{
			{Name: "cordon", Action: "platform.cordon"},
		}}
		c, st, inc := protectionFixture(t, book, nil, &listedNodePlatform{err: errors.New("list failed")}, nil)
		c.SetDestructiveNodeSelector(map[string]string{"pool": "prod"})
		before := snapshotDeferrals()
		tickHolds(t, c, st, inc.ID, 5)
		assertDeferred(t, before, metrics.DeferConfinement)
		requireOneHoldRow(t, st, inc.ID, labelsHeld)
	})
	t.Run("runtime profile", func(t *testing.T) {
		book := &playbook.Playbook{Name: "prot", Target: "node", Steps: []playbook.Step{
			{Name: "reboot", Action: "agent.reboot", Approval: "required"},
		}}
		c, st, inc := protectionFixture(t, book, nil, &listedNodePlatform{err: errors.New("list failed")}, nil)
		if err := c.SetAcceleratorRuntimeProfiles([]config.AcceleratorRuntimeProfile{observeOnlyProfile()}); err != nil {
			t.Fatal(err)
		}
		approveRound(t, c, st, inc.ID)
		before := snapshotDeferrals()
		tickHolds(t, c, st, inc.ID, 5)
		assertDeferred(t, before, metrics.DeferProfileAction)
		requireOneHoldRowIn(t, st, inc.ID, types.StateAwaitingApproval, "reboot"+profileHeld)
	})
	t.Run("arming", func(t *testing.T) {
		c, st, inc := protectionFixture(t, rebootPlaybook(), nil, nil, nil)
		c.SetDestructiveNodeSelector(map[string]string{"pool": "prod"})
		if err := st.UpsertAgentRegistration(context.Background(), &types.Node{
			Name: "n1", AgentLastSeen: time.Now(), AgentArming: types.AgentArmingUnarmed,
		}); err != nil {
			t.Fatal(err)
		}
		before := snapshotDeferrals()
		tickHolds(t, c, st, inc.ID, 5)
		assertDeferred(t, before, metrics.DeferUnarmedAgent)
		requireOneHoldRow(t, st, inc.ID, armingHeld)
	})
}

// The pass that hands a still unadmitted reset to a person past the evidence
// deadline writes no hold row before the hand-over.
func TestAnEvidenceHoldPastItsDeadlineWritesNoHoldRow(t *testing.T) {
	c, st, inc := protectionFixture(t, resetStepPlaybook(), nil, nil, nil)
	approveRound(t, c, st, inc.ID)
	cur := incidentState(t, st, inc.ID)
	// Past the evidence deadline and inside the approval's own.
	cur.StateChangedAt = time.Now().Add(-c.verifyEvidenceDeadline(context.Background()) - time.Minute)
	if err := st.UpdateIncident(context.Background(), cur); err != nil {
		t.Fatal(err)
	}
	tickHolds(t, c, st, inc.ID, 1)
	if got := incidentState(t, st, inc.ID).State; got != types.StateNeedsHuman {
		t.Fatalf("state = %s, want NEEDS_HUMAN past the evidence deadline", got)
	}
	if rows := holdRows(t, st, inc.ID); len(rows) != 0 {
		t.Fatalf("rows = %+v, want no hold row on the pass that hands the reset over", rows)
	}
}

// Once a node pause has ended, the check that holds the step next is the
// hold shown: the pause's row is not left as the current one.
func TestAnUndecidedCheckAfterAPauseIsTheCurrentHold(t *testing.T) {
	book := &playbook.Playbook{Name: "prot", Target: "node", Steps: []playbook.Step{
		{Name: "cordon", Action: "platform.cordon"},
	}}
	c, st, inc := protectionFixture(t, book, nil, &listedNodePlatform{err: errors.New("list failed")}, nil)
	c.SetDestructiveNodeSelector(map[string]string{"pool": "prod"})
	setNodePaused(t, st, "n1", true)
	tickHolds(t, c, st, inc.ID, 2)
	setNodePaused(t, st, "n1", false)
	ageHoldRow(c, inc.ID, holdRowInterval)
	tickHolds(t, c, st, inc.ID, 2)
	trail, err := st.AuditTrail(context.Background(), inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cur := types.CurrentHold(trail); cur == nil || cur.Result != labelsHeld {
		t.Fatalf("current hold = %+v, want %q", cur, labelsHeld)
	}
	if rows := holdRows(t, st, inc.ID); len(rows) != 2 {
		t.Fatalf("rows = %+v, want the pause row and the labels row", rows)
	}
}

// A reset step the node's report or its runtime profile refuses outright goes
// on at once and writes no hold row.
func TestARefusedResetWritesNoHoldRow(t *testing.T) {
	for _, tc := range []struct {
		name     string
		refuse   func(*resetlessFixture, *testing.T)
		state    types.IncidentState
		playbook string
	}{
		{"the report says no reset can run", func(f *resetlessFixture, t *testing.T) { f.report(t, time.Now(), noReset) },
			types.StateEvaluating, "reboot"},
		{"the profile does not allow the reset", func(f *resetlessFixture, t *testing.T) { f.profiles(t, observeOnlyProfile()) },
			types.StateNeedsHuman, "drain-and-reset"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := lateResetlessFixture(t, "reboot")
			tc.refuse(f, t)
			if got := f.advance(t, "inc-late"); got.State != tc.state || got.Playbook != tc.playbook {
				t.Fatalf("%s on %s; want %s on %s", got.State, got.Playbook, tc.state, tc.playbook)
			}
			if rows := holdRows(t, f.st, "inc-late"); len(rows) != 0 {
				t.Fatalf("rows = %+v, want no hold row for a refused reset", rows)
			}
		})
	}
}
