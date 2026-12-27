// SPDX-License-Identifier: Apache-2.0

package sqlite

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func unsettledIDs(t *testing.T, s *Store) []string {
	t.Helper()
	got, err := s.ListIncidents(context.Background(), store.IncidentFilter{UnsettledRemoveFirst: true})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, inc := range got {
		ids = append(ids, inc.ID)
	}
	slices.Sort(ids)
	return ids
}

// Only a remove-first plan left for an operator that names its pool is
// listed; settling it takes it off the list.
func TestUnsettledRemoveFirstFilter(t *testing.T) {
	s := openLeaseTestStore(t)
	ctx := context.Background()
	now := time.Now()
	add := func(id, outcome string) *types.Incident {
		pool := "pool-a"
		if id == "nameless" {
			pool = ""
		}
		inc := &types.Incident{
			ID: id, Target: types.Target{Node: "node-" + id}, Class: types.ClassECCDBE,
			State: types.StateNeedsHuman, OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
		}
		if outcome != "none" {
			inc.RemoveFirst = &types.RemoveFirstRecord{RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: "op-" + id, Pool: pool}, Outcome: outcome}
		}
		if err := s.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
		return inc
	}
	held := add("held", types.RemoveFirstNeedsOperator)
	add("open", "")
	add("restored", types.RemoveFirstRestored)
	add("none", "none")
	add("nameless", types.RemoveFirstNeedsOperator)
	if got := unsettledIDs(t, s); !slices.Equal(got, []string{"held"}) {
		t.Fatalf("unsettled plans = %v, want [held]", got)
	}
	held.RemoveFirst.Outcome = "settled-by-operator"
	if err := s.UpdateIncident(ctx, held); err != nil {
		t.Fatal(err)
	}
	if got := unsettledIDs(t, s); got != nil {
		t.Fatalf("a settled plan is still listed: %v", got)
	}
}

// The migration marks the plans that an older store already left for an
// operator, those that name their pool.
func TestUnsettledRemoveFirstMigrationMarksExistingRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kubeneuron.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for id, outcome := range map[string]string{"held": types.RemoveFirstNeedsOperator, "nameless": types.RemoveFirstNeedsOperator, "restored": types.RemoveFirstRestored} {
		pool := "pool-a"
		if id == "nameless" {
			pool = ""
		}
		if err := s.CreateIncident(context.Background(), &types.Incident{
			ID: id, Target: types.Target{Node: "node-" + id}, Class: types.ClassECCDBE, State: types.StateResolved,
			OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
			RemoveFirst: &types.RemoveFirstRecord{RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: "op-" + id, Pool: pool}, Outcome: outcome},
		}); err != nil {
			t.Fatal(err)
		}
	}
	storetest.DropReconcileIndexes(t, s.sqlDB)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	execRaw(t, path, `ALTER TABLE incidents DROP COLUMN deleted_node_gpus`, `ALTER TABLE incidents DROP COLUMN remove_first_unsettled`, `DELETE FROM schema_version WHERE version >= 46`)
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if got := unsettledIDs(t, s); !slices.Equal(got, []string{"held"}) {
		t.Fatalf("unsettled plans after the migration = %v, want [held]", got)
	}
}

// Retention keeps a closed incident whose plan waits for an operator, and
// lets it go once the plan is settled. A plan with no pool name holds
// nothing, retention included.
func TestUnsettledRemoveFirstKeptPastRetentionUntilSettled(t *testing.T) {
	s := openLeaseTestStore(t)
	ctx := context.Background()
	then := time.Now().Add(-72 * time.Hour)
	inc := &types.Incident{
		ID: "held", Target: types.Target{Node: "node-held"}, Class: types.ClassECCDBE, State: types.StateResolved,
		OpenedAt: then, UpdatedAt: then, StateChangedAt: then,
		RemoveFirst: &types.RemoveFirstRecord{RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: "op-held", Pool: "pool-a"},
			Outcome: types.RemoveFirstNeedsOperator, EndedAt: &then},
	}
	if err := s.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	nameless := &types.Incident{
		ID: "nameless", Target: types.Target{Node: "node-nameless"}, Class: types.ClassECCDBE, State: types.StateResolved,
		OpenedAt: then, UpdatedAt: then, StateChangedAt: then,
		RemoveFirst: &types.RemoveFirstRecord{RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: "op-nameless"},
			Outcome: types.RemoveFirstNeedsOperator, EndedAt: &then},
	}
	if err := s.CreateIncident(ctx, nameless); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Prune(ctx, 24*time.Hour, 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetIncident(ctx, inc.ID); err != nil || got == nil {
		t.Fatalf("retention deleted an incident whose plan waits for an operator: %+v %v", got, err)
	}
	if got, err := s.GetIncident(ctx, nameless.ID); err == nil && got != nil {
		t.Fatalf("retention kept an incident whose plan names no pool: %+v", got.RemoveFirst)
	}
	inc.RemoveFirst.Outcome = "settled-by-operator"
	if err := s.UpdateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Prune(ctx, 24*time.Hour, 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetIncident(ctx, inc.ID); err == nil && got != nil {
		t.Fatalf("retention kept an incident whose plan is settled: %+v", got.RemoveFirst)
	}
}
