// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/agent/executor"
	"github.com/kubeneuron/kubeneuron/internal/agent/nvml"
	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/evidence"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// indexedAlert is an alert about GPU-a of node-a. gpu is the label with the
// index; without one the sender did not write the label.
func indexedAlert(gpu string) map[string]string {
	labels := alertLabels("GpuDoubleBitEccVolatile", "node-a", "GPU-a")
	delete(labels, "gpu")
	if gpu != "" {
		labels["gpu"] = gpu
	}
	return labels
}

func listsAt(t *testing.T, st *sqlite.Store, gpus ...types.GPUInfo) {
	t.Helper()
	if err := st.UpsertNode(context.Background(), &types.Node{Name: "node-a", AgentLastSeen: time.Now(), GPUs: gpus}); err != nil {
		t.Fatal(err)
	}
}

// An alert names its GPU by UUID; the label with the index can be missing or
// say another index. The step gets the index at which the node's own agent
// lists the GPU, and the agent, which refuses any other, runs it.
func TestStepOfAnAlertHasTheIndexThatTheAgentLists(t *testing.T) {
	for route := range alertRoutes {
		for name, tc := range map[string]struct {
			label, want string
			at          int
		}{
			"no index label":    {label: "", at: 3, want: "3"},
			"unreadable label":  {label: "nvidia0", at: 3, want: "3"},
			"another index":     {label: "1", at: 3, want: "3"},
			"the same index":    {label: "3", at: 3, want: "3"},
			"no label, index 0": {label: "", at: 0, want: "0"},
			"GPU 0, label 2":    {label: "2", at: 0, want: "0"},
		} {
			t.Run(route+"/"+name, func(t *testing.T) {
				ctx := context.Background()
				book := &playbook.Playbook{Name: "rig", Target: "gpu", Steps: []playbook.Step{{Name: "idle", Action: "agent.idle_check"}}}
				c, st, _ := executionRigBooks(t, book)
				engine, err := playbook.NewEngine(map[string]*playbook.Playbook{"rig": book},
					[]playbook.Policy{{Name: "rig", Class: types.ClassECCDBE, Playbook: "rig"}})
				if err != nil {
					t.Fatal(err)
				}
				c.SetEngine(engine)
				gpus := []types.GPUInfo{{Index: 5, UUID: "GPU-b"}, {Index: tc.at, UUID: "GPU-a"}}
				listsAt(t, st, gpus...)
				id := postAlert(t, c, st, route, indexedAlert(tc.label)).ID
				listsAt(t, st, gpus...)
				exec := executor.New(&nvml.Fake{GPUs: gpus})
				agent := &rigAgent{c: c, node: "node-a", bootID: "boot-1", answer: func(a types.Action) types.ActionResult {
					res, err := exec.Execute(ctx, a)
					if err != nil {
						return types.ActionResult{Error: err.Error()}
					}
					return *res
				}}
				agent.serve(t)
				for range 4 {
					c.reconcile(ctx)
					waitStepDone(t, c, id)
					if mustIncident(t, st, id).State == types.StateAwaitingApproval {
						approveRigStep(t, ctx, c, id)
						waitStepDone(t, c, id)
					}
				}
				agent.mu.Lock()
				defer agent.mu.Unlock()
				if len(agent.executed) != 1 {
					t.Fatalf("the agent got %d actions, want the idle check once; state %s: %s", len(agent.executed), mustIncident(t, st, id).State, dump(trail(t, st, id)))
				}
				params := agent.executed[0].Params
				if params["gpu_index"] != tc.want || params["gpu_uuid"] != "GPU-a" {
					t.Fatalf("step for GPU %s at index %s, want GPU-a at %s", params["gpu_uuid"], params["gpu_index"], tc.want)
				}
				rows := trail(t, st, id)
				if text := dump(rows); strings.Contains(text, "refusing") {
					t.Fatalf("the agent refused the step: %s", text)
				}
				if got := mustIncident(t, st, id).Target.GPUIndex; got != tc.at {
					t.Fatalf("index of the incident = %d, want %d", got, tc.at)
				}
				matched := entriesOf(rows, "alert-matched")
				if len(matched) != 1 || matched[0].Params["gpu_index"] != tc.want {
					t.Fatalf("alert-matched rows = %s, want one with index %s", dump(matched), tc.want)
				}
			})
		}
	}
}

