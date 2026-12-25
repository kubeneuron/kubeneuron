// SPDX-License-Identifier: Apache-2.0

package controller

// A closed incident could keep the repair of its node when the walk claimed
// the node for it after an operator resolved it, and v1.0.0-rc.2 leaves such
// claims in the store. The janitors release a claim that a closed incident
// holds although its close would have released it, and keep the claims a
// closed incident holds on purpose: while one of its cloud operations is
// unsettled.

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	storesqlite "github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// takeClaim claims the repair of the test's node for id, as the walk did for
// an incident it had read before an operator resolved it.
func takeClaim(t *testing.T, st *storesqlite.Store, id string) {
	t.Helper()
	if err := st.WithTx(t.Context(), func(tx store.Tx) error {
		owner, err := tx.ClaimNodeRemediation(t.Context(), claimNode, claimNodeUID, id, time.Now())
		if err == nil && owner != id {
			t.Fatalf("claim owner %q, want %q", owner, id)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func countAudit(entries []*types.AuditEntry, action string) int {
	n := 0
	for _, e := range entries {
		if e.Action == action {
			n++
		}
	}
	return n
}

func TestJanitorsReleaseTheRepairAClosedIncidentStillHolds(t *testing.T) {
	ctx := context.Background()
	c, st, notifier := claimFixture(t)
	first := openOnClaimNode(t, c, st, claimClasses[0])
	c.reconcile(ctx)
	resolveByHand(ctx, t, c, first.ID)
	takeClaim(t, st, first.ID)
	next := openOnClaimNode(t, c, st, claimClasses[1])
	if got := step(t, c, st, next.ID, 3); got.State != types.StateEvaluating ||
		!auditHas(trail(t, st, next.ID), "wait-for-node-repair", "node repair is owned by incident "+first.ID) {
		t.Fatalf("before the janitors: next incident %s; want EVALUATING, waiting for %s", got.State, first.ID)
	}

	var logs bytes.Buffer
	c.log = slog.New(slog.NewTextHandler(&logs, nil))
	c.releaseRepairsOfClosedIncidents(ctx)
	if owner := claimOwner(t, st); owner != "" {
		t.Fatalf("after the janitors: %q owns the repair, want nobody", owner)
	}
	if !auditHas(trail(t, st, first.ID), releaseNodeRepairAction, "Released the repair of node n1, which this incident still held after it closed.") {
		t.Fatalf("closed incident's trail: %s", dump(trail(t, st, first.ID)))
	}
	if !auditHas(trail(t, st, next.ID), "node-repair-released", "previous owner released repair: it was closed and still held the repair") {
		t.Fatalf("next incident's trail: %s", dump(trail(t, st, next.ID)))
	}
	if want := `level=INFO msg="released the repair of a node that a closed incident still held" incident=` + first.ID + " node=" + claimNode; !strings.Contains(logs.String(), want) {
		t.Fatalf("log %q, want %q", logs.String(), want)
	}

	// The incident that waited asks for its own approval on the next pass.
	if got := step(t, c, st, next.ID, 1); got.State != types.StateAwaitingApproval || claimOwner(t, st) != next.ID ||
		len(notifier.approvals) != 1 || notifier.approvals[0] != next.ID+"/cordon" {
		t.Fatalf("next incident %s, owner %q, approvals %v; want AWAITING_APPROVAL, owning the repair, its own approval",
			got.State, claimOwner(t, st), notifier.approvals)
	}
	c.releaseRepairsOfClosedIncidents(ctx)
	if n := countAudit(trail(t, st, first.ID), releaseNodeRepairAction); n != 1 {
		t.Fatalf("%d releases recorded, want 1", n)
	}
	if n := countAudit(trail(t, st, next.ID), "wait-for-node-repair"); n != 1 {
		t.Fatalf("next incident waited %d times, want 1", n)
	}
}

func TestReleasedAfterClose(t *testing.T) {
	closed := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	before, after := closed.Add(-time.Minute), closed.Add(time.Minute)
	resolve := &types.AuditEntry{FromState: types.StateEvaluating, ToState: types.StateResolved, Action: "manual-resolve"}
	replaced := []*types.AuditEntry{
		stepRow(&types.AuditEntry{Result: auditStepOutcomeResult("platform.replace_node", false, true)}),
		{FromState: types.StateVerifying, ToState: types.StateResolved, Action: "resolve", Params: map[string]string{"infrastructure_evidence": "verified_replacement_node"}},
	}
	successor := func(outcome string, ended *time.Time) *types.SuccessorRecord {
		return &types.SuccessorRecord{Successor: cloud.Successor{Operation: "op-1"}, Outcome: outcome, EndedAt: ended}
	}
	for _, tc := range []struct {
		name             string
		state            types.IncidentState
		successor        *types.SuccessorRecord
		removeFirst      *types.RemoveFirstRecord
		trail            []*types.AuditEntry
		claim, followers bool
	}{
		{"resolved by hand", types.StateResolved, nil, nil, []*types.AuditEntry{resolve}, true, true},
		{"expired", types.StateExpired, nil, nil, []*types.AuditEntry{{FromState: types.StateAwaitingApproval, ToState: types.StateExpired, Action: "approval-ttl"}}, true, true},
		{"superseded", types.StateSuperseded, nil, nil, []*types.AuditEntry{{FromState: types.StateEvaluating, ToState: types.StateSuperseded, Action: nodeRemovedOutsideAction}}, true, true},
		{"open", types.StateAwaitingApproval, nil, nil, []*types.AuditEntry{{FromState: types.StateEvaluating, ToState: types.StateAwaitingApproval}}, false, false},
		{"needs a person", types.StateNeedsHuman, nil, nil, []*types.AuditEntry{{FromState: types.StateEvaluating, ToState: types.StateNeedsHuman}}, false, false},
		{"close not in the trail", types.StateResolved, nil, nil, nil, false, false},
		{"replacement ended before the close", types.StateResolved, successor(types.SuccessorReleased, &before), nil, []*types.AuditEntry{resolve}, true, true},
		{"replacement ended at the close", types.StateResolved, successor(settledByOperator, &closed), nil, []*types.AuditEntry{resolve}, true, true},
		{"replacement ended after the close", types.StateResolved, successor(types.SuccessorReplaced, &after), nil, []*types.AuditEntry{resolve}, true, true},
		{"replacement open", types.StateResolved, successor("", nil), nil, []*types.AuditEntry{resolve}, false, false},
		{"replacement handed to an operator", types.StateResolved, successor(types.SuccessorHandedOver, &before), nil, []*types.AuditEntry{resolve}, false, false},
		{"replacement ended without a time", types.StateResolved, successor(types.SuccessorReleased, nil), nil, []*types.AuditEntry{resolve}, true, true},
		{"remove-first ended before the close", types.StateResolved, nil, &types.RemoveFirstRecord{Outcome: types.RemoveFirstNotStarted, EndedAt: &before}, []*types.AuditEntry{resolve}, true, true},
		{"remove-first ended after the close", types.StateResolved, nil, &types.RemoveFirstRecord{Outcome: types.RemoveFirstDeleteConfirmed, EndedAt: &after}, []*types.AuditEntry{resolve}, true, true},
		{"remove-first open", types.StateResolved, nil, &types.RemoveFirstRecord{}, []*types.AuditEntry{resolve}, false, false},
		{"replacement ended after the close, replaced by its own step", types.StateResolved, successor(types.SuccessorReplaced, &after), nil, replaced, true, false},
		{"remove-first left for an operator", types.StateResolved, nil, &types.RemoveFirstRecord{Outcome: types.RemoveFirstNeedsOperator, EndedAt: &before}, []*types.AuditEntry{resolve}, false, false},
		// Its own step replaced the node: the incidents that wait are to
		// check the replacement, as when the verification resolves it.
		{"replaced by its own step", types.StateResolved, nil, nil, replaced, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inc := &types.Incident{ID: "x", State: tc.state, StateChangedAt: closed, Successor: tc.successor, RemoveFirst: tc.removeFirst}
			claim, followers, err := releasedAfterClose(inc, func() ([]*types.AuditEntry, error) { return tc.trail, nil })
			if err != nil || claim != tc.claim || followers != tc.followers {
				t.Fatalf("claim %v, followers %v, err %v; want %v, %v", claim, followers, err, tc.claim, tc.followers)
			}
		})
	}
}

// sweepingStore runs the janitors' release after every transaction that
// commits, as if their pass came right then.
type sweepingStore struct {
	*storesqlite.Store
	c        *Controller
	sweeping bool
}

func (s *sweepingStore) WithTx(ctx context.Context, fn func(store.Tx) error) error {
	err := s.Store.WithTx(ctx, fn)
	if err == nil && !s.sweeping {
		s.sweeping = true
		s.c.releaseRepairsOfClosedIncidents(ctx)
		s.sweeping = false
	}
	return err
}

// Every close writes what it releases in the transaction that closes the
// incident. A pass of the janitors between any two transactions of a close
// therefore releases nothing: one pass is enough to tell a claim the close
// would have released from one it keeps.
func TestJanitorsReleaseNothingWhileAnIncidentCloses(t *testing.T) {
	keepsOperation := func(ctx context.Context, t *testing.T, c *Controller, st *storesqlite.Store, id string) {
		inc := mustIncident(t, st, id)
		inc.Successor = &types.SuccessorRecord{Successor: cloud.Successor{Operation: "op-1"}}
		if err := st.UpdateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
		resolveByHand(ctx, t, c, id)
	}
	for _, tc := range []struct {
		name  string
		keeps bool // the closed incident keeps the claim
		close func(context.Context, *testing.T, *Controller, *storesqlite.Store, string)
	}{
		{"an operator resolves it", false, func(ctx context.Context, t *testing.T, c *Controller, _ *storesqlite.Store, id string) {
			resolveByHand(ctx, t, c, id)
		}},
		{"its approval expires", false, func(ctx context.Context, t *testing.T, c *Controller, st *storesqlite.Store, id string) {
			c.SetTimings(0, time.Nanosecond)
			if got := step(t, c, st, id, 1); got.State != types.StateExpired {
				t.Fatalf("%s, want EXPIRED", got.State)
			}
		}},
		{"an operator rejects it, then resolves it", false, func(ctx context.Context, t *testing.T, c *Controller, st *storesqlite.Store, id string) {
			if err := c.DecideApproval(ctx, id, "alice", "cli", types.ApprovalRejected, 0, "", ""); err != nil {
				t.Fatal(err)
			}
			if got := step(t, c, st, id, 1); got.State != types.StateNeedsHuman {
				t.Fatalf("%s after the rejection, want NEEDS_HUMAN", got.State)
			}
			resolveByHand(ctx, t, c, id)
		}},
		{"it closes with a replacement open", true, keepsOperation},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, sweep := range []bool{false, true} {
				ctx := context.Background()
				c, st, _ := claimFixture(t)
				first := openOnClaimNode(t, c, st, claimClasses[0])
				if got := step(t, c, st, first.ID, 3); got.State != types.StateAwaitingApproval || claimOwner(t, st) != first.ID {
					t.Fatalf("before the close: %s, owner %q; want AWAITING_APPROVAL, owning the repair", got.State, claimOwner(t, st))
				}
				if sweep {
					c.store = &sweepingStore{Store: st, c: c}
				}
				tc.close(ctx, t, c, st, first.ID)
				c.store = st
				if got := mustIncident(t, st, first.ID); !got.State.Terminal() {
					t.Fatalf("incident %s, want it closed", got.State)
				}
				want := ""
				if tc.keeps {
					want = first.ID
				}
				if owner := claimOwner(t, st); owner != want {
					t.Fatalf("janitors after every transaction %v: %q owns the repair, want %q", sweep, owner, want)
				}
				if n := countAudit(trail(t, st, first.ID), releaseNodeRepairAction); n != 0 {
					t.Fatalf("janitors after every transaction %v: %d releases recorded", sweep, n)
				}
				// The janitors keep the claim of a closed incident whose
				// replacement is still open.
				c.releaseRepairsOfClosedIncidents(ctx)
				if owner := claimOwner(t, st); owner != want {
					t.Fatalf("after another pass: %q owns the repair, want %q", owner, want)
				}
			}
		})
	}
}
