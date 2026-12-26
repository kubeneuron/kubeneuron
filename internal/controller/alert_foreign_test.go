// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/httpapi"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// alertRoutes are the two ways an alert reaches the controller: the
// Alertmanager webhook and the route vmalert posts to itself.
var alertRoutes = map[string]func(labels map[string]string) (path string, body any){
	"alertmanager": func(labels map[string]string) (string, any) {
		return "/api/v1/webhooks/alertmanager", map[string]any{"alerts": []any{
			map[string]any{"status": "firing", "startsAt": time.Now(), "labels": labels}}}
	},
	"vmalert": func(labels map[string]string) (string, any) {
		return "/api/v1/webhooks/vmalert/api/v2/alerts", []any{
			map[string]any{"startsAt": time.Now(), "endsAt": time.Now().Add(time.Hour), "labels": labels}}
	},
}

// postAlert sends an alert through the real handler of the route and returns
// the only incident on the node.
func postAlert(t *testing.T, c *Controller, st *sqlite.Store, route string, labels map[string]string) *types.Incident {
	t.Helper()
	api := httpapi.New(c)
	api.SetWebhookToken("hook")
	api.SetSignalCatalog(c.runtimeConfig(context.Background()).Catalog)
	path, content := alertRoutes[route](labels)
	body, err := json.Marshal(content)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(body)))
	req.Header.Set("Authorization", "Bearer hook")
	rec := httptest.NewRecorder()
	api.Routes().ServeHTTP(rec, req)
	if rec.Code/100 != 2 {
		t.Fatalf("%s: HTTP %d %s", route, rec.Code, rec.Body)
	}
	return openedIncident(t, st, labels["node"])
}

func openedIncident(t *testing.T, st *sqlite.Store, node string) *types.Incident {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		incs, err := st.ListIncidents(context.Background(), store.IncidentFilter{Node: node})
		if err != nil || len(incs) > 1 {
			t.Fatalf("incidents on %s: %d, %v", node, len(incs), err)
		}
		if len(incs) == 1 {
			return incs[0]
		}
		if time.Now().After(deadline) {
			t.Fatalf("the alert opened no incident on %s", node)
		}
		time.Sleep(time.Millisecond)
	}
}

func alertLabels(name, node, uuid string) map[string]string {
	labels := map[string]string{"alertname": name, "node": node, "gpu": "0", "severity": "critical"}
	if uuid != "" {
		labels["UUID"] = uuid
	}
	return labels
}

// shippedConfig is the shipped policies and playbooks in mode, with a gate
// that lets steps run.
func shippedConfig(t *testing.T, mode recoverymode.Mode) RuntimeConfig {
	t.Helper()
	engine, err := playbook.NewEngine(shippedPolicies(t, mode))
	if err != nil {
		t.Fatal(err)
	}
	return RuntimeConfig{Engine: engine, SafetyLimits: &safety.Limits{MaxConcurrentRemediations: 4},
		AcceleratorProfiles: []config.AcceleratorRuntimeProfile{testNVIDIAResetProfile()}}
}

// newAlertFixture is node-a with GPU-a, whose agent reported it, under the
// shipped policies.
func newAlertFixture(t *testing.T) *resetlessFixture {
	t.Helper()
	f := newResetlessFixture(t, map[string]*playbook.Playbook{})
	f.readyReport(t)
	f.lists(t, "GPU-a")
	if err := f.c.InstallRuntimeConfig(shippedConfig(t, "")); err != nil {
		t.Fatal(err)
	}
	return f
}

// lists stores a new report of node-a's agent that lists gpus.
func (f *resetlessFixture) lists(t *testing.T, gpus ...string) {
	t.Helper()
	f.node(t, func(n *types.Node) {
		for i, uuid := range gpus {
			n.GPUs = append(n.GPUs, types.GPUInfo{Index: i, UUID: uuid})
		}
	})
}

func (f *resetlessFixture) advances(t *testing.T, id string, passes int) *types.Incident {
	t.Helper()
	inc := mustIncident(t, f.st, id)
	for range passes {
		inc = f.advance(t, id)
	}
	return inc
}

