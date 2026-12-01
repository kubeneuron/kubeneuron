// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// labelledNodes answers the labels of the cluster's nodes. A failed read
// comes with what it holds: the error must decide, not the labels.
type labelledNodes struct {
	platform.Platform
	mu     sync.Mutex
	labels map[string]map[string]string
	err    error
}

func (p *labelledNodes) NodeLabels(_ context.Context, node string) (map[string]string, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	l, ok := p.labels[node]
	return l, ok, p.err
}

func (p *labelledNodes) set(node string, l map[string]string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if l == nil {
		delete(p.labels, node)
		return
	}
	p.labels[node] = l
}

func (p *labelledNodes) fail(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.err = err
}

// agentSelectorFixture is a controller on the shipped policies whose
// installation runs its agents where selector selects, with nodes labelled
// as given, and whose log and notifications the test reads.
func agentSelectorFixture(t *testing.T, selector map[string]string, nodes map[string]map[string]string) (*Controller, *sqlite.Store, *labelledNodes, *recordingNotifier, *bytes.Buffer) {
	t.Helper()
	c, st := newIngestTestController(t)
	p := &labelledNodes{labels: map[string]map[string]string{}}
	for name, l := range nodes {
		p.labels[name] = l
	}
	c.platform = p
	notifier := &recordingNotifier{}
	c.notifier = notifier
	var logs bytes.Buffer
	c.log = slog.New(slog.NewTextHandler(&logs, nil))
	setAgentSelector(c, selector)
	return c, st, p, notifier, &logs
}

// setAgentSelector installs spec.agent.nodeSelector as the operator
// compiles it, in the agent_journal block.
func setAgentSelector(c *Controller, selector map[string]string) {
	c.mutateRuntimeConfig(func(rc *RuntimeConfig) {
		rc.AgentJournal = &config.AgentJournal{Namespace: "kube-neuron-system", Installation: "fleet", AgentNodeSelector: selector}
	})
}

func classIncidents(t *testing.T, st *sqlite.Store, node string, class types.ProblemClass) []*types.Incident {
	t.Helper()
	all, err := st.ListIncidents(context.Background(), store.IncidentFilter{Node: node})
	if err != nil {
		t.Fatal(err)
	}
	var out []*types.Incident
	for _, inc := range all {
		if inc.Class == class {
			out = append(out, inc)
		}
	}
	return out
}

// After spec.agent.nodeSelector stops selecting a node, the DaemonSets take
// its agent off, and KubeNeuronAgentDown fires for that node for about an
// hour, every 30 seconds or so. A node the selector selects still opens its
// incident: there an agent should run, and it does not report.
func TestAgentDownOnANodeTheAgentSelectorDoesNotSelectOpensNothing(t *testing.T) {
	gpu := map[string]string{"pool": "gpu"}
	c, st, _, _, logs := agentSelectorFixture(t, gpu, map[string]map[string]string{
		"gpu-1": {"pool": "gpu", "zone": "a"},
		"cpu-1": {"pool": "cpu"},
		"bare":  {},
	})
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		for _, node := range []string{"gpu-1", "cpu-1", "bare"} {
			if err := c.ingest(ctx, signal(types.ClassAgentDown, node, "")); err != nil {
				t.Fatal(err)
			}
		}
	}
	if got := classIncidents(t, st, "gpu-1", types.ClassAgentDown); len(got) != 1 || got[0].SignalSeen != 3 {
		t.Fatalf("gpu-1: incidents %v, want one with three signals", got)
	}
	for _, node := range []string{"cpu-1", "bare"} {
		if got := classIncidents(t, st, node, types.ClassAgentDown); len(got) != 0 {
			t.Errorf("%s: incidents %v, want none", node, got)
		}
	}

	// Once per node, not at every repeat of the alert, and it names the
	// node and the field.
	out := logs.String()
	if n := strings.Count(out, "ignoring an agent-down signal"); n != 2 {
		t.Errorf("%d log lines, want one per node:\n%s", n, out)
	}
	for _, want := range []string{"node=cpu-1", "node=bare", "spec.agent.nodeSelector", `selector="pool=gpu"`} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}

	// Only the agent's own liveness is filtered: the exporter is not the
	// installation's, and a fault opens wherever it is seen.
	for _, class := range []types.ProblemClass{types.ClassExporterDown, types.ClassThermal} {
		if err := c.ingest(ctx, signal(class, "cpu-1", "")); err != nil {
			t.Fatal(err)
		}
		if got := classIncidents(t, st, "cpu-1", class); len(got) != 1 {
			t.Errorf("%s on cpu-1: incidents %v, want one", class, got)
		}
	}
}

