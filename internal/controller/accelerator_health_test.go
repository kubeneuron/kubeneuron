// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/detect"
	"github.com/kubeneuron/kubeneuron/internal/nodehealth"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func healthRowsOf(view types.AcceleratorHealthView, source string) []types.AcceleratorHealthRow {
	var out []types.AcceleratorHealthRow
	for _, r := range view.Rows {
		if r.Source == source {
			out = append(out, r)
		}
	}
	return out
}

// Before a source is read in the term its one row says so, and that it holds
// the steps that take a node out of service; once read, its rows are the
// node's signals.
func TestAcceleratorHealthNotReadThisTerm(t *testing.T) {
	c, _, plat, clock := healthFixture(t)
	ctx := context.Background()
	plat.set(neuronNode(clock, "True", neuronDMA))
	view := c.AcceleratorHealth(ctx, "trn-1")
	rows := healthRowsOf(view, "kubernetes-node")
	if len(rows) != 1 || rows[0].State != types.HealthRowNotReadThisTerm || rows[0].Node != "trn-1" ||
		!strings.Contains(rows[0].Why, "no step that takes a node out of service runs") {
		t.Fatalf("rows %+v", rows)
	}
	if refusal := c.healthRecoveryRefusal("trn-1", "platform.recycle_node"); refusal == "" {
		t.Fatal("the steps were not held")
	}

	plat.err = errors.New("nodes is forbidden: token abc123")
	c.pollNodeHealth(ctx)
	rows = healthRowsOf(c.AcceleratorHealth(ctx, ""), "kubernetes-node")
	if len(rows) != 1 || rows[0].State != types.HealthRowNotReadThisTerm || !strings.Contains(rows[0].Why, "failed") ||
		strings.Contains(rows[0].Why, "abc123") {
		t.Fatalf("rows after a failed read %+v", rows)
	}

	plat.err = nil
	c.pollNodeHealth(ctx)
	rows = healthRowsOf(c.AcceleratorHealth(ctx, "trn-1"), "kubernetes-node")
	if len(rows) != 2 || rows[0].Rule != "allocatable" || rows[0].State != string(nodehealth.StateHealthy) {
		t.Fatalf("rows after a read %+v", rows)
	}
	if r := rows[1]; r.State != string(nodehealth.StateFault) || r.Class != types.ClassAcceleratorFault ||
		r.Reason != neuronDMA || r.Profile != "aws-neuron" || r.Rule != "neuron-npd" || !r.ReadAt.Equal(clock.Now()) {
		t.Fatalf("fault row %+v", r)
	}

	// A later failed read keeps the rows, and says they are older.
	plat.err = errors.New("timeout")
	clock.Advance(time.Minute)
	c.pollNodeHealth(ctx)
	rows = healthRowsOf(c.AcceleratorHealth(ctx, "trn-1"), "kubernetes-node")
	if len(rows) != 3 || rows[0].Rule != "" || rows[0].State != string(nodehealth.StateUnknown) || !strings.Contains(rows[0].Why, "from the read before") ||
		rows[2].State != string(nodehealth.StateFault) {
		t.Fatalf("rows after a later failed read %+v", rows)
	}
}

// The node filter is an exact name, and rows are sorted by node.
func TestAcceleratorHealthNodeFilterAndOrder(t *testing.T) {
	c, _, plat, clock := healthFixture(t)
	ctx := context.Background()
	a, b := neuronNode(clock, "False", "NeuronHealthy"), neuronNode(clock, "True", neuronDMA)
	b.Node, b.UID = "trn-10", "uid-trn-10"
	plat.set(b, a)
	c.pollNodeHealth(ctx)
	view := c.AcceleratorHealth(ctx, "")
	if len(view.Rows) != 4 || view.Rows[0].Node != "trn-1" || view.Rows[1].Node != "trn-1" || view.Rows[2].Node != "trn-10" ||
		view.ProfileVersion != nodehealth.Version {
		t.Fatalf("rows %+v", view.Rows)
	}
	if view.Rows[1].State != string(nodehealth.StateHealthy) || view.Rows[3].State != string(nodehealth.StateFault) {
		t.Fatalf("rows %+v", view.Rows)
	}
	view = c.AcceleratorHealth(ctx, "trn-1")
	if len(view.Rows) != 3 || view.Rows[0].Source != agentHealthSource || view.Rows[1].Node != "trn-1" || view.Rows[2].Node != "trn-1" {
		t.Fatalf("filtered rows %+v", view.Rows)
	}
	if view = c.AcceleratorHealth(ctx, "trn"); len(view.Rows) != 1 || view.Rows[0].Source != agentHealthSource || view.Rows[0].Node != "trn" {
		t.Fatalf("a prefix matched: %+v", view.Rows)
	}
}

