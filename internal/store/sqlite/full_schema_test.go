// SPDX-License-Identifier: Apache-2.0

package sqlite

import (
	"database/sql"
	"io/fs"
	"path/filepath"
	"testing"
)

// A store reports that it applied the full schema only when it opened with
// no recorded schema version and no tables of a release before that record.
func TestAppliedFullSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if !s.AppliedFullSchema() {
		t.Fatal("AppliedFullSchema on a new database = false, want true")
	}
	_ = s.Close()

	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if s.AppliedFullSchema() {
		t.Fatal("AppliedFullSchema on a database with its tables = true, want false")
	}
	_ = s.Close()
}

// A database of a release before schema_version has its tables; the store
// baselines it and does not report the full schema.
func TestAppliedFullSchemaBaseline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	initSQL, err := fs.ReadFile(migrationsFS, "migrations/0001_init.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(string(initSQL)); err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if s.AppliedFullSchema() {
		t.Fatal("AppliedFullSchema on a baselined database = true, want false")
	}
}
