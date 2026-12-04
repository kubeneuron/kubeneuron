// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/inventory"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

type noNodesOperator struct{ *fakeOperator }

func (noNodesOperator) Nodes(context.Context) ([]*types.Node, error) { return nil, nil }

// An empty list is a JSON array, never null, so a client reads "no items"
// the same way it reads items.
func TestListEndpointsAnswerAnEmptyArray(t *testing.T) {
	plain := operatorServer(noNodesOperator{&fakeOperator{}}, "secret")
	for _, path := range []string{"/api/v1/incidents", "/api/v1/incidents?node=gpu-a", "/api/v1/nodes"} {
		rec := httptest.NewRecorder()
		plain.ServeHTTP(rec, operatorRequest(http.MethodGet, path, "secret", ""))
		if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "[]" {
			t.Fatalf("GET %s = %d %q, want 200 []", path, rec.Code, rec.Body.String())
		}
	}

	handler, closeStore := newOperationalHTTPServer(t)
	defer closeStore()
	for _, path := range []string{
		"/api/v1/candidates", "/api/v1/previews", "/api/v1/health-checks", "/api/v1/nodes/gpu-a/health-checks",
		"/api/v1/simulations", "/api/v1/autonomy/plans", "/api/v1/audit-events", "/api/v1/runtime-contract-qualifications",
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, operatorRequest(http.MethodGet, path, "secret", ""))
		var page struct {
			Items json.RawMessage `json:"items"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &page) != nil || string(page.Items) != "[]" {
			t.Fatalf("GET %s = %d %q, want 200 with items []", path, rec.Code, rec.Body.String())
		}
	}
}

type selectorListOperator struct{ *fakeOperator }

func (selectorListOperator) Nodes(context.Context) ([]*types.Node, error) {
	return []*types.Node{{Name: "excluded"}, {Name: "selected"}, {Name: "labels-unread"}}, nil
}

func (selectorListOperator) NodesOutsideAgentSelector(context.Context, []*types.Node) map[string]bool {
	return map[string]bool{"excluded": true}
}

func TestNodeListMarksOnlyConfirmedSelectorExclusions(t *testing.T) {
	server := operatorServer(selectorListOperator{&fakeOperator{}}, "secret")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, operatorRequest(http.MethodGet, "/api/v1/nodes", "secret", ""))
	var rows []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Fatalf("unexpected rows: %v", rows)
	}
	for _, row := range rows {
		v, present := row["outside_agent_selector"]
		if present != (row["name"] == "excluded") || (present && v != true) {
			t.Errorf("unexpected node: %v", row)
		}
	}
}

type refusalListOperator struct{ *fakeOperator }

func (refusalListOperator) Nodes(context.Context) ([]*types.Node, error) {
	return []*types.Node{{Name: "smi"}, {Name: "driver"}, {Name: "started"}}, nil
}

func (refusalListOperator) NodesAgentStartRefusals(context.Context) map[string]string {
	return map[string]string{"smi": "SMIMissing", "driver": "DriverUnavailable"}
}

// A node whose agent does not start carries the cause in the node list. Any
// other node carries no such field, nor does any node of a backend that does
// not read the agent Pods.
func TestNodeListNamesWhyAnAgentDoesNotStart(t *testing.T) {
	for _, tc := range []struct {
		name     string
		operator OperatorBackend
		want     map[string]any
	}{
		{"agent Pods read", refusalListOperator{&fakeOperator{}}, map[string]any{"smi": "SMIMissing", "driver": "DriverUnavailable"}},
		{"agent Pods not read", selectorListOperator{&fakeOperator{}}, map[string]any{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			operatorServer(tc.operator, "secret").ServeHTTP(rec, operatorRequest(http.MethodGet, "/api/v1/nodes", "secret", ""))
			var rows []map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &rows); err != nil {
				t.Fatal(err)
			}
			if len(rows) != 3 {
				t.Fatalf("unexpected rows: %v", rows)
			}
			for _, row := range rows {
				name, _ := row["name"].(string)
				v, present := row["agent_start_refusal"]
				if want, named := tc.want[name]; present != named || v != want {
					t.Errorf("unexpected node: %v", row)
				}
			}
		})
	}
}

type heartbeatListOperator struct{ *fakeOperator }

func (heartbeatListOperator) Nodes(context.Context) ([]*types.Node, error) {
	now := time.Now()
	return []*types.Node{
		{Name: "recent", AgentLastSeen: now.Add(-time.Minute)},
		{Name: "silent", AgentLastSeen: now.Add(-inventory.AgentFreshness - time.Minute)},
		{Name: "never"},
		{Name: "ahead", AgentLastSeen: now.Add(time.Hour)},
	}, nil
}

// Every row of the node list says whether its agent reports, by the bound the
// inventory summary counts reporting nodes by, so the panel needs no clock.
func TestNodeListSaysWhetherTheAgentReports(t *testing.T) {
	rec := httptest.NewRecorder()
	operatorServer(heartbeatListOperator{&fakeOperator{}}, "secret").ServeHTTP(rec, operatorRequest(http.MethodGet, "/api/v1/nodes", "secret", ""))
	var rows []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &rows); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"recent": true, "silent": false, "never": false, "ahead": false}
	if len(rows) != len(want) {
		t.Fatalf("unexpected rows: %v", rows)
	}
	for _, row := range rows {
		name, _ := row["name"].(string)
		if v, present := row["agent_reporting"]; !present || v != want[name] {
			t.Errorf("unexpected node: %v", row)
		}
	}
}
