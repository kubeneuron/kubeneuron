// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/approval"
	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/internal/operations"
	"github.com/kubeneuron/kubeneuron/internal/owntext"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const errorPoison = "poison-account-4417 198.51.100.9"

// foreignError stands for an error value of a dependency: Kubernetes, the
// store or a cloud SDK.
type foreignError struct{}

func (foreignError) Error() string { return "dependency said " + errorPoison }

func checkPanelError(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	headers := rec.Result().Header
	if got := headers.Get("KubeNeuron-Error"); got != "v1" {
		t.Errorf("KubeNeuron-Error = %q, want v1", got)
	}
	if got := headers.Get("Content-Type"); got != "text/plain; charset=utf-8" {
		t.Errorf("Content-Type = %q, want plain text", got)
	}
}

// The operator API sends KubeNeuron's own error sentences, and a fixed text
// in place of one that wraps a dependency's error, which goes to the log.
func TestOperationsErrorLeavesDependencyTextToTheLog(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		status int
		shown  string
	}{
		"own validation":                      {owntext.New("qualification expiry is required"), http.StatusBadRequest, "qualification expiry is required"},
		"own unavailable":                     {owntext.Errorf("%w: topology classifier is unavailable", operations.ErrUnavailable), http.StatusServiceUnavailable, "topology classifier is unavailable"},
		"dependency errors.New":               {errors.New(errorPoison), http.StatusBadRequest, "invalid request"},
		"dependency fmt.Errorf with sentinel": {fmt.Errorf("%s: %w", errorPoison, operations.ErrInvalidState), http.StatusConflict, "conflicting request"},
		"join with unmarked plain error":      {errors.Join(operations.ErrUnavailable, errors.New(errorPoison)), http.StatusServiceUnavailable, "operational workflows are unavailable"},
		"wrapped gone node":                   {fmt.Errorf("%s: %w", errorPoison, operations.ErrNodeGone), http.StatusNotFound, operations.ErrNodeGone.Error()},
		"wrapped missing":                     {fmt.Errorf("%s: %w", errorPoison, store.ErrNotFound), http.StatusNotFound, "resource not found"},
		"gone node":                           {owntext.Errorf("node %q is gone: %w", "gpu-a", operations.ErrNodeGone), http.StatusNotFound, `node "gpu-a" is gone: Kubernetes deleted its Node object`},
		"foreign":                             {foreignError{}, http.StatusBadRequest, "invalid request"},
		"wrapped foreign":                     {fmt.Errorf("readiness for node %q: %w", "gpu-a", foreignError{}), http.StatusBadRequest, "invalid request"},
		"unavailable":                         {fmt.Errorf("%w: topology: load node %q: %w", operations.ErrUnavailable, "gpu-a", foreignError{}), http.StatusServiceUnavailable, "operational workflows are unavailable"},
		"incomplete":                          {fmt.Errorf("%w: %w", operations.ErrIncompleteInventory, foreignError{}), http.StatusUnprocessableEntity, "inventory snapshot is incomplete or stale"},
		"conflict":                            {fmt.Errorf("%w: %w", operations.ErrInvalidState, foreignError{}), http.StatusConflict, "conflicting request"},
		"joined with foreign":                 {errors.Join(errors.New("own"), foreignError{}), http.StatusBadRequest, "invalid request"},
	} {
		t.Run(name, func(t *testing.T) {
			logged := captureLog(t)
			rec := httptest.NewRecorder()
			operationsError(rec, tc.err)
			checkPanelError(t, rec)
			if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.shown) {
				t.Fatalf("= %d %q, want %d with %q", rec.Code, rec.Body.String(), tc.status, tc.shown)
			}
			if strings.Contains(rec.Body.String(), errorPoison) {
				t.Fatalf("body carries the dependency's text: %q", rec.Body.String())
			}
			if hasMarker := strings.Contains(tc.err.Error(), errorPoison); hasMarker != strings.Contains(logged.String(), errorPoison) {
				t.Fatalf("log %q; want the dependency's text there: %v", logged.String(), hasMarker)
			}
		})
	}
}

