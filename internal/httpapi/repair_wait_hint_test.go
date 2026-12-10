// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

type trailOperator struct {
	*fakeOperator
	byID  map[string]*types.Incident
	audit map[string][]*types.AuditEntry
}

func (o *trailOperator) IncidentDetail(_ context.Context, id string) (*types.Incident, []*types.AuditEntry, error) {
	return o.byID[id], o.audit[id], nil
}

// The reason a waiting incident shows carries what the incident it waits
// behind says about ending the wait, and nothing while that incident works.
func TestRecoveryReasonCarriesTheRepairWaitHint(t *testing.T) {
	for _, tc := range []struct {
		name, action, result string
		owner                *types.Incident
		hinted               bool
	}{
		{"node repair, working", "wait-for-node-repair", "node repair is owned by incident inc-owner",
			&types.Incident{ID: "inc-owner", State: types.StateExecuting}, false},
		{"node repair, person", "wait-for-node-repair", "node repair is owned by incident inc-owner",
			&types.Incident{ID: "inc-owner", State: types.StateNeedsHuman}, true},
		{"node repair, person, cloud operation", "wait-for-node-repair", "node repair is owned by incident inc-owner",
			&types.Incident{ID: "inc-owner", State: types.StateNeedsHuman, Target: types.Target{Node: "worker"},
				Successor: &types.SuccessorRecord{Outcome: types.SuccessorHandedOver, Successor: cloud.Successor{Operation: "op-1", Pool: "training"}}}, true},
		{"node repair, superseded, cloud operation", "wait-for-node-repair", "node repair is owned by incident inc-owner",
			&types.Incident{ID: "inc-owner", State: types.StateSuperseded, Target: types.Target{Node: "worker"},
				Successor: &types.SuccessorRecord{Outcome: types.SuccessorHandedOver, Successor: cloud.Successor{Operation: "op-1", Pool: "training"}}}, true},
		{"repair step, working", "wait-for-repair-step", "waiting for the repair step held by incident inc-owner",
			&types.Incident{ID: "inc-owner", State: types.StateExecuting}, false},
		{"repair step, person", "wait-for-repair-step", "waiting for the repair step held by incident inc-owner",
			&types.Incident{ID: "inc-owner", State: types.StateNeedsHuman}, true},
		{"repair step, person, cloud operation", "wait-for-repair-step", "waiting for the repair step held by incident inc-owner",
			&types.Incident{ID: "inc-owner", State: types.StateNeedsHuman, Target: types.Target{Node: "worker"},
				Successor: &types.SuccessorRecord{Outcome: types.SuccessorHandedOver, Successor: cloud.Successor{Operation: "op-1", Pool: "training"}}}, true},
	} {
		waiting := &types.Incident{ID: "inc-wait", State: types.StateEvaluating}
		op := &trailOperator{fakeOperator: &fakeOperator{},
			byID:  map[string]*types.Incident{waiting.ID: waiting, tc.owner.ID: tc.owner},
			audit: map[string][]*types.AuditEntry{waiting.ID: {{IncidentID: waiting.ID, Actor: "system", Action: tc.action, Result: tc.result, Params: map[string]string{"owner_id": tc.owner.ID}}}}}
		rec := httptest.NewRecorder()
		operatorServer(op, "secret").ServeHTTP(rec, operatorRequest("GET", "/api/v1/incidents/inc-wait", "secret", ""))
		var got IncidentDetail
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &got) != nil || got.RecoveryAvailability == nil {
			t.Fatalf("%s: = %d %q", tc.name, rec.Code, rec.Body.String())
		}
		base := types.RecoveryAvailabilityFromAudit(op.audit[waiting.ID]).Reason
		want := base
		if hint := tc.owner.RepairWaitHint(got.RecoveryAvailability.Source); hint != "" {
			want += "\n" + hint
		}
		if got.RecoveryAvailability.Reason != want || tc.hinted == (want == base) {
			t.Errorf("%s: reason %q, want %q", tc.name, got.RecoveryAvailability.Reason, want)
		}
	}
}
