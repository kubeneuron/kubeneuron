// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/detect"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// machines answers for the machine behind each node with one live read: a
// node without an entry has no Node, which the read reports as the Kubernetes
// API's NotFound, and err fails every read. A Node is Ready unless notReady
// names it, and Kubernetes is deleting those deleting names. reads counts the
// reads.
type machines struct {
	mmu      sync.Mutex
	uids     map[string]string
	notReady map[string]bool
	deleting map[string]bool
	err      error
	reads    int
}

func (m *machines) CloudNode(ctx context.Context, node string) (cloud.NodeRef, error) {
	ref, _, err := m.CloudNodeDeleting(ctx, node)
	return ref, err
}

func (m *machines) CloudNodeDeleting(_ context.Context, node string) (cloud.NodeRef, bool, error) {
	m.mmu.Lock()
	defer m.mmu.Unlock()
	m.reads++
	if m.err != nil {
		return cloud.NodeRef{}, false, m.err
	}
	uid, ok := m.uids[node]
	if !ok {
		return cloud.NodeRef{}, false, fmt.Errorf("nodes %q not found: %w", node, platform.ErrNodeNotFound)
	}
	return cloud.NodeRef{Identity: machineOf(node, uid), Ready: !m.notReady[node]}, m.deleting[node], nil
}

func machineOf(node, uid string) cloud.NodeIdentity {
	return cloud.NodeIdentity{Node: node, NodeUID: uid, ProviderID: "aws:///az/i-" + uid, InstanceID: "i-" + uid, BootID: "boot-" + uid}
}

type replacedNodePlatform struct {
	basePlatform
	*machines
}

var replacedAt = time.Date(2026, 11, 25, 4, 32, 0, 0, time.UTC)

// replacing is an incident that replaced node-a, the machine uid-a, in
// state: add-first, its successor recorded with outcome.
func replacing(state types.IncidentState, outcome string) *types.Incident {
	pin := machineOf("node-a", "uid-a")
	return &types.Incident{
		ID: "replacing", Target: types.Target{Node: "node-a"}, Class: types.ClassFellOffBus, State: state,
		Playbook: "cloud-replace", StepIndex: 2, Attempt: 1, SignalSeen: 1,
		OpenedAt: replacedAt, UpdatedAt: replacedAt, StateChangedAt: replacedAt, LastSignalAt: replacedAt,
		CloudIdentity: &pin,
		Successor: &types.SuccessorRecord{Successor: cloud.Successor{
			Operation: "op-1", Instance: pin.InstanceID, Phase: cloud.SuccessorCreated, ProviderID: "aws:///az/i-new",
		}, Outcome: outcome},
	}
}

// removingFirst is the same incident replacing node-a remove-first: a
// targeted delete (version 1) of target, or a GKE plan (version 0) of
// instance, in phase with outcome.
func removingFirst(state types.IncidentState, version int, phase cloud.RemoveFirstPhase, outcome string, target cloud.NodeIdentity, instance string) *types.Incident {
	inc := replacing(state, "")
	inc.Successor = nil
	inc.RemoveFirst = &types.RemoveFirstRecord{
		RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: "op-1", Instance: instance, Pool: "gpu", Phase: phase, PlannedAt: replacedAt},
		Version:         version, Outcome: outcome,
	}
	if version == 1 {
		inc.RemoveFirst.DeleteTarget = &target
	}
	return inc
}

func replacedNodeFixture(t *testing.T, inc *types.Incident) (*Controller, *sqlite.Store, *recordingNotifier, *machines) {
	t.Helper()
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	m := &machines{uids: map[string]string{"node-a": "uid-a", "node-b": "uid-b"}}
	rec := &recordingNotifier{}
	c := New(st, st, engine, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 8, MaxConcurrentReboots: 8}),
		safety.NewFlapDetector(1, 24*time.Hour), &replacedNodePlatform{machines: m}, nil, rec,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := st.CreateIncident(context.Background(), inc); err != nil {
		t.Fatal(err)
	}
	return c, st, rec, m
}

// agentDown is what vmalert sends for node while its agent does not answer.
func agentDown(node string) types.Signal {
	return types.Signal{
		Target: types.Target{Node: node}, Class: types.ClassAgentDown, Severity: types.SeverityWarning,
		Source: types.SourceAlertmanager, ObservedAt: time.Now(),
		Evidence: map[string]string{"alertname": "KubeNeuronAgentDown"},
	}
}

