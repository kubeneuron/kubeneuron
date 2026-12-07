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
	incomplete := func(result decision.Result) bool {
		return result.State == decision.StateUnknown && !result.Permitted() && slices.Contains(result.ReasonCodes, decision.ReasonSnapshotIncomplete)
	}
	readiness, err := ops.NodeReadiness(t.Context(), "no-agent")
	if err != nil || !incomplete(readiness.Decision) {
		t.Fatalf("readiness = %+v, %v; want Unknown/SnapshotIncomplete", readiness, err)
	}
	for _, profile := range []operations.HealthCheckProfile{operations.HealthCheckPassive, operations.HealthCheckQuick, operations.HealthCheckExtended} {
		run, _, err := ops.CreateHealthCheck(t.Context(), "alice", operations.HealthCheckRequest{
			Node: "no-agent", Profile: profile, Reason: "check", IdempotencyKey: string(profile),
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
		Node: "no-agent", Action: types.AcceleratorActionResetDevice, Scope: types.AcceleratorScopePhysicalDevice,
		Class: "gpu-xid-79", Rationale: "check", IdempotencyKey: "simulate",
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
	if _, err := ops.NodeReadiness(t.Context(), "nowhere"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("readiness of a node the cluster does not have = %v, want not found", err)
	}
	_, _, err = ops.CreateHealthCheck(t.Context(), "alice", operations.HealthCheckRequest{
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
