// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// IncidentVersions checks that the versions are those of ListIncidents for
// the same states, in the same order. open returns an empty store.
func IncidentVersions(t *testing.T, open func(t *testing.T) *sqlcore.Core) {
	ctx := context.Background()
	c := open(t)
	now := time.Now().UTC()
	states := []types.IncidentState{types.StateOpen, types.StateEvaluating, types.StateResolved}
	for i := range 9 {
		// Three are opened at each time, in an order that is not that of the IDs.
		if err := c.CreateIncident(ctx, &types.Incident{ID: fmt.Sprintf("inc-%d", (i*5)%9), Target: types.Target{Node: fmt.Sprintf("n%d", i)},
			Class: types.ClassFellOffBus, State: states[i%3], OpenedAt: now.Add(time.Duration(i/3) * time.Minute), StateChangedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	compare := func(want int, states ...types.IncidentState) {
		t.Helper()
		listed, err := c.ListIncidents(ctx, store.IncidentFilter{States: states})
		if err != nil {
			t.Fatal(err)
		}
		var expected []store.IncidentVersion
		for _, inc := range listed {
			expected = append(expected, store.IncidentVersion{ID: inc.ID, Version: inc.Version})
		}
		got, err := c.IncidentVersions(ctx, states)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != want || !slices.Equal(got, expected) {
			t.Fatalf("versions in %v = %v, want %d: %v", states, got, want, expected)
		}
	}
	compare(3, types.StateOpen)
	compare(6, types.StateOpen, types.StateEvaluating)
	compare(9, states...)
	compare(0, types.StateExecuting)

	inc, err := c.GetIncident(ctx, "inc-0")
	if err != nil {
		t.Fatal(err)
	}
	was := inc.Version
	inc.State = types.StateExecuting
	if err := c.WithTx(ctx, func(tx store.Tx) error { return tx.UpdateIncident(ctx, inc) }); err != nil {
		t.Fatal(err)
	}
	compare(1, types.StateExecuting)
	if got, err := c.IncidentVersions(ctx, []types.IncidentState{types.StateExecuting}); err != nil || got[0].Version != was+1 {
		t.Fatalf("versions = %v, %v, want version %d after the update", got, err, was+1)
	}
	if got, err := c.IncidentVersions(ctx, nil); err != nil || len(got) != 0 {
		t.Fatalf("versions without a state = %v, %v, want none", got, err)
	}
}
