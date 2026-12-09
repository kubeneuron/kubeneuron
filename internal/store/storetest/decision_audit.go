// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// DecisionAudit checks the writes that keep their audit entry in their own
// transaction: an approval round's decision and an impact preview record.
// Each is kept with its entry or not at all. open returns an empty store.
func DecisionAudit(t *testing.T, open func(t *testing.T) *sqlcore.Core) {
	ctx := context.Background()
	// missing is an incident no store has: an audit entry for it breaks the
	// audit table's reference to its incident, so its append fails.
	const missing = "inc-missing"
	parked := func(t *testing.T, c *sqlcore.Core) *types.Incident {
		t.Helper()
		now := time.Now()
		inc := &types.Incident{
			ID: fmt.Sprintf("inc-%d", now.UnixNano()), Target: types.Target{Node: "node-a", GPUUUID: "GPU-1"},
			Class: types.ClassECCDBE, State: types.StateAwaitingApproval, ApprovalEpoch: 1, SignalSeen: 1,
			OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
		}
		if err := c.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
		if err := c.RecordApproval(ctx, &types.Approval{IncidentID: inc.ID, StepName: "reboot", Decision: types.ApprovalRequested,
			Actor: "system", Channel: "system", At: now, ParkEpoch: 1}); err != nil {
			t.Fatal(err)
		}
		return inc
	}
	decision := func(inc *types.Incident, d types.ApprovalDecision, actor string) *types.Approval {
		return &types.Approval{IncidentID: inc.ID, StepName: "reboot", Decision: d, Actor: actor, Channel: "cli", At: time.Now(), ParkEpoch: 1}
	}
	entry := func(incidentID, action, actor string) *types.AuditEntry {
		return &types.AuditEntry{IncidentID: incidentID, Time: time.Now(), FromState: types.StateAwaitingApproval,
			ToState: types.StateAwaitingApproval, Actor: actor, Action: action, Result: "round 1"}
	}
	rows := func(t *testing.T, c *sqlcore.Core, inc *types.Incident, action string) []string {
		t.Helper()
		trail, err := c.AuditTrail(ctx, inc.ID)
		if err != nil {
			t.Fatal(err)
		}
		var actors []string
		for _, e := range trail {
			if e.Action == action {
				actors = append(actors, e.Actor)
			}
		}
		return actors
	}

	t.Run("a decision is recorded with its entry", func(t *testing.T) {
		c := open(t)
		inc := parked(t, c)
		if _, recorded, err := c.DecideApprovalRound(ctx, decision(inc, types.ApprovalApproved, "alice"), entry(inc.ID, "approval-approved", "alice")); err != nil || !recorded {
			t.Fatalf("recorded=%v err=%v", recorded, err)
		}
		if got := rows(t, c, inc, "approval-approved"); len(got) != 1 || got[0] != "alice" {
			t.Fatalf("approval rows = %v, want alice's", got)
		}
	})

	t.Run("a decision not recorded appends no entry", func(t *testing.T) {
		c := open(t)
		inc := parked(t, c)
		if _, _, err := c.DecideApprovalRound(ctx, decision(inc, types.ApprovalWithdrawn, "system"), entry(inc.ID, "approval-withdrawn", "system")); err != nil {
			t.Fatal(err)
		}
		first, recorded, err := c.DecideApprovalRound(ctx, decision(inc, types.ApprovalApproved, "alice"), entry(inc.ID, "approval-approved", "alice"))
		if err != nil || recorded || first.Decision != types.ApprovalWithdrawn {
			t.Fatalf("first=%+v recorded=%v err=%v, want the withdrawal", first, recorded, err)
		}
		if got := rows(t, c, inc, "approval-approved"); len(got) != 0 {
			t.Fatalf("the losing decision was audited: %v", got)
		}
		if got := rows(t, c, inc, "approval-withdrawn"); len(got) != 1 {
			t.Fatalf("withdrawal rows = %v, want one", got)
		}
	})

	t.Run("a failed entry leaves the round undecided", func(t *testing.T) {
		c := open(t)
		inc := parked(t, c)
		if _, recorded, err := c.DecideApprovalRound(ctx, decision(inc, types.ApprovalRejected, "alice"), entry(missing, "approval-rejected", "alice")); err == nil || recorded {
			t.Fatalf("recorded=%v err=%v, want the decision refused", recorded, err)
		}
		if d, err := c.FirstApprovalDecision(ctx, inc.ID, 1); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("round decided by %+v (err %v) without its entry", d, err)
		}
		// The round is still open: the decision made again is recorded.
		if _, recorded, err := c.DecideApprovalRound(ctx, decision(inc, types.ApprovalRejected, "alice"), entry(inc.ID, "approval-rejected", "alice")); err != nil || !recorded {
			t.Fatalf("again: recorded=%v err=%v", recorded, err)
		}
		if got := rows(t, c, inc, "approval-rejected"); len(got) != 1 {
			t.Fatalf("reject rows = %v, want one", got)
		}
	})

	t.Run("a round whose incident moved on takes no decision", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			state types.IncidentState
			epoch int
		}{
			{"resolved", types.StateResolved, 1},
			{"expired", types.StateExpired, 1},
			{"handed to a person", types.StateNeedsHuman, 1},
			{"asked again", types.StateAwaitingApproval, 2},
		} {
			t.Run(tc.name, func(t *testing.T) {
				c := open(t)
				inc := parked(t, c)
				moved, err := c.GetIncident(ctx, inc.ID)
				if err != nil {
					t.Fatal(err)
				}
				moved.State, moved.ApprovalEpoch, moved.StateChangedAt = tc.state, tc.epoch, time.Now()
				if err := c.UpdateIncident(ctx, moved); err != nil {
					t.Fatal(err)
				}
				first, recorded, err := c.DecideApprovalRound(ctx, decision(inc, types.ApprovalApproved, "alice"), entry(inc.ID, "approval-approved", "alice"))
				var ended store.RoundEnded
				if !errors.As(err, &ended) || !errors.Is(err, store.ErrConflict) || recorded || first != nil {
					t.Fatalf("first=%+v recorded=%v err=%v, want RoundEnded", first, recorded, err)
				}
				if ended.State != tc.state || ended.Epoch != tc.epoch {
					t.Fatalf("ended = %+v, want state %s at round %d", ended, tc.state, tc.epoch)
				}
				if d, err := c.FirstApprovalDecision(ctx, inc.ID, 1); !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("round 1 decided by %+v (err %v) after it ended", d, err)
				}
				if got := rows(t, c, inc, "approval-approved"); len(got) != 0 {
					t.Fatalf("the refused decision was audited: %v", got)
				}
			})
		}
	})

	t.Run("a decided round answers with its decision after it ended", func(t *testing.T) {
		c := open(t)
		inc := parked(t, c)
		if _, recorded, err := c.DecideApprovalRound(ctx, decision(inc, types.ApprovalRejected, "bob"), entry(inc.ID, "approval-rejected", "bob")); err != nil || !recorded {
			t.Fatalf("recorded=%v err=%v", recorded, err)
		}
		moved, err := c.GetIncident(ctx, inc.ID)
		if err != nil {
			t.Fatal(err)
		}
		moved.State, moved.StateChangedAt = types.StateResolved, time.Now()
		if err := c.UpdateIncident(ctx, moved); err != nil {
			t.Fatal(err)
		}
		first, recorded, err := c.DecideApprovalRound(ctx, decision(inc, types.ApprovalApproved, "alice"), entry(inc.ID, "approval-approved", "alice"))
		if err != nil || recorded || first.Actor != "bob" {
			t.Fatalf("first=%+v recorded=%v err=%v, want bob's reject", first, recorded, err)
		}
	})

	t.Run("an impact preview is stored with its entry", func(t *testing.T) {
		c := open(t)
		inc := parked(t, c)
		at := time.Now().UTC().Truncate(time.Millisecond)
		preview := func(digest string) *types.ImpactPreview {
			return &types.ImpactPreview{IncidentID: inc.ID, Epoch: 1, ComputedAt: at, Version: "v1", Digest: digest, Payload: []byte(`{}`)}
		}
		if err := c.PutImpactPreviewWithAudit(ctx, preview("sha256:a"), entry(inc.ID, "impact-computed", "system")); err != nil {
			t.Fatal(err)
		}
		// The same instant again: the store refuses the record, and its entry.
		if err := c.PutImpactPreviewWithAudit(ctx, preview("sha256:b"), entry(inc.ID, "impact-computed", "system")); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("err = %v, want ErrConflict", err)
		}
		at = at.Add(time.Second)
		if err := c.PutImpactPreviewWithAudit(ctx, preview("sha256:c"), entry(missing, "impact-computed", "system")); err == nil {
			t.Fatal("a preview was stored without its entry")
		}
		previews, err := c.ListImpactPreviews(ctx, inc.ID, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(previews) != 1 || previews[0].Digest != "sha256:a" {
			t.Fatalf("previews = %+v, want only the first", previews)
		}
		if got := rows(t, c, inc, "impact-computed"); len(got) != 1 {
			t.Fatalf("preview rows = %v, want one", got)
		}
	})
}
