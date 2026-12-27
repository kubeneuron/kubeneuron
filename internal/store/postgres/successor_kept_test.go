// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"slices"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// The migration marks the successors that an older store already kept, and
// only those: a row without a successor holds 'null'.
func TestKeptSuccessorMigrationMarksExistingRows(t *testing.T) {
	s, dsn := openTestStoreWithDSN(t)
	ctx := context.Background()
	kept := testIncident("inc-kept")
	kept.Successor = &types.SuccessorRecord{Successor: cloud.Successor{Operation: "op-kept"}, Outcome: types.SuccessorHandedOver}
	released := testIncident("inc-released")
	released.Target.Node = "node-b"
	released.Successor = &types.SuccessorRecord{Successor: cloud.Successor{Operation: "op-released"}, Outcome: types.SuccessorReleased}
	none := testIncident("inc-none")
	none.Target.Node = "node-c"
	for _, inc := range []*types.Incident{kept, released, none} {
		if err := s.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
	}
	storetest.DropReconcileIndexes(t, s.sqlDB)
	for _, stmt := range []string{
		`ALTER TABLE incidents DROP COLUMN deleted_node_gpus`,
		`ALTER TABLE incidents DROP COLUMN remove_first_unsettled`,
		`ALTER TABLE incidents DROP COLUMN successor_kept`,
		`DELETE FROM schema_version WHERE version >= 35`,
	} {
		if _, err := s.SQL.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	var successor string
	if err := s.SQL.QueryRow(`SELECT successor FROM incidents WHERE id='inc-none'`).Scan(&successor); err != nil || successor != "null" {
		t.Fatalf("a row without a successor holds %q (%v), want null", successor, err)
	}
	migrated, err := Open(ctx, dsn)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = migrated.Close() })
	got, err := migrated.ListIncidents(ctx, store.IncidentFilter{KeptSuccessor: true})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, inc := range got {
		ids = append(ids, inc.ID)
	}
	slices.Sort(ids)
	if !slices.Equal(ids, []string{"inc-kept"}) {
		t.Fatalf("kept successors after the migration = %v, want [inc-kept]", ids)
	}
}