// A UUID that the agent lists twice, or without an index, names no index: the
// incident keeps its own, the row of the match says none, and the agent
// decides.
func TestAlertForAGPUListedWithoutOneIndexKeepsItsOwn(t *testing.T) {
	for name, gpus := range map[string][]types.GPUInfo{
		"listed twice":      {{Index: 2, UUID: "GPU-a"}, {Index: 3, UUID: "GPU-a"}},
		"no index in a row": {{Index: -1, UUID: "GPU-a"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAlertFixture(t)
			id := postAlert(t, f.c, f.st, "alertmanager", indexedAlert("1")).ID
			f.node(t, func(n *types.Node) { n.GPUs = gpus })
			if inc := f.advances(t, id, 2); inc.Target.GPUIndex != 1 {
				t.Fatalf("index = %d, want the 1 of the alert", inc.Target.GPUIndex)
			}
			matched := entriesOf(trail(t, f.st, id), "alert-matched")
			if len(matched) != 1 || matched[0].Params["gpu_uuid"] != "GPU-a" {
				t.Fatalf("alert-matched rows = %s, want one for GPU-a", dump(matched))
			}
			if index, ok := matched[0].Params["gpu_index"]; ok {
				t.Fatalf("the row says index %q, and the agent's list names none", index)
			}
		})
	}
}

// When the node reports the class itself, the steps start without the check
// of the alert's GPU, so the index comes from that report, or from the
// agent's list when the report names none.
func TestNodeReportGivesAnAlertsIncidentItsIndex(t *testing.T) {
	for name, tc := range map[string]struct {
		uuid        string
		index, want int
		state       types.IncidentState
		noNode      bool
		listedAt    int
	}{
		"index of the report":      {uuid: "GPU-a", index: 4, want: 4},
		"real index 0":             {uuid: "GPU-a", index: 0, want: 0},
		"the same index":           {uuid: "GPU-a", index: 1, want: 1},
		"report without an index":  {uuid: "GPU-a", index: -1, want: 3},
		"no index in either":       {uuid: "GPU-a", index: -1, want: 1, listedAt: -1},
		"no index and no node":     {uuid: "GPU-a", index: -1, want: 1, noNode: true},
		"a step runs":              {uuid: "GPU-a", index: 4, want: 1, state: types.StateExecuting},
		"report about another GPU": {uuid: "GPU-b", index: 4, want: 1},
		"report that names no GPU": {uuid: "", index: 4, want: 1},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			_, st := newIngestTestController(t)
			if !tc.noNode {
				at := 3
				if tc.listedAt != 0 {
					at = tc.listedAt
				}
				listsAt(t, st, types.GPUInfo{Index: at, UUID: "GPU-a"})
			}
			now := time.Now()
			inc := &types.Incident{ID: "inc", Target: types.Target{Node: "node-a", GPUUUID: "GPU-a", GPUIndex: 1},
				Class: types.ClassECCDBE, State: types.StateOpen, OpenedAt: now, UpdatedAt: now, StateChangedAt: now}
			if tc.state != "" {
				inc.State = tc.state
			}
			if err := st.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			if err := st.AppendAudit(ctx, &types.AuditEntry{IncidentID: inc.ID, Time: now, Actor: "system", Action: openAction,
				Params: map[string]string{signalSourceParam: string(types.SourceAlertmanager)}}); err != nil {
				t.Fatal(err)
			}
			sig := types.Signal{Target: types.Target{Node: "node-a", GPUUUID: tc.uuid, GPUIndex: tc.index},
				Class: types.ClassECCDBE, Source: types.SourceAgentEvent, ObservedAt: now}
			if err := st.WithTx(ctx, func(tx store.Tx) error { return recordNodeConfirmation(ctx, tx, inc, sig) }); err != nil {
				t.Fatal(err)
			}
			if got := mustIncident(t, st, inc.ID).Target.GPUIndex; got != tc.want || inc.Target.GPUIndex != tc.want {
				t.Fatalf("index = %d stored and %d in memory, want %d", got, inc.Target.GPUIndex, tc.want)
			}
			// A later report changes nothing: from here on the index comes
			// from the agent's list, before each step.
			sig.Target.GPUIndex = 6
			if err := st.WithTx(ctx, func(tx store.Tx) error { return recordNodeConfirmation(ctx, tx, inc, sig) }); err != nil {
				t.Fatal(err)
			}
			if got := mustIncident(t, st, inc.ID).Target.GPUIndex; got != tc.want {
				t.Fatalf("index = %d after a second report, want %d", got, tc.want)
			}
			rows := entriesOf(trail(t, st, inc.ID), "gpu-index-updated")
			if tc.want == 1 {
				if len(rows) != 0 {
					t.Fatalf("rows of a change = %s, want none", dump(rows))
				}
				return
			}
			told := "The node's own signal names"
			if tc.index < 0 {
				told = "The agent of this node lists"
			}
			if len(rows) != 1 || rows[0].Params["gpu_uuid"] != "GPU-a" || rows[0].Params["gpu_index"] != strconv.Itoa(tc.want) ||
				rows[0].Params["previous_gpu_index"] != "1" || !strings.HasPrefix(rows[0].Result, told) || rows[0].FromState != rows[0].ToState {
				t.Fatalf("rows of a change = %s, want one from 1 to %d that starts with %q", dump(rows), tc.want, told)
			}
		})
	}
}

