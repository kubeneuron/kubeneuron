// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
)

// Of the replicas that start at once on an empty database, only the one that
// finds no recorded schema version reports that it applied the full schema.
// A later open, and one on the database emptied again, report what they find.
func TestAppliedFullSchema(t *testing.T) {
	dsn := storetest.PostgresSchema(t, postgresDSN(t))
	stores, errs := openAll(t, dsn)
	if len(errs) > 0 {
		t.Fatalf("%d of %d concurrent opens failed, first: %v", len(errs), concurrentOpens, errs[0])
	}
	full := 0
	for _, s := range stores {
		if s.AppliedFullSchema() {
			full++
		}
	}
	if full != 1 {
		t.Fatalf("%d of %d concurrent opens applied the full schema, want 1", full, len(stores))
	}

	ctx := context.Background()
	s, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if s.AppliedFullSchema() {
		t.Fatal("AppliedFullSchema on a database with its tables = true, want false")
	}

	var schema string
	if err := s.SQL.QueryRow(`SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{`DROP SCHEMA ` + schema + ` CASCADE`, `CREATE SCHEMA ` + schema} {
		if _, err := s.SQL.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	again, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = again.Close() })
	if !again.AppliedFullSchema() {
		t.Fatal("AppliedFullSchema on an emptied database = false, want true")
	}
}