func replacedNodeSignals(t *testing.T, st store.Store, id string) []*types.AuditEntry {
	t.Helper()
	trail, err := st.AuditTrail(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var out []*types.AuditEntry
	for _, e := range trail {
		if e.Action == replacedNodeSignalAction {
			out = append(out, e)
		}
	}
	return out
}

func incidentsOn(t *testing.T, st store.Store) []*types.Incident {
	t.Helper()
	all, err := st.ListIncidents(context.Background(), store.IncidentFilter{})
	if err != nil {
		t.Fatal(err)
	}
	return all
}

// The EKS T4 run on a398c516: after each replacement removed the machine,
// vmalert reported agent-down for the Node the cloud had not deleted yet.
// Each repeat of it, and each further fault of that machine, is recorded once
// on the incident that removed it; nothing opens and nobody is notified.
func TestSignalOfARemovedMachineIsRecordedOnItsReplacement(t *testing.T) {
	cases := map[string]*types.Incident{
		"add-first":             replacing(types.StateVerifying, types.SuccessorReplaced),
		"add-first, executing":  replacing(types.StateExecuting, types.SuccessorReplaced),
		"targeted delete":       removingFirst(types.StateVerifying, 1, cloud.RemoveFirstDone, types.RemoveFirstDeleteConfirmed, machineOf("node-a", "uid-a"), "i-uid-a"),
		"GKE plan, restored":    removingFirst(types.StateVerifying, 0, cloud.RemoveFirstDone, types.RemoveFirstRestored, cloud.NodeIdentity{}, "i-uid-a"),
		"GKE plan, resizing":    removingFirst(types.StateExecuting, 0, cloud.RemoveFirstResizing, "", cloud.NodeIdentity{}, "i-uid-a"),
		"after an escalation":   replacing(types.StateEvaluating, types.SuccessorReplaced),
		"awaiting the next one": replacing(types.StateAwaitingApproval, types.SuccessorReplaced),
	}
	for name, inc := range cases {
		t.Run(name, func(t *testing.T) {
			c, st, rec, _ := replacedNodeFixture(t, inc)
			ctx := context.Background()
			before, err := st.GetIncident(ctx, inc.ID)
			if err != nil {
				t.Fatal(err)
			}
			xid := signal(types.ClassDriverHang, "node-a", "GPU-1")
			for _, sig := range []types.Signal{agentDown("node-a"), agentDown("node-a"), xid, xid} {
				if err := c.ingest(ctx, sig); err != nil {
					t.Fatal(err)
				}
			}

			if all := incidentsOn(t, st); len(all) != 1 {
				t.Fatalf("%d incidents, want only the replacement: %+v", len(all), all[1:])
			}
			if len(rec.events) != 0 {
				t.Fatalf("notified %+v, want nothing", rec.events)
			}
			got := replacedNodeSignals(t, st, inc.ID)
			if len(got) != 2 {
				t.Fatalf("%d recorded signals, want agent-down and the device fault once each: %+v", len(got), got)
			}
			down, fault := got[0], got[1]
			if down.Params["signal_class"] != "agent-down" || down.Params["signal_source"] != "alertmanager" ||
				down.Params["signal_node_uid"] != "uid-a" || down.Params["alertname"] != "KubeNeuronAgentDown" ||
				down.Actor != "system" || down.FromState != inc.State || down.ToState != inc.State {
				t.Errorf("agent-down recorded as %+v", down)
			}
			if want := "agent-down was reported for node-a after this incident removed its machine. It is recorded here and no separate incident was opened"; down.Result != want {
				t.Errorf("result %q, want %q", down.Result, want)
			}
			if fault.Params["signal_class"] != string(types.ClassDriverHang) || fault.Params["signal_gpu_uuid"] != "GPU-1" || fault.Params["xid"] != "79" {
				t.Errorf("device fault recorded as %+v", fault)
			}

			// Only the audit trail changed: the verification window and its
			// recurrence check read these fields, and so does retention.
			after, err := st.GetIncident(ctx, inc.ID)
			if err != nil {
				t.Fatal(err)
			}
			if after.Version != before.Version || after.SignalSeen != before.SignalSeen ||
				!after.UpdatedAt.Equal(before.UpdatedAt) || !after.LastSignalAt.Equal(before.LastSignalAt) ||
				!after.StateChangedAt.Equal(before.StateChangedAt) || after.State != before.State {
				t.Errorf("the replacement changed from %+v to %+v", before, after)
			}
		})
	}
}

// endIncident has the incident id go to state d ago: to a person, or to its
// end.
func endIncident(t *testing.T, st *sqlite.Store, id string, state types.IncidentState, d time.Duration) *types.Incident {
	t.Helper()
	inc := mustIncident(t, st, id)
	at := time.Now().Add(-d)
	inc.State, inc.UpdatedAt, inc.StateChangedAt, inc.ResolvedAt = state, at, at, nil
	if state == types.StateResolved {
		inc.ResolvedAt = &at
	}
	if err := st.UpdateIncident(context.Background(), inc); err != nil {
		t.Fatal(err)
	}
	return mustIncident(t, st, id)
}

// A signal opens its incident as before unless the incident on its node has
// removed that very machine and is still being worked on, or went to a person
// or ended a short while ago while no Node of the name exists or the Node is
// the machine's and out of service.
func TestSignalOpensAsBeforeUnlessItsMachineWasRemoved(t *testing.T) {
	pin := machineOf("node-a", "uid-a")
	manual := types.Signal{Target: types.Target{Node: "node-a"}, Class: types.ClassAgentDown, Severity: types.SeverityWarning, Source: types.SourceManual}
	cases := []struct {
		name       string
		inc        *types.Incident
		uids       map[string]string
		readErr    error
		noObserver bool
		sig        types.Signal
		// end and ago move the incident to end, entered ago, before the signal.
		end types.IncidentState
		ago time.Duration
		// notReady and deleting describe node-a; noDeletionRead reads it
		// without telling whether Kubernetes is deleting it.
		notReady, deleting, noDeletionRead bool
	}{
		{name: "the replacement waits for a person, its Node Ready", inc: replacing(types.StateVerifying, types.SuccessorReplaced), end: types.StateNeedsHuman, ago: time.Hour},
		{name: "the replacement ended, its Node Ready", inc: replacing(types.StateVerifying, types.SuccessorReplaced), end: types.StateResolved, ago: 30 * time.Minute},
		{name: "the replacement ended longer ago than the window", inc: replacing(types.StateVerifying, types.SuccessorReplaced), uids: map[string]string{},
			end: types.StateResolved, ago: replacedNodeSignalWindow + time.Minute},
		{name: "the replacement waits for a person for longer than the window", inc: replacing(types.StateVerifying, types.SuccessorReplaced), uids: map[string]string{},
			end: types.StateNeedsHuman, ago: replacedNodeSignalWindow + time.Minute},
		{name: "the replacement ended, a new machine has the name", inc: replacing(types.StateVerifying, types.SuccessorReplaced), uids: map[string]string{"node-a": "uid-new"},
			notReady: true, end: types.StateResolved, ago: 30 * time.Minute},
		{name: "the replacement ended, the Node cannot be read", inc: replacing(types.StateVerifying, types.SuccessorReplaced), readErr: errors.New("context deadline exceeded"),
			end: types.StateResolved, ago: 30 * time.Minute},
		{name: "the replacement ended, no live read of Nodes", inc: replacing(types.StateVerifying, types.SuccessorReplaced), noObserver: true,
			end: types.StateResolved, ago: 30 * time.Minute},
		{name: "the replacement ended, a person raised it after the Node was deleted", inc: replacing(types.StateVerifying, types.SuccessorReplaced), uids: map[string]string{},
			sig: manual, end: types.StateResolved, ago: 30 * time.Minute},
		{name: "the replacement waits for a person, a person raised it", inc: replacing(types.StateVerifying, types.SuccessorReplaced), notReady: true,
			sig: manual, end: types.StateNeedsHuman, ago: time.Hour},
		{name: "an ended incident removed no machine", inc: replacing(types.StateVerifying, ""), uids: map[string]string{},
			end: types.StateResolved, ago: 30 * time.Minute},
		{name: "the replacement ended, the read cannot tell a deletion", inc: replacing(types.StateVerifying, types.SuccessorReplaced),
			deleting: true, noDeletionRead: true, end: types.StateResolved, ago: 30 * time.Minute},
		{name: "the successor is not in yet", inc: replacing(types.StateExecuting, "")},
		{name: "the successor was released", inc: replacing(types.StateEvaluating, types.SuccessorReleased)},
		{name: "no successor was created", inc: replacing(types.StateEvaluating, types.SuccessorNotCreated)},
		{name: "no capacity for a successor", inc: replacing(types.StateEvaluating, types.SuccessorCapacityDenied)},
		{name: "the successor needs an operator", inc: replacing(types.StateExecuting, types.SuccessorHandedOver)},
		{name: "the pool grows before the delete", inc: removingFirst(types.StateExecuting, 1, removefirst.PhaseGrowing, "", pin, "i-uid-a")},
		{name: "the delete is being sent, a new machine has the name", inc: removingFirst(types.StateExecuting, 1, cloud.RemoveFirstDeleting, "", pin, "i-uid-a"),
			uids: map[string]string{"node-a": "uid-new"}},
		{name: "the delete is being sent, the Node cannot be read", inc: removingFirst(types.StateExecuting, 1, cloud.RemoveFirstDeleting, "", pin, "i-uid-a"),
			readErr: errors.New("context deadline exceeded")},
		{name: "the delete is being sent, a person raised it", inc: removingFirst(types.StateExecuting, 1, cloud.RemoveFirstDeleting, "", pin, "i-uid-a"), sig: manual},
		{name: "the unconfirmed delete waits for a person", inc: removingFirst(types.StateExecuting, 1, cloud.RemoveFirstDeleting, "", pin, "i-uid-a"),
			end: types.StateNeedsHuman, ago: time.Minute},
		{name: "the unconfirmed delete waits for a person, its Node deleted", inc: removingFirst(types.StateExecuting, 1, cloud.RemoveFirstDeleting, "", pin, "i-uid-a"),
			uids: map[string]string{}, end: types.StateNeedsHuman, ago: time.Minute},
		{name: "the incident with the unconfirmed delete ended", inc: removingFirst(types.StateExecuting, 1, cloud.RemoveFirstDeleting, "", pin, "i-uid-a"),
			uids: map[string]string{}, end: types.StateResolved, ago: time.Minute},
		{name: "the delete was refused", inc: removingFirst(types.StateEvaluating, 1, cloud.RemoveFirstDeleting, types.RemoveFirstNotStarted, pin, "i-uid-a")},
		{name: "the delete needs an operator", inc: removingFirst(types.StateExecuting, 1, cloud.RemoveFirstDeleting, types.RemoveFirstNeedsOperator, pin, "i-uid-a")},
		{name: "another machine was deleted", inc: removingFirst(types.StateVerifying, 1, cloud.RemoveFirstDone, types.RemoveFirstDeleteConfirmed, machineOf("node-a", "uid-other"), "i-uid-other")},
		{name: "the GKE plan is only planned", inc: removingFirst(types.StateExecuting, 0, cloud.RemoveFirstPlanned, "", cloud.NodeIdentity{}, "i-uid-a")},
		{name: "the GKE plan is deleting another instance", inc: removingFirst(types.StateExecuting, 0, cloud.RemoveFirstDeleting, "", cloud.NodeIdentity{}, "i-uid-other")},
		{name: "the GKE plan is deleting, a new machine has the name", inc: removingFirst(types.StateExecuting, 0, cloud.RemoveFirstDeleting, "", cloud.NodeIdentity{}, "i-uid-a"),
			uids: map[string]string{"node-a": "uid-new"}},
		{name: "the GKE plan did not start", inc: removingFirst(types.StateEvaluating, 0, cloud.RemoveFirstPlanned, types.RemoveFirstNotStarted, cloud.NodeIdentity{}, "i-uid-a")},
		{name: "the GKE plan removed another instance", inc: removingFirst(types.StateVerifying, 0, cloud.RemoveFirstDone, types.RemoveFirstRestored, cloud.NodeIdentity{}, "i-uid-other")},
		{name: "a new machine has the name", inc: replacing(types.StateVerifying, types.SuccessorReplaced), uids: map[string]string{"node-a": "uid-new"}},
		{name: "the Node cannot be read", inc: replacing(types.StateVerifying, types.SuccessorReplaced), readErr: errors.New("context deadline exceeded")},
		{name: "the cloud does not find the instance", inc: replacing(types.StateVerifying, types.SuccessorReplaced), readErr: errors.New("instance i-uid-a not found")},
		{name: "no live read of Nodes", inc: replacing(types.StateVerifying, types.SuccessorReplaced), noObserver: true},
		{name: "another node", inc: replacing(types.StateVerifying, types.SuccessorReplaced), sig: agentDown("node-b")},
		{name: "a person raised it", inc: replacing(types.StateVerifying, types.SuccessorReplaced), sig: manual},
		{name: "a person raised it after the Node was deleted", inc: replacing(types.StateVerifying, types.SuccessorReplaced), uids: map[string]string{}, sig: manual},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, st, rec, m := replacedNodeFixture(t, tc.inc)
			if tc.end != "" {
				endIncident(t, st, tc.inc.ID, tc.end, tc.ago)
			}
			if tc.uids != nil {
				m.uids = tc.uids
			}
			m.err = tc.readErr
			m.notReady = map[string]bool{"node-a": tc.notReady}
			m.deleting = map[string]bool{"node-a": tc.deleting}
			switch {
			case tc.noObserver:
				c.platform = &basePlatform{}
			case tc.noDeletionRead:
				c.platform = &struct {
					basePlatform
					platform.CloudNodeObserver
				}{CloudNodeObserver: m}
			}
			sig := tc.sig
			if sig.Class == "" {
				sig = agentDown("node-a")
			}
			ctx := context.Background()
			if err := c.ingest(ctx, sig); err != nil {
				t.Fatal(err)
			}
			opened, err := st.GetOpenIncident(ctx, sig.Target, sig.Class)
			if err != nil {
				t.Fatalf("no incident opened for %s on %s: %v", sig.Class, sig.Target.Node, err)
			}
			if got := replacedNodeSignals(t, st, tc.inc.ID); len(got) != 0 {
				t.Errorf("recorded on the replacement: %+v", got)
			}
			if !rec.hasMessage("incident opened: agent-down on " + sig.Target.Node) {
				t.Errorf("no notification for %s, got %+v", opened.ID, rec.events)
			}
		})
	}
}

