// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/internal/operations"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

type operationalOperator struct {
	*fakeOperator
	manager *operations.Manager
}

func (o *operationalOperator) Operations() *operations.Manager { return o.manager }

func operationalProfile() *config.AcceleratorRuntimeProfile {
	return &config.AcceleratorRuntimeProfile{
		Name:              "nvidia-a100",
		NodeSelector:      map[string]string{"pool": "a100"},
		Vendor:            types.AcceleratorVendorNVIDIA,
		ProfileDigest:     "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		DriverVersion:     "550.54.15",
		RuntimeVersion:    "dcgm-3.3.5",
		ProfileUID:        "profile-uid",
		ProfileGeneration: 1,
		MaxReportAge:      config.Duration(5 * time.Minute),
		AllowedActions: []config.AcceleratorActionPolicy{{
			Action:                               types.AcceleratorActionResetDevice,
			Scopes:                               []types.AcceleratorTargetScope{types.AcceleratorScopePhysicalDevice},
			RequireVerifiedUnpartitionedTopology: true,
		}},
	}
}

// operationalSnapshot is a fresh snapshot of node: one agent report of a
// ready, verified unpartitioned GPU that operationalProfile selects.
func operationalSnapshot(ctx context.Context, node string, request decision.Request) (decision.Snapshot, error) {
	return operationalSnapshotAt(time.Now().UTC())(ctx, node, request)
}

// operationalSnapshotAt builds operationalSnapshot as it is at now.
func operationalSnapshotAt(now time.Time) func(context.Context, string, decision.Request) (decision.Snapshot, error) {
	return func(_ context.Context, node string, request decision.Request) (decision.Snapshot, error) {
		return operationalSnapshotOf(now, node, request), nil
	}
}

func operationalSnapshotOf(now time.Time, node string, request decision.Request) decision.Snapshot {
	profile := operationalProfile()
	return decision.Snapshot{
		Version: decision.EvaluatorVersion, EvaluatedAt: now, ConfigDigest: "sha256:live-config",
		Node: types.Node{Name: node, UID: "node-uid", Labels: map[string]string{"pool": "a100"}, AgentLastSeen: now.Add(-time.Minute)},
		Report: &types.AgentAcceleratorReport{
			Node: node, NodeUID: "node-uid", Vendor: types.AcceleratorVendorNVIDIA, ObservedAt: now.Add(-time.Minute),
			ProfileDigest: profile.ProfileDigest, ProfileUID: profile.ProfileUID, ProfileGeneration: profile.ProfileGeneration,
			DriverVersion: profile.DriverVersion, RuntimeVersion: profile.RuntimeVersion,
			TopologySafety: types.AcceleratorTopologyVerifiedUnpartitioned, Readiness: types.AcceleratorReadinessReady,
			Devices:      []types.AgentAcceleratorDevice{{ID: "GPU-a", Kind: types.AcceleratorDevicePhysical, Family: types.AcceleratorFamilyGPU}},
			Capabilities: []types.AgentAcceleratorCapability{{Action: types.AcceleratorActionResetDevice, Scopes: []types.AcceleratorTargetScope{types.AcceleratorScopePhysicalDevice}}},
		},
		Profile: profile, Request: request,
	}
}

func newOperationalHTTPServer(t *testing.T, authenticators ...OperatorAuthenticator) (http.Handler, func()) {
	t.Helper()
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	manager := operations.New(operations.Options{
		Resources:     st,
		Workflow:      st,
		BuildSnapshot: operationalSnapshot,
		ListNodes:     func(context.Context) ([]*types.Node, error) { return []*types.Node{{Name: "gpu-a"}}, nil },
		CreateIncident: func(_ context.Context, signal types.Signal) (*types.Incident, error) {
			return &types.Incident{ID: "inc-from-simulation", Target: signal.Target, Class: signal.Class}, nil
		},
	})
	op := &operationalOperator{fakeOperator: &fakeOperator{}, manager: manager}
	server := New(&registrationBackend{})
	server.EnableOperatorAPI(op, "secret")
	if len(authenticators) > 0 && authenticators[0] != nil {
		server.SetOperatorAuthenticator(authenticators[0])
	}
	return server.Routes(), func() { _ = st.Close() }
}

type roleTokenAuthenticator map[string]OperatorIdentity