// Two clusters behind one Alertmanager can have nodes of the same name. An
// alert about a GPU of the other machine starts no step on this one, and a
// person gets it; the same alert about a GPU that this node's agent lists
// starts the ladder as before.
func TestAlertAboutAnotherMachinesGPUStartsNoStep(t *testing.T) {
	for route := range alertRoutes {
		for _, name := range []string{"GpuDoubleBitEccVolatile", "GpuRowRemapFailure", "GpuRemappedRowsHigh", "GpuNvlinkCrcErrors", "GpuRowRemapPending"} {
			t.Run(route+"/"+name, func(t *testing.T) {
				f := newAlertFixture(t)
				id := postAlert(t, f.c, f.st, route, alertLabels(name, "node-a", "GPU-elsewhere")).ID
				f.lists(t, "GPU-a")
				inc := f.advances(t, id, 4)
				if cordons, drains := f.platform.count("cordon "), f.platform.count("drain "); cordons != 0 || drains != 0 {
					t.Fatalf("%d cordons and %d drains for a GPU the node's agent does not list", cordons, drains)
				}
				if inc.State != types.StateNeedsHuman {
					t.Fatalf("state = %s, want a person to get the incident", inc.State)
				}
				rows := trail(t, f.st, id)
				last := rows[len(rows)-1]
				if last.Action != "quarantine" || last.Params["cause"] != "agent_does_not_list_gpu" {
					t.Fatalf("last row = %s %v", last.Action, last.Params)
				}
				if got := f.messages(); len(got) != 2 || !strings.Contains(got[1], "the agent of node node-a does not list that GPU") {
					t.Fatalf("messages = %q, want the opening and one that says what the agent lists", got)
				}
			})
		}
		t.Run(route+"/listed", func(t *testing.T) {
			f := newAlertFixture(t)
			id := postAlert(t, f.c, f.st, route, alertLabels("GpuDoubleBitEccVolatile", "node-a", "GPU-a")).ID
			f.lists(t, "GPU-a")
			if inc := f.advances(t, id, 4); inc.State != types.StateAwaitingApproval || f.platform.count("cordon ") != 1 {
				t.Fatalf("state = %s with %d cordons, want one cordon and the drain waiting for approval", inc.State, f.platform.count("cordon "))
			}
		})
	}
}

// Under an Automatic policy nobody is asked: the same alert must not recycle
// or replace the node.
func TestAlertAboutAnotherMachinesGPUStartsNoAutomaticStep(t *testing.T) {
	for route := range alertRoutes {
		for _, action := range []string{"platform.recycle_node", "platform.replace_node"} {
			for _, uuid := range []string{"GPU-elsewhere", "GPU-n1"} {
				t.Run(route+"/"+action+"/"+uuid, func(t *testing.T) {
					c, st, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
					engine, err := playbook.NewEngine(map[string]*playbook.Playbook{"ladder": cordonDrainThen("ladder", action, "")},
						[]playbook.Policy{{
							Name: autoPolicy, Class: types.ClassECCDBE, Playbook: "ladder", Mode: recoverymode.Automatic,
							Automatic: autoSettings(), ReplacementStrategy: recoverymode.RemoveFirst, RecycleEnabled: true,
						}})
					if err != nil {
						t.Fatal(err)
					}
					c.SetEngine(engine)
					agentReports(t, st, "n1", "GPU-n1")
					id := postAlert(t, c, st, route, alertLabels("GpuDoubleBitEccVolatile", "n1", uuid)).ID
					agentReports(t, st, "n1", "GPU-n1")
					inc := step(t, c, st, id, 200)
					started := slices.ContainsFunc(trail(t, st, id), func(e *types.AuditEntry) bool { return e.ToState == types.StateExecuting })
					if uuid == "GPU-n1" {
						if !started {
							t.Fatalf("state = %s and no step started for a GPU the agent lists", inc.State)
						}
						return
					}
					if started || inc.State != types.StateNeedsHuman {
						t.Fatalf("state = %s, a step started: %v, want no step and a person", inc.State, started)
					}
				})
			}
		}
	}
}

// The mark on a degraded node keeps new GPU work away from it, so it needs
// the same agreement: when the incident changes its state and in the janitor.
func TestAlertAboutAnotherMachinesGPUDoesNotMarkTheNode(t *testing.T) {
	ctx := context.Background()
	for route := range alertRoutes {
		// The first runs a ladder, the second is only observed.
		for _, name := range []string{"GpuDoubleBitEccVolatile", "GpuTempCritical"} {
			for _, uuid := range []string{"GPU-elsewhere", "GPU-node-a"} {
				t.Run(route+"/"+name+"/"+uuid, func(t *testing.T) {
					c, st, p := taintFixture(t, DegradedTaintPolicy{})
					rc := shippedConfig(t, "")
					rc.DegradedTaint = DegradedTaintPolicy{Enabled: true, Effect: "NoSchedule"}
					if err := c.InstallRuntimeConfig(rc); err != nil {
						t.Fatal(err)
					}
					if err := st.UpsertNode(ctx, &types.Node{Name: "node-a"}); err != nil {
						t.Fatal(err)
					}
					agentReports(t, st, "node-a", "GPU-node-a")
					id := postAlert(t, c, st, route, alertLabels(name, "node-a", uuid)).ID
					agentReports(t, st, "node-a", "GPU-node-a")
					want := uuid == "GPU-node-a"
					if err := c.advance(ctx, mustIncident(t, st, id)); err != nil {
						t.Fatal(err)
					}
					if _, marked := p.marked("node-a"); marked != want {
						t.Fatalf("marked = %v after the incident moved to %s, want %v", marked, mustIncident(t, st, id).State, want)
					}
					if err := p.RemoveDegradedTaint(ctx, "node-a"); err != nil {
						t.Fatal(err)
					}
					c.reconcileDegradedTaints(ctx)
					if _, marked := p.marked("node-a"); marked != want {
						t.Fatalf("marked = %v by the janitor, want %v", marked, want)
					}
				})
			}
		}
	}
}
