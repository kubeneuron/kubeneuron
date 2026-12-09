// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// statusServer answers status with one runtime-config body.
func statusServer(t *testing.T, runtimeConfig string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/version":
			http.NotFound(w, r)
		case "/api/v1/incidents":
			_, _ = w.Write([]byte("[]"))
		case "/api/v1/pause":
			_ = json.NewEncoder(w).Encode(map[string]bool{"paused": false})
		case "/api/v1/runtime-config":
			if runtimeConfig == "" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(runtimeConfig))
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func TestStatusNamesAConfigurationLeftUnloaded(t *testing.T) {
	published := func(digest string, ago time.Duration) string {
		at := time.Now().Add(-ago).UTC().Format(time.RFC3339)
		return `{"source_digest":"loaded","published":{"config_digest":"` + digest + `","published_at":"` + at + `"}}`
	}
	for name, tc := range map[string]struct {
		body string
		want bool
	}{
		"unloaded past the threshold":   {published("newer", 7*time.Minute), true},
		"unloaded within the threshold": {published("newer", 2*time.Minute), false},
		"loaded":                        {published("loaded", 7*time.Minute), false},
		"unreadable":                    {`{"source_digest":"loaded","published":{"error":"forbidden"}}`, false},
		"no operator":                   {`{"source_digest":"loaded"}`, false},
		"older controller":              {"", false},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := runCommand(t, statusServer(t, tc.body).URL, "status")
			if err != nil {
				t.Fatal(err)
			}
			line := "configuration published 7m"
			if got := strings.Contains(out, "is not loaded by the controller"); got != tc.want || (tc.want && !strings.Contains(out, line)) {
				t.Fatalf("status output %q, want the unloaded-configuration line: %v", out, tc.want)
			}
		})
	}
}

// While the changed configuration files do not load, status says so from the
// first report, with no wait, next to any published configuration left
// unloaded.
func TestStatusNamesConfigurationFilesThatDoNotLoad(t *testing.T) {
	line := "the controller has failed to load its configuration files since 2026-12-08T09:30:00Z: it runs the configuration it loaded before and holds every step except notifications; see `runtime configuration reload failed` in the controller log"
	pauseSetLine := "the controller has not put its configuration files in force since 2026-12-08T09:30:00Z: at the last try it read them but could not write the node pause set to its store; it runs the configuration it loaded before and holds every step except notifications; see `runtime configuration reload failed` in the controller log"
	at := time.Now().Add(-7 * time.Minute).UTC().Format(time.RFC3339)
	for name, tc := range map[string]struct {
		body                         string
		files, pauseSet, unpublished bool
	}{
		"failing":   {`{"source_digest":"loaded","reload_failed_at":"2026-12-08T09:30:00Z"}`, true, false, false},
		"pause set": {`{"source_digest":"loaded","reload_failed_at":"2026-12-08T09:30:00Z","reload_failure":"pause_set_not_written"}`, false, true, false},
		"unknown":   {`{"source_digest":"loaded","reload_failed_at":"2026-12-08T09:30:00Z","reload_failure":"later"}`, true, false, false},
		"both":      {`{"source_digest":"loaded","reload_failed_at":"2026-12-08T09:30:00Z","published":{"config_digest":"newer","published_at":"` + at + `"}}`, true, false, true},
		"loaded":    {`{"source_digest":"loaded"}`, false, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := runCommand(t, statusServer(t, tc.body).URL, "status")
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(out, line) != tc.files || strings.Contains(out, pauseSetLine) != tc.pauseSet || strings.Contains(out, "is not loaded by the controller") != tc.unpublished {
				t.Fatalf("status output %q, want the files line %v, the pause set line %v and the published line %v", out, tc.files, tc.pauseSet, tc.unpublished)
			}
		})
	}
}
