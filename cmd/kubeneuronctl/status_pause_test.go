// SPDX-License-Identifier: Apache-2.0

package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Status prints whether automation is paused also when the controller fails
// to list the incidents: a pause or resume that could not be stored sends the
// person to status, and the store then likely fails the list too.
func TestStatusPrintsThePauseWhenTheIncidentListFails(t *testing.T) {
	for name, tc := range map[string]struct {
		pause string
		want  string
	}{
		"paused": {`{"paused":true,"actor":"alice","changed_at":"2026-12-16T09:00:00Z"}`,
			"controller: v1\nautomation paused: true\n  paused by alice at 2026-12-16T09:00:00Z\n"},
		"running": {`{"paused":false}`, "controller: v1\nautomation paused: false\n"},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/version":
				_, _ = io.WriteString(w, `{"version":"v1"}`)
			case "/api/v1/pause":
				_, _ = io.WriteString(w, tc.pause)
			case "/api/v1/incidents":
				http.Error(w, "listing incidents failed; the controller log has the error", http.StatusInternalServerError)
			default:
				t.Errorf("%s: status sent %s %s after the incident list failed", name, r.Method, r.URL)
				http.NotFound(w, r)
			}
		}))
		stdout, _, err := runCLI(server.URL, "status")
		server.Close()
		if stdout != tc.want {
			t.Errorf("%s: printed %q, want %q", name, stdout, tc.want)
		}
		if err == nil || !strings.Contains(err.Error(), "listing incidents failed; the controller log has the error") {
			t.Errorf("%s: error %v, want the controller's answer", name, err)
		}
	}
}
