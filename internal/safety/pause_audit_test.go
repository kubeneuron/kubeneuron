// SPDX-License-Identifier: Apache-2.0

package safety

import (
	"context"
	"errors"
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// auditStateStore keeps the safety state and the pause audit together, as
// the SQL store does in one transaction.
type auditStateStore struct {
	memStateStore
	events []types.OperationalAuditEvent
	fail   error
}

func (s *auditStateStore) SaveSafetyStateWithAudit(ctx context.Context, kind string, payload []byte, event *types.OperationalAuditEvent) error {
	if s.fail != nil {
		return s.fail
	}
	s.events = append(s.events, *event)
	return s.SaveSafetyState(ctx, kind, payload)
}

func (s *auditStateStore) rows(t *testing.T, want ...string) {
	t.Helper()
	if len(s.events) != len(want)/3 {
		t.Fatalf("audit rows = %+v, want %v", s.events, want)
	}
	for i, e := range s.events {
		got := []string{e.Actor, e.Action, e.Params["reason"]}
		if e.Kind != types.ResourceAutomationPause || e.ResourceID != types.AutomationPauseResource || e.Time.IsZero() ||
			got[0] != want[3*i] || got[1] != want[3*i+1] || got[2] != want[3*i+2] {
			t.Fatalf("audit row %d = %+v, want %v", i, e, want[3*i:3*i+3])
		}
	}
}

func TestPauseChangesWriteOneAuditRowEach(t *testing.T) {
	ctx := context.Background()
	restore := func(t *testing.T, s *auditStateStore) *Gate {
		t.Helper()
		g := NewGate(Limits{MaxConcurrentRemediations: 10, MaxConcurrentReboots: 1})
		if err := g.RestoreAndPersist(ctx, s, nil); err != nil {
			t.Fatal(err)
		}
		return g
	}

	t.Run("pause and resume", func(t *testing.T) {
		s := &auditStateStore{}
		g := restore(t, s)
		if err := g.SetPausedBecause(ctx, true, "alice", "operator"); err != nil {
			t.Fatal(err)
		}
		if err := g.SetPausedBecause(ctx, false, "bob", "operator"); err != nil {
			t.Fatal(err)
		}
		s.rows(t, "alice", "pause", "operator", "bob", "resume", "operator")
		if _, ok := s.events[0].Params["operator_reason"]; ok {
			t.Fatalf("pause without an operator reason = %+v", s.events[0])
		}
	})

	t.Run("the operator's reason goes next to the source", func(t *testing.T) {
		s := &auditStateStore{}
		g := restore(t, s)
		if err := g.SetPausedWithNote(ctx, true, "alice", "operator", "rack 7 maintenance"); err != nil {
			t.Fatal(err)
		}
		if err := g.SetPausedWithNote(ctx, true, "bob", "operator", "again"); err != nil {
			t.Fatal(err)
		}
		s.rows(t, "alice", "pause", "operator")
		if got := s.events[0].Params["operator_reason"]; got != "rack 7 maintenance" {
			t.Fatalf("operator_reason = %q", got)
		}
	})

	// Product's choice for a second pause: it keeps the first, so the state
	// never names an actor the audit does not.
	t.Run("a second pause keeps the first and writes nothing", func(t *testing.T) {
		s := &auditStateStore{}
		g := restore(t, s)
		if err := g.SetPausedBecause(ctx, true, "alice", "operator"); err != nil {
			t.Fatal(err)
		}
		at := g.pauseChangedAt
		if err := g.SetPausedBecause(ctx, true, "bob", "operator"); err != nil {
			t.Fatal(err)
		}
		if err := g.SetPausedBecause(ctx, false, "carol", "operator"); err != nil {
			t.Fatal(err)
		}
		if err := g.SetPausedBecause(ctx, false, "dave", "operator"); err != nil {
			t.Fatal(err)
		}
		s.rows(t, "alice", "pause", "operator", "carol", "resume", "operator")
		if err := g.SetPausedBecause(ctx, true, "alice", "operator"); err != nil {
			t.Fatal(err)
		}
		if err := g.SetPausedBecause(ctx, true, "bob", "operator"); err != nil {
			t.Fatal(err)
		}
		if g = restore(t, s); g.pauseActor != "alice" || g.pauseChangedAt.Before(at) {
			t.Fatalf("restored actor=%q at=%s, want alice's pause", g.pauseActor, g.pauseChangedAt)
		}
	})

	// --start-paused on every start: only the start that pauses writes a row.
	t.Run("start-paused across restarts", func(t *testing.T) {
		s := &auditStateStore{}
		start := func() *Gate {
			g := restore(t, s)
			if err := g.SetPausedBecause(ctx, true, "startup", "start-paused"); err != nil {
				t.Fatal(err)
			}
			return g
		}
		start()
		g := start()
		s.rows(t, "startup", "pause", "start-paused")
		if err := g.SetPausedBecause(ctx, false, "alice", "operator"); err != nil {
			t.Fatal(err)
		}
		start()
		s.rows(t, "startup", "pause", "start-paused", "alice", "resume", "operator", "startup", "pause", "start-paused")
	})

	// The audit row of a resume names who resumed; the state keeps no actor
	// once nothing is paused, also after a controller's reason was added to
	// an operator's pause and after a restore.
	t.Run("a resume keeps its actor in the audit only", func(t *testing.T) {
		s := &auditStateStore{}
		g := restore(t, s)
		if err := g.SetPausedBecause(ctx, true, "alice", "operator"); err != nil {
			t.Fatal(err)
		}
		if err := g.PauseForOtherStore(ctx); err != nil {
			t.Fatal(err)
		}
		if actor, _ := restore(t, s).PauseChange(); actor != "alice" {
			t.Fatalf("restored pause actor = %q, want alice", actor)
		}
		if err := g.SetPausedBecause(ctx, false, "bob", "operator"); err != nil {
			t.Fatal(err)
		}
		s.rows(t, "alice", "pause", "operator", "controller", "pause", "store-other", "bob", "resume", "operator")
		if actor, at := g.PauseChange(); actor != "" || at.IsZero() {
			t.Fatalf("change = %q at %s, want no actor and the time", actor, at)
		}
		if actor, at := restore(t, s).PauseChange(); actor != "" || at.IsZero() {
			t.Fatalf("restored change = %q at %s, want no actor and the time", actor, at)
		}
	})

	t.Run("an older store is the controller's pause", func(t *testing.T) {
		s := &auditStateStore{}
		g := restore(t, s)
		if err := g.PauseForOlderStore(ctx); err != nil {
			t.Fatal(err)
		}
		if err := g.PauseForOlderStore(ctx); err != nil {
			t.Fatal(err)
		}
		s.rows(t, "controller", "pause", "store-older")
	})

	// The reason is added to an operator's pause; the state keeps the
	// operator, whose own row is already there.
	t.Run("an older store under an operator's pause", func(t *testing.T) {
		s := &auditStateStore{}
		g := restore(t, s)
		if err := g.SetPausedBecause(ctx, true, "alice", "operator"); err != nil {
			t.Fatal(err)
		}
		if err := g.PauseForOlderStore(ctx); err != nil {
			t.Fatal(err)
		}
		s.rows(t, "alice", "pause", "operator", "controller", "pause", "store-older")
		if g = restore(t, s); g.pauseActor != "alice" || !g.PausedForOlderStore() {
			t.Fatalf("actor=%q older=%v", g.pauseActor, g.PausedForOlderStore())
		}
	})

	t.Run("another store is the controller's pause", func(t *testing.T) {
		s := &auditStateStore{}
		g := restore(t, s)
		if err := g.PauseForOtherStore(ctx); err != nil {
			t.Fatal(err)
		}
		if err := g.PauseForOtherStore(ctx); err != nil {
			t.Fatal(err)
		}
		if err := g.PauseForOlderStore(ctx); err != nil {
			t.Fatal(err)
		}
		s.rows(t, "controller", "pause", "store-other", "controller", "pause", "store-older")
	})

	t.Run("a failed write changes nothing", func(t *testing.T) {
		s := &auditStateStore{}
		g := restore(t, s)
		s.fail = errors.New("store down")
		if err := g.SetPausedBecause(ctx, true, "alice", "operator"); err == nil || g.Paused() {
			t.Fatalf("err=%v paused=%v", err, g.Paused())
		}
		s.fail = nil
		s.rows(t)
		if g = restore(t, s); g.Paused() {
			t.Fatal("a failed pause was persisted")
		}
	})

	t.Run("restore writes no row", func(t *testing.T) {
		s := &auditStateStore{}
		if err := restore(t, s).SetPausedBecause(ctx, true, "alice", "operator"); err != nil {
			t.Fatal(err)
		}
		restore(t, s)
		restore(t, s)
		s.rows(t, "alice", "pause", "operator")
	})
}
