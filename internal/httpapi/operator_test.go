// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kubeneuron/kubeneuron/internal/approval"
	"github.com/kubeneuron/kubeneuron/internal/owntext"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// fakeOperator records operator-API calls.
type fakeOperator struct {
	decisionErr error
	incidents   []*types.Incident
	decisions   []string
	resolved    []string
	paused      bool
}

type storeOlderOperator struct {
	*fakeOperator
	older bool
}

func (f *storeOlderOperator) PausedForOlderStore() bool { return f.older }

type storeOtherOperator struct {
	*fakeOperator
	other bool
}

func (f *storeOtherOperator) PausedForOtherStore() bool { return f.other }

type acceleratorReportOperator struct {
	*fakeOperator
	reports []types.AgentAcceleratorReport
	err     error
}

func (f *acceleratorReportOperator) AcceleratorReports(_ context.Context, _ string) ([]*types.AgentAcceleratorReport, error) {
	if f.err != nil {
		return nil, f.err
	}
	reports := make([]*types.AgentAcceleratorReport, 0, len(f.reports))
	for i := range f.reports {
		report := f.reports[i]
		reports = append(reports, &report)
	}
	return reports, nil
}

func (f *fakeOperator) ListIncidents(_ context.Context, states []string, node string, limit int) ([]*types.Incident, error) {
	return f.incidents, nil
}

func (f *fakeOperator) IncidentDetail(_ context.Context, id string) (*types.Incident, []*types.AuditEntry, error) {
	return &types.Incident{ID: id}, []*types.AuditEntry{{IncidentID: id, Action: "open"}}, nil
}

func (f *fakeOperator) DecideApproval(_ context.Context, id, actor, channel string, decision types.ApprovalDecision, expectedEpoch int, reason, impactDigest string) error {
	entry := fmt.Sprintf("%s:%s:%s:%d", id, decision, actor, expectedEpoch)
	if impactDigest != "" {
		entry += ":" + impactDigest
	}
	f.decisions = append(f.decisions, entry)
	return f.decisionErr
}

func (f *fakeOperator) ResolveIncident(_ context.Context, id, actor, reason string) error {
	f.resolved = append(f.resolved, id+":"+actor)
	return nil
}

func (f *fakeOperator) Nodes(context.Context) ([]*types.Node, error) {
	return []*types.Node{{Name: "n1"}}, nil
}

func (f *fakeOperator) Node(_ context.Context, name string) (*types.Node, error) {
	return &types.Node{Name: name}, nil
}

func (f *fakeOperator) SetPaused(_ context.Context, paused bool, _ string) error {
	f.paused = paused
	return nil
}
func (f *fakeOperator) Paused() bool { return f.paused }

func operatorServer(op OperatorBackend, token string) http.Handler {
	s := New(&registrationBackend{})
	s.EnableOperatorAPI(op, token)
	return s.Routes()
}

func operatorRequest(method, path, token, body string) *http.Request {
	var req *http.Request
	if body != "" {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req
}

func TestOperatorAPIFailsClosedWithoutToken(t *testing.T) {
	// No token configured: disabled entirely.
	s := New(&registrationBackend{})
	rec := httptest.NewRecorder()
	s.Routes().ServeHTTP(rec, operatorRequest("GET", "/api/v1/incidents", "any", ""))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("disabled API status = %d, want 503", rec.Code)
	}
	if got := rec.Header().Get(UnavailableHeader); got != UnavailableOperatorAPIDisabled {
		t.Fatalf("disabled API %s = %q, want %q", UnavailableHeader, got, UnavailableOperatorAPIDisabled)
	}

	// Token configured but caller presents a wrong one.
	handler := operatorServer(&fakeOperator{}, "secret")
	for _, presented := range []string{"", "wrong"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, operatorRequest("GET", "/api/v1/incidents", presented, ""))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("token %q status = %d, want 401", presented, rec.Code)
		}
	}
}

func TestOperatorAPIAcceleratorReportVisibilityIsAuthenticatedAndFailClosed(t *testing.T) {
	plain := operatorServer(&fakeOperator{}, "secret")
	rec := httptest.NewRecorder()
	plain.ServeHTTP(rec, operatorRequest(http.MethodGet, "/api/v1/nodes/n1/accelerators", "secret", ""))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("missing report backend status = %d, want 503", rec.Code)
	}

	op := &acceleratorReportOperator{
		fakeOperator: &fakeOperator{},
		reports: []types.AgentAcceleratorReport{{
			Node: "n1", Vendor: types.AcceleratorVendorNVIDIA, Readiness: types.AcceleratorReadinessDegraded,
		}},
	}
	handler := operatorServer(op, "secret")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest(http.MethodGet, "/api/v1/nodes/n1/accelerators", "", ""))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated report status = %d, want 401", rec.Code)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest(http.MethodGet, "/api/v1/nodes/n1/accelerators", "secret", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("report visibility status = %d, body=%q", rec.Code, rec.Body.String())
	}
	var reports []types.AgentAcceleratorReport
	if err := json.Unmarshal(rec.Body.Bytes(), &reports); err != nil || len(reports) != 1 || reports[0].Node != "n1" {
		t.Fatalf("reports = %+v, err=%v", reports, err)
	}
}

