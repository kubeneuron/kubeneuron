// SPDX-License-Identifier: Apache-2.0

package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Status says what the notification channels lost since the controller
// started, each cause apart, before the incident counts. Only when approval
// requests are among the losses does it point to the incidents waiting for
// approval. Nothing lost, or a controller that does not count, adds no line;
// one that fails to answer leaves the rest of status alone.
func TestStatusSaysWhatTheNotificationChannelsLost(t *testing.T) {
	since := `"since":"2026-11-29T08:00:00Z"`
	header := "notifications lost since the controller started (2026-11-29T08:00:00Z):\n"
	for name, tc := range map[string]struct {
		code int
		body string
		want string
	}{
		"approval requests among the losses": {http.StatusOK,
			`{` + since + `,"queue_full":{"count":3,"approval_requests":1,"last_at":"2026-11-29T09:15:00.123456Z","last_channel":"slack"},"dead_letter":{"count":2,"approval_requests":2,"last_at":"2026-11-29T10:20:00+01:00","last_channel":"webhook"}}`,
			header +
				"  no room in queue: 3, 1 of them an approval request; last at 2026-11-29T09:15:00Z on slack\n" +
				"  delivery failed after retries: 2, 2 of them approval requests; last at 2026-11-29T09:20:00Z on webhook\n" +
				"  An incident can wait for an approval nobody was asked for. Check the channels, then the incidents waiting for approval: kubeneuronctl incidents --state AWAITING_APPROVAL\n" +
				"incidents: 0 total\n"},
		"no approval request among the losses": {http.StatusOK,
			`{` + since + `,"queue_full":{"count":0,"approval_requests":0},"dead_letter":{"count":1,"approval_requests":0,"last_at":"2026-11-29T09:20:00Z","last_channel":"pagerduty"}}`,
			header +
				"  delivery failed after retries: 1; last at 2026-11-29T09:20:00Z on pagerduty\n" +
				"  Check the notification channels\n" +
				"incidents: 0 total\n"},
		"nothing lost": {http.StatusOK,
			`{` + since + `,"queue_full":{"count":0,"approval_requests":0},"dead_letter":{"count":0,"approval_requests":0}}`,
			"automation paused: false\nincidents: 0 total\n"},
		"older controller": {http.StatusNotFound, "404 page not found",
			"automation paused: false\nincidents: 0 total\n"},
		"unavailable": {http.StatusServiceUnavailable, "notification drops unavailable",
			"automation paused: false\nlost notifications unknown: "},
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
				case "/api/v1/notification-drops":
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
			if !strings.Contains(out, tc.want) || !strings.Contains(out, "incidents: 0 total\n") || !strings.Contains(out, "GPU inventory") {
				t.Fatalf("status:\n%s\nwant:\n%s", out, tc.want)
			}
			if tc.code != http.StatusOK && strings.Contains(out, "notifications lost since") {
				t.Fatalf("status reports losses it was not given:\n%s", out)
			}
		})
	}
}
