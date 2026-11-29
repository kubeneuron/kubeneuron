// SPDX-License-Identifier: Apache-2.0

package controller

// The walk counts a reopen for the flap detector before it writes the
// incident's move out of OPEN. When the janitor closes the incident first,
// that write is refused and the reopen counted for it is taken back. These
// tests run the orders of walk_janitor_conflict_test.go with a detector on
// which an earlier incident of the same node and class has resolved, and
// check that each conflict leaves what the same two writes leave one after
// the other, also for the pair's next incident.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	storesqlite "github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// txHookStore runs txHook once, as the next transaction begins: the other
// loop then writes after this loop counted the reopen and before this loop's
// own write.
type txHookStore struct {
	*listHookStore
	txHook func()
}

func (s *txHookStore) WithTx(ctx context.Context, fn func(store.Tx) error) error {
	if hook := s.txHook; hook != nil {
		s.txHook = nil
		hook()
	}
	return s.listHookStore.WithTx(ctx, fn)
}

// flapCounts is the stored flap history of the test's only node and class.
type flapCounts struct {
	Reopens int  // reopens counted in the window
	Pending bool // a resolution waits for the next reopen
}

func storedFlapCounts(t *testing.T, st *storesqlite.Store) flapCounts {
	t.Helper()
	payload, err := st.LoadSafetyState(context.Background(), "flap")
	if err != nil {
		t.Fatal(err)
	}
	var snapshot struct {
		Reopens        map[string][]time.Time `json:"reopens"`
		PendingResolve map[string]time.Time   `json:"pending_resolve"`
	}
	if err := json.Unmarshal(payload, &snapshot); err != nil {
		t.Fatal(err)
	}
	var counts flapCounts
	for _, times := range snapshot.Reopens {
		counts.Reopens += len(times)
	}
	counts.Pending = len(snapshot.PendingResolve) > 0
	return counts
}

// flapOutcome is what the two loops leave: the incident's moves and the flap
// history, then the state of the pair's next incident after the walk advanced
// it, and the flap history after that.
type flapOutcome struct {
	Moves     string
	Flap      flapCounts
	Next      types.IncidentState
	FlapAfter flapCounts
}

// A reopen is quarantined at the second cycle, so the next incident shows
// whether the race counted one cycle too many.
const testFlapThreshold = 2

func flapOutcomeOf(t *testing.T, uid string, writes func(context.Context, *testing.T, *Controller, *txHookStore)) flapOutcome {
	t.Helper()
	ctx := context.Background()
	c, hooked, _ := conflictTestController(t, uid)
	c.flap = safety.NewFlapDetector(testFlapThreshold, time.Hour)
	if err := c.flap.RestoreAndPersist(ctx, hooked.Store, nil); err != nil {
		t.Fatal(err)
	}
	target := types.Target{Node: "quickstart-demo"}
	c.flap.RecordResolved(target, types.ClassXIDApp)
	st := &txHookStore{listHookStore: hooked}
	c.store = st

	writes(ctx, t, c, st)
	if st.hook != nil || st.txHook != nil {
		t.Fatal("the other loop never wrote")
	}
	outcome := flapOutcome{Moves: strings.Join(auditMoves(t, hooked.Store), ", "), Flap: storedFlapCounts(t, hooked.Store)}

	now := time.Now()
	if err := hooked.CreateIncident(ctx, &types.Incident{
		ID: conflictIncident + "-next", Target: target, Class: types.ClassXIDApp,
		State: types.StateOpen, Playbook: "observe", DryRun: true, RepairNodeUID: uid,
		OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	c.reconcile(ctx)
	next, err := hooked.GetIncident(ctx, conflictIncident+"-next")
	if err != nil {
		t.Fatal(err)
	}
	outcome.Next, outcome.FlapAfter = next.State, storedFlapCounts(t, hooked.Store)
	return outcome
}

func TestFlapHistoryAfterAConflictIsTheHistoryWithoutIt(t *testing.T) {
	for _, tc := range vanishedNodeCases {
		t.Run(tc.name, func(t *testing.T) {
			janitorFirst := flapOutcomeOf(t, tc.uid, func(ctx context.Context, _ *testing.T, c *Controller, _ *txHookStore) {
				c.resolveIncidentsOnVanishedNodes(ctx)
				c.reconcile(ctx)
			})
			walkFirst := flapOutcomeOf(t, tc.uid, func(ctx context.Context, _ *testing.T, c *Controller, _ *txHookStore) {
				c.reconcile(ctx)
				c.resolveIncidentsOnVanishedNodes(ctx)
			})
			// One after the other: the janitor's close leaves the incident
			// uncounted, and the next incident is the first counted cycle;
			// the walk's move counts it, and the next incident is the second.
			if want := (flapOutcome{"OPEN>RESOLVED " + tc.action, flapCounts{0, true}, types.StateObserving, flapCounts{1, false}}); janitorFirst != want {
				t.Fatalf("janitor, then walk: %+v, want %+v", janitorFirst, want)
			}
			if want := (flapOutcome{"OPEN>OBSERVING observe, OBSERVING>RESOLVED " + tc.action, flapCounts{1, true}, types.StateNeedsHuman, flapCounts{2, false}}); walkFirst != want {
				t.Fatalf("walk, then janitor: %+v, want %+v", walkFirst, want)
			}

			var countedBeforeTheClose flapCounts
			for _, race := range []struct {
				name   string
				want   flapOutcome
				writes func(context.Context, *testing.T, *Controller, *txHookStore)
			}{
				{"the janitor closes before the walk counts the reopen", janitorFirst,
					func(ctx context.Context, _ *testing.T, c *Controller, st *txHookStore) {
						st.match, st.hook = walkListing, func() { c.resolveIncidentsOnVanishedNodes(ctx) }
						c.reconcile(ctx)
					}},
				{"the janitor closes after the walk counts the reopen", janitorFirst,
					func(ctx context.Context, t *testing.T, c *Controller, st *txHookStore) {
						st.match, st.hook = walkListing, func() {
							st.txHook = func() {
								countedBeforeTheClose = storedFlapCounts(t, st.Store)
								c.resolveIncidentsOnVanishedNodes(ctx)
							}
						}
						c.reconcile(ctx)
					}},
				{"the walk writes before the janitor closes", walkFirst,
					func(ctx context.Context, _ *testing.T, c *Controller, st *txHookStore) {
						st.match, st.hook = vanishedNodeListing, func() { c.reconcile(ctx) }
						c.resolveIncidentsOnVanishedNodes(ctx)
						c.resolveIncidentsOnVanishedNodes(ctx)
					}},
			} {
				t.Run(race.name, func(t *testing.T) {
					if got := flapOutcomeOf(t, tc.uid, race.writes); got != race.want {
						t.Fatalf("%+v, want %+v as without the conflict", got, race.want)
					}
				})
			}
			if countedBeforeTheClose != (flapCounts{1, false}) {
				t.Fatalf("when the janitor closed, the flap history was %+v, want the walk's reopen counted", countedBeforeTheClose)
			}
		})
	}
}
