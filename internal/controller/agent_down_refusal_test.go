// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/detect"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// agentStartReading is a reading of the agent Pods that an incident meets:
// its node's agent refuses to start for either cause, the Pods cannot be read,
// or only another node's agent refuses. cause, advice and rule are what the
// incident says about it; it says what it said before where they are "".
type agentStartReading struct {
	name string
	// own is the refusal of the incident node's agent, other that of another
	// node's; err fails the reading.
	own, other          string
	err                 error
	cause, advice, rule string
}

var agentStartReadings = []agentStartReading{
	{"SMIMissing", "SMIMissing", "", nil,
		"it could not find nvidia-smi in the host tooling set in spec.agent.hostTooling",
		"Check that nvidia-smi is at that place on this node. If this node's image differs from the others, keep the agent off this node with spec.agent.nodeSelector; otherwise correct spec.agent.hostTooling.",
		"the agent does not start: it could not find nvidia-smi in the host tooling set in spec.agent.hostTooling; that says nothing about the device"},
	{"DriverUnavailable", "DriverUnavailable", "SMIMissing", nil,
		"it found nvidia-smi but could not read the NVIDIA GPUs with it",
		"The kubelet restarts the agent, and it starts once nvidia-smi can read the GPUs. If the agent still does not start, check the NVIDIA driver on this node.",
		"the agent does not start: it found nvidia-smi but could not read the NVIDIA GPUs with it; that does not tell a driver fault from a device fault"},
	{"Pods unreadable", "", "", errors.New("the API server does not answer"), "", "", ""},
	{"another node's agent", "", "SMIMissing", nil, "", "", ""},
}

// on is the reading for an incident on node, as agentStartRefusals returns
// it, and counts it in reads when that is not nil.
func (r agentStartReading) on(node string, reads *int) func(context.Context) (map[string]string, error) {
	return func(context.Context) (map[string]string, error) {
		if reads != nil {
			*reads++
		}
		if r.err != nil {
			return nil, r.err
		}
		refused := map[string]string{}
		if r.own != "" {
			refused[node] = r.own
		}
		if r.other != "" {
			refused["other-"+node] = r.other
		}
		return refused, nil
	}
}

