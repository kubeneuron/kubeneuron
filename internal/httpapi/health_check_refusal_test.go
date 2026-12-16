// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/operations"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// healthCheckRefusalServer serves the operator API over a manager on a fresh
// store, with options changed by edit before the manager is built. The
// static token is "secret"; the token "both-roles" holds the roles an
// Extended check needs.
func healthCheckRefusalServer(t *testing.T, now time.Time, edit func(*operations.Options, *sqlite.Store)) (http.Handler, *sqlite.Store) {
	t.Helper()
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	options := operations.Options{
		Resources:     st,
		Workflow:      st,
		BuildSnapshot: operationalSnapshotAt(now),
		Now:           func() time.Time { return now },
	}
	if edit != nil {
		edit(&options, st)
	}
	server := New(&registrationBackend{})
	server.EnableOperatorAPI(&operationalOperator{fakeOperator: &fakeOperator{}, manager: operations.New(options)}, "secret")
	server.SetOperatorAuthenticator(roleTokenAuthenticator{
		"both-roles": {Actor: "operator-a", Method: "kubernetes", HoldsRoles: heldRoles(roleExtendedDiagnostics, roleDisruptionBudgetApprover)},
	})
	return server.Routes(), st
}

func sendHealthCheckRequest(t *testing.T, handler http.Handler, path, token, key, body string) *httptest.ResponseRecorder {
	t.Helper()
	request := operatorRequest(http.MethodPost, path, token, body)
	request.Header.Set("Idempotency-Key", key)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, request)
	return rec
}