func (a roleTokenAuthenticator) AuthenticateOperator(r *http.Request, _ string) (OperatorIdentity, error) {
	token := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	identity, ok := a[token]
	if !ok {
		return OperatorIdentity{}, &statusError{status: http.StatusUnauthorized}
	}
	return identity, nil
}

func TestOperationalAPIsRequireDurableProvider(t *testing.T) {
	handler := operatorServer(&fakeOperator{}, "secret")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest(http.MethodGet, "/api/v1/readiness", "secret", ""))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("readiness without operations provider = %d, want 503", rec.Code)
	}
}

func TestOperationalCandidateReadinessAndHealthRoutes(t *testing.T) {
	handler, closeStore := newOperationalHTTPServer(t)
	defer closeStore()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest(http.MethodGet, "/api/v1/readiness", "secret", ""))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"items"`) {
		t.Fatalf("readiness = %d %s", rec.Code, rec.Body.String())
	}

	content := `apiVersion: kubeneuron.io/v1alpha1
kind: CandidateConfiguration
accelerator_profiles:
  - name: nvidia-a100
    node_selector: {pool: a100}
    vendor: nvidia
    profile_digest: sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
    driver_version: "550.54.15"
    runtime_version: dcgm-3.3.5
    profile_uid: profile-uid
    profile_generation: 1
    max_report_age: 5m
    allowed_actions:
      - action: reset-device
        scopes: [physical-device]
        require_verified_unpartitioned_topology: true
`
	request := operatorRequest(http.MethodPost, "/api/v1/candidates?actor=alice", "secret", content)
	request.Header.Set("Content-Type", "application/yaml")
	request.Header.Set("Idempotency-Key", "candidate-route")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, request)
	if rec.Code != http.StatusCreated {
		t.Fatalf("candidate create = %d %s", rec.Code, rec.Body.String())
	}
	var candidate operations.CandidateConfiguration
	if err := json.Unmarshal(rec.Body.Bytes(), &candidate); err != nil {
		t.Fatal(err)
	}
	if candidate.ID == "" {
		t.Fatalf("candidate = %#v", candidate)
	}

	request = operatorRequest(http.MethodPost, "/api/v1/candidates/"+candidate.ID+"/preview", "secret", `{"actor":"alice"}`)
	request.Header.Set("Idempotency-Key", "preview-route")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, request)
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"inventory_snapshot_id"`) {
		t.Fatalf("candidate preview = %d %s", rec.Code, rec.Body.String())
	}
	// The uploaded profile is identical to the live one, yet it is not
	// deployed: the REST preview must carry the pre-deploy runtime contract
	// impact and must not present the candidate as attested by the old report.
	var preview operations.PolicyImpactPreview
	if err := json.Unmarshal(rec.Body.Bytes(), &preview); err != nil {
		t.Fatal(err)
	}
	if preview.RuntimeContractImpactVersion != operations.CandidateRuntimeContractImpactVersion || preview.RuntimeContractProfileChange != operations.RuntimeContractProfileChangeReplaced {
		t.Fatalf("preview header = %q %q", preview.RuntimeContractImpactVersion, preview.RuntimeContractProfileChange)
	}
	if len(preview.NewlyBlocked) != 1 || len(preview.NewlyEligible)+len(preview.Unchanged)+len(preview.ChangedObservedOnly) != 0 {
		t.Fatalf("preview buckets = %#v, want one fail-closed newly-blocked node", preview)
	}
	impact := preview.NewlyBlocked[0].RuntimeContractImpact
	if impact == nil || impact.Assessment != operations.RuntimeContractImpactPreDeployStatic || impact.StaticSelection != operations.RuntimeContractStaticSelectionExact ||
		impact.PostDeployAttestation != operations.RuntimeContractAttestationFreshRequired || impact.CapturedReportUsableAsCandidateAttestation ||
		impact.AfterDecisionEvidence != operations.RuntimeContractAfterEvidenceCandidateProfileNoReport || impact.CandidateProfileName != "nvidia-a100" {
		t.Fatalf("preview runtime contract impact = %#v", impact)
	}
	if after := preview.NewlyBlocked[0].After; after.State == decision.StateEligible || len(after.AllowedActions) != 0 {
		t.Fatalf("preview after decision = %#v, want fail-closed", after)
	}
	for _, field := range []string{`"runtime_contract_impact":{`, `"assessment":"PreDeployStatic"`, `"post_deploy_attestation":"FreshRequired"`, `"captured_report_usable_as_candidate_attestation":false`, `"runtime_contract_impact_version":"candidate-runtime-contract-impact/v1"`} {
		if !strings.Contains(rec.Body.String(), field) {
			t.Fatalf("preview JSON lacks %s: %s", field, rec.Body.String())
		}
	}
	previewID := preview.ID
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest(http.MethodGet, "/api/v1/previews/"+previewID, "secret", ""))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"post_deploy_attestation":"FreshRequired"`) {
		t.Fatalf("stored preview = %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest(http.MethodGet, "/api/v1/candidates/"+candidate.ID+"/preview", "secret", ""))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"id":"`+previewID+`"`) || !strings.Contains(rec.Body.String(), `"after_decision_evidence":"CandidateProfileWithoutReport"`) {
		t.Fatalf("latest candidate preview = %d %s", rec.Code, rec.Body.String())
	}

	request = operatorRequest(http.MethodPost, "/api/v1/health-checks", "secret", `{"actor":"alice","node":"gpu-a","profile":"Passive","reason":"capture baseline"}`)
	request.Header.Set("Idempotency-Key", "health-route")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, request)
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"state":"completed"`) {
		t.Fatalf("passive health check = %d %s", rec.Code, rec.Body.String())
	}

	request = operatorRequest(http.MethodPost, "/api/v1/simulations", "secret", `{"actor":"alice","node":"gpu-a","device_id":"GPU-a","action":"reset-device","scope":"physical-device","class":"ecc-dbe","rationale":"check path"}`)
	request.Header.Set("Idempotency-Key", "simulation-route")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, request)
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"decision_snapshot_id"`) {
		t.Fatalf("simulation = %d %s", rec.Code, rec.Body.String())
	}

	// A class outside the rule for classes is refused before anything is
	// stored, and the refusal quotes it.
	request = operatorRequest(http.MethodPost, "/api/v1/simulations", "secret", `{"actor":"alice","node":"gpu-a","device_id":"GPU-a","action":"reset-device","scope":"physical-device","class":"ecc-dbe'x","rationale":"check path"}`)
	request.Header.Set("Idempotency-Key", "simulation-class")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, request)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `class "ecc-dbe'x"`) {
		t.Fatalf("simulation with a class outside the rule = %d %s", rec.Code, rec.Body.String())
	}
}

