// SPDX-License-Identifier: Apache-2.0

package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func eventForOutbox(id string) *types.AgentEvent {
	return &types.AgentEvent{
		EventID:   id,
		Node:      "node-a",
		GPUIndex:  2,
		GPUUUID:   "GPU-abc",
		XID:       79,
		Raw:       "NVRM: Xid (PCI:0000:01:00): 79",
		Timestamp: time.Now().UTC().Truncate(time.Nanosecond),
	}
}

// The outbox insert is made to fail with an SQLite trigger, so this test is
// SQLite-specific; the rest of the outbox tests run on both stores.
func TestArchiveAndEnqueueEventRollsBackWhenOutboxInsertFails(t *testing.T) {
	s := openLeaseTestStore(t)
	ctx := context.Background()
	if _, err := s.sqlDB.ExecContext(ctx, `
		CREATE TRIGGER reject_event_outbox
		BEFORE INSERT ON event_outbox
		BEGIN
			SELECT RAISE(ABORT, 'forced outbox failure');
		END`); err != nil {
		t.Fatal(err)
	}

	fresh, err := s.ArchiveAndEnqueueEvent(ctx, eventForOutbox("event-rollback"))
	if err == nil {
		t.Fatalf("ArchiveAndEnqueueEvent = %v, nil; want outbox failure", fresh)
	}
	var events, outbox int
	if err := s.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM events`).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if err := s.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM event_outbox`).Scan(&outbox); err != nil {
		t.Fatal(err)
	}
	if events != 0 || outbox != 0 {
		t.Fatalf("failed archive left events/outbox rows = %d/%d, want 0/0", events, outbox)
	}
}