// The signal is dropped only when a selector is set and the node's labels
// were read and do not match it. Anything less certain opens the incident
// as before.
func TestAgentDownOpensWhenTheAgentSelectorCannotDecide(t *testing.T) {
	gpu := map[string]string{"pool": "gpu"}
	for name, arrange := range map[string]func(c *Controller, p *labelledNodes){
		"no agent_journal block": func(c *Controller, _ *labelledNodes) {
			c.mutateRuntimeConfig(func(rc *RuntimeConfig) { rc.AgentJournal = nil })
		},
		"empty selector":      func(c *Controller, _ *labelledNodes) { setAgentSelector(c, nil) },
		"labels not read":     func(_ *Controller, p *labelledNodes) { p.fail(errors.New("apiserver unavailable")) },
		"node not found":      func(_ *Controller, p *labelledNodes) { p.set("cpu-1", nil) },
		"no label read":       func(c *Controller, _ *labelledNodes) { c.platform = nil },
		"selector matches it": func(c *Controller, _ *labelledNodes) { setAgentSelector(c, map[string]string{"pool": "cpu"}) },
	} {
		t.Run(name, func(t *testing.T) {
			c, st, p, _, logs := agentSelectorFixture(t, gpu, map[string]map[string]string{"cpu-1": {"pool": "cpu"}})
			arrange(c, p)
			if err := c.ingest(context.Background(), signal(types.ClassAgentDown, "cpu-1", "")); err != nil {
				t.Fatal(err)
			}
			if got := classIncidents(t, st, "cpu-1", types.ClassAgentDown); len(got) != 1 {
				t.Fatalf("incidents %v, want one", got)
			}
			if strings.Contains(logs.String(), "ignoring an agent-down signal") {
				t.Fatalf("logged a dropped signal:\n%s", logs.String())
			}
		})
	}
}

