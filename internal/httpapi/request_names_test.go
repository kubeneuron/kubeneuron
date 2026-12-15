// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// nodeRecordsOperator answers Node from a fixed set of records: a name it
// lacks is not found, and err, when set, answers every name.
type nodeRecordsOperator struct {
	*fakeOperator
	nodes map[string]*types.Node
	err   error
}

func (o nodeRecordsOperator) Node(_ context.Context, name string) (*types.Node, error) {
	if o.err != nil {
		return nil, o.err
	}
	if node, ok := o.nodes[name]; ok {
		return node, nil
	}
	return nil, store.ErrNotFound
}

// A manual incident names a node the inventory has and has not marked gone,
// as an alert's node must; it is refused otherwise, with or without a GPU,
// and no signal is sent.
func TestManualIncidentForANodeOutsideTheInventoryIsRefused(t *testing.T) {
	deleted := time.Now()
	nodes := map[string]*types.Node{
		"n1":   {Name: "n1", GPUs: []types.GPUInfo{{Index: 0, UUID: "GPU-0"}}},
		"gone": {Name: "gone", DeletedAt: &deleted},
	}
	for _, tc := range []struct {
		name, body string
		err        error
		code       int
		want       string
	}{
		{"known node", `{"node":"n1","class":"ecc-dbe","actor":"alice"}`, nil, http.StatusAccepted, ""},
		{"unknown node", `{"node":"n2","class":"ecc-dbe","actor":"alice"}`, nil, http.StatusBadRequest,
			`node "n2" is not in the inventory: send a node from GET /api/v1/nodes`},
		{"unknown node with a GPU", `{"node":"n2","class":"ecc-dbe","gpu_uuid":"GPU-0","actor":"alice"}`, nil, http.StatusBadRequest,
			`node "n2" is not in the inventory, so GPU "GPU-0" cannot be found on it`},
		{"gone node", `{"node":"gone","class":"ecc-dbe","actor":"alice"}`, nil, http.StatusBadRequest,
			`node "gone" is gone from the cluster, so no incident is opened for it`},
		{"inventory unavailable", `{"node":"n1","class":"ecc-dbe","actor":"alice"}`, errors.New("database is locked"), http.StatusServiceUnavailable,
			"node inventory unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &registrationBackend{}
			s := New(backend)
			s.EnableOperatorAPI(nodeRecordsOperator{&fakeOperator{}, nodes, tc.err}, "secret")
			rec := httptest.NewRecorder()
			s.Routes().ServeHTTP(rec, operatorRequest("POST", "/api/v1/incidents", "secret", tc.body))
			if rec.Code != tc.code || strings.TrimSpace(rec.Body.String()) != tc.want && tc.want != "" {
				t.Fatalf("manual incident = %d %q, want %d %q", rec.Code, rec.Body.String(), tc.code, tc.want)
			}
			if signals := len(backend.signals); (tc.code == http.StatusAccepted) != (signals == 1) {
				t.Fatalf("signals = %+v", backend.signals)
			}
		})
	}
}

// clusterNodesOperator also reads the cluster's nodes, which hold nodes the
// inventory does not.
type clusterNodesOperator struct {
	nodeRecordsOperator
	cluster map[string]bool
	err     error
}

func (o clusterNodesOperator) NodeInCluster(_ context.Context, name string) (bool, error) {
	return o.cluster[name], o.err
}

