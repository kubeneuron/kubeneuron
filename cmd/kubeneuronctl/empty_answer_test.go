// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// An answer without the incident, from something that is not the controller,
// ends incidents show with an error that names the request, not a panic.
func TestIncidentShowRefusesAnAnswerWithoutTheIncident(t *testing.T) {
	for _, body := range []string{`{}`, `null`, `{"incident":null,"audit":[]}`} {
		for _, details := range []bool{false, true} {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(body))
			}))
			args := []string{"incidents", "show", "inc-1"}
			path := "/api/v1/incidents/inc-1"
			if details {
				args = append(args, "--details")
				path += "/diagnostics"
			}
			out, err := runCommand(t, server.URL, args...)
			server.Close()
			if err == nil || err.Error() != "GET "+path+": the answer holds no incident" {
				t.Fatalf("answer %s, %v: error %v, want the request named; printed:\n%s", body, args, err, out)
			}
			if out != "" {
				t.Fatalf("answer %s, %v: printed %q before the error", body, args, out)
			}
		}
	}
}

// A null entry in the audit trail is skipped; the entries around it print.
func TestIncidentShowSkipsANullAuditEntry(t *testing.T) {
	opened := time.Date(2026, 11, 20, 15, 40, 0, 0, time.UTC)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"incident": types.Incident{ID: "inc-1", State: types.StateObserving, Class: types.ClassXIDApp,
				Target: types.Target{Node: "gpu-node-1"}, Playbook: "observe", OpenedAt: opened},
			"audit": []*types.AuditEntry{nil, {Time: opened, Actor: "controller", Action: "open", Result: "opened"}, nil},
		})
	}))
	defer server.Close()
	out, err := runCommand(t, server.URL, "incidents", "show", "inc-1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "id:        inc-1\n") || !strings.Contains(out, "controller  open    opened") {
		t.Fatalf("incidents show:\n%s", out)
	}
}

// No command panics on an empty answer: every command with and without an
// operand, against a server that answers {}, null, [] or nothing.
func TestNoCommandPanicsOnAnEmptyAnswer(t *testing.T) {
	var leaves []*cobra.Command
	var walk func(*cobra.Command)
	walk = func(c *cobra.Command) {
		if len(c.Commands()) == 0 {
			leaves = append(leaves, c)
		}
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(newRootCommand())
	for _, body := range []string{`{}`, `null`, `[]`, ``} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}))
		for _, leaf := range leaves {
			path := strings.Fields(leaf.CommandPath())[1:]
			// passwd reads a password from the terminal.
			if path[0] == "completion" || path[0] == "help" || path[0] == "passwd" {
				continue
			}
			for _, operands := range [][]string{nil, {"x"}, {"x", "x"}} {
				args := append(append(append([]string{}, path...), operands...), "--server", server.URL, "--token", "t")
				func() {
					defer func() {
						if r := recover(); r != nil {
							t.Errorf("answer %q, kubeneuronctl %s: panic: %v", body, strings.Join(args[:len(args)-4], " "), r)
						}
					}()
					root := newRootCommand()
					root.SetOut(new(strings.Builder))
					root.SetErr(new(strings.Builder))
					root.SetIn(strings.NewReader(""))
					root.SetArgs(args)
					_ = root.Execute()
				}()
			}
		}
		server.Close()
	}
}