// Past the row limit the view is cut and says so.
func TestAcceleratorHealthTruncated(t *testing.T) {
	defer func(n int) { maxHealthRows = n }(maxHealthRows)
	maxHealthRows = 1
	c, _, plat, clock := healthFixture(t)
	ctx := context.Background()
	a, b := neuronNode(clock, "False", "NeuronHealthy"), neuronNode(clock, "False", "NeuronHealthy")
	b.Node = "trn-2"
	plat.set(a, b)
	c.pollNodeHealth(ctx)
	view := c.AcceleratorHealth(ctx, "")
	if !view.Truncated || len(view.Rows) != 1 || view.Rows[0].Node != "trn-1" {
		t.Fatalf("view %+v", view)
	}
}

// A DRA device that carries no taint, or that its driver does not watch, is
// shown as no-signal, not healthy.
func TestAcceleratorHealthDRANoSignal(t *testing.T) {
	c, plat, _ := draFixture(t, true)
	ctx := context.Background()
	quiet := gpuDevice()
	unwatched := gpuDevice(types.DRATaint{Key: "gpu.nvidia.com/unmonitored", Effect: "None"})
	unwatched.Device, unwatched.UUID = "gpu-1", ""
	plat.setDevices("gpu-1", quiet, unwatched)
	c.pollNodeHealth(ctx)
	rows := healthRowsOf(c.AcceleratorHealth(ctx, "gpu-1"), draHealthSourceName)
	if len(rows) != 2 {
		t.Fatalf("rows %+v", rows)
	}
	for _, r := range rows {
		if r.State != types.HealthRowNoSignal || r.Profile == "" {
			t.Fatalf("row %+v", r)
		}
	}
	if rows[0].Device != "gpu-0" || rows[0].Reason != nodehealth.DRANoHealthTaint {
		t.Fatalf("untainted %+v", rows[0])
	}
}

// A DRA read that cannot be made has a source row with its fixed reason and
// time, never the API server's text, until a read succeeds. A cluster that
// serves no ResourceSlices has no such row: it has no DRA.
func TestAcceleratorHealthDRAReadFailedRow(t *testing.T) {
	for _, tc := range []struct {
		reason string
		err    error
	}{
		{"forbidden", &platform.DRAHealthError{Reason: "forbidden", Err: errors.New("resourceslices is forbidden: User cannot list")}},
		{"timeout", &platform.DRAHealthError{Reason: "timeout", Err: errors.New("context deadline exceeded")}},
		{"list-failed", errors.New("connection refused by the API server")},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			c, plat, clock := draFixture(t, true)
			ctx := context.Background()
			plat.setDevices("gpu-1", gpuDevice())
			c.pollNodeHealth(ctx)
			if r := draSourceRows(c.AcceleratorHealth(ctx, "")); len(r) != 0 {
				t.Fatalf("a read that worked has a source row: %+v", r)
			}

			clock.Advance(30 * time.Second)
			failedAt := clock.Now()
			plat.dmu.Lock()
			plat.err = tc.err
			plat.dmu.Unlock()
			c.pollNodeHealth(ctx)
			for _, node := range []string{"", "gpu-1"} {
				view := c.AcceleratorHealth(ctx, node)
				rows := draSourceRows(view)
				if len(rows) != 1 {
					t.Fatalf("node %q: failed read rows %+v", node, rows)
				}
				r := rows[0]
				if r.State != string(nodehealth.StateUnknown) || r.Reason != tc.reason || !r.ReadAt.Equal(failedAt) ||
					!strings.Contains(r.Why, "could not be read") || r.Node != node {
					t.Fatalf("node %q: row %+v", node, r)
				}
				raw, err := json.Marshal(view)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(raw), "User cannot list") || strings.Contains(string(raw), "connection refused") ||
					strings.Contains(string(raw), "deadline exceeded") {
					t.Fatalf("the API server's text is in the view: %s", raw)
				}
			}

			plat.dmu.Lock()
			plat.err = nil
			plat.dmu.Unlock()
			c.pollNodeHealth(ctx)
			if r := draSourceRows(c.AcceleratorHealth(ctx, "")); len(r) != 0 {
				t.Fatalf("the row stayed after a read that worked: %+v", r)
			}
		})
	}
}