// A confirmation whose rows cannot be stored leaves the incident as it was,
// index and version included, and the next signal is counted from there.
func TestConfirmationThatIsNotRecordedChangesNoIndex(t *testing.T) {
	ctx := context.Background()
	f := newAlertFixture(t)
	id := postAlert(t, f.c, f.st, "alertmanager", indexedAlert("")).ID
	before := mustIncident(t, f.st, id)
	sig := types.Signal{Target: types.Target{Node: before.Target.Node, GPUUUID: before.Target.GPUUUID, GPUIndex: 4},
		Class: before.Class, Source: types.SourceAgentEvent, ObservedAt: time.Now()}
	for _, action := range []string{gpuIndexAction, evidence.ConfirmAction} {
		failed := errors.New("connection refused")
		f.c.store = &refusesRow{Store: f.st, action: action, err: failed}
		if err := f.c.ingest(ctx, sig); !errors.Is(err, failed) {
			t.Fatalf("%s: err = %v, want the error of the row", action, err)
		}
		f.c.store = f.st
		if got := mustIncident(t, f.st, id); got.Target.GPUIndex != before.Target.GPUIndex || got.Version != before.Version || got.SignalSeen != before.SignalSeen {
			t.Fatalf("%s: index %d version %d signals %d, want %d, %d and %d", action, got.Target.GPUIndex, got.Version, got.SignalSeen,
				before.Target.GPUIndex, before.Version, before.SignalSeen)
		}
	}
	if err := f.c.ingest(ctx, sig); err != nil {
		t.Fatal(err)
	}
	if got := mustIncident(t, f.st, id); got.Target.GPUIndex != 4 || got.SignalSeen != before.SignalSeen+1 {
		t.Fatalf("index %d signals %d, want 4 and %d", got.Target.GPUIndex, got.SignalSeen, before.SignalSeen+1)
	}
}

// refusesRow fails to store the audit rows of one action.
type refusesRow struct {
	store.Store
	action string
	err    error
}

func (s *refusesRow) WithTx(ctx context.Context, fn func(store.Tx) error) error {
	return s.Store.WithTx(ctx, func(tx store.Tx) error { return fn(refusesRowTx{tx, s}) })
}

type refusesRowTx struct {
	store.Tx
	s *refusesRow
}