func TestReadinessDoesNotReturnTheInventoryListerError(t *testing.T) {
	logged := captureLog(t)
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	manager := operations.New(operations.Options{
		Resources: st,
		BuildSnapshot: func(context.Context, string, decision.Request) (decision.Snapshot, error) {
			t.Fatal("a failed inventory lookup must stop before reading a node")
			return decision.Snapshot{}, nil
		},
		ListNodes: func(context.Context) ([]*types.Node, error) { return nil, errors.New(errorPoison) },
	})
	rec := httptest.NewRecorder()
	operatorServer(&operationalOperator{&fakeOperator{}, manager}, "secret").
		ServeHTTP(rec, operatorRequest(http.MethodGet, "/api/v1/readiness", "secret", ""))
	if rec.Code != http.StatusBadRequest || strings.TrimSpace(rec.Body.String()) != "invalid request; the controller log has the error" {
		t.Fatalf("GET readiness = %d %q", rec.Code, rec.Body.String())
	}
	if !strings.Contains(logged.String(), errorPoison) {
		t.Fatalf("inventory error missing from the controller log: %s", logged)
	}
}

func TestImpactPreviewErrorsLeaveDependencyTextToTheLog(t *testing.T) {
	op, handler := impactServer(nil)
	op.err = foreignError{}
	for _, req := range []*http.Request{
		operatorRequest("GET", "/api/v1/incidents/inc-1/impact-preview", "secret", ""),
		func() *http.Request {
			r := operatorRequest("POST", "/api/v1/incidents/inc-1/impact-preview/recompute", "secret", `{"actor":"alice"}`)
			r.Header.Set("Idempotency-Key", "k1")
			return r
		}(),
	} {
		logged := captureLog(t)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), errorPoison) || !strings.Contains(rec.Body.String(), "impact preview unavailable") {
			t.Fatalf("%s %s = %d %q", req.Method, req.URL.Path, rec.Code, rec.Body.String())
		}
		if !strings.Contains(logged.String(), errorPoison) {
			t.Fatalf("%s %s: log %q lacks the error", req.Method, req.URL.Path, logged.String())
		}
	}
}

func TestRuntimeConfigLeavesThePublishedReadErrorToTheLog(t *testing.T) {
	logged := captureLog(t)
	s := New(&registrationBackend{})
	s.EnableOperatorAPI(publishingOperator{&fakeOperator{}, "", time.Time{}, true, foreignError{}}, "secret")
	s.SetRuntimeConfigInfo(RuntimeConfigInfo{SourceDigest: "loaded", ExecutionMode: "enabled"})
	rec := httptest.NewRecorder()
	s.Routes().ServeHTTP(rec, operatorRequest(http.MethodGet, "/api/v1/runtime-config", "secret", ""))
	var got RuntimeConfigInfo
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil || got.Published == nil {
		t.Fatalf("GET = %d %q", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), errorPoison) || got.Published.Error != "published configuration could not be read" {
		t.Fatalf("published %+v", got.Published)
	}
	if !strings.Contains(logged.String(), errorPoison) {
		t.Fatalf("log %q lacks the error", logged.String())
	}
}

// failingDecisions answers each incident mutation with err.
type failingDecisions struct {
	*fakeOperator
	err error
}

func (o *failingDecisions) ResolveIncidentRequest(context.Context, string, string, string, int, string) (*types.Incident, bool, error) {
	return nil, false, o.err
}

func (o *failingDecisions) AcknowledgeIncident(context.Context, string, string, string, int, string) (*types.Incident, bool, error) {
	return nil, false, o.err
}

func (o *failingDecisions) ResolveSettledCloudOperation(context.Context, string, string, string, int, string) (*types.Incident, bool, error) {
	return nil, false, o.err
}

