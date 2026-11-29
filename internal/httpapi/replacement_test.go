// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

type auditOperator struct {
	*fakeOperator
	inc   *types.Incident
	audit []*types.AuditEntry
}

func (o *auditOperator) IncidentDetail(context.Context, string) (*types.Incident, []*types.AuditEntry, error) {
	return o.inc, o.audit, nil
}

// The incident detail names the node that replaced the target with the text
// of the replaced line of kubeneuronctl incidents show, and has no
// replacement for an incident that did not end in one.
func TestIncidentDetailCarriesTheReplacement(t *testing.T) {
	inc := &types.Incident{ID: "inc-1", State: types.StateResolved, Target: types.Target{Node: "worker"}}
	resolved := []*types.AuditEntry{{FromState: types.StateVerifying, ToState: types.StateResolved, Actor: "system", Action: "resolve",
		Params: map[string]string{"infrastructure_evidence": "verified_replacement_node", "replacement_node": "n9",
			"replacement_node_uid": "uid-n9", "replacement_correlation": "pool"}}}
	read := func(audit []*types.AuditEntry) map[string]json.RawMessage {
		t.Helper()
		handler := operatorServer(&auditOperator{fakeOperator: &fakeOperator{}, inc: inc, audit: audit}, "secret")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, operatorRequest("GET", "/api/v1/incidents/inc-1", "secret", ""))
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d %s", rec.Code, rec.Body.String())
		}
		var body map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body
	}
	var got string
	if err := json.Unmarshal(read(resolved)["replacement"], &got); err != nil {
		t.Fatal(err)
	}
	if want := "node n9 (uid uid-n9), the only node that joined its pool after the removal"; got != want || got != types.Replacement(resolved) {
		t.Fatalf("replacement = %q, want %q", got, want)
	}
	if raw, ok := read(nil)["replacement"]; ok {
		t.Fatalf("replacement without one: %s", raw)
	}
}