// With the cluster's nodes to read, a node that is not in the inventory but
// is a node of the cluster takes a whole-node incident; it has no GPU to
// name, and a name the cluster does not have is refused. A node marked gone
// that the cluster has again is such a node; one it does not have is gone.
func TestManualIncidentForAClusterNodeOutsideTheInventory(t *testing.T) {
	deleted := time.Now()
	nodes := map[string]*types.Node{"gone": {Name: "gone", DeletedAt: &deleted}, "back": {Name: "back", DeletedAt: &deleted}}
	cluster := map[string]bool{"no-agent": true, "back": true}
	for _, tc := range []struct {
		name, body string
		err        error
		code       int
		want       string
	}{
		{"node of the cluster", `{"node":"no-agent","class":"ecc-dbe","actor":"alice"}`, nil, http.StatusAccepted, ""},
		{"GPU on it", `{"node":"no-agent","class":"ecc-dbe","gpu_uuid":"GPU-0","actor":"alice"}`, nil, http.StatusBadRequest,
			`node "no-agent" has no registered agent, so GPU "GPU-0" is not known on it: leave gpu_uuid out for an incident for the whole node`},
		{"not a node of the cluster", `{"node":"n2","class":"ecc-dbe","actor":"alice"}`, nil, http.StatusBadRequest,
			`node "n2" is not a node of the cluster, so no incident is opened for it`},
		{"gone node", `{"node":"gone","class":"ecc-dbe","actor":"alice"}`, nil, http.StatusBadRequest,
			`node "gone" is gone from the cluster, so no incident is opened for it`},
		{"gone node back in the cluster", `{"node":"back","class":"ecc-dbe","actor":"alice"}`, nil, http.StatusAccepted, ""},
		{"GPU on a gone node back in the cluster", `{"node":"back","class":"ecc-dbe","gpu_uuid":"GPU-0","actor":"alice"}`, nil, http.StatusBadRequest,
			`node "back" has no registered agent, so GPU "GPU-0" is not known on it: leave gpu_uuid out for an incident for the whole node`},
		{"cluster unreadable", `{"node":"no-agent","class":"ecc-dbe","actor":"alice"}`, errors.New("apiserver timeout"), http.StatusServiceUnavailable,
			"node inventory unavailable"},
		{"cluster unreadable for a gone node", `{"node":"gone","class":"ecc-dbe","actor":"alice"}`, errors.New("apiserver timeout"), http.StatusServiceUnavailable,
			"node inventory unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &registrationBackend{}
			s := New(backend)
			s.EnableOperatorAPI(clusterNodesOperator{nodeRecordsOperator{fakeOperator: &fakeOperator{}, nodes: nodes}, cluster, tc.err}, "secret")
			rec := httptest.NewRecorder()
			s.Routes().ServeHTTP(rec, operatorRequest("POST", "/api/v1/incidents", "secret", tc.body))
			if rec.Code != tc.code || strings.TrimSpace(rec.Body.String()) != tc.want && tc.want != "" {
				t.Fatalf("manual incident = %d %q, want %d %q", rec.Code, rec.Body.String(), tc.code, tc.want)
			}
			if signals := len(backend.signals); (tc.code == http.StatusAccepted) != (signals == 1) {
				t.Fatalf("signals = %+v", backend.signals)
			}
			if tc.code == http.StatusAccepted && (!strings.Contains(tc.body, `"node":"`+backend.signals[0].Target.Node+`"`) || backend.signals[0].Target.GPUUUID != "") {
				t.Fatalf("signal target = %+v, want the whole node of %s", backend.signals[0].Target, tc.body)
			}
		})
	}
}

// A UUID that the node's GPU list has twice names no one index: the shipped
// agent never reports such a list, but another client can, and a manual
// incident for it is refused rather than opened on the first index.
func TestManualIncidentForAUUIDReportedTwiceIsRefused(t *testing.T) {
	nodes := map[string]*types.Node{"n1": {Name: "n1", GPUs: []types.GPUInfo{{Index: 0, UUID: "GPU-0"}, {Index: 1, UUID: "GPU-0 "}}}}
	backend := &registrationBackend{}
	s := New(backend)
	s.EnableOperatorAPI(nodeRecordsOperator{fakeOperator: &fakeOperator{}, nodes: nodes}, "secret")
	rec := httptest.NewRecorder()
	s.Routes().ServeHTTP(rec, operatorRequest("POST", "/api/v1/incidents", "secret", `{"node":"n1","class":"ecc-dbe","gpu_uuid":"GPU-0","actor":"alice"}`))
	want := `GPU "GPU-0" appears 2 times among the GPUs that the agent of node "n1" reported, so its index is not known: no incident is opened for that GPU`
	if rec.Code != http.StatusBadRequest || strings.TrimSpace(rec.Body.String()) != want || len(backend.signals) != 0 {
		t.Fatalf("= %d %q signals=%+v, want 400 %q", rec.Code, rec.Body.String(), backend.signals, want)
	}
}

