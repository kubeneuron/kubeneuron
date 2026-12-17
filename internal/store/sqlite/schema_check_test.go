// SPDX-License-Identifier: Apache-2.0

package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/store"
)

func TestCheckSchema(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := s.CheckSchema(ctx); err != nil {
		t.Fatalf("CheckSchema on the opened schema = %v, want nil", err)
	}
	if s.head <= 0 {
		t.Fatalf("head = %d, want the newest migration", s.head)
	}

	if _, err := s.SQL.Exec(`INSERT INTO schema_version (version, applied_at) VALUES (?, 'now')`, s.head+1); err != nil {
		t.Fatal(err)
	}
	var head *store.SchemaHeadError
	if err := s.CheckSchema(ctx); !errors.As(err, &head) || head.Found != s.head+1 || head.Opened != s.head {
		t.Fatalf("CheckSchema with a newer head = %v, want SchemaHeadError{%d, %d}", err, s.head+1, s.head)
	}
	if _, err := s.SQL.Exec(`DELETE FROM schema_version`); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckSchema(ctx); !errors.As(err, &head) || head.Found != 0 {
		t.Fatalf("CheckSchema with no migration recorded = %v, want SchemaHeadError{0, %d}", err, s.head)
	}

	if _, err := s.SQL.Exec(`DROP TABLE schema_version`); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckSchema(ctx); !errors.Is(err, store.ErrNoTables) || !store.SchemaUnusable(err) {
		t.Fatalf("CheckSchema without schema_version = %v, want ErrNoTables", err)
	}

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckSchema(ctx); err == nil || store.SchemaUnusable(err) {
		t.Fatalf("CheckSchema on a closed store = %v, want an error that is not a schema answer", err)
	}
}