// accelerator-unallocatable comes from node health once allocatable stayed
// below capacity for five minutes. On the Node of a removed machine it is
// recorded on the replacement, and the reads after it add nothing.
func TestUnallocatableOfARemovedMachineIsRecordedOnItsReplacement(t *testing.T) {
	c, st, plat, clock := healthFixture(t)
	ctx := context.Background()
	m := &machines{uids: map[string]string{"trn-1": "uid-trn-1"}}
	c.platform = struct {
		*healthPlatform
		*machines
	}{plat, m}
	pin := machineOf("trn-1", "uid-trn-1")
	inc := replacing(types.StateVerifying, types.SuccessorReplaced)
	inc.Target.Node, inc.CloudIdentity, inc.Successor.Instance = "trn-1", &pin, pin.InstanceID
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}

	node := neuronNode(clock, "False", "")
	node.Devices[0].Allocatable = 0
	for range 40 {
		node.Conditions[0].LastHeartbeatTime = clock.Now()
		plat.set(node)
		c.pollNodeHealth(ctx)
		clock.Advance(10 * time.Second)
	}

	if got := openHealthIncident(t, st, types.ClassAcceleratorUnallocatable); got != nil {
		t.Fatalf("opened %+v for the removed machine", got)
	}
	got := replacedNodeSignals(t, st, inc.ID)
	if len(got) != 1 || got[0].Params["signal_class"] != string(types.ClassAcceleratorUnallocatable) ||
		got[0].Params["signal_source"] != string(types.SourceNodeHealth) || got[0].Params["signal_node_uid"] != "uid-trn-1" {
		t.Fatalf("recorded %+v, want accelerator-unallocatable once", got)
	}

	// The replacement is handed to a person while the Node is Ready: the next
	// read opens it as before.
	inc, err := st.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	inc.State = types.StateNeedsHuman
	if err := st.UpdateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	node.Conditions[0].LastHeartbeatTime = clock.Now()
	plat.set(node)
	c.pollNodeHealth(ctx)
	if got := openHealthIncident(t, st, types.ClassAcceleratorUnallocatable); got == nil {
		t.Fatal("the next read opened nothing once the replacement waited for a person")
	}
}

// A recorded signal is not an incident: the flap detector, the circuit
// breaker and the policy limits, which count incidents and the steps they
// start, do not see it.
func TestRecordedSignalCountsTowardNoLimit(t *testing.T) {
	inc := replacing(types.StateExecuting, types.SuccessorReplaced)
	c, st, _, _ := replacedNodeFixture(t, inc)
	ctx := context.Background()
	for range 3 {
		if err := c.ingest(ctx, agentDown("node-a")); err != nil {
			t.Fatal(err)
		}
	}
	if len(replacedNodeSignals(t, st, inc.ID)) != 1 {
		t.Fatal("agent-down was not recorded on the replacement")
	}

	// With a threshold of one, a single resolve and reopen of the pair would
	// flap: none was recorded.
	if c.flap.RecordReopen(types.Target{Node: "node-a"}, types.ClassAgentDown) {
		t.Error("the flap detector counted the recorded signal")
	}
	open, err := c.openIncidents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 1 || open[0].ID != inc.ID {
		t.Errorf("the breaker and the concurrency limit see %+v, want only the replacement", open)
	}
	// The cool-down and the concurrency limit count entries into EXECUTING;
	// the record leaves the state as it is, even while executing.
	if started, err := c.authorisedBy(ctx, inc.ID, "system", time.Time{}); err != nil || started {
		t.Errorf("the record counted as a started step: %v, %v", started, err)
	}
}

// verifyingFor has inc verifying its replacement since d ago, inside the
// quiet window.
func verifyingFor(inc *types.Incident, d time.Duration) *types.Incident {
	since := time.Now().Add(-d)
	inc.UpdatedAt, inc.StateChangedAt, inc.LastSignalAt = since, since, since
	return inc
}

// eccAlert is what vmalert sends for a double-bit ECC error of gpu on node.
func eccAlert(node, gpu string) types.Signal {
	sig, _ := detect.SignalFromAlert(detect.Alert{Status: "firing", StartsAt: time.Now(),
		Labels: map[string]string{"alertname": "GpuDoubleBitEccVolatile", "node": node, "UUID": gpu, "gpu": "0"}})
	return sig
}

// recurrence is the cause recorded when verification failed on a signal.
const recurrence = "verification failed: signal recurred during quiet window"

