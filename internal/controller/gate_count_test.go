// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// countFailStore fails the rebuild's listing (every non-halted state) the
// first fails times, then reads through. afterList, when set, runs once right
// after the first listing that succeeds.
type countFailStore struct {
	*sqlite.Store
	fails     int
	afterList func()
}

var errListDown = errors.New("store unavailable")

func (s *countFailStore) ListIncidents(ctx context.Context, f store.IncidentFilter) ([]*types.Incident, error) {
	if filterHasState(f, types.StateExecuting) && filterHasState(f, types.StateOpen) {
		if s.fails > 0 {
			s.fails--
			return nil, errListDown
		}
		incidents, err := s.Store.ListIncidents(ctx, f)
		if hook := s.afterList; hook != nil {
			s.afterList = nil
			hook()
		}
		return incidents, err
	}
	return s.Store.ListIncidents(ctx, f)
}

// gateCountFixture is a controller whose store fails the rebuild's listing
// fails times, with a cordon-then-reboot playbook and the given caps.
func gateCountFixture(t *testing.T, fails int, limits safety.Limits, log *slog.Logger) (*Controller, *countFailStore, *safety.Gate) {
	t.Helper()
	db, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	st := &countFailStore{Store: db, fails: fails}
	book := &playbook.Playbook{Name: "cordon-reboot", Target: "node", Steps: []playbook.Step{
		{Name: "cordon", Action: "platform.cordon"},
		{Name: "reboot", Action: "agent.reboot", Approval: "required"},
	}}
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{"cordon-reboot": book}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	gate := safety.NewGate(limits)
	c := New(st, st, engine, gate, nil, nil, nil, &recordingNotifier{}, log)
	return c, st, gate
}

// heldIncident stores an incident that holds its remediation slot, as the
// previous leader wrote it.
func heldIncident(t *testing.T, st *countFailStore, id, node string, state types.IncidentState, stepIndex int, book string) *types.Incident {
	t.Helper()
	now := time.Now()
	inc := &types.Incident{
		ID: id, Target: types.Target{Node: node}, Class: types.ClassFellOffBus,
		State: state, Playbook: book, StepIndex: stepIndex,
		OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
		RemediationSlotHeld: true,
	}
	if err := st.CreateIncident(context.Background(), inc); err != nil {
		t.Fatal(err)
	}
	return inc
}

func wantUncountedDenial(t *testing.T, err error, what string) {
	t.Helper()
	if kind, ok := safety.DenialKindOf(err); !ok || kind != safety.DenialConcurrency ||
		!strings.Contains(err.Error(), "not counted yet") {
		t.Fatalf("%s = %v, want the uncounted concurrency denial", what, err)
	}
}

// A new leader that cannot read the remediations in progress admits none
// until it has counted them: the counts it would check are known to be
// short. Incidents that hold a slot keep stepping, except a reboot-class step,
// whose cap is just as unknown. The count is retried on each pass and, once
// it succeeds, the caps count the held incidents. The hold is logged once.
func TestUncountedGateAdmitsNoNewRemediationUntilCounted(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
	c, st, gate := gateCountFixture(t, 2, safety.Limits{MaxConcurrentRemediations: 1, MaxConcurrentReboots: 1}, log)
	ctx := context.Background()
	heldIncident(t, st, "inc-a", "node-a", types.StateEvaluating, 0, "cordon-reboot")
	nodeA, nodeB := types.Target{Node: "node-a"}, types.Target{Node: "node-b"}

	c.countGate(ctx) // leadership acquisition
	for pass := 0; pass < 2; pass++ {
		if !gate.Uncounted() {
			t.Fatalf("pass %d: the gate must stay uncounted while the store cannot be read", pass)
		}
		wantUncountedDenial(t, gate.Allow(nodeB, types.ActionType("platform.cordon")), "a new remediation")
		if err := gate.AllowHeld(nodeA, types.ActionType("platform.cordon")); err != nil {
			t.Fatalf("pass %d: a held incident's cordon must still run: %v", pass, err)
		}
		wantUncountedDenial(t, gate.AllowHeld(nodeA, types.ActionReboot), "a held incident's reboot")
		c.recountGate(ctx)
	}
	if gate.Uncounted() {
		t.Fatal("the gate must be counted once the store reads again")
	}
	if err := gate.Allow(nodeB, types.ActionType("platform.cordon")); err == nil {
		t.Fatal("after the count, node-a's held slot must fill the remediation cap of 1")
	}
	if err := gate.AllowHeld(nodeA, types.ActionReboot); err != nil {
		t.Fatalf("after the count, node-a's reboot must be admitted: %v", err)
	}
	c.recountGate(ctx) // counted: no second rebuild, no double count
	gate.StepDone(nodeA, types.ActionReboot, 0)
	gate.ReleaseRemediation(nodeA)
	if err := gate.Allow(nodeB, types.ActionType("platform.cordon")); err != nil {
		t.Fatalf("after node-a releases its slot, node-b must be admitted: %v", err)
	}

	out := logs.String()
	if n := strings.Count(out, "counting the remediations in progress failed"); n != 1 {
		t.Fatalf("the failed count must be logged once at info level and above, got %d:\n%s", n, out)
	}
	if n := strings.Count(out, "counted the remediations in progress"); n != 1 {
		t.Fatalf("the all-clear must be logged once, got %d:\n%s", n, out)
	}
}

