// SPDX-License-Identifier: Apache-2.0

package sqlite

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
)

func TestDeletedNodeCountUpgradeFromRC2(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "store.db")
	db, err := sql.Open("sqlite", sqliteURI(path, ""))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	age := storetest.SeedDeletedNodeRC2(t, db, migrationsFS, 41)
	storetest.SeedDeletedNodePins(t, db, age)
	backup := filepath.Join(dir, "before.db")
	if err := (&Store{path: path}).BackupTo(t.Context(), backup); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	upgrade := func(t *testing.T, path string) {
		t.Helper()
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		storetest.CheckDeletedNodeUpgrade(t, s.Core, age)
		storetest.CheckDeletedNodePins(t, s.Core, "old")
	}
	t.Run("Original", func(t *testing.T) { upgrade(t, path) })
	t.Run("RestoredPreMigrationBackup", func(t *testing.T) {
		data, err := os.ReadFile(backup)
		if err != nil {
			t.Fatal(err)
		}
		restored := filepath.Join(dir, "restored.db")
		if err := os.WriteFile(restored, data, 0o600); err != nil {
			t.Fatal(err)
		}
		upgrade(t, restored)
	})
}
