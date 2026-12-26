// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/detect"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// aggregateDBEAlert is GpuDoubleBitEccAggregate for GPU 3 of n1 as
// Alertmanager posts it, mapped by the webhook's own table.
func aggregateDBEAlert(t *testing.T) types.Signal {
	t.Helper()
	sig, ok := detect.SignalFromAlert(detect.Alert{
		Status: "firing",
		Labels: map[string]string{
			"alertname": "GpuDoubleBitEccAggregate", "node": "n1", "UUID": "GPU-1", "gpu": "3", "severity": "warning",
		},
		Annotations: map[string]string{"summary": "Aggregate DBE count high on n1 GPU 3"},
		StartsAt:    time.Now().Add(-time.Hour),
	})
	if !ok {
		t.Fatal("GpuDoubleBitEccAggregate maps to no class")
	}
	return sig
}

// historyFixture is a live controller whose policies bind ecc-dbe-history,
// with a threshold, to the ladder that cordons, and ecc-dbe to the same
// ladder. It has no platform: a cordon or drain would panic.
func historyFixture(t *testing.T) (*Controller, *sqlite.Store, *recordingNotifier) {
	t.Helper()
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.UpsertNode(context.Background(), &types.Node{Name: "n1", UID: "uid-1"}); err != nil {
		t.Fatal(err)
	}
	book := &playbook.Playbook{Name: "drain-and-reset", Target: "node", Steps: []playbook.Step{
		{Name: "cordon", Action: "platform.cordon"},
		{Name: "drain", Action: "platform.drain", Approval: "required"},
	}}
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{"drain-and-reset": book}, []playbook.Policy{
		{Name: "history", Class: types.ClassECCDBEHistory, Playbook: "drain-and-reset", Params: map[string]string{"threshold": "2"}},
		{Name: "ecc-dbe", Class: types.ClassECCDBE, Playbook: "drain-and-reset"},
	})
	if err != nil {
		t.Fatal(err)
	}
	notifier := &recordingNotifier{}
	c := New(st, st, engine, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 8, MaxConcurrentReboots: 8}),
		safety.NewFlapDetector(3, 24*time.Hour), nil, nil, notifier, slog.New(slog.NewTextHandler(io.Discard, nil)))
	return c, st, notifier
}

// openedNoticeOf returns the text of the one notification that sig sends. The
// stored copy, which goes out when the sending fails, must hold the same text.
func openedNoticeOf(t *testing.T, sig types.Signal) string {
	t.Helper()
	c, st, notifier := historyFixture(t)
	c.store = noticeKeepingStore{st}
	if err := c.ingest(context.Background(), sig); err != nil {
		t.Fatal(err)
	}
	if len(notifier.events) != 1 || notifier.events[0].Kind != notify.EventOpened {
		t.Fatalf("notifications = %+v, want only the opened one", notifier.events)
	}
	stored := waitingNotices(t, st)
	if len(stored) != 1 || stored[0].Message != notifier.events[0].Message {
		t.Fatalf("stored notices = %+v, want one with the sent text %q", stored, notifier.events[0].Message)
	}
	return notifier.events[0].Message
}

