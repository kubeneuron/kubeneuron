// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/internal/httpapi"
	"github.com/kubeneuron/kubeneuron/internal/operations"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

var _ httpapi.ClusterNodeReader = (*Controller)(nil)

// A node of the cluster whose agent never registered, and which advertises no
// accelerator device, is not in the inventory. A manual incident for the whole
// node still opens; a GPU on it cannot be named, and a name the cluster does
// not have, or a node marked gone that the cluster no longer lists, is refused.
func TestManualIncidentForAClusterNodeWithoutAnAgentOpens(t *testing.T) {
	c, st := newIngestTestController(t)
	c.platform = &labelledNodes{labels: map[string]map[string]string{"no-agent": {}}}
	if err := st.UpsertAgentRegistration(t.Context(), &types.Node{Name: "gone", UID: "gone-uid", AgentLastSeen: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkAgentNodeDeleted(t.Context(), "gone", "gone-uid", time.Now()); err != nil {
		t.Fatal(err)
	}
	api := httpapi.New(c)
	api.EnableOperatorAPI(c, "test-token")
	api.SetReadyCheck(func() bool { return true })
	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/incidents", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-token")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		api.Routes().ServeHTTP(rec, req)
		return rec
	}

	for _, tc := range []struct {
		name, body, want string
	}{
		{"node the cluster does not have", `{"node":"nowhere","class":"ecc-dbe","actor":"alice"}`,
			`node "nowhere" is not a node of the cluster`},
		{"GPU on a node without an agent", `{"node":"no-agent","class":"ecc-dbe","gpu_uuid":"GPU-0","actor":"alice"}`,
			`node "no-agent" has no registered agent, so GPU "GPU-0" is not known on it`},
		{"node marked gone", `{"node":"gone","class":"ecc-dbe","actor":"alice"}`,
			`node "gone" is gone from the cluster`},
	} {
		if rec := post(tc.body); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.want) {
			t.Fatalf("%s: manual incident = %d %q, want 400 %q", tc.name, rec.Code, rec.Body.String(), tc.want)
		}
	}
	if incidents, err := st.ListIncidents(t.Context(), store.IncidentFilter{}); err != nil || len(incidents) != 0 {
		t.Fatalf("incidents after refusals = %+v, %v; want none", incidents, err)
	}

	if rec := post(`{"node":"no-agent","class":"ecc-dbe","actor":"alice"}`); rec.Code != http.StatusAccepted {
		t.Fatalf("whole-node incident = %d %q, want 202", rec.Code, rec.Body.String())
	}
	incidents, err := st.ListIncidents(t.Context(), store.IncidentFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(incidents) != 1 || incidents[0].Target.Node != "no-agent" || incidents[0].Target.GPUUUID != "" {
		t.Fatalf("incidents = %+v, want one whole-node incident on no-agent", incidents)
	}
}

// A node of the cluster whose agent never registered has no inventory row and
// no UID, so the shared evaluator answers Unknown/SnapshotIncomplete for every
// request: readiness, health checks and simulations get a record, and none of
// them queues an action or is permitted. A name the cluster does not have is
// still not found.
func TestDecisionRoutesOnAClusterNodeWithoutAnAgent(t *testing.T) {
	c, _ := newIngestTestController(t)
	c.platform = &labelledNodes{labels: map[string]map[string]string{"no-agent": {}}}
	ops := c.Operations()
	checkJudgedWithoutAnAgent(t, ops, "no-agent")
	if _, err := ops.NodeReadiness(t.Context(), "nowhere"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("readiness of a node the cluster does not have = %v, want not found", err)
	}
	_, _, err := ops.CreateHealthCheck(t.Context(), "alice", operations.HealthCheckRequest{
		Node: "nowhere", Profile: operations.HealthCheckPassive, Reason: "check", IdempotencyKey: "nowhere",
	})
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("health check on a node the cluster does not have = %v, want not found", err)
	}
	_, _, err = ops.CreateSimulation(t.Context(), "alice", operations.SimulationRequest{
		Node: "nowhere", Class: "gpu-xid-79", Rationale: "check", IdempotencyKey: "nowhere",
	})
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("simulation on a node the cluster does not have = %v, want not found", err)
	}
}

// checkJudgedWithoutAnAgent asserts that readiness, health checks and
// simulations judge node as a node of the cluster with no agent: each gets a
// record that is Unknown/SnapshotIncomplete and not permitted, and none of
// them queues an action.
func checkJudgedWithoutAnAgent(t *testing.T, ops *operations.Manager, node string) {
	t.Helper()
	incomplete := func(result decision.Result) bool {
		return result.State == decision.StateUnknown && !result.Permitted() && slices.Contains(result.ReasonCodes, decision.ReasonSnapshotIncomplete)
	}
	readiness, err := ops.NodeReadiness(t.Context(), node)
	if err != nil || !incomplete(readiness.Decision) {
		t.Fatalf("readiness = %+v, %v; want Unknown/SnapshotIncomplete", readiness, err)
	}
	for _, profile := range []operations.HealthCheckProfile{operations.HealthCheckPassive, operations.HealthCheckQuick, operations.HealthCheckExtended} {
		run, _, err := ops.CreateHealthCheck(t.Context(), "alice", operations.HealthCheckRequest{
			Node: node, Profile: profile, Reason: "check", IdempotencyKey: node + string(profile),
		})
		if err != nil {
			t.Fatalf("%s health check = %v, want a run", profile, err)
		}
		want := "blocked"
		if profile == operations.HealthCheckPassive {
			want = "completed"
		}
		if run.State != want || run.ActionID != "" || !incomplete(run.Decision) {
			t.Fatalf("%s health check = state %s action %q decision %s %v, want %s, no action, Unknown/SnapshotIncomplete", profile, run.State, run.ActionID, run.Decision.State, run.Decision.ReasonCodes, want)
		}
	}
	simulation, _, err := ops.CreateSimulation(t.Context(), "alice", operations.SimulationRequest{
		Node: node, Action: types.AcceleratorActionResetDevice, Scope: types.AcceleratorScopePhysicalDevice,
		Class: "gpu-xid-79", Rationale: "check", IdempotencyKey: node + "/simulate",
	})
	if err != nil {
		t.Fatalf("simulation with an action = %v, want a record", err)
	}
	if !incomplete(simulation.Decision) {
		t.Fatalf("simulation decision = %s %v, want Unknown/SnapshotIncomplete", simulation.Decision.State, simulation.Decision.ReasonCodes)
	}
	dispatch := false
	for _, step := range simulation.Steps {
		switch step.ID {
		case "acquire-ownership", "dispatch", "verify":
			dispatch = dispatch || step.ID == "dispatch"
			if step.WouldRun {
				t.Fatalf("simulation step %s would run on a node without an agent", step.ID)
			}
		}
	}
	if !dispatch {
		t.Fatalf("simulation steps = %+v, want a dispatch step that would not run", simulation.Steps)
	}
}

