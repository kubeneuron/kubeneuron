// SPDX-License-Identifier: Apache-2.0

package controller

// An incident closed while one of its cloud operations was open keeps the
// repair of its node, and its claim on a node-wide step, until the operation
// ends. The settlement command takes only an operation that has not ended, so
// once the operation ends after the close the janitors release both, and the
// incidents that waited go on as when it ended before the close. That holds as well when the node
// vanished and the inventory sync dropped the claim, but the incidents that
// waited were still linked to the closed one. An operation left for an
// operator keeps the claim until the operator settles it.

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	storesqlite "github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// restartOn is a new controller process on the store and the playbooks of c.
func restartOn(t *testing.T, c *Controller, st *storesqlite.Store) *Controller {
	t.Helper()
	r := New(st, st, nil, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 4, MaxConcurrentReboots: 1}),
		safety.NewFlapDetector(3, 24*time.Hour), nil, nil, &recordingNotifier{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.SetEngine(c.runtimeConfig(context.Background()).Engine)
	return r
}

// operationEnding is how one of an incident's cloud operations ends.
type operationEnding struct {
	successor bool // an add-first successor, else a remove-first plan
	outcome   string
	held      bool // the outcome leaves the operation for an operator
}

func (e operationEnding) open(ctx context.Context, t *testing.T, st *storesqlite.Store, id string) {
	t.Helper()
	inc := mustIncident(t, st, id)
	if e.successor {
		inc.Successor = &types.SuccessorRecord{Successor: cloud.Successor{Operation: "op-1"}}
	} else {
		inc.RemoveFirst = &types.RemoveFirstRecord{RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: "op-1"}, Version: 1}
	}
	if err := st.UpdateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
}

func (e operationEnding) end(ctx context.Context, t *testing.T, c *Controller, st *storesqlite.Store, id string) {
	t.Helper()
	var err error
	if e.successor {
		err = c.endSuccessor(ctx, mustIncident(t, st, id), e.outcome, "the cloud answered")
	} else {
		err = c.endRemoveFirst(ctx, mustIncident(t, st, id), e.outcome, "the cloud answered")
	}
	if err != nil {
		t.Fatal(err)
	}
}

var operationEndings = []operationEnding{
	{false, types.RemoveFirstDeleteConfirmed, false},
	{false, types.RemoveFirstRestored, false},
	{false, types.RemoveFirstNotStarted, false},
	{false, types.RemoveFirstNeedsOperator, true},
	{true, types.SuccessorReplaced, false},
	{true, types.SuccessorReleased, false},
	{true, types.SuccessorNotCreated, false},
	{true, types.SuccessorCapacityDenied, false},
	{true, types.SuccessorHandedOver, true},
}

