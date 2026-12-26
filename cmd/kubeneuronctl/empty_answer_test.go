// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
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
			if err == nil || err.Error() != "GET "+path+": the answer holds no incident; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered" {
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

// runCLI runs the full CLI and returns what it printed and its error.
func runCLI(server string, args ...string) (stdout, stderr string, err error) {
	root := newRootCommand()
	var out, errOut strings.Builder
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetIn(strings.NewReader(""))
	root.SetArgs(append([]string{"--server", server, "--token", "t"}, args...))
	err = root.Execute()
	return out.String(), errOut.String(), err
}

// A command that reads one object refuses an answer that holds none, from a
// proxy or another server in between, with the request it sent and nothing
// printed: an empty body, null, an object without the field every
// controller release sends, and, where the answer is printed as it came,
// anything that is not an object.
func TestSingleObjectCommandsRefuseAnAnswerWithoutTheObject(t *testing.T) {
	file := filepath.Join(t.TempDir(), "in.json")
	if err := os.WriteFile(file, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// The other answers status reads before the first line it prints.
	others := map[string]string{
		"GET /api/v1/version":           `{"version":"v1"}`,
		"GET /api/v1/incidents":         `[]`,
		"GET /api/v1/pause":             `{"paused":false}`,
		"GET /api/v1/inventory-summary": `{"schemaVersion":"1"}`,
	}
	for _, tc := range []struct {
		args, request, what string
		// asItCame: the command prints the answer as it came.
		asItCame bool
	}{
		{"nodes gpus n1", "GET /api/v1/nodes/n1", "node", false},
		{"nodes gpus n1 --json", "GET /api/v1/nodes/n1", "node", false},
		{"nodes topology n1", "GET /api/v1/nodes/n1/topology", "topology", false},
		{"nodes topology n1 --json", "GET /api/v1/nodes/n1/topology", "topology", false},
		{"incidents show inc-1", "GET /api/v1/incidents/inc-1", "incident", false},
		{"incidents impact inc-1", "GET /api/v1/incidents/inc-1/impact-preview", "impact preview", false},
		{"incidents impact inc-1 --round 2 --json", "GET /api/v1/incidents/inc-1/impact-preview?round=2", "impact preview", false},
		{"acknowledge inc-1", "POST /api/v1/incidents/inc-1/acknowledge", "incident", false},
		{"resolve inc-1", "POST /api/v1/incidents/inc-1/resolve", "incident", false},
		{"status", "GET /api/v1/pause", "pause state", false},
		{"status", "GET /api/v1/inventory-summary", "inventory summary", false},
		{"report", "GET /api/v1/report/recovery?window=168h0m0s", "report", false},
		{"report --json", "GET /api/v1/report/recovery?window=168h0m0s", "report", false},
		{"health", "GET /api/v1/accelerator-health", "accelerator health", false},
		{"health n1 --json", "GET /api/v1/accelerator-health?node=n1", "accelerator health", false},
		{"readiness n1", "GET /api/v1/nodes/n1/readiness", "readiness", true},
		{"runtime-contracts coverage n1 --vendor nvidia", "GET /api/v1/nodes/n1/runtime-contract?vendor=nvidia", "runtime contract coverage", true},
		{"candidates upload " + file + " --actor test-actor", "POST /api/v1/candidates", "candidate", true},
		{"candidates show c1", "GET /api/v1/candidates/c1", "candidate", true},
		{"candidates revoke c1 --reason r", "DELETE /api/v1/candidates/c1", "candidate", true},
		{"preview c1", "POST /api/v1/candidates/c1/preview", "preview", false},
		{"health-check n1 --reason r", "POST /api/v1/health-checks", "health check", false},
		{"health-check show r1", "GET /api/v1/health-checks/r1", "health check", false},
		{"health-check cancel r1", "POST /api/v1/health-checks/r1/cancel", "health check", false},
		{"simulate n1 --class xid-app --rationale r", "POST /api/v1/simulations", "simulation", false},
		{"simulate show s1", "GET /api/v1/simulations/s1", "simulation", false},
		{"simulate incident s1 --rationale r", "POST /api/v1/incidents/from-simulation", "incident", true},
		{"autonomy create " + file, "POST /api/v1/autonomy/plans", "plan", false},
		{"autonomy show p1", "GET /api/v1/autonomy/plans/p1", "plan", false},
		{"autonomy rollout p1", "GET /api/v1/autonomy/plans/p1/rollout", "rollout", false},
		{"autonomy attach-simulation p1 s1", "POST /api/v1/autonomy/plans/p1/simulation", "plan", false},
		{"autonomy approve p1 --role r", "POST /api/v1/autonomy/plans/p1/approve", "plan", false},
		{"autonomy pause p1 --reason r", "POST /api/v1/autonomy/plans/p1/pause", "plan", false},
		{"autonomy resume p1 --reason r", "POST /api/v1/autonomy/plans/p1/resume", "plan", false},
		{"autonomy rollback p1 --reason r", "POST /api/v1/autonomy/plans/p1/rollback", "plan", false},
		{"runtime-qualifications create --nodes n1 --vendor nvidia --min-samples 1 --min-duration 1m --expires-at 2030-01-01T00:00:00Z",
			"POST /api/v1/runtime-contract-qualifications", "qualification", true},
		{"runtime-qualifications show q1", "GET /api/v1/runtime-contract-qualifications/q1", "qualification", true},
		{"runtime-qualifications observe q1", "POST /api/v1/runtime-contract-qualifications/q1/observe", "qualification", true},
	} {
		answers := []string{``, `null`, `{}`, `{"other":"x"}`}
		if tc.asItCame {
			answers = append(answers, `[]`, `"text"`, `1`, `[{"id":"x","node":"n1","version":"v1"}]`)
		}
		for _, answer := range answers {
			var requests []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				request := r.Method + " " + r.URL.RequestURI()
				requests = append(requests, request)
				if request == tc.request {
					_, _ = w.Write([]byte(answer))
				} else if other, ok := others[request]; ok {
					_, _ = w.Write([]byte(other))
				} else {
					http.NotFound(w, r)
				}
			}))
			stdout, stderr, err := runCLI(server.URL, strings.Fields(tc.args)...)
			server.Close()
			// The error line names the path without the query.
			said, _, _ := strings.Cut(tc.request, "?")
			want := said + ": the answer holds no " + tc.what + otherServerHint
			if err == nil || err.Error() != want || stdout != "" || stderr != "" {
				t.Errorf("kubeneuronctl %s, answer %q: error %v, want %q; stdout %q, stderr %q", tc.args, answer, err, want, stdout, stderr)
			}
			if len(requests) == 0 || requests[len(requests)-1] != tc.request {
				t.Errorf("kubeneuronctl %s, answer %q: requests %v, want the last one %s", tc.args, answer, requests, tc.request)
			}
		}
	}
}