func (tx refusesRowTx) AppendAudit(ctx context.Context, e *types.AuditEntry) error {
	if e.Action == tx.s.action {
		return tx.s.err
	}
	return tx.Tx.AppendAudit(ctx, e)
}

// The index and the row of the match are stored together or not at all.
func TestMatchThatIsNotRecordedChangesNoIndex(t *testing.T) {
	ctx := context.Background()
	f := newAlertFixture(t)
	id := postAlert(t, f.c, f.st, "alertmanager", indexedAlert("")).ID
	f.lists(t, "GPU-b", "GPU-a")
	inc := mustIncident(t, f.st, id)
	version, failed := inc.Version, errors.New("connection refused")
	f.c.store = &unreadableIncident{Store: f.st, noMatch: true, err: failed}
	if handled, err := f.c.checkAlertedGPU(ctx, inc); handled || !errors.Is(err, failed) {
		t.Fatalf("handled = %v, err = %v, want the error of the row", handled, err)
	}
	f.c.store = f.st
	if stored := mustIncident(t, f.st, id); stored.Target.GPUIndex != 0 || stored.Version != version || inc.Target.GPUIndex != 0 || inc.Version != version {
		t.Fatalf("index %d version %d stored, %d and %d in memory; want 0 and %d", stored.Target.GPUIndex, stored.Version, inc.Target.GPUIndex, inc.Version, version)
	}
	if inc := f.advances(t, id, 1); inc.Target.GPUIndex != 1 {
		t.Fatalf("index = %d on the next pass, want 1", inc.Target.GPUIndex)
	}
}

// The pass that recorded the match goes on with the incident as it is stored
// now: its next write is fenced by the version that the match left.
func TestMatchLeavesTheIncidentAsStored(t *testing.T) {
	f := newAlertFixture(t)
	id := postAlert(t, f.c, f.st, "alertmanager", indexedAlert("")).ID
	f.lists(t, "GPU-b", "GPU-a")
	inc := mustIncident(t, f.st, id)
	if handled, err := f.c.checkAlertedGPU(context.Background(), inc); handled || err != nil {
		t.Fatalf("handled = %v, err = %v, want the match", handled, err)
	}
	stored := mustIncident(t, f.st, id)
	if stored.Target.GPUIndex != 1 || inc.Target.GPUIndex != 1 || inc.Version != stored.Version || !inc.UpdatedAt.Equal(stored.UpdatedAt) {
		t.Fatalf("index %d version %d updated %s stored, %d, %d and %s in memory; want index 1 and the same of the rest",
			stored.Target.GPUIndex, stored.Version, stored.UpdatedAt, inc.Target.GPUIndex, inc.Version, inc.UpdatedAt)
	}
}

// indexRig stores an incident about GPU-a of n1 with index, and a report of
// n1's agent that came reported ago and lists gpus.
func indexRig(t *testing.T, st store.Store, index int, reported time.Duration, gpus ...types.GPUInfo) {
	t.Helper()
	ctx := context.Background()
	if err := st.UpsertNode(ctx, &types.Node{Name: "n1", AgentLastSeen: time.Now().Add(-reported), GPUs: gpus}); err != nil {
		t.Fatal(err)
	}
	inc := rigIncident()
	inc.Target.GPUUUID, inc.Target.GPUIndex = "GPU-a", index
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
}

func gpuBook(steps ...playbook.Step) *playbook.Playbook {
	return &playbook.Playbook{Name: "rig", Target: "gpu", Steps: steps}
}

// runRig reconciles, and approves what waits.
func runRig(t *testing.T, c *Controller) {
	t.Helper()
	ctx := context.Background()
	for range 6 {
		c.reconcile(ctx)
		waitStepDone(t, c, "inc-rig")
		if incidentOf(t, c, "inc-rig").State == types.StateAwaitingApproval {
			approveRigStep(t, ctx, c, "inc-rig")
			waitStepDone(t, c, "inc-rig")
		}
	}
}

