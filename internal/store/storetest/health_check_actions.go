// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// HealthCheckActions checks the queue around a health check that has ended:
// the claim does not issue its action again, an action that is not a health
// check's is issued as before, and the cancellation that ends the row leaves
// an action under a live lease alone, also when a claim races it. open
// returns an empty store.
func HealthCheckActions(t *testing.T, open func(t *testing.T) *sqlcore.Core) {
	ctx := context.Background()

	t.Run("cancel only before the first lease", func(t *testing.T) {
		c := open(t)
		for _, state := range []string{"pending", "claimed", "done", "cancelled"} {
			enqueue(t, c, state, types.Action{ID: state, Type: types.ActionRunDiag})
			switch state {
			case "claimed", "done":
				a := claim(t, c, state)
				if state == "done" {
					if err := c.CompleteClaimedAction(ctx, state, a.LeaseToken, "", types.ActionResult{ActionID: state, OK: true}); err != nil {
						t.Fatal(err)
					}
				}
			case "cancelled":
				if _, err := c.CancelPendingAction(ctx, state); err != nil {
					t.Fatal(err)
				}
			}
			if cancelled, err := c.CancelUnissuedAction(ctx, state); err != nil || cancelled != (state == "pending") {
				t.Fatalf("%s: %v, %v", state, cancelled, err)
			}
		}
	})

	for _, ids := range []struct{ name, run, action string }{
		{"action ID is the run ID", "health-1", "health-1"},
		{"action ID of an earlier controller", "health-1", "healthcheck/health-1"},
	} {
		t.Run("an ended check's action is not issued again: "+ids.name, func(t *testing.T) {
			c := open(t)
			run := createRun(t, c, ids.run, "queued")
			enqueue(t, c, "node-a", types.Action{ID: ids.action, Type: types.ActionRunDiag, Timeout: time.Minute})
			first := claim(t, c, "node-a")
			if first.Action.ID != ids.action {
				t.Fatalf("first claim = %q, want %q", first.Action.ID, ids.action)
			}
			setRunState(t, c, run, "timed_out")
			expireLease(t, c, ids.action)
			enqueue(t, c, "node-a", types.Action{ID: "reset", IncidentID: "incident-a", Type: types.ActionGPUReset, Timeout: time.Minute})

			next := claim(t, c, "node-a")
			if next.Action.ID != "reset" {
				t.Fatalf("claim after the check ended = %q, want the node's next action", next.Action.ID)
			}
			if err := c.CompleteClaimedAction(ctx, next.Action.ID, next.LeaseToken, "", types.ActionResult{ActionID: next.Action.ID, OK: true}); err != nil {
				t.Fatalf("complete the next action: %v", err)
			}
			if got, err := c.ClaimNextAction(ctx, "node-a", "", time.Minute); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("claim with only the ended check's action left = %+v, %v; want ErrNotFound", got, err)
			}
			if left := action(t, c, ids.action); left.Attempts != 1 || left.Terminal() || left.LeaseExpiresAt.IsZero() {
				t.Fatalf("ended check's action = %+v, want it leased once and left as it was", left)
			}
		})
	}

	t.Run("a queued check's action is issued again after its lease expires", func(t *testing.T) {
		c := open(t)
		createRun(t, c, "health-1", "queued")
		enqueue(t, c, "node-a", types.Action{ID: "health-1", Type: types.ActionRunDiag, Timeout: time.Minute})
		claim(t, c, "node-a")
		expireLease(t, c, "health-1")
		if again := claim(t, c, "node-a"); again.Action.ID != "health-1" || again.Attempts != 2 {
			t.Fatalf("claim after the lease expired = %+v, want health-1 on its second attempt", again)
		}
	})

	t.Run("an action without a health-check run of its ID is issued as before", func(t *testing.T) {
		c := open(t)
		createRun(t, c, "health-1", "timed_out")
		// Another kind of resource under the action's ID, ended too.
		if err := c.CreateOperationalResource(ctx, &types.OperationalResource{
			Kind: types.ResourceRemediationSimulation, ID: "reset", State: "completed", Payload: json.RawMessage(`{}`),
		}); err != nil {
			t.Fatal(err)
		}
		for _, a := range []types.Action{
			{ID: "reset", IncidentID: "incident-a", Type: types.ActionGPUReset, Timeout: time.Minute},
			{ID: "healthcheck/none", Type: types.ActionRunDiag, Timeout: time.Minute},
		} {
			enqueue(t, c, "node-a", a)
			got := claim(t, c, "node-a")
			if got.Action.ID != a.ID {
				t.Fatalf("claim = %q, want %q", got.Action.ID, a.ID)
			}
			expireLease(t, c, a.ID)
			again := claim(t, c, "node-a")
			if again.Action.ID != a.ID || again.Attempts != 2 {
				t.Fatalf("claim after the lease expired = %+v, want %s on its second attempt", again, a.ID)
			}
			if err := c.CompleteClaimedAction(ctx, a.ID, again.LeaseToken, "", types.ActionResult{ActionID: a.ID, OK: true}); err != nil {
				t.Fatalf("complete %s: %v", a.ID, err)
			}
		}
	})

	t.Run("cancellation leaves an action under a live lease alone", func(t *testing.T) {
		c := open(t)
		enqueue(t, c, "node-a", types.Action{ID: "held", Type: types.ActionRunDiag, Timeout: time.Minute})
		held := claim(t, c, "node-a")
		if cancelled, err := c.CancelUnheldAction(ctx, "held"); err != nil || cancelled {
			t.Fatalf("cancel a held action = %v, %v; want false", cancelled, err)
		}
		if after := action(t, c, "held"); after.Terminal() || after.LeaseToken != held.LeaseToken ||
			!after.LeaseExpiresAt.Equal(held.LeaseExpiresAt) || after.Attempts != held.Attempts {
			t.Fatalf("held action after cancel = %+v, want it as claimed: %+v", after, held)
		}
		if err := c.CompleteClaimedAction(ctx, "held", held.LeaseToken, "", types.ActionResult{ActionID: "held", OK: true}); err != nil {
			t.Fatalf("its agent posts the result after the cancel: %v", err)
		}
		if cancelled, err := c.CancelUnheldAction(ctx, "held"); err != nil || cancelled || !action(t, c, "held").Done {
			t.Fatalf("cancel a done action = %v, %v; want false and the action still done", cancelled, err)
		}

		enqueue(t, c, "node-b", types.Action{ID: "pending", Type: types.ActionRunDiag, Timeout: time.Minute})
		if cancelled, err := c.CancelUnheldAction(ctx, "pending"); err != nil || !cancelled || !action(t, c, "pending").Cancelled {
			t.Fatalf("cancel a pending action = %v, %v; want it cancelled", cancelled, err)
		}
		if cancelled, err := c.CancelUnheldAction(ctx, "pending"); err != nil || cancelled {
			t.Fatalf("cancel it again = %v, %v; want false", cancelled, err)
		}

		enqueue(t, c, "node-c", types.Action{ID: "expired", Type: types.ActionRunDiag, Timeout: time.Minute})
		lost := claim(t, c, "node-c")
		expireLease(t, c, "expired")
		if cancelled, err := c.CancelUnheldAction(ctx, "expired"); err != nil || !cancelled || !action(t, c, "expired").Cancelled {
			t.Fatalf("cancel an action whose lease expired = %v, %v; want it cancelled", cancelled, err)
		}
		if err := c.CompleteClaimedAction(ctx, "expired", lost.LeaseToken, "", types.ActionResult{ActionID: "expired", OK: true}); !errors.Is(err, store.ErrLeaseLost) {
			t.Fatalf("result under the expired lease = %v, want ErrLeaseLost", err)
		}
		if _, err := c.ClaimNextAction(ctx, "node-c", "", time.Minute); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("claim of a cancelled action = %v, want ErrNotFound", err)
		}

		if cancelled, err := c.CancelUnheldAction(ctx, "unknown"); err != nil || cancelled {
			t.Fatalf("cancel an unknown action = %v, %v; want false", cancelled, err)
		}
		if _, err := c.CancelUnheldAction(ctx, ""); err == nil {
			t.Fatal("cancel without an action ID succeeded")
		}
	})

	t.Run("a claim and the cancellation of an expired lease do not both win", func(t *testing.T) {
		c := open(t)
		for round := 0; round < 20; round++ {
			id := fmt.Sprintf("race-%d", round)
			enqueue(t, c, "node-r", types.Action{ID: id, Type: types.ActionRunDiag, Timeout: time.Minute})
			claim(t, c, "node-r")
			expireLease(t, c, id)

			var wg sync.WaitGroup
			start := make(chan struct{})
			var claimed *types.QueuedAction
			var claimErr, cancelErr error
			var cancelled bool
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				claimed, claimErr = c.ClaimNextAction(ctx, "node-r", "", time.Minute)
			}()
			go func() {
				defer wg.Done()
				<-start
				cancelled, cancelErr = c.CancelUnheldAction(ctx, id)
			}()
			close(start)
			wg.Wait()
			if cancelErr != nil || (claimErr != nil && !errors.Is(claimErr, store.ErrNotFound)) {
				t.Fatalf("round %d: claim %v, cancel %v", round, claimErr, cancelErr)
			}
			won := claimErr == nil
			if won == cancelled {
				t.Fatalf("round %d: claim won %v and cancel won %v; want exactly one", round, won, cancelled)
			}
			final := action(t, c, id)
			if won && (claimed.Action.ID != id || final.Terminal() || final.LeaseToken != claimed.LeaseToken) {
				t.Fatalf("round %d: claim won, but the action is %+v", round, final)
			}
			if cancelled && !final.Cancelled {
				t.Fatalf("round %d: cancel won, but the action is %+v", round, final)
			}
			if won {
				if err := c.CompleteClaimedAction(ctx, id, claimed.LeaseToken, "", types.ActionResult{ActionID: id, OK: true}); err != nil {
					t.Fatalf("round %d: complete: %v", round, err)
				}
			}
		}
	})

	t.Run("the actions under a live lease are the ones that hold the node", func(t *testing.T) {
		c := open(t)
		params := map[string]string{"health_check_id": "health-1"}
		enqueue(t, c, "node-a", types.Action{ID: "held", Type: types.ActionRunDiag, Timeout: time.Minute, Params: params})
		before := time.Now()
		claim(t, c, "node-a")
		enqueue(t, c, "node-a", types.Action{ID: "waiting", Type: types.ActionRunDiag})
		enqueue(t, c, "node-b", types.Action{ID: "expired", Type: types.ActionRunDiag})
		claim(t, c, "node-b")
		expireLease(t, c, "expired")
		enqueue(t, c, "node-c", types.Action{ID: "done", Type: types.ActionRunDiag})
		done := claim(t, c, "node-c")
		if err := c.CompleteClaimedAction(ctx, "done", done.LeaseToken, "", types.ActionResult{ActionID: "done", OK: true}); err != nil {
			t.Fatal(err)
		}
		for node, want := range map[string]string{"node-a": "held", "node-b": "", "node-c": "", "node-d": ""} {
			leases, err := c.ActiveActionLeases(ctx, node)
			if err != nil {
				t.Fatalf("%s: %v", node, err)
			}
			active, err := c.HasActiveActionLease(ctx, node)
			if err != nil {
				t.Fatalf("%s: %v", node, err)
			}
			if active != (want != "") {
				t.Fatalf("%s: HasActiveActionLease = %v, leases %+v", node, active, leases)
			}
			if want == "" {
				if len(leases) != 0 {
					t.Fatalf("%s: leases %+v, want none", node, leases)
				}
				continue
			}
			if len(leases) != 1 || leases[0].Action.ID != want || leases[0].Action.Params["health_check_id"] != "health-1" ||
				!leases[0].LeaseExpiresAt.After(before) || leases[0].Node != node {
				t.Fatalf("%s: leases %+v, want only %s with its params and lease end", node, leases, want)
			}
		}
	})
}