// A command whose answer has no body, 204 or 202, still succeeds whatever a
// server in between sends with it.
func TestCommandsWithoutAnAnswerBodyStillSucceed(t *testing.T) {
	for _, tc := range []struct {
		args, request string
		code          int
		want          string
	}{
		{"approve inc-1", "POST /api/v1/incidents/inc-1/approve", http.StatusNoContent,
			"approve: inc-1\nApproval recorded. The controller will check the step again before it runs it.\n"},
		{"reject inc-1", "POST /api/v1/incidents/inc-1/reject", http.StatusNoContent,
			"reject: inc-1\nRejection recorded. The controller will stop this repair and hand the incident to the operator.\n"},
		{"remediate n1 --class xid-app", "POST /api/v1/incidents", http.StatusAccepted, "manual signal accepted for n1 (class xid-app)\n"},
		{"pause", "POST /api/v1/pause", http.StatusNoContent, "automation paused\n"},
		{"resume", "DELETE /api/v1/pause", http.StatusNoContent, "automation resumed\n"},
	} {
		for _, answer := range []string{``, `null`, `{}`} {
			var requests []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests = append(requests, r.Method+" "+r.URL.Path)
				if answer == "" {
					w.WriteHeader(tc.code)
					return
				}
				// A 204 cannot carry a body; a server in between that adds
				// one answers 200.
				_, _ = w.Write([]byte(answer))
			}))
			stdout, stderr, err := runCLI(server.URL, strings.Fields(tc.args)...)
			server.Close()
			want := []string{tc.request}
			if tc.args == "approve inc-1" {
				want = []string{"GET /api/v1/incidents/inc-1", tc.request}
			}
			if err != nil || stdout != tc.want || stderr != "" || !slices.Equal(requests, want) {
				t.Errorf("kubeneuronctl %s, answer %q: %v, stdout %q, stderr %q, requests %v", tc.args, answer, err, stdout, stderr, requests)
			}
		}
	}
}

