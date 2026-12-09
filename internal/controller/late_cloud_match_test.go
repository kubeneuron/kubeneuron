// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	storesqlite "github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A cloud match recorded after another writer read the incident is not
// written back to nothing by that writer's state change.
func TestStaleTransitionKeepsALateCloudMatch(t *testing.T) {
	ctx := context.Background()
	c, st, _ := claimFixture(t)
	inc := evaluatingOnClaimNode(t, c, st)
	stale := mustIncident(t, st, inc.ID)
	cur := mustIncident(t, st, inc.ID)
	pin := cloud.NodeIdentity{Node: claimNode, NodeUID: claimNodeUID, ProviderID: "p://i-1", InstanceID: "i-1", BootID: "b-1"}
	if err := c.recordLateCloudIdentity(ctx, cur, pin); err != nil {
		t.Fatal(err)
	}
	if err := c.transition(ctx, stale, types.StateResolved, "human", "manual-resolve", "fixed by hand", nil); err != nil {
		t.Fatalf("resolving from a copy read before the cloud match: %v", err)
	}
	after := mustIncident(t, st, inc.ID)
	if after.State != types.StateResolved || after.CloudIdentity == nil || *after.CloudIdentity != pin {
		t.Fatalf("incident = %s with cloud instance %+v, want it resolved with the recorded match", after.State, after.CloudIdentity)
	}
	if stale.CloudIdentity == nil || *stale.CloudIdentity != pin {
		t.Fatalf("the caller's copy has cloud instance %+v after the write, want the recorded match", stale.CloudIdentity)
	}
}

// evaluatingOnClaimNode opens an incident on the claim node and moves it to
// EVALUATING, the only state in which a late cloud match is recorded.
func evaluatingOnClaimNode(t *testing.T, c *Controller, st *storesqlite.Store) *types.Incident {
	t.Helper()
	inc := openOnClaimNode(t, c, st, claimClasses[0])
	if err := c.transition(t.Context(), inc, types.StateEvaluating, "system", "evaluate", "", nil); err != nil {
		t.Fatal(err)
	}
	return inc
}

// matchWhileJanitorRuns reports every node gone, and records the cloud match
// the first time it is asked: after the janitor listed the incidents and
// before it closes them.
type matchWhileJanitorRuns struct {
	janitorPlatform
	match func()
}

func (p *matchWhileJanitorRuns) NodeExists(context.Context, string) (bool, error) {
	if p.match != nil {
		p.match()
		p.match = nil
	}
	return false, nil
}

