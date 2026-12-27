// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"io/fs"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// concurrentOpens is how many replicas start at once in these tests.
const concurrentOpens = 8

func postgresDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("KUBENEURON_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("KUBENEURON_TEST_POSTGRES_DSN not set")
	}
	return dsn
}

func newestMigration(t *testing.T) (int, int) {
	t.Helper()
	names, err := fs.Glob(migrationsFS, "migrations/*.sql")
	if err != nil || len(names) == 0 {
		t.Fatalf("migrations: %v, %d files", err, len(names))
	}
	newest, err := migrationVersion(names[len(names)-1])
	if err != nil {
		t.Fatal(err)
	}
	return newest, len(names)
}

// openAll opens the store at dsn from concurrentOpens goroutines at once and
// returns every store and error, in no particular order.
func openAll(t *testing.T, dsn string) ([]*Store, []error) {
	t.Helper()
	var (
		mu     sync.Mutex
		stores []*Store
		errs   []error
		start  = make(chan struct{})
		wg     sync.WaitGroup
	)
	for range concurrentOpens {
		wg.Go(func() {
			<-start
			s, err := Open(context.Background(), dsn)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, err)
				return
			}
			stores = append(stores, s)
		})
	}
	close(start)
	wg.Wait()
	t.Cleanup(func() {
		for _, s := range stores {
			_ = s.Close()
		}
	})
	return stores, errs
}

// checkMigrated asserts that each store sees every migration recorded once
// and the column the newest migration adds.
func checkMigrated(t *testing.T, stores []*Store) {
	t.Helper()
	newest, files := newestMigration(t)
	for _, s := range stores {
		var rows, versions, top int
		if err := s.SQL.QueryRow(`SELECT COUNT(*), COUNT(DISTINCT version), MAX(version) FROM schema_version`).Scan(&rows, &versions, &top); err != nil {
			t.Fatal(err)
		}
		if rows != files || versions != files || top != newest {
			t.Fatalf("schema_version holds %d rows, %d versions, newest %d; want %d, %d, %d", rows, versions, top, files, files, newest)
		}
		if _, err := s.SQL.Exec(`SELECT successor_kept FROM incidents LIMIT 0`); err != nil {
			t.Fatalf("a store opened at the same time does not see migration 35: %v", err)
		}
		if _, err := s.SQL.Exec(`SELECT dedup_key FROM pending_notices LIMIT 0`); err != nil {
			t.Fatalf("a store opened at the same time does not see migration 36: %v", err)
		}
		if _, err := s.SQL.Exec(`SELECT remove_first_unsettled, deleted_node_gpus FROM incidents LIMIT 0`); err != nil {
			t.Fatalf("a store opened at the same time does not see the newest migration: %v", err)
		}
	}
}

// Replicas that start at once on an empty database all open it: the
// migration lock lets one apply each migration while the others wait, and
// every one then sees the whole schema.
func TestConcurrentOpensMigrateAnEmptySchemaOnce(t *testing.T) {
	dsn := storetest.PostgresSchema(t, postgresDSN(t))
	stores, errs := openAll(t, dsn)
	if len(errs) > 0 {
		t.Fatalf("%d of %d concurrent opens failed, first: %v", len(errs), concurrentOpens, errs[0])
	}
	checkMigrated(t, stores)
}

// oneMigrationBehind leaves the store at dsn as the release before migration
// 35 left it, holding one incident whose successor migration 35 marks as
// kept. The newer migrations are undone with it, so the newest the opens
// apply is the one that changes rows.
func oneMigrationBehind(t *testing.T, s *Store) {
	t.Helper()
	inc := testIncident("inc-kept")
	inc.Successor = &types.SuccessorRecord{Successor: cloud.Successor{Operation: "op-kept"}, Outcome: types.SuccessorHandedOver}
	if err := s.CreateIncident(context.Background(), inc); err != nil {
		t.Fatal(err)
	}
	newest, _ := newestMigration(t)
	if newest != 39 {
		t.Fatalf("this test undoes migrations 35 to 39 by hand, but the newest is %d: undo that one too", newest)
	}
	storetest.DropReconcileIndexes(t, s.sqlDB)
	for _, stmt := range []string{
		`DELETE FROM schema_version WHERE version = 39`,
		`ALTER TABLE incidents DROP COLUMN deleted_node_gpus`,
		`DELETE FROM schema_version WHERE version = 38`,
		`ALTER TABLE incidents DROP COLUMN remove_first_unsettled`,
		`DELETE FROM schema_version WHERE version = 37`,
		`DROP TABLE pending_notices`,
		`DELETE FROM schema_version WHERE version = 36`,
		`ALTER TABLE incidents DROP COLUMN successor_kept`,
		`DELETE FROM schema_version WHERE version = 35`,
	} {
		if _, err := s.SQL.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
}

// Replicas that start at once on a store one migration behind apply it
// once: the incident it marks is marked, and every replica sees the column.
func TestConcurrentOpensApplyAPendingMigrationOnce(t *testing.T) {
	s, dsn := openTestStoreWithDSN(t)
	oneMigrationBehind(t, s)
	stores, errs := openAll(t, dsn)
	if len(errs) > 0 {
		t.Fatalf("%d of %d concurrent opens failed, first: %v", len(errs), concurrentOpens, errs[0])
	}
	checkMigrated(t, stores)
	var kept int
	if err := s.SQL.QueryRow(`SELECT successor_kept FROM incidents WHERE id='inc-kept'`).Scan(&kept); err != nil || kept != 1 {
		t.Fatalf("successor_kept = %d (%v), want 1", kept, err)
	}
}

// A migration that fails part way leaves nothing of itself: neither the
// column its first statement added nor a schema_version row. Every replica
// that starts then refuses the store, and one that starts once the cause is
// gone applies the migration whole.
func TestFailedMigrationLeavesNoPartialState(t *testing.T) {
	s, dsn := openTestStoreWithDSN(t)
	oneMigrationBehind(t, s)
	// Migration 35 adds its column, then reads each successor as JSON: a
	// row that is not JSON fails the second statement after the first ran.
	if _, err := s.SQL.Exec(`UPDATE incidents SET successor='not json' WHERE id='inc-kept'`); err != nil {
		t.Fatal(err)
	}
	stores, errs := openAll(t, dsn)
	if len(stores) != 0 || len(errs) != concurrentOpens {
		t.Fatalf("%d of %d opens succeeded on a store whose migration fails", len(stores), concurrentOpens)
	}
	for _, err := range errs {
		if !strings.Contains(err.Error(), "0035_successor_kept.sql") {
			t.Fatalf("open error does not name the failed migration: %v", err)
		}
	}
	var column, recorded int
	if err := s.SQL.QueryRow(`SELECT COUNT(*) FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = 'incidents' AND column_name = 'successor_kept'`).Scan(&column); err != nil {
		t.Fatal(err)
	}
	if err := s.SQL.QueryRow(`SELECT COUNT(*) FROM schema_version WHERE version = 35`).Scan(&recorded); err != nil {
		t.Fatal(err)
	}
	if column != 0 || recorded != 0 {
		t.Fatalf("after the failed migration: successor_kept column %d, schema_version row %d; want neither", column, recorded)
	}

	if _, err := s.SQL.Exec(`UPDATE incidents SET successor='null' WHERE id='inc-kept'`); err != nil {
		t.Fatal(err)
	}
	stores, errs = openAll(t, dsn)
	if len(errs) > 0 {
		t.Fatalf("%d of %d opens failed once the row was repaired, first: %v", len(errs), concurrentOpens, errs[0])
	}
	checkMigrated(t, stores)
}
