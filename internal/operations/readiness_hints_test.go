// SPDX-License-Identifier: Apache-2.0

package operations

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A node's readiness carries the hints on its snapshot, on its own and on a
// fleet page, and leaves "hints" out of its JSON without one.
func TestReadinessCarriesHints(t *testing.T) {
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	mgr := New(Options{
		Resources: st,
		Workflow:  st,
		Now:       func() time.Time { return now },
		BuildSnapshot: func(_ context.Context, node string, request decision.Request) (decision.Snapshot, error) {
			mode := types.PersistenceModeEnabled
			if node == "gpu-off" {
				mode = types.PersistenceModeDisabled
			}
			return decision.Snapshot{
				Version: decision.EvaluatorVersion, EvaluatedAt: now, Request: request,
				Node: types.Node{Name: node, UID: "uid", AgentLastSeen: now.Add(-time.Minute)},
				Report: &types.AgentAcceleratorReport{
					Node: node, NodeUID: "uid", Vendor: types.AcceleratorVendorNVIDIA,
					ObservedAt: now.Add(-time.Minute), Readiness: types.AcceleratorReadinessReady,
					Devices: []types.AgentAcceleratorDevice{{
						ID: "GPU-a", Kind: types.AcceleratorDevicePhysical, Family: types.AcceleratorFamilyGPU,
						Attributes: map[string]string{
							types.DeviceAttributeNVIDIAGPUIndex:        "0",
							types.DeviceAttributeNVIDIAPersistenceMode: mode,
						},
					}},
				},
			}, nil
		},
		ListNodes: func(context.Context) ([]*types.Node, error) {
			return []*types.Node{{Name: "gpu-off"}, {Name: "gpu-on"}}, nil
		},
	})
	ctx := context.Background()

	off, err := mgr.NodeReadiness(ctx, "gpu-off")
	if err != nil {
		t.Fatal(err)
	}
	if want := decision.Hints(off.Snapshot); len(want) != 1 || !reflect.DeepEqual(off.Hints, want) {
		t.Fatalf("hints = %+v, want the snapshot's %+v", off.Hints, want)
	}
	raw, err := json.Marshal(off)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"hints":[{"code":"PersistenceModeOff","text":"persistence mode is off on GPU 0.`) {
		t.Fatalf("readiness JSON has no hint: %s", raw)
	}

	on, err := mgr.NodeReadiness(ctx, "gpu-on")
	if err != nil {
		t.Fatal(err)
	}
	if on.Hints != nil {
		t.Fatalf("hints = %+v, want none", on.Hints)
	}
	if raw, err := json.Marshal(on); err != nil || strings.Contains(string(raw), `"hints"`) {
		t.Fatalf("readiness JSON without a hint = %s, %v", raw, err)
	}

	page, _, err := mgr.FleetReadinessPage(ctx, ReadinessFilter{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 2 || page[0].Node != "gpu-off" || len(page[0].Hints) != 1 || page[1].Hints != nil {
		t.Fatalf("fleet page = %+v", page)
	}
}
