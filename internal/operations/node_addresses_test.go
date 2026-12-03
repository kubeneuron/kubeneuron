// SPDX-License-Identifier: Apache-2.0

package operations

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// Snapshots reach readiness responses, so the manager leaves the node's SSH
// and BMC addresses out of every snapshot it builds.
func TestReadinessLeavesOutNodeAddresses(t *testing.T) {
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	const sshPoison, bmcPoison = "198.51.100.7:22", "bmc-poison.example.invalid"
	mgr := New(Options{
		Resources: st,
		Workflow:  st,
		Now:       func() time.Time { return now },
		BuildSnapshot: func(_ context.Context, _ string, request decision.Request) (decision.Snapshot, error) {
			s := operationSnapshot(now, request)
			s.Node.SSHAddr, s.Node.BMCAddr = sshPoison, bmcPoison
			return s, nil
		},
		ListNodes: func(context.Context) ([]*types.Node, error) {
			return []*types.Node{{Name: "gpu-a"}}, nil
		},
	})
	ctx := context.Background()
	one, err := mgr.NodeReadiness(ctx, "gpu-a")
	if err != nil {
		t.Fatal(err)
	}
	fleet, err := mgr.FleetReadiness(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for name, v := range map[string]any{"node": one, "fleet": fleet} {
		body, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(body), sshPoison) || strings.Contains(string(body), bmcPoison) {
			t.Fatalf("%s readiness carries a node address: %s", name, body)
		}
	}
}