// sendXID79 is the agent on node-a reporting that GPU-1 fell off the bus, each
// time as a new event, taken from the outbox in the transaction of its item.
func sendXID79(c *Controller) error {
	ev := types.AgentEvent{EventID: fmt.Sprintf("ev-79-%d", time.Now().UnixNano()), Node: "node-a", GPUUUID: "GPU-1", XID: 79,
		Raw: "NVRM: Xid (PCI:0000:00:1e): 79", Timestamp: time.Now().UTC()}
	if err := c.HandleAgentEvent(httptest.NewRequest("POST", "/api/v1/events", nil), ev); err != nil {
		return err
	}
	c.drainEventOutbox(context.Background())
	return nil
}

// While the incident verifies the replacement, the machine it removed reports
// the incident's own fault again: its agent until the machine stops, vmalert
// from the exporter's last samples, and an alert rule that looks back over a
// window even after the cloud deleted the Node. That is not the fault coming
// back on the node that took its place.
func TestFaultOfTheRemovedMachineIsNoRecurrence(t *testing.T) {
	removals := map[string]func() *types.Incident{
		"add-first": func() *types.Incident { return replacing(types.StateVerifying, types.SuccessorReplaced) },
		"targeted delete": func() *types.Incident {
			return removingFirst(types.StateVerifying, 1, cloud.RemoveFirstDone, types.RemoveFirstDeleteConfirmed, machineOf("node-a", "uid-a"), "i-uid-a")
		},
		"GKE plan": func() *types.Incident {
			return removingFirst(types.StateVerifying, 0, cloud.RemoveFirstDone, types.RemoveFirstRestored, cloud.NodeIdentity{}, "i-uid-a")
		},
	}
	sources := map[string]struct {
		class  types.ProblemClass
		source types.SignalSource
		send   func(*Controller) error
	}{
		"agent": {types.ClassFellOffBus, types.SourceAgentEvent, func(c *Controller) error {
			return c.ingest(context.Background(), signal(types.ClassFellOffBus, "node-a", "GPU-1"))
		}},
		"agent, outbox": {types.ClassFellOffBus, types.SourceAgentEvent, sendXID79},
		"vmalert": {types.ClassECCDBE, eccAlert("node-a", "GPU-1").Source, func(c *Controller) error {
			return c.ingest(context.Background(), eccAlert("node-a", "GPU-1"))
		}},
	}
	for removal, incident := range removals {
		for source, s := range sources {
			for _, deleted := range []bool{false, true} {
				name := removal + ", " + source
				if deleted {
					name += ", Node deleted"
				}
				t.Run(name, func(t *testing.T) {
					inc := verifyingFor(incident(), time.Minute)
					inc.Target, inc.Class = types.Target{Node: "node-a", GPUUUID: "GPU-1"}, s.class
					c, st, rec, m := replacedNodeFixture(t, inc)
					if deleted {
						m.uids = map[string]string{}
					}
					ctx := context.Background()
					for range 2 {
						if err := s.send(c); err != nil {
							t.Fatal(err)
						}
					}
					if err := c.advance(ctx, mustIncident(t, st, inc.ID)); err != nil {
						t.Fatal(err)
					}

					after := mustIncident(t, st, inc.ID)
					if after.State != types.StateVerifying || !after.LastSignalAt.Equal(inc.LastSignalAt) || after.SignalSeen != inc.SignalSeen {
						t.Fatalf("state %s, signals %d, last signal moved %v: the removed machine's fault counted as a recurrence%s",
							after.State, after.SignalSeen, !after.LastSignalAt.Equal(inc.LastSignalAt), dump(trail(t, st, inc.ID)))
					}
					if len(rec.events) != 0 {
						t.Errorf("notified %+v, want nothing", rec.events)
					}
					uid, node := "uid-a", ""
					want := string(s.class) + " was reported again for node-a after this incident removed its machine. It is recorded here and does not count as a recurrence"
					if deleted {
						uid, node = "", "deleted"
						want = string(s.class) + " was reported again for node-a after this incident removed its machine and the cloud deleted its Node. It is recorded here and does not count as a recurrence"
					}
					got := replacedNodeSignals(t, st, inc.ID)
					if len(got) != 1 || got[0].Params["signal_class"] != string(s.class) || got[0].Params["signal_source"] != string(s.source) ||
						got[0].Params["signal_gpu_uuid"] != "GPU-1" || got[0].Params["signal_node_uid"] != uid || got[0].Params["signal_node"] != node {
						t.Fatalf("recorded %+v, want the fault once", got)
					}
					if got[0].Result != want {
						t.Errorf("result %q, want %q", got[0].Result, want)
					}
				})
			}
		}
	}
}

// An alert rule that looks back over a window fires for the removed machine
// after the cloud deleted its Node: NVLink errors of the last fifteen minutes,
// for one. While no Node of the name exists, such a signal is recorded on the
// replacement like those before the delete, once for each class and device,
// and opens nothing.
func TestSignalAfterTheNodeWasDeletedIsRecordedOnItsReplacement(t *testing.T) {
	inc := verifyingFor(replacing(types.StateVerifying, types.SuccessorReplaced), time.Minute)
	c, st, rec, m := replacedNodeFixture(t, inc)
	ctx := context.Background()
	nvlink := nvlinkAlert("node-a", "GPU-1")
	before := mustIncident(t, st, inc.ID)
	if err := c.ingest(ctx, eccAlert("node-a", "GPU-1")); err != nil {
		t.Fatal(err)
	}
	m.uids = map[string]string{}
	for _, sig := range []types.Signal{eccAlert("node-a", "GPU-1"), nvlink, nvlink} {
		if err := c.ingest(ctx, sig); err != nil {
			t.Fatal(err)
		}
	}

	if all := incidentsOn(t, st); len(all) != 1 {
		t.Fatalf("%d incidents, want only the replacement: %+v", len(all), all)
	}
	if len(rec.events) != 0 {
		t.Fatalf("notified %+v, want nothing", rec.events)
	}
	got := replacedNodeSignals(t, st, inc.ID)
	if len(got) != 2 {
		t.Fatalf("%d recorded signals, want ecc-dbe and nvlink once each: %+v", len(got), got)
	}
	ecc, nvl := got[0], got[1]
	if ecc.Params["signal_class"] != string(types.ClassECCDBE) || ecc.Params["signal_node_uid"] != "uid-a" || ecc.Params["signal_node"] != "" {
		t.Errorf("ecc-dbe recorded as %+v, want it once, with the Node read before the delete", ecc)
	}
	if nvl.Params["signal_class"] != string(types.ClassNVLink) || nvl.Params["signal_node"] != "deleted" ||
		nvl.Params["signal_node_uid"] != "" || nvl.Params["signal_gpu_uuid"] != "GPU-1" || nvl.Params["alertname"] != "GpuNvlinkCrcErrors" {
		t.Errorf("nvlink recorded as %+v", nvl)
	}
	if want := "nvlink was reported for node-a after this incident removed its machine and the cloud deleted its Node. It is recorded here and no separate incident was opened"; nvl.Result != want {
		t.Errorf("result %q, want %q", nvl.Result, want)
	}
	if after := mustIncident(t, st, inc.ID); after.Version != before.Version || after.SignalSeen != before.SignalSeen ||
		!after.LastSignalAt.Equal(before.LastSignalAt) || after.State != before.State {
		t.Errorf("the replacement changed from %+v to %+v", before, after)
	}
}

