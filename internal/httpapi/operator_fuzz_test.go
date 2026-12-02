// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/internal/operations"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// operatorFuzzServer serves the operator API over a store in a file, with
// the quota of operational requests off so that every input reaches its
// handler. A second connection to the store watches it for commits.
type operatorFuzzServer struct {
	handler  http.Handler
	backend  *registrationBackend
	operator *fakeOperator
	observer *sql.Conn
}

func newOperatorFuzzServer(f *testing.F) *operatorFuzzServer {
	f.Helper()
	path := filepath.Join(f.TempDir(), "store.db")
	st, err := sqlite.Open(path)
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { _ = st.Close() })
	manager := operations.New(operations.Options{
		Resources: st,
		Workflow:  st,
		BuildSnapshot: func(_ context.Context, node string, request decision.Request) (decision.Snapshot, error) {
			now := time.Now().UTC()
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
			}, nil
		},
		ListNodes: func(context.Context) ([]*types.Node, error) { return []*types.Node{{Name: "gpu-a"}}, nil },
		CreateIncident: func(_ context.Context, signal types.Signal) (*types.Incident, error) {
			return &types.Incident{ID: "inc-from-simulation", Target: signal.Target, Class: signal.Class}, nil
		},
	})
	operator := &fakeOperator{}
	backend := &registrationBackend{}
	server := New(backend)
	server.EnableOperatorAPI(&resolvingOperator{&operationalOperator{fakeOperator: operator, manager: manager}}, "secret")
	server.operationLimiter = nil

	db, err := sql.Open("sqlite", path)
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { _ = db.Close() })
	observer, err := db.Conn(context.Background())
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { _ = observer.Close() })
	return &operatorFuzzServer{handler: server.Routes(), backend: backend, operator: operator, observer: observer}
}

// resolvingOperator resolves an incident through the idempotent request, as
// the controller does, so that the fuzzed resolve route is the controller's.
// Only inc-1 exists.
type resolvingOperator struct{ *operationalOperator }

func (o *resolvingOperator) ResolveIncidentRequest(ctx context.Context, id, actor, reason string, _ int, _ string) (*types.Incident, bool, error) {
	if id != "inc-1" {
		return nil, false, store.ErrNotFound
	}
	if err := o.ResolveIncident(ctx, id, actor, reason); err != nil {
		return nil, false, err
	}
	return &types.Incident{ID: id, State: types.StateResolved}, false, nil
}