func TestAcceleratorHealthDRAAbsentAPIHasNoRow(t *testing.T) {
	c, plat, _ := draFixture(t, true)
	ctx := context.Background()
	plat.err = &platform.DRAHealthError{Reason: "api-unavailable", Err: errors.New("the server could not find the requested resource")}
	c.pollNodeHealth(ctx)
	if r := draSourceRows(c.AcceleratorHealth(ctx, "")); len(r) != 0 {
		t.Fatalf("a cluster without DRA has a failed read row: %+v", r)
	}
}

// draSourceRows are the DRA rows about the source, not about a device.
func draSourceRows(view types.AcceleratorHealthView) []types.AcceleratorHealthRow {
	var out []types.AcceleratorHealthRow
	for _, r := range healthRowsOf(view, draHealthSourceName) {
		if r.Profile == "" && r.Device == "" {
			out = append(out, r)
		}
	}
	return out
}

// The text of a row is KubeNeuron's: a cloud's error is not repeated, and
// what a node reports is bounded.
func TestAcceleratorHealthKeepsSourceTextOut(t *testing.T) {
	c, plat, clock := cloudHealthFixture(t)
	ctx := context.Background()
	plat.cloudErr = "permission-denied"
	c.pollNodeHealth(ctx)
	raw, err := json.Marshal(c.AcceleratorHealth(ctx, ""))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "scripted, request") {
		t.Fatalf("the cloud's error is in the view: %s", raw)
	}
	if !strings.Contains(string(raw), "permission-denied") {
		t.Fatalf("the reason of the failed read is not shown: %s", raw)
	}

	long := neuronNode(clock, "True", strings.Repeat("X", 1000)+"\nnext line")
	plat.set(long)
	c.pollNodeHealth(ctx)
	for _, r := range healthRowsOf(c.AcceleratorHealth(ctx, "trn-1"), "kubernetes-node") {
		for _, s := range []string{r.Reason, r.Why} {
			if len(s) > maxHealthText+len("…") || strings.Contains(s, "\n") {
				t.Fatalf("unbounded text %q", s)
			}
		}
	}
}

// What an agent reports about its sources: one it cannot read is unknown
// with its reason, one it can is available, never healthy; an agent that
// lists none gives no data. A reason not in the form of a code is dropped.
func TestAcceleratorHealthAgentSources(t *testing.T) {
	c, _, _, clock := healthFixture(t)
	ctx := context.Background()

	if rows := healthRowsOf(c.AcceleratorHealth(ctx, "trn-1"), agentHealthSource); len(rows) != 1 || rows[0].State != "unknown" {
		t.Fatalf("agent rows before first report %+v", rows)
	}
	sources := map[string][]types.AgentSignalSource{
		"trn-1": {
			{Node: "trn-1", Source: "nvidia-dcgm", Available: false, Reason: "dcgm-unreachable", ReadAt: clock.Now()},
			{Node: "trn-1", Source: "nvidia-kmsg", Available: true, ReadAt: clock.Now()},
			{Node: "trn-1", Source: "amd-kmsg", Available: false, Reason: "open /dev/kmsg: permission denied"},
		},
	}
	c.agentSignalSources = func(node string) []types.AgentSignalSource { return sources[node] }
	rows := healthRowsOf(c.AcceleratorHealth(ctx, "trn-1"), agentHealthSource)
	if len(rows) != 3 {
		t.Fatalf("rows %+v", rows)
	}
	byRule := map[string]types.AcceleratorHealthRow{}
	for _, r := range rows {
		byRule[r.Rule] = r
	}
	if r := byRule["nvidia-dcgm"]; r.State != string(nodehealth.StateUnknown) || r.Reason != "dcgm-unreachable" {
		t.Fatalf("dcgm %+v", r)
	}
	if r := byRule["nvidia-kmsg"]; r.State != types.HealthRowAvailable {
		t.Fatalf("kmsg %+v", r)
	}
	if r := byRule["amd-kmsg"]; r.State != string(nodehealth.StateUnknown) || r.Reason != "" {
		t.Fatalf("free-text reason kept %+v", r)
	}

	delete(sources, "trn-1")
	rows = healthRowsOf(c.AcceleratorHealth(ctx, "trn-1"), agentHealthSource)
	if len(rows) != 1 || rows[0].State != string(nodehealth.StateUnknown) || rows[0].Reason != "agent-report-unavailable" {
		t.Fatalf("an agent with no sources %+v", rows)
	}
	if rows := healthRowsOf(c.AcceleratorHealth(ctx, ""), agentHealthSource); len(rows) != 0 {
		t.Fatalf("no-data rows in the fleet view %+v", rows)
	}
}

