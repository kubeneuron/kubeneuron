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

// The migration marks the plans that an older store already left for an
// operator and that name their pool, and only those: a row without a plan
// holds 'null'.
func TestUnsettledRemoveFirstMigrationMarksExistingRows(t *testing.T) {
	s, dsn := openTestStoreWithDSN(t)
	ctx := context.Background()
	held := testIncident("inc-held")
	held.RemoveFirst = &types.RemoveFirstRecord{RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: "op-held", Pool: "pool-a"}, Outcome: types.RemoveFirstNeedsOperator}
	restored := testIncident("inc-restored")
	restored.Target.Node = "node-b"
	restored.RemoveFirst = &types.RemoveFirstRecord{RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: "op-restored"}, Outcome: types.RemoveFirstRestored}
	none := testIncident("inc-none")
	none.Target.Node = "node-c"
	nameless := testIncident("inc-nameless")
	nameless.Target.Node = "node-d"
	nameless.RemoveFirst = &types.RemoveFirstRecord{RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: "op-nameless"}, Outcome: types.RemoveFirstNeedsOperator}
	for _, inc := range []*types.Incident{held, restored, none, nameless} {
		if err := s.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
	}
	storetest.DropReconcileIndexes(t, s.sqlDB)
	for _, stmt := range []string{
		`ALTER TABLE incidents DROP COLUMN deleted_node_gpus`,
		`ALTER TABLE incidents DROP COLUMN remove_first_unsettled`,
		`DELETE FROM schema_version WHERE version >= 37`,
	} {
		if _, err := s.SQL.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	var plan string
	if err := s.SQL.QueryRow(`SELECT remove_first FROM incidents WHERE id='inc-none'`).Scan(&plan); err != nil || plan != "null" {
		t.Fatalf("a row without a plan holds %q (%v), want null", plan, err)
	}
	migrated, err := Open(ctx, dsn)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = migrated.Close() })
	got, err := migrated.ListIncidents(ctx, store.IncidentFilter{UnsettledRemoveFirst: true})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, inc := range got {
		ids = append(ids, inc.ID)
	}
	slices.Sort(ids)
	if !slices.Equal(ids, []string{"inc-held"}) {
		t.Fatalf("unsettled plans after the migration = %v, want [inc-held]", ids)
	}
}