// An agent-down incident that is open when the selector stops selecting its
// node closes with a reason, in its audit trail and its notification, and
// the alert that keeps firing does not open it again. It stays open while
// the pass cannot read the node's labels or when the node is selected
// again before the pass; other classes on the node, and an incident that
// waits for a person, are not touched.
func TestAgentDownIncidentClosesWhenTheSelectorNoLongerSelectsItsNode(t *testing.T) {
	gpu := map[string]string{"pool": "gpu"}
	c, st, p, notifier, _ := agentSelectorFixture(t, nil, map[string]map[string]string{
		"gpu-1": gpu, "gpu-2": gpu, "gpu-3": gpu, "gpu-4": gpu,
	})
	ctx := context.Background()
	for _, node := range []string{"gpu-1", "gpu-2", "gpu-3", "gpu-4"} {
		if err := c.ingest(ctx, signal(types.ClassAgentDown, node, "")); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.ingest(ctx, signal(types.ClassExporterDown, "gpu-1", "")); err != nil {
		t.Fatal(err)
	}
	c.reconcile(ctx)
	only := func(node string, class types.ProblemClass) *types.Incident {
		t.Helper()
		got := classIncidents(t, st, node, class)
		if len(got) != 1 {
			t.Fatalf("%s %s: incidents %v, want one", node, class, got)
		}
		return got[0]
	}
	for _, node := range []string{"gpu-1", "gpu-2", "gpu-3", "gpu-4"} {
		if inc := only(node, types.ClassAgentDown); inc.State != types.StateObserving {
			t.Fatalf("%s: %s, want OBSERVING", node, inc.State)
		}
	}
	parked := only("gpu-4", types.ClassAgentDown)
	parked.State = types.StateNeedsHuman
	if err := st.UpdateIncident(ctx, parked); err != nil {
		t.Fatal(err)
	}
	cpu := map[string]string{"pool": "cpu"}
	p.set("gpu-1", cpu)
	p.set("gpu-3", nil)
	p.set("gpu-4", cpu)

	// No selector: nothing to compare the labels with.
	c.resolveAgentDownOffAgentNodes(ctx)
	if inc := only("gpu-1", types.ClassAgentDown); inc.State != types.StateObserving {
		t.Fatalf("without a selector: %s, want OBSERVING", inc.State)
	}

	setAgentSelector(c, gpu)
	p.fail(errors.New("apiserver unavailable"))
	c.resolveAgentDownOffAgentNodes(ctx)
	if inc := only("gpu-1", types.ClassAgentDown); inc.State != types.StateObserving {
		t.Fatalf("labels not read: %s, want OBSERVING", inc.State)
	}
	p.fail(nil)
	p.set("gpu-1", gpu)
	c.resolveAgentDownOffAgentNodes(ctx)
	if inc := only("gpu-1", types.ClassAgentDown); inc.State != types.StateObserving {
		t.Fatalf("selected again: %s, want OBSERVING", inc.State)
	}

	p.set("gpu-1", cpu)
	c.resolveAgentDownOffAgentNodes(ctx)
	c.resolveAgentDownOffAgentNodes(ctx)
	closed := only("gpu-1", types.ClassAgentDown)
	if closed.State != types.StateResolved {
		t.Fatalf("gpu-1: %s, want RESOLVED", closed.State)
	}
	trail, err := st.AuditTrail(ctx, closed.ID)
	if err != nil {
		t.Fatal(err)
	}
	last := trail[len(trail)-1]
	if last.Action != "agent-not-scheduled" || last.Actor != "system" || last.ToState != types.StateResolved || last.Result != agentNotScheduledMessage {
		t.Fatalf("last audit entry %+v", last)
	}
	var resolved []notify.NotifyEvent
	for _, ev := range notifier.events {
		if ev.Kind == notify.EventResolved {
			resolved = append(resolved, ev)
		}
	}
	if len(resolved) != 1 || resolved[0].Incident.ID != closed.ID || resolved[0].Message != agentNotScheduledMessage {
		t.Fatalf("resolved notifications %+v, want one for %s with the reason", resolved, closed.ID)
	}

	for node, class := range map[string]types.ProblemClass{"gpu-1": types.ClassExporterDown, "gpu-2": types.ClassAgentDown, "gpu-3": types.ClassAgentDown} {
		if inc := only(node, class); inc.State != types.StateObserving {
			t.Errorf("%s %s: %s, want OBSERVING", node, class, inc.State)
		}
	}
	if inc := only("gpu-4", types.ClassAgentDown); inc.State != types.StateNeedsHuman {
		t.Errorf("gpu-4: %s, want NEEDS_HUMAN", inc.State)
	}

	// The alert keeps firing for about an hour: it opens nothing again.
	if err := c.ingest(ctx, signal(types.ClassAgentDown, "gpu-1", "")); err != nil {
		t.Fatal(err)
	}
	if got := classIncidents(t, st, "gpu-1", types.ClassAgentDown); len(got) != 1 || got[0].State != types.StateResolved {
		t.Fatalf("gpu-1 after the next alert: %v, want only the closed incident", got)
	}
}

// The janitors close it on their own: an incident still OPEN too.
func TestJanitorsCloseAnAgentDownIncidentOffTheAgentSelector(t *testing.T) {
	gpu := map[string]string{"pool": "gpu"}
	c, st, p, _, _ := agentSelectorFixture(t, nil, map[string]map[string]string{"gpu-1": gpu})
	ctx := context.Background()
	if err := c.ingest(ctx, signal(types.ClassAgentDown, "gpu-1", "")); err != nil {
		t.Fatal(err)
	}
	p.set("gpu-1", map[string]string{"pool": "cpu"})
	setAgentSelector(c, gpu)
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

// Readiness does not read spec.agent.nodeSelector: it explains a node whose
// agent has not reported the same way whether the selector leaves the node
// out, selects it or is not set, and whether or not the node's labels were
// read. It names the selector as a condition, before the agent pod, so the
// explanation holds in each case.
func TestReadinessOfASilentAgentNamesTheAgentSelectorWhateverItSelects(t *testing.T) {
	selector := map[string]string{"kubeneuron/agent": "yes"}
	seen := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	want := "Unknown: NoHealthyAgent — the agent on this node has not reported since " + seen.Format(time.RFC3339) + ". " +
		"If spec.agent.nodeSelector no longer selects this node, no agent runs on it: make the selector match its labels to watch it again. " +
		"Otherwise, check the agent pod on this node and its log"
	for _, tc := range []struct {
		name    string
		arrange func(c *Controller, p *labelledNodes)
		outside bool
	}{
		{"outside the selector", func(*Controller, *labelledNodes) {}, true},
		{"selector selects it", func(c *Controller, _ *labelledNodes) { setAgentSelector(c, map[string]string{"pool": "gpu"}) }, false},
		{"no selector", func(c *Controller, _ *labelledNodes) { setAgentSelector(c, nil) }, false},
		{"node not found", func(_ *Controller, p *labelledNodes) { p.set("gpu-1", nil) }, false},
		{"no label read", func(c *Controller, _ *labelledNodes) { c.platform = nil }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, st, p, _, _ := agentSelectorFixture(t, selector, map[string]map[string]string{"gpu-1": {"pool": "gpu"}})
			tc.arrange(c, p)
			ctx := context.Background()
			if got := c.outsideAgentSelector(ctx, c.agentNodeSelector(ctx), "gpu-1"); got != tc.outside {
				t.Fatalf("outside the agent selector = %v, want %v", got, tc.outside)
			}
			if err := st.UpsertNode(ctx, &types.Node{Name: "gpu-1", UID: "gpu-1-uid", AgentLastSeen: seen}); err != nil {
				t.Fatal(err)
			}
			report := runtimeContractReport("gpu-1", "gpu-1-uid", seen)
			if err := st.UpsertAcceleratorReport(ctx, &report); err != nil {
				t.Fatal(err)
			}
			got, err := c.Operations().NodeReadiness(ctx, "gpu-1")
			if err != nil {
				t.Fatal(err)
			}
			if got.Decision.HumanSummary != want {
				t.Errorf("readiness says %q, want %q", got.Decision.HumanSummary, want)
			}
		})
	}
}

func TestNodesOutsideAgentSelectorRequiresReadableLabels(t *testing.T) {
	selected := map[string]string{"pool": "gpu"}
	c, _, platform, _, _ := agentSelectorFixture(t, selected, map[string]map[string]string{
		"selected": selected, "outside": {"pool": "cpu"},
	})
	nodes := []*types.Node{{Name: "selected"}, {Name: "outside"}, {Name: "missing"}}
	if got := c.NodesOutsideAgentSelector(context.Background(), nodes); len(got) != 1 || !got["outside"] {
		t.Fatalf("exclusions = %v", got)
	}
	platform.fail(errors.New("labels unavailable"))
	if got := c.NodesOutsideAgentSelector(context.Background(), nodes); len(got) != 0 {
		t.Fatalf("exclusions after read error = %v", got)
	}
}