// Before a step goes to the agent, the incident takes the index at which the
// agent lists the GPU now, whoever opened it and whatever it ran before.
func TestStepTakesTheIndexThatTheAgentListsNow(t *testing.T) {
	at := func(i int) []types.GPUInfo {
		return []types.GPUInfo{{Index: 5, UUID: "GPU-b"}, {Index: i, UUID: "GPU-a"}}
	}
	for name, tc := range map[string]struct {
		gpus     []types.GPUInfo
		reported time.Duration
		want     string
		row      bool
	}{
		"another index":      {gpus: at(3), want: "3", row: true},
		"real index 0":       {gpus: at(0), want: "0", row: true},
		"the same index":     {gpus: at(1), want: "1"},
		"an old report":      {gpus: at(3), reported: verifyEvidenceMaxAge + time.Minute, want: "1"},
		"not listed":         {gpus: []types.GPUInfo{{Index: 3, UUID: "GPU-b"}}, want: "1"},
		"listed twice":       {gpus: append(at(3), types.GPUInfo{Index: 4, UUID: "GPU-a"}), want: "1"},
		"listed at no index": {gpus: at(-1), want: "1"},
		"an empty list":      {want: "1"},
	} {
		t.Run(name, func(t *testing.T) {
			c, st, _ := executionRigBooks(t, gpuBook(playbook.Step{Name: "idle", Action: "agent.idle_check"}))
			indexRig(t, st, 1, tc.reported, tc.gpus...)
			agent := &rigAgent{c: c, node: "n1", bootID: "boot-1"}
			agent.serve(t)
			runRig(t, c)
			agent.mu.Lock()
			defer agent.mu.Unlock()
			if len(agent.executed) != 1 {
				t.Fatalf("the agent got %d actions, want one: %s", len(agent.executed), dump(trail(t, st, "inc-rig")))
			}
			if p := agent.executed[0].Params; p["gpu_index"] != tc.want || p["gpu_uuid"] != "GPU-a" {
				t.Fatalf("step for %s at %s, want GPU-a at %s", p["gpu_uuid"], p["gpu_index"], tc.want)
			}
			if got := strconv.Itoa(mustIncident(t, st, "inc-rig").Target.GPUIndex); got != tc.want {
				t.Fatalf("index of the incident = %s, want %s", got, tc.want)
			}
			rows := entriesOf(trail(t, st, "inc-rig"), "gpu-index-updated")
			if !tc.row {
				if len(rows) != 0 {
					t.Fatalf("rows of a change = %s, want none", dump(rows))
				}
				return
			}
			if len(rows) != 1 || rows[0].FromState != rows[0].ToState || rows[0].Params["gpu_uuid"] != "GPU-a" ||
				rows[0].Params["gpu_index"] != tc.want || rows[0].Params["previous_gpu_index"] != "1" {
				t.Fatalf("rows of a change = %s, want one from 1 to %s", dump(rows), tc.want)
			}
		})
	}
}

// The row of a changed index carries the dry-run mark of its incident,
// whether a signal of the node or the list before a step changed it.
func TestIndexRowCarriesTheDryRunMark(t *testing.T) {
	ctx := context.Background()
	for name, change := range map[string]func(*Controller, store.Store, *types.Incident) error{
		"a signal of the node": func(_ *Controller, st store.Store, inc *types.Incident) error {
			sig := types.Signal{Target: types.Target{Node: "n1", GPUUUID: "GPU-a", GPUIndex: 3}, Source: types.SourceAgentEvent}
			return st.WithTx(ctx, func(tx store.Tx) error { return takeSignalGPUIndex(ctx, tx, inc, sig) })
		},
		"the list before a step": func(c *Controller, _ store.Store, inc *types.Incident) error {
			return c.refreshGPUIndex(ctx, inc)
		},
	} {
		for _, dryRun := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, dry run %v", name, dryRun), func(t *testing.T) {
				c, st, _ := executionRigBooks(t, gpuBook(playbook.Step{Name: "idle", Action: "agent.idle_check"}))
				if err := st.UpsertNode(ctx, &types.Node{Name: "n1", AgentLastSeen: time.Now(), GPUs: []types.GPUInfo{{Index: 3, UUID: "GPU-a"}}}); err != nil {
					t.Fatal(err)
				}
				inc := rigIncident()
				inc.Target.GPUUUID, inc.Target.GPUIndex, inc.DryRun = "GPU-a", 1, dryRun
				if err := st.CreateIncident(ctx, inc); err != nil {
					t.Fatal(err)
				}
				if err := change(c, st, inc); err != nil {
					t.Fatal(err)
				}
				rows := entriesOf(trail(t, st, inc.ID), "gpu-index-updated")
				if len(rows) != 1 || rows[0].DryRun != dryRun {
					t.Fatalf("rows of a change = %s, want one with dry run %v", dump(rows), dryRun)
				}
			})
		}
	}
}