// accelerator-fault from node health goes to replacement in the cloud policy
// pack. Node health reports a fault again while its incident verifies, and
// the removed machine's Node keeps the condition, fresh for ten minutes after
// its last heartbeat, until the cloud deletes the Node.
func TestNodeHealthOfTheRemovedMachineIsNoRecurrence(t *testing.T) {
	c, st, plat, clock := healthFixture(t)
	ctx := context.Background()
	c.platform = struct {
		*healthPlatform
		*machines
	}{plat, &machines{uids: map[string]string{"trn-1": "uid-trn-1"}}}
	pin := machineOf("trn-1", "uid-trn-1")
	inc := verifyingFor(replacing(types.StateVerifying, types.SuccessorReplaced), time.Minute)
	inc.Target.Node, inc.Class, inc.CloudIdentity, inc.Successor.Instance = "trn-1", types.ClassAcceleratorFault, &pin, pin.InstanceID
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}

	plat.set(neuronNode(clock, "True", neuronDMA))
	for range 6 {
		c.pollNodeHealth(ctx)
		clock.Advance(10 * time.Second)
	}
	current, err := st.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.advance(ctx, current); err != nil {
		t.Fatal(err)
	}

	after, err := st.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.State != types.StateVerifying || !after.LastSignalAt.Equal(inc.LastSignalAt) {
		trail, _ := st.AuditTrail(ctx, inc.ID)
		t.Fatalf("state %s, last signal moved %v: the removed Node's fault counted as a recurrence%s",
			after.State, !after.LastSignalAt.Equal(inc.LastSignalAt), dump(trail))
	}
	got := replacedNodeSignals(t, st, inc.ID)
	if len(got) != 1 || got[0].Params["signal_class"] != string(types.ClassAcceleratorFault) ||
		got[0].Params["signal_source"] != string(types.SourceNodeHealth) || got[0].Params["signal_node_uid"] != "uid-trn-1" {
		t.Fatalf("recorded %+v, want accelerator-fault once", got)
	}
}

// The fault the incident verifies against is a recurrence whenever it may
// not be the removed machine's: from a new machine under the name, from a
// person, for a Node that could not be read, including a read that cannot
// tell whether the Node exists, or before any machine was removed.
func TestFaultThatMayNotBeTheRemovedMachinesIsARecurrence(t *testing.T) {
	manual := types.Signal{Target: types.Target{Node: "node-a", GPUUUID: "GPU-1"}, Class: types.ClassFellOffBus,
		Severity: types.SeverityCritical, Source: types.SourceManual}
	cases := []struct {
		name       string
		inc        *types.Incident
		uids       map[string]string
		readErr    error
		noObserver bool
		sig        types.Signal
	}{
		{name: "a new machine has the name", inc: replacing(types.StateVerifying, types.SuccessorReplaced), uids: map[string]string{"node-a": "uid-new"}},
		{name: "a new machine after the delete", inc: removingFirst(types.StateVerifying, 1, cloud.RemoveFirstDone, types.RemoveFirstDeleteConfirmed, machineOf("node-a", "uid-a"), "i-uid-a"), uids: map[string]string{"node-a": "uid-new"}},
		{name: "the Node cannot be read", inc: replacing(types.StateVerifying, types.SuccessorReplaced), readErr: errors.New("context deadline exceeded")},
		{name: "the cloud does not find the instance", inc: replacing(types.StateVerifying, types.SuccessorReplaced), readErr: errors.New("instance i-uid-a not found")},
		{name: "no live read of Nodes", inc: replacing(types.StateVerifying, types.SuccessorReplaced), noObserver: true},
		{name: "a person raised it", inc: replacing(types.StateVerifying, types.SuccessorReplaced), sig: manual},
		{name: "a person raised it after the Node was deleted", inc: replacing(types.StateVerifying, types.SuccessorReplaced), uids: map[string]string{}, sig: manual},
		{name: "no machine was removed", inc: replacing(types.StateVerifying, "")},
		{name: "no machine was removed, no Node", inc: replacing(types.StateVerifying, ""), uids: map[string]string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inc := verifyingFor(tc.inc, time.Minute)
			inc.Target = types.Target{Node: "node-a", GPUUUID: "GPU-1"}
			c, st, _, m := replacedNodeFixture(t, inc)
			if tc.uids != nil {
				m.uids = tc.uids
			}
			m.err = tc.readErr
			if tc.noObserver {
				c.platform = &basePlatform{}
			}
			sig := tc.sig
			if sig.Class == "" {
				sig = signal(types.ClassFellOffBus, "node-a", "GPU-1")
			}
			ctx := context.Background()
			if err := c.ingest(ctx, sig); err != nil {
				t.Fatal(err)
			}
			if err := c.advance(ctx, mustIncident(t, st, inc.ID)); err != nil {
				t.Fatal(err)
			}
			after := mustIncident(t, st, inc.ID)
			if entries := trail(t, st, inc.ID); after.State == types.StateVerifying || !auditHasParam(entries, "quarantine", "cause", recurrence) {
				t.Fatalf("state %s, want the verification failed on the recurrence%s", after.State, dump(entries))
			}
			if got := replacedNodeSignals(t, st, inc.ID); len(got) != 0 {
				t.Errorf("recorded as the removed machine's: %+v", got)
			}
		})
	}
}

// removedDuringIngest records that the replacing incident id removed its
// machine the first time ingest is between its read of the Node and the
// transaction, and from then on answers reads with uids, or fails them with
// readErr. It returns how many transactions ingest started.
func removedDuringIngest(t *testing.T, c *Controller, st *sqlite.Store, m *machines, id string, uids map[string]string, readErr error) *int {
	t.Helper()
	runs := 0
	c.signalNodeRead = func() {
		runs++
		if runs > 1 {
			return
		}
		inc := mustIncident(t, st, id)
		inc.State, inc.Successor.Outcome = types.StateVerifying, types.SuccessorReplaced
		if err := st.UpdateIncident(context.Background(), inc); err != nil {
			t.Fatal(err)
		}
		m.mmu.Lock()
		defer m.mmu.Unlock()
		if uids != nil {
			m.uids = uids
		}
		m.err = readErr
	}
	return &runs
}

// faultPaths send fell-off-bus for GPU-1 on node-a down each path of ingest:
// a signal straight from its source, and an agent event through the outbox.
var faultPaths = map[string]func(*Controller) error{
	"signal": func(c *Controller) error {
		return c.ingest(context.Background(), signal(types.ClassFellOffBus, "node-a", "GPU-1"))
	},
	"agent event": sendXID79,
}

// The replacement records that it removed the machine after ingest skipped
// the read of the Node, since no machine was removed yet, and before the
// transaction. The transaction stops, and ingest reads the Node and runs it
// again: taken without the Node, the fault would fail the verification. No
// Node of the name, deleted meanwhile, is the removed machine's as well. A
// Node that cannot be read then, or a new machine's, is the fault coming back
// as before.
func TestFaultOfAMachineRemovedDuringIngestIsNoRecurrence(t *testing.T) {
	cases := []struct {
		name       string
		uids       map[string]string
		readErr    error
		recurrence bool
		// uid and node are the signal_node_uid and signal_node of the record.
		uid, node string
	}{
		{name: "the removed machine's Node", uid: "uid-a"},
		{name: "the cloud deleted the Node", uids: map[string]string{}, node: "deleted"},
		{name: "a new machine has the name", uids: map[string]string{"node-a": "uid-new"}, recurrence: true},
		{name: "the Node cannot be read", readErr: errors.New("context deadline exceeded"), recurrence: true},
	}
	for path, ingest := range faultPaths {
		for _, tc := range cases {
			t.Run(path+", "+tc.name, func(t *testing.T) {
				inc := verifyingFor(replacing(types.StateExecuting, ""), time.Minute)
				inc.Target = types.Target{Node: "node-a", GPUUUID: "GPU-1"}
				c, st, rec, m := replacedNodeFixture(t, inc)
				runs := removedDuringIngest(t, c, st, m, inc.ID, tc.uids, tc.readErr)
				if err := ingest(c); err != nil {
					t.Fatal(err)
				}
				if err := c.advance(context.Background(), mustIncident(t, st, inc.ID)); err != nil {
					t.Fatal(err)
				}

				after := mustIncident(t, st, inc.ID)
				entries := trail(t, st, inc.ID)
				got := replacedNodeSignals(t, st, inc.ID)
				switch {
				case tc.recurrence:
					if after.State == types.StateVerifying || !auditHasParam(entries, "quarantine", "cause", recurrence) || len(got) != 0 {
						t.Fatalf("state %s, recorded %+v: want the verification failed on the recurrence%s", after.State, got, dump(entries))
					}
				case after.State != types.StateVerifying || !after.LastSignalAt.Equal(inc.LastSignalAt) || after.SignalSeen != inc.SignalSeen:
					t.Fatalf("state %s, signals %d, last signal moved %v: the removed machine's fault counted as a recurrence%s",
						after.State, after.SignalSeen, !after.LastSignalAt.Equal(inc.LastSignalAt), dump(entries))
				case len(got) != 1 || got[0].Params["signal_node_uid"] != tc.uid || got[0].Params["signal_node"] != tc.node ||
					got[0].Params["signal_source"] != string(types.SourceAgentEvent):
					t.Fatalf("recorded %+v, want the fault once", got)
				case len(rec.events) != 0:
					t.Errorf("notified %+v, want nothing", rec.events)
				}
				if *runs != 2 || m.reads != 1 {
					t.Fatalf("%d transactions, %d reads of the Node: want the skipped read made once the transaction stopped", *runs, m.reads)
				}
			})
		}
	}
}

