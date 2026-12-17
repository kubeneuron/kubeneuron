// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/operations"
)

// Attaching a simulation that is not permitted, and approving a plan that is
// still Draft, are answered 409 with a line that says why and what to run
// next, not with the words of the lifecycle sentinel.
func TestAutonomyRefusalsNameTheReasonAndTheNextStep(t *testing.T) {
	handler, closeStore := newOperationalHTTPServer(t, roleTokenAuthenticator{
		"platform-credential": {Actor: "platform-user", Method: "kubernetes", HoldsRoles: heldRoles("platform")},
	})
	defer closeStore()
	post := func(token, path, key, body string) *httptest.ResponseRecorder {
		t.Helper()
		request := operatorRequest(http.MethodPost, path, token, body)
		request.Header.Set("Idempotency-Key", key)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, request)
		return rec
	}
	planBody := `{"actor":"author","selector":{"pool":"a100"},"policy_ref":"ecc@sha256:policy","profile_ref":"a100#1","allowed_actions":["reset-device"],"evidence":{"max_age":"5m","required_sources":["agent"]},"guardrails":{"max_concurrent_nodes":1,"max_actions_per_hour":2,"error_budget":0,"no_active_incident":true},"rollout":{"canary_nodes":1,"bake_duration":"1m"},"approvals":{"required_roles":["platform","safety"],"distinct_subjects":true},"expires_at":"2099-01-01T00:00:00Z"}`
	rec := post("secret", "/api/v1/autonomy/plans", "draft-plan", planBody)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create plan = %d %s", rec.Code, rec.Body.String())
	}
	var plan operations.GPUAutonomyPlan
	if err := json.Unmarshal(rec.Body.Bytes(), &plan); err != nil || plan.State != operations.AutonomyDraft {
		t.Fatalf("plan = %+v, err = %v", plan, err)
	}

	rec = post("platform-credential", "/api/v1/autonomy/plans/"+plan.ID+"/approve", "approve-draft",
		`{"role":"platform","resource_version":`+strconv.Itoa(plan.ResourceVersion)+`}`)
	want := `plan "` + plan.ID + `" is Draft and cannot be approved yet: attach a permitted simulation first with ` +
		"kubeneuronctl autonomy attach-simulation <plan-id> <simulation-id>"
	if got := strings.TrimSpace(rec.Body.String()); rec.Code != http.StatusConflict || got != want {
		t.Errorf("approve a Draft plan = %d %q, want 409 %q", rec.Code, got, want)
	}

	// The node's profile allows no reboot, so the simulation is not
	// permitted.
	rec = post("secret", "/api/v1/simulations", "refused-simulation",
		`{"actor":"alice","node":"gpu-a","action":"reboot-node","scope":"node","class":"ecc-dbe","rationale":"qualify autonomy"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("simulation = %d %s", rec.Code, rec.Body.String())
	}
	var simulation operations.RemediationSimulation
	if err := json.Unmarshal(rec.Body.Bytes(), &simulation); err != nil {
		t.Fatal(err)
	}
	if simulation.Decision.Permitted() || len(simulation.Decision.ReasonCodes) == 0 {
		t.Fatalf("simulation decision = %s %v, want one that is not permitted", simulation.Decision.State, simulation.Decision.ReasonCodes)
	}
	codes := make([]string, 0, len(simulation.Decision.ReasonCodes))
	for _, code := range simulation.Decision.ReasonCodes {
		codes = append(codes, string(code))
	}
	want = `simulation "` + simulation.ID + `" is ` + string(simulation.Decision.State) + " (" + strings.Join(codes, ", ") + "), " +
		"so it cannot be attached: a plan takes only a permitted simulation. kubeneuronctl simulate show <simulation-id> prints its explanation"
	for _, tc := range []struct{ name, path, key, body string }{
		{"attach", "/api/v1/autonomy/plans/" + plan.ID + "/simulation", "attach-refused",
			`{"actor":"author","simulation_id":"` + simulation.ID + `","resource_version":` + strconv.Itoa(plan.ResourceVersion) + `}`},
		{"create with the simulation", "/api/v1/autonomy/plans", "create-refused",
			strings.TrimSuffix(planBody, "}") + `,"simulation_id":"` + simulation.ID + `"}`},
	} {
		rec = post("secret", tc.path, tc.key, tc.body)
		if got := strings.TrimSpace(rec.Body.String()); rec.Code != http.StatusConflict || got != want {
			t.Errorf("%s = %d %q, want 409 %q", tc.name, rec.Code, got, want)
		}
	}
}
