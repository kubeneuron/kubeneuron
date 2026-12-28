// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/detect"
	"github.com/kubeneuron/kubeneuron/internal/evidence"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func TestMatchAlert(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	const before = "2026-12-01T11:59:00Z"
	incident := func(change func(*types.Incident)) *types.Incident {
		inc := &types.Incident{Target: types.Target{Node: "node-a", GPUUUID: "GPU-a"}, RepairNodeUID: "uid-a"}
		if change != nil {
			change(inc)
		}
		return inc
	}
	node := func(change func(*types.Node)) *types.Node {
		n := &types.Node{Name: "node-a", UID: "uid-a", AgentLastSeen: now.Add(-10 * time.Second),
			GPUs: []types.GPUInfo{{Index: 0, UUID: "GPU-b"}, {Index: 1, UUID: "GPU-a"}}}
		if change != nil {
			change(n)
		}
		return n
	}
	seen := func(at time.Time) *types.Node {
		return node(func(n *types.Node) { n.AgentLastSeen = at })
	}
	for name, tc := range map[string]struct {
		inc    *types.Incident
		node   *types.Node
		before string
		want   alertMatch
	}{
		"listed":                    {incident(nil), node(nil), before, alertMatched},
		"first report of the agent": {incident(nil), node(nil), noAgentReport, alertMatched},
		"no node UID recorded": {incident(func(i *types.Incident) { i.RepairNodeUID = "" }),
			node(nil), before, alertMatched},
		"not listed": {incident(func(i *types.Incident) { i.Target.GPUUUID = "GPU-c" }),
			node(nil), before, alertGPUNotListed},
		"empty list": {incident(nil), node(func(n *types.Node) { n.GPUs = nil }), before, alertNoGPUListed},
		"alert without a UUID": {incident(func(i *types.Incident) { i.Target.GPUUUID = "" }),
			node(nil), before, alertNamesNoGPU},
		"alert without a UUID and no node": {incident(func(i *types.Incident) { i.Target.GPUUUID = "" }),
			nil, before, alertNamesNoGPU},
		"no report to differ from": {incident(nil), node(nil), "", alertNoReport},
		"the report from before":   {incident(nil), node(nil), reportIdentity(node(nil)), alertNoReport},
		"the report from before in another zone": {incident(nil),
			seen(now.Add(-10 * time.Second).In(time.FixedZone("x", 7200))), reportIdentity(node(nil)), alertNoReport},
		"one nanosecond apart": {incident(nil), seen(now.Add(-10*time.Second + 1)), reportIdentity(node(nil)), alertMatched},
		"at the age limit":     {incident(nil), seen(now.Add(-verifyEvidenceMaxAge)), before, alertMatched},
		"older than the limit": {incident(nil), seen(now.Add(-verifyEvidenceMaxAge - 1)), before, alertNoReport},
		"from the future":      {incident(nil), seen(now.Add(1)), before, alertNoReport},
		"no report ever":       {incident(nil), seen(time.Time{}), before, alertNoReport},
		"listed twice": {incident(nil), node(func(n *types.Node) {
			n.GPUs = append(n.GPUs, types.GPUInfo{Index: 2, UUID: "GPU-a"})
		}), before, alertMatched},
		"no node":             {incident(nil), nil, before, alertNoReport},
		"deleted node":        {incident(nil), node(func(n *types.Node) { n.DeletedAt = &now }), before, alertNoReport},
		"another Node object": {incident(nil), node(func(n *types.Node) { n.UID = "uid-new" }), before, alertNoReport},
		"another Node object than the cloud's": {incident(func(i *types.Incident) {
			i.RepairNodeUID, i.CloudIdentity = "", &cloud.NodeIdentity{NodeUID: "uid-old"}
		}), node(nil), before, alertNoReport},
	} {
		t.Run(name, func(t *testing.T) {
			if got := matchAlert(tc.inc, tc.node, tc.before, now); got != tc.want {
				t.Fatalf("matchAlert = %d, want %d", got, tc.want)
			}
		})
	}
}

// dcgm-exporter puts the UUID of the parent GPU into the samples of a MIG
// device, and the agent lists the parent. The labels are those of samples in
// the exporter's public issues, with the names of hosts and workloads left out.
func TestAlertAboutAMIGDeviceNamesTheListedGPU(t *testing.T) {
	now := time.Now()
	for name, labels := range map[string]map[string]string{
		"1g.11gb": {"gpu": "0", "UUID": "GPU-153bdcb7-df30-40e2-3f2c-379902ba72fa", "pci_bus_id": "00000000:00:06.0",
			"device": "nvidia0", "modelName": "NVIDIA H100 NVL", "GPU_I_PROFILE": "1g.11gb", "GPU_I_ID": "7"},
		"7g.79gb": {"gpu": "0", "UUID": "GPU-06357e72-c3ee-614b-775f-a89e18e8cc08",
			"device": "nvidia0", "GPU_I_PROFILE": "7g.79gb", "GPU_I_ID": "0"},
	} {
		t.Run(name, func(t *testing.T) {
			uuid := labels["UUID"]
			labels["alertname"], labels["Hostname"] = "GpuDoubleBitEccVolatile", "node-a"
			sig, ok := detect.SignalFromAlert(detect.Alert{Status: "firing", Labels: labels, StartsAt: now})
			if !ok {
				t.Fatal("the alert makes no signal")
			}
			node := &types.Node{Name: "node-a", AgentLastSeen: now, GPUs: []types.GPUInfo{{UUID: uuid}}}
			if got := matchAlert(&types.Incident{Target: sig.Target}, node, noAgentReport, now); got != alertMatched {
				t.Fatalf("matchAlert = %d for target %+v, want a match", got, sig.Target)
			}
		})
	}
}

// The source of an incident comes from its first row. v1.0.0-rc.1 and
// v1.0.0-rc.2 wrote the evidence of the signal and nothing else.
func TestReadAlertRecord(t *testing.T) {
	open := func(params map[string]string) *types.AuditEntry {
		return &types.AuditEntry{Action: "open", Actor: "system", FromState: types.StateOpen, ToState: types.StateOpen, Params: params}
	}
	row := func(action string, state types.IncidentState, params map[string]string) *types.AuditEntry {
		return &types.AuditEntry{Action: action, Actor: "system", FromState: state, ToState: state, Params: params}
	}
	hold := func(state types.IncidentState, before string) *types.AuditEntry {
		return row("recovery-held", state, map[string]string{"held_for": "alert-node-report", "agent_report_before": before})
	}
	// A step of a playbook can have the name of one of these actions.
	step := func(name string, params map[string]string) *types.AuditEntry {
		return &types.AuditEntry{Action: name, Actor: "system", FromState: types.StateEvaluating, ToState: types.StateAwaitingApproval, Params: params}
	}
	alert := map[string]string{"alertname": "GpuDoubleBitEccVolatile", "summary": "s", "description": "d", "runbook_url": "u"}
	held := map[string]string{"held_for": "alert-node-report", "agent_report_before": "r2"}
	for name, tc := range map[string]struct {
		trail     []*types.AuditEntry
		alertOnly bool
		ran       bool
		before    string
		held      bool
		holds     bool
	}{
		"rc alert":              {trail: []*types.AuditEntry{open(alert)}, alertOnly: true},
		"rc alert name only":    {trail: []*types.AuditEntry{open(map[string]string{"alertname": "X"})}, alertOnly: true},
		"rc no evidence":        {trail: []*types.AuditEntry{open(nil)}, alertOnly: true},
		"rc XID":                {trail: []*types.AuditEntry{open(map[string]string{"xid": "79"})}},
		"rc agent fault":        {trail: []*types.AuditEntry{open(map[string]string{"evidence": "x"})}},
		"rc cloud notice":       {trail: []*types.AuditEntry{open(map[string]string{"kind": "spot", "source": "aws"})}},
		"rc manual":             {trail: []*types.AuditEntry{open(map[string]string{"actor": "alice", "trigger": "manual"})}},
		"alert":                 {trail: []*types.AuditEntry{open(map[string]string{"signal_source": "alertmanager", "agent_report_before": "r1"})}, alertOnly: true, before: "r1"},
		"agent":                 {trail: []*types.AuditEntry{open(map[string]string{"signal_source": "agent-event"})}},
		"agent with alert name": {trail: []*types.AuditEntry{open(map[string]string{"signal_source": "agent-event", "alertname": "X"})}},
		"node health":           {trail: []*types.AuditEntry{open(map[string]string{"signal_source": "node-health"})}},
		"manual":                {trail: []*types.AuditEntry{open(map[string]string{"signal_source": "manual"})}},
		"step named open": {trail: []*types.AuditEntry{step("open", map[string]string{"xid": "79"}), open(alert)},
			alertOnly: true},
		"step named alert-matched": {trail: []*types.AuditEntry{open(alert), step("alert-matched", nil)}, alertOnly: true},
		"step named node-confirmed": {trail: []*types.AuditEntry{open(alert), step(evidence.ConfirmAction, nil)},
			alertOnly: true},
		"step named recovery-held": {trail: []*types.AuditEntry{open(alert), step("recovery-held", held)}, alertOnly: true},
		"another action's hold":    {trail: []*types.AuditEntry{open(alert), row("evaluate", types.StateOpen, held)}, alertOnly: true},
		"no open row":              {trail: []*types.AuditEntry{row("evaluate", types.StateOpen, nil)}},
		"empty trail":              {},
		"nil entry":                {trail: []*types.AuditEntry{nil, open(alert)}, alertOnly: true},
		"second open row":          {trail: []*types.AuditEntry{open(map[string]string{"xid": "79"}), open(alert)}},
		"matched":                  {trail: []*types.AuditEntry{open(alert), row("alert-matched", types.StateOpen, nil)}},
		"node confirmed":           {trail: []*types.AuditEntry{open(alert), row(evidence.ConfirmAction, types.StateOpen, nil)}},
		"older alert held": {trail: []*types.AuditEntry{open(alert), hold(types.StateEvaluating, "r2")},
			alertOnly: true, before: "r2", held: true, holds: true},
		"held in two states": {trail: []*types.AuditEntry{open(map[string]string{"signal_source": "alertmanager", "agent_report_before": "r1"}),
			hold(types.StateOpen, "r1"), hold(types.StateEvaluating, "r9")},
			alertOnly: true, before: "r1", held: true, holds: true},
		"held before a change of state": {trail: []*types.AuditEntry{open(alert), hold(types.StateOpen, "r2"),
			{Action: "evaluate", Actor: "system", FromState: types.StateOpen, ToState: types.StateEvaluating}},
			alertOnly: true, before: "r2", held: true},
		"held before an approval": {trail: []*types.AuditEntry{open(alert), hold(types.StateAwaitingApproval, "r2"),
			row("approval-approved", types.StateAwaitingApproval, nil)}, alertOnly: true, before: "r2", held: true},
		"held before another hold": {trail: []*types.AuditEntry{open(alert), hold(types.StateEvaluating, "r2"),
			row("recovery-held", types.StateEvaluating, map[string]string{"until": "x"})}, alertOnly: true, before: "r2", held: true},
		"another hold": {trail: []*types.AuditEntry{open(alert), row("recovery-held", types.StateOpen, map[string]string{"until": "x"})},
			alertOnly: true},
		"ran a step": {trail: []*types.AuditEntry{open(alert),
			{Action: "start", FromState: types.StateEvaluating, ToState: types.StateExecuting}}, alertOnly: true, ran: true},
		"left a step": {trail: []*types.AuditEntry{open(alert),
			{Action: "advance", FromState: types.StateExecuting, ToState: types.StateEvaluating}}, alertOnly: true, ran: true},
	} {
		t.Run(name, func(t *testing.T) {
			got := readAlertRecord(tc.trail)
			if got.alertOnly != tc.alertOnly || got.ran != tc.ran || got.before != tc.before || got.holds != tc.holds {
				t.Fatalf("record = %+v, want alertOnly %v, ran %v, before %q, holds %v", got, tc.alertOnly, tc.ran, tc.before, tc.holds)
			}
			if (got.held != nil) != tc.held {
				t.Fatalf("held = %v, want one only with a hold row of this check", got.held)
			}
			if got.held != nil && got.held.Params["agent_report_before"] != tc.before {
				t.Fatalf("held = %v, want the first hold row", got.held.Params)
			}
		})
	}
}

