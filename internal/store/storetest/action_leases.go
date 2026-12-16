// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// ActionLeases checks action leases: one leased action per node, reclaiming an
// expired lease, the executor boot on claim and completion, and cancellation
// that spares leased work.
func ActionLeases(t *testing.T, open func(t *testing.T) *sqlcore.Core) {
	t.Run("ClaimNextActionLeasesOneActionPerNode", func(t *testing.T) {
		s := open(t)
		ctx := context.Background()
		enqueueLeaseTestAction(t, s, "action-1")
		enqueueLeaseTestAction(t, s, "action-2")

		before := time.Now()
		first, err := s.ClaimNextAction(ctx, "node-a", "", time.Minute)
		if err != nil {
			t.Fatalf("first ClaimNextAction: %v", err)
		}
		if first.Action.ID != "action-1" {
			t.Fatalf("first claim = %q, want oldest action-1", first.Action.ID)
		}
		if first.LeaseToken == "" {
			t.Fatal("claimed action has no lease token")
		}
		if !first.LeaseExpiresAt.After(before) {
			t.Fatalf("lease expiry = %v, want after claim", first.LeaseExpiresAt)
		}

		// A second poll cannot claim another disruptive action while the first
		// action is actively leased to this node.
		if _, err := s.ClaimNextAction(ctx, "node-a", "", time.Minute); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("second ClaimNextAction error = %v, want ErrNotFound", err)
		}
		if err := s.CompleteAction(ctx, first.Action.ID, types.ActionResult{ActionID: first.Action.ID, OK: true}); !errors.Is(err, store.ErrLeaseLost) {
			t.Fatalf("legacy completion of leased action = %v, want ErrLeaseLost", err)
		}

		if err := s.CompleteClaimedAction(ctx, first.Action.ID, first.LeaseToken, "", types.ActionResult{
			ActionID: first.Action.ID, OK: true, Output: "done",
		}); err != nil {
			t.Fatalf("CompleteClaimedAction: %v", err)
		}
		second, err := s.ClaimNextAction(ctx, "node-a", "", time.Minute)
		if err != nil {
			t.Fatalf("claim after completion: %v", err)
		}
		if second.Action.ID != "action-2" {
			t.Fatalf("claim after completion = %q, want action-2", second.Action.ID)
		}

		done, err := s.GetAction(ctx, first.Action.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !done.Done || done.Result == nil || done.Result.Output != "done" {
			t.Fatalf("completed action = %+v, want persisted result", done)
		}
		if done.LeaseToken != "" || !done.LeaseExpiresAt.IsZero() {
			t.Fatalf("completed action retained lease: token=%q expiry=%v", done.LeaseToken, done.LeaseExpiresAt)
		}
	})

	t.Run("ClaimNextActionReclaimsExpiredLeaseAndRejectsStaleResult", func(t *testing.T) {
		s := open(t)
		ctx := context.Background()
		enqueueLeaseTestAction(t, s, "action-1")

		first, err := s.ClaimNextAction(ctx, "node-a", "", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		// Avoid a sleep-based test: make the original lease unambiguously expired.
		expireLease(t, s, first.Action.ID)

		second, err := s.ClaimNextAction(ctx, "node-a", "", time.Minute)
		if err != nil {
			t.Fatalf("reclaim expired action: %v", err)
		}
		if second.Action.ID != first.Action.ID {
			t.Fatalf("reclaimed %q, want %q", second.Action.ID, first.Action.ID)
		}
		if second.LeaseToken == first.LeaseToken {
			t.Fatal("reclaimed action reused its old lease token")
		}

		if err := s.CompleteClaimedAction(ctx, first.Action.ID, first.LeaseToken, "", types.ActionResult{
			ActionID: first.Action.ID, OK: true,
		}); !errors.Is(err, store.ErrLeaseLost) {
			t.Fatalf("completion with stale token = %v, want ErrLeaseLost", err)
		}
		if err := s.CompleteClaimedAction(ctx, second.Action.ID, second.LeaseToken, "", types.ActionResult{
			ActionID: second.Action.ID, OK: true,
		}); err != nil {
			t.Fatalf("completion with current token: %v", err)
		}
	})

	t.Run("ClaimedActionRequiresCurrentUnexpiredLease", func(t *testing.T) {
		s := open(t)
		ctx := context.Background()
		enqueueLeaseTestAction(t, s, "action-1")

		if _, err := s.ClaimNextAction(ctx, "node-a", "", 0); err == nil {
			t.Fatal("zero lease duration was accepted")
		}
		claimed, err := s.ClaimNextAction(ctx, "node-a", "", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.CompleteClaimedAction(ctx, claimed.Action.ID, "wrong-token", "", types.ActionResult{}); !errors.Is(err, store.ErrLeaseLost) {
			t.Fatalf("completion with wrong token = %v, want ErrLeaseLost", err)
		}
		expireLease(t, s, claimed.Action.ID)
		if err := s.CompleteClaimedAction(ctx, claimed.Action.ID, claimed.LeaseToken, "", types.ActionResult{}); !errors.Is(err, store.ErrLeaseLost) {
			t.Fatalf("completion with expired lease = %v, want ErrLeaseLost", err)
		}
		if err := s.CompleteClaimedAction(ctx, "does-not-exist", "token", "", types.ActionResult{}); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("completion for unknown action = %v, want ErrNotFound", err)
		}
	})

	t.Run("ClaimLeaseCoversDeclaredActionTimeout", func(t *testing.T) {
		s := open(t)
		ctx := context.Background()
		if err := s.EnqueueAction(ctx, "node-a", types.Action{IncidentID: "incident-a",
			ID: "long-action", Type: types.ActionWaitIdle, Timeout: 12 * time.Hour,
		}); err != nil {
			t.Fatal(err)
		}
		before := time.Now().Add(12 * time.Hour)
		claimed, err := s.ClaimNextAction(ctx, "node-a", "", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if claimed.LeaseExpiresAt.Before(before) {
			t.Fatalf("lease expiry = %v, want at least declared action timeout after %v", claimed.LeaseExpiresAt, before)
		}
	})

	// A boot-bound action (claimed with a non-empty boot ID) must be completed
	// with a matching boot ID. An absent/empty completion boot ID used to bypass
	// the reboot guard entirely (compat fail-open); it must now fail closed.
	t.Run("CompleteClaimedActionRejectsEmptyExecutorBoot", func(t *testing.T) {
		s := open(t)
		ctx := context.Background()
		enqueueLeaseTestAction(t, s, "action-1")

		claimed, err := s.ClaimNextAction(ctx, "node-a", "boot-1", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		// Completing with no boot ID after a boot-bound claim: the agent may have
		// rebooted and lost its binding, so this is not evidence of completion.
		err = s.CompleteClaimedAction(ctx, claimed.Action.ID, claimed.LeaseToken, "", types.ActionResult{
			ActionID: claimed.Action.ID, OK: true,
		})
		if !errors.Is(err, store.ErrExecutorBootMismatch) {
			t.Fatalf("empty-boot completion of a boot-bound action = %v, want ErrExecutorBootMismatch", err)
		}
		// The matching boot ID still completes.
		if err := s.CompleteClaimedAction(ctx, claimed.Action.ID, claimed.LeaseToken, "boot-1", types.ActionResult{
			ActionID: claimed.Action.ID, OK: true,
		}); err != nil {
			t.Fatalf("same-boot completion after rejection: %v", err)
		}
	})

	t.Run("ClaimRecordsAttemptsAndExecutorBoot", func(t *testing.T) {
		s := open(t)
		ctx := context.Background()
		enqueueLeaseTestAction(t, s, "action-1")

		first, err := s.ClaimNextAction(ctx, "node-a", "boot-1", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if first.Attempts != 1 || first.ExecutorBootID != "boot-1" {
			t.Fatalf("first claim attempts=%d boot=%q, want 1/boot-1", first.Attempts, first.ExecutorBootID)
		}
		expireLease(t, s, first.Action.ID)
		second, err := s.ClaimNextAction(ctx, "node-a", "boot-2", time.Minute)
		if err != nil {
			t.Fatalf("reclaim after expiry: %v", err)
		}
		if second.Attempts != 2 || second.ExecutorBootID != "boot-2" {
			t.Fatalf("reclaim attempts=%d boot=%q, want 2/boot-2", second.Attempts, second.ExecutorBootID)
		}
	})

	t.Run("ClaimNextRestorativeActionSkipsOtherActionTypes", func(t *testing.T) {
		s := open(t)
		ctx := context.Background()
		if err := s.EnqueueAction(ctx, "node-a", types.Action{ID: "destructive-first", Type: types.ActionGPUReset}); err != nil {
			t.Fatal(err)
		}
		if err := s.EnqueueAction(ctx, "node-a", types.Action{ID: "restore-second", Type: types.ActionRestoreAcceleratorHost}); err != nil {
			t.Fatal(err)
		}

		// The safe claim must not lease the oldest action and inspect it after the
		// fact: that would hand an agent a GPU reset while an emergency stop is in
		// force. It selects the restore in one atomic statement instead.
		claimed, err := s.ClaimNextRestorativeAction(ctx, "node-a", "boot-1", time.Minute)
		if err != nil || claimed == nil || claimed.Action.ID != "restore-second" {
			t.Fatalf("restorative claim = %+v, %v; want restore-second", claimed, err)
		}
		unsafe, err := s.GetAction(ctx, "destructive-first")
		if err != nil || unsafe.LeaseToken != "" || unsafe.Cancelled || unsafe.Done {
			t.Fatalf("skipped action = %+v, %v; want pending and unleased", unsafe, err)
		}
		if err := s.CompleteClaimedAction(ctx, claimed.Action.ID, claimed.LeaseToken, "boot-1", types.ActionResult{
			ActionID: claimed.Action.ID, OK: true,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ClaimNextRestorativeAction(ctx, "node-a", "boot-1", time.Minute); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("second restorative claim = %v, want ErrNotFound", err)
		}
		ordinary, err := s.ClaimNextAction(ctx, "node-a", "boot-1", time.Minute)
		if err != nil || ordinary == nil || ordinary.Action.ID != "destructive-first" {
			t.Fatalf("ordinary claim after restore = %+v, %v; want destructive-first", ordinary, err)
		}
	})

	t.Run("ClaimOnAPausedNodeGivesOnlyRestore", func(t *testing.T) {
		s := open(t)
		ctx := context.Background()
		now := time.Now().UTC()
		if err := s.CreateIncident(ctx, &types.Incident{
			ID: "inc-paused", Target: types.Target{Node: "node-a"}, Class: types.ClassFellOffBus,
			State: types.StateExecuting, OpenedAt: now, StateChangedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		step := store.IncidentActionID("inc-paused", 0, 0)
		for _, a := range []struct {
			node   string
			action types.Action
		}{
			{"node-a", types.Action{ID: "diag-first", Type: types.ActionRunDiag}},
			{"node-a", types.Action{ID: step, IncidentID: "inc-paused", Type: types.ActionGPUReset}},
			{"node-a", types.Action{ID: "restore-third", Type: types.ActionRestoreAcceleratorHost}},
			{"node-b", types.Action{ID: "other-node", Type: types.ActionRunDiag}},
		} {
			if err := s.EnqueueAction(ctx, a.node, a.action); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.ApplyNodeConfigPauses(ctx, []string{"node-a"}); err != nil {
			t.Fatal(err)
		}

		// The ordinary claim on a paused node passes over the older actions,
		// with or without an incident, and gives the restore.
		claimed, err := s.ClaimNextAction(ctx, "node-a", "boot-1", time.Minute)
		if err != nil || claimed == nil || claimed.Action.ID != "restore-third" {
			t.Fatalf("claim on the paused node = %+v, %v; want restore-third", claimed, err)
		}
		if err := s.CompleteClaimedAction(ctx, claimed.Action.ID, claimed.LeaseToken, "boot-1", types.ActionResult{
			ActionID: claimed.Action.ID, OK: true,
		}); err != nil {
			t.Fatal(err)
		}
		if got, err := s.ClaimNextAction(ctx, "node-a", "boot-1", time.Minute); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("second claim on the paused node = %+v, %v; want ErrNotFound", got, err)
		}
		for _, id := range []string{"diag-first", step} {
			held, err := s.GetAction(ctx, id)
			if err != nil || held.Attempts != 0 || held.LeaseToken != "" || held.Cancelled || held.Done {
				t.Fatalf("%s on the paused node = %+v, %v; want pending and never given", id, held, err)
			}
		}
		other, err := s.ClaimNextAction(ctx, "node-b", "boot-2", time.Minute)
		if err != nil || other == nil || other.Action.ID != "other-node" {
			t.Fatalf("claim on a node that is not paused = %+v, %v; want other-node", other, err)
		}

		if err := s.ApplyNodeConfigPauses(ctx, nil); err != nil {
			t.Fatal(err)
		}
		resumed, err := s.ClaimNextAction(ctx, "node-a", "boot-1", time.Minute)
		if err != nil || resumed == nil || resumed.Action.ID != "diag-first" {
			t.Fatalf("claim after the pause ended = %+v, %v; want diag-first", resumed, err)
		}
	})

	t.Run("CompleteClaimedActionRejectsExecutorBootMismatch", func(t *testing.T) {
		s := open(t)
		ctx := context.Background()
		enqueueLeaseTestAction(t, s, "action-1")

		claimed, err := s.ClaimNextAction(ctx, "node-a", "boot-1", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		// A result posted from a different node boot with the same lease token is
		// not evidence the side effect completed on the boot that started it.
		err = s.CompleteClaimedAction(ctx, claimed.Action.ID, claimed.LeaseToken, "boot-2", types.ActionResult{
			ActionID: claimed.Action.ID, OK: true,
		})
		if !errors.Is(err, store.ErrExecutorBootMismatch) {
			t.Fatalf("cross-boot completion = %v, want ErrExecutorBootMismatch", err)
		}
		if err := s.CompleteClaimedAction(ctx, claimed.Action.ID, claimed.LeaseToken, "boot-1", types.ActionResult{
			ActionID: claimed.Action.ID, OK: true,
		}); err != nil {
			t.Fatalf("same-boot completion: %v", err)
		}
	})

	t.Run("CancelIncidentActionsSparesLeasedWork", func(t *testing.T) {
		s := open(t)
		ctx := context.Background()
		// action-1 gets leased below; action-2 stays pending on incident-a;
		// action-3 belongs to another incident and must be untouched.
		enqueueLeaseTestAction(t, s, "action-1")
		enqueueLeaseTestAction(t, s, "action-2")
		if err := s.EnqueueAction(ctx, "node-a", types.Action{IncidentID: "incident-b",
			ID: "action-3", Type: types.ActionRunDiag,
		}); err != nil {
			t.Fatal(err)
		}

		claimed, err := s.ClaimNextAction(ctx, "node-a", "boot-1", time.Minute)
		if err != nil || claimed.Action.ID != "action-1" {
			t.Fatalf("claim = %+v, %v", claimed, err)
		}

		if cancelled := CancelIncidentActions(t, s, "incident-a"); cancelled != 1 {
			t.Fatalf("cancelled = %d, want 1 (pending only, this incident only)", cancelled)
		}
		tombstoned, err := s.GetAction(ctx, "action-2")
		if err != nil || !tombstoned.Cancelled {
			t.Fatalf("cancelled action = %+v, %v (want Cancelled)", tombstoned, err)
		}

		// The in-flight lease still completes normally: the node may already be
		// executing, so cancellation must never pretend it was revoked.
		if err := s.CompleteClaimedAction(ctx, "action-1", claimed.LeaseToken, "boot-1", types.ActionResult{
			ActionID: "action-1", OK: true,
		}); err != nil {
			t.Fatal(err)
		}
		// The next claim skips the tombstone and serves the other incident.
		next, err := s.ClaimNextAction(ctx, "node-a", "boot-1", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if next.Action.ID != "action-3" {
			t.Fatalf("claim after cancel = %q, want action-3 (skipping cancelled action-2)", next.Action.ID)
		}
	})

	t.Run("EnqueueQueuesAgainAnActionWithdrawnBeforeAnyAgentTookIt", func(t *testing.T) {
		s := open(t)
		ctx := context.Background()
		// untaken is withdrawn while pending; taken after its lease ended;
		// done keeps its result.
		enqueueLeaseTestAction(t, s, "done")
		first, err := s.ClaimNextAction(ctx, "node-a", "boot-1", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.CompleteClaimedAction(ctx, first.Action.ID, first.LeaseToken, "boot-1", types.ActionResult{
			ActionID: first.Action.ID, OK: true, Output: "ran",
		}); err != nil {
			t.Fatal(err)
		}
		enqueueLeaseTestAction(t, s, "taken")
		if _, err := s.ClaimNextAction(ctx, "node-a", "boot-1", time.Minute); err != nil {
			t.Fatal(err)
		}
		expireLease(t, s, "taken")
		enqueueLeaseTestAction(t, s, "untaken")
		if cancelled := CancelIncidentActions(t, s, "incident-a"); cancelled != 2 {
			t.Fatalf("cancelled = %d, want 2", cancelled)
		}
		if err := s.EnqueueAction(ctx, "node-b", types.Action{IncidentID: "incident-b", ID: "pending", Type: types.ActionGPUReset}); err != nil {
			t.Fatal(err)
		}
		if err := s.EnqueueAction(ctx, "node-b", types.Action{IncidentID: "incident-b", ID: "pending", Type: types.ActionRunDiag}); err != nil {
			t.Fatal(err)
		}
		if a, err := s.GetAction(ctx, "pending"); err != nil || a.Action.Type != types.ActionGPUReset {
			t.Fatalf("queued action = %+v, %v; want the first enqueue kept", a, err)
		}

		for _, id := range []string{"done", "taken", "untaken"} {
			if err := s.EnqueueAction(ctx, "node-a", types.Action{IncidentID: "incident-a",
				ID: id, Type: types.ActionRunDiag, Params: map[string]string{"diag_level": "3"}, Timeout: time.Minute,
			}); err != nil {
				t.Fatalf("EnqueueAction(%q) again: %v", id, err)
			}
		}
		if a, err := s.GetAction(ctx, "done"); err != nil || !a.Done || a.Result == nil || a.Result.Output != "ran" || a.Action.Type != types.ActionGPUReset {
			t.Fatalf("done action = %+v, %v; want its result kept", a, err)
		}
		if a, err := s.GetAction(ctx, "taken"); err != nil || !a.Cancelled || a.Attempts != 1 {
			t.Fatalf("taken action = %+v, %v; want it left withdrawn", a, err)
		}
		again, err := s.ClaimNextAction(ctx, "node-a", "boot-1", time.Minute)
		if err != nil {
			t.Fatalf("claim after the second enqueue: %v", err)
		}
		if again.Action.ID != "untaken" || again.Action.Type != types.ActionRunDiag ||
			again.Action.Params["diag_level"] != "3" || again.Action.Timeout != time.Minute || again.Attempts != 1 {
			t.Fatalf("claimed %+v, want untaken queued again as enqueued", again)
		}
	})
}

func enqueueLeaseTestAction(t *testing.T, s *sqlcore.Core, id string) {
	t.Helper()
	if err := s.EnqueueAction(context.Background(), "node-a", types.Action{IncidentID: "incident-a",
		ID: id, Type: types.ActionGPUReset,
	}); err != nil {
		t.Fatalf("EnqueueAction(%q): %v", id, err)
	}
}
