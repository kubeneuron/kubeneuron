// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/operations"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func TestOrdinaryAutonomyRoutesWithholdLegacySystemReasons(t *testing.T) {
	// Use the JSON an older release actually stored, without new provenance fields.
	const oldReason = "legacy-backend-marker"
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := t.Context()
	plan := &types.OperationalResource{
		Kind: types.ResourceAutonomyPlan, ID: "plan-one", Actor: "system", State: "Paused",
		Payload: []byte(`{"id":"plan-one","state":"Paused","rollout_id":"roll-one"}`),
	}
	rollout := &types.OperationalResource{
		Kind: types.ResourceAutonomyRollout, ID: "roll-one", Actor: "plan-approver", State: "Paused",
		Payload: []byte(`{"id":"roll-one","plan_id":"plan-one","state":"Paused","reason":"legacy-backend-marker"}`),
	}
	for _, res := range []*types.OperationalResource{plan, rollout} {
		if err := st.CreateOperationalResource(ctx, res); err != nil {
			t.Fatal(err)
		}
	}
	const humanReason = "operator requested maintenance"
	for _, event := range []*types.OperationalAuditEvent{
		{Kind: plan.Kind, ResourceID: plan.ID, Actor: "oncall", Action: "paused", Params: map[string]string{"reason": humanReason}, Result: "Paused"},
		{Kind: plan.Kind, ResourceID: plan.ID, Actor: "system", Action: "paused", Params: map[string]string{"reason": oldReason}, Result: "Paused"},
	} {
		if err := st.AppendOperationalAudit(ctx, event); err != nil {
			t.Fatal(err)
		}
	}

	manager := operations.New(operations.Options{Resources: st, Workflow: st})
	s := New(&registrationBackend{})
	s.EnableOperatorAPI(&operationalOperator{fakeOperator: &fakeOperator{}, manager: manager}, "token")
	handler := s.Routes()
	for _, tc := range []struct{ path, want string }{
		{"/api/v1/autonomy/plans/plan-one/rollout", "roll-one"},
		{"/api/v1/audit-events?resource_id=plan-one", humanReason},
	} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, operatorRequest(http.MethodGet, tc.path, "token", ""))
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), tc.want) || strings.Contains(w.Body.String(), oldReason) {
			t.Errorf("GET %s = %d %s", tc.path, w.Code, w.Body.String())
		}
	}
}
