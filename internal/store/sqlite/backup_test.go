// SPDX-License-Identifier: Apache-2.0

package sqlite

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	msqlite "modernc.org/sqlite"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// openedSnapshot opens a snapshot as the controller opens a restored one and
// checks that it is whole.
func openedSnapshot(t *testing.T, path string) *Store {
	t.Helper()
	snapshot, err := Open(path)
	if err != nil {
		t.Fatalf("Open(snapshot) = %v", err)
	}
	t.Cleanup(func() { _ = snapshot.Close() })
	var check string
	if err := snapshot.sqlDB.QueryRow(`PRAGMA integrity_check`).Scan(&check); err != nil || check != "ok" {
		t.Fatalf("snapshot integrity_check = %q, %v", check, err)
	}
	return snapshot
}

func incidentIDs(t *testing.T, s *Store) map[string]bool {
	t.Helper()
	incidents, err := s.ListIncidents(context.Background(), store.IncidentFilter{})
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, inc := range incidents {
		ids[inc.ID] = true
	}
	return ids
}

// The snapshot does not need the store's only connection: it is taken while
// a write transaction holds that connection, and it holds the database as
// it was when the snapshot began, without the write still in progress.
func TestBackupToDoesNotWaitForTheStoreConnection(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	now := time.Now()
	if err := s.CreateIncident(ctx, unattributedIncident("inc-before", "node-a", "0000:3b:00", types.ClassFellOffBus, now)); err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(t.TempDir(), "snapshot.db")
	err := s.WithTx(ctx, func(tx store.Tx) error {
		if err := tx.CreateIncident(ctx, unattributedIncident("inc-during", "node-a", "0000:86:00", types.ClassFellOffBus, now)); err != nil {
			return err
		}
		waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		return s.BackupTo(waitCtx, snapshot)
	})
	if err != nil {
		t.Fatalf("a backup during a write transaction: %v", err)
	}
	if got := incidentIDs(t, openedSnapshot(t, snapshot)); !got["inc-before"] || got["inc-during"] {
		t.Fatalf("snapshot incidents = %v, want inc-before only", got)
	}
	if got := incidentIDs(t, s); !got["inc-before"] || !got["inc-during"] {
		t.Fatalf("live incidents = %v, want both", got)
	}
}

// The read-only connection opens wherever the database is: on a store just
// opened, after a TRUNCATE checkpoint has emptied the WAL, and on a database
// whose last connection closed and removed its -wal and -shm files.
func TestBackupToWhateverTheWALState(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "store.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.BackupTo(ctx, filepath.Join(dir, "fresh.db")); err != nil {
		t.Fatalf("a backup of a store just opened: %v", err)
	}
	openedSnapshot(t, filepath.Join(dir, "fresh.db"))

	if err := s.CreateIncident(ctx, unattributedIncident("inc-1", "node-a", "0000:3b:00", types.ClassFellOffBus, time.Now())); err != nil {
		t.Fatal(err)
	}
	if _, err := s.sqlDB.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path + "-wal"); err != nil || info.Size() != 0 {
		t.Fatalf("WAL after TRUNCATE: %v, %v", info, err)
	}
	if err := s.BackupTo(ctx, filepath.Join(dir, "truncated.db")); err != nil {
		t.Fatalf("a backup after a TRUNCATE checkpoint: %v", err)
	}
	if got := incidentIDs(t, openedSnapshot(t, filepath.Join(dir, "truncated.db"))); !got["inc-1"] {
		t.Fatalf("snapshot after a TRUNCATE checkpoint = %v, want inc-1", got)
	}

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	for _, sidecar := range []string{path + "-wal", path + "-shm"} {
		if _, err := os.Stat(sidecar); !os.IsNotExist(err) {
			t.Fatalf("%s after the last connection closed: %v", sidecar, err)
		}
	}
	if err := snapshotInto(ctx, path, filepath.Join(dir, "closed.db")); err != nil {
		t.Fatalf("a snapshot of a database without -wal and -shm: %v", err)
	}
	if got := incidentIDs(t, openedSnapshot(t, filepath.Join(dir, "closed.db"))); !got["inc-1"] {
		t.Fatalf("snapshot of a closed database = %v, want inc-1", got)
	}
}

