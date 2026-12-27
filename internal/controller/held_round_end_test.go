// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// roundEnd is how an approval round ended, with the incident's ID taken
// out so that two incidents can be compared.
type roundEnd struct {
	state          types.IncidentState
	action, result string
	messages       []string
}

func endOfRound(t *testing.T, st *sqlite.Store, notifier *recordingNotifier, id string, from int) roundEnd {
	t.Helper()
	inc := mustIncident(t, st, id)
	end := roundEnd{state: inc.State}
	entries := trail(t, st, id)
	if last := entries[len(entries)-1]; last.FromState == types.StateAwaitingApproval {
		end.action, end.result = last.Action, strings.ReplaceAll(last.Result, id, "<id>")
	}
	notifier.mu.Lock()
	defer notifier.mu.Unlock()
	for _, ev := range notifier.events[from:] {
		end.messages = append(end.messages, string(ev.Kind)+": "+strings.ReplaceAll(ev.Message, id, "<id>"))
	}
	return end
}

func (e roundEnd) equal(o roundEnd) bool {
	return e.state == o.state && e.action == o.action && e.result == o.result && strings.Join(e.messages, "\n") == strings.Join(o.messages, "\n")
}

// ownerHeldRound parks an incident on its drain, after its own cordon. When
// held, another incident then owns the repair of the node and holds a
// cordon of its own on it.
func ownerHeldRound(t *testing.T, held bool) (*Controller, *sqlite.Store, *successorPlatform, *recordingNotifier, *types.Incident) {
	t.Helper()
	p := newSuccessorPlatform()
	c, st, notifier := successorFixture(t, recoverymode.Approval, p, recoverymode.RemoveFirst)
	ctx := t.Context()
	id := openIncidentFor(t, c, types.ClassFellOffBus)
	park := waitSettled(t, c, st, id, func(i *types.Incident) bool { return i.State == types.StateAwaitingApproval && i.StepIndex == 1 })
	if !held {
		return c, st, p, notifier, park
	}
	owner := &types.Incident{ID: "repair-owner", Target: types.Target{Node: park.Target.Node, GPUUUID: "gpu-other"}, Class: types.ClassAcceleratorFault, State: types.StateNeedsHuman, RepairNodeUID: repairNodeUID(park)}
	if err := st.CreateIncident(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if err := st.WithTx(ctx, func(tx store.Tx) error {
		if err := tx.ReleaseNodeRemediation(ctx, park.ID); err != nil {
			return err
		}
		won, err := tx.ClaimNodeRemediation(ctx, owner.Target.Node, owner.RepairNodeUID, owner.ID, time.Now())
		if err == nil && won != owner.ID {
			t.Fatalf("repair owner = %q", won)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := p.CordonForOwner(ctx, owner.Target.Node, owner.ID, ""); err != nil {
		t.Fatal(err)
	}
	if err := c.advance(ctx, park); err != nil {
		t.Fatal(err)
	}
	if !auditHas(trail(t, st, park.ID), "wait-for-node-repair", owner.ID) {
		t.Fatalf("round not held by the repair owner:%s", dump(trail(t, st, park.ID)))
	}
	return c, st, p, notifier, mustIncident(t, st, park.ID)
}

func ownerCordons(p *successorPlatform, node string) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var owners []string
	for _, o := range p.cordoned[node] {
		if o == "repair-owner" {
			owners = append(owners, o)
		}
	}
	return owners
}

// A round held behind another incident's repair of the node ends as an
// unheld one does: a rejection or the deadline ends it, with the same text
// and the same check of what the incident changed. The incident it waited
// for keeps its repair and its cordon. An approved round stays held.
func TestRoundHeldByRepairOwnerEnds(t *testing.T) {
	for _, ending := range []string{"expired", "rejected", "approved"} {
		t.Run(ending, func(t *testing.T) {
			var ends [2]roundEnd
			for i, held := range []bool{false, true} {
				if ending == "approved" && !held {
					continue
				}
				c, st, p, notifier, park := ownerHeldRound(t, held)
				ctx := t.Context()
				notifier.mu.Lock()
				from := len(notifier.events)
				notifier.mu.Unlock()
				switch ending {
				case "expired":
					backdatePark(t, c, st, park.ID)
				default:
					decision := types.ApprovalRejected
					if ending == "approved" {
						decision = types.ApprovalApproved
					}
					if err := c.DecideApproval(ctx, park.ID, "alice", "cli", decision, park.ApprovalEpoch, "", ""); err != nil {
						t.Fatal(err)
					}
				}
				for range 3 {
					if err := c.advance(ctx, mustIncident(t, st, park.ID)); err != nil {
						t.Fatal(err)
					}
				}
				ends[i] = endOfRound(t, st, notifier, park.ID, from)
				if !held {
					continue
				}
				if got := ownerCordons(p, park.Target.Node); len(got) != 1 {
					t.Fatalf("repair owner's cordon = %v", got)
				}
				var owner string
				if err := st.WithTx(ctx, func(tx store.Tx) (err error) {
					owner, err = tx.NodeRemediationOwner(ctx, park.Target.Node, repairNodeUID(park))
					return err
				}); err != nil || owner != "repair-owner" {
					t.Fatalf("repair owner after the round = %q, %v", owner, err)
				}
				if ending == "approved" {
					if _, _, _, _, drained := p.counts(); ends[i].state != types.StateAwaitingApproval || drained != 0 {
						t.Fatalf("approved round under the repair owner: state=%s drained=%d", ends[i].state, drained)
					}
				}
			}
			if ending == "approved" {
				return
			}
			if ends[0].state == types.StateAwaitingApproval || !ends[0].equal(ends[1]) {
				t.Fatalf("held round ended as %+v, unheld as %+v", ends[1], ends[0])
			}
		})
	}
}

// interruptionHeldRound parks a cloud interruption's cordon. When held,
// another incident of the node is open and owns a cordon on it.
func interruptionHeldRound(t *testing.T, held bool) (*Controller, *sqlite.Store, *interruptionPlatform, *recordingNotifier, *types.Incident) {
	t.Helper()
	c, st, plat, _ := interruptionFixture(t, interruptionEngine(t, recoverymode.Approval, nil), liveLimits(), 1)
	ctx := t.Context()
	plat.announce(spotNotice("n1", time.Time{}))
	c.pollInterruptions(ctx)
	park := settle(t, c, st, interruptionIncident(t, st, "n1").ID)
	if park.State != types.StateAwaitingApproval {
		t.Fatalf("state %s, want the cordon parked", park.State)
	}
	if held {
		other := &types.Incident{ID: "node-owner", Target: types.Target{Node: "n1", GPUUUID: "GPU-n1"}, Class: types.ClassFellOffBus, State: types.StateNeedsHuman}
		if err := st.CreateIncident(ctx, other); err != nil {
			t.Fatal(err)
		}
		if err := plat.CordonForOwner(ctx, "n1", other.ID, ""); err != nil {
			t.Fatal(err)
		}
	}
	return c, st, plat, c.notifier.(*recordingNotifier), park
}

// A parked interruption cordon held by another open incident of the node
// ends as an unheld one does on a rejection or the deadline; that incident's
// cordon is not released. An approved cordon stays held.
func TestRoundHeldByInterruptionEnds(t *testing.T) {
	for _, ending := range []string{"expired", "rejected", "approved"} {
		t.Run(ending, func(t *testing.T) {
			var ends [2]roundEnd
			for i, held := range []bool{false, true} {
				if ending == "approved" && !held {
					continue
				}
				c, st, plat, notifier, park := interruptionHeldRound(t, held)
				ctx := t.Context()
				notifier.mu.Lock()
				from := len(notifier.events)
				notifier.mu.Unlock()
				switch ending {
				case "expired":
					backdatePark(t, c, st, park.ID)
				default:
					decision := types.ApprovalRejected
					if ending == "approved" {
						decision = types.ApprovalApproved
					}
					if err := c.DecideApproval(ctx, park.ID, "alice", "cli", decision, park.ApprovalEpoch, "", ""); err != nil {
						t.Fatal(err)
					}
				}
				for range 3 {
					c.reconcile(ctx)
					waitStepDone(t, c, park.ID)
				}
				ends[i] = endOfRound(t, st, notifier, park.ID, from)
				if !held {
					continue
				}
				plat.nmu.Lock()
				released := strings.Join(plat.released, " ")
				plat.nmu.Unlock()
				if strings.Contains(released, "node-owner") {
					t.Fatalf("the other incident's cordon was released: %s", released)
				}
				for _, got := range plat.cordoned() {
					if strings.HasSuffix(got, "/"+park.ID) {
						t.Fatalf("held cordon ran: %v", plat.cordoned())
					}
				}
				if ending == "approved" && ends[i].state != types.StateAwaitingApproval {
					t.Fatalf("approved cordon under the hold: state=%s", ends[i].state)
				}
			}
			if ending == "approved" {
				return
			}
			if ends[0].state == types.StateAwaitingApproval || !ends[0].equal(ends[1]) {
				t.Fatalf("held round ended as %+v, unheld as %+v", ends[1], ends[0])
			}
		})
	}
}

// parkedOn walks an approval-mode incident on n1, approving every round
// before the named step, until it is parked on that step.
func parkedOn(t *testing.T, c *Controller, st *sqlite.Store, action string) *types.Incident {
	t.Helper()
	ctx := t.Context()
	id := openOn(t, c, "n1")
	parked := step(t, c, st, id, 200)
	for range 10 {
		book, ok := c.runtimeConfig(ctx).Engine.Playbook(parked.Playbook)
		if !ok || parked.State != types.StateAwaitingApproval || book.Steps[parked.StepIndex].Action == action {
			break
		}
		if err := c.DecideApproval(ctx, id, "alice", "cli", types.ApprovalApproved, parked.ApprovalEpoch, "", ""); err != nil {
			t.Fatal(err)
		}
		parked = step(t, c, st, id, 200)
	}
	book, _ := c.runtimeConfig(ctx).Engine.Playbook(parked.Playbook)
	if parked.State != types.StateAwaitingApproval || book.Steps[parked.StepIndex].Action != action {
		t.Fatalf("not parked on %s:%s", action, dump(trail(t, st, id)))
	}
	return parked
}

// askProvider forgets the provider's last answers, so the next pass asks again.
func askProvider(c *Controller) {
	c.cloudAssessmentMu.Lock()
	ids := slices.Collect(maps.Keys(c.cloudAssessments))
	c.cloudAssessmentMu.Unlock()
	for _, id := range ids {
		askProviderAgain(c, id)
	}
}

// A parked restart the provider no longer allows is held while its round
// lasts, and the hold names resolve as the way to end the repair. A
// rejection or the deadline ends the round; an approved one stays held.
func TestParkedRecycleRefusedByTheProvider(t *testing.T) {
	for _, ending := range []string{"undecided", "expired", "rejected", "approved"} {
		t.Run(ending, func(t *testing.T) {
			ctx := t.Context()
			c, st, _ := autoFixture(t, recoverymode.Approval, autoSettings(), 4)
			c.SetEngine(ladderEngine(t, recoverymode.Approval, recoverymode.RemoveFirst, true,
				cordonDrainThen("cloud-recycle", "platform.recycle_node", "cloud-replace"),
				cordonDrainThen("cloud-replace", "platform.replace_node", "")))
			provider := &autoCloudPlatform{}
			c.platform = provider
			park := parkedOn(t, c, st, "platform.recycle_node")
			provider.recycleRefused = true
			askProvider(c)
			switch ending {
			case "expired":
				backdatePark(t, c, st, park.ID)
			case "rejected", "approved":
				decision := types.ApprovalRejected
				if ending == "approved" {
					decision = types.ApprovalApproved
				}
				if err := c.DecideApproval(ctx, park.ID, "alice", "cli", decision, park.ApprovalEpoch, "", ""); err != nil {
					t.Fatal(err)
				}
			}
			for range 3 {
				if err := c.advance(ctx, mustIncident(t, st, park.ID)); err != nil {
					t.Fatal(err)
				}
			}
			got := mustIncident(t, st, park.ID)
			entries := trail(t, st, park.ID)
			wayOut := "; the step does not start. To end the repair, run " + resolveCommand(park.ID)
			switch ending {
			case "undecided", "approved":
				if got.State != types.StateAwaitingApproval || got.StepIndex != park.StepIndex || !strings.Contains(dump(entries), wayOut) {
					t.Fatalf("state=%s step=%d, want the restart held with the way out%s", got.State, got.StepIndex, dump(entries))
				}
			case "expired":
				// The fixture's steps are simulated, so the incident did not
				// change the node.
				if got.State != types.StateExpired || !auditHas(entries, "approval-ttl", "expired without a decision") {
					t.Fatalf("state=%s, want the round expired%s", got.State, dump(entries))
				}
			case "rejected":
				if got.State != types.StateNeedsHuman || !strings.Contains(dump(entries), "The operator rejected step recycle_node") {
					t.Fatalf("state=%s, want the round rejected%s", got.State, dump(entries))
				}
			}
		})
	}
}

// readFailedPlatform answers eligibility reads with a read-failed hold
// while failing is set.
type readFailedPlatform struct {
	lateMatchPlatform
	failing bool
}

func (p *readFailedPlatform) RecoveryEligibility(ctx context.Context, pin cloud.NodeIdentity) (cloud.RecoveryEligibility, error) {
	if p.failing {
		return cloud.RecoveryEligibility{}, &cloud.RecoveryHold{Code: cloud.HoldReadFailed, Reason: "The pool could not be read.", Action: "KubeNeuron tries again in about a minute, or later when checks for other incidents come first."}
	}
	return p.lateMatchPlatform.RecoveryEligibility(ctx, pin)
}

// A replacement round held because the provider could not be read ends on
// a rejection or the deadline; an approved one stays held.
func TestRoundHeldByTheProviderEnds(t *testing.T) {
	for _, ending := range []string{"expired", "rejected", "approved"} {
		t.Run(ending, func(t *testing.T) {
			ctx := t.Context()
			c, st, _ := autoFixture(t, recoverymode.Approval, autoSettings(), 4)
			provider := &readFailedPlatform{}
			c.platform = provider
			n, err := st.GetNode(ctx, "n1")
			if err != nil {
				t.Fatal(err)
			}
			n.UID = "uid-n1"
			if err := st.UpsertNode(ctx, n); err != nil {
				t.Fatal(err)
			}
			park := parkedOn(t, c, st, "platform.replace_node")
			provider.failing = true
			askProvider(c)
			switch ending {
			case "expired":
				backdatePark(t, c, st, park.ID)
			default:
				decision := types.ApprovalRejected
				if ending == "approved" {
					decision = types.ApprovalApproved
				}
				if err := c.DecideApproval(ctx, park.ID, "alice", "cli", decision, park.ApprovalEpoch, "", ""); err != nil {
					t.Fatal(err)
				}
			}
			for range 3 {
				if err := c.advance(ctx, mustIncident(t, st, park.ID)); err != nil {
					t.Fatal(err)
				}
			}
			got := mustIncident(t, st, park.ID)
			entries := trail(t, st, park.ID)
			switch ending {
			case "approved":
				if got.State != types.StateAwaitingApproval || got.StepIndex != park.StepIndex {
					t.Fatalf("state=%s step=%d, want the replacement held%s", got.State, got.StepIndex, dump(entries))
				}
			case "expired":
				if got.State != types.StateExpired || !auditHas(entries, "approval-ttl", "expired without a decision") {
					t.Fatalf("state=%s, want the round expired%s", got.State, dump(entries))
				}
			case "rejected":
				if got.State != types.StateNeedsHuman || !strings.Contains(dump(entries), "The operator rejected step") {
					t.Fatalf("state=%s, want the round rejected%s", got.State, dump(entries))
				}
			}
		})
	}
}