// A source of another vendor than the node's accelerators is not the node's:
// an agent built for every vendor lists them all.
func TestAcceleratorHealthAgentSourcesOfTheNodesVendor(t *testing.T) {
	c, _, _, clock := healthFixture(t)
	ctx := context.Background()
	name := c.healthSources()[0].name()
	c.health.mu.Lock()
	c.health.read = map[string]bool{name: true}
	c.health.latest = map[string]nodehealth.NodeHealth{
		name + "/gpu-1": {Node: "gpu-1", Profiles: []string{"nvidia"}},
		name + "/mi-1":  {Node: "mi-1", Profiles: []string{"amd-instinct"}},
		name + "/trn-1": {Node: "trn-1", Profiles: []string{"aws-neuron"}},
	}
	c.health.mu.Unlock()
	all := func(node string) []types.AgentSignalSource {
		return []types.AgentSignalSource{
			{Node: node, Source: "nvidia-kmsg", Available: true, ReadAt: clock.Now()},
			{Node: node, Source: "amd-kmsg", Class: types.ClassPCIe, Available: true, ReadAt: clock.Now()},
			{Node: node, Source: detect.NeuronSysfsSource, Class: types.ClassAcceleratorFault, Available: true, ReadAt: clock.Now()},
		}
	}
	c.agentSignalSources = all
	for node, want := range map[string]string{"gpu-1": "nvidia-kmsg", "mi-1": "amd-kmsg", "trn-1": detect.NeuronSysfsSource} {
		rows := healthRowsOf(c.AcceleratorHealth(ctx, node), agentHealthSource)
		if len(rows) != 1 || rows[0].Rule != want {
			t.Fatalf("%s: rows %+v, want only %s", node, rows, want)
		}
	}
}

// An available kernel source says in WHY which kernel log the agent reads;
// an older agent that sends no via reads as before.
func TestAcceleratorHealthAgentKernelSourceVia(t *testing.T) {
	for _, tc := range []struct{ via, why string }{
		{"journal", "the agent reads this source from the node's journal; a fault it reads opens an incident, and none read is not health"},
		{"kmsg", "the agent reads this source from /dev/kmsg; a fault it reads opens an incident, and none read is not health"},
		{"", "the agent reads this source; a fault it reads opens an incident, and none read is not health"},
	} {
		rows := agentHealthRows("gpu-1", []types.AgentSignalSource{{Node: "gpu-1", Source: "nvidia-kmsg", Available: true, Via: tc.via}})
		if len(rows) != 1 || rows[0].State != types.HealthRowAvailable || rows[0].Why != tc.why {
			t.Fatalf("via %q rows %+v, want why %q", tc.via, rows, tc.why)
		}
	}
	// An older agent's report has no via field at all.
	var old []types.AgentSignalSource
	if err := json.Unmarshal([]byte(`[{"node":"gpu-1","source":"amd-kmsg","class":"pcie","available":true,"read_at":"2026-11-20T00:00:00Z"}]`), &old); err != nil {
		t.Fatal(err)
	}
	if rows := agentHealthRows("gpu-1", old); len(rows) != 1 ||
		rows[0].Why != "the agent reads this source; a fault it reads opens an incident, and none read is not health" {
		t.Fatalf("older agent rows %+v", rows)
	}
}

