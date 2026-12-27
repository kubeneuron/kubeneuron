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

func keptIDs(t *testing.T, s *Store) []string {
	t.Helper()
	got, err := s.ListIncidents(context.Background(), store.IncidentFilter{KeptSuccessor: true})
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

// Only a successor left for an operator and not settled is kept; settling it
// takes it off the list.
func TestKeptSuccessorFilter(t *testing.T) {
	s := openLeaseTestStore(t)
	ctx := context.Background()
	now := time.Now()
	add := func(id, outcome string) *types.Incident {
		inc := &types.Incident{
			ID: id, Target: types.Target{Node: "node-" + id}, Class: types.ClassECCDBE,
			State: types.StateNeedsHuman, OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
		}
		if outcome != "none" {
			inc.Successor = &types.SuccessorRecord{Successor: cloud.Successor{Operation: "op-" + id, Pool: "pool-a"}, Outcome: outcome}
		}
		if err := s.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
		return inc
	}
	kept := add("kept", types.SuccessorHandedOver)
	add("open", "")
	add("released", types.SuccessorReleased)
	add("none", "none")
	if got := keptIDs(t, s); !slices.Equal(got, []string{"kept"}) {
		t.Fatalf("kept successors = %v, want [kept]", got)
	}
	kept.Successor.Outcome = "settled-by-operator"
	if err := s.UpdateIncident(ctx, kept); err != nil {
		t.Fatal(err)
	}
	if got := keptIDs(t, s); got != nil {
		t.Fatalf("a settled successor is still kept: %v", got)
	}
}

// The migration marks the successors that an older store already kept.
func TestKeptSuccessorMigrationMarksExistingRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kubeneuron.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for id, outcome := range map[string]string{"kept": types.SuccessorHandedOver, "released": types.SuccessorReleased} {
		if err := s.CreateIncident(context.Background(), &types.Incident{
			ID: id, Target: types.Target{Node: "node-" + id}, Class: types.ClassECCDBE, State: types.StateResolved,
			OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
			Successor: &types.SuccessorRecord{Successor: cloud.Successor{Operation: "op-" + id}, Outcome: outcome},
		}); err != nil {
			t.Fatal(err)
		}
	}
	storetest.DropReconcileIndexes(t, s.sqlDB)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	execRaw(t, path, `ALTER TABLE incidents DROP COLUMN deleted_node_gpus`, `ALTER TABLE incidents DROP COLUMN remove_first_unsettled`, `ALTER TABLE incidents DROP COLUMN successor_kept`, `DELETE FROM schema_version WHERE version >= 44`)
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if got := keptIDs(t, s); !slices.Equal(got, []string{"kept"}) {
		t.Fatalf("kept successors after the migration = %v, want [kept]", got)
	}
}
