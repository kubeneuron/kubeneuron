// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
)

func TestPendingNoticesConformance(t *testing.T) {
	storetest.PendingNotices(t, func(t *testing.T) *sqlcore.Core { return openTestStore(t).Core })
}

// An explicit ID leaves the sequence behind. Its next value collides
// with the primary key, not the notice key.
func TestPendingNoticeIDClashFails(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	if _, err := s.SQL.ExecContext(ctx, `INSERT INTO pending_notices
		(id, kind, incident_id, dedup_key, message, created_at)
		VALUES (1, 'opened', 'inc-1', 'opening', 'opened', '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	n := &store.PendingNotice{Kind: "resolved", IncidentID: "inc-1", DedupKey: "resolution"}
	if added, err := s.AddPendingNotice(ctx, n); err == nil || added || n.ID != 0 {
		t.Fatalf("primary key clash: added=%v id=%d err=%v", added, n.ID, err)
	}
	if added, err := s.AddPendingNotice(ctx, n); err != nil || !added || n.ID != 2 {
		t.Fatalf("retry: added=%v id=%d err=%v", added, n.ID, err)
	}
}