// healthCheckBody is a create request of profile for node, with the deadline
// when it is set.
func healthCheckBody(t *testing.T, node, profile, reason string, deadline time.Time, extra map[string]string) string {
	t.Helper()
	body := map[string]any{"actor": "alice", "node": node, "profile": profile, "reason": reason}
	if !deadline.IsZero() {
		body["deadline"] = deadline
	}
	for key, value := range extra {
		body[key] = value
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// A health-check request that the controller cannot take is refused with
// its status and its own one-line text, and no run is recorded for it. Each
// case names the check that refuses it.
func TestHealthCheckRequestRefusals(t *testing.T) {
	now := time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)
	gone := func(_ *operations.Options, st *sqlite.Store) {
		ctx := context.Background()
		if err := st.UpsertAgentRegistration(ctx, &types.Node{Name: "gpu-a", UID: "node-uid", AgentLastSeen: now}); err != nil {
			t.Fatal(err)
		}
		if err := st.MarkAgentNodeDeleted(ctx, "gpu-a", "node-uid", now); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name  string
		edit  func(*operations.Options, *sqlite.Store)
		token string
		// before is sent first with the same key and must be recorded.
		before, body string
		code         int
		want         string
	}{
		{name: "required fields: no node", body: healthCheckBody(t, "", "Quick", "check", time.Time{}, nil),
			code: http.StatusBadRequest, want: "actor, node, reason, and idempotency key are required"},
		{name: "required fields: blank reason", body: healthCheckBody(t, "gpu-a", "Quick", " ", time.Time{}, nil),
			code: http.StatusBadRequest, want: "actor, node, reason, and idempotency key are required"},
		{name: "required fields: no actor with the static token", body: `{"node":"gpu-a","profile":"Quick","reason":"check"}`,
			code: http.StatusBadRequest, want: "actor is required with the static operator token"},
		{name: "unsupported profile", body: healthCheckBody(t, "gpu-a", "Deep", "check", time.Time{}, nil),
			code: http.StatusBadRequest, want: `unsupported health-check profile "Deep"`},
		{name: "unsupported profile: lower case", body: healthCheckBody(t, "gpu-a", "quick", "check", time.Time{}, nil),
			code: http.StatusBadRequest, want: `unsupported health-check profile "quick"`},
		{name: "unsupported profile: none", body: `{"actor":"alice","node":"gpu-a","reason":"check"}`,
			code: http.StatusBadRequest, want: `unsupported health-check profile ""`},
		{name: "deadline: Quick at the request time", body: healthCheckBody(t, "gpu-a", "Quick", "check", now, nil),
			code: http.StatusBadRequest, want: "Quick diagnostic deadline must be in the next 10m0s"},
		{name: "deadline: Quick in the past", body: healthCheckBody(t, "gpu-a", "Quick", "check", now.Add(-time.Hour), nil),
			code: http.StatusBadRequest, want: "Quick diagnostic deadline must be in the next 10m0s"},
		{name: "deadline: Quick beyond 10 minutes", body: healthCheckBody(t, "gpu-a", "Quick", "check", now.Add(10*time.Minute+time.Nanosecond), nil),
			code: http.StatusBadRequest, want: "Quick diagnostic deadline must be in the next 10m0s"},
		{name: "deadline: Passive beyond 10 minutes", body: healthCheckBody(t, "gpu-a", "Passive", "check", now.Add(11*time.Minute), nil),
			code: http.StatusBadRequest, want: "Passive diagnostic deadline must be in the next 10m0s"},
		{name: "deadline: Extended beyond 30 minutes", token: "both-roles", body: healthCheckBody(t, "gpu-a", "Extended", "check", now.Add(30*time.Minute+time.Nanosecond), nil),
			code: http.StatusBadRequest, want: "Extended diagnostic deadline must be in the next 30m0s"},
		{name: "idempotency key reused for another request",
			before: healthCheckBody(t, "gpu-a", "Passive", "baseline", time.Time{}, nil),
			body:   healthCheckBody(t, "gpu-a", "Passive", "another reason", time.Time{}, nil),
			code:   http.StatusConflict, want: "operations: idempotency key was reused for a different request"},
		{name: "gone node", edit: gone, body: healthCheckBody(t, "gpu-a", "Quick", "check", time.Time{}, nil),
			code: http.StatusNotFound, want: `node "gpu-a" is gone: Kubernetes deleted its Node object`},
		{name: "gone node: Passive", edit: gone, body: healthCheckBody(t, "gpu-a", "Passive", "check", time.Time{}, nil),
			code: http.StatusNotFound, want: `node "gpu-a" is gone: Kubernetes deleted its Node object`},
		{name: "gone node: the cluster's nodes unreadable", edit: func(options *operations.Options, st *sqlite.Store) {
			gone(options, st)
			options.NodeInCluster = func(context.Context, string) (bool, error) { return false, errors.New("apiserver timeout") }
		}, body: healthCheckBody(t, "gpu-a", "Quick", "check", time.Time{}, nil),
			code: http.StatusServiceUnavailable, want: "node inventory unavailable"},
		{name: "tenant outside the node's labels", body: healthCheckBody(t, "gpu-a", "Quick", "check", time.Time{}, map[string]string{"tenant": "team-b"}),
			code: http.StatusConflict, want: `operations: invalid lifecycle transition: node "gpu-a" is outside requested tenant/cluster scope`},
		{name: "cluster outside the node's labels", body: healthCheckBody(t, "gpu-a", "Passive", "check", time.Time{}, map[string]string{"cluster": "east"}),
			code: http.StatusConflict, want: `operations: invalid lifecycle transition: node "gpu-a" is outside requested tenant/cluster scope`},
		{name: "no snapshot builder", edit: func(options *operations.Options, _ *sqlite.Store) { options.BuildSnapshot = nil },
			body: healthCheckBody(t, "gpu-a", "Passive", "check", time.Time{}, nil),
			code: http.StatusServiceUnavailable, want: "operations: durable workflow store is unavailable: decision snapshot builder is unavailable"},
		{name: "no action queue", edit: func(options *operations.Options, _ *sqlite.Store) { options.Workflow = nil },
			body: healthCheckBody(t, "gpu-a", "Quick", "check", time.Time{}, nil),
			code: http.StatusServiceUnavailable, want: "operations: durable workflow store is unavailable: diagnostic action queue is unavailable"},
		{name: "no durable store", edit: func(options *operations.Options, _ *sqlite.Store) { options.Resources = nil },
			body: healthCheckBody(t, "gpu-a", "Passive", "check", time.Time{}, nil),
			code: http.StatusServiceUnavailable, want: "operations: durable workflow store is unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler, st := healthCheckRefusalServer(t, now, tc.edit)
			token := tc.token
			if token == "" {
				token = "secret"
			}
			if tc.before != "" {
				if rec := sendHealthCheckRequest(t, handler, "/api/v1/health-checks", token, "refusal", tc.before); rec.Code != http.StatusCreated {
					t.Fatalf("first request = %d %s, want 201", rec.Code, rec.Body.String())
				}
			}
			rec := sendHealthCheckRequest(t, handler, "/api/v1/health-checks", token, "refusal", tc.body)
			if rec.Code != tc.code || rec.Body.String() != tc.want+"\n" {
				t.Fatalf("POST /api/v1/health-checks %s = %d %q, want %d %q", tc.body, rec.Code, rec.Body.String(), tc.code, tc.want)
			}
			want := 0
			if tc.before != "" {
				want = 1
			}
			if runs, err := st.ListOperationalResources(context.Background(), types.OperationalResourceFilter{Kind: types.ResourceHealthCheckRun, IncludeExpired: true}); err != nil || len(runs) != want {
				t.Fatalf("recorded runs = %d, %v, want %d", len(runs), err, want)
			}
		})
	}
}