// A report that comes while a step runs changes nothing of that step; the
// next one takes the index from it.
func TestReportDuringAStepGivesTheNextStepItsIndex(t *testing.T) {
	c, st, _ := executionRigBooks(t, gpuBook(playbook.Step{Name: "first", Action: "agent.idle_check"}, playbook.Step{Name: "second", Action: "agent.idle_check"}))
	indexRig(t, st, 1, 0, types.GPUInfo{Index: 1, UUID: "GPU-a"})
	agent := &rigAgent{c: c, node: "n1", bootID: "boot-1"}
	var during []int
	agent.took = func(types.Action) {
		if len(during) == 0 {
			if err := st.UpsertNode(context.Background(), &types.Node{Name: "n1", AgentLastSeen: time.Now(), GPUs: []types.GPUInfo{{Index: 0, UUID: "GPU-a"}}}); err != nil {
				t.Error(err)
			}
			c.reconcile(context.Background())
		}
		inc, err := st.GetIncident(context.Background(), "inc-rig")
		if err != nil {
			t.Error(err)
			return
		}
		during = append(during, inc.Target.GPUIndex)
	}
	agent.serve(t)
	runRig(t, c)
	agent.mu.Lock()
	defer agent.mu.Unlock()
	if len(agent.executed) != 2 || agent.executed[0].Params["gpu_index"] != "1" || agent.executed[1].Params["gpu_index"] != "0" {
		t.Fatalf("the agent got %+v, want the first step at 1 and the second at 0", agent.executed)
	}
	if during[0] != 1 {
		t.Fatalf("index = %d while the first step ran, want 1", during[0])
	}
}

// The two steps for the vendor stack are platform steps, and each has a part
// that the agent runs on the GPU.
func TestAcceleratorStackStepsTakeTheListedIndex(t *testing.T) {
	ctx := context.Background()
	c, st, _ := executionRigBooks(t, gpuBook(playbook.Step{Name: "quiesce", Action: "platform.quiesce_accelerator_stack"},
		playbook.Step{Name: "restore", Action: "platform.restore_accelerator_stack"}))
	profile := testNVIDIAResetProfile()
	if err := c.SetAcceleratorRuntimeProfiles([]config.AcceleratorRuntimeProfile{profile}); err != nil {
		t.Fatal(err)
	}
	c.platform = &stackPlatform{}
	lists := func(index int) {
		if err := st.UpsertNode(ctx, &types.Node{Name: "node-a", UID: "node-uid-a", Labels: profile.NodeSelector, AgentLastSeen: time.Now(),
			GPUs: []types.GPUInfo{{Index: index, UUID: "GPU-a"}}}); err != nil {
			t.Error(err)
		}
	}
	lists(3)
	report := readyNVIDIAResetReport(time.Now().UTC(), profile.ProfileDigest)
	if err := st.UpsertAcceleratorReport(ctx, &report); err != nil {
		t.Fatal(err)
	}
	inc := rigIncident()
	inc.Target = types.Target{Node: "node-a", GPUUUID: "GPU-a", GPUIndex: 1}
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	agent := &rigAgent{c: c, node: "node-a", bootID: "boot-1", took: func(types.Action) { lists(4) }}
	agent.serve(t)
	runRig(t, c)
	agent.mu.Lock()
	defer agent.mu.Unlock()
	var got []string
	for _, a := range agent.executed {
		got = append(got, string(a.Type)+" at "+a.Params["gpu_index"])
	}
	if want := []string{"quiesce_accelerator_host at 3", "restore_accelerator_host at 4"}; !slices.Equal(got, want) {
		t.Fatalf("the agent got %q, want %q: %s", got, want, dump(trail(t, st, "inc-rig")))
	}
}

