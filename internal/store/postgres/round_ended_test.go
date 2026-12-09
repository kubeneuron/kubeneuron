// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A decision that reads its incident while a state change is uncommitted
// waits for that change and is refused by it: it does not read the state
// from before the change and record the decision under it.
func TestDecisionWaitsForAStateChangeInFlight(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	inc := testIncident("inc-ending")
	inc.State = types.StateAwaitingApproval
	inc.ApprovalEpoch = 1
	if err := s.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	tx, err := s.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, "UPDATE incidents SET state=$1 WHERE id=$2", string(types.StateResolved), inc.ID); err != nil {
		t.Fatal(err)
	}
	type result struct {
		recorded bool
		err      error
	}
	done := make(chan result, 1)
	go func() {
		_, recorded, err := s.DecideApprovalRound(ctx, &types.Approval{IncidentID: inc.ID, StepName: "drain", Decision: types.ApprovalApproved,
			Actor: "alice", Channel: "cli", At: time.Now(), ParkEpoch: 1}, nil)
		done <- result{recorded, err}
	}()
	// The decision is waiting on the incident's row before the change commits.
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int
		if err := s.SQL.QueryRowContext(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE wait_event_type='Lock' AND query LIKE 'SELECT state, approval_epoch FROM incidents%FOR UPDATE'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		select {
		case r := <-done:
			t.Fatalf("the decision did not wait for the state change: recorded=%v err=%v", r.recorded, r.err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the decision never waited on the incident's row")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	r := <-done
	var ended store.RoundEnded
	if !errors.As(r.err, &ended) || r.recorded || ended.State != types.StateResolved {
		t.Fatalf("recorded=%v err=%v, want RoundEnded in state RESOLVED", r.recorded, r.err)
	}
	if d, err := s.FirstApprovalDecision(ctx, inc.ID, 1); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("round decided by %+v (err %v) after it ended", d, err)
	}
}