// The janitor closes an incident whose node is gone from the copy it listed.
// A cloud match recorded after that listing stays on the closed incident.
func TestJanitorCloseKeepsALateCloudMatch(t *testing.T) {
	ctx := context.Background()
	p := &matchWhileJanitorRuns{}
	c, st := stackTestController(t, p)
	now := time.Now()
	gone := &types.Incident{ID: "inc-gone", Target: types.Target{Node: "node-deleted"}, State: types.StateEvaluating, RepairNodeUID: "uid-1", OpenedAt: now, StateChangedAt: now}
	if err := st.CreateIncident(ctx, gone); err != nil {
		t.Fatal(err)
	}
	pin := cloud.NodeIdentity{Node: "node-deleted", NodeUID: "uid-1", ProviderID: "p://i-1", InstanceID: "i-1", BootID: "b-1"}
	matched := false
	p.match = func() {
		cur, err := st.GetIncident(ctx, gone.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.recordLateCloudIdentity(ctx, cur, pin); err != nil {
			t.Fatal(err)
		}
		matched = true
	}
	c.resolveIncidentsOnVanishedNodes(ctx)
	if !matched {
		t.Fatal("the janitor did not look the node up")
	}
	got, err := st.GetIncident(ctx, gone.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != types.StateResolved || got.CloudIdentity == nil || *got.CloudIdentity != pin {
		t.Fatalf("incident = %s with cloud instance %+v, want it closed with the recorded match", got.State, got.CloudIdentity)
	}
	trail, err := st.AuditTrail(ctx, gone.ID)
	if err != nil {
		t.Fatal(err)
	}
	if last := trail[len(trail)-1]; last.Action != "node-replaced" {
		t.Fatalf("last entry = %s, want the janitor's close", last.Action)
	}
}

// An approval round parked from a copy read before the cloud match keeps it.
func TestStaleParkKeepsALateCloudMatch(t *testing.T) {
	ctx := context.Background()
	c, st, _ := claimFixture(t)
	inc := evaluatingOnClaimNode(t, c, st)
	stale := mustIncident(t, st, inc.ID)
	cur := mustIncident(t, st, inc.ID)
	pin := cloud.NodeIdentity{Node: claimNode, NodeUID: claimNodeUID, ProviderID: "p://i-1", InstanceID: "i-1", BootID: "b-1"}
	if err := c.recordLateCloudIdentity(ctx, cur, pin); err != nil {
		t.Fatal(err)
	}
	book, ok := c.runtimeConfig(ctx).Engine.Playbook(stale.Playbook)
	if !ok {
		t.Fatalf("no playbook %q", stale.Playbook)
	}
	if err := c.parkForApproval(ctx, stale, &book.Steps[0], "waiting for a person"); err != nil {
		t.Fatalf("parking from a copy read before the cloud match: %v", err)
	}
	after := mustIncident(t, st, inc.ID)
	if after.State != types.StateAwaitingApproval || after.CloudIdentity == nil || *after.CloudIdentity != pin {
		t.Fatalf("incident = %s with cloud instance %+v, want it parked with the recorded match", after.State, after.CloudIdentity)
	}
}

// An incident that lost its cloud match before this fix, and still waits in
// EVALUATING before any step or approval round, is matched again: the earlier
// `cloud-instance-matched` entry in its trail does not stop a new match.
func TestLostCloudMatchIsMatchedAgainWhileEvaluating(t *testing.T) {
	ctx := context.Background()
	c, st, _ := autoFixture(t, recoverymode.Approval, autoSettings(), 4)
	p := &lateMatchPlatform{readErr: context.DeadlineExceeded}
	c.platform = p
	n, err := st.GetNode(ctx, "n1")
	if err != nil {
		t.Fatal(err)
	}
	n.UID = "uid-n1"
	if err := st.UpsertNode(ctx, n); err != nil {
		t.Fatal(err)
	}
	id := openOn(t, c, "n1")
	held := step(t, c, st, id, 6)
	if held.CloudIdentity != nil || held.State != types.StateEvaluating || p.matches != 1 {
		t.Fatalf("held=%+v reads=%d", held, p.matches)
	}
	if err := st.AppendAudit(ctx, &types.AuditEntry{IncidentID: id, Time: time.Now(), FromState: held.State, ToState: held.State,
		Actor: "system", Action: "cloud-instance-matched", Result: "cloud instance matched after the incident opened"}); err != nil {
		t.Fatal(err)
	}
	c.cloudAssessments[id].at = time.Now().Add(-time.Minute)
	p.readErr = nil
	got := step(t, c, st, id, 200)
	if got.CloudIdentity == nil || got.CloudIdentity.NodeUID != "uid-n1" || p.matches != 2 {
		t.Fatalf("state=%s cloud instance=%+v reads=%d, want it matched again", got.State, got.CloudIdentity, p.matches)
	}
}

// An incident that lost its cloud match before this fix, and has since opened
// an approval round, keeps no cloud instance. Its next step that takes the node
// out of service is held after the approval, and the trail says why: a drain
// and a replace alike.
func TestLostCloudMatchHoldsTheNextStep(t *testing.T) {
	for _, action := range []string{"platform.drain", "platform.replace_node"} {
		t.Run(action, func(t *testing.T) {
			ctx := context.Background()
			c, st, _ := autoFixture(t, recoverymode.Approval, autoSettings(), 4)
			c.platform = &lateMatchPlatform{}
			n, err := st.GetNode(ctx, "n1")
			if err != nil {
				t.Fatal(err)
			}
			n.UID = "uid-n1"
			if err := st.UpsertNode(ctx, n); err != nil {
				t.Fatal(err)
			}
			id := openOn(t, c, "n1")
			parked := step(t, c, st, id, 200)
			book, ok := c.runtimeConfig(ctx).Engine.Playbook(parked.Playbook)
			for ok && parked.State == types.StateAwaitingApproval && book.Steps[parked.StepIndex].Action != action {
				if err := c.DecideApproval(ctx, id, "human", "cli", types.ApprovalApproved, parked.ApprovalEpoch, "", ""); err != nil {
					t.Fatal(err)
				}
				parked = step(t, c, st, id, 200)
			}
			if !ok || parked.State != types.StateAwaitingApproval || parked.CloudIdentity == nil {
				t.Fatalf("parked=%+v", parked)
			}
			lost := *parked
			lost.CloudIdentity = nil
			if err := st.UpdateIncident(ctx, &lost); err != nil {
				t.Fatal(err)
			}
			if err := c.DecideApproval(ctx, id, "human", "cli", types.ApprovalApproved, lost.ApprovalEpoch, "", ""); err != nil {
				t.Fatal(err)
			}
			got := step(t, c, st, id, 5)
			trail, err := st.AuditTrail(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			last := trail[len(trail)-1]
			const held = "KubeNeuron could not match this node to a cloud instance, so it cannot be replaced — "
			if got.State != types.StateAwaitingApproval || got.StepIndex != parked.StepIndex || got.CloudIdentity != nil ||
				last.Action != providerRecoveryUnavailable || !strings.HasPrefix(last.Result, held) {
				t.Fatalf("incident = %s at step %d with cloud instance %+v, last entry %s %q; want the step held", got.State, got.StepIndex, got.CloudIdentity, last.Action, last.Result)
			}
			for _, e := range trail[len(trail)-3:] {
				if e.ToState == types.StateExecuting {
					t.Fatalf("step started: %+v", e)
				}
			}
		})
	}
}
