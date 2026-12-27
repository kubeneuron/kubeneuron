// SPDX-License-Identifier: Apache-2.0

package sqlite

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
)

// storeBeforeIndexBuild is a store at the version just before 0042, which
// builds the retention indexes, and the migrations after it.
func storeBeforeIndexBuild(t *testing.T) (path string, size uint64) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "kubeneuron.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	storetest.DropReconcileIndexes(t, s.sqlDB)
	for _, stmt := range []string{
		`DROP INDEX idx_events_timestamp`, `DROP INDEX idx_event_outbox_finished`,
		`DROP INDEX idx_actions_finished`, `DROP INDEX idx_actions_incident`,
		`DROP INDEX idx_incidents_ended`, `DROP INDEX idx_approvals_incident`,
		`ALTER TABLE incidents DROP COLUMN deleted_node_gpus`,
		`ALTER TABLE incidents DROP COLUMN remove_first_unsettled`,
		`ALTER TABLE incidents DROP COLUMN successor_kept`,
		`ALTER TABLE incidents DROP COLUMN successor_notice_pending`,
		`DELETE FROM schema_version WHERE version >= 42`,
	} {
		if _, err := s.sqlDB.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return path, fileSize(t, path)
}

func fileSize(t *testing.T, path string) uint64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return uint64(info.Size())
}

// execRaw runs statements on the store at path without migrating it.
func execRaw(t *testing.T, path string, stmts ...string) {
	t.Helper()
	db, err := sql.Open("sqlite", sqliteURI(path, ""))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
}

// addEvents stores n events, each with a timestamp of its own.
func addEvents(n int) string {
	return fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < %d)
		INSERT INTO events (node, xid, timestamp) SELECT 'node-' || (i %% 50), 79, printf('2026-11-25T09:%%02d:%%02d.%%09dZ', i %% 60, (i * 7) %% 60, i) FROM n`, n)
}

// reusable is the size of the free pages of the store at path.
func reusable(t *testing.T, path string) uint64 {
	t.Helper()
	db, err := sql.Open("sqlite", sqliteURI(path, "mode=ro"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var pages, pageSize uint64
	if err := db.QueryRow(`PRAGMA freelist_count`).Scan(&pages); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`PRAGMA page_size`).Scan(&pageSize); err != nil {
		t.Fatal(err)
	}
	return pages * pageSize
}

// schemaAndIndex reads the store at path without migrating it.
func schemaAndIndex(t *testing.T, path string) (version int, indexed bool) {
	t.Helper()
	db, err := sql.Open("sqlite", sqliteURI(path, "mode=ro"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if err := db.QueryRow(`SELECT MAX(version) FROM schema_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_events_timestamp'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return version, n == 1
}

// Measure the refusal on this copy, then retry at its boundary.
func requiredSpace(t *testing.T, path string) uint64 {
	t.Helper()
	_, err := open(path, func(string) (uint64, error) { return 0, nil })
	var short *NotEnoughSpaceError
	if !errors.As(err, &short) || short.Need == 0 || short.Free != 0 {
		t.Fatalf("Open with no space: %v", err)
	}
	return short.Need
}

func TestOpenRefusesAnIndexBuildWithoutTheSpaceForIt(t *testing.T) {
	t.Run("too little", func(t *testing.T) {
		path, size := storeBeforeIndexBuild(t)
		need := requiredSpace(t, path)
		if need <= (size-reusable(t, path))/2 {
			t.Fatal("pending builds missing from the budget")
		}
		_, err := open(path, func(dir string) (uint64, error) {
			if dir != filepath.Dir(path) {
				t.Errorf("free space of %s, want the volume of the store", dir)
			}
			return need - 1, nil
		})
		var short *NotEnoughSpaceError
		if !errors.As(err, &short) || short.Need != need || short.Free != need-1 {
			t.Fatalf("Open = %v, want %d bytes needed and %d free", err, need, need-1)
		}
		if version, indexed := schemaAndIndex(t, path); version != 41 || indexed {
			t.Fatalf("after the refusal: schema %d, indexed %v; want the store as it was", version, indexed)
		}
	})
	t.Run("unknown", func(t *testing.T) {
		path, _ := storeBeforeIndexBuild(t)
		cause := errors.New("statfs: not supported")
		_, err := open(path, func(string) (uint64, error) { return 0, cause })
		if !errors.Is(err, cause) || !strings.Contains(err.Error(), "reading free space") {
			t.Fatalf("Open = %v", err)
		}
		if version, indexed := schemaAndIndex(t, path); version != 41 || indexed {
			t.Fatalf("schema %d, indexed %v", version, indexed)
		}
	})
	t.Run("free pages", func(t *testing.T) {
		path, _ := storeBeforeIndexBuild(t)
		execRaw(t, path, addEvents(20000), `DELETE FROM events WHERE id % 10 != 0`)
		size, free := fileSize(t, path), reusable(t, path)
		if free < size/2 {
			t.Fatalf("%d of %d bytes free in the store, want most of it", free, size)
		}
		need := requiredSpace(t, path)
		// The remaining 2,000 events each have a 30-byte timestamp.
		if want := (size-free)/2 + 3*(128*4096+2*2000*(40+30)); need != want {
			t.Fatalf("budget %d, want %d with free pages excluded", need, want)
		}
		s, err := open(path, func(string) (uint64, error) { return need, nil })
		if err != nil {
			t.Fatalf("Open with %d bytes free, %d bytes in use: %v", need, size-free, err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if version, indexed := schemaAndIndex(t, path); version != latestSchema || !indexed {
			t.Fatalf("schema %d, indexed %v; want the store migrated", version, indexed)
		}
	})
	t.Run("new store", func(t *testing.T) {
		s, err := open(filepath.Join(t.TempDir(), "kubeneuron.db"), func(string) (uint64, error) { return 0, nil })
		if err != nil {
			t.Fatalf("a new store has nothing to index: %v", err)
		}
		_ = s.Close()
	})
}

// An interrupted upgrade may have built the retention indexes already.
// Recheck space even when only the reconcile indexes are missing.
func TestOpenChecksSpaceAgainBeforeReconcileIndexes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	storetest.DropReconcileIndexes(t, s.sqlDB)
	if _, err := s.sqlDB.Exec(`DELETE FROM schema_version WHERE version=48`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	_, err = open(path, func(string) (uint64, error) { return 0, nil })
	var short *NotEnoughSpaceError
	if !errors.As(err, &short) || short.Need == 0 {
		t.Fatalf("Open with no space: %v", err)
	}
	if v, retention := schemaAndIndex(t, path); v != 47 || !retention {
		t.Fatalf("after refusal: version %d, retention index %v", v, retention)
	}
	migrated, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = migrated.Close() }()
	storetest.DropReconcileIndexes(t, migrated.sqlDB)
}

// latestSchema is the version of the last migration.
const latestSchema = 48
