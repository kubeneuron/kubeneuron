// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// unreadable is the store with the reads of one node and of one incident's
// audit trail failing.
type unreadable struct {
	store.Store
	node, trail string
}

func (s *unreadable) GetNode(ctx context.Context, name string) (*types.Node, error) {
	if name == s.node {
		return nil, errors.New("database is locked")
	}
	return s.Store.GetNode(ctx, name)
}

func (s *unreadable) DecisionTrail(ctx context.Context, id string) ([]*types.AuditEntry, error) {
	if id == s.trail {
		return nil, errors.New("database is locked")
	}
	return s.Store.DecisionTrail(ctx, id)
}

func (s *unreadable) AuditMatches(ctx context.Context, id string, f store.AuditFilter) ([]*types.AuditEntry, error) {
	if id == s.trail {
		return nil, errors.New("database is locked")
	}
	return s.Store.AuditMatches(ctx, id, f)
}

// heartbeat records that the node's agent last registered at seen, as
// RegisterNode does.
func heartbeat(t *testing.T, st *sqlite.Store, node string, seen time.Time) {
	t.Helper()
	if err := st.UpsertNode(context.Background(), &types.Node{Name: node, UID: node + "-uid", AgentLastSeen: seen}); err != nil {
		t.Fatal(err)
	}
}

// alertStartedAt is KubeNeuronAgentDown for node, firing since start.
func alertStartedAt(node string, start time.Time) types.Signal {
	sig := agentDown(node)
	sig.ObservedAt = start
	return sig
}