// A path with a space, '#', '?' or '%' in it, which a URI would cut short or
// decode, opens the store at that path with its settings, and the snapshot's
// own connection reads that store; nothing appears at a shorter path.
func TestOpenAndBackupToTakeThePathAsItIs(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	dir := filepath.Join(root, "a b#c")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "store #1 ?x=%41.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open(%q) = %v", path, err)
	}
	t.Cleanup(func() { _ = s.Close() })
	var mode string
	if err := s.sqlDB.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal_mode = %q, %v; want wal", mode, err)
	}
	if err := s.CreateIncident(ctx, unattributedIncident("inc-1", "node-a", "0000:3b:00", types.ClassFellOffBus, time.Now())); err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(dir, ".backup #2 ?%41.db")
	if err := s.BackupTo(ctx, snapshot); err != nil {
		t.Fatalf("BackupTo(%q) = %v", snapshot, err)
	}
	if got := incidentIDs(t, openedSnapshot(t, snapshot)); !got["inc-1"] {
		t.Fatalf("snapshot incidents = %v, want inc-1", got)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 1 || entries[0].Name() != "a b#c" {
		t.Fatalf("beside the store's directory: %v, %v", entries, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "store #1 ?x=%41.db") && !strings.HasPrefix(entry.Name(), ".backup #2 ?%41.db") {
			t.Fatalf("%q in the store's directory", entry.Name())
		}
	}
}

var (
	registerSlowCollation sync.Once
	slowCollation         atomic.Bool
	slowCollationStarted  atomic.Pointer[chan struct{}]
)

// slowSnapshot fills s with rows indexed under a collation that, while
// slowCollation is set, takes a millisecond a comparison. VACUUM INTO copies an
// index under a collation other than BINARY by seeking each key's place, so
// a snapshot runs for many seconds unless it is interrupted. It returns a
// channel closed once the snapshot is under way.
func slowSnapshot(t *testing.T, s *Store) <-chan struct{} {
	t.Helper()
	if _, err := s.sqlDB.Exec(`CREATE TABLE backup_probe (id INTEGER PRIMARY KEY, k TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.sqlDB.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 10000)
		INSERT INTO backup_probe (id, k) SELECT i, printf('%08d', i) FROM n`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.sqlDB.Exec(`CREATE INDEX backup_probe_slow ON backup_probe (k COLLATE kubeneuron_test_slow)`); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	slowCollationStarted.Store(&started)
	slowCollation.Store(true)
	t.Cleanup(func() { slowCollation.Store(false) })
	return started
}

// openSlowTestStore registers the collation before the store opens its
// connection, as the driver requires.
func openSlowTestStore(t *testing.T) *Store {
	t.Helper()
	registerSlowCollation.Do(func() {
		msqlite.MustRegisterCollationUtf8("kubeneuron_test_slow", func(left, right string) int {
			if slowCollation.Load() {
				if started := slowCollationStarted.Swap(nil); started != nil {
					close(*started)
				}
				time.Sleep(time.Millisecond)
			}
			return strings.Compare(left, right)
		})
	})
	return openTestStore(t)
}

// Ending the context interrupts a snapshot in progress; it does not run on
// to its end.
func TestBackupToStopsWhenItsContextEnds(t *testing.T) {
	s := openSlowTestStore(t)
	started := slowSnapshot(t, s)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.BackupTo(ctx, filepath.Join(t.TempDir(), "snapshot.db")) }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("the snapshot ended before it started: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the snapshot did not start")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("BackupTo after cancel = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the snapshot ran on after its context ended")
	}
}

// The checkpoint after a prune does not wait for a backup in progress, which
// would stall the store's only connection for the busy timeout; the next
// prune after the backup truncates the WAL.
func TestPruneDoesNotWaitForABackupInProgress(t *testing.T) {
	s := openSlowTestStore(t)
	started := slowSnapshot(t, s)
	// Frames the snapshot reads from the WAL, so a TRUNCATE checkpoint would
	// have to wait for it.
	if err := s.CreateIncident(context.Background(), unattributedIncident("inc-1", "node-a", "0000:3b:00", types.ClassFellOffBus, time.Now())); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.BackupTo(ctx, filepath.Join(t.TempDir(), "snapshot.db")) }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("the snapshot ended before it started: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the snapshot did not start")
	}
	begin := time.Now()
	if _, err := s.Prune(context.Background(), 24*time.Hour, 0); err != nil {
		t.Fatalf("Prune during a backup: %v", err)
	}
	if took := time.Since(begin); took > 2*time.Second {
		t.Fatalf("Prune during a backup took %v: its checkpoint waited for the snapshot", took)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("BackupTo after cancel = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the snapshot ran on after its context ended")
	}

	if _, err := s.Prune(context.Background(), 24*time.Hour, 0); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(s.path + "-wal"); err != nil || info.Size() != 0 {
		t.Fatalf("WAL after the prune that followed the backup: %v, %v", info, err)
	}
}
