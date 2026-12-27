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

// PendingNotices checks the incident notices that wait for a notification
// channel: written with the change they report or not at all, kept once per
// dedup key, listed oldest first, and removed or rewritten one at a time.
func PendingNotices(t *testing.T, open func(t *testing.T) *sqlcore.Core) {
	notice := func(incident, kind, key string) *store.PendingNotice {
		return &store.PendingNotice{
			Kind: kind, IncidentID: incident, Node: "node-a", State: types.StateOpen,
			DedupKey: key, Message: "incident opened: xid_79 on node-a",
		}
	}
	opened := func(id string) *types.Incident {
		now := time.Now().UTC()
		return &types.Incident{
			ID: id, Target: types.Target{Node: "node-a"}, Class: "xid_79",
			State: types.StateOpen, OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
		}
	}

	t.Run("OldestNoticeBelongsToOneIncident", func(t *testing.T) {
		s, ctx := open(t), t.Context()
		for _, n := range []*store.PendingNotice{notice("other", "opened", "1"), notice("here", "opened", "2"), notice("other", "closed", "3"), notice("here", "closed", "4")} {
			if _, err := s.AddPendingNotice(ctx, n); err != nil {
				t.Fatal(err)
			}
		}
		for _, key := range []string{"2", "4"} {
			n, err := s.OldestPendingNotice(ctx, "here")
			if err != nil || n == nil || n.IncidentID != "here" || n.DedupKey != key || n.CreatedAt.IsZero() {
				t.Fatalf("oldest = %+v, %v, want key %s", n, err, key)
			}
			if err := s.DeletePendingNotice(ctx, n.ID); err != nil {
				t.Fatal(err)
			}
		}
		if n, err := s.OldestPendingNotice(ctx, "here"); n != nil || err != nil {
			t.Fatalf("exhausted: %+v, %v", n, err)
		}
	})

	t.Run("PendingNoticeCommitsWithTheIncidentWrite", func(t *testing.T) {
		s := open(t)
		ctx := context.Background()
		n := notice("inc-1", "opened", "inc-1/opened")
		if err := s.WithTx(ctx, func(tx store.Tx) error {
			if err := tx.CreateIncident(ctx, opened("inc-1")); err != nil {
				return err
			}
			_, err := tx.AddPendingNotice(ctx, n)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if n.ID == 0 {
			t.Fatal("a stored notice has no ID")
		}
		got, err := s.ListPendingNotices(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 {
			t.Fatalf("waiting notices = %d, want 1", len(got))
		}
		g := got[0]
		if g.ID != n.ID || g.Kind != "opened" || g.IncidentID != "inc-1" || g.Node != "node-a" ||
			g.State != types.StateOpen || g.DedupKey != "inc-1/opened" || g.Message != n.Message {
			t.Fatalf("stored notice = %+v, want %+v", g, n)
		}
		if d := g.CreatedAt.Sub(n.CreatedAt); d < -time.Microsecond || d > time.Microsecond {
			t.Fatalf("created_at = %v, want %v", g.CreatedAt, n.CreatedAt)
		}
	})

	t.Run("PendingNoticeRollsBackWithTheIncidentWrite", func(t *testing.T) {
		s := open(t)
		ctx := context.Background()
		refused := errors.New("refused after the notice")
		err := s.WithTx(ctx, func(tx store.Tx) error {
			if err := tx.CreateIncident(ctx, opened("inc-2")); err != nil {
				return err
			}
			if _, err := tx.AddPendingNotice(ctx, notice("inc-2", "opened", "inc-2/opened")); err != nil {
				return err
			}
			return refused
		})
		if !errors.Is(err, refused) {
			t.Fatalf("WithTx = %v, want the callback's error", err)
		}
		got, err := s.ListPendingNotices(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 0 {
			t.Fatalf("a rolled-back notice is waiting: %+v", got[0])
		}
	})

	t.Run("PendingNoticeKeptOncePerDedupKey", func(t *testing.T) {
		s := open(t)
		ctx := context.Background()
		first := notice("inc-3", "resolved", "inc-3/resolved/4")
		if added, err := s.AddPendingNotice(ctx, first); err != nil || !added {
			t.Fatalf("first add = %v, %v", added, err)
		}
		again := notice("inc-3", "resolved", "inc-3/resolved/4")
		added, err := s.AddPendingNotice(ctx, again)
		if err != nil || added || again.ID != first.ID || first.ID == 0 {
			t.Fatalf("repeated add = %v, %v, ID %d; want not added", added, err, again.ID)
		}
		// Once the first is sent, the key is free again.
		if err := s.DeletePendingNotice(ctx, first.ID); err != nil {
			t.Fatal(err)
		}
		if added, err := s.AddPendingNotice(ctx, again); err != nil || !added {
			t.Fatalf("add after delete = %v, %v", added, err)
		}
	})

	t.Run("PendingNoticesListOldestFirstAndKnowAnOlderOne", func(t *testing.T) {
		s := open(t)
		ctx := context.Background()
		a := notice("inc-4", "opened", "inc-4/opened")
		b := notice("inc-5", "opened", "inc-5/opened")
		c := notice("inc-4", "resolved", "inc-4/resolved/2")
		for _, n := range []*store.PendingNotice{a, b, c} {
			if _, err := s.AddPendingNotice(ctx, n); err != nil {
				t.Fatal(err)
			}
		}
		got, err := s.ListPendingNotices(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 3 || got[0].ID != a.ID || got[1].ID != b.ID || got[2].ID != c.ID {
			t.Fatalf("order = %+v", got)
		}
		for _, tc := range []struct {
			n    *store.PendingNotice
			want bool
		}{{a, false}, {b, false}, {c, true}} {
			older, err := s.OlderPendingNotice(ctx, tc.n.IncidentID, tc.n.ID)
			if err != nil || older != tc.want {
				t.Fatalf("older than %s = %v, %v; want %v", tc.n.DedupKey, older, err, tc.want)
			}
		}
		if waits, err := s.PendingNoticeWaits(ctx, a.ID); err != nil || !waits {
			t.Fatalf("the first waits = %v, %v", waits, err)
		}
		if err := s.DeletePendingNotice(ctx, a.ID); err != nil {
			t.Fatal(err)
		}
		if waits, err := s.PendingNoticeWaits(ctx, a.ID); err != nil || waits {
			t.Fatalf("the first waits after it is sent = %v, %v", waits, err)
		}
		if waits, err := s.PendingNoticeWaits(ctx, c.ID); err != nil || !waits {
			t.Fatalf("the last waits = %v, %v", waits, err)
		}
		if older, err := s.OlderPendingNotice(ctx, "inc-4", c.ID); err != nil || older {
			t.Fatalf("older after the first is sent = %v, %v", older, err)
		}
		if err := s.DeletePendingNotice(ctx, a.ID); err != nil {
			t.Fatalf("deleting a deleted notice: %v", err)
		}
	})

	t.Run("PendingNoticeMessageCanBeReplaced", func(t *testing.T) {
		s := open(t)
		ctx := context.Background()
		n := notice("inc-6", "opened", "inc-6/opened")
		if _, err := s.AddPendingNotice(ctx, n); err != nil {
			t.Fatal(err)
		}
		if err := s.SetPendingNoticeMessage(ctx, n.ID, "incident opened, with more"); err != nil {
			t.Fatal(err)
		}
		got, err := s.ListPendingNotices(ctx)
		if err != nil || len(got) != 1 || got[0].Message != "incident opened, with more" {
			t.Fatalf("after replace = %+v, %v", got, err)
		}
	})

	// A waiting notice is a second copy of what the incident's audit holds,
	// so it goes when retention deletes the incident, and not before.
	t.Run("PendingNoticesGoWithTheirPrunedIncident", func(t *testing.T) {
		s := open(t)
		ctx := context.Background()
		old := opened("inc-8")
		old.State = types.StateResolved
		old.UpdatedAt = time.Now().Add(-48 * time.Hour)
		if err := s.CreateIncident(ctx, old); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateIncident(ctx, opened("inc-9")); err != nil {
			t.Fatal(err)
		}
		gone := notice("inc-8", "resolved", "inc-8/resolved/2")
		kept := notice("inc-9", "opened", "inc-9/opened")
		for _, n := range []*store.PendingNotice{gone, kept} {
			if _, err := s.AddPendingNotice(ctx, n); err != nil {
				t.Fatal(err)
			}
		}
		stats, err := s.Prune(ctx, 0, 24*time.Hour)
		if err != nil || stats.Incidents != 1 || stats.PendingNotices != 1 {
			t.Fatalf("Prune = %+v, %v; want one incident and its notice", stats, err)
		}
		got, err := s.ListPendingNotices(ctx)
		if err != nil || len(got) != 1 || got[0].ID != kept.ID {
			t.Fatalf("waiting after prune = %+v, %v; want only %s", got, err, kept.DedupKey)
		}
	})

	t.Run("PendingNoticeRequiresIncidentKindAndKey", func(t *testing.T) {
		s := open(t)
		for _, n := range []*store.PendingNotice{
			notice("", "opened", "k"), notice("inc-7", "", "k"), notice("inc-7", "opened", ""),
		} {
			if _, err := s.AddPendingNotice(context.Background(), n); err == nil {
				t.Fatalf("%+v was stored", n)
			}
		}
	})
}