// Readiness, of the fleet and of one node, carries profile_selection in the
// snapshot of a node that no AcceleratorRuntimeProfile selects, "none", and
// of one that more than one selects, "ambiguous", and the decision beside it
// says which, in its summary and in its explanation. A snapshot that does
// not say carries no profile_selection, and its decision reads as before and
// has no explanation.
func TestReadinessSaysWhyNoProfileIsSelected(t *testing.T) {
	selections := map[string]decision.ProfileSelection{
		"gpu-none": decision.ProfileSelectionNone,
		"gpu-two":  decision.ProfileSelectionAmbiguous,
		"gpu-old":  "",
	}
	wire := map[string]string{"gpu-none": "none", "gpu-two": "ambiguous"}
	says := map[string]string{
		"gpu-none": "ObservedOnly: ProfileMismatch — no AcceleratorRuntimeProfile selects this node, ",
		"gpu-two":  "ObservedOnly: ProfileMismatch — more than one AcceleratorRuntimeProfile selects this node, ",
		"gpu-old":  "ObservedOnly: ProfileMismatch",
	}
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	manager := operations.New(operations.Options{
		Resources: st,
		Workflow:  st,
		BuildSnapshot: func(_ context.Context, node string, request decision.Request) (decision.Snapshot, error) {
			now := time.Now().UTC()
			return decision.Snapshot{
				Version: decision.EvaluatorVersion, EvaluatedAt: now, ConfigDigest: "sha256:live-config",
				Node: types.Node{Name: node, UID: "node-uid", AgentLastSeen: now.Add(-time.Minute)},
				Report: &types.AgentAcceleratorReport{
					Node: node, NodeUID: "node-uid", Vendor: types.AcceleratorVendorNVIDIA, ObservedAt: now.Add(-time.Minute),
					DriverVersion: "550.54.15", RuntimeVersion: "dcgm-3.3.5",
					TopologySafety: types.AcceleratorTopologyVerifiedUnpartitioned, Readiness: types.AcceleratorReadinessReady,
				},
				ProfileSelection: selections[node], Request: request,
			}, nil
		},
		ListNodes: func(context.Context) ([]*types.Node, error) {
			return []*types.Node{{Name: "gpu-none"}, {Name: "gpu-two"}, {Name: "gpu-old"}}, nil
		},
	})
	server := New(&registrationBackend{})
	server.EnableOperatorAPI(&operationalOperator{fakeOperator: &fakeOperator{}, manager: manager}, "secret")
	handler := server.Routes()

	type answer struct {
		Node     string `json:"node"`
		Snapshot struct {
			ProfileSelection *string `json:"profile_selection"`
		} `json:"snapshot"`
		Decision decision.Result `json:"decision"`
	}
	check := func(a answer) {
		t.Helper()
		want := wire[a.Node]
		if said := a.Snapshot.ProfileSelection; (said != nil) != (want != "") || (said != nil && *said != want) {
			t.Errorf("%s: profile_selection = %v, want %q", a.Node, said, want)
		}
		summary, prefix := a.Decision.HumanSummary, says[a.Node]
		if a.Decision.State != decision.StateObservedOnly || !strings.HasPrefix(summary, prefix) || (want == "") != (summary == prefix) {
			t.Errorf("%s: %s %q", a.Node, a.Decision.State, summary)
		}
		if _, text, _ := strings.Cut(summary, " — "); a.Decision.Explanation != text {
			t.Errorf("%s: explanation %q beside the summary %q", a.Node, a.Decision.Explanation, summary)
		}
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest(http.MethodGet, "/api/v1/readiness", "secret", ""))
	var page struct {
		Items []answer `json:"items"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &page) != nil || len(page.Items) != len(selections) {
		t.Fatalf("readiness = %d %s", rec.Code, rec.Body.String())
	}
	for _, item := range page.Items {
		check(item)
	}
	if body := rec.Body.String(); strings.Count(body, `"explanation":`) != 2 ||
		!strings.Contains(body, `"explanation":"no AcceleratorRuntimeProfile selects this node, `) ||
		!strings.Contains(body, `"explanation":"more than one AcceleratorRuntimeProfile selects this node, `) {
		t.Errorf("explanations on the wire: %s", body)
	}
	for node := range selections {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, operatorRequest(http.MethodGet, "/api/v1/nodes/"+node+"/readiness", "secret", ""))
		var one answer
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &one) != nil || one.Node != node {
			t.Fatalf("%s readiness = %d %s", node, rec.Code, rec.Body.String())
		}
		check(one)
	}
}