// When spec.agent.nodeSelector selects a node again within the alert's
// hour, KubeNeuronAgentDown keeps firing for a while after the node's new
// agent registered with the controller. A heartbeat from after the alert
// started and within verifyEvidenceMaxAge drops the signal. An older
// heartbeat, one from before the alert started, as an agent that stopped
// has, a node whose agent never registered, a node the controller has no
// row for and an alert that does not say when it started open the incident
// as before.
func TestAgentDownForANodeWhoseAgentReportsOpensNothing(t *testing.T) {
	c, st, _, _, logs := agentSelectorFixture(t, nil, nil)
	ctx := context.Background()
	now := time.Now()
	started := now.Add(-10 * time.Minute)
	alerts := map[string]types.Signal{}
	for node, seen := range map[string]time.Time{
		"fresh":            now.Add(-time.Minute),
		"just-fresh":       now.Add(-verifyEvidenceMaxAge + 10*time.Second),
		"just-stale":       now.Add(-verifyEvidenceMaxAge - 10*time.Second),
		"stale":            now.Add(-time.Hour),
		"before-the-alert": now.Add(-time.Minute),
		"no-start":         now.Add(-time.Minute),
	} {
		heartbeat(t, st, node, seen)
		alerts[node] = alertStartedAt(node, started)
	}
	alerts["before-the-alert"] = alertStartedAt("before-the-alert", now.Add(-30*time.Second))
	alerts["no-start"] = alertStartedAt("no-start", time.Time{})
	if err := st.UpsertKubernetesInventory(ctx, &types.Node{Name: "never", UID: "never-uid"}); err != nil {
		t.Fatal(err)
	}
	alerts["never"] = alertStartedAt("never", started)
	alerts["unknown"] = alertStartedAt("unknown", started)
	for i := 0; i < 3; i++ {
		for _, sig := range alerts {
			if err := c.ingest(ctx, sig); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, node := range []string{"fresh", "just-fresh"} {
		if got := classIncidents(t, st, node, types.ClassAgentDown); len(got) != 0 {
			t.Errorf("%s: incidents %v, want none", node, got)
		}
	}
	for _, node := range []string{"just-stale", "stale", "before-the-alert", "no-start", "never", "unknown"} {
		if got := classIncidents(t, st, node, types.ClassAgentDown); len(got) != 1 || got[0].SignalSeen != 3 {
			t.Errorf("%s: incidents %v, want one with three signals", node, got)
		}
	}

	// Once per node, not at every repeat of the alert, with the time the
	// agent last registered.
	out := logs.String()
	if n := strings.Count(out, "ignoring an agent-down signal: the node's agent reports to the controller"); n != 2 {
		t.Errorf("%d log lines, want one per node:\n%s", n, out)
	}
	for _, want := range []string{"node=fresh ", "node=just-fresh ", "agent_last_seen=" + now.Add(-time.Minute).UTC().Format(time.RFC3339)} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}

	// Only the agent's own liveness is filtered.
	for _, class := range []types.ProblemClass{types.ClassExporterDown, types.ClassThermal} {
		sig := alertStartedAt("fresh", started)
		sig.Class = class
		if err := c.ingest(ctx, sig); err != nil {
			t.Fatal(err)
		}
		if got := classIncidents(t, st, "fresh", class); len(got) != 1 {
			t.Errorf("%s on fresh: incidents %v, want one", class, got)
		}
	}
}

// A heartbeat that cannot be read opens the incident.
func TestAgentDownOpensWhenTheHeartbeatCannotBeRead(t *testing.T) {
	c, st, _, _, logs := agentSelectorFixture(t, nil, nil)
	ctx := context.Background()
	heartbeat(t, st, "gpu-1", time.Now())
	c.store = &unreadable{Store: st, node: "gpu-1"}
	if err := c.ingest(ctx, alertStartedAt("gpu-1", time.Now().Add(-10*time.Minute))); err != nil {
		t.Fatal(err)
	}
	if got := classIncidents(t, st, "gpu-1", types.ClassAgentDown); len(got) != 1 {
		t.Fatalf("incidents %v, want one", got)
	}
	if strings.Contains(logs.String(), "ignoring an agent-down signal") {
		t.Fatalf("logged a dropped signal:\n%s", logs.String())
	}
}

// An agent-down incident closes, with a reason in its audit trail and its
// notification, once its node's agent registers again after it opened, and
// the alert that still fires does not open it again. Left alone: a stale
// heartbeat, one from before the incident opened, a heartbeat or an audit
// trail that cannot be read, an incident that ran a step, one a step
// goroutine holds, one that waits for a person, and other classes.
func TestAgentDownIncidentClosesWhenItsAgentReportsAgain(t *testing.T) {
	c, st, _, notifier, _ := agentSelectorFixture(t, nil, nil)
	ctx := context.Background()
	long := time.Now().Add(-time.Hour)
	started := time.Now().Add(-10 * time.Minute)
	nodes := []string{"back", "still-down", "before-open", "unread-node", "parked", "stepped", "left-a-step", "unread-trail", "in-flight"}
	for _, node := range nodes {
		heartbeat(t, st, node, long)
		if err := c.ingest(ctx, alertStartedAt(node, started)); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.ingest(ctx, signal(types.ClassExporterDown, "back", "")); err != nil {
		t.Fatal(err)
	}
	c.reconcile(ctx)
	heartbeat(t, st, "open", long)
	if err := c.ingest(ctx, alertStartedAt("open", started)); err != nil {
		t.Fatal(err)
	}
	only := func(node string, class types.ProblemClass) *types.Incident {
		t.Helper()
		got := classIncidents(t, st, node, class)
		if len(got) != 1 {
			t.Fatalf("%s %s: incidents %v, want one", node, class, got)
		}
		return got[0]
	}
	for _, node := range nodes {
		if inc := only(node, types.ClassAgentDown); inc.State != types.StateObserving {
			t.Fatalf("%s: %s, want OBSERVING", node, inc.State)
		}
	}
	if inc := only("open", types.ClassAgentDown); inc.State != types.StateOpen {
		t.Fatalf("open: %s, want OPEN", inc.State)
	}

	parked := only("parked", types.ClassAgentDown)
	parked.State = types.StateNeedsHuman
	if err := st.UpdateIncident(ctx, parked); err != nil {
		t.Fatal(err)
	}
	for node, from := range map[string]types.IncidentState{"stepped": types.StateEvaluating, "left-a-step": types.StateExecuting} {
		to := types.StateExecuting
		if from == types.StateExecuting {
			to = types.StateEvaluating
		}
		if err := st.AppendAudit(ctx, &types.AuditEntry{
			IncidentID: only(node, types.ClassAgentDown).ID, Time: time.Now(), FromState: from, ToState: to,
			Actor: "system", Action: "execute",
		}); err != nil {
			t.Fatal(err)
		}
	}
	c.setInFlight(only("in-flight", types.ClassAgentDown).ID, true)
	c.store = &unreadable{Store: st, node: "unread-node", trail: only("unread-trail", types.ClassAgentDown).ID}
	now := time.Now()
	for _, node := range []string{"back", "open", "unread-node", "parked", "stepped", "left-a-step", "unread-trail", "in-flight"} {
		heartbeat(t, st, node, now)
	}
	heartbeat(t, st, "before-open", only("before-open", types.ClassAgentDown).OpenedAt.Add(-time.Second))

	c.resolveAgentDownOnReportingNodes(ctx)
	c.resolveAgentDownOnReportingNodes(ctx)
	for _, node := range []string{"back", "open"} {
		closed := only(node, types.ClassAgentDown)
		if closed.State != types.StateResolved {
			t.Fatalf("%s: %s, want RESOLVED", node, closed.State)
		}
		trail, err := st.AuditTrail(ctx, closed.ID)
		if err != nil {
			t.Fatal(err)
		}
		last := trail[len(trail)-1]
		if last.Action != "agent-reports-again" || last.Actor != "system" || last.ToState != types.StateResolved || last.Result != agentReportsAgainMessage {
			t.Fatalf("%s: last audit entry %+v", node, last)
		}
	}
	var resolved []notify.NotifyEvent
	for _, ev := range notifier.events {
		if ev.Kind == notify.EventResolved {
			resolved = append(resolved, ev)
		}
	}
	if len(resolved) != 2 {
		t.Fatalf("resolved notifications %+v, want two", resolved)
	}
	for _, ev := range resolved {
		if ev.Message != agentReportsAgainMessage || (ev.Incident.Target.Node != "back" && ev.Incident.Target.Node != "open") {
			t.Errorf("resolved notification %+v", ev)
		}
	}
	for _, node := range []string{"still-down", "before-open", "unread-node", "stepped", "left-a-step", "unread-trail", "in-flight"} {
		if inc := only(node, types.ClassAgentDown); inc.State != types.StateObserving {
			t.Errorf("%s: %s, want OBSERVING", node, inc.State)
		}
	}
	if inc := only("parked", types.ClassAgentDown); inc.State != types.StateNeedsHuman {
		t.Errorf("parked: %s, want NEEDS_HUMAN", inc.State)
	}
	if inc := only("back", types.ClassExporterDown); inc.State != types.StateObserving {
		t.Errorf("exporter-down on back: %s, want OBSERVING", inc.State)
	}

	// The alert still fires until the agent's metrics arrive: it opens
	// nothing again. Once the agent is gone again, it does.
	c.store = st
	if err := c.ingest(ctx, alertStartedAt("back", started)); err != nil {
		t.Fatal(err)
	}
	if got := classIncidents(t, st, "back", types.ClassAgentDown); len(got) != 1 {
		t.Fatalf("back after the next alert: %v, want only the closed incident", got)
	}
	heartbeat(t, st, "back", long)
	if err := c.ingest(ctx, alertStartedAt("back", started)); err != nil {
		t.Fatal(err)
	}
	if got := classIncidents(t, st, "back", types.ClassAgentDown); len(got) != 2 {
		t.Fatalf("back after its agent stopped again: %v, want a new incident", got)
	}
}

// Each close counts as the agent coming back: an agent that keeps going
// and coming back is handed to a person instead of opening and closing
// incidents without end.
func TestAnAgentThatKeepsComingBackIsHandedToAPerson(t *testing.T) {
	c, st, _, _, _ := agentSelectorFixture(t, nil, nil)
	ctx := context.Background()
	for round := 1; round <= 4; round++ {
		heartbeat(t, st, "gpu-1", time.Now().Add(-time.Hour))
		if err := c.ingest(ctx, agentDown("gpu-1")); err != nil {
			t.Fatal(err)
		}
		c.reconcile(ctx)
		heartbeat(t, st, "gpu-1", time.Now())
		c.resolveAgentDownOnReportingNodes(ctx)
		got := classIncidents(t, st, "gpu-1", types.ClassAgentDown)
		var resolved, parked int
		for _, inc := range got {
			switch inc.State {
			case types.StateResolved:
				resolved++
			case types.StateNeedsHuman:
				parked++
			}
		}
		if round < 4 && (len(got) != round || resolved != round) {
			t.Fatalf("round %d: incidents %v, want %d, all closed", round, got, round)
		}
		if round == 4 && (len(got) != 4 || resolved != 3 || parked != 1) {
			t.Fatalf("round 4: incidents %v, want three closed and one for a person", got)
		}
	}
	// No repair ever ran for it, so the hand-over speaks of none.
	parked, err := st.ListIncidents(ctx, store.IncidentFilter{States: []types.IncidentState{types.StateNeedsHuman}})
	if err != nil || len(parked) != 1 {
		t.Fatalf("incidents for a person: %v, %v", parked, err)
	}
	const what = "The same problem (agent-down) keeps coming back on gpu-1, so KubeNeuron handed it to a person."
	if got := quarantineResult(t, st, parked[0].ID); !strings.HasPrefix(got, what+" ") {
		t.Fatalf("hand-over %q, want it to start with %q", got, what)
	}
}

// The janitors close it on their own.
func TestJanitorsCloseAnAgentDownIncidentWhoseAgentReportsAgain(t *testing.T) {
	c, st, _, _, _ := agentSelectorFixture(t, nil, nil)
	ctx := context.Background()
	heartbeat(t, st, "gpu-1", time.Now().Add(-time.Hour))
	if err := c.ingest(ctx, agentDown("gpu-1")); err != nil {
		t.Fatal(err)
	}
	heartbeat(t, st, "gpu-1", time.Now())
	run, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); c.runJanitors(run) }()
	defer func() { cancel(); <-done }()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		got := classIncidents(t, st, "gpu-1", types.ClassAgentDown)
		if len(got) == 1 && got[0].State == types.StateResolved {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("incidents %v, want the one closed by a janitor pass", got)
		}
	}
}