// The cloud deletes the Node after ingest read it for the fault and before
// the transaction. The read was the removed machine's Node, and the fault is
// recorded with it: the transaction does not read the Node again.
func TestFaultWhoseNodeIsDeletedDuringIngestIsNoRecurrence(t *testing.T) {
	for path, ingest := range faultPaths {
		t.Run(path, func(t *testing.T) {
			inc := verifyingFor(replacing(types.StateVerifying, types.SuccessorReplaced), time.Minute)
			inc.Target = types.Target{Node: "node-a", GPUUUID: "GPU-1"}
			c, st, rec, m := replacedNodeFixture(t, inc)
			runs := 0
			c.signalNodeRead = func() {
				runs++
				m.mmu.Lock()
				defer m.mmu.Unlock()
				m.uids = map[string]string{}
			}
			if err := ingest(c); err != nil {
				t.Fatal(err)
			}
			if err := c.advance(context.Background(), mustIncident(t, st, inc.ID)); err != nil {
				t.Fatal(err)
			}

			after := mustIncident(t, st, inc.ID)
			if after.State != types.StateVerifying || !after.LastSignalAt.Equal(inc.LastSignalAt) || after.SignalSeen != inc.SignalSeen {
				t.Fatalf("state %s, signals %d, last signal moved %v: the removed machine's fault counted as a recurrence%s",
					after.State, after.SignalSeen, !after.LastSignalAt.Equal(inc.LastSignalAt), dump(trail(t, st, inc.ID)))
			}
			got := replacedNodeSignals(t, st, inc.ID)
			if len(got) != 1 || got[0].Params["signal_node_uid"] != "uid-a" || got[0].Params["signal_node"] != "" {
				t.Fatalf("recorded %+v, want the fault once, with the Node read before the delete", got)
			}
			if len(rec.events) != 0 {
				t.Errorf("notified %+v, want nothing", rec.events)
			}
			if runs != 1 || m.reads != 1 {
				t.Fatalf("%d transactions, %d reads of the Node: want one of each", runs, m.reads)
			}
		})
	}
}

// A signal of another class finds its own incident open when ingest skips
// the read of the Node, and that incident ended by the transaction, while
// the replacement removed the machine. The transaction stops for the Node,
// and the signal is recorded on the replacement instead of opening an
// incident.
func TestSignalWhoseIncidentEndedDuringIngestIsRecordedOnItsReplacement(t *testing.T) {
	c, st, rec, m := replacedNodeFixture(t, verifyingFor(replacing(types.StateExecuting, ""), time.Minute))
	ctx := context.Background()
	ecc := &types.Incident{ID: "ecc", Target: types.Target{Node: "node-a", GPUUUID: "GPU-1"}, Class: types.ClassECCDBE,
		State: types.StateObserving, Playbook: "observe", SignalSeen: 1,
		OpenedAt: replacedAt, UpdatedAt: replacedAt, StateChangedAt: replacedAt, LastSignalAt: replacedAt}
	if err := st.CreateIncident(ctx, ecc); err != nil {
		t.Fatal(err)
	}
	runs := 0
	c.signalNodeRead = func() {
		runs++
		if runs > 1 {
			return
		}
		for id, change := range map[string]func(*types.Incident){
			"ecc": func(inc *types.Incident) { inc.State = types.StateResolved },
			"replacing": func(inc *types.Incident) {
				inc.State, inc.Successor.Outcome = types.StateVerifying, types.SuccessorReplaced
			},
		} {
			inc := mustIncident(t, st, id)
			change(inc)
			if err := st.UpdateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
		}
	}

	if err := c.ingest(ctx, eccAlert("node-a", "GPU-1")); err != nil {
		t.Fatal(err)
	}
	if all := incidentsOn(t, st); len(all) != 2 {
		t.Fatalf("%d incidents, want no new one: %+v", len(all), all)
	}
	got := replacedNodeSignals(t, st, "replacing")
	if len(got) != 1 || got[0].Params["signal_class"] != string(types.ClassECCDBE) || got[0].Params["signal_node_uid"] != "uid-a" {
		t.Fatalf("recorded %+v, want ecc-dbe once on the replacement", got)
	}
	if len(rec.events) != 0 {
		t.Errorf("notified %+v, want nothing", rec.events)
	}
	if runs != 2 || m.reads != 1 {
		t.Fatalf("%d transactions, %d reads of the Node: want the skipped read made once the transaction stopped", runs, m.reads)
	}
}

// nvlinkAlert is what vmalert sends for NVLink errors of gpu on node over the
// last fifteen minutes.
func nvlinkAlert(node, gpu string) types.Signal {
	sig, _ := detect.SignalFromAlert(detect.Alert{Status: "firing", StartsAt: time.Now(),
		Labels: map[string]string{"alertname": "GpuNvlinkCrcErrors", "node": node, "UUID": gpu, "gpu": "0"}})
	return sig
}

// unchanged reports whether after, read from the store, is still the incident
// before: a recorded signal changes only its audit trail.
func unchanged(before, after *types.Incident) bool {
	resolved := before.ResolvedAt == nil && after.ResolvedAt == nil ||
		before.ResolvedAt != nil && after.ResolvedAt != nil && before.ResolvedAt.Equal(*after.ResolvedAt)
	return resolved && after.Version == before.Version && after.State == before.State && after.SignalSeen == before.SignalSeen &&
		after.UpdatedAt.Equal(before.UpdatedAt) && after.StateChangedAt.Equal(before.StateChangedAt) && after.LastSignalAt.Equal(before.LastSignalAt)
}

