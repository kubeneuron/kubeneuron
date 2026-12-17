// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/store"
)

// A database emptied under a running store: the store does not create its
// tables again, queries fail on the missing relation, and CheckSchema says
// the database has no tables rather than that it cannot be reached.
func TestCheckSchemaSeesTablesDroppedUnderRunningStore(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	if err := s.CheckSchema(ctx); err != nil {
		t.Fatalf("CheckSchema on the opened schema = %v, want nil", err)
	}

	// Another binary's migration, or an older copy, moves the head.
	if _, err := s.SQL.Exec(`INSERT INTO schema_version (version, applied_at) VALUES ($1, 'now')`, s.head+1); err != nil {
		t.Fatal(err)
	}
	var head *store.SchemaHeadError
	if err := s.CheckSchema(ctx); !errors.As(err, &head) || head.Found != s.head+1 || head.Opened != s.head {
		t.Fatalf("CheckSchema with a newer head = %v, want SchemaHeadError{%d, %d}", err, s.head+1, s.head)
	}
	if _, err := s.SQL.Exec(`DELETE FROM schema_version WHERE version = $1`, s.head+1); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckSchema(ctx); err != nil {
		t.Fatalf("CheckSchema after the head is back = %v, want nil", err)
	}

	// Replace the database by an empty one: same schema name, no tables.
	var schema string
	if err := s.SQL.QueryRow(`SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SQL.Exec(`DROP SCHEMA ` + schema + ` CASCADE`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SQL.Exec(`CREATE SCHEMA ` + schema); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.CheckSchema(ctx); !errors.Is(err, store.ErrNoTables) || !store.SchemaUnusable(err) {
			t.Fatalf("CheckSchema on an emptied database = %v, want ErrNoTables", err)
		}
	}
	if _, err := s.SQL.Exec(`SELECT 1 FROM incidents`); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("query on an emptied database = %v, want a missing relation", err)
	}
	var tables int
	if err := s.SQL.QueryRow(`SELECT count(*) FROM information_schema.tables WHERE table_schema = $1`, schema).Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("tables in the emptied schema = %d, %v; the running store must not create them", tables, err)
	}

	// A store that cannot be asked is not reported as unusable.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckSchema(ctx); err == nil || store.SchemaUnusable(err) {
		t.Fatalf("CheckSchema on a closed store = %v, want an error that is not a schema answer", err)
	}
}
