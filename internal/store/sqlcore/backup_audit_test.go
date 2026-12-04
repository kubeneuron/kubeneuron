// SPDX-License-Identifier: Apache-2.0

package sqlcore_test

import (
	"path/filepath"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
)

// On SQLite; the PostgreSQL package runs the same checks.
func TestBackupAudit(t *testing.T) {
	storetest.BackupAudit(t, func(t *testing.T) *sqlcore.Core {
		st, err := sqlite.Open(filepath.Join(t.TempDir(), "store.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		return st.Core
	})
}
