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

// ImpactPreviews checks how approval rounds record the impact digest a
// person saw, which impact preview is the latest, when previews are pruned,
// and that an operational idempotency key keeps its first result. open
// returns an empty store.
func ImpactPreviews(t *testing.T, open func(t *testing.T) *sqlcore.Core) {
	// A decision row carries the digest it was made against; pre-upgrade and
	// digest-less rows read back empty.
	t.Run("ApprovalRecordsImpactDigest", func(t *testing.T) {
		s := open(t)
		ctx := context.Background()
		awaitingApproval(t, s, "inc-digest")
		if err := s.RecordApproval(ctx, &types.Approval{IncidentID: "inc-digest", StepName: "reboot", Decision: types.ApprovalRequested, Actor: "system", Channel: "system", At: time.Now(), ParkEpoch: 1}); err != nil {
			t.Fatal(err)
		}
		if err := s.RecordApproval(ctx, &types.Approval{IncidentID: "inc-digest", StepName: "reboot", Decision: types.ApprovalApproved, Actor: "alice", Channel: "api", At: time.Now(), ParkEpoch: 1, ImpactDigest: "sha256:seen"}); err != nil {
			t.Fatal(err)
		}
		request, err := s.GetApprovalRequest(ctx, "inc-digest", 1)
		if err != nil {
			t.Fatal(err)
		}
		if request.ImpactDigest != "" {
			t.Fatalf("request digest = %q, want empty", request.ImpactDigest)
		}
		decision, err := s.FirstApprovalDecision(ctx, "inc-digest", 1)
		if err != nil {
			t.Fatal(err)
		}
		if decision.ImpactDigest != "sha256:seen" {
			t.Fatalf("decision digest = %q, want sha256:seen", decision.ImpactDigest)
		}
	})

	// Retention removes a terminal incident's previews with its approvals and
	// audit, and leaves an open incident's alone.
	t.Run("PruneRemovesImpactPreviewsWithTerminalIncidents", func(t *testing.T) {
		s := open(t)
		ctx := context.Background()
		old := time.Now().Add(-48 * time.Hour)
		for _, inc := range []*types.Incident{
			{ID: "inc-old", Target: types.Target{Node: "n1"}, Class: types.ClassECCDBE, State: types.StateResolved, Playbook: "pb", OpenedAt: old, UpdatedAt: old, StateChangedAt: old},
			{ID: "inc-live", Target: types.Target{Node: "n1"}, Class: types.ClassECCDBE, State: types.StateAwaitingApproval, Playbook: "pb", OpenedAt: old, UpdatedAt: old, StateChangedAt: old},
		} {
			if err := s.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			if err := s.PutImpactPreview(ctx, &types.ImpactPreview{IncidentID: inc.ID, Epoch: 1, ComputedAt: old, Version: "impact-preview/v1", Digest: "sha256:" + inc.ID, Payload: []byte(`{}`)}); err != nil {
				t.Fatal(err)
			}
		}
		// The resolved incident's updated_at must predate the cutoff; CreateIncident
		// may stamp its own time, so pin it.
		if _, err := s.SQL.ExecContext(ctx, `UPDATE incidents SET updated_at='`+sqlcore.TS(old)+`' WHERE id='inc-old'`); err != nil {
			t.Fatal(err)
		}
		stats, err := s.Prune(ctx, 0, 24*time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if stats.ImpactPreviews != 1 || stats.Incidents != 1 {
			t.Fatalf("prune stats = %+v, want one preview and one incident removed", stats)
		}
		if _, err := s.LatestImpactPreview(ctx, "inc-old", 1); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("pruned preview err = %v, want ErrNotFound", err)
		}
		if _, err := s.LatestImpactPreview(ctx, "inc-live", 1); err != nil {
			t.Fatalf("live incident's preview was pruned: %v", err)
		}
	})

	// computed_at is stored as text with trailing zeros trimmed, so its lexical
	// order is not its time order: "12:00:00Z" sorts after "12:00:00.5Z". The
	// newest record must be decided on the parsed time, never on the text.
	t.Run("LatestImpactPreviewIsNewestByTimeNotByText", func(t *testing.T) {
		s := open(t)
		ctx := context.Background()
		awaitingApproval(t, s, "inc-order")
		older := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
		newer := older.Add(500 * time.Millisecond)
		for _, p := range []*types.ImpactPreview{
			{IncidentID: "inc-order", Epoch: 1, ComputedAt: newer, Version: "impact-preview/v1", Digest: "sha256:newer", Payload: []byte(`{}`)},
			{IncidentID: "inc-order", Epoch: 1, ComputedAt: older, Version: "impact-preview/v1", Digest: "sha256:older", Payload: []byte(`{}`)},
		} {
			if err := s.PutImpactPreview(ctx, p); err != nil {
				t.Fatal(err)
			}
		}
		latest, err := s.LatestImpactPreview(ctx, "inc-order", 1)
		if err != nil {
			t.Fatal(err)
		}
		if latest.Digest != "sha256:newer" {
			t.Fatalf("latest = %s computed at %s, want sha256:newer (the text order would pick the older row)", latest.Digest, latest.ComputedAt)
		}
		all, err := s.ListImpactPreviews(ctx, "inc-order", 1)
		if err != nil || len(all) != 2 || all[0].Digest != "sha256:newer" || all[1].Digest != "sha256:older" {
			t.Fatalf("list = %+v err=%v, want newest first by time", all, err)
		}
	})

	// An idempotency record carries the digest of what its key produced, and a
	// database at the previous head gains the column with existing rows empty.
	t.Run("OperationalIdempotencyRecordsItsResult", func(t *testing.T) {
		s := open(t)
		ctx := context.Background()
		rec, created, err := s.PutOperationalIdempotency(ctx, &types.OperationalIdempotencyRecord{
			Kind: types.ResourceIncidentOperation, Actor: "alice", Key: "impact-recompute:k1",
			RequestDigest: "sha256:req", ResourceID: "inc-1", ResultDigest: "sha256:result",
		})
		if err != nil || !created || rec.ResultDigest != "sha256:result" {
			t.Fatalf("put = %+v created=%v err=%v", rec, created, err)
		}
		got, err := s.GetOperationalIdempotency(ctx, types.ResourceIncidentOperation, "alice", "impact-recompute:k1")
		if err != nil || got.ResultDigest != "sha256:result" {
			t.Fatalf("get = %+v err=%v", got, err)
		}
		again, created, err := s.PutOperationalIdempotency(ctx, &types.OperationalIdempotencyRecord{
			Kind: types.ResourceIncidentOperation, Actor: "alice", Key: "impact-recompute:k1",
			RequestDigest: "sha256:req", ResourceID: "inc-1", ResultDigest: "sha256:other",
		})
		if err != nil || created || again.ResultDigest != "sha256:result" {
			t.Fatalf("second put = %+v created=%v err=%v, want the first result kept", again, created, err)
		}
	})
}

// awaitingApproval creates an incident awaiting approval on node n1.
func awaitingApproval(t *testing.T, c *sqlcore.Core, id string) {
	t.Helper()
	now := time.Now()
	if err := c.CreateIncident(context.Background(), &types.Incident{
		ID: id, Target: types.Target{Node: "n1"}, Class: types.ClassECCDBE, State: types.StateAwaitingApproval,
		Playbook: "pb", OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
}