// A negative resource_version or park_epoch is neither the value a client
// read nor 0, so it is refused before the request reaches a store; it used to
// be taken as 0.
func TestNegativeVersionsAreRefused(t *testing.T) {
	incidentRoutes := []struct{ url, body, field string }{
		{"/api/v1/incidents/inc-1/resolve", `{"actor":"alice","resource_version":-1}`, "resource_version"},
		{"/api/v1/incidents/inc-1/resolve", `{"actor":"alice","cloud_operation_settled":true,"resource_version":-1}`, "resource_version"},
		{"/api/v1/incidents/inc-1/acknowledge", `{"actor":"alice","reason":"seen","resource_version":-1}`, "resource_version"},
		{"/api/v1/incidents/inc-1/approve", `{"actor":"alice","park_epoch":-1}`, "park_epoch"},
		{"/api/v1/incidents/inc-1/reject", `{"actor":"alice","park_epoch":-1}`, "park_epoch"},
	}
	for _, route := range incidentRoutes {
		reached := errors.New("the request reached the store")
		op := &failingDecisions{fakeOperator: &fakeOperator{decisionErr: reached}, err: reached}
		r := operatorRequest("POST", route.url, "secret", route.body)
		r.Header.Set("Idempotency-Key", "k1")
		rec := httptest.NewRecorder()
		operatorServer(op, "secret").ServeHTTP(rec, r)
		if want := route.field + " must not be negative, got -1: send the value you read, or leave it out for no check"; rec.Code != http.StatusBadRequest || strings.TrimSpace(rec.Body.String()) != want {
			t.Errorf("%s %s = %d %q, want 400 %q", route.url, route.body, rec.Code, rec.Body.String(), want)
		}
	}
	handler, cleanup := newOperationalHTTPServer(t, roleTokenAuthenticator{
		"platform-credential": {Actor: "platform-user", Method: "kubernetes", HoldsRoles: heldRoles("platform")},
	})
	defer cleanup()
	for _, route := range []struct{ method, url, token, body string }{
		{http.MethodDelete, "/api/v1/candidates/cand-1", "secret", `{"actor":"alice","reason":"superseded","resource_version":-1}`},
		{http.MethodPost, "/api/v1/health-checks/hc-1/cancel", "secret", `{"actor":"alice","resource_version":-1}`},
		{http.MethodPost, "/api/v1/incidents/from-simulation", "secret", `{"actor":"alice","simulation_id":"sim-1","rationale":"r","resource_version":-1}`},
		{http.MethodPost, "/api/v1/autonomy/plans/plan-1/simulation", "secret", `{"actor":"alice","simulation_id":"sim-1","resource_version":-1}`},
		{http.MethodPost, "/api/v1/autonomy/plans/plan-1/approve", "platform-credential", `{"actor":"alice","role":"platform","resource_version":-1}`},
		{http.MethodPost, "/api/v1/autonomy/plans/plan-1/pause", "secret", `{"actor":"alice","reason":"r","resource_version":-1}`},
		{http.MethodPost, "/api/v1/autonomy/plans/plan-1/resume", "secret", `{"actor":"alice","reason":"r","resource_version":-1}`},
		{http.MethodPost, "/api/v1/autonomy/plans/plan-1/rollback", "secret", `{"actor":"alice","reason":"r","resource_version":-1}`},
		{http.MethodPost, "/api/v1/runtime-contract-qualifications/q-1/observe", "secret", `{"actor":"alice","resource_version":-1}`},
	} {
		r := operatorRequest(route.method, route.url, route.token, route.body)
		r.Header.Set("Idempotency-Key", "k1")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		if want := "resource_version must not be negative, got -1: send the value you read, or leave it out for no check"; rec.Code != http.StatusBadRequest || strings.TrimSpace(rec.Body.String()) != want {
			t.Errorf("%s %s = %d %q, want 400 %q", route.method, route.url, rec.Code, rec.Body.String(), want)
		}
	}
}

// Through the API, a simulation or a health check that names a device the
// node's report does not list is a 400, not a record.
func TestOperationsRefuseADeviceTheReportDoesNotList(t *testing.T) {
	handler, cleanup := newOperationalHTTPServer(t)
	defer cleanup()
	for i, route := range []struct{ url, body string }{
		{"/api/v1/simulations", `{"actor":"alice","node":"gpu-a","device_id":"GPU-x","class":"ecc-dbe","rationale":"check path"}`},
		{"/api/v1/simulations", `{"actor":"alice","node":"gpu-a","device_id":"GPU-x","action":"reset-device","scope":"physical-device","class":"ecc-dbe","rationale":"check path"}`},
		{"/api/v1/health-checks", `{"actor":"alice","node":"gpu-a","device_id":"GPU-x","profile":"Passive","reason":"capture baseline"}`},
	} {
		r := operatorRequest(http.MethodPost, route.url, "secret", route.body)
		r.Header.Set("Idempotency-Key", "device-"+string(rune('a'+i)))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		want := `device "GPU-x" is not among the devices in the accelerator reports of node "gpu-a": send a device ID from GET /api/v1/nodes/gpu-a/accelerators`
		if rec.Code != http.StatusBadRequest || strings.TrimSpace(rec.Body.String()) != want {
			t.Errorf("%s %s = %d %q, want 400 %q", route.url, route.body, rec.Code, rec.Body.String(), want)
		}
	}
}
