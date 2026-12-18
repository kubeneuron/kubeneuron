// SPDX-License-Identifier: Apache-2.0

package sqlcore_test

import (
	"path/filepath"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
)

// On SQLite, two handles of one file; the PostgreSQL package runs the same
// checks.
func TestCreateSafetyState(t *testing.T) {
	storetest.CreateSafetyState(t, func(t *testing.T) (*sqlcore.Core, *sqlcore.Core) {
		path := filepath.Join(t.TempDir(), "store.db")
		var cores []*sqlcore.Core
		for range 2 {
			st, err := sqlite.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			cores = append(cores, st.Core)
		}
		return cores[0], cores[1]
	})
}
