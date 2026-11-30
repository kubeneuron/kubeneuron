// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// audit-events prints a kind it does not know, such as the automation pause,
// as it prints any other.
func TestAuditEventsPrintsAKindItDoesNotKnow(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/audit-events" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[{"id":7,"kind":"automation-pause","resource_id":"global","time":"2026-11-30T10:00:00Z",
			"actor":"alice","action":"pause","params":{"reason":"operator"},"hash":"h1"},
			{"id":8,"kind":"a-kind-from-a-later-release","resource_id":"r","time":"2026-11-30T10:01:00Z","actor":"controller","action":"x","hash":"h2"}]}`))
	}))
	defer server.Close()
	root := &cobra.Command{Use: "kubeneuronctl", SilenceUsage: true, SilenceErrors: true}
	root.PersistentFlags().String("server", server.URL, "")
	root.PersistentFlags().String("token", "test-token", "")
	root.PersistentFlags().String("token-file", "", "")
	root.AddCommand(cmdAuditEvents())
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetArgs([]string{"audit-events", "--kind", "automation-pause"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"automation-pause"`, `"alice"`, `"pause"`, `"operator"`, `"a-kind-from-a-later-release"`} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output lacks %s:\n%s", want, out.String())
		}
	}
}
