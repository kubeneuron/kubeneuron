// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/httpapi"
	"github.com/kubeneuron/kubeneuron/internal/storeschema"
)

// While the leader's workflow database has lost its schema, status prints
// what the controller holds in memory and then the controller's whole text,
// not a bare 503.
func TestStatusSaysTheWorkflowStoreIsUnusable(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/version":
			_, _ = w.Write([]byte(`{"version":"v1.2.3"}`))
		case "/api/v1/pause":
			_, _ = w.Write([]byte(`{"paused":false}`))
		default:
			w.Header().Set(httpapi.UnavailableHeader, httpapi.UnavailableWorkflowStore)
			http.Error(w, storeschema.APIBody, http.StatusServiceUnavailable)
		}
	}))
	defer server.Close()
	stdout, _, err := runCLI(server.URL, "status")
	if want := storeschema.APIBody + "\ncause: 503 Service Unavailable"; err == nil || err.Error() != want {
		t.Fatalf("status error = %v, want %q", err, want)
	}
	if !strings.Contains(stdout, "v1.2.3") || !strings.Contains(stdout, "automation paused: false\n") {
		t.Fatalf("status stdout:\n%s", stdout)
	}
}