// Resolve, settle, acknowledge and a decision send KubeNeuron's own
// refusal, and a fixed text in place of a store's or a dependency's error.
func TestIncidentMutationsLeaveDependencyTextToTheLog(t *testing.T) {
	for _, path := range []struct {
		name, url, body string
		other           int // status of an error that is no conflict
	}{
		{"resolve", "/api/v1/incidents/inc-1/resolve", `{"actor":"alice"}`, http.StatusBadRequest},
		{"settle", "/api/v1/incidents/inc-1/resolve", `{"actor":"alice","cloud_operation_settled":true}`, http.StatusBadRequest},
		{"acknowledge", "/api/v1/incidents/inc-1/acknowledge", `{"actor":"alice"}`, http.StatusBadRequest},
		{"approve", "/api/v1/incidents/inc-1/approve", `{"actor":"alice"}`, http.StatusConflict},
	} {
		for name, tc := range map[string]struct {
			err      error
			conflict bool
			shown    string
		}{
			"own":                           {owntext.Errorf("%w: incident inc-1 changed since it was read", store.ErrConflict), true, "changed since it was read"},
			"key of another change":         {owntext.Errorf("%w: prior request", store.ErrOperationalConflict), true, "prior request"},
			"foreign conflict":              {fmt.Errorf("%w: %w", store.ErrConflict, foreignError{}), true, "the controller log has the error"},
			"foreign refusal":               {foreignError{}, false, "the controller log has the error"},
			"plain dependency error":        {errors.New(errorPoison), false, "the controller log has the error"},
			"dependency prefix on sentinel": {fmt.Errorf("%s: %w", errorPoison, store.ErrConflict), true, "the controller log has the error"},
		} {
			t.Run(path.name+"/"+name, func(t *testing.T) {
				logged := captureLog(t)
				op := &failingDecisions{fakeOperator: &fakeOperator{decisionErr: tc.err}, err: tc.err}
				r := operatorRequest("POST", path.url, "secret", path.body)
				r.Header.Set("Idempotency-Key", "k1")
				rec := httptest.NewRecorder()
				operatorServer(op, "secret").ServeHTTP(rec, r)
				want := path.other
				if tc.conflict {
					want = http.StatusConflict
				}
				if rec.Code != want || !strings.Contains(rec.Body.String(), tc.shown) || strings.Contains(rec.Body.String(), errorPoison) {
					t.Fatalf("= %d %q, want %d %q", rec.Code, rec.Body.String(), want, tc.shown)
				}
				if hasMarker := strings.Contains(tc.err.Error(), errorPoison); hasMarker != strings.Contains(logged.String(), errorPoison) {
					t.Fatalf("log %q; want the dependency's text there: %v", logged.String(), hasMarker)
				}
			})
		}
	}
}

func TestUnmarkedErrorWrappingInvalidDecisionKeeps400(t *testing.T) {
	logged := captureLog(t)
	op := &fakeOperator{decisionErr: fmt.Errorf("%s: %w", errorPoison, approval.InvalidDecision("other"))}
	rec := httptest.NewRecorder()
	operatorServer(op, "secret").ServeHTTP(rec, operatorRequest(http.MethodPost, "/api/v1/incidents/inc-1/approve", "secret", `{"actor":"alice"}`))
	if rec.Code != http.StatusBadRequest || strings.TrimSpace(rec.Body.String()) != "invalid decision; the controller log has the error" {
		t.Fatalf("approve = %d %q", rec.Code, rec.Body.String())
	}
	if !strings.Contains(logged.String(), errorPoison) {
		t.Fatalf("log %q lacks the dependency error", logged)
	}
}

// The recovery availability of an incident is read from the records as an
// ordinary reader gets them: an old hold's reason is withheld there too.
func TestRecoveryAvailabilityLeavesOutAnOldHoldsReason(t *testing.T) {
	inc := &types.Incident{ID: "inc-1", State: types.StateAwaitingApproval}
	audit := []*types.AuditEntry{{IncidentID: "inc-1", Actor: "system", Action: "provider-recovery-unavailable", Result: "dependency said " + errorPoison}}
	rec := httptest.NewRecorder()
	operatorServer(&auditOperator{fakeOperator: &fakeOperator{}, inc: inc, audit: audit}, "secret").
		ServeHTTP(rec, operatorRequest("GET", "/api/v1/incidents/inc-1", "secret", ""))
	var got IncidentDetail
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil {
		t.Fatalf("= %d %q", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), errorPoison) || got.RecoveryAvailability == nil || got.RecoveryAvailability.Reason != types.AuditDetailsWithheld {
		t.Fatalf("recovery availability %+v in %q", got.RecoveryAvailability, rec.Body.String())
	}
}