func TestOperatorAPIReadsAndDecisions(t *testing.T) {
	op := &fakeOperator{incidents: []*types.Incident{{ID: "inc-1", State: types.StateNeedsHuman}}}
	handler := operatorServer(op, "secret")

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest("GET", "/api/v1/incidents?state=NEEDS_HUMAN", "secret", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d", rec.Code)
	}
	if got := rec.Result().Header.Get("KubeNeuron-Error"); got != "" {
		t.Fatalf("successful incident list carries KubeNeuron-Error %q", got)
	}
	var incidents []*types.Incident
	if err := json.Unmarshal(rec.Body.Bytes(), &incidents); err != nil || len(incidents) != 1 {
		t.Fatalf("list body = %s", rec.Body.String())
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest("GET", "/api/v1/incidents/inc-1", "secret", ""))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"audit"`) {
		t.Fatalf("detail = %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest("POST", "/api/v1/incidents/inc-1/approve", "secret", `{"actor":"alice"}`))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("approve status = %d %s", rec.Code, rec.Body.String())
	}
	if len(op.decisions) != 1 || op.decisions[0] != "inc-1:approved:token:alice:0" {
		t.Fatalf("decisions = %v", op.decisions)
	}

	// A round-pinned click (park_epoch from the panel/notification) reaches
	// the backend intact so a mid-click re-park can refuse it.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest("POST", "/api/v1/incidents/inc-1/reject", "secret", `{"actor":"alice","park_epoch":3}`))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("pinned reject status = %d %s", rec.Code, rec.Body.String())
	}
	if op.decisions[len(op.decisions)-1] != "inc-1:rejected:token:alice:3" {
		t.Fatalf("decisions = %v, want the pinned round forwarded", op.decisions)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest("POST", "/api/v1/incidents/inc-1/approve", "secret", `{}`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("approve without actor = %d, want 400", rec.Code)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest("POST", "/api/v1/incidents/inc-1/resolve", "secret", `{"actor":"bob","reason":"replaced GPU"}`))
	if rec.Code != http.StatusNoContent || len(op.resolved) != 1 {
		t.Fatalf("resolve = %d, resolved %v", rec.Code, op.resolved)
	}
}

func TestOperatorAPIPauseSaysTheStoreIsOlder(t *testing.T) {
	for _, op := range []OperatorBackend{
		&storeOlderOperator{fakeOperator: &fakeOperator{paused: true}, older: true},
		&storeOlderOperator{fakeOperator: &fakeOperator{paused: true}},
		&fakeOperator{paused: true},
	} {
		rec := httptest.NewRecorder()
		operatorServer(op, "secret").ServeHTTP(rec, operatorRequest("GET", "/api/v1/pause", "secret", ""))
		older, _ := op.(*storeOlderOperator)
		want := `{"paused":true}`
		if older != nil && older.older {
			want = `{"paused":true,"store_older":true}`
		}
		if got := strings.TrimSpace(rec.Body.String()); got != want {
			t.Fatalf("pause state body = %s, want %s", got, want)
		}
	}
}

func TestOperatorAPIPauseSaysTheStoreIsOther(t *testing.T) {
	for _, tc := range []struct {
		op   OperatorBackend
		want string
	}{
		{&storeOtherOperator{fakeOperator: &fakeOperator{paused: true}, other: true}, `{"paused":true,"store_other":true}`},
		{&storeOtherOperator{fakeOperator: &fakeOperator{paused: true}}, `{"paused":true}`},
	} {
		rec := httptest.NewRecorder()
		operatorServer(tc.op, "secret").ServeHTTP(rec, operatorRequest("GET", "/api/v1/pause", "secret", ""))
		if got := strings.TrimSpace(rec.Body.String()); got != tc.want {
			t.Fatalf("pause state body = %s, want %s", got, tc.want)
		}
	}
}

func TestOperatorAPIPauseResume(t *testing.T) {
	op := &fakeOperator{}
	handler := operatorServer(op, "secret")

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest("POST", "/api/v1/pause", "secret", `{"actor":"alice"}`))
	if rec.Code != http.StatusNoContent || !op.paused {
		t.Fatalf("pause = %d, paused %v", rec.Code, op.paused)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest("GET", "/api/v1/pause", "secret", ""))
	if !strings.Contains(rec.Body.String(), `"paused":true`) {
		t.Fatalf("pause state body = %s", rec.Body.String())
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest("DELETE", "/api/v1/pause?actor=alice", "secret", ""))
	if rec.Code != http.StatusNoContent || op.paused {
		t.Fatalf("resume = %d, paused %v", rec.Code, op.paused)
	}
}

// A Service normally removes a standby from endpoints through readiness, but
// port-forwarding or a direct Pod address bypasses that routing rule. Mutations
// must still be fenced to the elected leader rather than returning a successful
// process-local pause that the active replica never sees.
func TestOperatorMutationIsRejectedOnStandby(t *testing.T) {
	op := &fakeOperator{}
	s := New(&registrationBackend{})
	s.EnableOperatorAPI(op, "secret")
	s.SetReadyCheck(func() bool { return false })

	rec := httptest.NewRecorder()
	s.Routes().ServeHTTP(rec, operatorRequest("POST", "/api/v1/pause", "secret", `{"actor":"alice"}`))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("standby pause status = %d, want 503", rec.Code)
	}
	if got := rec.Header().Get(UnavailableHeader); got != UnavailableStandby {
		t.Fatalf("standby pause %s = %q, want %q", UnavailableHeader, got, UnavailableStandby)
	}
	rec = httptest.NewRecorder()
	s.Routes().ServeHTTP(rec, operatorRequest("GET", "/api/v1/version", "secret", ""))
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get(UnavailableHeader) != UnavailableStandby {
		t.Fatalf("standby version = %d %s=%q, want 503 %s", rec.Code, UnavailableHeader, rec.Header().Get(UnavailableHeader), UnavailableStandby)
	}
	if op.paused {
		t.Fatal("a standby must not mutate its private pause state")
	}
}

// standbyServes lists the operator routes a standby answers itself: signing
// in keeps no controller state and shows none.
var standbyServes = map[string]bool{
	"POST /api/v1/login":             true,
	"POST /api/v1/session/token":     true,
	"POST /api/v1/logout":            true,
	"GET /api/v1/session":            true,
	"GET /api/v1/auth/oidc/login":    true,
	"GET /api/v1/auth/oidc/callback": true,
}

// A standby answers every other operator route, reads included, with 503
// standby: its pause, configuration and caches are its own, not the
// leader's, and it restores none of the state the replicas share.
func TestEveryOperatorRouteAnswersStandbyOnAStandby(t *testing.T) {
	op := &fakeOperator{}
	s := New(&registrationBackend{})
	s.EnableOperatorAPI(op, "secret")
	s.SetReadyCheck(func() bool { return false })
	routes := &routeRecorder{}
	s.registerOperatorRoutes(routes)
	reads := 0
	for _, route := range routes.routes {
		if standbyServes[route.pattern] {
			continue
		}
		method, path, _ := strings.Cut(route.pattern, " ")
		if method == http.MethodGet {
			reads++
		}
		req := operatorRequest(method, concretePath(path), "secret", `{}`)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		route.handler(rec, req)
		if rec.Code != http.StatusServiceUnavailable || rec.Header().Get(UnavailableHeader) != UnavailableStandby {
			t.Errorf("%s on a standby = %d %s=%q, want 503 %s", route.pattern, rec.Code, UnavailableHeader, rec.Header().Get(UnavailableHeader), UnavailableStandby)
		}
	}
	if reads < 30 {
		t.Fatalf("checked %d reads, want every operator read", reads)
	}
	if op.paused {
		t.Fatal("a standby changed its own pause")
	}
}

// pauseChangeOperator says who made the last change of the pause and when.
type pauseChangeOperator struct {
	*fakeOperator
	actor string
	at    time.Time
}

func (p pauseChangeOperator) PauseChange() (string, time.Time) { return p.actor, p.at }

// GET /api/v1/pause says who made the last change of the pause and when, in
// UTC. A controller with no change to name leaves both out.
func TestPauseSaysWhoChangedItAndWhen(t *testing.T) {
	at := time.Date(2026, 11, 30, 10, 0, 5, 0, time.FixedZone("CET", 3600))
	for _, tc := range []struct {
		op   OperatorBackend
		want string
	}{
		{pauseChangeOperator{&fakeOperator{paused: true}, "startup", at}, `{"paused":true,"actor":"startup","changed_at":"2026-11-30T09:00:05Z"}`},
		{pauseChangeOperator{&fakeOperator{}, "token:bob", at}, `{"paused":false,"actor":"token:bob","changed_at":"2026-11-30T09:00:05Z"}`},
		{pauseChangeOperator{&fakeOperator{}, "", time.Time{}}, `{"paused":false}`},
		{&fakeOperator{paused: true}, `{"paused":true}`},
	} {
		rec := httptest.NewRecorder()
		operatorServer(tc.op, "secret").ServeHTTP(rec, operatorRequest("GET", "/api/v1/pause", "secret", ""))
		if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != tc.want {
			t.Fatalf("GET /api/v1/pause = %d %s, want %s", rec.Code, rec.Body.String(), tc.want)
		}
	}
}

func TestManualIncidentTriggersSignal(t *testing.T) {
	backend := &registrationBackend{}
	s := New(backend)
	s.EnableOperatorAPI(&fakeOperator{}, "secret")
	handler := s.Routes()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest("POST", "/api/v1/incidents", "secret",
		`{"node":"n1","class":"ecc-dbe","actor":"alice"}`))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("manual incident = %d %s", rec.Code, rec.Body.String())
	}
	if len(backend.signals) != 1 || backend.signals[0].Source != types.SourceManual {
		t.Fatalf("signals = %+v, want one manual signal", backend.signals)
	}
}

// The node and class of a manual incident become part of its ID, which the
// panel, notifications and the commands they print carry. A node no
// Kubernetes node could be named, and a class outside the rule for classes,
// are refused before a signal is sent.
func TestManualIncidentNamesANodeAndAClassAnIDCanCarry(t *testing.T) {
	for _, tc := range []struct {
		node, class string
		status      int
	}{
		{"gpu-a.pool-1.example", "ECC_dbe.v2", http.StatusAccepted},
		{strings.Repeat("a", 253), strings.Repeat("c", types.MaxClassLength), http.StatusAccepted},
		{"n1'", "ecc-dbe", http.StatusBadRequest},
		{"N1", "ecc-dbe", http.StatusBadRequest},
		{"n1;reboot", "ecc-dbe", http.StatusBadRequest},
		{" n1", "ecc-dbe", http.StatusBadRequest},
		{strings.Repeat("a", 254), "ecc-dbe", http.StatusBadRequest},
		{"n1", "ecc-dbe'", http.StatusBadRequest},
		{"n1", "ecc dbe", http.StatusBadRequest},
		{"n1", "-ecc-dbe", http.StatusBadRequest},
		{"n1", "<!channel>", http.StatusBadRequest},
		{"n1", "$(id)", http.StatusBadRequest},
		{"n1", strings.Repeat("c", types.MaxClassLength+1), http.StatusBadRequest},
	} {
		backend := &registrationBackend{}
		s := New(backend)
		s.EnableOperatorAPI(&fakeOperator{}, "secret")
		body, err := json.Marshal(map[string]string{"node": tc.node, "class": tc.class, "actor": "alice"})
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		s.Routes().ServeHTTP(rec, operatorRequest("POST", "/api/v1/incidents", "secret", string(body)))
		signals := 0
		if tc.status == http.StatusAccepted {
			signals = 1
		}
		if rec.Code != tc.status || len(backend.signals) != signals {
			t.Errorf("node %q, class %q = %d %q with %d signals, want %d with %d", tc.node, tc.class, rec.Code, rec.Body.String(), len(backend.signals), tc.status, signals)
		}
	}
}

// The actor of a manual incident is the server's: the authenticated identity
// when there is one, the claimed name marked as the static token's otherwise.
// A request cannot put its own actor or evidence into the signal.
func TestManualIncidentActorIsTheServers(t *testing.T) {
	for _, tc := range []struct {
		name, token, body string
		status            int
		actor             string
	}{
		{"static token", "secret", `{"node":"n1","class":"ecc-dbe","actor":"alice"}`, http.StatusAccepted, "token:alice"},
		{"authenticated identity", "valid-sar-token", `{"node":"n1","class":"ecc-dbe","actor":"mallory"}`, http.StatusAccepted, "system:serviceaccount:ops:sre-bot"},
		{"evidence in the body", "secret", `{"node":"n1","class":"ecc-dbe","actor":"alice","evidence":{"actor":"mallory"}}`, http.StatusBadRequest, ""},
		{"params in the body", "secret", `{"node":"n1","class":"ecc-dbe","actor":"alice","params":{"actor":"mallory"}}`, http.StatusBadRequest, ""},
		{"no actor with the static token", "secret", `{"node":"n1","class":"ecc-dbe"}`, http.StatusBadRequest, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &registrationBackend{}
			s := New(backend)
			s.EnableOperatorAPI(&fakeOperator{}, "secret")
			s.SetOperatorAuthenticator(fakeSARAuth{good: "valid-sar-token"})
			rec := httptest.NewRecorder()
			s.Routes().ServeHTTP(rec, operatorRequest("POST", "/api/v1/incidents", tc.token, tc.body))
			if rec.Code != tc.status {
				t.Fatalf("status = %d %s, want %d", rec.Code, rec.Body.String(), tc.status)
			}
			if tc.status != http.StatusAccepted {
				if len(backend.signals) != 0 {
					t.Fatalf("a refused request sent %+v", backend.signals)
				}
				return
			}
			want := map[string]string{"actor": tc.actor, "trigger": "manual"}
			if len(backend.signals) != 1 || !reflect.DeepEqual(backend.signals[0].Evidence, want) {
				t.Fatalf("signals = %+v, want evidence %v", backend.signals, want)
			}
		})
	}
}

func TestManualIncidentFailsClosedWithoutDurableAcceptance(t *testing.T) {
	backend := &registrationBackend{signalErr: errors.New("store unavailable")}
	s := New(backend)
	s.EnableOperatorAPI(&fakeOperator{}, "secret")

	rec := httptest.NewRecorder()
	s.Routes().ServeHTTP(rec, operatorRequest("POST", "/api/v1/incidents", "secret",
		`{"node":"n1","class":"ecc-dbe","actor":"alice"}`))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("manual incident persistence failure = %d %s, want 503", rec.Code, rec.Body.String())
	}
}

func TestWebhookTokenEnforcement(t *testing.T) {
	s := New(&registrationBackend{})
	s.SetWebhookToken("hook-secret")
	handler := s.Routes()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest("POST", "/api/v1/webhooks/alertmanager", "", `{"alerts":[]}`))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated webhook = %d, want 401", rec.Code)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest("POST", "/api/v1/webhooks/alertmanager", "hook-secret", `{"alerts":[]}`))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("authenticated webhook = %d, want 202", rec.Code)
	}
}

// inventoryOperator knows only an explicit set of nodes, so the webhook's
// node-inventory cross-check can be exercised. A node in gone has a record
// with the controller's "gone" mark.
type inventoryOperator struct {
	*fakeOperator
	known map[string]bool
	gone  map[string]bool
}

func (o *inventoryOperator) Node(_ context.Context, name string) (*types.Node, error) {
	if o.gone[name] {
		deleted := time.Now()
		return &types.Node{Name: name, DeletedAt: &deleted}, nil
	}
	if o.known[name] {
		return &types.Node{Name: name}, nil
	}
	return nil, store.ErrNotFound
}

func TestWebhookFailsClosedWithoutToken(t *testing.T) {
	// No token configured and no explicit dev opt-in: the webhook must reject,
	// because an unauthenticated caller could POST a firing critical alert for an
	// arbitrary node and drive cordon/drain.
	s := New(&registrationBackend{})
	rec := httptest.NewRecorder()
	s.Routes().ServeHTTP(rec, operatorRequest("POST", "/api/v1/webhooks/alertmanager", "", `{"alerts":[]}`))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("tokenless webhook = %d, want 401 (fail closed)", rec.Code)
	}
}

func TestWebhookDropsAlertsForUnknownNodes(t *testing.T) {
	backend := &registrationBackend{}
	s := New(backend)
	s.EnableOperatorAPI(&inventoryOperator{fakeOperator: &fakeOperator{}, known: map[string]bool{"known-node": true}, gone: map[string]bool{"gone-node": true}}, "op")
	s.SetWebhookToken("hook")
	handler := s.Routes()

	firing := func(node string) string {
		return `{"alerts":[{"status":"firing","labels":{"alertname":"GpuRowRemapFailure","node":"` + node + `"}}]}`
	}

	// A spoofed node label the controller has never seen must not drive a signal.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest("POST", "/api/v1/webhooks/alertmanager", "hook", firing("ghost-node")))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("webhook status = %d, want 202", rec.Code)
	}
	if len(backend.signals) != 0 {
		t.Fatalf("an alert for an unknown node must not drive remediation; got %d signals", len(backend.signals))
	}

	// A node whose Node object Kubernetes deleted keeps its record for a while;
	// an alert for it is dropped like one for a node never seen.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest("POST", "/api/v1/webhooks/alertmanager", "hook", firing("gone-node")))
	if rec.Code != http.StatusAccepted || len(backend.signals) != 0 {
		t.Fatalf("an alert for a gone node = %d with %d signals, want 202 with none", rec.Code, len(backend.signals))
	}

	// Spaces around a known node's name do not make the label that node: the
	// signal would carry the name as sent, which is no node's name.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest("POST", "/api/v1/webhooks/alertmanager", "hook", firing(` known-node\t`)))
	if rec.Code != http.StatusAccepted || len(backend.signals) != 0 {
		t.Fatalf("an alert for a padded node name = %d with %d signals, want 202 with none", rec.Code, len(backend.signals))
	}

	// A real node still drives exactly one signal.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest("POST", "/api/v1/webhooks/alertmanager", "hook", firing("known-node")))
	if len(backend.signals) != 1 || backend.signals[0].Target.Node != "known-node" {
		t.Fatalf("a known-node alert must drive one signal; got %+v", backend.signals)
	}
}

// removedMachineBackend says an incident removed the machine of the nodes in
// removed.
type removedMachineBackend struct {
	registrationBackend
	removed map[string]bool
	err     error
}

func (b *removedMachineBackend) RemovedMachineOf(_ context.Context, node string) (bool, error) {
	return b.removed[node], b.err
}

// An alert rule that looks back over a window goes on reporting a machine an
// incident removed after Kubernetes deleted its Node: that alert reaches the
// controller, which records it on the incident. One for a gone node whose
// machine no incident removed is still dropped.
func TestWebhookTakesAlertsForAMachineAnIncidentRemoved(t *testing.T) {
	backend := &removedMachineBackend{removed: map[string]bool{"replaced-node": true}}
	s := New(backend)
	s.EnableOperatorAPI(&inventoryOperator{fakeOperator: &fakeOperator{}, gone: map[string]bool{"replaced-node": true, "gone-node": true}}, "op")
	s.SetWebhookToken("hook")
	handler := s.Routes()

	firing := func(node string) string {
		return `{"alerts":[{"status":"firing","labels":{"alertname":"GpuRowRemapFailure","node":"` + node + `"}}]}`
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest("POST", "/api/v1/webhooks/alertmanager", "hook", firing("gone-node")))
	if rec.Code != http.StatusAccepted || len(backend.signals) != 0 {
		t.Fatalf("an alert for a gone node = %d with %d signals, want 202 with none", rec.Code, len(backend.signals))
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest("POST", "/api/v1/webhooks/alertmanager", "hook", firing("replaced-node")))
	if len(backend.signals) != 1 || backend.signals[0].Target.Node != "replaced-node" {
		t.Fatalf("an alert for a node whose machine an incident removed must reach the controller; got %+v", backend.signals)
	}
}

// A lookup that fails says nothing about the node, so the alert is not
// dropped as one for an unknown node: the sender is told to send it again.
func TestWebhookRefusesAnAlertWhoseNodeCannotBeLookedUp(t *testing.T) {
	deleted := time.Now()
	gone := map[string]*types.Node{"node-a": {Name: "node-a", DeletedAt: &deleted}}
	failed := errors.New("database is closed")
	for name, tc := range map[string]struct {
		operator nodeRecordsOperator
		removed  error
	}{
		"the inventory cannot be read": {operator: nodeRecordsOperator{fakeOperator: &fakeOperator{}, err: failed}},
		"the incidents of a gone node cannot be read": {
			operator: nodeRecordsOperator{fakeOperator: &fakeOperator{}, nodes: gone}, removed: failed,
		},
	} {
		t.Run(name, func(t *testing.T) {
			backend := &removedMachineBackend{err: tc.removed}
			s := New(backend)
			s.EnableOperatorAPI(tc.operator, "op")
			s.SetWebhookToken("hook")
			handler := s.Routes()
			const labels = `"labels":{"alertname":"GpuRowRemapFailure","node":"node-a"}`
			for path, body := range map[string]string{
				"/api/v1/webhooks/alertmanager":          `{"alerts":[{"status":"firing",` + labels + `}]}`,
				"/api/v1/webhooks/vmalert/api/v2/alerts": `[{` + labels + `}]`,
			} {
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, operatorRequest("POST", path, "hook", body))
				if rec.Code != http.StatusServiceUnavailable || len(backend.signals) != 0 {
					t.Errorf("%s = %d with %d signals, want 503 with none", path, rec.Code, len(backend.signals))
				}
			}
		})
	}
}

// Without the operator API there is no inventory to look a node up in, so an
// alert for any node's name drives a signal. A label that no Kubernetes node
// could be named does not: it would become part of the incident's ID, which
// notifications and the commands they print carry.
func TestWebhookWithoutTheOperatorAPIDropsAlertsForNamesNoNodeHas(t *testing.T) {
	backend := &registrationBackend{}
	s := New(backend)
	s.SetWebhookToken("hook")
	handler := s.Routes()
	firing := func(node string) string {
		body, err := json.Marshal(map[string]any{"alerts": []map[string]any{{
			"status": "firing", "labels": map[string]string{"alertname": "GpuRowRemapFailure", "node": node},
		}}})
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}

	for _, node := range []string{"node-a'", "Node-A", "node-a;reboot", "<!channel>", " node-a", strings.Repeat("a", 254)} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, operatorRequest("POST", "/api/v1/webhooks/alertmanager", "hook", firing(node)))
		if rec.Code != http.StatusAccepted || len(backend.signals) != 0 {
			t.Fatalf("an alert for node %q = %d with %d signals, want 202 with none", node, rec.Code, len(backend.signals))
		}
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest("POST", "/api/v1/webhooks/alertmanager", "hook", firing("node-a.pool-1.example")))
	if len(backend.signals) != 1 || backend.signals[0].Target.Node != "node-a.pool-1.example" {
		t.Fatalf("an alert for a node's name must drive one signal; got %+v", backend.signals)
	}
}

func TestTargetsServesHTTPSD(t *testing.T) {
	handler := operatorServer(&fakeOperator{}, "secret")

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest("GET", "/api/v1/targets", "secret", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("targets status = %d", rec.Code)
	}
	var groups []struct {
		Targets []string          `json:"targets"`
		Labels  map[string]string `json:"labels"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &groups); err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || groups[0].Targets[0] != "n1:9400" || groups[0].Labels["node"] != "n1" {
		t.Fatalf("groups = %+v", groups)
	}

	// Custom exporter port; auth still required.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest("GET", "/api/v1/targets?port=9100", "secret", ""))
	if !strings.Contains(rec.Body.String(), "n1:9100") {
		t.Fatalf("custom port body = %s", rec.Body.String())
	}
	for port, want := range map[string]string{"1": "n1:1", "65535": "n1:65535", "%2009100": "n1:9100"} {
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, operatorRequest("GET", "/api/v1/targets?port="+port, "secret", ""))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"`+want+`"`) {
			t.Fatalf("port %s = %d %s, want %s", port, rec.Code, rec.Body.String(), want)
		}
	}
	for _, port := range []string{"0", "-1", "%2B9100", "65536", "99999999999", "http"} {
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, operatorRequest("GET", "/api/v1/targets?port="+port, "secret", ""))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "is not a TCP port: send a number from 1 to 65535") {
			t.Fatalf("port %s = %d %s, want 400", port, rec.Code, rec.Body.String())
		}
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest("GET", "/api/v1/targets", "", ""))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated targets = %d, want 401", rec.Code)
	}
}

type fakeOperatorAuthenticator struct {
	identity OperatorIdentity
	err      error
	verbs    []string
}

func (f *fakeOperatorAuthenticator) AuthenticateOperator(_ *http.Request, verb string) (OperatorIdentity, error) {
	f.verbs = append(f.verbs, verb)
	if f.err != nil {
		return OperatorIdentity{}, f.err
	}
	return f.identity, nil
}

type statusError struct{ status int }

func (e *statusError) Error() string   { return "denied" }
func (e *statusError) HTTPStatus() int { return e.status }

func TestOperatorAPIAuthenticatedIdentityOverridesClaimedActor(t *testing.T) {
	op := &fakeOperator{}
	s := New(&registrationBackend{})
	s.EnableOperatorAPI(op, "secret")
	auth := &fakeOperatorAuthenticator{identity: OperatorIdentity{
		Actor: "system:serviceaccount:ops:sre-bot", Method: "kubernetes",
	}}
	s.SetOperatorAuthenticator(auth)
	handler := s.Routes()

	// A per-caller credential (not the static token) authenticates, and the
	// verified principal wins over the self-asserted body actor.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest("POST", "/api/v1/incidents/inc-1/approve", "caller-credential", `{"actor":"mallory"}`))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("approve status = %d %s", rec.Code, rec.Body.String())
	}
	if len(op.decisions) != 1 || op.decisions[0] != "inc-1:approved:system:serviceaccount:ops:sre-bot:0" {
		t.Fatalf("decisions = %v, want the authenticated principal", op.decisions)
	}
	// The authenticated caller does not need to claim any actor at all.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest("POST", "/api/v1/incidents/inc-1/approve", "caller-credential", `{}`))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("approve without claim = %d %s", rec.Code, rec.Body.String())
	}

	// Mutations are authorized as "update", reads as "get".
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest("GET", "/api/v1/incidents", "caller-credential", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d", rec.Code)
	}
	if len(auth.verbs) != 3 || auth.verbs[0] != "update" || auth.verbs[1] != "update" || auth.verbs[2] != "get" {
		t.Fatalf("authorized verbs = %v, want [update update get]", auth.verbs)
	}

	// The static token keeps working beside the authenticator, and its
	// self-asserted actor stays visibly unverified.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest("POST", "/api/v1/incidents/inc-1/approve", "secret", `{"actor":"alice"}`))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("static-token approve = %d", rec.Code)
	}
	if op.decisions[len(op.decisions)-1] != "inc-1:approved:token:alice:0" {
		t.Fatalf("static-token decision = %v", op.decisions)
	}
}

func TestOperatorAPIAuthenticatorErrorsKeepStatus(t *testing.T) {
	for _, tt := range []struct {
		err  error
		want int
	}{
		{err: &statusError{status: http.StatusForbidden}, want: http.StatusForbidden},
		{err: errors.New("bad token"), want: http.StatusUnauthorized},
	} {
		s := New(&registrationBackend{})
		s.EnableOperatorAPI(&fakeOperator{}, "secret")
		s.SetOperatorAuthenticator(&fakeOperatorAuthenticator{err: tt.err})
		rec := httptest.NewRecorder()
		s.Routes().ServeHTTP(rec, operatorRequest("GET", "/api/v1/incidents", "caller-credential", ""))
		if rec.Code != tt.want {
			t.Fatalf("error %v status = %d, want %d", tt.err, rec.Code, tt.want)
		}
	}
}

func TestOperatorAPIThrottlesRepeatedAuthFailures(t *testing.T) {
	handler := operatorServer(&fakeOperator{}, "secret")
	failed := func() int {
		rec := httptest.NewRecorder()
		req := operatorRequest("GET", "/api/v1/incidents", "wrong-token", "")
		req.RemoteAddr = "203.0.113.7:41000"
		handler.ServeHTTP(rec, req)
		return rec.Code
	}
	for i := 0; i < authFailureLimit; i++ {
		if code := failed(); code != http.StatusUnauthorized {
			t.Fatalf("failure %d status = %d, want 401", i+1, code)
		}
	}
	if code := failed(); code != http.StatusTooManyRequests {
		t.Fatalf("post-budget status = %d, want 429", code)
	}

	// The right credential is never throttled, from any source.
	rec := httptest.NewRecorder()
	good := operatorRequest("GET", "/api/v1/incidents", "secret", "")
	good.RemoteAddr = "203.0.113.7:41001"
	handler.ServeHTTP(rec, good)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid credential status = %d, want 200", rec.Code)
	}

	// Another source keeps its own failure budget.
	rec = httptest.NewRecorder()
	other := operatorRequest("GET", "/api/v1/incidents", "wrong-token", "")
	other.RemoteAddr = "198.51.100.9:52000"
	handler.ServeHTTP(rec, other)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("other source status = %d, want 401", rec.Code)
	}
}

func TestOperatorTokenProviderEnablesHotRotation(t *testing.T) {
	op := &fakeOperator{}
	s := New(&registrationBackend{})
	s.EnableOperatorAPI(op, "old-token")
	current := "old-token"
	s.SetOperatorTokenProvider(func() string { return current })
	handler := s.Routes()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest("GET", "/api/v1/incidents", "old-token", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("pre-rotation status = %d", rec.Code)
	}
	current = "new-token"
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest("GET", "/api/v1/incidents", "new-token", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("post-rotation new token status = %d, want 200 without restart", rec.Code)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest("GET", "/api/v1/incidents", "old-token", ""))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("post-rotation old token status = %d, want 401", rec.Code)
	}
}

func TestVersionRequiresAuthenticatedLeader(t *testing.T) {
	s := New(&registrationBackend{})
	s.EnableOperatorAPI(&fakeOperator{}, "secret")
	s.SetControllerVersion("test-build")
	for _, tc := range []struct {
		token  string
		leader bool
		code   int
	}{
		{"wrong", true, 401}, {"secret", false, 503}, {"secret", true, 200},
	} {
		s.SetReadyCheck(func() bool { return tc.leader })
		rec := httptest.NewRecorder()
		s.Routes().ServeHTTP(rec, operatorRequest("GET", "/api/v1/version", tc.token, ""))
		if rec.Code != tc.code || (tc.code == 200 && strings.TrimSpace(rec.Body.String()) != `{"version":"test-build"}`) {
			t.Fatalf("version: %d %s", rec.Code, rec.Body.String())
		}
	}
}

// An already-decided conflict names the recorded decision for the panel.
func TestAlreadyDecidedConflictNamesTheRecordedDecision(t *testing.T) {
	prior := &types.Approval{Decision: types.ApprovalApproved, Actor: "oidc:Ann Lee/ops", Channel: "slack", At: time.Date(2026, 11, 24, 9, 30, 0, 0, time.FixedZone("x", 3600))}
	// The server logs nothing that names the operator.
	var logged bytes.Buffer
	savedLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer func() {
		slog.SetDefault(savedLogger)
		if strings.Contains(logged.String(), "Ann") {
			t.Errorf("log names the operator: %s", logged.String())
		}
	}()
	rec := httptest.NewRecorder()
	operatorServer(&fakeOperator{decisionErr: approval.AlreadyDecided{IncidentID: "inc", Round: 2, Prior: prior}}, "secret").
		ServeHTTP(rec, operatorRequest("POST", "/api/v1/incidents/inc/reject", "secret", `{"actor":"test"}`))
	h := rec.Header()
	if rec.Code != 409 || h.Get("X-Approval-Conflict") != "already-decided" || h.Get("X-Approval-Decision") != "approved" ||
		h.Get("X-Approval-Actor") != "oidc:Ann%20Lee%2Fops" || h.Get("X-Approval-Channel") != "slack" || h.Get("X-Approval-Decided-At") != "2026-11-24T08:30:00Z" {
		t.Fatalf("conflict: %d %v", rec.Code, h)
	}
	// A caller that does not authenticate never reaches the decision, so it
	// learns nothing about it.
	rec = httptest.NewRecorder()
	operatorServer(&fakeOperator{decisionErr: approval.AlreadyDecided{IncidentID: "inc", Round: 2, Prior: prior}}, "secret").
		ServeHTTP(rec, operatorRequest("POST", "/api/v1/incidents/inc/reject", "wrong", `{"actor":"test"}`))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated: %d", rec.Code)
	}
	noDecision := func(what string, rec *httptest.ResponseRecorder) {
		t.Helper()
		for k := range rec.Header() {
			if strings.HasPrefix(k, "X-Approval-") {
				t.Fatalf("%s answer carries %s: %v", what, k, rec.Header())
			}
		}
		if strings.Contains(rec.Body.String(), "Ann") {
			t.Fatalf("%s answer names the operator: %q", what, rec.Body)
		}
	}
	noDecision("unauthenticated", rec)
	// Nor does a caller whose credential is refused, or lacks the role.
	for _, refused := range []struct {
		err  error
		code int
	}{{&statusError{status: http.StatusForbidden}, http.StatusForbidden}, {errors.New("bad token"), http.StatusUnauthorized}} {
		s := New(&registrationBackend{})
		s.EnableOperatorAPI(&fakeOperator{decisionErr: approval.AlreadyDecided{IncidentID: "inc", Round: 2, Prior: prior}}, "secret")
		s.SetOperatorAuthenticator(&fakeOperatorAuthenticator{err: refused.err})
		rec := httptest.NewRecorder()
		s.Routes().ServeHTTP(rec, operatorRequest("POST", "/api/v1/incidents/inc/reject", "caller-credential", `{"actor":"test"}`))
		if rec.Code != refused.code {
			t.Fatalf("refused credential: %d, want %d", rec.Code, refused.code)
		}
		noDecision(fmt.Sprint(refused.code), rec)
	}
	rec = httptest.NewRecorder()
	operatorServer(&fakeOperator{decisionErr: approval.RequestChanged(owntext.New("different round"))}, "secret").
		ServeHTTP(rec, operatorRequest("POST", "/api/v1/incidents/inc/approve", "secret", `{"actor":"test"}`))
	for _, k := range []string{"X-Approval-Actor", "X-Approval-Channel", "X-Approval-Decided-At", "X-Approval-Decision"} {
		if v, ok := rec.Header()[k]; ok {
			t.Fatalf("request-changed carries %s: %q", k, v)
		}
	}
}

func TestApprovalConflictHeaders(t *testing.T) {
	for _, tc := range []struct {
		err            error
		kind, decision string
	}{
		{approval.AlreadyDecided{IncidentID: "inc", Round: 2, Prior: &types.Approval{Decision: types.ApprovalRejected}}, "already-decided", "rejected"},
		{approval.RequestChanged(owntext.New("different round")), "request-changed", ""},
		{approval.ExpiredRequest("inc"), "", ""},
	} {
		rec := httptest.NewRecorder()
		operatorServer(&fakeOperator{decisionErr: tc.err}, "secret").ServeHTTP(rec, operatorRequest("POST", "/api/v1/incidents/inc/approve", "secret", `{"actor":"test"}`))
		checkPanelError(t, rec)
		if rec.Code != 409 || rec.Header().Get("X-Approval-Conflict") != tc.kind || rec.Header().Get("X-Approval-Decision") != tc.decision || strings.TrimSpace(rec.Body.String()) != tc.err.Error() {
			t.Fatalf("unexpected conflict: %d %v %s", rec.Code, rec.Header(), rec.Body)
		}
	}
}

type fileBackupStore struct{ calls *[]string }

func (fileBackupStore) AppendOperationalAudit(context.Context, *types.OperationalAuditEvent) error {
	return nil
}

func (f fileBackupStore) BackupTo(_ context.Context, path string) error {
	*f.calls = append(*f.calls, "snapshot")
	return os.WriteFile(path, []byte("db"), 0o600)
}

// The store generation is raised only after the snapshot is written, so the
// snapshot is behind the live store and its copy.
func TestBackupRaisesTheGenerationAfterTheSnapshot(t *testing.T) {
	for _, fail := range []bool{false, true} {
		var calls []string
		s := New(&registrationBackend{})
		s.EnableOperatorAPI(&fakeOperator{}, "secret")
		var store BackupStore = fileBackupStore{calls: &calls}
		if fail {
			store = nopBackupStore{}
		}
		s.SetBackupStore(t.Context(), store, t.TempDir())
		s.SetBackupTaken(func(context.Context) { calls = append(calls, "advance") })
		rec := httptest.NewRecorder()
		s.Routes().ServeHTTP(rec, operatorRequest("GET", "/api/v1/backup", "secret", ""))
		want := "snapshot advance"
		if fail {
			want = ""
		}
		if got := strings.Join(calls, " "); got != want {
			t.Fatalf("fail=%v: calls %q, want %q (status %d)", fail, got, want, rec.Code)
		}
	}
}

type keptMachinesOperator struct {
	*fakeOperator
	kept []types.KeptIncident
}

func (k *keptMachinesOperator) KeptMachines(context.Context) ([]types.KeptIncident, error) {
	return k.kept, nil
}

// kept_machines=true lists kept machines; a backend that cannot list them
// says so instead of answering with an empty list.
func TestListKeptMachines(t *testing.T) {
	get := func(op OperatorBackend, query string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/incidents?"+query, nil)
		req.Header.Set("Authorization", "Bearer secret")
		rec := httptest.NewRecorder()
		operatorServer(op, "secret").ServeHTTP(rec, req)
		return rec
	}
	op := &keptMachinesOperator{fakeOperator: &fakeOperator{}}
	if rec := get(op, "kept_machines=true"); rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Fatalf("empty list: %d %q", rec.Code, rec.Body.String())
	}
	op.kept = []types.KeptIncident{{Incident: "inc-a", State: types.StateResolved, KeptMachine: types.KeptMachine{Node: "gpu-7", Pool: "train", Notice: types.SuccessorNoticeSent}}}
	rec := get(op, "kept_machines=true")
	if want := `[{"incident":"inc-a","state":"RESOLVED","kept_machine":{"node":"gpu-7","pool":"train","notice":"sent"}}]`; rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != want {
		t.Fatalf("list: %d %s, want %s", rec.Code, rec.Body.String(), want)
	}
	if rec := get(&fakeOperator{}, "kept_machines=true"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("backend without the list: %d, want 503", rec.Code)
	}
	if rec := get(op, "kept_machines=true&state=RESOLVED"); rec.Code != http.StatusBadRequest ||
		strings.TrimSpace(rec.Body.String()) != "kept_machines cannot be combined with other filters" {
		t.Fatalf("with another filter: %d %q, want 400", rec.Code, rec.Body.String())
	}
	if rec := get(op, "kept_machines=maybe"); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad value: %d, want 400", rec.Code)
	}
}

// Only approve and reject are a person's decisions: a withdrawal is refused
// as a bad request, and there is no route that asks for one. A round the
// controller withdrew answers a person's decision with a conflict that says
// so.
func TestPeopleDoNotWithdrawARound(t *testing.T) {
	rec := httptest.NewRecorder()
	operatorServer(&fakeOperator{decisionErr: approval.InvalidDecision(types.ApprovalWithdrawn)}, "secret").
		ServeHTTP(rec, operatorRequest("POST", "/api/v1/incidents/inc/approve", "secret", `{"actor":"test"}`))
	if rec.Code != http.StatusBadRequest || rec.Header().Get("X-Approval-Conflict") != "" {
		t.Fatalf("invalid decision: %d %v", rec.Code, rec.Header())
	}
	op := &fakeOperator{}
	rec = httptest.NewRecorder()
	operatorServer(op, "secret").ServeHTTP(rec, operatorRequest("POST", "/api/v1/incidents/inc/withdraw", "secret", `{"actor":"test"}`))
	if rec.Code < 400 || len(op.decisions) != 0 {
		t.Fatalf("withdraw route: %d, decisions %v", rec.Code, op.decisions)
	}
	prior := &types.Approval{Decision: types.ApprovalWithdrawn, Actor: "system", Channel: "system", At: time.Now()}
	rec = httptest.NewRecorder()
	operatorServer(&fakeOperator{decisionErr: approval.AlreadyDecided{IncidentID: "inc", Round: 2, Prior: prior}}, "secret").
		ServeHTTP(rec, operatorRequest("POST", "/api/v1/incidents/inc/approve", "secret", `{"actor":"test"}`))
	if rec.Code != http.StatusConflict || rec.Header().Get("X-Approval-Decision") != "withdrawn" ||
		!strings.Contains(rec.Body.String(), "Approval round 2 of incident inc was withdrawn: the fault was confirmed on the node") {
		t.Fatalf("withdrawn round: %d %v %q", rec.Code, rec.Header(), rec.Body.String())
	}
}

// A decision the store did not write is answered so that the person decides
// again: 503 with the reason header and the controller's sentence.
func TestDecisionNotRecordedAsksToDecideAgain(t *testing.T) {
	rec := httptest.NewRecorder()
	operatorServer(&fakeOperator{decisionErr: approval.NotRecorded{IncidentID: "inc", Round: 2, Err: errors.New("disk full")}}, "secret").
		ServeHTTP(rec, operatorRequest("POST", "/api/v1/incidents/inc/approve", "secret", `{"actor":"test"}`))
	body := rec.Body.String()
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get(UnavailableHeader) != UnavailableDecisionNotRecorded ||
		!strings.Contains(body, "approval round 2 of incident inc was not recorded") || !strings.Contains(body, "make the decision again") ||
		strings.Contains(body, "disk full") {
		t.Fatalf("%d %v %q", rec.Code, rec.Header(), body)
	}
}

// gpuNodeOperator knows node n1 with GPU-0 at index 0 and GPU-3 at index 3,
// and no other node.
type gpuNodeOperator struct{ *fakeOperator }

func (gpuNodeOperator) Node(_ context.Context, name string) (*types.Node, error) {
	if name == "trn1" {
		// An AWS Neuron node: its agent reports no NVIDIA GPU.
		return &types.Node{Name: name}, nil
	}
	if name != "n1" {
		return nil, store.ErrNotFound
	}
	return &types.Node{Name: name, GPUs: []types.GPUInfo{{Index: 0, UUID: "GPU-0"}, {Index: 3, UUID: "GPU-3"}}}, nil
}

// A manual incident names a GPU by its UUID; the server takes the index from
// the node's inventory and refuses an index that is not that GPU's, an index
// without a UUID, and a UUID the node does not have.
func TestManualIncidentResolvesTheGPUIndexFromItsUUID(t *testing.T) {
	for _, tc := range []struct {
		name, gpu string
		code      int
		uuid      string
		index     int
		error     string
	}{
		{"UUID only", `"gpu_uuid":"GPU-3"`, http.StatusAccepted, "GPU-3", 3, ""},
		{"matching pair", `"gpu_uuid":"GPU-3","gpu_index":3`, http.StatusAccepted, "GPU-3", 3, ""},
		{"UUID with spaces", `"gpu_uuid":" GPU-3 "`, http.StatusAccepted, "GPU-3", 3, ""},
		{"blank UUID with an index", `"gpu_uuid":" ","gpu_index":3`, http.StatusBadRequest, "", 0, "gpu_index needs gpu_uuid"},
		{"neither", ``, http.StatusAccepted, "", 0, ""},
		{"index only", `"gpu_index":3`, http.StatusBadRequest, "", 0,
			"gpu_index needs gpu_uuid: send the UUID of the GPU, with or without its index, or neither for the whole node"},
		{"index 0 only", `"gpu_index":0`, http.StatusBadRequest, "", 0, "gpu_index needs gpu_uuid"},
		{"mismatched pair", `"gpu_uuid":"GPU-3","gpu_index":0`, http.StatusBadRequest, "", 0,
			`gpu_index 0 is not the index of GPU "GPU-3" on node "n1", which is 3: send 3, or leave gpu_index out`},
		{"unknown UUID", `"gpu_uuid":"GPU-9","gpu_index":0`, http.StatusBadRequest, "", 0,
			`GPU "GPU-9" is not among the GPUs that the agent of node "n1" reported: send a UUID from GET /api/v1/nodes/n1`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &registrationBackend{}
			s := New(backend)
			s.EnableOperatorAPI(gpuNodeOperator{&fakeOperator{}}, "secret")
			body := `{"node":"n1","class":"ecc-dbe","actor":"alice"}`
			if tc.gpu != "" {
				body = `{"node":"n1","class":"ecc-dbe","actor":"alice",` + tc.gpu + `}`
			}
			rec := httptest.NewRecorder()
			s.Routes().ServeHTTP(rec, operatorRequest("POST", "/api/v1/incidents", "secret", body))
			if rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.error) {
				t.Fatalf("manual incident = %d %q, want %d %q", rec.Code, rec.Body.String(), tc.code, tc.error)
			}
			if tc.code != http.StatusAccepted {
				if len(backend.signals) != 0 {
					t.Fatalf("signals = %+v, want none", backend.signals)
				}
				return
			}
			if len(backend.signals) != 1 {
				t.Fatalf("signals = %+v, want one", backend.signals)
			}
			if got := backend.signals[0].Target; got.GPUUUID != tc.uuid || got.GPUIndex != tc.index {
				t.Fatalf("target = %+v, want %q at index %d", got, tc.uuid, tc.index)
			}
		})
	}
}

// An AWS Neuron device is not a GPU the agent reports, so a manual incident
// that names it is refused rather than run against GPU 0.
func TestManualIncidentForANeuronDeviceIsRefused(t *testing.T) {
	backend := &registrationBackend{}
	s := New(backend)
	s.EnableOperatorAPI(gpuNodeOperator{&fakeOperator{}}, "secret")
	rec := httptest.NewRecorder()
	s.Routes().ServeHTTP(rec, operatorRequest("POST", "/api/v1/incidents", "secret",
		`{"node":"trn1","class":"ecc-dbe","gpu_uuid":"neuron0","actor":"alice"}`))
	if want := `GPU "neuron0" is not among the GPUs that the agent of node "trn1" reported`; rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), want) {
		t.Fatalf("manual incident = %d %q, want 400 %q", rec.Code, rec.Body.String(), want)
	}
	if len(backend.signals) != 0 {
		t.Fatalf("signals = %+v, want none", backend.signals)
	}
	rec = httptest.NewRecorder()
	s.Routes().ServeHTTP(rec, operatorRequest("POST", "/api/v1/incidents", "secret",
		`{"node":"trn1","class":"ecc-dbe","actor":"alice"}`))
	if rec.Code != http.StatusAccepted || len(backend.signals) != 1 || backend.signals[0].Target.GPUUUID != "" {
		t.Fatalf("whole-node incident = %d %q signals=%+v, want 202", rec.Code, rec.Body.String(), backend.signals)
	}
}

// A GPU on a node that is not in the inventory cannot be found.
func TestManualIncidentForAGPUOfAnUnknownNodeIsRefused(t *testing.T) {
	backend := &registrationBackend{}
	s := New(backend)
	s.EnableOperatorAPI(gpuNodeOperator{&fakeOperator{}}, "secret")
	rec := httptest.NewRecorder()
	s.Routes().ServeHTTP(rec, operatorRequest("POST", "/api/v1/incidents", "secret",
		`{"node":"n2","class":"ecc-dbe","gpu_uuid":"GPU-3","actor":"alice"}`))
	if want := `node "n2" is not in the inventory, so GPU "GPU-3" cannot be found on it`; rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), want) {
		t.Fatalf("manual incident = %d %q, want 400 %q", rec.Code, rec.Body.String(), want)
	}
	if len(backend.signals) != 0 {
		t.Fatalf("signals = %+v, want none", backend.signals)
	}
}
