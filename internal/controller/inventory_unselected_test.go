// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/inventory"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	storesqlite "github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// selectorFleet lists the nodes that advertise an accelerator, with their
// labels, or fails to.
type selectorFleet struct {
	*deviceInventoryPlatform
	listErr error
}

func (p *selectorFleet) ListNodes(ctx context.Context) ([]types.Node, error) {
	if p.listErr != nil {
		return nil, p.listErr
	}
	return p.fleetSummaryPlatform.ListNodes(ctx)
}

// labelReadingFleet reads the labels of its nodes, as the Kubernetes
// platform does.
type labelReadingFleet struct{ *selectorFleet }

func (p labelReadingFleet) NodeLabels(_ context.Context, node string) (map[string]string, bool, error) {
	for _, n := range p.inventory {
		if n.Name == node {
			return n.Labels, true, nil
		}
	}
	return nil, false, nil
}

// A node with GPUs that a set agent selector does not select has no agent:
// the summary counts it apart, and not among the nodes whose agents see no
// GPU. When the selector selects no node with GPUs, the summary says what it
// said before, that the agents report no GPU or that none reports. Without a
// selector, on a platform that reads no node labels, or without the nodes
// read, no node is counted apart.
func TestInventorySummaryCountsNodesOutsideTheAgentSelector(t *testing.T) {
	gpu := []types.DeviceCount{{Resource: "nvidia.com/gpu", Capacity: 1, Allocatable: 1, Unit: types.DeviceUnitGPU}}
	in, out := map[string]string{"pool": "gpu"}, map[string]string{"pool": "other"}
	journal := &config.AgentJournal{AgentNodeSelector: map[string]string{"pool": "gpu"}}
	cases := []struct {
		name string
		// labels of gpu-a and gpu-b, the two nodes with a GPU; the node
		// without one is selected.
		a, b       map[string]string
		journal    *config.AgentJournal
		plain      bool // the platform reads no node labels
		listFails  bool
		reporting  []string // nodes whose agents report
		seen       int      // GPUs the agent on gpu-a sees
		diagnostic string
		nvidia     int
		unselected int
	}{
		{name: "one outside", a: in, b: out, journal: journal, reporting: []string{"gpu-a"}, diagnostic: "RuntimeDidNotExposeGPUs", nvidia: 1, unselected: 1},
		{name: "none outside", a: in, b: in, journal: journal, reporting: []string{"gpu-a", "gpu-b"}, diagnostic: "RuntimeDidNotExposeGPUs", nvidia: 2},
		{name: "all outside, agents on nodes without GPUs", a: out, b: out, journal: journal, reporting: []string{"cpu"}, unselected: 2},
		{name: "all outside, no agent", a: out, b: out, journal: journal, unselected: 2},
		{name: "empty selector", a: in, b: out, journal: &config.AgentJournal{AgentNodeSelector: map[string]string{}}, reporting: []string{"gpu-a", "gpu-b"}, diagnostic: "RuntimeDidNotExposeGPUs", nvidia: 2},
		{name: "no agent_journal", a: in, b: out, reporting: []string{"gpu-a", "gpu-b"}, diagnostic: "RuntimeDidNotExposeGPUs", nvidia: 2},
		{name: "platform reads no labels", a: in, b: out, journal: journal, plain: true, reporting: []string{"gpu-a"}, diagnostic: "RuntimeDidNotExposeGPUs", nvidia: 2},
		{name: "agents see their GPUs", a: in, b: out, journal: journal, reporting: []string{"gpu-a"}, seen: 1, unselected: 1},
		{name: "nodes not read", a: in, b: out, journal: journal, listFails: true, reporting: []string{"gpu-a"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, err := storesqlite.Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			now := time.Now()
			s := &fleetSummaryStore{Store: st}
			for _, name := range tc.reporting {
				node := &types.Node{Name: name, UID: "uid-" + name, AgentLastSeen: now}
				if name == "gpu-a" {
					for i := range tc.seen {
						node.GPUs = append(node.GPUs, types.GPUInfo{Index: i, UUID: "GPU-a"})
					}
				}
				s.nodes = append(s.nodes, node)
			}
			listed := []types.Node{{Name: "gpu-a", UID: "uid-gpu-a", Labels: tc.a}, {Name: "gpu-b", UID: "uid-gpu-b", Labels: tc.b}}
			fleet := &selectorFleet{deviceInventoryPlatform: &deviceInventoryPlatform{
				fleetSummaryPlatform: &fleetSummaryPlatform{topoObservingPlatform: wholeDeviceTopologyPlatform(), nodes: listed},
				inventory: []types.Node{
					{Name: "cpu", UID: "uid-cpu", Labels: in},
					{Name: "gpu-a", UID: "uid-gpu-a", Labels: tc.a, Devices: gpu},
					{Name: "gpu-b", UID: "uid-gpu-b", Labels: tc.b, Devices: gpu},
				},
			}}
			var p platform.Platform = labelReadingFleet{fleet}
			if tc.plain {
				p = fleet
			}
			c := New(s, nil, nil, nil, nil, p, nil, nil, slog.Default())
			if tc.listFails {
				fleet.listErr = errors.New("list unavailable")
				c.inventory.rememberUIDs(listed)
			}
			c.inventoryDiagnostic = func(context.Context) (string, error) { return "RuntimeDidNotExposeGPUs", nil }
			ctx := context.WithValue(t.Context(), pinnedRuntimeConfigKey{}, &RuntimeConfig{AgentJournal: tc.journal})
			got, err := c.InventorySummary(ctx)
			if err != nil || got.AdvertisedNodes != 2 || got.Diagnostic != tc.diagnostic || got.NVIDIANodes != tc.nvidia || got.UnselectedNodes != tc.unselected {
				t.Fatalf("summary = %+v, %v; want diagnostic %q on %d NVIDIA nodes and %d nodes outside the agent selector", got, err, tc.diagnostic, tc.nvidia, tc.unselected)
			}
			if text := inventory.DiagnosticText(got); tc.nvidia == 1 && !strings.HasPrefix(text, "Kubernetes advertises NVIDIA GPUs on 1 node, but the agents see none.") {
				t.Fatalf("diagnostic text = %q", text)
			}
		})
	}
}
