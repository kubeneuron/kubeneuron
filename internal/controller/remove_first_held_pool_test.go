// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// leaveForOperator opens an incident on node whose plan on pool was left for
// an operator.
func leaveForOperator(t *testing.T, c *Controller, st *sqlite.Store, node, pool string) *types.Incident {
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