// A step that a restarted controller resumes keeps the action it was queued
// with, and the incident the index, until the next step.
func TestResumedStepKeepsItsIndex(t *testing.T) {
	book := gpuBook(playbook.Step{Name: "first", Action: "agent.idle_check"}, playbook.Step{Name: "second", Action: "agent.idle_check"})
	onEachStore(t, book, recoverymode.Approval, func(t *testing.T, f *resumeFixture) {
		ctx := context.Background()
		if _, err := f.db.ExecContext(ctx, `UPDATE incidents SET gpu_uuid='GPU-a', gpu_index=1`); err != nil {
			t.Fatal(err)
		}
		lists := func(index int) {
			if err := f.st.UpsertNode(ctx, &types.Node{Name: "n1", AgentLastSeen: time.Now(), GPUs: []types.GPUInfo{{Index: index, UUID: "GPU-a"}}}); err != nil {
				t.Fatal(err)
			}
		}
		lists(1)
		c1, _ := f.controller()
		inc := f.startThenDie(c1, true, func(inc *types.Incident) { f.queued(inc) })
		lists(3)
		c2, _ := f.controller()
		agent := &rigAgent{c: c2, node: "n1", bootID: "boot-1"}
		agent.serve(t)
		runRig(t, c2)
		agent.mu.Lock()
		defer agent.mu.Unlock()
		if len(agent.executed) != 2 || agent.executed[0].ID != actionID(inc) ||
			agent.executed[0].Params["gpu_index"] != "1" || agent.executed[1].Params["gpu_index"] != "3" {
			t.Fatalf("the agent got %+v, want the queued action at 1 and the second step at 3", agent.executed)
		}
		if n := len(f.entries("resume")); n != 1 {
			t.Fatalf("%d resume rows, want one", n)
		}
	})
}

// The index and its row are stored together; a list or a write that fails
// starts no step, and the incident keeps its index for the next pass.
func TestIndexThatIsNotRecordedStartsNoStep(t *testing.T) {
	failed := errors.New("connection refused")
	for name, broken := range map[string]unreadableIncident{
		"the row is not written": {noIndex: true, err: failed},
		"the node is not read":   {node: "n1", err: failed},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			c, st, _ := executionRigBooks(t, gpuBook(playbook.Step{Name: "idle", Action: "agent.idle_check"}))
			indexRig(t, st, 1, 0, types.GPUInfo{Index: 3, UUID: "GPU-a"})
			inc := mustIncident(t, st, "inc-rig")
			version := inc.Version
			broken.Store = st
			c.store = &broken
			if err := c.refreshGPUIndex(ctx, inc); !errors.Is(err, failed) {
				t.Fatalf("err = %v, want the store's", err)
			}
			if inc.Target.GPUIndex != 1 || inc.Version != version {
				t.Fatalf("index %d version %d in memory, want 1 and %d", inc.Target.GPUIndex, inc.Version, version)
			}
			if got := mustIncident(t, st, "inc-rig"); got.Target.GPUIndex != 1 || got.Version != version || got.State != types.StateEvaluating {
				t.Fatalf("stored: index %d version %d state %s, want 1, %d and EVALUATING", got.Target.GPUIndex, got.Version, got.State, version)
			}
			c.reconcile(ctx)
			if incidentOf(t, c, "inc-rig").State == types.StateAwaitingApproval {
				approveRigStep(t, ctx, c, "inc-rig")
			}
			c.reconcile(ctx)
			trail, err := st.AuditTrail(ctx, "inc-rig")
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range trail {
				if e.ToState == types.StateExecuting {
					t.Fatalf("a step started: %+v", e)
				}
			}
		})
	}
}