func createRun(t *testing.T, c *sqlcore.Core, id, state string) *types.OperationalResource {
	t.Helper()
	run := &types.OperationalResource{Kind: types.ResourceHealthCheckRun, ID: id, State: state, Payload: json.RawMessage(`{}`)}
	if err := c.CreateOperationalResource(context.Background(), run); err != nil {
		t.Fatalf("create run %s: %v", id, err)
	}
	return run
}

func setRunState(t *testing.T, c *sqlcore.Core, run *types.OperationalResource, state string) {
	t.Helper()
	run.State = state
	if err := c.UpdateOperationalResource(context.Background(), run, run.Version); err != nil {
		t.Fatalf("run %s to %s: %v", run.ID, state, err)
	}
}

func enqueue(t *testing.T, c *sqlcore.Core, node string, a types.Action) {
	t.Helper()
	if err := c.EnqueueAction(context.Background(), node, a); err != nil {
		t.Fatalf("enqueue %s: %v", a.ID, err)
	}
}

func claim(t *testing.T, c *sqlcore.Core, node string) *types.QueuedAction {
	t.Helper()
	got, err := c.ClaimNextAction(context.Background(), node, "", time.Minute)
	if err != nil {
		t.Fatalf("claim on %s: %v", node, err)
	}
	return got
}

func action(t *testing.T, c *sqlcore.Core, id string) *types.QueuedAction {
	t.Helper()
	got, err := c.GetAction(context.Background(), id)
	if err != nil {
		t.Fatalf("get action %s: %v", id, err)
	}
	return got
}

// expireLease moves the action's lease into the past, as if its agent had
// gone quiet for longer than the lease.
func expireLease(t *testing.T, c *sqlcore.Core, id string) {
	t.Helper()
	query := fmt.Sprintf(`UPDATE actions SET lease_expires_at_ns=%d WHERE id=%s AND state='leased'`, time.Now().Add(-time.Second).UnixNano(), lit(id))
	res, err := c.SQL.ExecContext(context.Background(), query)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("%s: %d rows, want 1", query, n)
	}
}