func TestExtendedHealthCheckRequiresVerifiedRoles(t *testing.T) {
	handler, closeStore := newOperationalHTTPServer(t, roleTokenAuthenticator{
		"diagnostics-only": {Actor: "diag-user", Method: "kubernetes", HoldsRoles: heldRoles(roleExtendedDiagnostics)},
		"both-roles":       {Actor: "ops-user", Method: "kubernetes", HoldsRoles: heldRoles(roleExtendedDiagnostics, roleDisruptionBudgetApprover)},
	})
	defer closeStore()

	body := `{"actor":"claimed","node":"gpu-a","profile":"Extended","reason":"investigate reset"}`
	request := operatorRequest(http.MethodPost, "/api/v1/health-checks", "secret", body)
	request.Header.Set("Idempotency-Key", "extended-static")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, request)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("static extended health check = %d %s, want 403", rec.Code, rec.Body.String())
	}

	request = operatorRequest(http.MethodPost, "/api/v1/health-checks", "diagnostics-only", body)
	request.Header.Set("Idempotency-Key", "extended-one-role")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, request)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("one-role extended health check = %d %s, want 403", rec.Code, rec.Body.String())
	}

	// The previous client-controlled grants are not part of the public JSON
	// contract, so strict decoding rejects attempts to self-authorize.
	request = operatorRequest(http.MethodPost, "/api/v1/health-checks", "both-roles", `{"actor":"claimed","node":"gpu-a","profile":"Extended","reason":"investigate reset","elevated_authorization_granted":true}`)
	request.Header.Set("Idempotency-Key", "extended-forged-grant")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, request)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("client grant = %d %s, want 400", rec.Code, rec.Body.String())
	}

	request = operatorRequest(http.MethodPost, "/api/v1/health-checks", "both-roles", body)
	request.Header.Set("Idempotency-Key", "extended-verified")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, request)
	if rec.Code != http.StatusCreated {
		t.Fatalf("verified extended health check = %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"actor":"ops-user"`) {
		t.Fatalf("extended health actor was not the verified identity: %s", rec.Body.String())
	}
}