// state is what a request may change: the store's data version, which moves
// for the observer when the store commits, and what the operator and the
// signal intake recorded.
func (s *operatorFuzzServer) state(t *testing.T) string {
	t.Helper()
	var version int64
	if err := s.observer.QueryRowContext(context.Background(), "PRAGMA data_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprint(version, len(s.backend.signals), len(s.operator.decisions), len(s.operator.resolved), s.operator.paused)
}

var routeWildcard = regexp.MustCompile(`\{[^}]*\}`)

const fuzzCandidateYAML = `apiVersion: kubeneuron.io/v1alpha1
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

// FuzzOperatorAPI sends arbitrary requests to every operator route, with the
// operator token: an arbitrary path value, query and body, and a fresh
// Idempotency-Key. Whatever they are, the answer is no server error, and a
// request that is refused, or that only reads, writes nothing: not to the
// store, not to the operator, not to the signal intake. A refusal in plain
// text echoes nothing unescaped, and a JSON answer is valid JSON.
func FuzzOperatorAPI(f *testing.F) {
	var mux recordingMux
	(&Server{}).registerOperatorRoutes(&mux)
	routes := mux.patterns
	route := func(pattern string) uint8 {
		for i, registered := range routes {
			if registered == pattern {
				return uint8(i)
			}
		}
		f.Fatalf("no operator route %q", pattern)
		return 0
	}
	simulation := `{"actor":"alice","node":"gpu-a","device_id":"GPU-a","action":"reset-device","scope":"physical-device","class":"ecc-dbe","rationale":"check path"}`
	for _, seed := range []struct{ pattern, segment, query, contentType, body string }{
		{"GET /api/v1/incidents", "", "state=OPEN&state=PENDING_APPROVAL&node=gpu-a&limit=10", "", ""},
		{"GET /api/v1/incidents/{id}", "inc-1", "", "", ""},
		{"POST /api/v1/incidents", "", "", "application/json", `{"node":"gpu-a","class":"ecc-dbe","actor":"alice","gpu_uuid":"GPU-a","gpu_index":0}`},
		{"POST /api/v1/incidents/{id}/approve", "inc-1", "", "application/json", `{"actor":"alice","reason":"checked","park_epoch":1,"impact_digest":"sha256:digest"}`},
		{"POST /api/v1/incidents/{id}/reject", "inc-1", "", "application/json", `{"actor":"alice"}`},
		{"POST /api/v1/incidents/{id}/resolve", "inc-1", "", "application/json", `{"actor":"alice","reason":"fixed by hand"}`},
		{"GET /api/v1/incidents/{id}/impact-preview", "inc-1", "round=2", "", ""},
		{"GET /api/v1/readiness", "", "state=Eligible&limit=5&after=gpu-a", "", ""},
		{"GET /api/v1/audit-events", "", "limit=5&resource_type=candidate&after=10", "", ""},
		{"GET /api/v1/nodes/{node}", "gpu-a", "", "", ""},
		{"GET /api/v1/nodes/{node}/health-checks", "gpu-a", "limit=3", "", ""},
		{"POST /api/v1/candidates", "", "actor=alice&expires_at=2099-01-01T00:00:00Z&tenant=t&cluster=c", "application/yaml", fuzzCandidateYAML},
		{"POST /api/v1/candidates", "", "actor=alice", "application/json", `{"apiVersion":"kubeneuron.io/v1alpha1","kind":"CandidateConfiguration","accelerator_profiles":[]}`},
		{"POST /api/v1/candidates", "", "actor=alice", "application/yaml", `"\e[2J\nX"`},
		{"POST /api/v1/candidates/{id}/preview", "cand-1", "", "application/json", `{"actor":"alice"}`},
		{"DELETE /api/v1/candidates/{id}", "cand-1", "", "application/json", `{"actor":"alice","reason":"superseded","resource_version":1}`},
		{"POST /api/v1/health-checks", "", "", "application/json", `{"actor":"alice","node":"gpu-a","profile":"Passive","reason":"capture baseline"}`},
		{"POST /api/v1/health-checks/{id}/cancel", "hc-1", "", "application/json", `{"actor":"alice"}`},
		{"POST /api/v1/simulations", "", "", "application/json", simulation},
		{"POST /api/v1/incidents/from-simulation", "", "", "application/json", `{"actor":"alice","simulation_id":"sim-1","rationale":"r"}`},
		{"POST /api/v1/autonomy/plans", "", "", "application/json", `{"actor":"author","selector":{"pool":"a100"},"policy_ref":"ecc@sha256:policy","profile_ref":"a100#1","allowed_actions":["reset-device"],"evidence":{"max_age":"5m","required_sources":["agent"]},"guardrails":{"max_concurrent_nodes":1,"max_actions_per_hour":2,"error_budget":0,"no_active_incident":true},"rollout":{"canary_nodes":1,"bake_duration":"1m"},"approvals":{"required_roles":["platform","safety"],"distinct_subjects":true},"simulation_id":"sim-1","expires_at":"2099-01-01T00:00:00Z"}`},
		{"POST /api/v1/autonomy/plans", "", "", "application/json", `{"actor":"alice","selector":{"pool\u202e":1}}`},
		{"POST /api/v1/autonomy/plans/{id}/approve", "plan-1", "", "application/json", `{"actor":"platform-user","role":"platform","resource_version":1}`},
		{"POST /api/v1/runtime-contract-qualifications", "", "", "application/json", `{"actor":"alice","nodes":["gpu-a"],"vendor":"nvidia","requirements":{"min_samples":1,"min_duration":"1m"},"expires_at":"2099-09-05T12:20:00Z"}`},
		{"POST /api/v1/pause", "", "", "application/json", `{"actor":"alice","reason":"maintenance"}`},
		{"DELETE /api/v1/pause", "", "actor=alice", "", ""},
	} {
		f.Add(route(seed.pattern), seed.segment, seed.query, seed.contentType, []byte(seed.body))
	}
	// Every route once more with no query or body, so that the seeds alone
	// reach each handler.
	for i := range routes {
		f.Add(uint8(i), "x1", "", "", []byte(nil))
	}
	server := newOperatorFuzzServer(f)
	logs := captureFuzzLogs(f)
	requests := 0
	f.Fuzz(func(t *testing.T, routeIndex uint8, segment, query, contentType string, body []byte) {
		// A request line carries no space or control character, and a header
		// value no line break or NUL.
		if strings.ContainsFunc(query, func(r rune) bool { return r <= ' ' || r == 0x7f || r == '#' }) || strings.ContainsAny(contentType, "\r\n\x00") {
			return
		}
		pattern := routes[int(routeIndex)%len(routes)]
		method, path, _ := strings.Cut(pattern, " ")
		target, err := url.Parse(routeWildcard.ReplaceAllLiteralString(path, url.PathEscape(segment)))
		if err != nil {
			t.Fatal(err)
		}
		target.RawQuery = query
		request := httptest.NewRequest(method, "/", bytes.NewReader(body))
		request.URL, request.RequestURI = target, target.RequestURI()
		request.Header.Set("Authorization", "Bearer secret")
		request.Header.Set("Content-Type", contentType)
		requests++
		request.Header.Set("Idempotency-Key", fmt.Sprintf("fuzz-%d", requests))

		before := server.state(t)
		rec := httptest.NewRecorder()
		server.handler.ServeHTTP(rec, request)
		logs.check(t)
		wrote := server.state(t) != before

		switch {
		case rec.Code >= 500 && rec.Code != http.StatusServiceUnavailable && rec.Code != http.StatusNotImplemented:
			t.Fatalf("%s %s: status %d %q", method, target, rec.Code, rec.Body.String())
		case wrote && rec.Code >= 300:
			t.Fatalf("%s %s: refused with %d after writing; answer %q", method, target, rec.Code, rec.Body.String())
		case wrote && method == http.MethodGet:
			t.Fatalf("GET %s wrote", target)
		}
		contentType = rec.Header().Get("Content-Type")
		switch {
		case strings.HasPrefix(contentType, "application/json"):
			if !json.Valid(rec.Body.Bytes()) {
				t.Fatalf("%s %s: invalid JSON answer %q", method, target, rec.Body.String())
			}
		case rec.Code >= 400:
			requireSafeRefusal(t, rec)
		}
	})
}