// A match says the agent lists the GPU. The alert is still the only report
// of the fault until the node reports it too.
func TestNodeConfirmationAfterAlertMatch(t *testing.T) {
	onEachStore(t, diagBook, "", func(t *testing.T, f *resumeFixture) {
		ctx := t.Context()
		c, _ := f.controller()
		inc := rigIncident()
		inc.ID = "matched"
		sig := signal(inc.Class, "n2", "GPU-n2")
		inc.Target = sig.Target
		if err := f.st.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
		appendRows(t, c, inc, openRow(inc, types.SourceAlertmanager))
		node := &types.Node{Name: sig.Target.Node, GPUs: []types.GPUInfo{{UUID: sig.Target.GPUUUID}}}
		if err := c.recordAlertMatch(ctx, inc, node); err != nil {
			t.Fatal(err)
		}
		count := func(action string) int {
			t.Helper()
			rows, err := f.st.AuditTrail(ctx, inc.ID)
			if err != nil {
				t.Fatal(err)
			}
			return len(entriesOf(rows, action))
		}
		if n := count(alertMatchedAction); n != 1 {
			t.Fatalf("got %d alert-matched rows, want one", n)
		}

		for report := 1; report <= 2; report++ {
			err := f.st.WithTx(ctx, func(tx store.Tx) error {
				onlyAlert, err := onlyAlertReported(ctx, tx, inc)
				if err != nil {
					return err
				}
				if onlyAlert != (report == 1) {
					t.Errorf("before report %d: onlyAlertReported = %t", report, onlyAlert)
				}
				return recordNodeConfirmation(ctx, tx, inc, sig)
			})
			if err != nil {
				t.Fatal(err)
			}
			if n := count(evidence.ConfirmAction); n != 1 {
				t.Fatalf("after report %d: got %d node-confirmed rows, want one", report, n)
			}
		}
	})
}

// The open row says which source opened the incident, and for an alert which
// report of the agent was the last one then.
func TestOpenRowNamesTheSourceAndTheLastReport(t *testing.T) {
	ctx := context.Background()
	f := newAlertFixture(t)
	before, err := f.st.GetNode(ctx, "node-a")
	if err != nil {
		t.Fatal(err)
	}
	alert := postAlert(t, f.c, f.st, "alertmanager", alertLabels("GpuDoubleBitEccVolatile", "node-a", "GPU-a"))
	params := trail(t, f.st, alert.ID)[0].Params
	if params["signal_source"] != "alertmanager" || params["alertname"] != "GpuDoubleBitEccVolatile" ||
		params["agent_report_before"] != before.AgentLastSeen.UTC().Format(time.RFC3339Nano) {
		t.Fatalf("open row of the alert = %v", params)
	}

	g := newAlertFixture(t)
	sig := signal(types.ClassECCDBE, "node-a", "GPU-a")
	sig.Evidence["agent_report_before"] = "from outside"
	if err := g.c.ingest(ctx, sig); err != nil {
		t.Fatal(err)
	}
	params = trail(t, g.st, openedIncident(t, g.st, "node-a").ID)[0].Params
	if _, has := params["agent_report_before"]; has || params["signal_source"] != string(types.SourceAgentEvent) || params["xid"] != "79" {
		t.Fatalf("open row of the agent's report = %v", params)
	}
	if _, changed := sig.Evidence["signal_source"]; changed {
		t.Fatal("the evidence of the signal was changed")
	}
}

// heldSince backdates the wait of an incident: it writes the row the
// controller writes when the wait begins.
func (f *resetlessFixture) heldSince(t *testing.T, id string, ago time.Duration) {
	t.Helper()
	inc := mustIncident(t, f.st, id)
	at := time.Now().Add(-ago)
	if err := f.st.AppendAudit(context.Background(), &types.AuditEntry{
		IncidentID: id, Time: at, FromState: inc.State, ToState: inc.State, Actor: "system", Action: "recovery-held",
		Params: map[string]string{"held_for": "alert-node-report", "until": rfc3339(at.Add(alertReportWait)),
			"agent_report_before": trail(t, f.st, id)[0].Params["agent_report_before"]},
		Result: "held",
	}); err != nil {
		t.Fatal(err)
	}
}

func (f *resetlessFixture) alert(t *testing.T, uuid string) string {
	t.Helper()
	return postAlert(t, f.c, f.st, "alertmanager", alertLabels("GpuDoubleBitEccVolatile", "node-a", uuid)).ID
}

func (f *resetlessFixture) requireUntouched(t *testing.T) {
	t.Helper()
	if cordons, drains := f.platform.count("cordon "), f.platform.count("drain "); cordons != 0 || drains != 0 {
		t.Fatalf("%d cordons and %d drains, want none", cordons, drains)
	}
}

func (f *resetlessFixture) requireStarted(t *testing.T, inc *types.Incident) {
	t.Helper()
	if inc.State != types.StateAwaitingApproval || f.platform.count("cordon ") != 1 {
		t.Fatalf("state = %s with %d cordons, want one cordon and the drain waiting for approval: %s",
			inc.State, f.platform.count("cordon "), dump(trail(t, f.st, inc.ID)))
	}
}

func (f *resetlessFixture) requireHandedOver(t *testing.T, inc *types.Incident, cause, text string) {
	t.Helper()
	f.requireUntouched(t)
	rows := trail(t, f.st, inc.ID)
	last := rows[len(rows)-1]
	if inc.State != types.StateNeedsHuman || last.Action != "quarantine" || last.Params["cause"] != cause || !strings.Contains(last.Result, text) {
		t.Fatalf("state = %s, last row = %s %v %q, want cause %s and %q", inc.State, last.Action, last.Params, last.Result, cause, text)
	}
	for _, want := range []string{"Only a metric alert reported this fault", "This incident did not cordon the node and repaired nothing.", "resolve"} {
		if !strings.Contains(last.Result, want) {
			t.Fatalf("handover %q does not say %q", last.Result, want)
		}
	}
}

// The incident waits for a report that is not the one from before it opened,
// records the wait once, and starts the ladder when that report lists the GPU.
func TestAlertWaitsForTheNextAgentReport(t *testing.T) {
	f := newAlertFixture(t)
	id := f.alert(t, "GPU-a")
	started := time.Now()
	inc := f.advances(t, id, 3)
	f.requireUntouched(t)
	if inc.State != types.StateOpen {
		t.Fatalf("state = %s, want the incident to wait in OPEN", inc.State)
	}
	holds := entriesOf(trail(t, f.st, id), "recovery-held")
	if len(holds) != 1 {
		t.Fatalf("%d hold rows after three passes, want one", len(holds))
	}
	until, err := time.Parse(time.RFC3339, holds[0].Params["until"])
	if err != nil || until.Before(started.Add(5*time.Minute-2*time.Second)) || until.After(time.Now().Add(5*time.Minute)) {
		t.Fatalf("until = %q (%v), want five minutes from now", holds[0].Params["until"], err)
	}
	want := "playbook " + inc.Playbook + " held: only a metric alert reported this fault, and KubeNeuron waits for the next report of the agent on node node-a to check that it lists the GPU the alert names. " +
		"If a report lists the GPU, this hold ends; if a report does not list it, KubeNeuron hands this incident to a person. " +
		"If KubeNeuron still has no current report after " + holds[0].Params["until"] + ", it hands this incident to a person."
	if holds[0].Result != want {
		t.Fatalf("hold row = %q, want %q", holds[0].Result, want)
	}

	f.lists(t, "GPU-b", "GPU-a")
	inc = f.advances(t, id, 4)
	f.requireStarted(t, inc)
	matched := entriesOf(trail(t, f.st, id), "alert-matched")
	if len(matched) != 1 || matched[0].Params["gpu_uuid"] != "GPU-a" {
		t.Fatalf("%d alert-matched rows, want one that names the GPU", len(matched))
	}
}

