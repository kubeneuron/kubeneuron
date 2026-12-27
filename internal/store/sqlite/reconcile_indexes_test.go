// SPDX-License-Identifier: Apache-2.0

package sqlite

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
)

func TestReconcileIndexesUpgrade(t *testing.T) {
	for tag, last := range map[string]int{"rc.1": 37, "rc.2": 41} {
		t.Run(tag, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "store.db")
			db, err := sql.Open("sqlite", sqliteURI(path, ""))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			storetest.SeedReconcileUpgrade(t, db, migrationsFS, last)
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			s, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			storetest.CheckReconcileUpgrade(t, s.sqlDB)
		})
	}
}
