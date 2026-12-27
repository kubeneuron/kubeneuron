// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// leaveForOperator opens an incident on node whose plan on pool was left for
// an operator.
func leaveForOperator(t *testing.T, c *Controller, st store.Store, node, pool string) *types.Incident {
	t.Helper()
	inc := mustIncident(t, st, openOn(t, c, node))
	now := time.Now()
	inc.State, inc.StateChangedAt = types.StateNeedsHuman, now
	inc.RemoveFirst = &types.RemoveFirstRecord{RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: inc.ID + "-a1", Instance: "i-" + node, Pool: pool,
		Phase: cloud.RemoveFirstResizing, PlannedAt: now, Restore: "resize " + pool + " --num-nodes 4"},
		Outcome: types.RemoveFirstNeedsOperator, Reason: "the pool size could not be confirmed", EndedAt: &now}
	if err := st.UpdateIncident(context.Background(), inc); err != nil {
		t.Fatal(err)
	}
	return inc
}

// A plan left for an operator holds its pool until it is settled: a new
// replacement there fails at once, naming the incident and the command,
// without waiting and without a plan.
func TestRemoveFirstRefusedWhilePoolHeldForOperator(t *testing.T) {
	for _, plain := range []bool{false, true} {
		name := "needs operator"
		if plain {
			name = "resolved without settlement"
		}
		t.Run(name, func(t *testing.T) {
			p := newPlannedPlatform()
			c, st := plannedFixture(t, p)
			ctx := context.Background()
			held := leaveForOperator(t, c, st, "n3", "gpu")
			if plain {
				if err := c.ResolveIncident(ctx, held.ID, "operator", "looked at it"); err != nil {
					t.Fatal(err)
				}
				if got := mustIncident(t, st, held.ID); got.State != types.StateResolved || got.RemoveFirst.Outcome != types.RemoveFirstNeedsOperator {
					t.Fatalf("plain resolve: state %s, outcome %q", got.State, got.RemoveFirst.Outcome)
				}
			}
			next := mustIncident(t, st, openOn(t, c, "n1"))
			short, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			start := time.Now()
			_, handled, err := c.replaceRemoveFirst(short, next, p, *next.CloudIdentity)
			if !errors.Is(err, errPoolHeldForOperator) || !handled {
				t.Fatalf("replacement on a held pool: handled=%v err=%v", handled, err)
			}
			if waited := time.Since(start); waited > 2*time.Second {
				t.Fatalf("the refusal waited %s", waited)
			}
			want := "platform.replace_node: node pool gpu waits for an operator after incident " + held.ID + " (operation " + held.ID + "-a1): " +
				"check the pool's size, set it back if it is short, and run " + settlementCommand(held.ID) + "; this repair is refused until then"
			if err.Error() != want {
				t.Fatalf("refusal\n%s\nwant\n%s", err, want)
			}
			if got := mustIncident(t, st, next.ID); got.RemoveFirst != nil || len(p.deletes) != 0 {
				t.Fatalf("plan %+v, deletes %v", got.RemoveFirst, p.deletes)
			}

			if _, _, err := c.ResolveSettledCloudOperation(ctx, held.ID, "operator", "set the pool back", 0, "settle"); err != nil {
				t.Fatal(err)
			}
			result, handled, err := c.replaceRemoveFirst(ctx, next, p, *next.CloudIdentity)
			if err != nil || !handled || result == nil || !result.OK || p.deletes[successorOperation(next)] != 1 {
				t.Fatalf("after settlement: result=%+v handled=%v deletes=%v err=%v", result, handled, p.deletes, err)
			}
		})
	}
}

// A plan left for an operator on another pool, or on a pool of the same name
// at another provider, does not hold this one.
func TestRemoveFirstNotHeldByAnotherPool(t *testing.T) {
	for name, other := range map[string]func(*types.Incident){
		"another pool":     func(inc *types.Incident) { inc.RemoveFirst.Pool = "cpu" },
		"another provider": func(inc *types.Incident) { inc.CloudIdentity.ProviderID = "other://zone/i-n3" },
	} {
		t.Run(name, func(t *testing.T) {
			p := newPlannedPlatform()
			c, st := plannedFixture(t, p)
			ctx := context.Background()
			held := leaveForOperator(t, c, st, "n3", "gpu")
			other(held)
			if err := st.UpdateIncident(ctx, held); err != nil {
				t.Fatal(err)
			}
			next := mustIncident(t, st, openOn(t, c, "n1"))
			result, handled, err := c.replaceRemoveFirst(ctx, next, p, *next.CloudIdentity)
			if err != nil || !handled || result == nil || !result.OK {
				t.Fatalf("result=%+v handled=%v err=%v", result, handled, err)
			}
		})
	}
}

// A plan left for an operator without a pool name holds no pool: it cannot
// be told apart from another plan without one.
func TestRemoveFirstNotHeldWithoutPoolName(t *testing.T) {
	c, st := plannedFixture(t, newPlannedPlatform())
	ctx := context.Background()
	leaveForOperator(t, c, st, "n3", "")
	mine := mustIncident(t, st, openOn(t, c, "n1"))
	err := c.saveRemoveFirst(ctx, mine, &types.RemoveFirstRecord{RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: "rf-mine-a1",
		Phase: cloud.RemoveFirstPlanned, PlannedAt: time.Now()}}, "remove-first-planned", "")
	if err != nil {
		t.Fatalf("a plan without a pool name refused: %v", err)
	}
}

