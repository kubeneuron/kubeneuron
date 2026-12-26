// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// IncidentGPUIndex checks SetIncidentGPUIndex: it changes the index alone,
// for the version and the GPU that the caller read, and not once the incident
// is closed. open returns an empty store.
func IncidentGPUIndex(t *testing.T, open func(t *testing.T) *sqlcore.Core) {
	ctx := context.Background()
	incident := func(t *testing.T, c *sqlcore.Core, state types.IncidentState, uuid string) *types.Incident {
		t.Helper()
		now := time.Now()
		inc := &types.Incident{ID: "inc", Target: types.Target{Node: "node-a", GPUUUID: uuid, GPUIndex: 1}, Class: types.ClassECCDBE,
			State: state, SignalSeen: 1, OpenedAt: now, UpdatedAt: now, StateChangedAt: now}
		if err := c.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
		return inc
	}
	stored := func(t *testing.T, c *sqlcore.Core) *types.Incident {
		t.Helper()
		inc, err := c.GetIncident(ctx, "inc")
		if err != nil {
			t.Fatal(err)
		}
		return inc
	}

	t.Run("stores the index", func(t *testing.T) {
		c := open(t)
		inc := incident(t, c, types.StateOpen, "GPU-a")
		for _, index := range []int{3, 0} {
			if err := c.SetIncidentGPUIndex(ctx, inc, index); err != nil {
				t.Fatal(err)
			}
			got := stored(t, c)
			if got.Target != (types.Target{Node: "node-a", GPUUUID: "GPU-a", GPUIndex: index}) || got.State != types.StateOpen {
				t.Fatalf("stored %+v in %s, want index %d and nothing else changed", got.Target, got.State, index)
			}
			if inc.Target != got.Target || inc.Version != got.Version {
				t.Fatalf("in memory %+v version %d, stored %+v version %d", inc.Target, inc.Version, got.Target, got.Version)
			}
		}
		// The caller's copy is current, so its next write goes through.
		if err := c.UpdateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
	})

	for name, tc := range map[string]struct {
		state  types.IncidentState
		uuid   string
		index  int
		change func(*types.Incident)
		want   error // nil: any error
	}{
		"older version": {types.StateOpen, "GPU-a", 3, func(i *types.Incident) { i.Version-- }, store.ErrConflict},
		"another GPU":   {types.StateOpen, "GPU-a", 3, func(i *types.Incident) { i.Target.GPUUUID = "GPU-b" }, store.ErrConflict},
		"no such row":   {types.StateOpen, "GPU-a", 3, func(i *types.Incident) { i.ID = "gone" }, store.ErrNotFound},
		"resolved":      {types.StateResolved, "GPU-a", 3, nil, store.ErrConflict},
		"expired":       {types.StateExpired, "GPU-a", 3, nil, store.ErrConflict},
		"superseded":    {types.StateSuperseded, "GPU-a", 3, nil, store.ErrConflict},
		"no GPU UUID":   {types.StateOpen, "", 3, nil, nil},
		"no index":      {types.StateOpen, "GPU-a", -1, nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			c := open(t)
			inc := incident(t, c, tc.state, tc.uuid)
			if tc.change != nil {
				tc.change(inc)
			}
			version := inc.Version
			err := c.SetIncidentGPUIndex(ctx, inc, tc.index)
			if err == nil || tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if got := stored(t, c); got.Target.GPUIndex != 1 || inc.Target.GPUIndex != 1 || inc.Version != version {
				t.Fatalf("index %d stored, %d in memory at version %d; want nothing changed", got.Target.GPUIndex, inc.Target.GPUIndex, inc.Version)
			}
		})
	}
}