// A step that runs is never given another index.
func TestRunningIncidentKeepsItsIndex(t *testing.T) {
	c, st, _ := executionRigBooks(t, gpuBook(playbook.Step{Name: "idle", Action: "agent.idle_check"}))
	indexRig(t, st, 1, 0, types.GPUInfo{Index: 3, UUID: "GPU-a"})
	inc := mustIncident(t, st, "inc-rig")
	inc.State = types.StateExecuting
	if err := c.refreshGPUIndex(context.Background(), inc); err != nil || inc.Target.GPUIndex != 1 {
		t.Fatalf("index = %d, err = %v, want 1", inc.Target.GPUIndex, err)
	}
}

type resetCounter struct {
	*nvml.Fake
	resets int
}

func (d *resetCounter) ResetGPU(ctx context.Context, index int) error {
	d.resets++
	return d.Fake.ResetGPU(ctx, index)
}

// The controller sends a reset with the index of the last report. When the
// GPUs are numbered again after that report, the agent refuses the reset as
// before; when they are not, it runs.
func TestResetIsRefusedWhenTheGPUMovedAfterTheReport(t *testing.T) {
	for name, tc := range map[string]struct {
		live, resets int
	}{"moved after the report": {live: 4}, "where the report says": {live: 3, resets: 1}} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			t.Setenv("KUBENEURON_DESTRUCTIVE_LAB", "1")
			c, st, _ := executionRigBooks(t, gpuBook(playbook.Step{Name: "reset", Action: "agent.gpu_reset"}))
			profile := testNVIDIAResetProfile()
			if err := c.SetAcceleratorRuntimeProfiles([]config.AcceleratorRuntimeProfile{profile}); err != nil {
				t.Fatal(err)
			}
			c.platform = wholeDeviceTopologyPlatform()
			if err := st.UpsertNode(ctx, &types.Node{Name: "node-a", UID: "node-uid-a", Labels: profile.NodeSelector, AgentLastSeen: time.Now(),
				GPUs: []types.GPUInfo{{Index: 3, UUID: "GPU-a"}}}); err != nil {
				t.Fatal(err)
			}
			report := readyNVIDIAResetReport(time.Now().UTC(), profile.ProfileDigest)
			if err := st.UpsertAcceleratorReport(ctx, &report); err != nil {
				t.Fatal(err)
			}
			inc := rigIncident()
			inc.Target = types.Target{Node: "node-a", GPUUUID: "GPU-a", GPUIndex: 1}
			if err := st.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			driver := &resetCounter{Fake: &nvml.Fake{GPUs: []types.GPUInfo{{Index: tc.live, UUID: "GPU-a"}, {Index: 7 - tc.live, UUID: "GPU-b"}}}}
			exec := executor.NewWithOptions(driver, executor.Options{EnableDestructiveActions: true})
			var refusals []string
			agent := &rigAgent{c: c, node: "node-a", bootID: "boot-1", answer: func(a types.Action) types.ActionResult {
				res, err := exec.Execute(ctx, a)
				if err != nil {
					refusals = append(refusals, err.Error())
					return types.ActionResult{Error: err.Error()}
				}
				return *res
			}}
			agent.serve(t)
			runRig(t, c)
			agent.mu.Lock()
			defer agent.mu.Unlock()
			if len(agent.executed) != 1 || agent.executed[0].Type != types.ActionGPUReset || agent.executed[0].Params["gpu_index"] != "3" {
				t.Fatalf("the agent got %+v, want one reset at 3: %s", agent.executed, dump(trail(t, st, "inc-rig")))
			}
			if driver.resets != tc.resets {
				t.Fatalf("%d resets, want %d; refusals %q", driver.resets, tc.resets, refusals)
			}
			if tc.resets == 0 && (len(refusals) != 1 || !strings.Contains(refusals[0], "GPU-a is now at index 4 but the request targets index 3; topology changed under the incident")) {
				t.Fatalf("refusals = %q, want the one about the changed topology", refusals)
			}
		})
	}
}
