// SPDX-License-Identifier: Apache-2.0

package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Status says how long the store keeps incidents and events as the controller
// applies it and how its last retention pass stands: a raised window names the
// configured one and what raised it, a zero window is kept until the store is
// deleted, a pass finished with other windows says the next one applies these,
// one that failed says where to look, one in a state this CLI does not know
// is shown as the controller names it, and a controller that does not report
// it or fails to answer leaves the rest of status alone.
func TestStatusSaysHowLongTheStoreKeepsRecords(t *testing.T) {
	windows := `{"incidents":{"configured_seconds":0,"applied_seconds":0},"events":{"configured_seconds":7776000,"applied_seconds":7776000},"floor_seconds":86400,"floor_reason":"training reports go to the incidents of the last 24h","last_pass":`
	block := "store retention:\n  incidents: kept until the store is deleted\n  events: 2160h\n  last pass: "
	for name, tc := range map[string]struct {
		code int
		body string
		want string
	}{
		"incidents raised": {http.StatusOK,
			`{"incidents":{"configured_seconds":86400,"applied_seconds":259200},"events":{"configured_seconds":7776000,"applied_seconds":7776000},"floor_seconds":259200,"floor_reason":"policy gpu-repair has nodeCooldown 72h"}`,
			"store retention:\n  incidents: 72h (raised from 24h: policy gpu-repair has nodeCooldown 72h)\n  events: 2160h\n"},
		"both raised": {http.StatusOK,
			`{"incidents":{"configured_seconds":86400,"applied_seconds":259200},"events":{"configured_seconds":86400,"applied_seconds":259200},"floor_seconds":259200,"floor_reason":"policy gpu-repair has nodeCooldown 72h"}`,
			"store retention:\n  incidents: 72h (raised from 24h: policy gpu-repair has nodeCooldown 72h)\n  events: 72h (raised from 24h: policy gpu-repair has nodeCooldown 72h)\n"},
		"kept until the store is deleted": {http.StatusOK,
			`{"incidents":{"configured_seconds":0,"applied_seconds":0},"events":{"configured_seconds":0,"applied_seconds":0},"floor_seconds":86400,"floor_reason":"training reports go to the incidents of the last 24h"}`,
			"store retention:\n  incidents: kept until the store is deleted\n  events: kept until the store is deleted\n"},
		"last pass finished": {http.StatusOK,
			windows + `{"state":"finished","at":"2026-11-25T09:15:00Z","events_seconds":7776000,"incidents_seconds":0}}`,
			block + "finished 2026-11-25T09:15:00Z\n"},
		"last pass finished with other periods": {http.StatusOK,
			windows + `{"state":"finished","at":"2026-11-25T09:15:00Z","events_seconds":259200,"incidents_seconds":0}}`,
			block + "finished 2026-11-25T09:15:00Z with earlier periods; the next pass, within the hour, applies the periods above\n"},
		"last pass running": {http.StatusOK,
			windows + `{"state":"running","at":"2026-11-25T09:15:00Z","events_seconds":7776000,"incidents_seconds":0}}`,
			block + "running since 2026-11-25T09:15:00Z; records older than these periods are still being deleted\n"},
		"last pass interrupted": {http.StatusOK,
			windows + `{"state":"interrupted","at":"2026-11-25T09:15:00Z","events_seconds":7776000,"incidents_seconds":0}}`,
			block + "interrupted at 2026-11-25T09:15:00Z; it continues within the hour\n"},
		"last pass failed": {http.StatusOK,
			windows + `{"state":"failed","at":"2026-11-25T09:15:00Z","events_seconds":7776000,"incidents_seconds":0}}`,
			block + "failed at 2026-11-25T09:15:00Z; the next pass, within the hour, tries again. If it keeps failing, see the controller log\n"},
		"no pass yet": {http.StatusOK,
			windows + `{"state":"none","events_seconds":0,"incidents_seconds":0}}`,
			block + "none yet since this controller became the leader\n"},
		"last pass in a state of a newer controller": {http.StatusOK,
			windows + `{"state":"paused","at":"2026-11-25T09:15:00Z","events_seconds":7776000,"incidents_seconds":0}}`,
			block + "paused 2026-11-25T09:15:00Z\n"},
		"older controller": {http.StatusNotFound, "404 page not found",
			"store retention: not reported (this controller is from a release that does not report it)\n"},
		"unavailable": {http.StatusServiceUnavailable, "store retention unavailable",
			"store retention unknown: "},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/version":
					_, _ = io.WriteString(w, `{"version":"v1.0.0"}`)
				case "/api/v1/incidents":
					_, _ = io.WriteString(w, "[]")
				case "/api/v1/pause":
					_, _ = io.WriteString(w, `{"paused":false}`)
				case "/api/v1/store-retention":
					w.WriteHeader(tc.code)
					_, _ = io.WriteString(w, tc.body)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			out, err := runCommand(t, server.URL, "status")
			if err != nil {
				t.Fatalf("status = %v", err)
			}
			if !strings.Contains(out, "incidents: 0 total\n"+tc.want) || !strings.Contains(out, "GPU inventory") {
				t.Fatalf("status:\n%s\nwant after the incident counts:\n%s", out, tc.want)
			}
		})
	}
}