func TestAlertWithoutAConfirmingReportGoesToAPerson(t *testing.T) {
	for name, tc := range map[string]struct {
		uuid        string
		prepare     func(t *testing.T, f *resetlessFixture, id string)
		cause, text string
	}{
		"no report in the wait": {"GPU-a", func(t *testing.T, f *resetlessFixture, id string) { f.heldSince(t, id, 6*time.Minute) },
			"no_agent_report", "has no current report from the agent of node node-a"},
		"no agent ever": {"GPU-a", func(t *testing.T, f *resetlessFixture, id string) {
			f.node(t, func(n *types.Node) { n.AgentLastSeen = time.Time{} })
			f.heldSince(t, id, 6*time.Minute)
		}, "no_agent_report", "the agent may not be running"},
		"empty list": {"GPU-a", func(t *testing.T, f *resetlessFixture, _ string) { f.lists(t) },
			"agent_lists_no_gpu", "lists no GPU at all"},
		"no UUID": {"", func(*testing.T, *resetlessFixture, string) {},
			"alert_names_no_gpu", "the alert names no GPU"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAlertFixture(t)
			id := f.alert(t, tc.uuid)
			tc.prepare(t, f, id)
			f.requireHandedOver(t, f.advances(t, id, 3), tc.cause, tc.text)
			// A report that lists the GPU now does not take it back.
			f.lists(t, "GPU-a")
			f.requireHandedOver(t, f.advances(t, id, 3), tc.cause, tc.text)
			if n := len(entriesOf(trail(t, f.st, id), "quarantine")); n != 1 {
				t.Fatalf("handed over %d times", n)
			}
		})
	}
}

// The texts are commands to copy: the node and the class are quoted for a
// shell, and every text puts the resolve before the manual signal.
func TestHandoverTextsOfTheAlertCheck(t *testing.T) {
	const (
		tail  = " This incident did not cordon the node and repaired nothing. "
		again = "While the alert still fires, its next delivery then normally opens a new incident, which is checked in the same way. " +
			"After you resolve this incident you can also run kubeneuronctl remediate 'node a' --class 'my class' --gpu-uuid <uuid>, with a UUID that kubeneuronctl nodes gpus 'node a' prints; " +
			"an incident that this opens is not checked in this way. To resolve this incident, run kubeneuronctl resolve inc-1"
	)
	inc := &types.Incident{ID: "inc-1", Class: "my class", Target: types.Target{Node: "node a", GPUUUID: "GPU-a"}}
	for match, want := range map[alertMatch]string{
		alertGPUNotListed: "Only a metric alert reported this fault, for GPU GPU-a, and the agent of node node a does not list that GPU. The alert may come from another machine with the same node name, or the GPU may have dropped out or been replaced." + tail +
			"Compare the GPU with the GPUs in the machine itself, and check at the sender which machine the alert names. If the fault is on this node, resolve this incident first. " + again,
		alertNoGPUListed: "Only a metric alert reported this fault, for GPU GPU-a, and the agent of node node a lists no GPU at all. The alert may come from another machine with the same node name, or the agent cannot read the GPUs of the node." + tail +
			"Compare the GPU with the GPUs in the machine itself, check the log of the agent, and check at the sender which machine the alert names. If the fault is on this node, get the agent to list its GPUs, then resolve this incident. " + again,
		alertNoReport: "Only a metric alert reported this fault, for GPU GPU-a, and KubeNeuron has no current report from the agent of node node a that it can check the GPU against. The alert may come from another machine with the same node name, or the agent may not be running." + tail +
			"Check the agent Pod on the node, compare the GPU with the GPUs in the machine itself, and check at the sender which machine the alert names. If the fault is on this node, get the agent to report again, then resolve this incident. " + again,
		alertNamesNoGPU: "Only a metric alert reported this fault, and the alert names no GPU, so KubeNeuron cannot check with the agent that it is about node node a. The alert may come from another machine with the same node name." + tail +
			"Check at the sender which machine the alert names and why it names no GPU: on such an alert alone KubeNeuron starts no step. If the fault is on this node, resolve this incident first, then run kubeneuronctl remediate 'node a' --class 'my class' --gpu-uuid <uuid>, with a UUID that kubeneuronctl nodes gpus 'node a' prints; an incident that this opens is not checked in this way. To resolve this incident, run kubeneuronctl resolve inc-1",
	} {
		if got := alertMatchHandover(inc, match).message(); got != want {
			t.Errorf("text of %v:\n got %s\nwant %s", match, got, want)
		}
	}
}

// What the texts say about a manual signal: for the GPU of the alert it opens
// an incident only after the handed-over one is resolved, and that incident
// starts without the check.
func TestManualSignalAfterTheAlertCheck(t *testing.T) {
	f := newAlertFixture(t)
	id := f.alert(t, "GPU-a")
	f.lists(t)
	inc := f.advances(t, id, 3)
	f.requireHandedOver(t, inc, "agent_lists_no_gpu", "lists no GPU at all")
	manual := signal(inc.Class, "node-a", "GPU-a")
	manual.Source = types.SourceManual
	send := func() []*types.Incident {
		t.Helper()
		if err := f.c.ingest(t.Context(), manual); err != nil {
			t.Fatal(err)
		}
		all, err := f.st.ListIncidents(t.Context(), store.IncidentFilter{})
		if err != nil {
			t.Fatal(err)
		}
		return slices.DeleteFunc(all, func(i *types.Incident) bool { return i.State.Terminal() })
	}
	if open := send(); len(open) != 1 || open[0].ID != id || open[0].State != types.StateNeedsHuman {
		t.Fatalf("%d open incidents, want only the one that was handed over", len(open))
	}
	if err := f.c.ResolveIncident(t.Context(), id, "token:alice", "checked by hand"); err != nil {
		t.Fatal(err)
	}
	open := send()
	if len(open) != 1 || open[0].ID == id {
		t.Fatalf("%d open incidents, want a new one", len(open))
	}
	f.requireStarted(t, f.advances(t, open[0].ID, 4))
}

// The end of the wait counts from its first row, also in a new process.
func TestAlertWaitContinuesInANewController(t *testing.T) {
	f := newAlertFixture(t)
	id := f.alert(t, "GPU-a")
	f.heldSince(t, id, 4*time.Minute)
	restart := func() {
		c := New(f.st, f.st, nil, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 4}), nil, f.platform, nil, f.notifier,
			slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err := c.InstallRuntimeConfig(shippedConfig(t, "")); err != nil {
			t.Fatal(err)
		}
		f.c = c
	}
	restart()
	if inc := f.advances(t, id, 2); inc.State != types.StateOpen {
		t.Fatalf("state = %s after four of five minutes, want the wait to go on", inc.State)
	}
	if n := len(entriesOf(trail(t, f.st, id), "recovery-held")); n != 1 {
		t.Fatalf("%d hold rows, want no second one after a restart", n)
	}
	restart()
	f.lists(t, "GPU-a")
	f.requireStarted(t, f.advances(t, id, 4))
}

