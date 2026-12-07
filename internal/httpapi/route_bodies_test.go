// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func TestGlobalPauseBodyTakesOnlyActorAndReason(t *testing.T) {
	op := &pauseRecorder{fakeOperator: &fakeOperator{}}
	handler := operatorServer(op, "secret")
	for _, body := range []string{`{"actor":"alice","reason":"rack 7 maintenance"}`, `{"reason":""}`} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, operatorRequest(http.MethodPost, "/api/v1/pause?actor=bob", "secret", body))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("pause %s = %d %s", body, rec.Code, rec.Body.String())
		}
	}
	// A body without an actor keeps the one in the query.
	if want := []string{"token:alice", "token:bob"}; !reflect.DeepEqual(op.actors, want) {
		t.Fatalf("actors = %q, want %q", op.actors, want)
	}
	if want := []string{"rack 7 maintenance", ""}; !reflect.DeepEqual(op.reasons, want) {
		t.Fatalf("reasons = %q, want %q", op.reasons, want)
	}
	for _, body := range []string{`{"park_epoch":1}`, `{"impact_digest":"sha256:x"}`, `{"actor":"alice","channel":"api"}`} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, operatorRequest(http.MethodPost, "/api/v1/pause", "secret", body))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("pause %s = %d %s, want 400", body, rec.Code, rec.Body.String())
		}
	}
	if len(op.actors) != 2 {
		t.Fatalf("a refused body changed the pause: %q", op.actors)
	}
}

func TestGlobalPauseReasonNeedsABackendThatRecordsIt(t *testing.T) {
	op := &fakeOperator{}
	handler := operatorServer(op, "secret")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest(http.MethodPost, "/api/v1/pause", "secret", `{"actor":"alice","reason":"why"}`))
	want := "the reason of a pause cannot be recorded here, so automation was not paused: send the pause without reason"
	if rec.Code != http.StatusServiceUnavailable || strings.TrimSpace(rec.Body.String()) != want {
		t.Fatalf("reason without a recorder = %d %s, want 503 %q", rec.Code, rec.Body.String(), want)
	}
	if op.paused {
		t.Fatal("a pause refused with 503 paused automation")
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest(http.MethodPost, "/api/v1/pause", "secret", `{"actor":"alice"}`))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("pause without a reason = %d %s", rec.Code, rec.Body.String())
	}
}

func TestAutonomyRoutesRefuseFieldsTheyDoNotRead(t *testing.T) {
	handler, closeStore := newOperationalHTTPServer(t)
	defer closeStore()
	for path, body := range map[string]string{
		"/api/v1/autonomy/plans/p1/simulation":      `{"actor":"alice","simulation_id":"s","reason":"r"}`,
		"/api/v1/autonomy/plans/p1/simulation#role": `{"actor":"alice","simulation_id":"s","role":"platform"}`,
		"/api/v1/autonomy/plans/p1/approve":         `{"actor":"alice","role":"platform","simulation_id":"s"}`,
		"/api/v1/autonomy/plans/p1/pause":           `{"actor":"alice","reason":"r","role":"platform"}`,
		"/api/v1/autonomy/plans/p1/resume":          `{"actor":"alice","reason":"r","simulation_id":"s"}`,
		"/api/v1/autonomy/plans/p1/rollback":        `{"actor":"alice","reason":"r","role":"platform"}`,
	} {
		path, _, _ = strings.Cut(path, "#")
		request := operatorRequest(http.MethodPost, path, "secret", body)
		request.Header.Set("Idempotency-Key", "unread-field")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, request)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "unknown field") {
			t.Fatalf("%s %s = %d %s, want 400 for the unread field", path, body, rec.Code, rec.Body.String())
		}
	}
}

func TestAutonomyApproveTakesAReason(t *testing.T) {
	handler, closeStore := newOperationalHTTPServer(t)
	defer closeStore()
	request := operatorRequest(http.MethodPost, "/api/v1/autonomy/plans/p1/approve", "secret", `{"actor":"alice","role":"platform","reason":"simulation reviewed"}`)
	request.Header.Set("Idempotency-Key", "approve-reason")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, request)
	if strings.Contains(rec.Body.String(), "unknown field") {
		t.Fatalf("approve with a reason = %d %s, want the reason taken", rec.Code, rec.Body.String())
	}
}

func TestImpactRecomputeTakesOnlyActor(t *testing.T) {
	op := &impactOperator{fakeOperator: &fakeOperator{}, previews: map[int]*types.ImpactPreview{}}
	handler := operatorServer(op, "secret")
	for _, body := range []string{`{"actor":"alice","reason":"r"}`, `{"actor":"alice","park_epoch":2}`, `{"actor":"alice","impact_digest":"sha256:x"}`} {
		request := operatorRequest(http.MethodPost, "/api/v1/incidents/inc-1/impact-preview/recompute", "secret", body)
		request.Header.Set("Idempotency-Key", "unread-field")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, request)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "unknown field") {
			t.Fatalf("recompute %s = %d %s, want 400", body, rec.Code, rec.Body.String())
		}
	}
	if len(op.recomputed) != 0 {
		t.Fatalf("a refused body recomputed: %q", op.recomputed)
	}
}
