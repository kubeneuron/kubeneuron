// SPDX-License-Identifier: Apache-2.0

package sqlite

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// Concurrent decisions of one round, people's approves and rejects and the
// controller's withdrawal: exactly one is recorded, and every writer is
// answered with it.
func TestConcurrentDecisionsOfOneRoundRecordOne(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	inc := testIncident("inc-race", time.Now())
	inc.State = types.StateAwaitingApproval
	inc.ApprovalEpoch = 1
	if err := s.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordApproval(ctx, &types.Approval{IncidentID: inc.ID, StepName: "drain", Decision: types.ApprovalRequested,
		Actor: "system", Channel: "system", At: time.Now(), ParkEpoch: 1}); err != nil {
		t.Fatal(err)
	}
	decisions := []types.ApprovalDecision{types.ApprovalApproved, types.ApprovalRejected, types.ApprovalWithdrawn}
	const writers = 12
	mine := make([]*types.Approval, writers)
	got := make([]*types.Approval, writers)
	won := make([]bool, writers)
	errs := make([]error, writers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range writers {
		mine[i] = &types.Approval{IncidentID: inc.ID, StepName: "drain", Decision: decisions[i%len(decisions)],
			Actor: fmt.Sprintf("writer-%d", i), Channel: "cli", At: time.Now(), ParkEpoch: 1}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			got[i], won[i], errs[i] = s.DecideApprovalRound(ctx, mine[i], nil)
		}()
	}
	close(start)
	wg.Wait()
	var winner *types.Approval
	for i := range writers {
		if errs[i] != nil {
			t.Fatalf("writer %d: %v", i, errs[i])
		}
		if won[i] {
			if winner != nil {
				t.Fatalf("two winners: %s and %s", winner.Actor, mine[i].Actor)
			}
			winner = mine[i]
		}
	}
	if winner == nil {
		t.Fatal("no winner")
	}
	for i := range writers {
		if got[i].Actor != winner.Actor || got[i].Decision != winner.Decision {
			t.Fatalf("writer %d was answered %s by %s, the winner is %s by %s", i, got[i].Decision, got[i].Actor, winner.Decision, winner.Actor)
		}
	}
	if first, err := s.FirstApprovalDecision(ctx, inc.ID, 1); err != nil || first.Actor != winner.Actor {
		t.Fatalf("FirstApprovalDecision = %+v, %v; want %s", first, err, winner.Actor)
	}
	if _, _, err := s.DecideApprovalRound(ctx, &types.Approval{IncidentID: inc.ID, Decision: types.ApprovalRequested, ParkEpoch: 1}, nil); err == nil {
		t.Fatal("a request was accepted as a decision")
	}
}
