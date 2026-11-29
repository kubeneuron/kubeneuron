// SPDX-License-Identifier: Apache-2.0

package controller

// The walk claims the repair of a node in a transaction of its own, before it
// writes the park or the start of the step. These tests close the incident
// before and after each of those writes, as an operator's resolve does while
// the walk advances it, and check that a closed incident keeps no claim: the
// next incident on the node asks for its own approval instead of waiting for
// the closed one. With PostgreSQL the claim's transaction can still read the
// incident before the close commits and take the claim after it; the next
// pass of the janitors releases that claim.

import (
	"context"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	storesqlite "github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// claimHookStore runs afterClaim once, after the first transaction that
// claimed a node's repair: the operator then closes the incident after the
// walk's claim and before the walk's next write. Until a transaction claims
// a node's repair, staleRead is what transactions read for that incident: a
// read made before another transaction's close committed, as PostgreSQL's
// READ COMMITTED allows.
type claimHookStore struct {
	*listHookStore
	afterClaim func()
	staleRead  *types.Incident
}

func (s *claimHookStore) WithTx(ctx context.Context, fn func(store.Tx) error) error {
	claimed := false
	err := s.listHookStore.WithTx(ctx, func(tx store.Tx) error {
		return fn(claimSpyTx{Tx: tx, claimed: &claimed, stale: s.staleRead})
	})
	if claimed {
		s.staleRead = nil
	}
	if hook := s.afterClaim; hook != nil && claimed {
		s.afterClaim = nil
		hook()
	}
	return err
}

type claimSpyTx struct {
	store.Tx
	claimed *bool
	stale   *types.Incident
}

func (tx claimSpyTx) GetIncident(ctx context.Context, id string) (*types.Incident, error) {
	if tx.stale != nil && tx.stale.ID == id {
		stale := *tx.stale
		return &stale, nil
	}
	return tx.Tx.GetIncident(ctx, id)
}

func (tx claimSpyTx) ClaimNodeRemediation(ctx context.Context, node, uid, incidentID string, at time.Time) (string, error) {
	*tx.claimed = true
	return tx.Tx.ClaimNodeRemediation(ctx, node, uid, incidentID, at)
}

const claimNode, claimNodeUID = "n1", "inventory-uid"

var claimClasses = []types.ProblemClass{types.ClassFellOffBus, types.ClassAcceleratorFault}

// claimFixture is a live controller whose playbook cordons the node of an
// incident once a person approves, with the node in the inventory.
func claimFixture(t *testing.T) (*Controller, *storesqlite.Store, *recordingNotifier) {
	t.Helper()
	c, st, notifier := walkFixture(t, false)
	if err := st.UpsertNode(t.Context(), &types.Node{Name: claimNode, UID: claimNodeUID}); err != nil {
		t.Fatal(err)
	}
	book := &playbook.Playbook{Name: "repair", Target: "node", Steps: []playbook.Step{
		{Name: "cordon", Action: "platform.cordon", Approval: "required"},
	}}
	var policies []playbook.Policy
	for _, class := range claimClasses {
		policies = append(policies, playbook.Policy{Name: string(class), Class: class, Playbook: book.Name, Mode: recoverymode.Approval})
	}
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{book.Name: book}, policies)
	if err != nil {
		t.Fatal(err)
	}
	c.SetEngine(engine)
	return c, st, notifier
}

func openOnClaimNode(t *testing.T, c *Controller, st *storesqlite.Store, class types.ProblemClass) *types.Incident {
	t.Helper()
	sig := signal(class, claimNode, "")
	if err := c.IngestSignal(t.Context(), sig); err != nil {
		t.Fatal(err)
	}
	inc, err := st.GetOpenIncident(t.Context(), sig.Target, class)
	if err != nil {
		t.Fatal(err)
	}
	return inc
}