// The removed machine goes on reporting after its incident went to a person
// or ended: alert rules that look back over a window, after the cloud deleted
// its Node, and whatever reads the Node until then. For
// replacedNodeSignalWindow, while no Node of the name exists or the Node is
// still the machine's and not Ready or being deleted, each class and device
// it reports is recorded once on that incident, which stays as it was.
// Nothing opens and nobody is notified.
func TestSignalOfAMachineRemovedBeforeIsRecordedOnItsIncident(t *testing.T) {
	removals := map[string]func() *types.Incident{
		"add-first": func() *types.Incident { return replacing(types.StateVerifying, types.SuccessorReplaced) },
		"targeted delete": func() *types.Incident {
			return removingFirst(types.StateVerifying, 1, cloud.RemoveFirstDone, types.RemoveFirstDeleteConfirmed, machineOf("node-a", "uid-a"), "i-uid-a")
		},
		"GKE plan": func() *types.Incident {
			return removingFirst(types.StateVerifying, 0, cloud.RemoveFirstDone, types.RemoveFirstRestored, cloud.NodeIdentity{}, "i-uid-a")
		},
	}
	ends := []struct {
		state types.IncidentState
		ago   time.Duration
	}{
		{types.StateNeedsHuman, replacedNodeSignalWindow - time.Minute},
		{types.StateResolved, time.Minute},
		{types.StateResolved, replacedNodeSignalWindow - time.Minute},
		{types.StateExpired, 30 * time.Minute},
		{types.StateSuperseded, 30 * time.Minute},
	}
	nodes := []struct {
		name    string
		set     func(*machines)
		deleted bool
	}{
		{"Node deleted", func(m *machines) { m.uids = map[string]string{} }, true},
		{"Node not Ready", func(m *machines) { m.notReady = map[string]bool{"node-a": true} }, false},
		{"Node being deleted", func(m *machines) { m.deleting = map[string]bool{"node-a": true} }, false},
	}
	for removal, incident := range removals {
		for _, end := range ends {
			for _, n := range nodes {
				t.Run(fmt.Sprintf("%s, %s %s ago, %s", removal, end.state, end.ago, n.name), func(t *testing.T) {
					inc := incident()
					c, st, rec, m := replacedNodeFixture(t, inc)
					before := endIncident(t, st, inc.ID, end.state, end.ago)
					n.set(m)
					ctx := context.Background()
					for _, sig := range []types.Signal{agentDown("node-a"), agentDown("node-a"), nvlinkAlert("node-a", "GPU-1"), nvlinkAlert("node-a", "GPU-1")} {
						if err := c.ingest(ctx, sig); err != nil {
							t.Fatal(err)
						}
					}

					if all := incidentsOn(t, st); len(all) != 1 {
						t.Fatalf("%d incidents, want only the replacement: %+v", len(all), all)
					}
					if len(rec.events) != 0 {
						t.Fatalf("notified %+v, want nothing", rec.events)
					}
					got := replacedNodeSignals(t, st, inc.ID)
					if len(got) != 2 {
						t.Fatalf("%d recorded signals, want agent-down and nvlink once each: %+v", len(got), got)
					}
					uid, node, deleted := "uid-a", "", ""
					if n.deleted {
						uid, node, deleted = "", "deleted", " and the cloud deleted its Node"
					}
					for i, class := range []types.ProblemClass{types.ClassAgentDown, types.ClassNVLink} {
						e := got[i]
						if e.Params["signal_class"] != string(class) || e.Params["signal_node_uid"] != uid || e.Params["signal_node"] != node ||
							e.FromState != end.state || e.ToState != end.state || e.Actor != "system" {
							t.Errorf("%s recorded as %+v", class, e)
						}
						if want := string(class) + " was reported for node-a after this incident removed its machine" + deleted + ". It is recorded here and no separate incident was opened"; e.Result != want {
							t.Errorf("result %q, want %q", e.Result, want)
						}
					}
					if after := mustIncident(t, st, inc.ID); !unchanged(before, after) {
						t.Errorf("the incident changed from %+v to %+v", before, after)
					}
				})
			}
		}
	}
}

// The removed machine reports the incident's fault again after the incident
// ended. There is no verification left for it to fail, and it opens no
// incident of its own, down either path of ingest. An incident that waits
// for a person takes its fault as it always has.
func TestFaultOfAMachineRemovedBeforeOpensNothing(t *testing.T) {
	for path, ingest := range faultPaths {
		for _, deleted := range []bool{false, true} {
			name := path + ", Node not Ready"
			if deleted {
				name = path + ", Node deleted"
			}
			t.Run(name, func(t *testing.T) {
				inc := replacing(types.StateVerifying, types.SuccessorReplaced)
				inc.Target = types.Target{Node: "node-a", GPUUUID: "GPU-1"}
				c, st, rec, m := replacedNodeFixture(t, inc)
				before := endIncident(t, st, inc.ID, types.StateResolved, 10*time.Minute)
				m.notReady = map[string]bool{"node-a": true}
				uid, node, how := "uid-a", "", ""
				if deleted {
					m.uids = map[string]string{}
					uid, node, how = "", "deleted", " and the cloud deleted its Node"
				}
				for range 2 {
					if err := ingest(c); err != nil {
						t.Fatal(err)
					}
				}

				if all := incidentsOn(t, st); len(all) != 1 {
					t.Fatalf("%d incidents, want only the replacement: %+v", len(all), all)
				}
				if len(rec.events) != 0 {
					t.Fatalf("notified %+v, want nothing", rec.events)
				}
				got := replacedNodeSignals(t, st, inc.ID)
				if len(got) != 1 || got[0].Params["signal_class"] != string(types.ClassFellOffBus) || got[0].Params["signal_source"] != string(types.SourceAgentEvent) ||
					got[0].Params["signal_gpu_uuid"] != "GPU-1" || got[0].Params["signal_node_uid"] != uid || got[0].Params["signal_node"] != node {
					t.Fatalf("recorded %+v, want the fault once", got)
				}
				if want := string(types.ClassFellOffBus) + " was reported for node-a after this incident removed its machine" + how + ". It is recorded here and no separate incident was opened"; got[0].Result != want {
					t.Errorf("result %q, want %q", got[0].Result, want)
				}
				if after := mustIncident(t, st, inc.ID); !unchanged(before, after) {
					t.Errorf("the incident changed from %+v to %+v", before, after)
				}
			})
		}
	}

	t.Run("waiting for a person", func(t *testing.T) {
		inc := replacing(types.StateVerifying, types.SuccessorReplaced)
		inc.Target = types.Target{Node: "node-a", GPUUUID: "GPU-1"}
		c, st, _, m := replacedNodeFixture(t, inc)
		before := endIncident(t, st, inc.ID, types.StateNeedsHuman, 10*time.Minute)
		m.notReady = map[string]bool{"node-a": true}
		if err := c.ingest(context.Background(), signal(types.ClassFellOffBus, "node-a", "GPU-1")); err != nil {
			t.Fatal(err)
		}
		after := mustIncident(t, st, inc.ID)
		if after.State != types.StateNeedsHuman || after.SignalSeen != before.SignalSeen+1 || len(incidentsOn(t, st)) != 1 {
			t.Fatalf("state %s, %d signals after %d: want the fault taken by the incident as before", after.State, after.SignalSeen, before.SignalSeen)
		}
		if got := replacedNodeSignals(t, st, inc.ID); len(got) != 0 {
			t.Errorf("recorded %+v, want the fault taken as before", got)
		}
	})
}

// The replacement removes the machine and ends after ingest skipped the read
// of the Node for its fault, and before the transaction. The transaction
// stops for the Node, and the fault is recorded on the ended replacement. The
// transaction applies the rule of the state it finds: a Node read Ready while
// the replacement was worked on is taken as before once it has ended.
func TestSignalWhoseReplacementEndedDuringIngestIsTakenByTheEndedRule(t *testing.T) {
	for path, ingest := range faultPaths {
		t.Run(path, func(t *testing.T) {
			inc := verifyingFor(replacing(types.StateExecuting, ""), time.Minute)
			inc.Target = types.Target{Node: "node-a", GPUUUID: "GPU-1"}
			c, st, rec, m := replacedNodeFixture(t, inc)
			runs := 0
			c.signalNodeRead = func() {
				runs++
				if runs > 1 {
					return
				}
				ended := mustIncident(t, st, inc.ID)
				now := time.Now()
				ended.State, ended.Successor.Outcome = types.StateResolved, types.SuccessorReplaced
				ended.UpdatedAt, ended.StateChangedAt, ended.ResolvedAt = now, now, &now
				if err := st.UpdateIncident(context.Background(), ended); err != nil {
					t.Fatal(err)
				}
				m.mmu.Lock()
				defer m.mmu.Unlock()
				m.uids = map[string]string{}
			}
			if err := ingest(c); err != nil {
				t.Fatal(err)
			}

			if all := incidentsOn(t, st); len(all) != 1 {
				t.Fatalf("%d incidents, want no new one: %+v", len(all), all)
			}
			got := replacedNodeSignals(t, st, inc.ID)
			if len(got) != 1 || got[0].Params["signal_node"] != "deleted" || got[0].FromState != types.StateResolved {
				t.Fatalf("recorded %+v, want the fault once on the ended replacement", got)
			}
			if len(rec.events) != 0 {
				t.Errorf("notified %+v, want nothing", rec.events)
			}
			if runs != 2 || m.reads != 1 {
				t.Fatalf("%d transactions, %d reads of the Node: want the skipped read made once the transaction stopped", runs, m.reads)
			}
		})
	}

	t.Run("a Node read Ready while it verified", func(t *testing.T) {
		inc := verifyingFor(replacing(types.StateVerifying, types.SuccessorReplaced), time.Minute)
		c, st, rec, _ := replacedNodeFixture(t, inc)
		ended := false
		c.signalNodeRead = func() {
			if !ended {
				ended = true
				endIncident(t, st, inc.ID, types.StateResolved, 0)
			}
		}
		ctx := context.Background()
		if err := c.ingest(ctx, agentDown("node-a")); err != nil {
			t.Fatal(err)
		}
		if _, err := st.GetOpenIncident(ctx, types.Target{Node: "node-a"}, types.ClassAgentDown); err != nil {
			t.Fatalf("no incident opened for agent-down: %v", err)
		}
		if got := replacedNodeSignals(t, st, inc.ID); len(got) != 0 {
			t.Errorf("recorded on the ended replacement: %+v", got)
		}
		if !rec.hasMessage("incident opened: agent-down on node-a") {
			t.Errorf("no notification, got %+v", rec.events)
		}
	})
}

