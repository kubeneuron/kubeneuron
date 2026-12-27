// SPDX-License-Identifier: Apache-2.0

package sqlite

import (
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
)

func migrationCopy(t *testing.T, version int) (string, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "store.db")
	db, err := sql.Open("sqlite", sqliteURI(path, "_pragma=journal_mode(WAL)"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	storetest.SeedReconcileUpgrade(t, db, migrationsFS, version)
	return path, db
}

// The rollback message promises another free-space check on restart.
// Exercise the last pending migration even when a new file is added.
func TestRetryChecksSpaceBeforeNewestMigration(t *testing.T) {
	names, err := fs.Glob(migrationsFS, "migrations/*.sql")
	if err != nil || len(names) == 0 {
		t.Fatalf("listing migrations: %v, %v", names, err)
	}
	newest, err := migrationVersion(names[len(names)-1])
	if err != nil {
		t.Fatal(err)
	}
	checkSpaceBeforeMigration(t, newest)
}

func checkSpaceBeforeMigration(t *testing.T, newest int) {
	t.Helper()
	path, db := migrationCopy(t, newest-1)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := open(path, func(string) (uint64, error) { return 0, nil })
	if s != nil {
		_ = s.Close()
	}
	var short *NotEnoughSpaceError
	if !errors.As(err, &short) || short.Schema != newest-1 {
		t.Fatalf("retry before %04d: got %v, want a free-space refusal at %04d", newest, err, newest-1)
	}
}

// With both builds pending, a refusal for the later one must leave the
// original version, including its rows, readable by the previous release.
func TestSpaceBeforeEitherIndexBuild(t *testing.T) {
	path, db := migrationCopy(t, 41)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	need := requiredSpace(t, path)
	checks := 0
	_, err := open(path, func(string) (uint64, error) { checks++; return need - 1, nil })
	var short *NotEnoughSpaceError
	if !errors.As(err, &short) || short.Schema != 41 || short.Need != need || short.Free != need-1 || checks != 1 {
		t.Fatalf("Open = %v after %d checks, want one refusal at %d", err, checks, need)
	}
	if version, indexed := schemaAndIndex(t, path); version != 41 || indexed {
		t.Fatalf("schema %d, indexed %v", version, indexed)
	}
	checks = 0
	s, err := open(path, func(string) (uint64, error) { checks++; return need, nil })
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if checks != 1 {
		t.Fatalf("%d checks, want one", checks)
	}
	storetest.CheckReconcileUpgrade(t, s.sqlDB)
}

// Change only the lengths of two keys, one per pending build. Do this
// inside a transaction on the single connection so neither the file nor
// WAL length changes. Each extra byte costs two with the page allowance,
// three times over for the build, WAL and sort space.
func TestBothBuildsContributeToSpaceAtSchema41(t *testing.T) {
	path, db := migrationCopy(t, 41)
	s := &Store{sqlDB: db, path: path}
	if _, err := db.Exec("BEGIN"); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = db.Exec("ROLLBACK") }()
	if _, err := db.Exec("INSERT INTO events(node,xid,timestamp) VALUES ('n',79,'2026-01-01T00:00:00Z')"); err != nil {
		t.Fatal(err)
	}
	need := func() uint64 {
		n, err := s.migrationSpace(41)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := need()
	for _, tc := range []struct {
		version int
		edit    string
		extra   uint64
	}{
		{42, "UPDATE events SET timestamp='2026-01-01T00:00:00.123456789Z'", 10},
		{48, "UPDATE audit_log SET action=action||'suffix'", 6},
	} {
		if _, err := db.Exec(tc.edit); err != nil {
			t.Fatal(err)
		}
		after := need()
		if after != before+tc.extra*2*3 {
			t.Errorf("migration %04d: need went from %d to %d, want %d extra bytes", tc.version, before, after, tc.extra*2*3)
		}
		before = after
	}
}

func TestCannotCountIndexEntries(t *testing.T) {
	path, db := migrationCopy(t, 41)
	if _, err := db.Exec("ALTER TABLE audit_log RENAME TO unreadable"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	_, err := open(path, func(string) (uint64, error) { return 1 << 40, nil })
	if err == nil || !strings.Contains(err.Error(), "counting entries for migration 0048 on audit_log") {
		t.Fatalf("Open = %v", err)
	}
	if version, indexed := schemaAndIndex(t, path); version != 41 || indexed {
		t.Fatalf("schema %d, indexed %v", version, indexed)
	}
}

// max_page_count injects SQLITE_FULL on this connection without filling
// the host volume. Let the earlier migrations commit before it trips.
func TestVolumeFillsDuringReconcileBuild(t *testing.T) {
	path, db := migrationCopy(t, 41)
	var pages int
	if err := db.QueryRow("PRAGMA page_count").Scan(&pages); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(fmt.Sprintf("PRAGMA max_page_count=%d", pages+14)); err != nil {
		t.Fatal(err)
	}
	s := &Store{sqlDB: db, path: path}
	err := s.migrate(func(string) (uint64, error) { return 1 << 40, nil })
	var rollback *RollbackError
	if !errors.As(err, &rollback) || rollback.Schema != 47 || rollback.Migration != 48 || !strings.Contains(err.Error(), "SQLITE_FULL") {
		t.Fatalf("expected a rollback to 0047 with the error class, got %v", err)
	}
	var full *sqlite.Error
	if !errors.As(err, &full) || full.Code() != sqlite3.SQLITE_FULL || !strings.Contains(err.Error(), "0048_") {
		t.Fatalf("migration failed with %v", err)
	}
	if version, indexed := schemaAndIndex(t, path); version != 47 || !indexed {
		t.Fatalf("schema %d, indexed %v", version, indexed)
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM sqlite_master WHERE name='idx_successor_notice_pending_pool'").Scan(&count); err != nil || count != 0 {
		t.Fatalf("first index survived rollback (%d): %v", count, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	// A second start can itself be refused before doing any work. The
	// recorded version must survive even though no rollback happened now.
	_, err = open(path, func(string) (uint64, error) { return 0, nil })
	var short *NotEnoughSpaceError
	if !errors.As(err, &short) || short.Schema != 47 || errors.As(err, &rollback) {
		t.Fatalf("expected a space refusal at 0047, got %v", err)
	}
	retry, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = retry.Close() }()
	storetest.CheckReconcileUpgrade(t, retry.sqlDB)
}

// Fail at the version write, then at commit after that write succeeded.
// Neither the indexes nor the version row may escape the transaction.
func TestFailedVersionWriteRollsBackTheIndexes(t *testing.T) {
	for _, tc := range []struct{ phase, inject string }{
		{"recording", `CREATE TRIGGER fail_version BEFORE INSERT ON schema_version
 BEGIN SELECT RAISE(ABORT,'version refused'); END`},
		{"committing", `CREATE TABLE allowed_version (id INTEGER PRIMARY KEY);
 CREATE TABLE checked_version (id INTEGER REFERENCES allowed_version(id) DEFERRABLE INITIALLY DEFERRED);
 CREATE TRIGGER check_version AFTER INSERT ON schema_version
 BEGIN INSERT INTO checked_version VALUES (NEW.version); END`},
	} {
		t.Run(tc.phase, func(t *testing.T) {
			path, db := migrationCopy(t, 47)
			if _, err := db.Exec(tc.inject); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			_, err := open(path, func(string) (uint64, error) { return 1 << 40, nil })
			var rollback *RollbackError
			if !errors.As(err, &rollback) || rollback.Schema != 47 || rollback.Migration != 48 || !strings.Contains(err.Error(), tc.phase+" migration migrations/0048_") {
				t.Fatalf("expected a rollback at %s: %v", tc.phase, err)
			}
			if version, _ := schemaAndIndex(t, path); version != 47 {
				t.Fatalf("schema %d, want 47", version)
			}
			read, err := sql.Open("sqlite", sqliteURI(path, "mode=ro"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = read.Close() }()
			var count int
			if err := read.QueryRow("SELECT count(*) FROM sqlite_master WHERE name='idx_successor_notice_pending_pool'").Scan(&count); err != nil || count != 0 {
				t.Fatalf("index count %d: %v", count, err)
			}
		})
	}
}

func TestRollbackNeedsTheRecordedVersion(t *testing.T) {
	path, _ := migrationCopy(t, 47)
	cause := errors.New("commit failed")
	for _, file := range []string{path, path + ".absent"} {
		s := &Store{path: file}
		err := s.migrationFailure(46, 47, cause)
		var rollback *RollbackError
		if !errors.Is(err, cause) || errors.As(err, &rollback) {
			t.Fatalf("unconfirmed rollback: %v", err)
		}
	}
}

// Exercise the actual migration on both a mixed history and short audit
// rows that all enter EXECUTING. Keep the sizes literal so a smaller test
// cannot quietly lose the case that exceeded the old half-file check.
func TestReconcileIndexSpace(t *testing.T) {
	for _, tc := range []struct {
		name                                           string
		incidents, audit, actions, resources, receipts int
	}{
		{"mixed", 30000, 200000, 30000, 30000, 20000},
		{"dense", 300, 100000, 300, 300, 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, db := migrationCopy(t, 47)
			seed := func(n int, stmt string) {
				t.Helper()
				_, err := db.Exec("WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i<?) "+stmt+" FROM seq", n)
				if err != nil {
					t.Fatal(err)
				}
			}
			if _, err := db.Exec("DELETE FROM audit_log; DELETE FROM training_checkpoint_facts; DELETE FROM incidents; DELETE FROM actions; DELETE FROM operational_resources"); err != nil {
				t.Fatal(err)
			}
			seed(tc.incidents, `INSERT INTO incidents(id,node,class,state,opened_at,updated_at,cloud_identity,successor,successor_open,remove_first,remove_first_open)
				SELECT 'i'||i,'node-'||(i%1000),CASE WHEN i%41=0 THEN 'cloud-interruption' ELSE 'ecc' END,
				CASE WHEN i<=200 THEN 'OPEN' ELSE 'RESOLVED' END,'2026-01-01T00:00:00Z','2026-02-01T00:00:00Z',
				CASE WHEN i%2=0 THEN '{"node_uid":"uid-b","provider_id":"gce://p/z/vm"}' ELSE 'null' END,
				CASE WHEN i<=20 THEN '{"pool":"pool-b","operation":"a"}' ELSE 'null' END,i<=20,
				CASE WHEN i>20 AND i<=40 THEN '{"pool":"pool-b","operation":"b","delete_target":{"node_uid":"uid-b"}}' ELSE 'null' END,i>20 AND i<=40`)
			if _, err := db.Exec("UPDATE incidents SET successor_notice_pending=1 WHERE id='i2'; UPDATE incidents SET remove_first_unsettled=1 WHERE id='i22'"); err != nil {
				t.Fatal(err)
			}
			audit := `INSERT INTO audit_log(incident_id,time,from_state,to_state,actor,action,result)
				SELECT CASE WHEN i%2=1 THEN 'i1' ELSE 'i'||(1+i%20) END,'2026-02-01T00:00:00Z','EVALUATING',`
			if tc.name == "dense" {
				audit += `'EXECUTING','automatic','notified',CASE WHEN i%509=0 THEN 'step-start: platform.replace_node' ELSE 'executing platform.restart' END`
			} else {
				audit += `CASE WHEN i%103=0 THEN 'EXECUTING' WHEN i%211=0 THEN 'RESOLVED' ELSE 'EVALUATING' END,'automatic',
					CASE WHEN i%191=0 THEN 'notified' ELSE 'recovery-held' END,
					CASE WHEN i%509=0 THEN 'step-start: platform.replace_node' ELSE 'Waiting for the replacement to complete' END`
			}
			seed(tc.audit, audit)
			seed(tc.resources, `INSERT INTO operational_resources(kind,id,state,payload,created_at,updated_at)
				SELECT CASE WHEN i%2=1 THEN 'health-check-run' ELSE 'gpu-autonomy-plan' END,'id'||i,
				CASE WHEN i%2=1 THEN CASE WHEN i<=10 THEN 'queued' ELSE 'timed_out' END ELSE CASE WHEN i<=10 THEN 'Paused' ELSE 'Expired' END END,
				'{}','2026-02-01T00:00:00Z','2026-02-01T00:00:00Z'`)
			seed(tc.actions, `INSERT INTO actions(id,node,type,state,created_at,updated_at)
				SELECT 'id'||i,'node-a','health-check',CASE WHEN i<=10 THEN 'pending' WHEN i<=20 THEN 'leased' ELSE 'done' END,
				'2026-02-01T00:00:00Z','2026-02-01T00:00:00Z'`)
			seed(tc.receipts, `INSERT INTO training_checkpoint_facts(incident_id,job_uid,pod_uid,kind,checkpoint_id,received_at)
				SELECT 'i1','job-'||(i%100),'pod','checkpoint','cp'||i,
				CASE WHEN i%3=0 THEN '2026-02-01T00:00:00Z' ELSE '2026-02-01T00:00:00.000000001Z' END`)
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			before := fileSize(t, path)
			need := requiredSpace(t, path)
			s, err := open(path, func(string) (uint64, error) { return need, nil })
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			if _, err := s.sqlDB.Exec("PRAGMA wal_checkpoint(PASSIVE)"); err != nil {
				t.Fatal(err)
			}
			growth, wal := fileSize(t, path)-before, fileSize(t, path+"-wal")
			t.Logf("start %d growth %d WAL %d budget %d", before, growth, wal, need)
			if growth == 0 || wal == 0 || need < growth+wal+growth/2 {
				t.Fatalf("insufficient space budget %d for growth %d and WAL %d", need, growth, wal)
			}
			if tc.name == "dense" && growth < before/2 {
				t.Fatal("fixture no longer exceeds the half-size check")
			}
		})
	}
}