// An alert can name a GPU by UUID and carry no usable index. The notice then
// names the GPU by UUID only: index 0 would be another GPU. An index that the
// source did send stays, 0 included.
func TestOpenedNoticeNamesOnlyAKnownGPUIndex(t *testing.T) {
	const opened = "incident opened: ecc-dbe-history on n1 (playbook: drain-and-reset), "
	for _, tc := range []struct {
		name string
		gpu  string // the alert's gpu label; "none" leaves the label out
		want string
	}{
		{"no label", "none", "GPU GPU-1. The"},
		{"empty label", "", "GPU GPU-1. The"},
		{"no number", "nvidia0", "GPU GPU-1. The"},
		{"beyond 32 bits", "4294967296", "GPU GPU-1. The"},
		{"negative", "-1", "GPU GPU-1. The"},
		{"zero", "0", "GPU 0 (GPU-1). The"},
		{"three", "3", "GPU 3 (GPU-1). The"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			labels := map[string]string{"alertname": "GpuDoubleBitEccAggregate", "node": "n1", "UUID": "GPU-1", "gpu": tc.gpu}
			if tc.gpu == "none" {
				delete(labels, "gpu")
			}
			sig, ok := detect.SignalFromAlert(detect.Alert{Status: "firing", Labels: labels, StartsAt: time.Now()})
			if !ok {
				t.Fatal("GpuDoubleBitEccAggregate maps to no class")
			}
			if got := openedNoticeOf(t, sig); !strings.HasPrefix(got, opened+tc.want) {
				t.Errorf("notice %q, want it to start with %q", got, opened+tc.want)
			}
		})
	}
	// An agent says -1 when it names no GPU by index.
	for index, want := range map[int]string{-1: "GPU GPU-1. The", 0: "GPU 0 (GPU-1). The"} {
		sig := types.Signal{
			Target: types.Target{Node: "n1", GPUUUID: "GPU-1", GPUIndex: index},
			Class:  types.ClassECCDBEHistory, Source: types.SourceAgentEvent, ObservedAt: time.Now(),
		}
		if got := openedNoticeOf(t, sig); !strings.HasPrefix(got, opened+want) {
			t.Errorf("agent index %d: notice %q, want it to start with %q", index, got, opened+want)
		}
	}
}

