// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/capacityreason"
	"github.com/kubeneuron/kubeneuron/internal/store"
	storesqlite "github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func TestLastCapacityRefusals(t *testing.T) {
	now := time.Date(2026, 11, 29, 3, 0, 0, 0, time.UTC)
	cutoff := now.Add(-types.CapacityRefusalWindow)
	at := func(ago time.Duration) *time.Time { t := now.Add(-ago); return &t }
	successor := func(pool, outcome, reason string, ended *time.Time) *types.Incident {
		return &types.Incident{Successor: &types.SuccessorRecord{Successor: cloud.Successor{Pool: pool}, Outcome: outcome, CapacityReason: reason, EndedAt: ended}}
	}
	incs := []*types.Incident{
		successor("gpu", types.SuccessorCapacityDenied, string(capacityreason.Unavailable), at(3*time.Hour)),
		successor("gpu", types.SuccessorCapacityDenied, string(capacityreason.Quota), at(time.Hour)),
		successor("gpu", types.SuccessorReplaced, "", at(2*time.Hour)),
		// A replacement that succeeded after the refusal clears it.
		successor("fixed", types.SuccessorCapacityDenied, string(capacityreason.Quota), at(2*time.Hour)),
		successor("fixed", types.SuccessorReplaced, "", at(time.Hour)),
		// Older than the window.
		successor("old", types.SuccessorCapacityDenied, string(capacityreason.Quota), at(types.CapacityRefusalWindow+time.Minute)),
		// A record written before the reason was kept.
		successor("legacy", types.SuccessorCapacityDenied, "", at(time.Hour)),
		// Still open, or ended otherwise.
		successor("open", types.SuccessorCapacityDenied, string(capacityreason.Quota), nil),
		successor("released", types.SuccessorReleased, "", at(time.Hour)),
		// A remove-first refusal is not an add-first one.
		{RemoveFirst: &types.RemoveFirstRecord{CapacityReason: string(capacityreason.Quota), EndedAt: at(time.Hour), Outcome: types.RemoveFirstNotStarted}},
		{},
	}
	got := lastCapacityRefusals(incs, cutoff)
	want := map[string]types.CapacityRefusal{
		"gpu":    {Reason: capacityreason.Quota.Refusal(), At: *at(time.Hour)},
		"legacy": {Reason: capacityreason.Unspecified.Refusal(), At: *at(time.Hour)},
	}
	if len(got) != len(want) {
		t.Fatalf("refusals = %v, want pools %v", got, want)
	}
	for pool, w := range want {
		if g := got[pool]; g == nil || *g != w {
			t.Errorf("pool %s: refusal = %+v, want %+v", pool, g, w)
		}
	}
}

// A refusal shows on the add-first pool it happened in, and never on a pool
// that replaces only remove-first or not at all.
func TestPoolAvailabilityShowsTheLastAddFirstRefusal(t *testing.T) {
	c := &Controller{}
	refusal := &types.CapacityRefusal{Reason: capacityreason.Quota.Refusal(), At: time.Date(2026, 11, 29, 2, 18, 5, 0, time.UTC)}
	c.inventory.pools = []types.PoolAvailability{
		{Pool: "gpu", ReplacementPolicy: "AddFirst"},
		{Pool: "mixed", ReplacementPolicy: "mixed"},
		{Pool: "rf", ReplacementPolicy: "RemoveFirst"},
		{Pool: "observe", ReplacementPolicy: "none"},
		{Pool: "other", ReplacementPolicy: "AddFirst"},
	}
	c.refusals.pools = map[string]*types.CapacityRefusal{"gpu": refusal, "mixed": refusal, "rf": refusal, "observe": refusal}
	for _, row := range c.PoolAvailability().Pools {
		shown := row.LastCapacityRefusal != nil
		if want := row.Pool == "gpu" || row.Pool == "mixed"; shown != want {
			t.Errorf("pool %s (%s): refusal shown = %v, want %v", row.Pool, row.ReplacementPolicy, shown, want)
		}
	}
}

type countingIncidentStore struct {
	store.Store
	lists int
}

func (s *countingIncidentStore) ListIncidents(ctx context.Context, f store.IncidentFilter) ([]*types.Incident, error) {
	s.lists++
	return s.Store.ListIncidents(ctx, f)
}

// The inventory pass runs every few seconds; the refusals are read at most
// once a minute, and at once after this controller ended a successor.
func TestCapacityRefusalsAreReadAtMostOnceAMinute(t *testing.T) {
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	counting := &countingIncidentStore{Store: st}
	c := New(counting, nil, nil, nil, nil, nil, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx := context.Background()
	now := time.Now().UTC()

	c.noteCapacityRefusals(ctx, now)
	c.noteCapacityRefusals(ctx, now.Add(10*time.Second))
	if counting.lists != 1 {
		t.Fatalf("two passes read the store %d times, want once", counting.lists)
	}
	c.refusals.reread()
	c.noteCapacityRefusals(ctx, now.Add(20*time.Second))
	c.noteCapacityRefusals(ctx, now.Add(30*time.Second))
	if counting.lists != 2 {
		t.Fatalf("after an ended successor the store was read %d times in all, want 2", counting.lists)
	}
	c.noteCapacityRefusals(ctx, now.Add(20*time.Second+capacityRefusalReadEvery))
	if counting.lists != 3 {
		t.Fatalf("a minute later the store was read %d times in all, want 3", counting.lists)
	}
}