// A good answer to a command that prints the answer as it came prints the
// same bytes as before the check.
func TestAnswerPrintedAsItCameIsUnchanged(t *testing.T) {
	const answer = `{"zeta":1,"id":"x-1","node":"n1","version":"v1","alpha":{"b":[1,2.50,null],"a":"<&>"}}`
	decoded := "{\n  \"alpha\": {\n    \"a\": \"\\u003c\\u0026\\u003e\",\n    \"b\": [\n      1,\n      2.5,\n      null\n    ]\n  },\n" +
		"  \"id\": \"x-1\",\n  \"node\": \"n1\",\n  \"version\": \"v1\",\n  \"zeta\": 1\n}\n"
	raw := "{\n  \"zeta\": 1,\n  \"id\": \"x-1\",\n  \"node\": \"n1\",\n  \"version\": \"v1\",\n  \"alpha\": {\n    \"b\": [\n      1,\n      2.50,\n" +
		"      null\n    ],\n    \"a\": \"\\u003c\\u0026\\u003e\"\n  }\n}\n"
	file := filepath.Join(t.TempDir(), "in.json")
	if err := os.WriteFile(file, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(answer))
	}))
	defer server.Close()
	for _, tc := range []struct{ args, want string }{
		{"readiness n1", decoded},
		{"runtime-contracts coverage n1 --vendor nvidia", decoded},
		{"simulate incident s1 --rationale r", decoded},
		{"runtime-qualifications create --nodes n1 --vendor nvidia --min-samples 1 --min-duration 1m --expires-at 2030-01-01T00:00:00Z", decoded},
		{"runtime-qualifications show q1", decoded},
		{"runtime-qualifications observe q1", decoded},
		{"candidates upload " + file + " --actor test-actor", raw},
		{"candidates show c1", raw},
		{"candidates revoke c1 --reason r", raw},
	} {
		stdout, stderr, err := runCLI(server.URL, strings.Fields(tc.args)...)
		if err != nil || stdout != tc.want || stderr != "" {
			t.Errorf("kubeneuronctl %s: %v, stderr %q, stdout:\n%s\nwant:\n%s", tc.args, err, stderr, stdout, tc.want)
		}
	}
}

// The answers a controller sends with nothing in them yet still print: a
// health view without rows, and an impact preview sent as its record. An
// impact preview sent as its document names the incident instead.
func TestAnswersWithNothingInThemYetStillPrint(t *testing.T) {
	for _, tc := range []struct{ args, answer, want string }{
		{"health", `{"profile_version":"v1","rows":[]}`, "No accelerator health read yet.\n"},
		{"incidents impact inc-1 --json", `{"incident_id":"inc-1","round":2}`, "{\n  \"incident_id\": \"inc-1\",\n  \"round\": 2\n}\n"},
		{"incidents impact inc-1 --json", `{"incident":"inc-1","round":2}`, "{\n  \"incident\": \"inc-1\",\n  \"round\": 2\n}\n"},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(tc.answer))
		}))
		stdout, stderr, err := runCLI(server.URL, strings.Fields(tc.args)...)
		server.Close()
		if err != nil || stdout != tc.want || stderr != "" {
			t.Errorf("kubeneuronctl %s: %v, stderr %q, stdout %q, want %q", tc.args, err, stderr, stdout, tc.want)
		}
	}
}

// status refuses a pause answer whose state is null rather than read it as
// running.
func TestStatusRefusesAPauseAnswerWithoutTheState(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/version":
			_, _ = w.Write([]byte(`{"version":"v1"}`))
		case "/api/v1/incidents":
			_, _ = w.Write([]byte(`[]`))
		case "/api/v1/pause":
			_, _ = w.Write([]byte(`{"paused":null}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	stdout, stderr, err := runCLI(server.URL, "status")
	if err == nil || err.Error() != "GET /api/v1/pause: the answer holds no pause state; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered" || stdout != "" || stderr != "" {
		t.Fatalf("status: %v, stderr %q, stdout:\n%s", err, stderr, stdout)
	}
}

// status says an empty version answer as it says null, and a summary it
// cannot read in its own line, as before. Either pause state is printed.
func TestStatusKeepsItsLinesForAnswersItCannotUse(t *testing.T) {
	for _, paused := range []string{"false", "true"} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/version":
			case "/api/v1/incidents":
				_, _ = w.Write([]byte(`[]`))
			case "/api/v1/pause":
				_, _ = w.Write([]byte(`{"paused":` + paused + `}`))
			case "/api/v1/inventory-summary":
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
			default:
				http.NotFound(w, r)
			}
		}))
		stdout, stderr, err := runCLI(server.URL, "status")
		server.Close()
		if err != nil || stderr != "" || !strings.HasPrefix(stdout, "controller: version not reported\n") ||
			!strings.Contains(stdout, "\nautomation paused: "+paused+"\n") ||
			!strings.HasSuffix(stdout, "GPU inventory unknown: controller summary unavailable\n") {
			t.Errorf("status with paused %s: %v, stderr %q, stdout:\n%s", paused, err, stderr, stdout)
		}
	}
}
