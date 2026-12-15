// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// actionBackend serves one queued action and records completions.
type actionBackend struct {
	registrationBackend
	queued      map[string]*types.QueuedAction // by node
	completed   []string
	results     []types.ActionResult
	rejected    bool
	completeErr error // when set, returned even for a matching action
}

func (b *actionBackend) NextAction(_ *http.Request, node string) (*types.QueuedAction, error) {
	return b.queued[node], nil
}

func (b *actionBackend) CompleteAction(_ *http.Request, node, actionID, leaseToken string, res types.ActionResult) error {
	qa := b.queued[node]
	if qa == nil || qa.Action.ID != actionID || qa.LeaseToken != leaseToken {
		b.rejected = true
		// Match the real backend's contract: a definitive authorization/lookup
		// rejection is a store sentinel the handler maps to 403, distinct from a
		// transient store error (5xx). A foreign node has no queued action here.
		return store.ErrActionForeignNode
	}
	if b.completeErr != nil {
		return b.completeErr
	}
	b.completed = append(b.completed, actionID)
	b.results = append(b.results, res)
	return nil
}

func agentRoutesFor(backend Backend, node string) http.Handler {
	return New(backend).AgentRoutes(fixedAgentAuthenticator{principal: AgentPrincipal{NodeName: node}})
}

