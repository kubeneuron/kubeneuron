// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/internal/inventory"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/operations"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// panelOperator is the controller as far as the panel's three views read
// it: two GPU nodes that the topology fixture classifies as time-sliced,
// so the controller refuses device actions on them.
type panelOperator struct {
	*operationalOperator
	nodes []string
}

func (o *panelOperator) Nodes(context.Context) ([]*types.Node, error) {
	out := make([]*types.Node, 0, len(o.nodes))
	for _, name := range o.nodes {
		out = append(out, &types.Node{Name: name})
	}
	return out, nil
}

func (o *panelOperator) InventorySummary(context.Context) (inventory.Summary, error) {
	return inventory.Summary{AdvertisedNodes: len(o.nodes), NVIDIANodes: len(o.nodes)}, nil
}

func (o *panelOperator) ProviderHolds(context.Context) []types.ProviderHoldLine { return nil }

func (o *panelOperator) RecoveryReport(_ context.Context, window time.Duration) (*types.RecoveryReport, error) {
	return &types.RecoveryReport{From: topologyNow.Add(-window), To: topologyNow}, nil
}

// TestPanelRendersAgainstTheAPI runs hack/panel-render.mjs, the harness the
// kind install check uses, against the real routes: it signs in with the
// token as a browser does, renders Overview, Fleet and Readiness with the
// page's own script, and fails when a view's request is refused or Fleet
// lists no row for a node. The refused topology must show in the warning
// tone on the node's Fleet row.
func TestPanelRendersAgainstTheAPI(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("node is not on PATH: the panel render check cannot run")
		}
		t.Skip("node is not on PATH: skipping the panel render check")
	}
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	op := &panelOperator{nodes: []string{"gpu-a", "gpu-b"}}
	op.operationalOperator = &operationalOperator{fakeOperator: &fakeOperator{}, manager: operations.New(operations.Options{
		BuildTopology: topologyHTTPBuilder,
		BuildSnapshot: func(_ context.Context, node string, request decision.Request) (decision.Snapshot, error) {
			return decision.Snapshot{Version: decision.EvaluatorVersion, EvaluatedAt: topologyNow, Node: types.Node{Name: node, UID: "node-uid"}, Request: request}, nil
		},
		ListNodes: op.Nodes,
		Resources: st,
		Workflow:  st,
	})}
	server := New(&registrationBackend{})
	server.EnableOperatorAPI(op, "secret")
	server.SetNotificationDrops(func() notify.DropSummary { return notify.DropSummary{Since: topologyNow} })
	api := httptest.NewServer(server.Routes())
	t.Cleanup(api.Close)

	dir := t.TempDir()
	write := func(name, body string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	roles, _ := json.Marshal(map[string]string{"gpu-a": "gpu-node", "gpu-b": "gpu-node-b"})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, nodeBin, filepath.Join("..", "..", "hack", "panel-render.mjs"),
		filepath.Join("..", "..", "web", "dist", "index.html"), api.URL,
		write("token", "secret\n"), write("roles.json", string(roles)), filepath.Join(dir, "texts.json"))
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("panel render: %v\n%s%s", err, stderr.String(), out)
	}
	t.Logf("the panel showed:\n%s", out)
	raw, err := os.ReadFile(filepath.Join(dir, "texts.json"))
	if err != nil {
		t.Fatal(err)
	}
	var texts map[string]string
	if err := json.Unmarshal(raw, &texts); err != nil {
		t.Fatal(err)
	}
	// Each view rendered its node list from the API.
	for _, where := range []string{"overview/fleetGrid", "fleet/nodeRows", "readiness/readinessRows"} {
		if !strings.Contains(texts[where], "gpu-a") || !strings.Contains(texts[where], "gpu-b") {
			t.Errorf("%s does not list both nodes: %q", where, texts[where])
		}
	}
	for _, want := range []string{
		`panel fleet/nodeRows gpu-node .c-warn "/ refused"`,
		`panel fleet/nodeRows gpu-node-b .c-warn "/ refused"`,
	} {
		if !strings.Contains(string(out), want+"\n") {
			t.Errorf("the panel lacks %s; it showed:\n%s", want, out)
		}
	}
}
