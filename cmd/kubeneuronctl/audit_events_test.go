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

// Older controllers ignore the header and can return the whole audit log.
// With an actor filter, print nothing unless the controller confirms it.
func TestAuditEventsActorFilter(t *testing.T) {
	t.Setenv("USER", "local-user")
	const actor = "  Å Lee/ops+50% "
	const escaped = "%C3%85%20Lee%2Fops+50%25"
	const path = "GET /api/v1/audit-events"
	for _, tc := range []struct {
		name                        string
		flags                       []string
		query, header, confirmation string
		wantError                   string
	}{
		{"absent", nil, "", "", "", ""},
		{"blank", []string{"--actor", "  "}, "", "", "", ""},
		{"actor alone", []string{"--actor", actor}, "", escaped, "applied", ""},
		{"next page", []string{"--actor", actor, "--tenant", "team", "--cluster", "east", "--cursor", "c2", "--limit", "7", "--kind", "approval"},
			"?cluster=east&cursor=c2&kind=approval&limit=7&tenant=team", escaped, "applied", ""},
		{"missing confirmation", []string{"--actor", actor}, "", escaped, "", "actor filter"},
		{"wrong confirmation", []string{"--actor", actor}, "", escaped, "ignored", "actor filter"},
		{"write refusal", []string{"--actor", actor}, "", escaped, "", "400 Bad Request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, requests := queryServer(t, func(w http.ResponseWriter, r *http.Request) {
				checkActorHeaders(t, r, "", tc.header)
				if tc.wantError == "400 Bad Request" {
					http.Error(w, "actor is required with the static operator token", http.StatusBadRequest)
					return
				}
				if tc.confirmation != "" {
					w.Header().Set("X-KubeNeuron-Actor-Filter", tc.confirmation)
				}
				_, _ = w.Write([]byte(`{"items":[{"id":7,"action":"pause"}]}`))
			})
			out, err := runRoot(t, append([]string{"--server", server.URL, "--token", "t", "audit-events"}, tc.flags...)...)
			if got := requests(); len(got) != 1 || got[0] != path+tc.query {
				t.Fatalf("requests %q, want one %s", got, path+tc.query)
			}
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) || out != "" {
					t.Fatalf("output %q, error %v, want no output and %q", out, err, tc.wantError)
				}
			} else if err != nil || !strings.Contains(out, "pause") {
				t.Fatalf("output %q, error %v", out, err)
			}
		})
	}
}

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