// A failed list of the incidents left for a person is no sign that their pools
// were settled: the pools stay shown as held until a list that can be read
// does not have them.
func TestHeldPoolStaysNotedAfterAFailedList(t *testing.T) {
	onBothStores(t, func(t *testing.T, base failoverStore) {
		ctx := t.Context()
		st := &unreadStore{failoverStore: base, AcceleratorReportStore: base.(store.AcceleratorReportStore)}
		p := newPlannedPlatform()
		c, _ := successorOnStore(t, st, recoverymode.Approval, p.successorPlatform, recoverymode.RemoveFirst, 0)
		c.platform = p
		leave := func(node, planned string) *types.Incident {
			t.Helper()
			left := leaveForOperator(t, c, st, node, "train")
			left.RemoveFirst.State = map[string]string{types.RemoveFirstHeldFor: types.RemoveFirstHeldForOperator,
				types.RemoveFirstHeldCurrent: "3", types.RemoveFirstHeldPlanned: planned}
			if err := base.UpdateIncident(ctx, left); err != nil {
				t.Fatal(err)
			}
			return left
		}
		left := leave("n3", "4")
		leave("n2", "5")
		notes := func(want int, when string) []string {
			t.Helper()
			c.reconcile(ctx)
			requireNoStep(t, c)
			got := c.heldResizes()["train"]
			if len(got) != want {
				t.Fatalf("%s: notes %q, want %d", when, got, want)
			}
			return got
		}
		read := notes(2, "left for a person")
		st.parked = true
		for range 2 {
			if got := notes(2, "after a failed list"); !slices.Equal(got, read) {
				t.Fatalf("notes %q, want them in the same order: %q", got, read)
			}
		}
		if _, _, err := c.ResolveSettledCloudOperation(ctx, left.ID, "operator", "set the pool back", 0, "settle"); err != nil {
			t.Fatal(err)
		}
		st.parked = false
		notes(1, "one settled and read")
		st.parked = true
		notes(1, "a failed list after that")
	})
}

// The open records are read on their own: a failed list of the others does not
// hide their pools, nor does an older read of an incident win over this one.
func TestOpenHeldPoolIsNotedWithoutTheOthers(t *testing.T) {
	ctx := t.Context()
	p := newRefusedPool()
	c, st := plannedFixture(t, p.plannedPlatform)
	c.platform = p
	id := openOn(t, c, "n1")
	if _, err := c.recycleNodeStep(ctx, mustIncident(t, st, id), true); err == nil {
		t.Fatal("refusal returned success")
	}
	c = restartWith(t, c, st, p)
	p.readErr = errors.New("offline")
	c.store = &unreadStore{failoverStore: st, AcceleratorReportStore: st, parked: true}
	older := mustIncident(t, st, id)
	older.RemoveFirst = nil
	c.held.noted = []*types.Incident{older}
	c.sweepRemoveFirst(ctx)
	if got := c.heldResizes()["gpu"]; len(got) != 1 {
		t.Fatalf("notes %q, want the open record's", got)
	}
}

// A record that was open and is handed to a person is in neither list while
// the list of the others fails: its pool stays shown as held, whether the
// failures began before the hand-over or after it.
func TestHeldPoolStaysNotedWhenHandedOverDuringFailedLists(t *testing.T) {
	for _, failing := range []bool{true, false} {
		t.Run(fmt.Sprintf("failing before %t", failing), func(t *testing.T) {
			ctx := t.Context()
			p := newRefusedPool()
			c, st := plannedFixture(t, p.plannedPlatform)
			c.platform = p
			id := openOn(t, c, "n1")
			if _, err := c.recycleNodeStep(ctx, mustIncident(t, st, id), true); err == nil {
				t.Fatal("refusal returned success")
			}
			c = restartWith(t, c, st, p)
			p.readErr = errors.New("offline")
			unread := &unreadStore{failoverStore: st, AcceleratorReportStore: st, parked: failing}
			c.store = unread
			held := func(when string) string {
				t.Helper()
				c.sweepRemoveFirst(ctx)
				got := c.heldResizes()["gpu"]
				if len(got) != 1 {
					t.Fatalf("%s: notes %q, want one", when, got)
				}
				return got[0]
			}
			before := held("open")
			if got := held("still open"); got != before {
				t.Fatalf("note %q, want %q", got, before)
			}

			inc := mustIncident(t, st, id)
			inc.State = types.StateNeedsHuman
			inc.RemoveFirst.Outcome = types.RemoveFirstNeedsOperator
			inc.RemoveFirst.State = map[string]string{types.RemoveFirstHeldFor: types.RemoveFirstHeldForOperator,
				types.RemoveFirstHeldCurrent: "3", types.RemoveFirstHeldPlanned: "4"}
			if err := st.UpdateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			unread.parked = true
			for range 2 {
				if got := held("handed over, the list fails"); got != before {
					t.Fatalf("note %q, want the last one read: %q", got, before)
				}
			}
			unread.parked = false
			if got := held("handed over and read"); got != types.RemoveFirstHeldNote(inc) || got == before {
				t.Fatalf("note %q, want %q", got, types.RemoveFirstHeldNote(inc))
			}
		})
	}
}
