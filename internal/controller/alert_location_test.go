// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/kubeneuron/kubeneuron/internal/detect"
	"github.com/kubeneuron/kubeneuron/internal/evidence"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const unconfirmedParkText = "Automatic replacement did not run: only a metric alert reported this fault, and neither the agent nor the node's health profile has confirmed it on this node"

var confirmer = map[types.SignalSource]string{types.SourceAgentEvent: "the agent", types.SourceNodeHealth: "the node's health profile"}

const alertRule = "a metric alert alone does not place the fault on the node; neither the agent nor the node's health profile has reported this class there"

// cloudPackReplaceClasses reads the classes the shipped cloud policy pack
// sends to the replacement ladder.
func cloudPackReplaceClasses(t *testing.T) []types.ProblemClass {
	t.Helper()
	data, err := os.ReadFile("../../config/cloud-policies/policies.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var classes []types.ProblemClass
	for _, doc := range strings.Split(string(data), "\n---\n") {
		var policy struct {
			Spec struct {
				Match       struct{ Class types.ProblemClass } `json:"match"`
				PlaybookRef string                             `json:"playbookRef"`
			} `json:"spec"`
		}
		if err := yaml.Unmarshal([]byte(doc), &policy); err != nil {
			t.Fatal(err)
		}
		if policy.Spec.PlaybookRef == "kubeneuron-cloud-replace" {
			classes = append(classes, policy.Spec.Match.Class)
		}
	}
	if len(classes) == 0 {
		t.Fatal("the cloud pack sends no class to kubeneuron-cloud-replace")
	}
	return classes
}

// alertFixture is autoFixture with the automatic policy for class, on a
// platform whose node evidence reads healthy vendor software.
func alertFixture(t *testing.T, class types.ProblemClass) (*Controller, *sqlite.Store, func(string) string) {
	t.Helper()
	c, st, _, run := alertFixtureWith(t, class, autoSettings())
	return c, st, run
}

// alertFixtureWith is alertFixture under the given automatic settings, with
// the notifier.
func alertFixtureWith(t *testing.T, class types.ProblemClass, settings *recoverymode.Settings) (*Controller, *sqlite.Store, *recordingNotifier, func(string) string) {
	t.Helper()
	c, st, notifier := autoFixture(t, recoverymode.Automatic, settings, 4)
	setupAlertPolicy(t, c, class, settings)
	return c, st, notifier, func(id string) string {
		// The agent's next report after the incident opened lists the GPU, as
		// on a node that the alert is really about.
		agentReports(t, st, "n1", "GPU-n1")
		inc := step(t, c, st, id, 50)
		if inc.State == types.StateAwaitingApproval {
			return string(inc.State) + ": " + parkReason(t, st, id)
		}
		return string(inc.State)
	}
}

func setupAlertPolicy(t *testing.T, c *Controller, class types.ProblemClass, settings *recoverymode.Settings) {
	t.Helper()
	book := &playbook.Playbook{Name: "cloud-replace", Target: "node", Steps: []playbook.Step{
		{Name: "cordon", Action: "platform.cordon"},
		{Name: "drain", Action: "platform.drain", Approval: "required"},
		{Name: "replace", Action: "platform.replace_node", Approval: "required"},
	}}
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{"cloud-replace": book}, []playbook.Policy{{
		Name: autoPolicy, Class: class, Playbook: "cloud-replace", Mode: recoverymode.Automatic, Automatic: settings,
		ReplacementStrategy: recoverymode.RemoveFirst,
	}})
	if err != nil {
		t.Fatal(err)
	}
	c.SetEngine(engine)
	c.platform = &evidencePlatform{nodes: map[string]*evidence.Node{"n1": healthyEvidenceNode()}}
}

// openRow is the row the controller writes when a signal of source opens inc.
func openRow(inc *types.Incident, source types.SignalSource) *types.AuditEntry {
	return &types.AuditEntry{IncidentID: inc.ID, Time: time.Now(), Actor: "system", Action: openAction,
		FromState: types.StateOpen, ToState: types.StateOpen, Params: openParams(types.Signal{Source: source}, nil)}
}