// observeOnlyRow is the incident's one audit row into OBSERVING for its
// observe-only class.
func observeOnlyRow(t *testing.T, st *sqlite.Store, id string) *types.AuditEntry {
	t.Helper()
	trail, err := st.AuditTrail(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var found []*types.AuditEntry
	for _, e := range trail {
		if e.Action == "observe-only" {
			found = append(found, e)
		}
	}
	if len(found) != 1 || found[0].ToState != types.StateObserving {
		t.Fatalf("observe-only entries of %s: %+v, want one into OBSERVING", id, found)
	}
	return found[0]
}

// An agent-down incident on a node whose agent does not start says why in
// its evidence row, in the row that sends it to OBSERVING and in the one
// notification it sends, from the exit code of the agent Pod; the fault
// location stays unknown. Where the Pods cannot be read, or the node's agent
// does not refuse to start, it says what it said before. Opening the incident
// and observing it take one reading.
func TestAnAgentDownIncidentSaysWhyTheAgentDoesNotStart(t *testing.T) {
	for _, tc := range agentStartReadings {
		t.Run(tc.name, func(t *testing.T) {
			c, st, notifier := walkFixture(t, false)
			reads := 0
			c.agentStartRefusals = tc.on("n1", &reads)
			ctx := context.Background()
			if err := c.ingest(ctx, signal(types.ClassAgentDown, "n1", "")); err != nil {
				t.Fatal(err)
			}
			incidents, err := st.ListIncidents(ctx, store.IncidentFilter{Node: "n1"})
			if err != nil || len(incidents) != 1 {
				t.Fatalf("incidents = %v, %v; want one", incidents, err)
			}
			id := incidents[0].ID
			c.reconcile(ctx)
			if inc, err := st.GetIncident(ctx, id); err != nil || inc.State != types.StateObserving {
				t.Fatalf("incident %+v, %v; want OBSERVING", inc, err)
			}

			reason, _ := detect.ObserveOnly(types.ClassAgentDown)
			opened := "incident opened: agent-down on n1 (playbook: none (observe only))"
			rule := "the agent stopped reporting; that says nothing about the device"
			var params map[string]string
			if tc.cause != "" {
				reason = "no data from the node because the agent on this node does not start: " + tc.cause
				opened += ". No data from the node because the agent on this node does not start: " + tc.cause +
					". KubeNeuron takes no action on the node. " + tc.advice
				rule = tc.rule
				params = map[string]string{"agent_start_refusal": tc.own}
			}
			if row := observeOnlyRow(t, st, id); row.Result != reason || !maps.Equal(row.Params, params) {
				t.Errorf("observe-only row %q %v, want %q %v", row.Result, row.Params, reason, params)
			}
			if ev := firstEvidence(t, st, id); ev.Location.Location != types.LocationUnknown || ev.Location.Rule != rule || len(ev.Location.Evidence) != 0 {
				t.Errorf("fault location %+v, want unknown with rule %q", ev.Location, rule)
			}
			notifier.mu.Lock()
			events := notifier.events
			notifier.mu.Unlock()
			if len(events) != 1 || events[0].Kind != notify.EventOpened || events[0].Message != opened {
				t.Errorf("notifications %+v, want one opened: %q", events, opened)
			}
			if reads != 1 {
				t.Errorf("%d readings of the agent Pods, want 1", reads)
			}
		})
	}
}

// An agent-down incident that reached EVALUATING another way, such as one
// opened before this build, says the same when it goes to OBSERVING.
func TestAnEvaluatedAgentDownIncidentSaysWhyTheAgentDoesNotStart(t *testing.T) {
	for _, tc := range agentStartReadings {
		t.Run(tc.name, func(t *testing.T) {
			c, st, _ := walkFixture(t, false)
			c.agentStartRefusals = tc.on("n1", nil)
			ctx := context.Background()
			now := time.Now()
			inc := &types.Incident{
				ID: "agent-down-n1", Class: types.ClassAgentDown, Target: types.Target{Node: "n1"},
				State: types.StateEvaluating, OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
			}
			if err := st.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			c.reconcile(ctx)
			reason, _ := detect.ObserveOnly(types.ClassAgentDown)
			var params map[string]string
			if tc.cause != "" {
				reason = "no data from the node because the agent on this node does not start: " + tc.cause
				params = map[string]string{"agent_start_refusal": tc.own}
			}
			if row := observeOnlyRow(t, st, inc.ID); row.FromState != types.StateEvaluating || row.Result != reason || !maps.Equal(row.Params, params) {
				t.Errorf("observe-only row from %s %q %v, want from EVALUATING %q %v", row.FromState, row.Result, row.Params, reason, params)
			}
		})
	}
}

// An agent-down incident that keeps coming back on a node whose agent does
// not start is handed to a person with why, and what to check before the
// incident is resolved.
func TestARecurringAgentDownHandOverSaysWhyTheAgentDoesNotStart(t *testing.T) {
	for _, tc := range agentStartReadings {
		t.Run(tc.name, func(t *testing.T) {
			c, st, notifier := walkFixture(t, true)
			c.agentStartRefusals = tc.on("n1", nil)
			ctx := context.Background()
			if err := c.ingest(ctx, signal(types.ClassAgentDown, "n1", "")); err != nil {
				t.Fatal(err)
			}
			incidents, err := st.ListIncidents(ctx, store.IncidentFilter{})
			if err != nil || len(incidents) != 1 {
				t.Fatalf("incidents = %v, %v; want one", incidents, err)
			}
			inc := incidents[0]
			for i := 0; i < 3; i++ {
				if i > 0 {
					c.flap.Reopen(inc.Target, inc.Class)
				}
				c.flap.RecordResolved(inc.Target, inc.Class)
			}
			drive(t, c, st, inc.ID, types.StateNeedsHuman)

			want := "The same problem (agent-down) keeps coming back on n1, so KubeNeuron handed it to a person. "
			if tc.cause != "" {
				want += "The agent on this node does not start: " + tc.cause + ". " + tc.advice + " "
			}
			want += "Review the earlier incidents for this target and check that the problem has been corrected. Then run kubeneuronctl resolve " + inc.ID
			if got := quarantineResult(t, st, inc.ID); got != want {
				t.Fatalf("audit result %q, want %q", got, want)
			}
			var sent []string
			notifier.mu.Lock()
			for _, ev := range notifier.events {
				if ev.Kind == notify.EventNeedsHuman {
					sent = append(sent, ev.Message)
				}
			}
			notifier.mu.Unlock()
			if len(sent) != 1 || sent[0] != want {
				t.Fatalf("needs-human notifications %q, want one: %q", sent, want)
			}
		})
	}
}

// Only an agent-down incident says why the agent on its node does not start,
// and no other incident reads the agent Pods for its texts: an exporter-down
// or an ecc-dbe incident on such a node says what it said before.
func TestOnlyAnAgentDownIncidentSaysWhyTheAgentDoesNotStart(t *testing.T) {
	for class, opened := range map[types.ProblemClass]string{
		types.ClassExporterDown: "incident opened: exporter-down on n1 (playbook: none (observe only))",
		types.ClassECCDBE:       "incident opened: ecc-dbe on n1 (playbook: drain-and-reset)",
	} {
		t.Run(string(class), func(t *testing.T) {
			c, st, notifier := walkFixture(t, true)
			reads := 0
			c.agentStartRefusals = agentStartReadings[0].on("n1", &reads)
			ctx := context.Background()
			if err := c.ingest(ctx, signal(class, "n1", "")); err != nil {
				t.Fatal(err)
			}
			incidents, err := st.ListIncidents(ctx, store.IncidentFilter{Node: "n1"})
			if err != nil || len(incidents) != 1 {
				t.Fatalf("incidents = %v, %v; want one", incidents, err)
			}
			id := incidents[0].ID
			c.reconcile(ctx)
			if class == types.ClassExporterDown {
				reason, _ := detect.ObserveOnly(class)
				if row := observeOnlyRow(t, st, id); row.Result != reason || len(row.Params) != 0 {
					t.Errorf("observe-only row %q %v, want %q", row.Result, row.Params, reason)
				}
			}
			notifier.mu.Lock()
			events := notifier.events
			notifier.mu.Unlock()
			if len(events) == 0 || events[0].Kind != notify.EventOpened || events[0].Message != opened {
				t.Errorf("notifications %+v, want first the opened one: %q", events, opened)
			}
			if reads != 0 {
				t.Errorf("%d readings of the agent Pods, want none", reads)
			}
		})
	}
}

// A reading of the agent Pods that does not end does not hold an agent-down
// incident: it opens after incidentRefusalRead with what it said before.
func TestAnAgentDownIncidentDoesNotWaitForAHungReading(t *testing.T) {
	c, st, notifier := walkFixture(t, false)
	c.agentStartRefusals = func(ctx context.Context) (map[string]string, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	ctx := context.Background()
	done := make(chan error, 1)
	start := time.Now()
	go func() { done <- c.ingest(ctx, signal(types.ClassAgentDown, "n1", "")) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * incidentRefusalRead):
		t.Fatalf("the incident did not open within %s of a hung reading", 10*incidentRefusalRead)
	}
	if took := time.Since(start); took < incidentRefusalRead {
		t.Fatalf("opened after %s, before the reading could time out", took)
	}
	incidents, err := st.ListIncidents(ctx, store.IncidentFilter{Node: "n1"})
	if err != nil || len(incidents) != 1 {
		t.Fatalf("incidents = %v, %v; want one", incidents, err)
	}
	notifier.mu.Lock()
	events := notifier.events
	notifier.mu.Unlock()
	if want := "incident opened: agent-down on n1 (playbook: none (observe only))"; len(events) != 1 || events[0].Message != want {
		t.Errorf("notifications %+v, want one: %q", events, want)
	}
	if ev := firstEvidence(t, st, incidents[0].ID); ev.Location.Rule != "the agent stopped reporting; that says nothing about the device" {
		t.Errorf("fault location %+v, want the rule of the class", ev.Location)
	}
}

// An incident with no node reads no agent Pods for its texts.
func TestAnIncidentWithNoNodeReadsNoAgentPods(t *testing.T) {
	reads := 0
	c := &Controller{agentStartRefusals: agentStartReadings[0].on("", &reads)}
	if got := c.nodeAgentRefusal(t.Context(), ""); got != "" || reads != 0 {
		t.Fatalf("refusal %q after %d readings, want none", got, reads)
	}
}