func TestAutonomyPlanRoutesRequireDistinctApprovalAndVersion(t *testing.T) {
	handler, closeStore := newOperationalHTTPServer(t, roleTokenAuthenticator{
		"platform-credential": {Actor: "platform-user", Method: "kubernetes", HoldsRoles: heldRoles("platform")},
		"safety-credential":   {Actor: "safety-user", Method: "kubernetes", HoldsRoles: heldRoles("safety")},
	})
	defer closeStore()
	simulationBody := `{"actor":"alice","node":"gpu-a","device_id":"GPU-a","action":"reset-device","scope":"physical-device","class":"ecc-dbe","rationale":"qualify autonomy"}`
	request := operatorRequest(http.MethodPost, "/api/v1/simulations", "secret", simulationBody)
	request.Header.Set("Idempotency-Key", "autonomy-simulation")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, request)
	if rec.Code != http.StatusCreated {
		t.Fatalf("simulation = %d %s", rec.Code, rec.Body.String())
	}
	var simulation operations.RemediationSimulation
	if err := json.Unmarshal(rec.Body.Bytes(), &simulation); err != nil {
		t.Fatal(err)
	}
	planBody := `{"actor":"author","selector":{"pool":"a100"},"policy_ref":"ecc@sha256:policy","profile_ref":"a100#1","allowed_actions":["reset-device"],"evidence":{"max_age":"5m","required_sources":["agent"]},"guardrails":{"max_concurrent_nodes":1,"max_actions_per_hour":2,"error_budget":0,"no_active_incident":true},"rollout":{"canary_nodes":1,"bake_duration":"1m"},"approvals":{"required_roles":["platform","safety"],"distinct_subjects":true},"simulation_id":"` + simulation.ID + `","expires_at":"2099-01-01T00:00:00Z"}`
	request = operatorRequest(http.MethodPost, "/api/v1/autonomy/plans", "secret", planBody)
	request.Header.Set("Idempotency-Key", "autonomy-plan")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, request)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create plan = %d %s", rec.Code, rec.Body.String())
	}
	var plan operations.GPUAutonomyPlan
	if err := json.Unmarshal(rec.Body.Bytes(), &plan); err != nil {
		t.Fatal(err)
	}
	// A shared token has no verifiable person or role. The request body must
	// not be able to turn it into an approver.
	request = operatorRequest(http.MethodPost, "/api/v1/autonomy/plans/"+plan.ID+"/approve", "secret", `{"actor":"platform-user","role":"platform","resource_version":`+strconv.Itoa(plan.ResourceVersion)+`}`)
	request.Header.Set("Idempotency-Key", "forged-static-approval")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, request)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("static approval = %d %s, want 403", rec.Code, rec.Body.String())
	}
	approve := func(token, actor, role, key string) {
		body := `{"actor":"` + actor + `","role":"` + role + `","resource_version":` + strconv.Itoa(plan.ResourceVersion) + `}`
		request = operatorRequest(http.MethodPost, "/api/v1/autonomy/plans/"+plan.ID+"/approve", token, body)
		request.Header.Set("Idempotency-Key", key)
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, request)
		if rec.Code != http.StatusOK {
			t.Fatalf("approve %s = %d %s", role, rec.Code, rec.Body.String())
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &plan); err != nil {
			t.Fatal(err)
		}
	}
	approve("platform-credential", "mallory", "platform", "autonomy-approve-platform")
	approve("safety-credential", "mallory", "safety", "autonomy-approve-safety")
	if plan.State != operations.AutonomyCanary || plan.ResourceVersion < 3 {
		t.Fatalf("approved plan = %#v", plan)
	}
	if len(plan.ApprovalRecords) != 2 || plan.ApprovalRecords[0].Actor != "platform-user" || plan.ApprovalRecords[1].Actor != "safety-user" {
		t.Fatalf("approval identities = %#v", plan.ApprovalRecords)
	}
	request = operatorRequest(http.MethodGet, "/api/v1/autonomy/plans/"+plan.ID, "secret", "")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, request)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"state":"Canary"`) {
		t.Fatalf("get plan = %d %s", rec.Code, rec.Body.String())
	}
}
