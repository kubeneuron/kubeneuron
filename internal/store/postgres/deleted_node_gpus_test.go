// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"testing"

	"github.com/jackc/pgx/v5/stdlib"

	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
)

func TestDeletedNodeCountUpgradeFromRC2(t *testing.T) {
	dsn := storetest.PostgresSchema(t, postgresDSN(t))
	config, schema, err := pinnedConfig(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	db := stdlib.OpenDB(*config, stdlib.OptionAfterConnect(setSearchPath(schema)))
	defer func() { _ = db.Close() }()
	age := storetest.SeedDeletedNodeRC2(t, db, migrationsFS, 32)
	storetest.SeedDeletedNodePins(t, db, age)
	s, err := Open(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	storetest.CheckDeletedNodeUpgrade(t, s.Core, age)
	storetest.CheckDeletedNodePins(t, s.Core, "old")
}