// An incident that halts while the gate is uncounted releases a slot that was
// never seeded. A later count whose listing still shows it holding the slot
// must not seed it: nothing would ever release it, and the cap would shrink
// for good.
func TestACountDoesNotSeedAnIncidentThatHaltedWhileUncounted(t *testing.T) {
	c, st, gate := gateCountFixture(t, 1, safety.Limits{MaxConcurrentRemediations: 1, MaxConcurrentReboots: 1}, nil)
	ctx := context.Background()
	inc := heldIncident(t, st, "inc-a", "node-a", types.StateEvaluating, 0, "cordon-reboot")

	c.countGate(ctx)
	if !gate.Uncounted() {
		t.Fatal("the first count must fail")
	}
	// The incident halts right after the retry's listing read it.
	st.afterList = func() {
		if err := c.handOver(ctx, inc, "system", "recover", testOperatorHandover(inc.ID), false); err != nil {
			t.Fatal(err)
		}
	}
	c.recountGate(ctx)
	if gate.Uncounted() {
		t.Fatal("the retry must count the gate")
	}
	if err := gate.Allow(types.Target{Node: "node-b"}, types.ActionType("platform.cordon")); err != nil {
		t.Fatalf("the halted incident's slot must not be seeded: %v", err)
	}
}

// A step that runs when the count succeeds took its step slot when it
// started (a resumed step seeds it itself); the count must not seed it again.
func TestACountDoesNotSeedTheStepSlotOfARunningStep(t *testing.T) {
	c, st, gate := gateCountFixture(t, 1, safety.Limits{MaxConcurrentRemediations: 2, MaxConcurrentReboots: 1}, nil)
	ctx := context.Background()
	heldIncident(t, st, "inc-a", "node-a", types.StateExecuting, 1, "cordon-reboot")
	nodeA := types.Target{Node: "node-a"}

	c.countGate(ctx)
	// What resumeQueuedStep does for the queued reboot while uncounted.
	gate.OccupyStep(nodeA, types.ActionReboot)
	c.setInFlight("inc-a", true)
	c.recountGate(ctx)
	if gate.Uncounted() {
		t.Fatal("the retry must count the gate")
	}
	// The resumed step ends.
	gate.StepDone(nodeA, types.ActionReboot, 0)
	c.setInFlight("inc-a", false)
	if err := gate.Allow(types.Target{Node: "node-b"}, types.ActionReboot); err != nil {
		t.Fatalf("the reboot slot must be free once the running step ended: %v", err)
	}
}

// A recovered step whose action cannot be resolved (its playbook is gone, or
// no engine) counts against the reboot cap: an unknown step may be a reboot.
func TestARecoveredStepOfUnknownActionCountsAsAReboot(t *testing.T) {
	c, st, gate := gateCountFixture(t, 0, safety.Limits{MaxConcurrentRemediations: 2, MaxConcurrentReboots: 1}, nil)
	ctx := context.Background()
	heldIncident(t, st, "inc-a", "node-a", types.StateExecuting, 1, "no-such-playbook")

	if err := c.RebuildGateOccupancy(ctx); err != nil {
		t.Fatal(err)
	}
	nodeB := types.Target{Node: "node-b"}
	if kind, _ := safety.DenialKindOf(gate.Allow(nodeB, types.ActionReboot)); kind != safety.DenialConcurrency {
		t.Fatal("the recovered step of unknown action must fill the reboot cap of 1")
	}
	if err := gate.Allow(nodeB, types.ActionType("platform.cordon")); err != nil {
		t.Fatalf("a non-reboot step must still be admitted under the remediation cap of 2: %v", err)
	}
}
