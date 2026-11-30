// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/approval"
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
