// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/approval"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// refusingAuditStore is the fixture store whose decision's audit entry
// fails on demand, inside the decision's own transaction.
type refusingAuditStore struct {
	*sqlite.Store
	refuse bool
}

func (s *refusingAuditStore) DecideApprovalRound(ctx context.Context, a *types.Approval, audit *types.AuditEntry) (*types.Approval, bool, error) {
	if s.refuse && audit != nil {
		broken := *audit
		broken.IncidentID = "inc-missing" // the audit table refers to its incident
		audit = &broken
	}
	return s.Store.DecideApprovalRound(ctx, a, audit)
}

// An approve whose audit entry is not written is not recorded either: the
// person is told so, the round stays open, and the approve made again is
// recorded once, with its entry.
func TestApproveWithoutItsAuditEntryIsNotRecorded(t *testing.T) {
	c, st, id := approvalEpochFixture(t)
	ctx := context.Background()
	wrapped := &refusingAuditStore{Store: st, refuse: true}
	c.store = wrapped

	err := c.DecideApproval(ctx, id, "alice", "cli", types.ApprovalApproved, 1, "after the firmware check", "")
	var notRecorded approval.NotRecorded
	if !errors.As(err, &notRecorded) || notRecorded.Round != 1 {
		t.Fatalf("err = %v, want NotRecorded for round 1", err)
	}
	if d, err := st.FirstApprovalDecision(ctx, id, 1); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("round decided by %+v (err %v)", d, err)
	}
	if auditHas(trail(t, st, id), "approval-approved", "") {
		t.Fatal("an approve that was not recorded is in the audit")
	}

	wrapped.refuse = false
	if err := c.DecideApproval(ctx, id, "alice", "cli", types.ApprovalApproved, 1, "after the firmware check", ""); err != nil {
		t.Fatal(err)
	}
	var rows []*types.AuditEntry
	for _, e := range trail(t, st, id) {
		if e.Action == "approval-approved" {
			rows = append(rows, e)
		}
	}
	if len(rows) != 1 || rows[0].Actor != "alice" || rows[0].Result != "after the firmware check" {
		t.Fatalf("approve rows = %s", dump(rows))
	}
}

// A vote names its decision in its parameters and nothing of the person or the
// reason, so a vote of a person called system is not taken for the request. The
// row that hands the rejected step over stays apart from the vote.
func TestVoteNamesItsDecision(t *testing.T) {
	const reason = "step requires human approval, says Pat"
	for name, tc := range map[string]struct {
		platform platform.Platform
		decision types.ApprovalDecision
		params   int
	}{
		"approved":                       {nil, types.ApprovalApproved, 1},
		"rejected":                       {nil, types.ApprovalRejected, 1},
		"rejected, the node can be read": {diskPressureNode{}, types.ApprovalRejected, 2},
	} {
		t.Run(name, func(t *testing.T) {
			c, st, id := approvalEpochFixture(t)
			ctx := context.Background()
			before := c.platform
			if tc.platform != nil {
				c.platform = tc.platform
			}
			if err := c.DecideApproval(ctx, id, "system", "cli", tc.decision, 1, reason, ""); err != nil {
				t.Fatal(err)
			}
			c.platform = before
			rows := trail(t, st, id)
			vote := rows[len(rows)-1]
			if !auditRow(vote).ApprovalVote(string(tc.decision)) || auditRow(vote).StepNamed() || vote.Result != reason {
				t.Errorf("the vote is not read as one: %s", dump(rows))
			}
			if vote.Params["approval_decision"] != string(tc.decision) || len(vote.Params) != tc.params {
				t.Errorf("vote parameters = %v", vote.Params)
			}
			if tc.decision != types.ApprovalRejected {
				return
			}
			c.reconcile(ctx)
			handed := 0
			for _, e := range trail(t, st, id)[len(rows):] {
				if e.ToState != types.StateNeedsHuman {
					continue
				}
				handed++
				if e.Params["approval_decision"] != "rejected" || !auditRow(e).StepNamed() || auditRow(e).ApprovalVote("rejected") {
					t.Errorf("the hand-over is not read as the step's row: %+v", e)
				}
			}
			if handed != 1 {
				t.Errorf("%d hand-overs of the rejected step", handed)
			}
		})
	}
}