// A node whose agent found no accelerator has one agent row instead of one
// for each source it cannot read. A node it found one on, or may have, keeps
// its rows, and a kernel log it cannot read says why.
func TestAcceleratorHealthNodeWithoutAnAccelerator(t *testing.T) {
	ctx := context.Background()
	image := "Amazon Linux 2023.12.20261112"
	c, st, _ := journalFixture(t, journalConfig(),
		platform.JournalNode{Name: "cpu", UID: "cpu-uid", OSImage: image},
		platform.JournalNode{Name: "gpu", UID: "gpu-uid", OSImage: image, Accelerator: true},
		// Its agent found AMD hardware; the Node advertises none.
		platform.JournalNode{Name: "amd", UID: "amd-uid", OSImage: image},
		// Its agent reads /dev/kmsg.
		platform.JournalNode{Name: "kmsg", UID: "kmsg-uid", OSImage: image},
		platform.JournalNode{Name: "unregistered", UID: "unregistered-uid", OSImage: image},
		// Its agent has not registered since the node was created again.
		platform.JournalNode{Name: "recreated", UID: "recreated-uid-2", OSImage: image},
	)
	now := time.Now().UTC().Truncate(time.Second)
	for name, uid := range map[string]string{"cpu": "cpu-uid", "gpu": "gpu-uid", "amd": "amd-uid", "kmsg": "kmsg-uid", "recreated": "recreated-uid-1"} {
		if err := st.UpsertNode(ctx, &types.Node{Name: name, UID: uid, Platform: "kubernetes", AgentLastSeen: now}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.UpsertAcceleratorReport(ctx, &types.AgentAcceleratorReport{
		Node: "amd", NodeUID: "amd-uid", Vendor: types.AcceleratorVendorAMD, Readiness: types.AcceleratorReadinessReady, ObservedAt: now,
		TopologySafety: types.AcceleratorTopologyVerifiedUnpartitioned, DriverVersion: "6.8.5", RuntimeVersion: "amd-smi 24.6.2",
	}); err != nil {
		t.Fatal(err)
	}
	c.reconcileJournalLabels(ctx)
	for _, node := range []string{"cpu", "gpu", "amd", "unregistered", "recreated"} {
		c.RecordAgentSignalSources(node, []types.AgentSignalSource{
			{Node: node, Source: "nvidia-kmsg", Class: types.ClassXIDApp, Reason: kernelLogUnavailable, ReadAt: now.Add(-time.Second)},
			{Node: node, Source: "amd-kmsg", Class: types.ClassPCIe, Reason: kernelLogUnavailable, ReadAt: now},
		})
	}
	c.RecordAgentSignalSources("kmsg", []types.AgentSignalSource{
		{Node: "kmsg", Source: "nvidia-kmsg", Class: types.ClassXIDApp, Available: true, Via: "kmsg", ReadAt: now},
		{Node: "kmsg", Source: "nvidia-dcgm", Class: types.ClassXIDApp, Reason: "xid-field-unavailable", ReadAt: now},
	})

	byNode := map[string][]types.AcceleratorHealthRow{}
	for _, r := range healthRowsOf(c.AcceleratorHealth(ctx, ""), agentHealthSource) {
		byNode[r.Node] = append(byNode[r.Node], r)
	}
	none := types.AcceleratorHealthRow{Node: "cpu", Source: agentHealthSource, State: types.HealthRowNoAccelerator,
		Why: "the agent found no accelerator on this node, so it reads no accelerator sources here", ReadAt: now}
	if rows := byNode["cpu"]; len(rows) != 1 || rows[0] != none {
		t.Fatalf("cpu rows %+v, want %+v", rows, none)
	}
	if rows := healthRowsOf(c.AcceleratorHealth(ctx, "cpu"), agentHealthSource); len(rows) != 1 || rows[0] != none {
		t.Fatalf("cpu rows asked by name %+v", rows)
	}
	kernelLog := `the agent cannot read the kernel log on this node: /dev/kmsg is not readable and the journal is not set up; ` +
		`see "Kernel log from the node's journal" in docs/install.md`
	for _, node := range []string{"gpu", "amd", "unregistered", "recreated"} {
		rows := byNode[node]
		if len(rows) != 2 {
			t.Fatalf("%s rows %+v", node, rows)
		}
		for _, r := range rows {
			if r.State != string(nodehealth.StateUnknown) || r.Reason != kernelLogUnavailable || r.Why != kernelLog {
				t.Errorf("%s row %+v", node, r)
			}
		}
	}
	if rows := byNode["kmsg"]; len(rows) != 2 {
		t.Fatalf("kmsg rows %+v", rows)
	}
	for _, r := range byNode["kmsg"] {
		if r.Rule == "nvidia-dcgm" && r.Why != "the agent cannot read this source" {
			t.Errorf("dcgm row %+v", r)
		}
	}
}

// The journal turned off, or a configuration from before agent_journal, does
// not bring back a row for each source on a node without an accelerator. The
// Node's resources are read on Kubernetes only: on bare metal KubeNeuron cannot
// tell that a node has no accelerator.
func TestAcceleratorHealthNodeWithoutAnAcceleratorWithoutTheJournal(t *testing.T) {
	disabled := journalConfig()
	disabled.Enabled = false
	for _, tc := range []struct {
		name   string
		cfg    *config.AgentJournal
		reason string
	}{
		{"journal disabled", disabled, JournalReasonDisabled},
		{"no agent_journal", nil, kernelLogUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			c, st, p := journalFixture(t, tc.cfg,
				platform.JournalNode{Name: "cpu", UID: "cpu-uid", OSImage: "Ubuntu 24.04"},
				platform.JournalNode{Name: "gpu", UID: "gpu-uid", OSImage: "Ubuntu 24.04", Accelerator: true, Dir: "var"},
			)
			now := time.Now().UTC().Truncate(time.Second)
			for _, node := range []string{"cpu", "gpu"} {
				if err := st.UpsertNode(ctx, &types.Node{Name: node, UID: node + "-uid", Platform: "kubernetes", AgentLastSeen: now}); err != nil {
					t.Fatal(err)
				}
			}
			c.reconcileJournalLabels(ctx)
			for _, node := range []string{"cpu", "gpu"} {
				c.RecordAgentSignalSources(node, []types.AgentSignalSource{
					{Node: node, Source: "nvidia-kmsg", Class: types.ClassXIDApp, Reason: kernelLogUnavailable, ReadAt: now},
					{Node: node, Source: "amd-kmsg", Class: types.ClassPCIe, Reason: kernelLogUnavailable, ReadAt: now},
				})
			}
			byNode := map[string][]types.AcceleratorHealthRow{}
			for _, r := range healthRowsOf(c.AcceleratorHealth(ctx, ""), agentHealthSource) {
				byNode[r.Node] = append(byNode[r.Node], r)
			}
			if rows := byNode["cpu"]; len(rows) != 1 || rows[0].State != types.HealthRowNoAccelerator {
				t.Fatalf("cpu rows %+v", rows)
			}
			if rows := byNode["gpu"]; len(rows) != 2 || rows[0].Reason != tc.reason || rows[1].Reason != tc.reason {
				t.Fatalf("gpu rows %+v, want reason %q", rows, tc.reason)
			}
			if tc.cfg == nil && (p.writes != 0 || p.dir("gpu") != "var") {
				t.Fatalf("a configuration without agent_journal changed the label: %q, %d writes", p.dir("gpu"), p.writes)
			}
		})
	}
}

func TestHealthAfterAgentReportExpires(t *testing.T) {
	c, st, _, _ := healthFixture(t)
	ctx := context.Background()
	last := time.Now().UTC().Truncate(time.Second).Add(-2 * agentReportTTL)
	if err := st.UpsertNode(ctx, &types.Node{Name: "worker", UID: "uid", Platform: "kubernetes", AgentLastSeen: last}); err != nil {
		t.Fatal(err)
	}
	rows := healthRowsOf(c.AcceleratorHealth(ctx, "worker"), agentHealthSource)
	if len(rows) != 1 || rows[0].Reason != "agent-report-stale" || !rows[0].ReadAt.Equal(last) {
		t.Fatalf("stale report: %+v", rows)
	}
}