// A signal recorded on an ended incident changes nothing that is read from
// it: the incident, the recovery report, the evidence of its repair, when the
// node that replaced it was verified and whether recovery was available stay
// as they were. Retention deletes the incident, the record with it, when it
// would have without the record.
func TestSignalRecordedAfterTheEndShiftsNothing(t *testing.T) {
	now := time.Now()
	inc := replacing(types.StateVerifying, types.SuccessorReplaced)
	inc.OpenedAt, inc.LastSignalAt = now.Add(-3*time.Hour), now.Add(-3*time.Hour)
	c, st, _, m := replacedNodeFixture(t, inc)
	ctx := context.Background()
	for _, e := range []*types.AuditEntry{
		{Time: now.Add(-150 * time.Minute), FromState: types.StateEvaluating, ToState: types.StateEvaluating, Actor: "system", Action: "recovery-available",
			Result: "the policy allows a replacement"},
		{Time: now.Add(-2 * time.Hour), FromState: types.StateEvaluating, ToState: types.StateExecuting, Actor: "system", Action: "execute-step",
			Result: "step-outcome: executing platform.replace_node"},
		{Time: now.Add(-30 * time.Minute), FromState: types.StateVerifying, ToState: types.StateResolved, Actor: "system", Action: "resolve",
			Params: map[string]string{"infrastructure_evidence": "verified_replacement_node", "replacement_node": "node-new",
				"replacement_node_uid": "uid-new", "replacement_correlation": "successor"}},
	} {
		e.IncidentID = inc.ID
		if err := st.AppendAudit(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	before := endIncident(t, st, inc.ID, types.StateResolved, 30*time.Minute)
	report := func() *types.RecoveryReport {
		t.Helper()
		r, err := c.RecoveryReport(ctx, 24*time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		r.From, r.To = time.Time{}, time.Time{}
		return r
	}
	beforeReport := report()
	if beforeReport.Recovered != 1 {
		t.Fatalf("the report counts %d recovered, want the replacement: %+v", beforeReport.Recovered, beforeReport)
	}
	beforeSteps, err := st.VerifiedStepResults(ctx, []string{inc.ID})
	if err != nil {
		t.Fatal(err)
	}
	beforeTrail := trail(t, st, inc.ID)
	if types.VerifiedInfrastructureTime(beforeTrail) == nil || types.RecoveryAvailabilityFromAudit(beforeTrail) == nil {
		t.Fatalf("the trail has no verified replacement or no recovery availability to compare%s", dump(beforeTrail))
	}

	m.uids = map[string]string{}
	if err := c.ingest(ctx, nvlinkAlert("node-a", "GPU-1")); err != nil {
		t.Fatal(err)
	}
	afterTrail := trail(t, st, inc.ID)
	if len(afterTrail) != len(beforeTrail)+1 || afterTrail[len(afterTrail)-1].Action != replacedNodeSignalAction {
		t.Fatalf("want the signal recorded last%s", dump(afterTrail))
	}

	if after := mustIncident(t, st, inc.ID); !unchanged(before, after) {
		t.Errorf("the incident changed from %+v to %+v", before, after)
	}
	if got := report(); !reflect.DeepEqual(got, beforeReport) {
		t.Errorf("the report changed from %+v to %+v", beforeReport, got)
	}
	if got, err := st.VerifiedStepResults(ctx, []string{inc.ID}); err != nil || !reflect.DeepEqual(got, beforeSteps) {
		t.Errorf("the evidence of the repair changed from %v to %v (%v)", beforeSteps, got, err)
	}
	if got, want := types.VerifiedInfrastructureTime(afterTrail), types.VerifiedInfrastructureTime(beforeTrail); got == nil || !got.Equal(*want) {
		t.Errorf("the node that replaced it was verified at %v, before the record at %v", got, want)
	}
	if got, want := types.RecoveryAvailabilityFromAudit(afterTrail), types.RecoveryAvailabilityFromAudit(beforeTrail); !reflect.DeepEqual(got, want) {
		t.Errorf("recovery availability changed from %+v to %+v", want, got)
	}

	// Retention counts from the incident's last change, which the record is
	// not: forty minutes keep the incident that ended thirty minutes ago,
	// twenty delete it with the record.
	if _, err := st.Prune(ctx, 0, 40*time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetIncident(ctx, inc.ID); err != nil {
		t.Fatalf("a retention of forty minutes deleted the incident: %v", err)
	}
	stats, err := st.Prune(ctx, 0, 20*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetIncident(ctx, inc.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a retention of twenty minutes kept the incident: %v", err)
	}
	if stats.Incidents != 1 || stats.Audit != int64(len(afterTrail)) {
		t.Errorf("pruned %d incidents and %d audit entries, want the incident and its %d entries", stats.Incidents, stats.Audit, len(afterTrail))
	}
}

// The webhook drops an alert for a node Kubernetes deleted unless an incident
// removed its machine and still takes what is reported for it.
func TestRemovedMachineOfSaysWhichIncidentTakesTheAlertsOfADeletedNode(t *testing.T) {
	ctx := context.Background()
	c, _, _, _ := replacedNodeFixture(t, replacing(types.StateVerifying, types.SuccessorReplaced))
	if takes, err := c.RemovedMachineOf(ctx, "node-a"); err != nil || !takes {
		t.Error("an incident verifying the replacement of node-a's machine does not take its alerts")
	}
	if takes, err := c.RemovedMachineOf(ctx, "node-b"); err != nil || takes {
		t.Error("node-b, with no incident, takes alerts of an incident")
	}

	c, _, _, _ = replacedNodeFixture(t, replacing(types.StateVerifying, ""))
	if takes, err := c.RemovedMachineOf(ctx, "node-a"); err != nil || takes {
		t.Error("an incident that removed no machine takes the alerts of its node")
	}

	ended := replacing(types.StateResolved, types.SuccessorReplaced)
	long := time.Now().Add(-replacedNodeSignalWindow - time.Minute)
	ended.ResolvedAt, ended.StateChangedAt, ended.UpdatedAt = &long, long, long
	c, _, _, _ = replacedNodeFixture(t, ended)
	if takes, err := c.RemovedMachineOf(ctx, "node-a"); err != nil || takes {
		t.Error("an incident resolved longer ago than the window takes the alerts of its node")
	}

	recent := replacing(types.StateResolved, types.SuccessorReplaced)
	now := time.Now().Add(-time.Minute)
	recent.ResolvedAt, recent.StateChangedAt, recent.UpdatedAt = &now, now, now
	c, _, _, _ = replacedNodeFixture(t, recent)
	if takes, err := c.RemovedMachineOf(ctx, "node-a"); err != nil || !takes {
		t.Error("an incident resolved a minute ago does not take the alerts of its node")
	}
}
