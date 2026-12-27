// SPDX-License-Identifier: Apache-2.0

package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// TestTerminalCoversEveryTerminalState is the guard against the defect class
// that recurred in eight consecutive review rounds: a terminal-state set
// spelled out inline at a new site instead of asked of one shared predicate.
//
// The queue terminalises three ways. The prune query knew three; the discard
// knew two until it was fixed; the janitor's re-dispatch probe, added after
// that, knew two DIFFERENT ones — so a dead-lettered restore read back as
// "still in flight" and the probe handed back its wedged ID forever, leaving a
// node's GPU monitoring off for the retention window while consuming the
// janitor's shared budget on every tick.
//
// Driven from the STATE STRINGS on purpose. A fourth terminal state added to
// the schema without teaching QueuedAction.Terminal() about it fails here,
// which is the only way this stops happening.
func TestTerminalCoversEveryTerminalState(t *testing.T) {
	for _, state := range []string{"done", "dead", "cancelled"} {
		t.Run(state, func(t *testing.T) {
			s := openLeaseTestStore(t)
			ctx := context.Background()
			const id = "act-terminal"
			if err := s.EnqueueAction(ctx, "node-t", types.Action{
				ID: id, Type: types.ActionRestoreAcceleratorHost, Timeout: time.Minute,
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.sqlDB.ExecContext(ctx,
				`UPDATE actions SET state=?, lease_token='', lease_expires_at_ns=0 WHERE id=?`,
				state, id); err != nil {
				t.Fatal(err)
			}
			got, err := s.GetAction(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if !got.Terminal() {
				t.Fatalf("an action in state %q reports Terminal()=false; every caller that asks "+
					"whether it can still make progress is told to keep waiting for something "+
					"that will never happen", state)
			}
		})
	}
}

// TestNonTerminalStatesAreNotTerminal: the predicate is only useful if it also
// says no. A pending or leased action belongs to an agent that may be running
// it right now.
func TestNonTerminalStatesAreNotTerminal(t *testing.T) {
	s := openLeaseTestStore(t)
	ctx := context.Background()
	const id = "act-live"
	if err := s.EnqueueAction(ctx, "node-l", types.Action{
		ID: id, Type: types.ActionRestoreAcceleratorHost, Timeout: time.Minute,
	}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetAction(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Terminal() {
		t.Fatal("a pending action reports Terminal()=true; the janitor would mint a second " +
			"restore beside the one an agent is about to claim")
	}
	if _, err := s.ClaimNextAction(ctx, "node-l", "boot-1", time.Minute); err != nil {
		t.Fatal(err)
	}
	if got, err = s.GetAction(ctx, id); err != nil {
		t.Fatal(err)
	}
	if got.Terminal() {
		t.Fatal("a LEASED action reports Terminal()=true; a second copy would be dispatched " +
			"beside the one the agent is executing")
	}
}

// TestPruneRemovesEveryTerminalOutboxState is the event-outbox half of the
// guard that round 21 built for the action queue — and it is here because the
// class recurred one queue over within a day.
//
// The outbox terminalises two ways: delivered, and dead-lettered after
// MaxEventAttempts. The prune knew one. Beyond accumulation, the events delete
// spares any row still referenced by the outbox, so a dead outbox row pins its
// raw kernel fault text past the configured retention permanently.
//
// Driven from the STATE STRINGS, like its sibling: a third terminal state added
// without teaching the prune fails here.
func TestPruneRemovesEveryTerminalOutboxState(t *testing.T) {
	for _, state := range []string{"done", "dead"} {
		t.Run(state, func(t *testing.T) {
			s := openLeaseTestStore(t)
			ctx := context.Background()
			old := time.Now().Add(-90 * 24 * time.Hour)

			stamp := old.UTC().Format(time.RFC3339Nano)
			if _, err := s.sqlDB.ExecContext(ctx,
				`INSERT INTO events (id, node, xid, raw, timestamp) VALUES (1, 'n1', 79, 'Xid 79', ?)`,
				stamp); err != nil {
				t.Fatal(err)
			}
			if _, err := s.sqlDB.ExecContext(ctx,
				`INSERT INTO event_outbox (event_row_id, state, attempts, created_at, updated_at)
				 VALUES (1, ?, 0, ?, ?)`, state, stamp, stamp); err != nil {
				t.Fatal(err)
			}

			if _, err := s.Prune(ctx, 24*time.Hour, 0); err != nil {
				t.Fatal(err)
			}

			var outbox, events int
			if err := s.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM event_outbox`).Scan(&outbox); err != nil {
				t.Fatal(err)
			}
			if err := s.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM events`).Scan(&events); err != nil {
				t.Fatal(err)
			}
			if outbox != 0 {
				t.Fatalf("a %q outbox row survived the prune", state)
			}
			if events != 0 {
				t.Fatalf("a %q outbox row pinned its raw event past retention; kernel fault text "+
					"that was promised to age out does not", state)
			}
		})
	}
}

// TestATimingOutActionCanStillReportWhyItTimedOut covers a result that was
// unreportable by construction.
//
// The lease used to end exactly at the action's own deadline. The executor
// cancels the work at T and POSTs the reason a moment later, and the
// completion predicate requires lease_expires_at_ns > now — so the ONE result
// worth having was the one guaranteed to be refused. The controller saw a bare
// timeout with no cause, and the row read as reclaimable, so the action could
// be handed out again.
//
// Driven with the shipped WaitIdle rung's 12h budget, because that is where it
// costs most: the reason is "GPU 0 still has 3 processes on it", the controller
// never hears it, and the redispatch is another twelve hours of a card held out
// of service.
func TestATimingOutActionCanStillReportWhyItTimedOut(t *testing.T) {
	s := openLeaseTestStore(t)
	ctx := context.Background()
	const id = "act-waitidle"
	const budget = 12 * time.Hour

	if err := s.EnqueueAction(ctx, "node-a", types.Action{
		ID: id, Type: types.ActionWaitIdle, Timeout: budget,
	}); err != nil {
		t.Fatal(err)
	}
	claimed, err := s.ClaimNextAction(ctx, "node-a", "boot-1", budget)
	if err != nil || claimed == nil {
		t.Fatalf("claiming: %v", err)
	}

	// The lease must survive the action's own deadline, or the agent has
	// nowhere to put the answer.
	var leaseNS int64
	if err := s.sqlDB.QueryRowContext(ctx,
		`SELECT lease_expires_at_ns FROM actions WHERE id=?`, id).Scan(&leaseNS); err != nil {
		t.Fatal(err)
	}
	remaining := time.Until(time.Unix(0, leaseNS))
	if remaining <= budget {
		t.Fatalf("the lease expires %s from now, at or before the action's own %s deadline; a "+
			"result POSTed the moment the work is cancelled is refused, so the controller "+
			"gets a timeout with no cause and the action can be dispatched again",
			remaining.Round(time.Second), budget)
	}

	// And the reason really is accepted at that boundary: wind the lease back
	// to exactly the deadline plus the grace, as it will be in production, and
	// complete.
	if _, err := s.sqlDB.ExecContext(ctx,
		`UPDATE actions SET lease_expires_at_ns=? WHERE id=?`,
		time.Now().Add(types.AgentResultGrace).UnixNano(), id); err != nil {
		t.Fatal(err)
	}
	if err := s.CompleteClaimedAction(ctx, id, claimed.LeaseToken, "boot-1",
		types.ActionResult{
			ActionID: id, OK: false,
			Output: "GPU-a still has 3 compute processes after 12h",
		}); err != nil {
		t.Fatalf("the agent could not report why the action timed out: %v", err)
	}

	got, err := s.GetAction(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Result == nil || got.Result.Output == "" {
		t.Fatal("the action completed with no reason recorded; the controller has a timeout and " +
			"nothing to tell an operator about it")
	}
}

// TestANodeScopedSignalDoesNotJoinADeviceIncident covers a seam between two
// changes: adding a bus address to the target, and the lookup that decides
// which incident a signal belongs to.
//
// The node-scoped branch constrained gpu_uuid alone — and every PCI-only
// incident has an empty gpu_uuid too. So a node-level alert or a manual trigger
// joined the oldest same-class DEVICE incident: the node's fault advanced a
// ladder aimed at one card, up to and including resetting it, while the
// node-scoped problem never opened an incident of its own.
func TestANodeScopedSignalDoesNotJoinADeviceIncident(t *testing.T) {
	s := openLeaseTestStore(t)
	ctx := context.Background()

	device := &types.Incident{
		ID: "inc-device", Class: types.ClassECCDBE, State: types.StateOpen,
		Target:   types.Target{Node: "n1", PCIAddr: "0000:3b:00"},
		OpenedAt: time.Now(), UpdatedAt: time.Now(), StateChangedAt: time.Now(),
	}
	if err := s.CreateIncident(ctx, device); err != nil {
		t.Fatal(err)
	}

	// A node-scoped signal: no UUID, no bus address.
	got, err := s.GetOpenIncident(ctx, types.Target{Node: "n1"}, types.ClassECCDBE)
	if err == nil && got != nil {
		t.Fatalf("a node-scoped signal joined %q, an incident about the card at %s; the node's "+
			"fault would drive that card's ladder and could reset it, and the node-scoped "+
			"problem would never open an incident of its own",
			got.ID, got.Target.PCIAddr)
	}

	// And a node-scoped incident is still found by a node-scoped signal.
	nodeWide := &types.Incident{
		ID: "inc-node", Class: types.ClassECCDBE, State: types.StateOpen,
		Target:   types.Target{Node: "n1"},
		OpenedAt: time.Now(), UpdatedAt: time.Now(), StateChangedAt: time.Now(),
	}
	if err := s.CreateIncident(ctx, nodeWide); err != nil {
		t.Fatal(err)
	}
	got, err = s.GetOpenIncident(ctx, types.Target{Node: "n1"}, types.ClassECCDBE)
	if err != nil || got == nil || got.ID != "inc-node" {
		t.Fatalf("a node-scoped signal did not find its own node-scoped incident: %v %v", got, err)
	}
}
