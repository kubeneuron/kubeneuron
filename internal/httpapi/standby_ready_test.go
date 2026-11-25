// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func readyz(t *testing.T, s *Server) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	s.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	return rec
}

func TestStandbyReadiness(t *testing.T) {
	standby := func() *Server {
		s := New(&registrationBackend{})
		s.SetReadyCheck(func() bool { return false })
		return s
	}

	// Without a standby check a standby is never ready.
	if rec := readyz(t, standby()); rec.Code != http.StatusServiceUnavailable || rec.Header().Get(UnavailableHeader) != UnavailableStandby {
		t.Fatalf("standby without check: %d %q", rec.Code, rec.Header().Get(UnavailableHeader))
	}

	s := standby()
	s.SetStandbyReadyCheck(func(context.Context) error { return nil })
	if rec := readyz(t, s); rec.Code != http.StatusOK || rec.Body.String() != "standby" {
		t.Fatalf("standby whose store answers: %d %q", rec.Code, rec.Body.String())
	}

	s = standby()
	s.SetStandbyReadyCheck(func(context.Context) error { return errors.New("store down") })
	if rec := readyz(t, s); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("standby whose store is down: %d", rec.Code)
	}

	// A check that does not return in time is a failure, not a hung probe.
	s = standby()
	s.SetStandbyReadyCheck(func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() })
	started := time.Now()
	if rec := readyz(t, s); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("standby whose check hangs: %d", rec.Code)
	}
	if waited := time.Since(started); waited > standbyReadyTimeout+time.Second {
		t.Fatalf("readyz waited %s", waited)
	}

	// The standby check changes readiness only: the API stays fenced.
	s = standby()
	s.EnableOperatorAPI(&fakeOperator{}, "secret")
	s.SetStandbyReadyCheck(func(context.Context) error { return nil })
	rec := httptest.NewRecorder()
	s.Routes().ServeHTTP(rec, operatorRequest("POST", "/api/v1/pause", "secret", `{"actor":"alice"}`))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("ready standby served a mutation: %d", rec.Code)
	}

	// The leader never consults the standby check.
	s = New(&registrationBackend{})
	s.SetReadyCheck(func() bool { return true })
	s.SetStandbyReadyCheck(func(context.Context) error { return errors.New("not called") })
	if rec := readyz(t, s); rec.Code != http.StatusOK || rec.Body.String() != "ready" {
		t.Fatalf("leader: %d %q", rec.Code, rec.Body.String())
	}
}
