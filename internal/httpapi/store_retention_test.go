// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
)

type retentionOperator struct {
	*fakeOperator
	retention store.Retention
	pass      *store.RetentionPass
}

func (o retentionOperator) StoreRetention(context.Context) store.Retention { return o.retention }

func (o retentionOperator) LastRetentionPass() (store.RetentionPass, bool) {
	if o.pass == nil {
		return store.RetentionPass{}, false
	}
	return *o.pass, true
}

// /api/v1/store-retention gives each window as configured and as applied, in
// seconds, with the history that raised it, and how the leader's last pass
// stands, to an authenticated operator; a controller that cannot say answers
// 503 rather than a window it does not apply.
func TestStoreRetentionReportsTheWindowsThatApply(t *testing.T) {
	retention := store.Retention{
		ConfiguredEvents: 2160 * time.Hour, Events: 2160 * time.Hour,
		ConfiguredIncidents: 24 * time.Hour, Incidents: 72 * time.Hour,
		Floor: 72 * time.Hour, FloorReason: "policy gpu-repair has nodeCooldown 72h",
	}
	raised := retentionOperator{&fakeOperator{}, retention, nil}
	finished := retentionOperator{&fakeOperator{}, retention, &store.RetentionPass{State: store.RetentionPassFinished,
		At: time.Date(2026, 11, 25, 10, 15, 0, 0, time.FixedZone("CET", 3600)), Events: 2160 * time.Hour, Incidents: 72 * time.Hour}}
	windows := `{"incidents":{"configured_seconds":86400,"applied_seconds":259200},"events":{"configured_seconds":7776000,"applied_seconds":7776000},"floor_seconds":259200,"floor_reason":"policy gpu-repair has nodeCooldown 72h"`
	for name, tc := range map[string]struct {
		op      OperatorBackend
		standby bool
		token   string
		code    int
		body    string
	}{
		"raised, no pass yet": {raised, false, "secret", http.StatusOK,
			windows + `,"last_pass":{"state":"none","events_seconds":0,"incidents_seconds":0}}` + "\n"},
		"after a pass": {finished, false, "secret", http.StatusOK,
			windows + `,"last_pass":{"state":"finished","at":"2026-11-25T09:15:00Z","events_seconds":7776000,"incidents_seconds":259200}}` + "\n"},
		"standby": {finished, true, "secret", http.StatusServiceUnavailable, ""},
		"kept until the store is deleted": {retentionOperator{&fakeOperator{}, store.Retention{Floor: 24 * time.Hour, FloorReason: "training reports go to the incidents of the last 24h"}, nil}, false, "secret", http.StatusOK,
			`{"incidents":{"configured_seconds":0,"applied_seconds":0},"events":{"configured_seconds":0,"applied_seconds":0},"floor_seconds":86400,"floor_reason":"training reports go to the incidents of the last 24h"}` + "\n"},
		"unauthenticated": {raised, false, "", http.StatusUnauthorized, ""},
		"no reporter":     {&fakeOperator{}, false, "secret", http.StatusServiceUnavailable, ""},
	} {
		t.Run(name, func(t *testing.T) {
			s := New(&registrationBackend{})
			s.EnableOperatorAPI(tc.op, "secret")
			s.SetReadyCheck(func() bool { return !tc.standby })
			rec := httptest.NewRecorder()
			s.Routes().ServeHTTP(rec, operatorRequest(http.MethodGet, StoreRetentionPath, tc.token, ""))
			if rec.Code != tc.code || tc.body != "" && rec.Body.String() != tc.body {
				t.Fatalf("GET = %d %s, want %d %s", rec.Code, rec.Body.String(), tc.code, tc.body)
			}
		})
	}
}