func TestNextActionServesOnlyAuthenticatedNode(t *testing.T) {
	backend := &actionBackend{queued: map[string]*types.QueuedAction{
		"node-a": {Node: "node-a", Action: types.Action{ID: "act-1", Type: types.ActionGPUReset}, LeaseToken: "lease-a", LeaseExpiresAt: time.Now().Add(time.Minute)},
	}}

	// node-a sees its action.
	rec := httptest.NewRecorder()
	agentRoutesFor(backend, "node-a").ServeHTTP(rec, httptest.NewRequest(http.MethodGet, types.AgentActionLeasePath, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var action types.Action
	if err := json.Unmarshal(rec.Body.Bytes(), &action); err != nil || action.ID != "act-1" {
		t.Fatalf("body = %s, err %v", rec.Body.String(), err)
	}
	if got := rec.Header().Get(types.AgentActionLeaseHeader); got != "lease-a" {
		t.Fatalf("lease header = %q, want lease-a", got)
	}
	if got := rec.Header().Get(types.AgentActionLeaseExpiresHeader); got == "" {
		t.Fatal("lease expiry header is empty")
	} else if expiry, err := time.Parse(time.RFC3339Nano, got); err != nil || !expiry.After(time.Now()) {
		t.Fatalf("lease expiry header = %q, parsed %v, err %v; want future RFC3339Nano time", got, expiry, err)
	}

	// node-b (a different authenticated identity) gets an empty queue, not
	// node-a's work.
	rec = httptest.NewRecorder()
	agentRoutesFor(backend, "node-b").ServeHTTP(rec, httptest.NewRequest(http.MethodGet, types.AgentActionLeasePath, nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("foreign node status = %d, want 204", rec.Code)
	}
}

func TestUnleasedActionRoutesFailClosed(t *testing.T) {
	backend := &actionBackend{queued: map[string]*types.QueuedAction{}}
	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/api/v1/agents/actions", nil),
		httptest.NewRequest(http.MethodPost, "/api/v1/agents/actions/act-1/result", strings.NewReader(`{}`)),
	} {
		rec := httptest.NewRecorder()
		agentRoutesFor(backend, "node-a").ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s %s status = %d, want 404", req.Method, req.URL.Path, rec.Code)
		}
	}
}

func TestActionResultRoundTrip(t *testing.T) {
	backend := &actionBackend{queued: map[string]*types.QueuedAction{
		"node-a": {Node: "node-a", Action: types.Action{ID: "act-1", Type: types.ActionGPUReset}, LeaseToken: "lease-a"},
	}}
	body := `{"action_id":"act-1","ok":true,"output":"done","started_at":"2026-07-14T00:00:00Z","finished_at":"2026-07-14T00:00:01Z"}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, types.AgentActionLeasePath+"/act-1/result", strings.NewReader(body))
	req.Header.Set(types.AgentActionLeaseHeader, "lease-a")
	agentRoutesFor(backend, "node-a").ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}
	if len(backend.completed) != 1 || backend.completed[0] != "act-1" {
		t.Fatalf("completed = %v", backend.completed)
	}
}

// TestActionResultReadsTheDiagHeader: the diagnostic reading reaches the
// backend only in its canonical form; any other value, such as a later
// version's, is dropped and the result is recorded as before. An unread
// reason outside the closed set is kept as "unreadable".
func TestActionResultReadsTheDiagHeader(t *testing.T) {
	body := `{"action_id":"act-1","ok":false,"error":"exit status 226","started_at":"2026-07-14T00:00:00Z","finished_at":"2026-07-14T00:00:01Z"}`
	for value, want := range map[string]string{
		"":                                   "",
		"v1;result=fail;failed=software:29":  "v1;result=fail;failed=software:29",
		"v1;result=pass":                     "v1;result=pass",
		"v2;result=fail;failed=software:29":  "",
		"v1;result=fail;failed=software:029": "",
		"v1;result=fail;failed=Software,a b": "",
		"v1;result=unread;reason=no-json":    "v1;result=unread;reason=no-json",
		"v1;result=unread;reason=empty":      "v1;result=unread;reason=empty",
		"v1;result=unread;reason=unreadable": "v1;result=unread;reason=unreadable",
		"v1;result=unread;reason=later":      "v1;result=unread;reason=unreadable",
		"v1;result=unread":                   "",
	} {
		backend := &actionBackend{queued: map[string]*types.QueuedAction{
			"node-a": {Node: "node-a", Action: types.Action{ID: "act-1", Type: types.ActionRunDiag}, LeaseToken: "lease-a"},
		}}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, types.AgentActionLeasePath+"/act-1/result", strings.NewReader(body))
		req.Header.Set(types.AgentActionLeaseHeader, "lease-a")
		req.Header.Set(types.AgentDiagResultHeader, value)
		agentRoutesFor(backend, "node-a").ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("header %q: status = %d, body %s", value, rec.Code, rec.Body.String())
		}
		if len(backend.results) != 1 || backend.results[0].Diag != want {
			t.Fatalf("header %q: results = %+v, want diag %q", value, backend.results, want)
		}
	}
}

// TestActionResultRoutesAnIDWithASlash: controllers of earlier versions queue a
// health check's diagnostic as "healthcheck/<run ID>". Escaped, that ID is one
// path segment and reaches the handler whole; unescaped, it is two segments
// and matches no route.
func TestActionResultRoutesAnIDWithASlash(t *testing.T) {
	const id = "healthcheck/health-1"
	body := `{"action_id":"` + id + `","ok":true,"output":"done","started_at":"2026-07-14T00:00:00Z","finished_at":"2026-07-14T00:00:01Z"}`
	for _, tt := range []struct {
		segment string
		want    int
	}{
		{url.PathEscape(id), http.StatusNoContent},
		{id, http.StatusNotFound},
	} {
		backend := &actionBackend{queued: map[string]*types.QueuedAction{
			"node-a": {Node: "node-a", Action: types.Action{ID: id, Type: types.ActionRunDiag}, LeaseToken: "lease-a"},
		}}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, types.AgentActionLeasePath+"/"+tt.segment+"/result", strings.NewReader(body))
		req.Header.Set(types.AgentActionLeaseHeader, "lease-a")
		agentRoutesFor(backend, "node-a").ServeHTTP(rec, req)
		if rec.Code != tt.want {
			t.Fatalf("segment %q: status = %d, want %d, body %s", tt.segment, rec.Code, tt.want, rec.Body.String())
		}
		if tt.want == http.StatusNoContent && (len(backend.completed) != 1 || backend.completed[0] != id) {
			t.Fatalf("segment %q: completed = %v, want %q", tt.segment, backend.completed, id)
		}
	}
}

// TestActionResultAcceptsOnlyKnownRefusals: a refusal code is a positive claim
// to every consumer, so a string this build does not know reads as none.
func TestActionResultAcceptsOnlyKnownRefusals(t *testing.T) {
	for _, tt := range []struct{ header, want string }{
		{types.RefusalNotIdle, types.RefusalNotIdle},
		{types.RefusalNoDCGMClient, types.RefusalNoDCGMClient},
		{types.RefusalNotStarted, types.RefusalNotStarted},
		{types.RefusalNoBundleScript, types.RefusalNoBundleScript},
		{"", ""},
		{"no_such_code", ""},
	} {
		backend := &actionBackend{queued: map[string]*types.QueuedAction{
			"node-a": {Node: "node-a", Action: types.Action{ID: "act-1", Type: types.ActionRunDiag}, LeaseToken: "lease-a"},
		}}
		body := `{"action_id":"act-1","ok":false,"error":"refused","started_at":"2026-07-14T00:00:00Z","finished_at":"2026-07-14T00:00:01Z"}`
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, types.AgentActionLeasePath+"/act-1/result", strings.NewReader(body))
		req.Header.Set(types.AgentActionLeaseHeader, "lease-a")
		if tt.header != "" {
			req.Header.Set(types.AgentActionRefusalHeader, tt.header)
		}
		agentRoutesFor(backend, "node-a").ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent || len(backend.results) != 1 {
			t.Fatalf("header %q: status = %d, results %d, body %s", tt.header, rec.Code, len(backend.results), rec.Body.String())
		}
		if got := backend.results[0].Refusal; got != tt.want {
			t.Fatalf("header %q: stored refusal = %q, want %q", tt.header, got, tt.want)
		}
	}
}

func TestActionResultRejectsIDMismatchAndForeignNode(t *testing.T) {
	backend := &actionBackend{queued: map[string]*types.QueuedAction{
		"node-a": {Node: "node-a", Action: types.Action{ID: "act-1", Type: types.ActionGPUReset}, LeaseToken: "lease-a"},
	}}

	// Body/path ID mismatch is a 400.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, types.AgentActionLeasePath+"/act-1/result",
		strings.NewReader(`{"action_id":"other","ok":true,"started_at":"2026-07-14T00:00:00Z","finished_at":"2026-07-14T00:00:00Z"}`))
	agentRoutesFor(backend, "node-a").ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("mismatch status = %d, want 400", rec.Code)
	}

	// A different node posting a result for node-a's action is rejected.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, types.AgentActionLeasePath+"/act-1/result",
		strings.NewReader(`{"action_id":"act-1","ok":true,"started_at":"2026-07-14T00:00:00Z","finished_at":"2026-07-14T00:00:00Z"}`))
	req.Header.Set(types.AgentActionLeaseHeader, "lease-a")
	agentRoutesFor(backend, "node-b").ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("foreign node status = %d, want 403", rec.Code)
	}
	if len(backend.completed) != 0 {
		t.Fatalf("completed = %v, want none", backend.completed)
	}
}

func TestActionResultRequiresLeaseHeader(t *testing.T) {
	backend := &actionBackend{queued: map[string]*types.QueuedAction{
		"node-a": {Node: "node-a", Action: types.Action{ID: "act-1", Type: types.ActionGPUReset}, LeaseToken: "lease-a"},
	}}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, types.AgentActionLeasePath+"/act-1/result",
		strings.NewReader(`{"action_id":"act-1","ok":true,"started_at":"2026-07-14T00:00:00Z","finished_at":"2026-07-14T00:00:00Z"}`))
	agentRoutesFor(backend, "node-a").ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d; body %s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
	if len(backend.completed) != 0 {
		t.Fatalf("completed = %v, want none", backend.completed)
	}
}

// A store/transient failure while recording a result must be signalled as a
// 5xx, not a 403: the persisted lease is still valid and the agent must retry,
// rather than discard a real result because the database was briefly
// unreachable. A definitive rejection (a stale lease) stays a 403.
func TestActionResultTransientErrorIs5xxDefinitiveIs403(t *testing.T) {
	newReq := func() *http.Request {
		req := httptest.NewRequest(http.MethodPost, types.AgentActionLeasePath+"/act-1/result",
			strings.NewReader(`{"action_id":"act-1","ok":true,"started_at":"2026-07-14T00:00:00Z","finished_at":"2026-07-14T00:00:00Z"}`))
		req.Header.Set(types.AgentActionLeaseHeader, "lease-a")
		return req
	}

	// A generic (non-sentinel) store error is transient: 5xx.
	transient := &actionBackend{
		queued:      map[string]*types.QueuedAction{"node-a": {Node: "node-a", Action: types.Action{ID: "act-1"}, LeaseToken: "lease-a"}},
		completeErr: errors.New("dial tcp: connection refused"),
	}
	rec := httptest.NewRecorder()
	agentRoutesFor(transient, "node-a").ServeHTTP(rec, newReq())
	if rec.Code < 500 {
		t.Fatalf("transient store error status = %d, want a 5xx so the agent retries via its lease", rec.Code)
	}

	// A stale/incorrect lease is a definitive rejection: 403, do not retry.
	definitive := &actionBackend{
		queued:      map[string]*types.QueuedAction{"node-a": {Node: "node-a", Action: types.Action{ID: "act-1"}, LeaseToken: "lease-a"}},
		completeErr: store.ErrLeaseLost,
	}
	rec = httptest.NewRecorder()
	agentRoutesFor(definitive, "node-a").ServeHTTP(rec, newReq())
	if rec.Code != http.StatusForbidden {
		t.Fatalf("stale-lease status = %d, want 403", rec.Code)
	}
}