// A report of the fault by the node itself is enough, whenever it joins.
func TestNodeReportStandsInForTheAlertCheck(t *testing.T) {
	join := func(t *testing.T, f *resetlessFixture) {
		t.Helper()
		if err := f.c.ingest(context.Background(), signal(types.ClassECCDBE, "node-a", "GPU-a")); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("before the check", func(t *testing.T) {
		f := newAlertFixture(t)
		id := f.alert(t, "GPU-a")
		join(t, f)
		f.requireStarted(t, f.advances(t, id, 4))
		if n := len(entriesOf(trail(t, f.st, id), "recovery-held")); n != 0 {
			t.Fatalf("%d hold rows, want none", n)
		}
	})
	t.Run("during the wait", func(t *testing.T) {
		f := newAlertFixture(t)
		id := f.alert(t, "GPU-a")
		f.advances(t, id, 2)
		f.requireUntouched(t)
		join(t, f)
		f.requireStarted(t, f.advances(t, id, 4))
	})
	t.Run("evidence on several nodes", func(t *testing.T) {
		f := newAlertFixture(t)
		id := f.alert(t, "GPU-a")
		// The evidence says more than one node reports the fault, so the
		// location is not the alert's alone.
		raw, err := json.Marshal(types.IncidentEvidence{ObservedAt: time.Now(),
			Location: types.LocationEvidence{Location: types.LocationShared, Rule: "shared: 2 nodes", Group: "g"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.st.AppendAudit(context.Background(), &types.AuditEntry{IncidentID: id, Time: time.Now(),
			FromState: types.StateOpen, ToState: types.StateOpen, Actor: "system", Action: evidence.AuditAction,
			Params: map[string]string{"incident_evidence": string(raw)}}); err != nil {
			t.Fatal(err)
		}
		join(t, f)
		join(t, f)
		if n := len(entriesOf(trail(t, f.st, id), evidence.ConfirmAction)); n != 1 {
			t.Fatalf("%d confirmations of the node, want one", n)
		}
		f.requireStarted(t, f.advances(t, id, 4))
	})
	t.Run("a person's trigger is not a report", func(t *testing.T) {
		f := newAlertFixture(t)
		id := f.alert(t, "GPU-elsewhere")
		sig := signal(types.ClassECCDBE, "node-a", "GPU-elsewhere")
		sig.Source, sig.Evidence = types.SourceManual, map[string]string{"actor": "alice", "trigger": "manual"}
		if err := f.c.ingest(context.Background(), sig); err != nil {
			t.Fatal(err)
		}
		f.lists(t, "GPU-a")
		f.requireHandedOver(t, f.advances(t, id, 3), "agent_does_not_list_gpu", "does not list that GPU")
	})
}

// An incident that the agent reported needs no alert check, also with a GPU
// the agent does not list any more.
func TestAgentIncidentStartsWithoutTheAlertCheck(t *testing.T) {
	f := newAlertFixture(t)
	for range 2 {
		if err := f.c.ingest(context.Background(), signal(types.ClassECCDBE, "node-a", "GPU-gone")); err != nil {
			t.Fatal(err)
		}
	}
	inc := f.advances(t, openedIncident(t, f.st, "node-a").ID, 4)
	if f.platform.count("cordon ") != 1 {
		t.Fatalf("state = %s with no cordon: %s", inc.State, dump(trail(t, f.st, inc.ID)))
	}
	if n := len(entriesOf(trail(t, f.st, inc.ID), evidence.ConfirmAction)); n != 0 {
		t.Fatalf("%d confirmations of an incident that the agent opened, want none", n)
	}
}

// An alert name of the administrator's own goes through the same check.
func TestCustomAlertMappingIsChecked(t *testing.T) {
	catalog, err := detect.NewCatalog([]config.SignalOverride{{Name: "mine", AlertName: "MyGpuAlert", Class: types.ClassECCDBE, Severity: types.SeverityCritical}})
	if err != nil {
		t.Fatal(err)
	}
	for uuid, cause := range map[string]string{"GPU-a": "", "GPU-elsewhere": "agent_does_not_list_gpu", "": "alert_names_no_gpu"} {
		t.Run("uuid="+uuid, func(t *testing.T) {
			f := newAlertFixture(t)
			f.c.SetSignalCatalog(catalog)
			id := postAlert(t, f.c, f.st, "alertmanager", alertLabels("MyGpuAlert", "node-a", uuid)).ID
			f.lists(t, "GPU-a")
			inc := f.advances(t, id, 4)
			if cause == "" {
				f.requireStarted(t, inc)
				return
			}
			f.requireHandedOver(t, inc, cause, "")
		})
	}
}

// operatorsHolds are the holds that a person puts on one node.
var operatorsHolds = map[string]func(t *testing.T, f *resetlessFixture, on bool){
	"node pause": func(t *testing.T, f *resetlessFixture, on bool) { setNodePaused(t, f.st, "node-a", on) },
	"window": func(_ *testing.T, f *resetlessFixture, on bool) {
		var windows []config.MaintenanceWindow
		if on {
			windows = []config.MaintenanceWindow{{Name: "w", StartsAt: time.Now().Add(-time.Hour), EndsAt: time.Now().Add(time.Hour)}}
		}
		f.c.SetMaintenanceWindows(windows)
	},
}

// A paused node and a maintenance window hold the incident as before; the
// check runs when they end. A pause of the whole fleet does not skip it.
func TestAlertCheckRunsAfterAnOperatorsHold(t *testing.T) {
	ctx := context.Background()
	for name, hold := range operatorsHolds {
		t.Run(name, func(t *testing.T) {
			f := newAlertFixture(t)
			hold(t, f, true)
			id := f.alert(t, "GPU-elsewhere")
			if inc := f.advances(t, id, 3); inc.State != types.StateEvaluating {
				t.Fatalf("state = %s, want the hold in EVALUATING", inc.State)
			}
			for _, e := range entriesOf(trail(t, f.st, id), "recovery-held") {
				if e.Params["held_for"] != "" {
					t.Fatalf("the alert check ran during the hold: %v", e.Params)
				}
			}
			f.lists(t, "GPU-a")
			hold(t, f, false)
			f.requireHandedOver(t, f.advances(t, id, 3), "agent_does_not_list_gpu", "does not list that GPU")
		})
	}
	t.Run("fleet pause", func(t *testing.T) {
		f := newAlertFixture(t)
		if err := f.c.gate.RestoreAndPersist(ctx, f.st, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
			t.Fatal(err)
		}
		if err := f.c.SetPaused(ctx, true, "alice"); err != nil {
			t.Fatal(err)
		}
		id := f.alert(t, "GPU-elsewhere")
		f.lists(t, "GPU-a")
		f.requireHandedOver(t, f.advances(t, id, 3), "agent_does_not_list_gpu", "does not list that GPU")
	})
}

// An incident that was only observed is checked when it is about to act.
func TestObservedAlertIsCheckedWhenItIsPromoted(t *testing.T) {
	for uuid, listed := range map[string]bool{"GPU-a": true, "GPU-elsewhere": false} {
		t.Run(uuid, func(t *testing.T) {
			f := newResetlessFixture(t, map[string]*playbook.Playbook{})
			f.readyReport(t)
			f.lists(t, "GPU-a")
			id := f.alert(t, uuid) // no policy yet
			if inc := f.advances(t, id, 2); inc.State != types.StateObserving {
				t.Fatalf("state = %s, want OBSERVING without a policy", inc.State)
			}
			books, policies := shippedPolicies(t, "")
			for i := range policies {
				if policies[i].Class == types.ClassECCDBE {
					policies[i].Params = map[string]string{"threshold": "1"}
				}
			}
			engine, err := playbook.NewEngine(books, policies)
			if err != nil {
				t.Fatal(err)
			}
			rc := shippedConfig(t, "")
			rc.Engine = engine
			if err := f.c.InstallRuntimeConfig(rc); err != nil {
				t.Fatal(err)
			}
			f.lists(t, "GPU-a")
			inc := f.advances(t, id, 5)
			if listed {
				f.requireStarted(t, inc)
				return
			}
			f.requireHandedOver(t, inc, "agent_does_not_list_gpu", "does not list that GPU")
		})
	}
}

// Waiting is not reopening: the passes of one wait do not add up to flapping.
func TestWaitingForTheAgentIsNotFlapping(t *testing.T) {
	f := newAlertFixture(t)
	f.c.flap = safety.NewFlapDetector(1, time.Hour)
	id := f.alert(t, "GPU-a")
	target := mustIncident(t, f.st, id).Target
	f.c.flap.RecordResolved(target, types.ClassECCDBE)
	f.advances(t, id, 5)
	if inc := mustIncident(t, f.st, id); inc.State != types.StateOpen {
		t.Fatalf("state = %s, want the wait in OPEN", inc.State)
	}
}

// DryRun decides as an executing mode does.
func TestDryRunShowsTheAlertCheck(t *testing.T) {
	f := newAlertFixture(t)
	if err := f.c.InstallRuntimeConfig(shippedConfig(t, recoverymode.DryRun)); err != nil {
		t.Fatal(err)
	}
	id := f.alert(t, "GPU-elsewhere")
	f.lists(t, "GPU-a")
	inc := f.advances(t, id, 4)
	if !inc.DryRun {
		t.Fatal("the incident is not a dry run")
	}
	f.requireHandedOver(t, inc, "agent_does_not_list_gpu", "does not list that GPU")
}

// An alert that nothing on its node confirms does not count toward the share
// of unhealthy nodes that stops an Automatic policy. Counting it writes
// nothing into the trail of the other incident.
func TestUnconfirmedAlertsDoNotTripTheBreaker(t *testing.T) {
	for name, tc := range map[string]struct{ listed, paused bool }{
		"waits for a report":       {},
		"confirmed":                {listed: true},
		"confirmed, node on pause": {listed: true, paused: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			c, st, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
			for _, node := range []string{"n2", "n3"} {
				agentReports(t, st, node, "GPU-other")
				if err := c.ingest(ctx, alertSignal(types.ClassFellOffBus, node)); err != nil {
					t.Fatal(err)
				}
				if tc.listed {
					agentReports(t, st, node, "GPU-"+node)
				}
				if tc.paused {
					setNodePaused(t, st, node, true)
				}
			}
			id := openOn(t, c, "n1")
			inc := step(t, c, st, id, 200)
			if tripped := strings.Contains(parkReason(t, st, id), "circuit breaker"); tripped != tc.listed {
				t.Fatalf("breaker tripped: %v in %s, want %v: %s", tripped, inc.State, tc.listed, parkReason(t, st, id))
			}
			for _, node := range []string{"n2", "n3"} {
				other := openedIncident(t, st, node)
				if !tc.listed && other.State != types.StateOpen || tc.paused && other.State != types.StateEvaluating {
					t.Fatalf("incident on %s is in %s, so this case tests nothing", node, other.State)
				}
				if n := len(entriesOf(trail(t, st, other.ID), "alert-matched")); tc.paused && n != 0 {
					t.Fatalf("the breaker wrote %d rows into the trail of the incident on %s", n, node)
				}
			}
		})
	}
}

// alertTaintFixture is node-a under the shipped policies with the mark on.
func alertTaintFixture(t *testing.T) (*Controller, func(change func(*types.Node)), func(alert, uuid string) string, *taintPlatform) {
	t.Helper()
	ctx := context.Background()
	c, st, p := taintFixture(t, DegradedTaintPolicy{})
	rc := shippedConfig(t, "")
	rc.DegradedTaint = DegradedTaintPolicy{Enabled: true, Effect: "NoSchedule"}
	if err := c.InstallRuntimeConfig(rc); err != nil {
		t.Fatal(err)
	}
	node := func(change func(*types.Node)) {
		t.Helper()
		n := &types.Node{Name: "node-a", UID: "uid-node-a", AgentLastSeen: time.Now(), GPUs: []types.GPUInfo{{UUID: "GPU-node-a"}}}
		if change != nil {
			change(n)
		}
		if err := st.UpsertNode(ctx, n); err != nil {
			t.Fatal(err)
		}
		if n.DeletedAt != nil {
			if err := st.MarkAgentNodeDeleted(ctx, n.Name, n.UID, *n.DeletedAt); err != nil {
				t.Fatal(err)
			}
		}
	}
	node(nil)
	post := func(alert, uuid string) string {
		t.Helper()
		return postAlert(t, c, st, "alertmanager", alertLabels(alert, "node-a", uuid)).ID
	}
	return c, node, post, p
}

func advanceStored(t *testing.T, c *Controller, id string) *types.Incident {
	t.Helper()
	inc, err := c.store.GetIncident(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.advance(context.Background(), inc); err != nil {
		t.Fatal(err)
	}
	if inc, err = c.store.GetIncident(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	return inc
}

// An alert that the agent is down agrees with a node whose agent does not
// report, and with no other. An alert about the exporter names no GPU.
func TestAgentAndExporterAlertsMarkOnlyAConfirmedNode(t *testing.T) {
	silent := func(n *types.Node) { n.AgentLastSeen = time.Now().Add(-verifyEvidenceMaxAge - time.Minute) }
	for name, tc := range map[string]struct {
		alert string
		node  func(*types.Node)
		want  bool
	}{
		"agent silent":              {"KubeNeuronAgentDown", silent, true},
		"agent never reported":      {"KubeNeuronAgentDown", func(n *types.Node) { n.AgentLastSeen = time.Time{} }, true},
		"agent reports":             {"KubeNeuronAgentDown", nil, false},
		"agent silent, node gone":   {"KubeNeuronAgentDown", func(n *types.Node) { silent(n); at := time.Now(); n.DeletedAt = &at }, false},
		"exporter, agent reports":   {"GpuExporterDown", nil, false},
		"exporter and agent silent": {"GpuExporterDown", silent, false},
	} {
		t.Run(name, func(t *testing.T) {
			c, node, post, p := alertTaintFixture(t)
			id := post(tc.alert, "")
			node(tc.node)
			advanceStored(t, c, id)
			if _, marked := p.marked("node-a"); marked != tc.want {
				t.Fatalf("marked = %v by the incident, want %v", marked, tc.want)
			}
			if err := p.RemoveDegradedTaint(context.Background(), "node-a"); err != nil {
				t.Fatal(err)
			}
			c.reconcileDegradedTaints(context.Background())
			if _, marked := p.marked("node-a"); marked != tc.want {
				t.Fatalf("marked = %v by the janitor, want %v", marked, tc.want)
			}
		})
	}
}

// The janitor leaves a mark that is there while an incident is open, also
// when nothing confirms the alert: an earlier release may have placed it.
func TestJanitorKeepsAnExistingMarkOfAnUnconfirmedAlert(t *testing.T) {
	ctx := context.Background()
	c, node, post, p := alertTaintFixture(t)
	id := post("GpuTempCritical", "GPU-elsewhere")
	node(nil)
	advanceStored(t, c, id)
	if err := p.ApplyDegradedTaint(ctx, "node-a", "x", "NoSchedule"); err != nil {
		t.Fatal(err)
	}
	c.reconcileDegradedTaints(ctx)
	if _, marked := p.marked("node-a"); !marked {
		t.Fatal("the janitor removed the mark of an open incident")
	}
}

// One node can have an alert that nothing confirms and an incident that the
// agent reported: the second marks the node.
func TestJanitorMarksForTheConfirmedIncident(t *testing.T) {
	ctx := context.Background()
	alert := alertSignal(types.ClassFellOffBus, "node-a")
	alert.Target.GPUUUID = "GPU-elsewhere"
	reported := signal(types.ClassECCDBE, "node-a", "GPU-node-a")
	for name, signals := range map[string][]types.Signal{
		"alert first": {alert, reported}, "report first": {reported, alert},
	} {
		t.Run(name, func(t *testing.T) {
			c, node, _, p := alertTaintFixture(t)
			for _, sig := range signals {
				if err := c.ingest(ctx, sig); err != nil {
					t.Fatal(err)
				}
			}
			node(nil)
			c.reconcileDegradedTaints(ctx)
			if _, marked := p.marked("node-a"); !marked {
				t.Fatal("the node is not marked for the incident its agent reported")
			}
			if got := p.value("node-a"); got != "ecc-dbe" {
				t.Fatalf("the mark names %q, want the class the agent reported", got)
			}
		})
	}
}

// The node's own report of the class marks the node also when the agent does
// not list the GPU, but not once a person has the incident.
func TestNodeReportMarksForTheAlertIncident(t *testing.T) {
	ctx := context.Background()
	for name, source := range map[string]types.SignalSource{
		"agent": types.SourceAgentEvent, "health profile": types.SourceNodeHealth,
	} {
		for when, handedOver := range map[string]bool{"open": false, "with a person": true} {
			t.Run(name+", "+when, func(t *testing.T) {
				c, node, post, p := alertTaintFixture(t)
				id := post("GpuDoubleBitEccVolatile", "GPU-elsewhere")
				if handedOver {
					node(nil)
					if inc := advanceStored(t, c, id); inc.State != types.StateNeedsHuman {
						t.Fatalf("state = %s, want a person", inc.State)
					}
				}
				c.reconcileDegradedTaints(ctx)
				if _, marked := p.marked("node-a"); marked {
					t.Fatal("the alert alone marked the node")
				}
				sig := signal(types.ClassECCDBE, "node-a", "GPU-elsewhere")
				sig.Source = source
				if err := c.ingest(ctx, sig); err != nil {
					t.Fatal(err)
				}
				if all, err := c.store.ListIncidents(ctx, store.IncidentFilter{}); err != nil || len(all) != 1 {
					t.Fatalf("%d incidents, err %v, want the alert's own", len(all), err)
				}
				c.reconcileDegradedTaints(ctx)
				if _, marked := p.marked("node-a"); marked == handedOver {
					t.Fatalf("marked = %v after the node's report", marked)
				}
			})
		}
	}
}

// An incident with a person places no mark, whatever a later report lists.
func TestHandedOverAlertPlacesNoMark(t *testing.T) {
	ctx := context.Background()
	c, node, post, p := alertTaintFixture(t)
	id := post("GpuDoubleBitEccVolatile", "GPU-elsewhere")
	node(nil)
	if inc := advanceStored(t, c, id); inc.State != types.StateNeedsHuman {
		t.Fatalf("state = %s, want a person", inc.State)
	}
	node(func(n *types.Node) { n.GPUs = append(n.GPUs, types.GPUInfo{Index: 1, UUID: "GPU-elsewhere"}) })
	c.reconcileDegradedTaints(ctx)
	if _, marked := p.marked("node-a"); marked {
		t.Fatal("the janitor marked the node for an incident that a person has")
	}
}

// unreadableIncident fails to read the trail of one incident or one node, or
// to write any audit row, that of a match or that of a new index.
type unreadableIncident struct {
	*sqlite.Store
	incident, node    string
	readOnly, noMatch bool
	noIndex           bool
	err               error
}

func (s *unreadableIncident) AppendAudit(ctx context.Context, e *types.AuditEntry) error {
	if s.refuses(e) {
		return s.err
	}
	return s.Store.AppendAudit(ctx, e)
}

func (s *unreadableIncident) WithTx(ctx context.Context, fn func(store.Tx) error) error {
	return s.Store.WithTx(ctx, func(tx store.Tx) error { return fn(unwritableTx{tx, s}) })
}

type unwritableTx struct {
	store.Tx
	s *unreadableIncident
}

func (tx unwritableTx) AppendAudit(ctx context.Context, e *types.AuditEntry) error {
	if tx.s.refuses(e) {
		return tx.s.err
	}
	return tx.Tx.AppendAudit(ctx, e)
}

func (s *unreadableIncident) refuses(e *types.AuditEntry) bool {
	return s.readOnly || s.noMatch && e.Action == "alert-matched" || s.noIndex && e.Action == gpuIndexAction
}

func (s *unreadableIncident) DecisionTrail(ctx context.Context, id string) ([]*types.AuditEntry, error) {
	if id == s.incident {
		return nil, s.err
	}
	return s.Store.DecisionTrail(ctx, id)
}

func (s *unreadableIncident) AuditMatches(ctx context.Context, id string, f store.AuditFilter) ([]*types.AuditEntry, error) {
	if id == s.incident {
		return nil, s.err
	}
	return s.Store.AuditMatches(ctx, id, f)
}

func (s *unreadableIncident) GetNode(ctx context.Context, name string) (*types.Node, error) {
	if name == s.node {
		return nil, s.err
	}
	return s.Store.GetNode(ctx, name)
}

// What cannot be read is not an answer: no step starts, no mark is placed and
// the incident stays where it is, for the next pass.
func TestAlertCheckWithoutTheStoreDecidesNothing(t *testing.T) {
	ctx := context.Background()
	unreadable := errors.New("connection refused")
	for _, what := range []string{"trail", "node"} {
		t.Run(what, func(t *testing.T) {
			f := newAlertFixture(t)
			id := f.alert(t, "GPU-a")
			f.lists(t, "GPU-a")
			inc := mustIncident(t, f.st, id)
			broken := &unreadableIncident{Store: f.st, err: unreadable}
			if what == "trail" {
				broken.incident = id
			} else {
				broken.node = "node-a"
			}
			f.c.store = broken
			if handled, err := f.c.checkAlertedGPU(ctx, inc); !handled || !errors.Is(err, unreadable) {
				t.Fatalf("handled = %v, err = %v, want the pass to end with the error", handled, err)
			}
			if ok, err := f.c.alertCorroborated(ctx, inc); ok || !errors.Is(err, unreadable) {
				t.Fatalf("corroborated = %v, err = %v, want no answer", ok, err)
			}
			if f.c.placesDegradedTaint(ctx, inc) {
				t.Fatal("the incident may mark the node")
			}
			f.c.store = f.st
			f.requireUntouched(t)
			if got := mustIncident(t, f.st, id); got.State != types.StateOpen {
				t.Fatalf("state = %s, want OPEN", got.State)
			}
			f.requireStarted(t, f.advances(t, id, 4))
		})
	}
	t.Run("the match cannot be recorded", func(t *testing.T) {
		f := newAlertFixture(t)
		id := f.alert(t, "GPU-a")
		f.lists(t, "GPU-a")
		f.c.store = &unreadableIncident{Store: f.st, readOnly: true, err: unreadable}
		if f.c.placesDegradedTaint(ctx, mustIncident(t, f.st, id)) {
			t.Fatal("the incident may mark the node without a record of the match")
		}
	})
	t.Run("the store has no such node", func(t *testing.T) {
		f := newAlertFixture(t)
		id := f.alert(t, "GPU-a")
		f.c.store = &unreadableIncident{Store: f.st, node: "node-a", err: store.ErrNotFound}
		handled, err := f.c.checkAlertedGPU(ctx, mustIncident(t, f.st, id))
		if n := len(entriesOf(trail(t, f.st, id), "recovery-held")); !handled || err != nil || n != 1 {
			t.Fatalf("handled = %v, err = %v with %d hold rows, want the wait for a report", handled, err, n)
		}
	})
	t.Run("another incident under an Automatic policy", func(t *testing.T) {
		c, st, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
		agentReports(t, st, "n2", "GPU-n2")
		if err := c.ingest(ctx, alertSignal(types.ClassFellOffBus, "n2")); err != nil {
			t.Fatal(err)
		}
		id := openOn(t, c, "n1")
		c.store = &unreadableIncident{Store: st, incident: openedIncident(t, st, "n2").ID, err: unreadable}
		inc := step(t, c, st, id, 50)
		if n := len(startsOf(trail(t, st, id), "drain")); n != 0 {
			t.Fatalf("state = %s, the drain started without the count of unhealthy nodes", inc.State)
		}
		if got := parkReason(t, st, id); !strings.Contains(got, "open incidents cannot be read") {
			t.Fatalf("trail = %q, want the hold to say what cannot be read", got)
		}
	})
}

func startsOf(entries []*types.AuditEntry, step string) []*types.AuditEntry {
	var out []*types.AuditEntry
	for _, e := range entriesOf(entries, step) {
		if e.ToState == types.StateExecuting {
			out = append(out, e)
		}
	}
	return out
}

// An incident that ran a step before this check existed keeps its course,
// also when it is back at the first step of a playbook.
func TestIncidentThatRanAStepIsNotCheckedAgain(t *testing.T) {
	ctx := context.Background()
	f := newAlertFixture(t)
	id := f.alert(t, "GPU-elsewhere")
	for _, e := range []types.AuditEntry{
		{FromState: types.StateEvaluating, ToState: types.StateExecuting},
		{FromState: types.StateExecuting, ToState: types.StateEvaluating},
	} {
		e.IncidentID, e.Time, e.Actor, e.Action = id, time.Now(), "system", "cordon"
		if err := f.st.AppendAudit(ctx, &e); err != nil {
			t.Fatal(err)
		}
	}
	f.lists(t, "GPU-a")
	inc := mustIncident(t, f.st, id)
	if handled, err := f.c.checkAlertedGPU(ctx, inc); handled || err != nil {
		t.Fatalf("handled = %v, err = %v, want the incident to go on", handled, err)
	}
	if ok, err := f.c.countsAsUnhealthy(ctx, inc); !ok || err != nil {
		t.Fatalf("corroborated = %v, err = %v, want the incident to count", ok, err)
	}
}

// The wait is one wait: a pause of the node in the middle neither starts it
// again nor changes the report it began with. It counts as a held playbook.
func TestAlertWaitGoesOnAfterAPause(t *testing.T) {
	f := newAlertFixture(t)
	id := f.alert(t, "GPU-a")
	f.heldSince(t, id, 3*time.Minute)
	setNodePaused(t, f.st, "node-a", true)
	if inc := f.advances(t, id, 2); inc.State != types.StateEvaluating {
		t.Fatalf("state = %s, want the pause in EVALUATING", inc.State)
	}
	setNodePaused(t, f.st, "node-a", false)
	deferred := snapshotDeferrals()
	f.advances(t, id, 2)
	assertDeferred(t, deferred, metrics.DeferAlertNodeReport)
	var holds []*types.AuditEntry
	for _, e := range entriesOf(trail(t, f.st, id), "recovery-held") {
		if e.Params["held_for"] == "alert-node-report" {
			holds = append(holds, e)
		}
	}
	if len(holds) != 2 || holds[1].ToState != types.StateEvaluating {
		t.Fatalf("%d hold rows, want one for each state", len(holds))
	}
	for _, param := range []string{"until", "agent_report_before"} {
		if holds[0].Params[param] == "" || holds[0].Params[param] != holds[1].Params[param] {
			t.Fatalf("%s = %q, then %q, want the same", param, holds[0].Params[param], holds[1].Params[param])
		}
	}
	f.lists(t, "GPU-a")
	f.requireStarted(t, f.advances(t, id, 4))
}

// The open row of an earlier release does not name the agent's last report.
// The wait then begins with the report that is stored at the first check.
func TestAlertOfAnEarlierReleaseWaitsForAReport(t *testing.T) {
	ctx := context.Background()
	f := newAlertFixture(t)
	inc := &types.Incident{ID: "older", Class: types.ClassECCDBE, State: types.StateOpen, OpenedAt: time.Now().Add(-time.Hour),
		Target: types.Target{Node: "node-a", GPUUUID: "GPU-a"}}
	if err := f.st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	if err := f.st.AppendAudit(ctx, &types.AuditEntry{IncidentID: inc.ID, Time: inc.OpenedAt, FromState: types.StateOpen,
		ToState: types.StateOpen, Actor: "system", Action: "open", Params: map[string]string{"alertname": "GpuDoubleBitEccVolatile"}}); err != nil {
		t.Fatal(err)
	}
	node, err := f.st.GetNode(ctx, "node-a")
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if handled, err := f.c.checkAlertedGPU(ctx, inc); !handled || err != nil {
			t.Fatalf("handled = %v, err = %v, want the wait", handled, err)
		}
	}
	holds := entriesOf(trail(t, f.st, inc.ID), "recovery-held")
	if len(holds) != 1 || holds[0].Params["agent_report_before"] != node.AgentLastSeen.UTC().Format(time.RFC3339Nano) {
		t.Fatalf("hold rows = %s, want one with the stored report", dump(trail(t, f.st, inc.ID)))
	}
	f.lists(t, "GPU-a")
	if handled, err := f.c.checkAlertedGPU(ctx, inc); handled || err != nil {
		t.Fatalf("handled = %v, err = %v, want the ladder to start after the next report", handled, err)
	}
}

// v1.0.0-rc.1 and v1.0.0-rc.2 moved an incident past a recycle that did not
// apply. Such an incident stands behind the first step and has run none, so
// the check comes before its next step too.
func TestAlertPastASkippedRecycleIsChecked(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		uuid     string
		reported bool
		state    types.IncidentState
		cause    string
		matched  bool
	}{
		"another machine's GPU": {uuid: "GPU-elsewhere", reported: true, state: types.StateNeedsHuman, cause: "agent_does_not_list_gpu"},
		"no new report":         {uuid: "GPU-n1", state: types.StateEvaluating},
		// The next step is a replacement, which no policy starts for an alert alone.
		"listed GPU": {uuid: "GPU-n1", reported: true, state: types.StateAwaitingApproval, matched: true},
	} {
		t.Run(name, func(t *testing.T) {
			c, st, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
			c.SetEngine(ladderEngine(t, recoverymode.Automatic, recoverymode.RemoveFirst, false, &playbook.Playbook{Name: "cloud", Target: "node",
				Steps: []playbook.Step{
					{Name: "recycle", Action: "platform.recycle_node", Approval: "required"},
					{Name: "replace", Action: "platform.replace_node", Approval: "required"},
				}}))
			cloudNodes := &autoCloudPlatform{}
			c.platform = cloudNodes
			ref, err := cloudNodes.CloudNode(ctx, "n1")
			if err != nil {
				t.Fatal(err)
			}
			agentReports(t, st, "n1", "GPU-n1")
			at := time.Now().Add(-10 * time.Minute)
			inc := &types.Incident{ID: "older", Class: types.ClassFellOffBus, Vendor: types.AcceleratorVendorNVIDIA, State: types.StateEvaluating,
				Playbook: "cloud", StepIndex: 1, Target: types.Target{Node: "n1", GPUUUID: tc.uuid}, CloudIdentity: &ref.Identity,
				OpenedAt: at, UpdatedAt: at, StateChangedAt: at}
			if err := st.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			for _, row := range []*types.AuditEntry{
				{FromState: types.StateOpen, ToState: types.StateOpen, Action: "open", Params: map[string]string{"alertname": "GpuFellOffBus"}},
				{FromState: types.StateOpen, ToState: types.StateEvaluating, Action: "evaluate"},
				{FromState: types.StateEvaluating, ToState: types.StateEvaluating, Action: "recycle-skipped"},
			} {
				row.IncidentID, row.Time, row.Actor = inc.ID, at, "system"
				if err := st.AppendAudit(ctx, row); err != nil {
					t.Fatal(err)
				}
			}
			got := step(t, c, st, inc.ID, 2)
			if hold := types.CurrentHold(trail(t, st, inc.ID)); got.State != types.StateEvaluating || hold == nil || hold.Params["held_for"] != "alert-node-report" {
				t.Fatalf("state = %s, hold = %v, want the wait for a report%s", got.State, hold, dump(trail(t, st, inc.ID)))
			}
			if tc.reported {
				agentReports(t, st, "n1", "GPU-n1")
			}
			got = step(t, c, st, inc.ID, 20)
			entries := trail(t, st, inc.ID)
			matched := slices.ContainsFunc(entries, func(e *types.AuditEntry) bool { return e.Action == "alert-matched" })
			if matched != tc.matched {
				t.Fatalf("the alert matched: %v, want %v%s", matched, tc.matched, dump(entries))
			}
			if last := entries[len(entries)-1]; got.State != tc.state || last.Params["cause"] != tc.cause {
				t.Fatalf("state = %s, last row = %s %v, want %s and cause %q", got.State, last.Action, last.Params, tc.state, tc.cause)
			}
		})
	}
}

// earlierAlert stores an incident as v1.0.0-rc.1 and v1.0.0-rc.2 left an
// observed one: its open row does not name the agent's last report.
func earlierAlert(t *testing.T, st store.Store, node, uuid string) *types.Incident {
	t.Helper()
	inc := &types.Incident{ID: "older-" + node, Class: types.ClassFellOffBus, State: types.StateObserving, OpenedAt: time.Now().Add(-time.Hour),
		StateChangedAt: time.Now(), LastSignalAt: time.Now(), Target: types.Target{Node: node, GPUUUID: uuid}}
	if err := st.CreateIncident(context.Background(), inc); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendAudit(context.Background(), &types.AuditEntry{IncidentID: inc.ID, Time: inc.OpenedAt, FromState: types.StateOpen,
		ToState: types.StateOpen, Actor: "system", Action: "open", Params: map[string]string{"alertname": "GpuFellOffBus"}}); err != nil {
		t.Fatal(err)
	}
	return inc
}

// An alert incident of an earlier release that is only observed marks its
// node after the first report that is newer than the one this controller found.
func TestObservedAlertOfAnEarlierReleaseMarksAfterTheNextReport(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		uuid string
		want bool
	}{"listed": {"GPU-node-a", true}, "elsewhere": {"GPU-elsewhere", false}} {
		t.Run(name, func(t *testing.T) {
			c, node, _, p := alertTaintFixture(t)
			inc := earlierAlert(t, c.store, "node-a", tc.uuid)
			for range 2 {
				c.reconcileDegradedTaints(ctx)
				if _, marked := p.marked("node-a"); marked {
					t.Fatal("marked by the report that was stored before")
				}
			}
			node(nil)
			c.reconcileDegradedTaints(ctx)
			if _, marked := p.marked("node-a"); marked != tc.want {
				t.Fatalf("marked = %v after the next report, want %v", marked, tc.want)
			}
			if n := len(entriesOf(trail(t, c.store.(*sqlite.Store), inc.ID), "alert-matched")); (n == 1) != tc.want {
				t.Fatalf("%d alert-matched rows, want the match recorded: %v", n, tc.want)
			}
		})
	}
}

// The breaker counts such an incident after the same report.
func TestBreakerCountsAnObservedAlertOfAnEarlierRelease(t *testing.T) {
	ctx := context.Background()
	c, st, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
	agentReports(t, st, "n2", "GPU-n2")
	inc := earlierAlert(t, st, "n2", "GPU-n2")
	counts := func() bool {
		t.Helper()
		ok, err := c.countsAsUnhealthy(ctx, inc)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if counts() {
		t.Fatal("counted by the report that was stored before")
	}
	agentReports(t, st, "n2", "GPU-n2")
	if !counts() {
		t.Fatal("not counted after the next report")
	}
	if n := len(trail(t, st, inc.ID)); n != 1 {
		t.Fatalf("%d rows in the trail, want the breaker to write none", n)
	}
}

// unreadableNodes fails to list the nodes while err is set.
type unreadableNodes struct {
	*sqlite.Store
	err error
}

func (s *unreadableNodes) ListRetainedNodes(ctx context.Context) ([]*types.Node, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.Store.ListRetainedNodes(ctx)
}

func TestFirstReportIsKeptUntilTheNextRun(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := newAlertFixture(t)
	nodes := &unreadableNodes{Store: f.st, err: errors.New("no nodes")}
	f.c.store = nodes
	inc := earlierAlert(t, f.st, "node-a", "GPU-a")
	if ok, err := f.c.alertCorroborated(ctx, inc); ok || !errors.Is(err, nodes.err) {
		t.Fatalf("ok = %v, err = %v, want the failed read", ok, err)
	}
	nodes.err = nil
	first := func(node string) string {
		t.Helper()
		report, err := f.c.firstReport(ctx, node)
		if err != nil {
			t.Fatal(err)
		}
		return report
	}
	stored := func() string {
		t.Helper()
		node, err := f.st.GetNode(ctx, "node-a")
		if err != nil {
			t.Fatal(err)
		}
		return reportIdentity(node)
	}
	before := stored()
	if got := first("node-a"); got != before {
		t.Fatalf("first report = %q after a failed read, want %q", got, before)
	}
	if got := first("node-new"); got != noAgentReport {
		t.Fatalf("first report of an unknown node = %q", got)
	}
	f.lists(t, "GPU-a")
	if got := first("node-a"); got != before {
		t.Fatalf("first report = %q after a later report, want %q", got, before)
	}

	// Run reads the reports before anything asks for them.
	f.c.SetReconcileInterval(time.Hour)
	done := make(chan error, 1)
	go func() { done <- f.c.Run(ctx) }()
	kept := func() string {
		f.c.firstReports.mu.Lock()
		defer f.c.firstReports.mu.Unlock()
		return f.c.firstReports.byNode["node-a"]
	}
	want := stored()
	for deadline := time.Now().Add(20 * time.Second); kept() != want; {
		if time.Now().After(deadline) {
			t.Fatalf("first report = %q in the new run, want %q", kept(), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// The row of a deleted node can come back into use with the report it had.
func TestFirstReportOfADeletedNode(t *testing.T) {
	ctx := context.Background()
	c, node, _, _ := alertTaintFixture(t)
	node(func(n *types.Node) { at := time.Now(); n.DeletedAt = &at })
	if got, err := c.firstReport(ctx, "node-a"); err != nil || got == noAgentReport {
		t.Fatalf("first report = %q, %v, want the stored one", got, err)
	}
}

func TestReportIdentityWithoutAReport(t *testing.T) {
	for name, node := range map[string]*types.Node{"no node": nil, "no report": {Name: "node-a"}} {
		if got := reportIdentity(node); got != "none" {
			t.Fatalf("%s: %q, want none", name, got)
		}
	}
}

// The mark is placed on a match, and the match is decided once: a GPU that
// drops off the list later does not take it back.
func TestMarkOfAMatchedAlertStaysDecided(t *testing.T) {
	ctx := context.Background()
	c, node, post, p := alertTaintFixture(t)
	id := post("GpuTempCritical", "GPU-node-a")
	node(nil)
	if ok, err := c.countsAsUnhealthy(ctx, incidentOf(t, c, id)); !ok || err != nil {
		t.Fatalf("corroborated = %v, err = %v", ok, err)
	}
	advanceStored(t, c, id)
	for range 2 {
		c.reconcileDegradedTaints(ctx)
	}
	entries, err := c.store.AuditTrail(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(entriesOf(entries, "alert-matched")); n != 1 {
		t.Fatalf("%d alert-matched rows, want one", n)
	}
	if err := p.RemoveDegradedTaint(ctx, "node-a"); err != nil {
		t.Fatal(err)
	}
	node(func(n *types.Node) { n.GPUs = nil })
	c.reconcileDegradedTaints(ctx)
	if _, marked := p.marked("node-a"); !marked {
		t.Fatal("the janitor did not place the mark again after the GPU dropped off the list")
	}
}

func incidentOf(t *testing.T, c *Controller, id string) *types.Incident {
	t.Helper()
	inc, err := c.store.GetIncident(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return inc
}

// Nothing starts on a match that could not be recorded, wherever the incident
// stands; the next pass tries again.
func TestNoStepWithoutARecordOfTheMatch(t *testing.T) {
	ctx := context.Background()
	unwritable := errors.New("disk full")
	for _, state := range []types.IncidentState{types.StateOpen, types.StateEvaluating, types.StateAwaitingApproval} {
		t.Run(string(state), func(t *testing.T) {
			f := newAlertFixture(t)
			var id string
			if state == types.StateAwaitingApproval {
				id = f.parked(t, "GPU-a", olderAlert).ID
				f.decide(t, id, types.ApprovalApproved)
				f.advance(t, id)
			} else {
				id = f.alert(t, "GPU-a")
				inc := mustIncident(t, f.st, id)
				inc.State = state
				if err := f.st.UpdateIncident(ctx, inc); err != nil {
					t.Fatal(err)
				}
			}
			f.lists(t, "GPU-a")
			f.c.store = &unreadableIncident{Store: f.st, noMatch: true, err: unwritable}
			if err := f.c.advance(ctx, mustIncident(t, f.st, id)); !errors.Is(err, unwritable) {
				t.Fatalf("err = %v, want the pass to end with the error", err)
			}
			f.c.store = f.st
			f.requireUntouched(t)
			if got := mustIncident(t, f.st, id); got.State != state {
				t.Fatalf("state = %s, want %s", got.State, state)
			}
			f.requireStarted(t, f.advances(t, id, 4))
		})
	}
}

// parked stores an incident of node-a that waits for the approval of its
// first step and has no row about this check, as v1.0.0-rc.1 and v1.0.0-rc.2
// left it. open is the parameters of its open row.
func (f *resetlessFixture) parked(t *testing.T, uuid string, open map[string]string) *types.Incident {
	t.Helper()
	ctx := context.Background()
	book, ok := f.c.runtimeConfig(ctx).Engine.SelectFor(types.ClassECCDBE, types.AcceleratorVendorNVIDIA)
	if !ok {
		t.Fatal("no playbook")
	}
	at := time.Now().Add(-10 * time.Minute)
	inc := &types.Incident{ID: "older", Class: types.ClassECCDBE, State: types.StateEvaluating, Vendor: types.AcceleratorVendorNVIDIA,
		Playbook: book.Name, Target: types.Target{Node: "node-a", GPUUUID: uuid}, OpenedAt: at, UpdatedAt: at, StateChangedAt: at}
	if err := f.st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	for _, row := range []*types.AuditEntry{
		{FromState: types.StateOpen, ToState: types.StateOpen, Action: "open", Params: open},
		{FromState: types.StateOpen, ToState: types.StateObserving, Action: "observe"},
		{FromState: types.StateObserving, ToState: types.StateEvaluating, Action: "evaluate"},
	} {
		row.IncidentID, row.Time, row.Actor = inc.ID, at, "system"
		if err := f.st.AppendAudit(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	step, done, err := f.c.runtimeConfig(ctx).Engine.NextStep(inc)
	if err != nil || done {
		t.Fatalf("no first step: %v", err)
	}
	if err := f.c.parkForApproval(ctx, inc, step, "step requires human approval"); err != nil {
		t.Fatal(err)
	}
	return mustIncident(t, f.st, inc.ID)
}

func (f *resetlessFixture) decide(t *testing.T, id string, decision types.ApprovalDecision) {
	t.Helper()
	if err := f.c.DecideApproval(context.Background(), id, "human", "cli", decision, 0, "", ""); err != nil {
		t.Fatal(err)
	}
}

var olderAlert = map[string]string{"alertname": "GpuDoubleBitEccVolatile"}

// An earlier release asked for the approval of the first step without this
// check. An approval says that the step may run, not that the alert is about
// this node, so the check comes before the step of such a round too.
func TestAlertCheckBeforeTheStepOfAParkedRound(t *testing.T) {
	for _, approved := range []bool{false, true} {
		t.Run(fmt.Sprintf("approved %v", approved), func(t *testing.T) {
			f := newAlertFixture(t)
			id := f.parked(t, "GPU-other", olderAlert).ID
			if approved {
				f.decide(t, id, types.ApprovalApproved)
			}
			inc := f.advances(t, id, 2)
			if hold := types.CurrentHold(trail(t, f.st, id)); inc.State != types.StateAwaitingApproval || hold == nil || hold.Params["held_for"] != "alert-node-report" {
				t.Fatalf("state = %s, hold = %v, want the round to wait for a report", inc.State, hold)
			}
			f.requireUntouched(t)
			f.lists(t, "GPU-a")
			f.requireHandedOver(t, f.advance(t, id), "agent_does_not_list_gpu", "does not list that GPU")
		})
	}
}

// The round goes on when the agent lists the GPU: a person still decides it,
// and a decision made during the wait counts.
func TestAParkedRoundGoesOnAfterAMatch(t *testing.T) {
	for _, approved := range []bool{false, true} {
		t.Run(fmt.Sprintf("approved %v", approved), func(t *testing.T) {
			f := newAlertFixture(t)
			id := f.parked(t, "GPU-a", olderAlert).ID
			if approved {
				f.decide(t, id, types.ApprovalApproved)
			}
			f.advances(t, id, 2)
			f.lists(t, "GPU-a")
			inc := f.advance(t, id)
			if n := len(entriesOf(trail(t, f.st, id), "alert-matched")); n != 1 {
				t.Fatalf("%d alert-matched rows, want one", n)
			}
			if !approved {
				f.requireUntouched(t)
				if inc.State != types.StateAwaitingApproval || inc.ApprovalEpoch != 1 {
					t.Fatalf("state = %s in round %d, want the same round", inc.State, inc.ApprovalEpoch)
				}
				f.decide(t, id, types.ApprovalApproved)
			}
			f.requireStarted(t, f.advances(t, id, 4))
		})
	}
}

// The wait has the same end in a parked round, and an approval ends what the
// row before it says, so the hold is written again with the same end.
func TestAlertWaitOfAParkedRound(t *testing.T) {
	f := newAlertFixture(t)
	id := f.parked(t, "GPU-a", olderAlert).ID
	f.advances(t, id, 2)
	f.decide(t, id, types.ApprovalApproved)
	f.advances(t, id, 2)
	entries := trail(t, f.st, id)
	holds := entriesOf(entries, "recovery-held")
	if len(holds) != 2 || holds[0].Params["until"] != holds[1].Params["until"] || types.CurrentHold(entries) == nil {
		t.Fatalf("hold rows = %s, want one before and one after the approval with the same end", dump(holds))
	}

	g := newAlertFixture(t)
	id = g.parked(t, "GPU-a", olderAlert).ID
	g.decide(t, id, types.ApprovalApproved)
	g.heldSince(t, id, alertReportWait)
	g.requireHandedOver(t, g.advance(t, id), "no_agent_report", "no current report from the agent")
}

// A paused node and a maintenance window hold a parked round too: it neither
// waits for a report nor goes to a person, and an approved step does not
// start. The check runs when they end.
func TestAParkedRoundIsCheckedAfterAnOperatorsHold(t *testing.T) {
	want := map[string]string{"node pause": "the node is paused", "window": "maintenance window w is open"}
	for name, hold := range operatorsHolds {
		for _, approved := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, approved %v", name, approved), func(t *testing.T) {
				f := newAlertFixture(t)
				id := f.parked(t, "GPU-elsewhere", olderAlert).ID
				if approved {
					f.decide(t, id, types.ApprovalApproved)
				}
				hold(t, f, true)
				if inc := f.advances(t, id, 3); inc.State != types.StateAwaitingApproval {
					t.Fatalf("state = %s, want the round to stay during the hold", inc.State)
				}
				holds := entriesOf(trail(t, f.st, id), "recovery-held")
				if len(holds) != 1 || holds[0].Params["held_for"] != "" || !strings.Contains(holds[0].Result, want[name]) {
					t.Fatalf("hold rows = %s, want one that names the operator's hold", dump(holds))
				}
				f.requireUntouched(t)
				hold(t, f, false)
				f.advance(t, id)
				f.lists(t, "GPU-a")
				f.requireHandedOver(t, f.advance(t, id), "agent_does_not_list_gpu", "does not list that GPU")
			})
		}
	}
}

// pauseEnds reads node-a as paused once, as when a person lifts the pause
// during a pass.
type pauseEnds struct {
	*sqlite.Store
	reads int
}

func (s *pauseEnds) GetNode(ctx context.Context, name string) (*types.Node, error) {
	n, err := s.Store.GetNode(ctx, name)
	if err == nil {
		s.reads++
		n.Paused = s.reads == 1
	}
	return n, err
}

// A pause that ends during the pass does not let the approved step start
// without the check.
func TestAPauseThatEndsDuringThePassDoesNotSkipTheAlertCheck(t *testing.T) {
	f := newAlertFixture(t)
	id := f.parked(t, "GPU-elsewhere", olderAlert).ID
	f.decide(t, id, types.ApprovalApproved)
	f.c.store = &pauseEnds{Store: f.st}
	f.advances(t, id, 2)
	entries := trail(t, f.st, id)
	if hold := types.CurrentHold(entries); hold == nil || slices.ContainsFunc(entries, func(e *types.AuditEntry) bool { return e.ToState == types.StateExecuting }) {
		t.Fatalf("hold = %v, want the round held and no step started: %s", hold, dump(entries))
	}
	f.requireUntouched(t)
	f.advance(t, id)
	f.lists(t, "GPU-a")
	f.requireHandedOver(t, f.advance(t, id), "agent_does_not_list_gpu", "does not list that GPU")
}

// A round of an incident that the node itself reported, or whose alert was
// matched, starts its approved step without a new report.
func TestAParkedRoundThatNeedsNoCheck(t *testing.T) {
	for name, change := range map[string]struct {
		open   map[string]string
		action string
	}{
		"agent's report": {open: map[string]string{"xid": "79"}},
		"matched":        {open: olderAlert, action: "alert-matched"},
		"confirmed":      {open: olderAlert, action: evidence.ConfirmAction},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAlertFixture(t)
			inc := f.parked(t, "GPU-other", change.open)
			if change.action != "" {
				if err := f.st.AppendAudit(context.Background(), &types.AuditEntry{IncidentID: inc.ID, Time: time.Now(),
					FromState: inc.State, ToState: inc.State, Actor: "system", Action: change.action}); err != nil {
					t.Fatal(err)
				}
			}
			f.decide(t, inc.ID, types.ApprovalApproved)
			f.requireStarted(t, f.advances(t, inc.ID, 4))
			if n := len(entriesOf(trail(t, f.st, inc.ID), "recovery-held")); n != 0 {
				t.Fatalf("%d hold rows, want none", n)
			}
		})
	}
}

// A hold keeps a step from starting, not a round from ending.
func TestAParkedRoundEndsDuringTheAlertCheck(t *testing.T) {
	f := newAlertFixture(t)
	id := f.parked(t, "GPU-other", olderAlert).ID
	f.advance(t, id)
	f.decide(t, id, types.ApprovalRejected)
	inc := f.advance(t, id)
	rows := trail(t, f.st, id)
	if inc.State != types.StateNeedsHuman || rows[len(rows)-1].Params["cause"] != "" {
		t.Fatalf("state = %s, last row = %v, want the rejection to end the round", inc.State, rows[len(rows)-1])
	}

	g := newAlertFixture(t)
	cfg := shippedConfig(t, "")
	cfg.ApprovalTTL = time.Nanosecond
	id = g.parked(t, "GPU-other", olderAlert).ID
	if err := g.c.InstallRuntimeConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if inc := g.advance(t, id); inc.State != types.StateExpired {
		t.Fatalf("state = %s, want the round expired", inc.State)
	}
	g.requireUntouched(t)
}
