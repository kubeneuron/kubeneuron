// SPDX-License-Identifier: Apache-2.0

package controller

// The walk and the janitors run on their own goroutines and tick together, so
// both act on an incident whose node is not in the cluster: the janitor closes
// it while the walk advances it. Every write re-reads the row and refuses a
// stale one, so whichever writes second is refused and nothing is lost. These
// tests run both orders exactly, for the quickstart's made-up node and for a
// real node that was deleted, and check that the refused write is logged as
// what it is rather than as a failure.

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	storesqlite "github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// listHookStore runs hook once, right after the first listing that match
// accepts: the incidents that listing returned are then a stale snapshot, as
// when the other loop writes between this loop's listing and its write.
type listHookStore struct {
	*storesqlite.Store
	match func(store.IncidentFilter) bool
	hook  func()
}

func (s *listHookStore) ListIncidents(ctx context.Context, f store.IncidentFilter) ([]*types.Incident, error) {
	incidents, err := s.Store.ListIncidents(ctx, f)
	if s.hook != nil && s.match(f) {
		hook := s.hook
		s.hook = nil
		hook()
	}
	return incidents, err
}

func filterHasState(f store.IncidentFilter, state types.IncidentState) bool {
	for _, s := range f.States {
		if s == state {
			return true
		}
	}
	return false
}

// The walk lists the incidents it advances; the vanished-node janitor lists
// the same states and NEEDS_HUMAN as well.
func walkListing(f store.IncidentFilter) bool {
	return filterHasState(f, types.StateOpen) && !filterHasState(f, types.StateNeedsHuman)
}

func vanishedNodeListing(f store.IncidentFilter) bool {
	return filterHasState(f, types.StateOpen) && filterHasState(f, types.StateNeedsHuman)
}

const conflictIncident = "xid-app-quickstart-demo"

func conflictTestController(t *testing.T, uid string) (*Controller, *listHookStore, *bytes.Buffer) {
	t.Helper()
	st, err := storesqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	observe := &playbook.Playbook{Name: "observe", Target: "node",
		Steps: []playbook.Step{{Name: "Observe", Action: "notify.observe"}}}
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{"observe": observe},
		[]playbook.Policy{{Class: types.ClassXIDApp, Playbook: "observe"}})
	if err != nil {
		t.Fatal(err)
	}
	hooked := &listHookStore{Store: st}
	var logs bytes.Buffer
	c := New(hooked, nil, engine, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 2}),
		nil, &janitorPlatform{}, &hostActuator{}, nil, slog.New(slog.NewTextHandler(&logs, nil)))
	// janitorPlatform has no node of this name. An empty RepairNodeUID is the
	// quickstart's made-up node; a set one is a node that was there when the
	// incident opened.
	now := time.Now()
	if err := st.CreateIncident(context.Background(), &types.Incident{
		ID: conflictIncident, Target: types.Target{Node: "quickstart-demo"}, Class: types.ClassXIDApp,
		State: types.StateOpen, Playbook: "observe", DryRun: true, RepairNodeUID: uid,
		OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	return c, hooked, &logs
}

// logsAboveInfo returns the lines about the incident logged at WARN or ERROR.
func logsAboveInfo(logs string) []string {
	var out []string
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, "incident="+conflictIncident) &&
			(strings.Contains(line, "level=WARN") || strings.Contains(line, "level=ERROR")) {
			out = append(out, line)
		}
	}
	return out
}

func auditMoves(t *testing.T, st *storesqlite.Store) []string {
	t.Helper()
	trail, err := st.AuditTrail(context.Background(), conflictIncident)
	if err != nil {
		t.Fatal(err)
	}
	var moves []string
	for _, e := range trail {
		if e.FromState != e.ToState {
			moves = append(moves, string(e.FromState)+">"+string(e.ToState)+" "+e.Action)
		}
	}
	return moves
}

var vanishedNodeCases = []struct{ name, uid, action string }{
	{"made-up node", "", "node-unknown"},
	{"deleted node", "node-uid-x", "node-replaced"},
}

// The janitor closes the incident between the walk's listing and the walk's
// write, as in a fresh DryRun installation after `remediate quickstart-demo`.
// The walk's write is refused; that is logged at INFO with the state the walk
// read, and the incident stays closed.
func TestWalkRefusedByTheClosingOfAnIncidentOnAMissingNodeIsNotAnError(t *testing.T) {
	for _, tc := range vanishedNodeCases {
		t.Run(tc.name, func(t *testing.T) {
			c, hooked, logs := conflictTestController(t, tc.uid)
			ctx := context.Background()
			hooked.match, hooked.hook = walkListing, func() { c.resolveIncidentsOnVanishedNodes(ctx) }
			c.reconcile(ctx)
			if hooked.hook != nil {
				t.Fatal("the walk never listed the incident")
			}
			got, err := hooked.GetIncident(ctx, conflictIncident)
			if err != nil || got.State != types.StateResolved {
				t.Fatalf("incident = %+v (%v), want it closed by the janitor", got, err)
			}
			if moves := strings.Join(auditMoves(t, hooked.Store), ", "); moves != "OPEN>RESOLVED "+tc.action {
				t.Fatalf("audit moves = %s, want only the janitor's close", moves)
			}
			if bad := logsAboveInfo(logs.String()); len(bad) > 0 {
				t.Fatalf("a refused write was logged as a failure:\n%s", strings.Join(bad, "\n"))
			}
			want := `level=INFO msg="reconcile: the incident changed after this pass read it; the change was not written, and the next pass reads the incident again" incident=` + conflictIncident + " state=OPEN"
			if !strings.Contains(logs.String(), want) {
				t.Fatalf("missing %q in:\n%s", want, logs.String())
			}
		})
	}
}

// The walk writes first: the janitor's close is refused, logged at INFO, and
// the janitor's next pass closes the incident from where the walk left it.
func TestCloseRefusedByTheWalkIsNotAWarningAndTheNextPassCloses(t *testing.T) {
	for _, tc := range vanishedNodeCases {
		t.Run(tc.name, func(t *testing.T) {
			c, hooked, logs := conflictTestController(t, tc.uid)
			ctx := context.Background()
			hooked.match, hooked.hook = vanishedNodeListing, func() { c.reconcile(ctx) }
			c.resolveIncidentsOnVanishedNodes(ctx)
			if hooked.hook != nil {
				t.Fatal("the janitor never listed the incident")
			}
			got, err := hooked.GetIncident(ctx, conflictIncident)
			if err != nil || got.State != types.StateObserving {
				t.Fatalf("incident = %+v (%v), want the walk's OBSERVING", got, err)
			}
			if bad := logsAboveInfo(logs.String()); len(bad) > 0 {
				t.Fatalf("a refused write was logged as a failure:\n%s", strings.Join(bad, "\n"))
			}
			want := `level=INFO msg="closing an incident whose node is not in the cluster: the incident changed after this pass read it, and the next pass closes it" incident=` + conflictIncident + " node=quickstart-demo"
			if !strings.Contains(logs.String(), want) {
				t.Fatalf("missing %q in:\n%s", want, logs.String())
			}
			c.resolveIncidentsOnVanishedNodes(ctx)
			got, err = hooked.GetIncident(ctx, conflictIncident)
			if err != nil || got.State != types.StateResolved {
				t.Fatalf("incident = %+v (%v), want the next pass to close it", got, err)
			}
			if moves := strings.Join(auditMoves(t, hooked.Store), ", "); moves != "OPEN>OBSERVING observe, OBSERVING>RESOLVED "+tc.action {
				t.Fatalf("audit moves = %s", moves)
			}
		})
	}
}