// Alertmanager repeats the alert every 4 hours for as long as the count stays
// above the threshold. A day of repeats joins one incident that stays in
// OBSERVING, past the policy's threshold, and sends one notification. Once
// the alert has stopped for the observation window, the incident resolves.
func TestECCDBEHistoryRepeatsKeepOneQuietIncident(t *testing.T) {
	c, st, notifier := historyFixture(t)
	ctx := context.Background()
	for range 7 {
		if err := c.ingest(ctx, aggregateDBEAlert(t)); err != nil {
			t.Fatal(err)
		}
		for range 3 {
			c.reconcile(ctx)
		}
	}
	incidents, err := st.ListIncidents(ctx, store.IncidentFilter{Node: "n1"})
	if err != nil || len(incidents) != 1 {
		t.Fatalf("incidents = %v, %v; want one", incidents, err)
	}
	inc := incidents[0]
	if inc.Class != types.ClassECCDBEHistory || inc.State != types.StateObserving || inc.SignalSeen != 7 || inc.StepIndex != 0 {
		t.Fatalf("incident = %s %s signals %d step %d, want ecc-dbe-history in OBSERVING with 7 signals and no step",
			inc.Class, inc.State, inc.SignalSeen, inc.StepIndex)
	}
	if len(notifier.approvals) != 0 {
		t.Fatalf("approval requests %v", notifier.approvals)
	}
	if len(notifier.events) != 1 || notifier.events[0].Kind != notify.EventOpened {
		t.Fatalf("notifications = %+v, want only the opened one", notifier.events)
	}
	reason, _ := detect.ObserveOnly(types.ClassECCDBEHistory)
	message := notifier.events[0].Message
	for _, part := range []string{
		"incident opened: ecc-dbe-history on n1 (playbook: drain-and-reset), GPU 3 (GPU-1). ",
		"The" + strings.TrimPrefix(reason, "the") + ". ",
		"KubeNeuron takes no action on the node. ",
		detect.ObserveOnlyAdvice(types.ClassECCDBEHistory),
	} {
		if !strings.Contains(message, part) {
			t.Errorf("opened notification %q lacks %q", message, part)
		}
	}
	trail, err := st.AuditTrail(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range trail {
		if e.ToState != types.StateOpen && e.ToState != types.StateObserving {
			t.Errorf("audit row leaves OBSERVING: %+v", e)
		}
	}

	// The alert stopped: no repeat for longer than the observation window.
	inc.UpdatedAt = time.Now().Add(-25 * time.Hour)
	if err := st.UpdateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	c.reconcile(ctx)
	if got, err := st.GetIncident(ctx, inc.ID); err != nil || got.State != types.StateResolved {
		t.Fatalf("after the window: %+v, %v; want RESOLVED", got, err)
	}
	if !notifier.hasMessage("observed incident resolved: quiet for 24 hours") {
		t.Fatalf("notifications = %+v, want the quiet resolution", notifier.events)
	}
}

// The lifetime count and a double-bit error now are two incidents. An ecc-dbe
// incident the alert opened before this release keeps its signals and its
// state: repeats of the alert go to the new class.
func TestECCDBEHistoryIsAnIncidentOfItsOwn(t *testing.T) {
	c, st, _ := historyFixture(t)
	ctx := context.Background()
	before := aggregateDBEAlert(t)
	before.Class = types.ClassECCDBE // how v1.0.0-rc.2 mapped the alert
	if err := c.ingest(ctx, before); err != nil {
		t.Fatal(err)
	}
	old, err := st.ListIncidents(ctx, store.IncidentFilter{Node: "n1"})
	if err != nil || len(old) != 1 {
		t.Fatalf("incidents = %v, %v", old, err)
	}
	old[0].State = types.StateAwaitingApproval
	if err := st.UpdateIncident(ctx, old[0]); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		if err := c.ingest(ctx, aggregateDBEAlert(t)); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.ingest(ctx, signal(types.ClassECCDBE, "n1", "GPU-1")); err != nil { // XID 48 from the agent
		t.Fatal(err)
	}
	incidents, err := st.ListIncidents(ctx, store.IncidentFilter{Node: "n1"})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[types.ProblemClass]int{}
	for _, inc := range incidents {
		seen[inc.Class] = inc.SignalSeen
		if inc.ID == old[0].ID && inc.State != types.StateAwaitingApproval {
			t.Errorf("the earlier ecc-dbe incident moved to %s", inc.State)
		}
	}
	if len(incidents) != 2 || seen[types.ClassECCDBEHistory] != 2 || seen[types.ClassECCDBE] != 2 {
		t.Fatalf("signals by class = %v over %d incidents; want ecc-dbe-history with the 2 repeats and "+
			"the earlier ecc-dbe with its alert and the agent's report", seen, len(incidents))
	}
}

// The degraded mark belongs to the incidents that report a fault now. A
// lifetime count neither places it nor keeps it, and its incident opening and
// closing does not take away the mark another incident holds, in the
// transition or in the janitor.
func TestLifetimeCountNeitherPlacesNorKeepsTheDegradedMark(t *testing.T) {
	c, st, p, _ := ownedTaintFixture(t, enabledTaint())
	ctx := context.Background()
	real := openIncident(t, st, "real", "n1", types.StateOpen, types.ClassECCDBE)
	if err := c.transition(ctx, real, types.StateEvaluating, "system", "evaluate", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.marked("n1"); !ok {
		t.Fatal("the ecc-dbe incident did not mark its node")
	}
	applied := p.applied

	history := openIncident(t, st, "history", "n1", types.StateOpen, types.ClassECCDBEHistory)
	if err := c.transition(ctx, history, types.StateObserving, "system", "observe-only", "", nil); err != nil {
		t.Fatal(err)
	}
	if err := c.transition(ctx, history, types.StateResolved, "system", "observe-quiet", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.marked("n1"); !ok || p.applied != applied || p.removed != 0 {
		t.Fatalf("marked %v, applied %d (was %d), removed %d: the lifetime count touched the mark", ok, p.applied, applied, p.removed)
	}

	reopened := openIncident(t, st, "history-2", "n1", types.StateObserving, types.ClassECCDBEHistory)
	c.reconcileDegradedTaints(ctx)
	if _, ok := p.marked("n1"); !ok {
		t.Fatal("the janitor took away the mark the ecc-dbe incident holds")
	}
	if !slices.Equal(p.owners["n1"], []string{"real"}) {
		t.Fatalf("owners = %v, want only the ecc-dbe incident", p.owners["n1"])
	}

	// The ecc-dbe incident ends: the open lifetime count keeps no mark.
	if err := c.transition(ctx, real, types.StateResolved, "system", "resolve", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.marked("n1"); ok {
		t.Fatal("the mark stayed for the lifetime count")
	}
	c.reconcileDegradedTaints(ctx)
	if _, ok := p.marked("n1"); ok {
		t.Fatalf("the janitor marked the node of %s", reopened.Class)
	}

	// A mark left on a node whose only open incident is a lifetime count is
	// stale, and the janitor removes it.
	p.mark("n1", "PreferNoSchedule")
	c.reconcileDegradedTaints(ctx)
	if _, ok := p.marked("n1"); ok {
		t.Fatal("the janitor kept a mark for the lifetime count")
	}
}