// agentReports stores a new report of the node's agent that lists gpus, with
// the rest of the node as it is.
func agentReports(t *testing.T, st store.Store, name string, gpus ...string) {
	t.Helper()
	node, err := st.GetNode(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	node.UID, node.AgentLastSeen, node.GPUs = "uid-"+name, time.Now(), nil
	for i, uuid := range gpus {
		node.GPUs = append(node.GPUs, types.GPUInfo{Index: i, UUID: uuid})
	}
	if err := st.UpsertNode(context.Background(), node); err != nil {
		t.Fatal(err)
	}
}

func alertSignal(class types.ProblemClass, node string) types.Signal {
	sig := signal(class, node, "GPU-"+node)
	sig.Source = types.SourceAlertmanager
	sig.Evidence = map[string]string{"alertname": "GpuAlert"}
	return sig
}

// A metric alert alone does not place the fault on the node: under an
// Automatic policy the replacement ladder waits for a person, for every class
// the cloud pack replaces a node for. Once the agent or the node's health
// profile reports the same class on the node, in either order, the fault is
// on the node and the policy runs the ladder as before.
func TestAlertAloneDoesNotLocateTheFault(t *testing.T) {
	ctx := context.Background()
	for _, class := range cloudPackReplaceClasses(t) {
		t.Run(string(class), func(t *testing.T) {
			t.Run("alert only", func(t *testing.T) {
				c, st, run := alertFixture(t, class)
				if err := c.ingest(ctx, alertSignal(class, "n1")); err != nil {
					t.Fatal(err)
				}
				id := incidentOn(t, st, "n1")
				if loc := firstEvidence(t, st, id).Location; loc.Location != types.LocationUnknown || loc.Rule != alertRule {
					t.Fatalf("location=%+v, want unknown by the alert rule", loc)
				}
				if got := run(id); !strings.HasPrefix(got, string(types.StateAwaitingApproval)) || !strings.Contains(got, unconfirmedParkText+". Check whether the node's GPU has the fault") ||
					!strings.HasSuffix(got, "run kubeneuronctl incidents show "+id) {
					t.Fatalf("%s, want the park of an unconfirmed alert, its command last", got)
				}
			})
			for _, source := range []types.SignalSource{types.SourceAgentEvent, types.SourceNodeHealth} {
				t.Run("alert then "+string(source), func(t *testing.T) {
					c, st, run := alertFixture(t, class)
					if err := c.ingest(ctx, alertSignal(class, "n1")); err != nil {
						t.Fatal(err)
					}
					id := incidentOn(t, st, "n1")
					confirm := signal(class, "n1", "GPU-n1")
					confirm.Source = source
					if err := c.ingest(ctx, confirm); err != nil {
						t.Fatal(err)
					}
					if again := incidentOn(t, st, "n1"); again != id {
						t.Fatalf("the %s signal opened %s, want it to join %s", source, again, id)
					}
					trail, err := c.store.AuditTrail(ctx, id)
					if err != nil {
						t.Fatal(err)
					}
					if loc := evidence.Latest(trail).Location; loc.Location != types.LocationThisNode || !strings.Contains(loc.Rule, confirmer[source]+" confirmed it") {
						t.Fatalf("location=%+v, want this-node confirmed by %s", loc, source)
					}
					if got := run(id); got != string(types.StateResolved) {
						t.Fatalf("%s, want RESOLVED", got)
					}
				})
			}
			t.Run("agent then alert", func(t *testing.T) {
				c, st, run := alertFixture(t, class)
				if err := c.ingest(ctx, signal(class, "n1", "GPU-n1")); err != nil {
					t.Fatal(err)
				}
				id := incidentOn(t, st, "n1")
				if err := c.ingest(ctx, alertSignal(class, "n1")); err != nil {
					t.Fatal(err)
				}
				if loc := firstEvidence(t, st, id).Location; loc.Location != types.LocationThisNode {
					t.Fatalf("location=%+v, want this-node", loc)
				}
				if got := run(id); got != string(types.StateResolved) {
					t.Fatalf("%s, want RESOLVED", got)
				}
			})
		})
	}
}

// Further alerts do not confirm an alert-opened incident, and the node's
// report is recorded once however often it repeats.
func TestAlertsDoNotConfirmEachOther(t *testing.T) {
	ctx := context.Background()
	c, st, run := alertFixture(t, types.ClassECCDBE)
	for range 3 {
		if err := c.ingest(ctx, alertSignal(types.ClassECCDBE, "n1")); err != nil {
			t.Fatal(err)
		}
	}
	id := incidentOn(t, st, "n1")
	if got := run(id); !strings.Contains(got, unconfirmedParkText) {
		t.Fatalf("%s, want the park of an unconfirmed alert", got)
	}
	parked, err := st.AuditTrail(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if loc := evidence.Latest(parked).Location; loc.Rule != alertRule {
		t.Fatalf("evidence rule %q, want the alert rule kept", loc.Rule)
	}
	for range 3 {
		if err := c.ingest(ctx, signal(types.ClassECCDBE, "n1", "GPU-n1")); err != nil {
			t.Fatal(err)
		}
	}
	trail, err := c.store.AuditTrail(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	confirmed := 0
	for _, entry := range trail {
		if entry.Action == evidence.ConfirmAction {
			confirmed++
		}
	}
	if confirmed != 1 {
		t.Fatalf("%d confirmation rows, want 1", confirmed)
	}
}

// One alert as the webhook receives it, for each shipped alert rule whose
// class the cloud pack replaces a node for, opens an incident that waits for a person
// under an Automatic policy: nothing is cordoned, drained or replaced.
func TestOneWebhookAlertDoesNotReplaceTheNode(t *testing.T) {
	ctx := context.Background()
	replaced := map[types.ProblemClass]bool{}
	for _, class := range cloudPackReplaceClasses(t) {
		replaced[class] = true
	}
	names := 0
	rules, err := os.ReadFile("../../configs/vmalert/gpu-rules.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, match := range regexp.MustCompile(`(?m)^\s*- alert:\s*(\S+)`).FindAllStringSubmatch(string(rules), -1) {
		name := match[1]
		sig, ok := detect.SignalFromAlert(detect.Alert{Status: "firing", StartsAt: time.Now(),
			Labels: map[string]string{"alertname": name, "Hostname": "n1", "UUID": "GPU-n1", "gpu": "0"}})
		if !ok || !replaced[sig.Class] {
			continue
		}
		names++
		t.Run(name, func(t *testing.T) {
			c, st, run := alertFixture(t, sig.Class)
			if err := c.ingest(ctx, sig); err != nil {
				t.Fatal(err)
			}
			id := incidentOn(t, st, "n1")
			if got := run(id); !strings.Contains(got, unconfirmedParkText) {
				t.Fatalf("%s, want the park of an unconfirmed alert", got)
			}
			trail, err := st.AuditTrail(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range trail {
				if entry.Actor == policyActor(autoPolicy) {
					t.Fatalf("the policy authorised %s: %s", entry.Action, entry.Result)
				}
			}
		})
	}
	if names == 0 {
		t.Fatal("no alert name maps to a class the cloud pack replaces a node for")
	}
}

// The node's report is recorded when it joins an alert's incident, once
// only, also before the evidence, which is written after the open commits; an
// incident the agent opened records nothing.
func TestNodeConfirmationBeforeTheEvidence(t *testing.T) {
	ctx := context.Background()
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	sig := signal(types.ClassECCDBE, "n1", "GPU-n1")
	confirmations := func(inc *types.Incident) int {
		t.Helper()
		for range 2 {
			if err := st.WithTx(ctx, func(tx store.Tx) error { return recordNodeConfirmation(ctx, tx, inc, sig) }); err != nil {
				t.Fatal(err)
			}
		}
		rows, err := st.AuditEntries(ctx, inc.ID, evidence.ConfirmAction)
		if err != nil {
			t.Fatal(err)
		}
		return len(rows)
	}
	evidenceRow := func(id string, loc types.LocationEvidence) {
		t.Helper()
		data, err := json.Marshal(types.IncidentEvidence{ObservedAt: time.Now(), Location: loc})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.AppendAudit(ctx, &types.AuditEntry{IncidentID: id, Time: time.Now(), Actor: "system",
			Action: evidence.AuditAction, Params: map[string]string{"incident_evidence": string(data)}}); err != nil {
			t.Fatal(err)
		}
	}
	for name, tc := range map[string]struct {
		node   string
		source types.SignalSource
		loc    *types.LocationEvidence
		want   int
	}{
		"before an alert's evidence":  {"n1", types.SourceAlertmanager, nil, 1},
		"after an alert's evidence":   {"n2", types.SourceAlertmanager, &types.LocationEvidence{Location: types.LocationUnknown, Rule: alertRule}, 1},
		"before the agent's evidence": {"n3", types.SourceAgentEvent, nil, 0},
		"after the agent's evidence":  {"n4", types.SourceAgentEvent, &types.LocationEvidence{Location: types.LocationThisNode, Rule: "evidence points to this node"}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			inc := &types.Incident{ID: "inc-" + tc.node, Class: types.ClassECCDBE, State: types.StateEvaluating,
				Target: types.Target{Node: tc.node}, OpenedAt: time.Now()}
			if err := st.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			if err := st.AppendAudit(ctx, openRow(inc, tc.source)); err != nil {
				t.Fatal(err)
			}
			if tc.loc != nil {
				evidenceRow(inc.ID, *tc.loc)
			}
			if got := confirmations(inc); got != tc.want {
				t.Fatalf("%d confirmation rows, want %d", got, tc.want)
			}
		})
	}
}
