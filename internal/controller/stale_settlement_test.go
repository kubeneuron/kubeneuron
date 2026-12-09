// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	storesqlite "github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// settledWhileSwept opens an incident on the claim node with rec as its
// record, parks it for an operator, and returns the copy a sweep pass read
// before the operator settled the operation.
func settledWhileSwept(t *testing.T, c *Controller, st *storesqlite.Store, set func(*types.Incident)) *types.Incident {
	t.Helper()
	ctx := context.Background()
	first := openOnClaimNode(t, c, st, claimClasses[0])
	c.reconcile(ctx)
	inc := mustIncident(t, st, first.ID)
	if err := st.WithTx(ctx, func(tx store.Tx) error {
		_, err := tx.ClaimNodeRemediation(ctx, claimNode, claimNodeUID, first.ID, time.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	set(inc)
	if err := st.UpdateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	inc = mustIncident(t, st, first.ID)
	if err := c.quarantine(ctx, inc, handover{What: "parked", Check: "check", Command: settlementCommand(inc.ID)}); err != nil {
		t.Fatal(err)
	}
	stale := mustIncident(t, st, first.ID)
	if _, _, err := c.ResolveSettledCloudOperation(ctx, first.ID, "alice", "checked the pool", 0, "k1"); err != nil {
		t.Fatal(err)
	}
	return stale
}

// A sweep pass that read the incident before an operator settled its
// add-first operation cannot write over the settlement: neither hand the
// operation over again, with a new notice, nor record another outcome.
func TestStaleSweepKeepsTheOperatorsSettlementOfASuccessor(t *testing.T) {
	for _, late := range []string{"handover", "replaced"} {
		t.Run(late, func(t *testing.T) {
			ctx := context.Background()
			c, st, _ := claimFixture(t)
			stale := settledWhileSwept(t, c, st, func(inc *types.Incident) {
				at := time.Now().Add(-2 * time.Hour)
				inc.Successor = &types.SuccessorRecord{Successor: cloud.Successor{Operation: "op-1", Pool: "p", Phase: cloud.SuccessorCreated, Instance: "i-old"}, DeleteIntentAt: &at}
			})
			var err error
			switch late {
			case "handover":
				err = c.handOverSuccessorCleanup(ctx, stale, unconfirmedDeleteHandover(stale))
			case "replaced":
				err = c.endSuccessor(ctx, stale, types.SuccessorReplaced, "the pool shows the original machine gone")
			}
			if !errors.Is(err, store.ErrConflict) {
				t.Fatalf("stale write: err %v, want a conflict", err)
			}
			after := mustIncident(t, st, stale.ID)
			if after.State != types.StateResolved || after.Successor.Outcome != settledByOperator || after.Successor.NoticeState != "" || cloudOperationUnsettled(after) {
				t.Fatalf("after the stale write: state %s outcome %q notice %q unsettled %v, want the settlement kept",
					after.State, after.Successor.Outcome, after.Successor.NoticeState, cloudOperationUnsettled(after))
			}
			if n := countAudit(trail(t, st, stale.ID), "successor-"+types.SuccessorHandedOver) + countAudit(trail(t, st, stale.ID), "successor-"+types.SuccessorReplaced); n != 0 {
				t.Fatalf("%d audit rows of the stale write", n)
			}
		})
	}
}

// The same race on a remove-first plan written before plans had a version
// does not open the plan again on the resolved incident.
func TestStaleSweepKeepsTheOperatorsSettlementOfARemoveFirstPlan(t *testing.T) {
	ctx := context.Background()
	c, st, _ := claimFixture(t)
	stale := settledWhileSwept(t, c, st, func(inc *types.Incident) {
		inc.RemoveFirst = &types.RemoveFirstRecord{RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: "op-rf", Instance: "i-old", Pool: "p", Phase: cloud.RemoveFirstDeleting, PlannedAt: time.Now().Add(-10 * time.Minute)}}
	})
	rec := stale.RemoveFirst.Clone()
	rec.Phase = cloud.RemoveFirstResizing
	if err := c.saveRemoveFirst(ctx, stale, rec, "remove-first-"+string(cloud.RemoveFirstResizing), "next phase"); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("stale save: err %v, want a conflict", err)
	}
	after := mustIncident(t, st, stale.ID)
	if after.State != types.StateResolved || after.RemoveFirst.Outcome != settledByOperator || cloudOperationUnsettled(after) {
		t.Fatalf("after the stale save: state %s outcome %q unsettled %v, want the settlement kept", after.State, after.RemoveFirst.Outcome, cloudOperationUnsettled(after))
	}
	open, err := st.ListIncidents(ctx, store.IncidentFilter{OpenRemoveFirst: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 0 {
		t.Fatalf("%d open remove-first plans listed for the sweep", len(open))
	}
}

// Naming the capacity cause of an operation that ended not-created or
// released is the one write over an ended record of the same operation;
// another outcome over it is refused.
func TestCapacityCauseIsTheOnlyWriteOverAnEndedSuccessor(t *testing.T) {
	for _, ended := range []string{types.SuccessorNotCreated, types.SuccessorReleased} {
		t.Run(ended, func(t *testing.T) {
			ctx := context.Background()
			c, st, _ := claimFixture(t)
			inc := openOnClaimNode(t, c, st, claimClasses[0])
			inc.Successor = &types.SuccessorRecord{Successor: cloud.Successor{Operation: "op-1", Pool: "p", Phase: cloud.SuccessorRequested}}
			if err := st.UpdateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			inc = mustIncident(t, st, inc.ID)
			if err := c.endSuccessor(ctx, inc, ended, "no capacity"); err != nil {
				t.Fatal(err)
			}
			replaced := inc.Successor.Clone()
			replaced.Outcome = types.SuccessorReplaced
			if err := c.saveSuccessor(ctx, inc, replaced, "successor-"+types.SuccessorReplaced, "late"); !errors.Is(err, store.ErrConflict) {
				t.Fatalf("another outcome over %s: err %v, want a conflict", ended, err)
			}
			denied := inc.Successor.Clone()
			denied.Outcome = types.SuccessorCapacityDenied
			none := ""
			if err := c.saveSuccessorDetail(ctx, inc, denied, "successor-capacity-denied", "no capacity", &none); err != nil {
				t.Fatalf("capacity cause over %s: %v", ended, err)
			}
			if got := mustIncident(t, st, inc.ID).Successor.Outcome; got != types.SuccessorCapacityDenied {
				t.Fatalf("outcome %q, want %q", got, types.SuccessorCapacityDenied)
			}
		})
	}
}

// A settled plan that had not reached its delete is neither closed as not
// started by a late sweep nor planned again by a late step.
func TestStaleWritesKeepTheOperatorsSettlementOfAPlannedPlan(t *testing.T) {
	ctx := context.Background()
	c, st, _ := claimFixture(t)
	plan := cloud.RemoveFirstPlan{Operation: "op-rf", Instance: "i-old", Pool: "p", Phase: cloud.RemoveFirstPlanned, PlannedAt: time.Now().Add(-10 * time.Minute)}
	stale := settledWhileSwept(t, c, st, func(inc *types.Incident) {
		inc.RemoveFirst = &types.RemoveFirstRecord{RemoveFirstPlan: plan}
	})
	if err := c.endRemoveFirst(ctx, stale, types.RemoveFirstNotStarted, "the step stopped"); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("stale end: err %v, want a conflict", err)
	}
	if err := c.claimRemoveFirst(ctx, stale, plan); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("stale plan: err %v, want a conflict", err)
	}
	if after := mustIncident(t, st, stale.ID); after.RemoveFirst.Outcome != settledByOperator || cloudOperationUnsettled(after) {
		t.Fatalf("outcome %q unsettled %v, want the settlement kept", after.RemoveFirst.Outcome, cloudOperationUnsettled(after))
	}
}
