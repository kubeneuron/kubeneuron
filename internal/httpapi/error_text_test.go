// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/operations"
)

const errorPoison = "poison-account-4417 198.51.100.9"

// foreignError stands for an error value of a dependency: Kubernetes, the
// store or a cloud SDK.
type foreignError struct{}

func (foreignError) Error() string { return "dependency said " + errorPoison }

// The operator API sends KubeNeuron's own error sentences, and a fixed text
// in place of one that wraps a dependency's error, which goes to the log.
func TestOperationsErrorLeavesDependencyTextToTheLog(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		status int
		shown  string
	}{
		"own validation":      {errors.New("qualification expiry is required"), http.StatusBadRequest, "qualification expiry is required"},
		"own unavailable":     {fmt.Errorf("%w: topology classifier is unavailable", operations.ErrUnavailable), http.StatusServiceUnavailable, "topology classifier is unavailable"},
		"foreign":             {foreignError{}, http.StatusBadRequest, "invalid request"},
		"wrapped foreign":     {fmt.Errorf("readiness for node %q: %w", "gpu-a", foreignError{}), http.StatusBadRequest, "invalid request"},
		"unavailable":         {fmt.Errorf("%w: topology: load node %q: %w", operations.ErrUnavailable, "gpu-a", foreignError{}), http.StatusServiceUnavailable, "operational workflows are unavailable"},
		"incomplete":          {fmt.Errorf("%w: %w", operations.ErrIncompleteInventory, foreignError{}), http.StatusUnprocessableEntity, "inventory snapshot is incomplete or stale"},
		"conflict":            {fmt.Errorf("%w: %w", operations.ErrInvalidState, foreignError{}), http.StatusConflict, "conflicting request"},
		"joined with foreign": {errors.Join(errors.New("own"), foreignError{}), http.StatusBadRequest, "invalid request"},
	} {
		t.Run(name, func(t *testing.T) {
			logged := captureLog(t)
			rec := httptest.NewRecorder()
			operationsError(rec, tc.err)
			if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.shown) {
				t.Fatalf("= %d %q, want %d with %q", rec.Code, rec.Body.String(), tc.status, tc.shown)
			}
			if strings.Contains(rec.Body.String(), errorPoison) {
				t.Fatalf("body carries the dependency's text: %q", rec.Body.String())
			}
			if wrapsForeign := errors.As(tc.err, new(foreignError)); wrapsForeign != strings.Contains(logged.String(), errorPoison) {
				t.Fatalf("log %q; want the dependency's text there: %v", logged.String(), wrapsForeign)
			}
		})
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
