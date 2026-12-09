// SPDX-License-Identifier: Apache-2.0

package approval

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// endsRoundOnRead moves the incident on the first time the round's decision
// is read: an operator's resolve, the walk's expiry or a new round landing
// between the state check in Decide and its write.
type endsRoundOnRead struct {
	store.Store
	state types.IncidentState
	epoch int
	done  bool
}

func (s *endsRoundOnRead) FirstApprovalDecision(ctx context.Context, id string, epoch int) (*types.Approval, error) {
	if !s.done {
		s.done = true
		inc, err := s.GetIncident(ctx, id)
		if err != nil {
			return nil, err
		}
		inc.State, inc.ApprovalEpoch, inc.StateChangedAt = s.state, s.epoch, time.Now()
		if err := s.UpdateIncident(ctx, inc); err != nil {
			return nil, err
		}
	}
	return s.Store.FirstApprovalDecision(ctx, id, epoch)
}

// A decision whose round ends after Decide read the incident is refused with
// the answer a decision on an ended round gets, and is not recorded.
func TestDecisionAfterTheRoundEndedIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state types.IncidentState
		epoch int
		want  string
	}{
		{"resolved", types.StateResolved, 1, "incident inc-1 is in state RESOLVED, not awaiting approval"},
		{"expired", types.StateExpired, 1, "incident inc-1 is in state EXPIRED, not awaiting approval"},
		{"handed to a person", types.StateNeedsHuman, 1, "incident inc-1 is in state NEEDS_HUMAN, not awaiting approval"},
		{"asked again", types.StateAwaitingApproval, 2, "the approval request for inc-1 changed since it was displayed (you decided round 1; round 2 is current) — re-read the incident and decide again"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := decideTestStore(t)
			ctx := context.Background()
			now := time.Now()
			if err := base.CreateIncident(ctx, &types.Incident{
				ID: "inc-1", Target: types.Target{Node: "n1", GPUUUID: "GPU-1"},
				Class: types.ClassECCDBE, State: types.StateAwaitingApproval, ApprovalEpoch: 1,
				OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
			}); err != nil {
				t.Fatal(err)
			}
			st := &endsRoundOnRead{Store: base, state: tc.state, epoch: tc.epoch}
			audit := &types.AuditEntry{IncidentID: "inc-1", Time: now, FromState: types.StateAwaitingApproval,
				ToState: types.StateAwaitingApproval, Actor: "alice", Action: "approval-approved", Result: "round 1"}
			err := New(st, time.Hour).Decide(ctx, "inc-1", StepIdentity{StepName: "reboot", StepAction: "agent.reboot", PlaybookName: "pb", StepHash: "h", ParkEpoch: 1}, "alice", "api", types.ApprovalApproved, audit)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			var notRecorded NotRecorded
			if errors.As(err, &notRecorded) {
				t.Fatalf("err = %v, want a refusal, not a failed write", err)
			}
			var terminal *types.TerminalIncidentError
			if errors.As(err, &terminal) != tc.state.Terminal() {
				t.Fatalf("err = %v: terminal state carried = %v, want %v", err, !tc.state.Terminal(), tc.state.Terminal())
			}
			if d, err := base.FirstApprovalDecision(ctx, "inc-1", 1); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("round decided by %+v (err %v) after it ended", d, err)
			}
			trail, err := base.AuditTrail(ctx, "inc-1")
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range trail {
				if e.Action == "approval-approved" {
					t.Fatalf("the refused decision was audited: %+v", e)
				}
			}
		})
	}
}
