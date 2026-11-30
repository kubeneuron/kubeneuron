// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// The incident list marks an incident that only records a lifetime count and
// is observed, and no other: not one of that class in another state, and not
// an observed incident of another class.
func TestIncidentListMarksAnObservedLifetimeCount(t *testing.T) {
	gpu := types.Target{Node: "n1", GPUUUID: "GPU-1", GPUIndex: 3}
	handler := operatorServer(&fakeOperator{incidents: []*types.Incident{
		{ID: "history", Class: types.ClassECCDBEHistory, State: types.StateObserving, Target: gpu},
		{ID: "history-human", Class: types.ClassECCDBEHistory, State: types.StateNeedsHuman, Target: gpu},
		{ID: "fault", Class: types.ClassECCDBE, State: types.StateObserving, Target: gpu},
	}}, "secret")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest("GET", "/api/v1/incidents", "secret", ""))
	var rows []struct {
		ID                    string `json:"id"`
		ObservedLifetimeCount *bool  `json:"observed_lifetime_count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rows); err != nil || len(rows) != 3 {
		t.Fatalf("status %d, rows %s: %v", rec.Code, rec.Body.String(), err)
	}
	for _, row := range rows {
		if marked := row.ObservedLifetimeCount != nil && *row.ObservedLifetimeCount; marked != (row.ID == "history") {
			t.Errorf("%s: observed_lifetime_count in %s", row.ID, rec.Body.String())
		}
	}
}
