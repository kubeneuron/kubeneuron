// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// PauseAudit checks the global pause's audit chain: each change of the pause
// writes its row in the transaction of its state, the rows form one intact
// hash chain, and retention keeps the chain. open returns an empty store;
// hash, when set, recomputes a row's hash.
func PauseAudit(t *testing.T, open func(t *testing.T) *sqlcore.Core, hash func(types.OperationalAuditEvent) string) {
	ctx := context.Background()
	gate := func(t *testing.T, c *sqlcore.Core) *safety.Gate {
		t.Helper()
		g := safety.NewGate(safety.Limits{MaxConcurrentRemediations: 10, MaxConcurrentReboots: 1})
		if err := g.RestoreAndPersist(ctx, c, nil); err != nil {
			t.Fatal(err)
		}
		return g
	}
	chain := func(t *testing.T, c *sqlcore.Core) []*types.OperationalAuditEvent {
		t.Helper()
		events, err := c.ListOperationalAudit(ctx, types.ResourceAutomationPause, types.AutomationPauseResource, 100)
		if err != nil {
			t.Fatal(err)
		}
		return events
	}

	t.Run("the store keeps the audit with the state", func(t *testing.T) {
		var _ safety.PauseAuditStore = open(t)
	})

	t.Run("each change is one row of an intact chain", func(t *testing.T) {
		c := open(t)
		g := gate(t, c)
		for _, step := range []struct {
			paused        bool
			actor, reason string
		}{
			{true, "alice", "operator"}, {true, "bob", "operator"}, {false, "carol", "operator"},
			{true, "startup", "start-paused"}, {false, "alice", "operator"},
		} {
			if err := g.SetPausedBecause(ctx, step.paused, step.actor, step.reason); err != nil {
				t.Fatal(err)
			}
		}
		g = gate(t, c)
		if err := g.PauseForOlderStore(ctx); err != nil {
			t.Fatal(err)
		}
		events := chain(t, c)
		want := []string{"alice pause operator", "carol resume operator", "startup pause start-paused",
			"alice resume operator", "controller pause store-older"}
		if len(events) != len(want) {
			t.Fatalf("got %d rows, want %v", len(events), want)
		}
		previous := ""
		for i, e := range events {
			if got := e.Actor + " " + e.Action + " " + e.Params["reason"]; got != want[i] {
				t.Errorf("row %d = %q, want %q", i, got, want[i])
			}
			if e.PrevHash != previous || e.Hash == "" {
				t.Errorf("row %d prev_hash=%q, want %q", i, e.PrevHash, previous)
			}
			if hash != nil && hash(*e) != e.Hash {
				t.Errorf("row %d: stored hash is not the hash of the row", i)
			}
			previous = e.Hash
		}
	})

	// Who resumed is in the audit only; who paused stays in the row while
	// the pause is in force.
	t.Run("a resume leaves no actor in the row", func(t *testing.T) {
		c := open(t)
		g := gate(t, c)
		row := func(t *testing.T) map[string]any {
			t.Helper()
			payload, err := c.LoadSafetyState(ctx, "pause")
			if err != nil || payload == nil {
				t.Fatalf("state = %s (err %v)", payload, err)
			}
			var state map[string]any
			if err := json.Unmarshal(payload, &state); err != nil {
				t.Fatal(err)
			}
			return state
		}
		if err := g.SetPausedBecause(ctx, true, "alice", "operator"); err != nil {
			t.Fatal(err)
		}
		if state := row(t); state["actor"] != "alice" {
			t.Fatalf("paused row = %v, want actor alice", state)
		}
		if err := g.SetPausedBecause(ctx, false, "bob", "operator"); err != nil {
			t.Fatal(err)
		}
		if state := row(t); state["paused"] != false || state["changed_at"] == nil {
			t.Fatalf("resumed row = %v", state)
		} else if _, ok := state["actor"]; ok {
			t.Fatalf("resumed row = %v, want no actor", state)
		}
		if actor, at := gate(t, c).PauseChange(); actor != "" || at.IsZero() {
			t.Fatalf("restored change = %q at %s, want no actor and the time", actor, at)
		}
		events := chain(t, c)
		if len(events) != 2 || events[1].Actor != "bob" || events[1].Action != "resume" {
			t.Fatalf("audit = %+v, want bob's resume last", events)
		}
	})

	// A row an earlier version wrote after a resume still names who resumed;
	// the first restore rewrites it without the name and audits nothing.
	t.Run("a restore drops the actor an earlier version kept after a resume", func(t *testing.T) {
		c := open(t)
		if err := c.SaveSafetyState(ctx, "pause", []byte(`{"paused":false,"actor":"bob","changed_at":"2026-01-02T03:04:05Z"}`)); err != nil {
			t.Fatal(err)
		}
		g := gate(t, c)
		if actor, at := g.PauseChange(); actor != "" || !at.Equal(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)) {
			t.Fatalf("restored change = %q at %s", actor, at)
		}
		payload, err := c.LoadSafetyState(ctx, "pause")
		if err != nil {
			t.Fatal(err)
		}
		if want := `{"paused":false,"changed_at":"2026-01-02T03:04:05Z"}`; string(payload) != want {
			t.Fatalf("row = %s, want %s", payload, want)
		}
		if events := chain(t, c); len(events) != 0 {
			t.Fatalf("audit = %+v, want none", events)
		}
	})

	t.Run("a failed audit keeps no state", func(t *testing.T) {
		c := open(t)
		err := c.SaveSafetyStateWithAudit(ctx, "pause", []byte(`{"paused":true,"actor":"alice"}`),
			&types.OperationalAuditEvent{Kind: types.ResourceAutomationPause, ResourceID: types.AutomationPauseResource, Action: "pause"})
		if err == nil {
			t.Fatal("an event without an actor was appended")
		}
		if payload, err := c.LoadSafetyState(ctx, "pause"); err != nil || payload != nil {
			t.Fatalf("state = %s (err %v), want none", payload, err)
		}
		if g := gate(t, c); g.Paused() {
			t.Fatal("the pause was kept without its row")
		}
	})

	t.Run("retention keeps the chain while paused", func(t *testing.T) {
		c := open(t)
		g := gate(t, c)
		prune := func() {
			t.Helper()
			time.Sleep(2 * time.Millisecond)
			if _, err := c.Prune(ctx, time.Millisecond, time.Millisecond); err != nil {
				t.Fatal(err)
			}
		}
		if err := g.SetPausedBecause(ctx, true, "alice", "operator"); err != nil {
			t.Fatal(err)
		}
		prune()
		if events := chain(t, c); len(events) != 1 || events[0].Actor != "alice" {
			t.Fatalf("paused, after prune: %+v", events)
		}
		if err := g.SetPausedBecause(ctx, false, "bob", "operator"); err != nil {
			t.Fatal(err)
		}
		prune()
		if events := chain(t, c); len(events) != 0 {
			t.Fatalf("resumed, after prune: %+v", events)
		}
		// A chain pruned away starts again from an empty head.
		if err := g.SetPausedBecause(ctx, true, "carol", "operator"); err != nil {
			t.Fatal(err)
		}
		if events := chain(t, c); len(events) != 1 || events[0].PrevHash != "" {
			t.Fatalf("after a new pause: %+v", events)
		}
	})
}