// A node marked gone whose name the cluster lists again, with no agent and no
// advertised device, is judged by readiness, health checks and simulations as
// a node of the cluster without an agent, not by the record or the reports of
// the node that left. A gone node the cluster does not list is still refused
// as gone, and a failed read of the cluster is unavailable.
func TestDecisionRoutesOnAGoneNodeTheClusterListsAgain(t *testing.T) {
	c, st := newIngestTestController(t)
	nodes := &labelledNodes{labels: map[string]map[string]string{"back": {}}}
	c.platform = nodes
	for _, name := range []string{"back", "gone"} {
		if err := st.UpsertAgentRegistration(t.Context(), &types.Node{Name: name, UID: name + "-uid", AgentLastSeen: time.Now(), GPUs: []types.GPUInfo{{Index: 0, UUID: "GPU-" + name}}}); err != nil {
			t.Fatal(err)
		}
		if err := st.UpsertAcceleratorReport(t.Context(), &types.AgentAcceleratorReport{
			Node: name, NodeUID: name + "-uid", BootID: "boot", Vendor: types.AcceleratorVendorNVIDIA,
			ObservedAt: time.Now().UTC(), DriverVersion: "1", RuntimeVersion: "1",
			TopologySafety: types.AcceleratorTopologyVerifiedUnpartitioned,
			Readiness:      types.AcceleratorReadinessReady,
			Devices:        []types.AgentAcceleratorDevice{{ID: "GPU-" + name, Kind: types.AcceleratorDevicePhysical, Family: types.AcceleratorFamilyGPU}},
		}); err != nil {
			t.Fatal(err)
		}
		if err := st.MarkAgentNodeDeleted(t.Context(), name, name+"-uid", time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if reports, err := st.ListAcceleratorReports(t.Context(), "back"); err != nil || len(reports) != 1 {
		t.Fatalf("reports kept for the node that left = %d, %v; want 1", len(reports), err)
	}
	ops := c.Operations()
	checkJudgedWithoutAnAgent(t, ops, "back")
	if readiness, err := ops.NodeReadiness(t.Context(), "back"); err != nil || readiness.Snapshot.Node.UID != "" || readiness.Snapshot.Report != nil {
		t.Fatalf("readiness of the node back in the cluster = %+v, %v; want no record or report of the node that left", readiness, err)
	}
	if readiness, err := ops.NodeReadinessWithTopology(t.Context(), "back"); err != nil || readiness.Topology != nil {
		t.Fatalf("readiness with topology of the node back in the cluster = %+v, %v; want readiness without the topology of the node that left", readiness, err)
	}

	routes := func(node string) map[string]func() error {
		return map[string]func() error{
			"readiness": func() error { _, err := ops.NodeReadiness(t.Context(), node); return err },
			"health check": func() error {
				_, _, err := ops.CreateHealthCheck(t.Context(), "alice", operations.HealthCheckRequest{
					Node: node, Profile: operations.HealthCheckQuick, Reason: "check", IdempotencyKey: node + "/refused-check",
				})
				return err
			},
			"simulation": func() error {
				_, _, err := ops.CreateSimulation(t.Context(), "alice", operations.SimulationRequest{
					Node: node, Class: "gpu-xid-79", Rationale: "check", IdempotencyKey: node + "/refused-simulation",
				})
				return err
			},
		}
	}
	for name, route := range routes("gone") {
		if err := route(); !errors.Is(err, operations.ErrNodeGone) {
			t.Fatalf("%s on a gone node the cluster does not list = %v, want gone", name, err)
		}
	}
	nodes.mu.Lock()
	nodes.err = errors.New("node read failed")
	nodes.mu.Unlock()
	for name, route := range routes("back") {
		if err := route(); !errors.Is(err, operations.ErrUnavailable) || err.Error() != "node inventory unavailable" {
			t.Fatalf("%s while the cluster cannot be read = %v, want unavailable", name, err)
		}
	}
	for _, node := range []string{"back", "gone"} {
		if action, err := st.NextPendingAction(t.Context(), node); action != nil || (err != nil && !errors.Is(err, store.ErrNotFound)) {
			t.Fatalf("pending action on %s = %+v, %v; want none", node, action, err)
		}
	}
}
