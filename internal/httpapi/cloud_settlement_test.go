// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

type detailOperator struct {
	*fakeOperator
	byID map[string]*types.Incident
}

func (o *detailOperator) IncidentDetail(_ context.Context, id string) (*types.Incident, []*types.AuditEntry, error) {
	return o.byID[id], nil, nil
}

// The incident detail carries the successor's facts and the settlement an
// operator owes, from the same functions as kubeneuronctl incidents show, and
// neither for an incident without them.
func TestIncidentDetailCarriesSuccessorAndSettlement(t *testing.T) {
	at := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	parked := &types.Incident{ID: "inc-parked", State: types.StateNeedsHuman, Target: types.Target{Node: "worker"},
		CloudIdentity: &cloud.NodeIdentity{ProviderID: "azure:///sub/rg/vmss/0"},
		Successor: &types.SuccessorRecord{Outcome: types.SuccessorHandedOver, Node: "worker-new",
			Reason:    "Replacement node worker-new is busy. Then run " + types.SettlementCommand("inc-parked"),
			OwnReason: true,
			Successor: cloud.Successor{Operation: "op-1", Pool: "training", Phase: cloud.SuccessorCreated, RequestedAt: at}}}
	plain := &types.Incident{ID: "inc-plain", State: types.StateNeedsHuman, Target: types.Target{Node: "worker-2"}}
	handler := operatorServer(&detailOperator{fakeOperator: &fakeOperator{}, byID: map[string]*types.Incident{parked.ID: parked, plain.ID: plain}}, "secret")
	read := func(id string) map[string]json.RawMessage {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, operatorRequest("GET", "/api/v1/incidents/"+id, "secret", ""))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d %s", id, rec.Code, rec.Body.String())
		}
		var body map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body
	}
	if raw, ok := read(parked.ID)["remove_first_notice"]; ok {
		t.Fatalf("remove_first_notice without a remove-first hand-over: %s", raw)
	}
	parked.RemoveFirst = &types.RemoveFirstRecord{Outcome: types.RemoveFirstNeedsOperator, NoticeState: types.SuccessorNoticePending}
	if got := string(read(parked.ID)["remove_first_notice"]); got != `"remove-first hand-over, pending"` {
		t.Fatalf("remove_first_notice = %s", got)
	}
	parked.RemoveFirst = nil
	body := read(parked.ID)
	var settlement types.CloudSettlement
	if err := json.Unmarshal(body["cloud_settlement"], &settlement); err != nil {
		t.Fatalf("cloud_settlement: %v in %s", err, body["cloud_settlement"])
	}
	if want := parked.PendingCloudSettlement(); settlement != *want {
		t.Fatalf("cloud_settlement = %+v, want %+v", settlement, *want)
	}
	var facts []types.SuccessorFact
	if err := json.Unmarshal(body["successor_facts"], &facts); err != nil {
		t.Fatalf("successor_facts: %v in %s", err, body["successor_facts"])
	}
	want := []types.SuccessorFact{
		{Label: "successor", Text: "worker-new in pool training, phase created, needs-operator (operation op-1)"},
		{Label: "why", Text: "Replacement node worker-new is busy."},
	}
	if len(facts) != len(want) || facts[0] != want[0] || facts[1] != want[1] {
		t.Fatalf("successor_facts = %+v, want %+v", facts, want)
	}
	body = read(plain.ID)
	for _, field := range []string{"cloud_settlement", "successor_facts"} {
		if raw, ok := body[field]; ok {
			t.Fatalf("%s on an incident without a successor: %s", field, raw)
		}
	}
}
