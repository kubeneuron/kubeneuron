// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// The incident list carries, for a remove-first replacement that waits, the
// line kubeneuronctl status prints for it, and nothing for other incidents.
func TestIncidentListCarriesTheRemoveFirstHeldLine(t *testing.T) {
	held := &types.Incident{ID: "inc-1", State: types.StateExecuting, Target: types.Target{Node: "n1", GPUIndex: -1},
		RemoveFirst: &types.RemoveFirstRecord{RemoveFirstPlan: cloud.RemoveFirstPlan{Pool: "gpu", Phase: cloud.RemoveFirstResizing, State: map[string]string{
			types.RemoveFirstHeldFor: "remediation to be resumed", types.RemoveFirstHeldCurrent: "3", types.RemoveFirstHeldPlanned: "4"}}}}
	plain := &types.Incident{ID: "inc-2", State: types.StateExecuting, Target: types.Target{Node: "n2", GPUIndex: -1}}
	handler := operatorServer(&fakeOperator{incidents: []*types.Incident{held, plain}}, "secret")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest("GET", "/api/v1/incidents", "secret", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d %s", rec.Code, rec.Body.String())
	}
	var rows []map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows: %s", rec.Body.String())
	}
	var line, id string
	if err := json.Unmarshal(rows[0]["remove_first_held"], &line); err != nil {
		t.Fatalf("remove_first_held: %v in %s", err, rec.Body.String())
	}
	if want := "pool gpu: 3 of 4 nodes — replacement of n1 is waiting for remediation to be resumed (incident inc-1)"; line != want || line != types.RemoveFirstHeld(held) {
		t.Fatalf("remove_first_held = %q, want %q", line, want)
	}
	if err := json.Unmarshal(rows[0]["id"], &id); err != nil || id != "inc-1" {
		t.Fatalf("the row lost the incident's own fields: %s", rec.Body.String())
	}
	if raw, ok := rows[1]["remove_first_held"]; ok {
		t.Fatalf("remove_first_held on an incident that does not wait: %s", raw)
	}
}