// claimOwner is the incident that owns the repair of the node, or "".
func claimOwner(t *testing.T, st *storesqlite.Store) string {
	t.Helper()
	var owner string
	if err := st.WithTx(t.Context(), func(tx store.Tx) (err error) {
		owner, err = tx.NodeRemediationOwner(t.Context(), claimNode, claimNodeUID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return owner
}

// claimOutcome is what the close leaves: whether the closed incident owns
// the node's repair after the walk's pass, and how the next incident on the
// node fares in the passes of the walk and the janitors after it.
type claimOutcome struct {
	Claimed    bool
	Next       types.IncidentState
	NextWaited bool // the next incident waited for the closed one
	Passes     int  // the passes the next incident took to ask for approval
	Approvals  int
}

func claimOutcomeOf(t *testing.T, writes func(context.Context, *testing.T, *Controller, *claimHookStore, string)) claimOutcome {
	t.Helper()
	ctx := context.Background()
	c, st, notifier := claimFixture(t)
	first := openOnClaimNode(t, c, st, claimClasses[0])
	c.reconcile(ctx)
	if got := mustIncident(t, st, first.ID); got.State != types.StateEvaluating || claimOwner(t, st) != "" {
		t.Fatalf("before the close: %s, owner %q; want EVALUATING and no claim", got.State, claimOwner(t, st))
	}
	// The next incident opens before the close, so that it can meet a claim
	// the closed incident keeps on the first pass after the close.
	next := openOnClaimNode(t, c, st, claimClasses[1])
	hooked := &claimHookStore{listHookStore: &listHookStore{Store: st}}
	c.store = hooked
	writes(ctx, t, c, hooked, first.ID)
	c.store = st
	if hooked.hook != nil || hooked.afterClaim != nil {
		t.Fatal("the operator never closed the incident")
	}
	if got := mustIncident(t, st, first.ID); got.State != types.StateResolved {
		t.Fatalf("closed incident is %s, want RESOLVED", got.State)
	}
	if got := mustIncident(t, st, next.ID); got.State != types.StateEvaluating {
		t.Fatalf("next incident after the close: %s, want EVALUATING", got.State)
	}
	outcome := claimOutcome{Claimed: claimOwner(t, st) == first.ID}
	// The walk first: the next incident meets the claim before the janitors
	// can release it.
	for outcome.Passes = 1; outcome.Passes < 10; outcome.Passes++ {
		c.reconcile(ctx)
		c.releaseRepairsOfClosedIncidents(ctx)
		if mustIncident(t, st, next.ID).State != types.StateEvaluating {
			break
		}
	}
	outcome.Next = mustIncident(t, st, next.ID).State
	outcome.NextWaited = auditHas(trail(t, st, next.ID), "wait-for-node-repair", "node repair is owned by incident "+first.ID)
	outcome.Approvals = len(notifier.approvals)
	return outcome
}

func resolveByHand(ctx context.Context, t *testing.T, c *Controller, id string) {
	t.Helper()
	if err := c.ResolveIncident(ctx, id, "alice", "repaired by hand"); err != nil {
		t.Fatal(err)
	}
}

func TestAClosedIncidentKeepsNoRepairClaim(t *testing.T) {
	operatorFirst := claimOutcomeOf(t, func(ctx context.Context, t *testing.T, c *Controller, _ *claimHookStore, first string) {
		resolveByHand(ctx, t, c, first)
		c.reconcile(ctx)
	})
	walkFirst := claimOutcomeOf(t, func(ctx context.Context, t *testing.T, c *Controller, _ *claimHookStore, first string) {
		c.reconcile(ctx)
		resolveByHand(ctx, t, c, first)
	})
	// One after the other: the closed incident never claimed the node, or
	// asked for its approval and released the claim when it closed. Either
	// way the next incident owns the node and asks for its own approval.
	if want := (claimOutcome{false, types.StateAwaitingApproval, false, 1, 1}); operatorFirst != want {
		t.Fatalf("operator, then walk: %+v, want %+v", operatorFirst, want)
	}
	if want := (claimOutcome{false, types.StateAwaitingApproval, false, 1, 2}); walkFirst != want {
		t.Fatalf("walk, then operator: %+v, want %+v", walkFirst, want)
	}
	for _, race := range []struct {
		name   string
		writes func(context.Context, *testing.T, *Controller, *claimHookStore, string)
	}{
		{"the operator closes before the walk claims the node",
			func(ctx context.Context, t *testing.T, c *Controller, st *claimHookStore, first string) {
				st.match, st.hook = walkListing, func() { resolveByHand(ctx, t, c, first) }
				c.reconcile(ctx)
			}},
		{"the operator closes after the walk claims the node",
			func(ctx context.Context, t *testing.T, c *Controller, st *claimHookStore, first string) {
				st.afterClaim = func() { resolveByHand(ctx, t, c, first) }
				c.reconcile(ctx)
			}},
	} {
		t.Run(race.name, func(t *testing.T) {
			if got := claimOutcomeOf(t, race.writes); got != operatorFirst {
				t.Fatalf("%+v, want %+v as when the operator closes first", got, operatorFirst)
			}
		})
	}
	// PostgreSQL: the claim's transaction read the incident before the
	// operator's close committed. The claim is taken for the closed incident;
	// the next incident waits for it for one pass, until the janitors
	// release it, and then asks for its own approval.
	t.Run("the operator closes after the claim's transaction read the incident", func(t *testing.T) {
		got := claimOutcomeOf(t, func(ctx context.Context, t *testing.T, c *Controller, st *claimHookStore, first string) {
			st.match, st.hook = walkListing, func() {
				st.staleRead = mustIncident(t, st.Store, first)
				resolveByHand(ctx, t, c, first)
			}
			c.reconcile(ctx)
		})
		if want := (claimOutcome{true, types.StateAwaitingApproval, true, 2, 1}); got != want {
			t.Fatalf("%+v, want %+v", got, want)
		}
	})
}
