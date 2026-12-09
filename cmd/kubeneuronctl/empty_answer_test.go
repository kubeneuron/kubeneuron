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

// With nothing to list, a command that prints a table prints one line that
// says so instead of a bare header.
func TestEmptyListSaysSo(t *testing.T) {
	noGPUsOnly := `{"items":[` +
		`{"node":"cpu-01","decision":{"state":"NotApplicable","reason_codes":["NoAccelerators"]}},` +
		`{"node":"cpu-02","decision":{"state":"NotApplicable","reason_codes":["NoAccelerators"]}}]}`
	for _, tc := range []struct {
		name, answer, args, want string
	}{
		{"nodes", `[]`, "nodes", "No nodes.\n"},
		{"pools", `{"pools":[]}`, "pools", "No accelerator pools.\n"},
		{"readiness", `{"items":[]}`, "readiness", "No nodes.\n"},
		{"readiness, no node has GPUs", noGPUsOnly, "readiness", "2 nodes with no GPUs detected — nothing to assess: cpu-01, cpu-02\n"},
		{"coverage", `{"items":[],"coverage_version":"v1"}`, "runtime-contracts coverage --vendor nvidia", "No nodes for vendor nvidia.\n"},
		{"coverage, filters", `{"items":[],"coverage_version":"v1"}`, "runtime-contracts coverage --vendor nvidia --tenant team-a --cluster east",
			"No nodes for vendor nvidia in tenant team-a in cluster east.\n"},
		{"coverage, after a cursor", `{"items":[],"coverage_version":"v1"}`, "runtime-contracts coverage --vendor nvidia --cursor c1",
			"No more nodes for vendor nvidia.\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tc.answer))
			}))
			defer server.Close()
			out, err := executeCLI(server.URL, append([]string{"--token", "t"}, strings.Fields(tc.args)...)...)
			if err != nil || out != tc.want {
				t.Fatalf("kubeneuronctl %s: %v, printed %q, want %q", tc.args, err, out, tc.want)
			}
		})
	}
}

// An empty fleet from the controller's own API prints the line too.
func TestEmptyFleetFromTheAPISaysSo(t *testing.T) {
	server := fleetServer(t, 0)
	for _, args := range []string{"nodes", "readiness", "runtime-contracts coverage --vendor nvidia"} {
		out, err := executeCLI(server.URL, append([]string{"--token", "test-token"}, strings.Fields(args)...)...)
		if err != nil || !strings.HasPrefix(out, "No ") || strings.Count(out, "\n") != 1 {
			t.Fatalf("kubeneuronctl %s: %v, printed %q", args, err, out)
		}
	}
}