// The deadline bounds are inclusive at their far end: a deadline exactly 10
// minutes (Quick) or 30 minutes (Extended) after the request is taken as it
// was sent.
func TestHealthCheckDeadlineAtItsBoundIsTaken(t *testing.T) {
	now := time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		profile, token string
		deadline       time.Time
		code           int
	}{
		{"Quick", "secret", now.Add(10 * time.Minute), http.StatusAccepted},
		{"Extended", "both-roles", now.Add(30 * time.Minute), http.StatusCreated},
	} {
		t.Run(tc.profile, func(t *testing.T) {
			handler, _ := healthCheckRefusalServer(t, now, nil)
			rec := sendHealthCheckRequest(t, handler, "/api/v1/health-checks", tc.token, "bound", healthCheckBody(t, "gpu-a", tc.profile, "check", tc.deadline, nil))
			var run operations.HealthCheckRun
			if rec.Code != tc.code || json.Unmarshal(rec.Body.Bytes(), &run) != nil || !run.Deadline.Equal(tc.deadline) {
				t.Fatalf("%s at its bound = %d %s, want %d with deadline %s", tc.profile, rec.Code, rec.Body.String(), tc.code, tc.deadline)
			}
		})
	}
}

// A cancellation is refused with 409 and the reason when the run has ended,
// or when an agent has already claimed its action: a running check cannot be
// cancelled. The run stays as it was.
func TestHealthCheckCancelRefusals(t *testing.T) {
	now := time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)
	create := func(t *testing.T, handler http.Handler, token, profile string, code int) operations.HealthCheckRun {
		t.Helper()
		rec := sendHealthCheckRequest(t, handler, "/api/v1/health-checks", token, "create-"+profile, healthCheckBody(t, "gpu-a", profile, "check", time.Time{}, nil))
		var run operations.HealthCheckRun
		if rec.Code != code || json.Unmarshal(rec.Body.Bytes(), &run) != nil {
			t.Fatalf("%s request = %d %s, want %d", profile, rec.Code, rec.Body.String(), code)
		}
		return run
	}
	cancel := func(t *testing.T, handler http.Handler, key string, run operations.HealthCheckRun) *httptest.ResponseRecorder {
		t.Helper()
		return sendHealthCheckRequest(t, handler, "/api/v1/health-checks/"+run.ID+"/cancel", "secret", key, `{"actor":"alice"}`)
	}
	for _, tc := range []struct {
		name string
		// run makes the run to cancel and returns it with the state it must
		// keep.
		run  func(t *testing.T, handler http.Handler, st *sqlite.Store) operations.HealthCheckRun
		want func(id string) string
	}{
		{"completed Passive run", func(t *testing.T, handler http.Handler, _ *sqlite.Store) operations.HealthCheckRun {
			return create(t, handler, "secret", "Passive", http.StatusCreated)
		}, func(id string) string {
			return `operations: invalid lifecycle transition: health check "` + id + `" is completed`
		}},
		{"blocked run", func(t *testing.T, handler http.Handler, _ *sqlite.Store) operations.HealthCheckRun {
			// Extended outside a maintenance window is recorded blocked.
			return create(t, handler, "both-roles", "Extended", http.StatusCreated)
		}, func(id string) string {
			return `operations: invalid lifecycle transition: health check "` + id + `" is blocked`
		}},
		{"cancelled run", func(t *testing.T, handler http.Handler, _ *sqlite.Store) operations.HealthCheckRun {
			run := create(t, handler, "secret", "Quick", http.StatusAccepted)
			rec := cancel(t, handler, "first-cancel", run)
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &run) != nil || run.State != "cancelled" {
				t.Fatalf("first cancellation = %d %s, want 200 cancelled", rec.Code, rec.Body.String())
			}
			return run
		}, func(id string) string {
			return `operations: invalid lifecycle transition: health check "` + id + `" is cancelled`
		}},
		{"action claimed by an agent", func(t *testing.T, handler http.Handler, st *sqlite.Store) operations.HealthCheckRun {
			run := create(t, handler, "secret", "Quick", http.StatusAccepted)
			claimed, err := st.ClaimNextAction(context.Background(), "gpu-a", "", time.Hour)
			if err != nil || claimed == nil || claimed.Action.ID != run.ActionID {
				t.Fatalf("claim = %+v, %v, want action %s", claimed, err, run.ActionID)
			}
			return run
		}, func(string) string {
			return "operations: invalid lifecycle transition: health check action is no longer pending"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler, st := healthCheckRefusalServer(t, now, nil)
			run := tc.run(t, handler, st)
			rec := cancel(t, handler, "cancel", run)
			if want := tc.want(run.ID); rec.Code != http.StatusConflict || rec.Body.String() != want+"\n" {
				t.Fatalf("cancel = %d %q, want 409 %q", rec.Code, rec.Body.String(), want)
			}
			get := httptest.NewRecorder()
			handler.ServeHTTP(get, operatorRequest(http.MethodGet, "/api/v1/health-checks/"+run.ID, "secret", ""))
			var after operations.HealthCheckRun
			if get.Code != http.StatusOK || json.Unmarshal(get.Body.Bytes(), &after) != nil || after.State != run.State || after.ResourceVersion != run.ResourceVersion {
				t.Fatalf("run after the refusal = %d %s, want %s at version %d", get.Code, get.Body.String(), run.State, run.ResourceVersion)
			}
		})
	}
}