// takeNodeStep claims a node-wide step on the test's node for id, as a
// replacement step does, or a reboot when actionID names its action.
func takeNodeStep(t *testing.T, st *storesqlite.Store, id, actionID string) {
	t.Helper()
	if err := st.WithTx(t.Context(), func(tx store.Tx) error {
		ok, err := tx.ClaimRepairStep(t.Context(), claimNode, claimNodeUID, id, actionID, false, time.Now())
		if err == nil && !ok {
			t.Fatalf("%s could not claim a step on %s", id, claimNode)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// stepAdmitted says whether a step of id on the test's node, node-wide or on
// a device, may start now. The claim it takes is let go again.
func stepAdmitted(t *testing.T, st *storesqlite.Store, id string, device bool) bool {
	t.Helper()
	var admitted bool
	if err := st.WithTx(t.Context(), func(tx store.Tx) error {
		ok, err := tx.ClaimRepairStep(t.Context(), claimNode, claimNodeUID, id, "probe", device, time.Now())
		if err != nil || !ok {
			return err
		}
		admitted = true
		return tx.ReleaseRepairStep(t.Context(), id)
	}); err != nil {
		t.Fatal(err)
	}
	return admitted
}

func (e operationEnding) String() string {
	if e.successor {
		return "successor " + e.outcome
	}
	return "remove-first " + e.outcome
}

func TestTheRepairIsReleasedOnceTheCloudOperationEnds(t *testing.T) {
	for _, ending := range operationEndings {
		for _, resolveFirst := range []bool{true, false} {
			for _, restart := range []string{"", "between", "after both"} {
				for _, vanish := range []bool{false, true} {
					name := ending.String()
					if resolveFirst {
						name += "/resolve then end"
					} else {
						name += "/end then resolve"
					}
					if restart != "" {
						name += "/restart " + restart
					}
					if vanish {
						name += "/node vanished"
					}
					t.Run(name, func(t *testing.T) {
						ctx := context.Background()
						c, st, _ := claimFixture(t)
						first := openOnClaimNode(t, c, st, claimClasses[0])
						if got := step(t, c, st, first.ID, 3); got.State != types.StateAwaitingApproval || claimOwner(t, st) != first.ID {
							t.Fatalf("first incident %s, owner %q; want AWAITING_APPROVAL, owning the repair", got.State, claimOwner(t, st))
						}
						next := openOnClaimNode(t, c, st, claimClasses[1])
						if got := step(t, c, st, next.ID, 3); got.State != types.StateEvaluating ||
							!auditHas(trail(t, st, next.ID), "wait-for-node-repair", "node repair is owned by incident "+first.ID) {
							t.Fatalf("next incident %s, want EVALUATING, waiting for %s%s", got.State, first.ID, dump(trail(t, st, next.ID)))
						}
						takeNodeStep(t, st, first.ID, "")
						ending.open(ctx, t, st, first.ID)

						events := []func(*Controller){
							func(c *Controller) { resolveByHand(ctx, t, c, first.ID) },
							func(c *Controller) { ending.end(ctx, t, c, st, first.ID) },
						}
						if !resolveFirst {
							events[0], events[1] = events[1], events[0]
						}
						events[0](c)
						if restart == "between" {
							c = restartOn(t, c, st)
						}
						events[1](c)
						if got := mustIncident(t, st, first.ID); got.State != types.StateResolved {
							t.Fatalf("first incident %s, want RESOLVED", got.State)
						}
						if vanish {
							// The inventory sync found no Node of that identity.
							if err := st.WithTx(ctx, func(tx store.Tx) error { return tx.ReleaseVanishedRepairNode(ctx, claimNode, claimNodeUID) }); err != nil {
								t.Fatal(err)
							}
						}
						if restart == "after both" {
							// Both happened before this controller started, as for an
							// incident closed before an upgrade.
							c = restartOn(t, c, st)
						}
						c.releaseRepairsOfClosedIncidents(ctx)
						c.releaseRepairsOfClosedIncidents(ctx)

						released := countAudit(trail(t, st, next.ID), "node-repair-released")
						// The node's incarnation that vanished took the step's claim with it.
						for _, device := range []bool{false, true} {
							if got, want := stepAdmitted(t, st, next.ID, device), !ending.held || vanish; got != want {
								t.Fatalf("a step of the next incident (on a device: %v) admitted %v, want %v%s", device, got, want, dump(trail(t, st, next.ID)))
							}
						}
						if ending.held {
							want := first.ID
							if vanish {
								want = ""
							}
							if owner := claimOwner(t, st); owner != want || released != 0 {
								t.Fatalf("%q owns the repair, next incident released %d times; want %q, the next incident waiting", owner, released, want)
							}
							if got := step(t, c, st, next.ID, 2); got.State != types.StateEvaluating {
								t.Fatalf("next incident %s, want EVALUATING, still waiting%s", got.State, dump(trail(t, st, next.ID)))
							}
							return
						}
						if owner := claimOwner(t, st); owner != "" || released != 1 {
							t.Fatalf("%q owns the repair, next incident released %d times; want nobody, released once%s",
								owner, released, dump(trail(t, st, first.ID)))
						}
						// The janitors release it only when the close could not.
						want := 0
						if resolveFirst {
							want = 1
						}
						if n := countAudit(trail(t, st, first.ID), releaseNodeRepairAction); n != want {
							t.Fatalf("%d releases by the janitors recorded, want %d", n, want)
						}
						// The incident that waited takes the repair of the node
						// that is still there and asks for its own approval.
						if got := step(t, c, st, next.ID, 2); got.State != types.StateAwaitingApproval || claimOwner(t, st) != next.ID {
							t.Fatalf("next incident %s, owner %q; want AWAITING_APPROVAL, owning the repair%s",
								got.State, claimOwner(t, st), dump(trail(t, st, next.ID)))
						}
					})
				}
			}
		}
	}
}

// An earlier version released only the claim on the node when the operation
// ended after the close, and left the claim on the node-wide step. The first
// pass of the janitors after the upgrade releases it, unless the operation is
// left for an operator.
func TestAStepClaimLeftWithoutTheNodeClaimIsReleased(t *testing.T) {
	for _, ending := range operationEndings {
		for _, restart := range []bool{false, true} {
			name := ending.String()
			if restart {
				name += "/restart"
			}
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				c, st, _ := claimFixture(t)
				first := openOnClaimNode(t, c, st, claimClasses[0])
				if got := step(t, c, st, first.ID, 3); got.State != types.StateAwaitingApproval || claimOwner(t, st) != first.ID {
					t.Fatalf("first incident %s, owner %q; want AWAITING_APPROVAL, owning the repair", got.State, claimOwner(t, st))
				}
				next := openOnClaimNode(t, c, st, claimClasses[1])
				step(t, c, st, next.ID, 3)
				takeNodeStep(t, st, first.ID, "")
				ending.open(ctx, t, st, first.ID)
				resolveByHand(ctx, t, c, first.ID)
				ending.end(ctx, t, c, st, first.ID)
				// What the earlier version's janitors left: the claim on the
				// node and the incidents that waited are released, the claim
				// on the step is not.
				if err := st.WithTx(ctx, func(tx store.Tx) error {
					if _, err := tx.ReleaseRepairFollowers(ctx, first.ID, time.Now(), "it was closed and still held the repair"); err != nil {
						return err
					}
					return tx.ReleaseNodeRemediation(ctx, first.ID)
				}); err != nil {
					t.Fatal(err)
				}
				if owner := claimOwner(t, st); owner != "" || stepAdmitted(t, st, next.ID, false) || stepAdmitted(t, st, next.ID, true) {
					t.Fatalf("before the pass: %q owns the repair, or a step of the next incident is admitted; want nobody, no step", owner)
				}
				if restart {
					c = restartOn(t, c, st)
				}
				c.releaseRepairsOfClosedIncidents(ctx)
				for _, device := range []bool{false, true} {
					if got, want := stepAdmitted(t, st, next.ID, device), !ending.held; got != want {
						t.Fatalf("after the first pass, a step of the next incident (on a device: %v) admitted %v, want %v%s", device, got, want, dump(trail(t, st, first.ID)))
					}
				}
				c.releaseRepairsOfClosedIncidents(ctx)
				want := 1
				if ending.held {
					want = 0
				}
				if n := countAudit(trail(t, st, first.ID), releaseRepairStepAction); n != want {
					t.Fatalf("%d step releases recorded, want %d%s", n, want, dump(trail(t, st, first.ID)))
				}
				if want == 1 && !auditHas(trail(t, st, first.ID), releaseRepairStepAction, "Released the repair step on node "+claimNode+", which this incident still held after it closed.") {
					t.Fatalf("no step release text%s", dump(trail(t, st, first.ID)))
				}
			})
		}
	}
}
