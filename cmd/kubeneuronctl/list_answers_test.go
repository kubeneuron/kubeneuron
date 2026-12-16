// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// What every list command prints for an answer with nothing in it: null, an
// object, an array, an empty body, and the empty answer a controller sends.
// A line starting with "error: " is what kubeneuronctl prints to stderr before
// it exits with 1; the other lines are its output when it exits with 0.
// The requests it sends are the same for every answer, up to the request whose
// answer it refuses.
func TestListCommandsOnAnAnswerWithNothingInIt(t *testing.T) {
	answers := [5]string{`null`, `{}`, `[]`, ``}
	// status reads other answers around the list of incidents; any other
	// request is answered with 404, which status prints in its own line.
	others := map[string]string{
		"/api/v1/version": `{"version":"v1"}`,
		"/api/v1/pause":   `{"paused":false}`,
	}
	for _, tc := range []struct {
		args, path string
		// controller is the empty answer a controller sends.
		controller string
		sent       []string
		prints     [5]string
	}{
		{"incidents", "/api/v1/incidents", `[]`, []string{"GET /api/v1/incidents"}, [5]string{
			"No incidents.\n",
			"error: GET /api/v1/incidents: the answer holds no list of incidents; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"No incidents.\n",
			"error: GET /api/v1/incidents: the answer holds no list of incidents; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"No incidents.\n",
		}},
		{"incidents --state open", "/api/v1/incidents", `[]`, []string{"GET /api/v1/incidents?state=OPEN"}, [5]string{
			"No incidents in state OPEN.\n",
			"error: GET /api/v1/incidents: the answer holds no list of incidents; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"No incidents in state OPEN.\n",
			"error: GET /api/v1/incidents: the answer holds no list of incidents; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"No incidents in state OPEN.\n",
		}},
		{"incidents --node n1", "/api/v1/incidents", `[]`, []string{"GET /api/v1/incidents?node=n1"}, [5]string{
			"No incidents for node n1.\n",
			"error: GET /api/v1/incidents: the answer holds no list of incidents; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"No incidents for node n1.\n",
			"error: GET /api/v1/incidents: the answer holds no list of incidents; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"No incidents for node n1.\n",
		}},
		{"incidents --class xid-app", "/api/v1/incidents", `[]`, []string{"GET /api/v1/incidents"}, [5]string{
			"No incidents of class xid-app.\n",
			"error: GET /api/v1/incidents: the answer holds no list of incidents; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"No incidents of class xid-app.\n",
			"error: GET /api/v1/incidents: the answer holds no list of incidents; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"No incidents of class xid-app.\n",
		}},
		{"incidents --kept-machines", "/api/v1/incidents", `[]`, []string{"GET /api/v1/incidents?kept_machines=true", "GET /api/v1/incidents?kept_machines=true&limit=1"}, [5]string{
			"No kept machines.\n",
			"error: GET /api/v1/incidents: the answer holds no list of kept machines; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"No kept machines.\n",
			"error: GET /api/v1/incidents: the answer holds no list of kept machines; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"No kept machines.\n",
		}},
		{"status", "/api/v1/incidents", `[]`, []string{"GET /api/v1/version", "GET /api/v1/pause", "GET /api/v1/incidents", "GET /api/v1/inventory-summary", "GET /api/v1/runtime-config", "GET /api/v1/provider-holds", "GET /api/v1/notification-drops", "GET /api/v1/store-retention"}, [5]string{
			"controller: v1\nautomation paused: false\nincidents: 0 total\nstore retention: not reported (this controller is from a release that does not report it)\nGPU inventory unknown: controller summary unavailable\n",
			"error: GET /api/v1/incidents: the answer holds no list of incidents; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"controller: v1\nautomation paused: false\nincidents: 0 total\nstore retention: not reported (this controller is from a release that does not report it)\nGPU inventory unknown: controller summary unavailable\n",
			"error: GET /api/v1/incidents: the answer holds no list of incidents; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"controller: v1\nautomation paused: false\nincidents: 0 total\nstore retention: not reported (this controller is from a release that does not report it)\nGPU inventory unknown: controller summary unavailable\n",
		}},
		{"nodes", "/api/v1/nodes", `[]`, []string{"GET /api/v1/nodes"}, [5]string{
			"No nodes.\n",
			"error: GET /api/v1/nodes: the answer holds no list of nodes; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"No nodes.\n",
			"error: GET /api/v1/nodes: the answer holds no list of nodes; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"No nodes.\n",
		}},
		{"pools", "/api/v1/pools", `{"pools":[]}`, []string{"GET /api/v1/pools"}, [5]string{
			"No accelerator pools.\n",
			"No accelerator pools.\n",
			"error: GET /api/v1/pools: the answer holds no pool availability; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"error: GET /api/v1/pools: the answer holds no pool availability; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"No accelerator pools.\n",
		}},
		{"pools --json", "/api/v1/pools", `{"pools":[]}`, []string{"GET /api/v1/pools"}, [5]string{
			"{\n  \"pools\": []\n}\n",
			"{\n  \"pools\": []\n}\n",
			"error: GET /api/v1/pools: the answer holds no pool availability; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"error: GET /api/v1/pools: the answer holds no pool availability; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"{\n  \"pools\": []\n}\n",
		}},
		{"health", "/api/v1/accelerator-health", `{"profile_version":"v1","rows":[]}`, []string{"GET /api/v1/accelerator-health"}, [5]string{
			"error: GET /api/v1/accelerator-health: the answer holds no accelerator health; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"error: GET /api/v1/accelerator-health: the answer holds no accelerator health; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"error: GET /api/v1/accelerator-health: the answer holds no accelerator health; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"error: GET /api/v1/accelerator-health: the answer holds no accelerator health; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"No accelerator health read yet.\n",
		}},
		{"health --json", "/api/v1/accelerator-health", `{"profile_version":"v1","rows":[]}`, []string{"GET /api/v1/accelerator-health"}, [5]string{
			"error: GET /api/v1/accelerator-health: the answer holds no accelerator health; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"error: GET /api/v1/accelerator-health: the answer holds no accelerator health; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"error: GET /api/v1/accelerator-health: the answer holds no accelerator health; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"error: GET /api/v1/accelerator-health: the answer holds no accelerator health; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"{\n  \"profile_version\": \"v1\",\n  \"rows\": []\n}\n",
		}},
		{"readiness", "/api/v1/readiness", `{"items":[]}`, []string{"GET /api/v1/readiness?limit=500"}, [5]string{
			"No nodes.\n",
			"No nodes.\n",
			"error: GET /api/v1/readiness: the answer holds no page of nodes; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"error: GET /api/v1/readiness: the answer holds no page of nodes; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"No nodes.\n",
		}},
		{"readiness --json", "/api/v1/readiness", `{"items":[]}`, []string{"GET /api/v1/readiness?limit=500"}, [5]string{
			"{\n  \"items\": []\n}\n",
			"{\n  \"items\": []\n}\n",
			"error: GET /api/v1/readiness: the answer holds no page of nodes; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"error: GET /api/v1/readiness: the answer holds no page of nodes; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"{\n  \"items\": []\n}\n",
		}},
		{"runtime-contracts coverage --vendor nvidia", "/api/v1/runtime-contracts/coverage", `{"items":[],"coverage_version":"v1"}`, []string{"GET /api/v1/runtime-contracts/coverage?vendor=nvidia"}, [5]string{
			"No nodes for vendor nvidia.\n",
			"No nodes for vendor nvidia.\n",
			"error: GET /api/v1/runtime-contracts/coverage: the answer holds no runtime contract coverage; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"error: GET /api/v1/runtime-contracts/coverage: the answer holds no runtime contract coverage; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"No nodes for vendor nvidia.\n",
		}},
		{"candidates list", "/api/v1/candidates", `{"items":[]}`, []string{"GET /api/v1/candidates?limit=500"}, [5]string{
			"{\n  \"items\": []\n}\n",
			"{\n  \"items\": []\n}\n",
			"error: GET /api/v1/candidates: the answer holds no page of candidates; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"error: GET /api/v1/candidates: the answer holds no page of candidates; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"{\n  \"items\": []\n}\n",
		}},
		{"health-check list", "/api/v1/health-checks", `{"items":[]}`, []string{"GET /api/v1/health-checks?limit=500"}, [5]string{
			"{\n  \"items\": []\n}\n",
			"{\n  \"items\": []\n}\n",
			"error: GET /api/v1/health-checks: the answer holds no page of health checks; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"error: GET /api/v1/health-checks: the answer holds no page of health checks; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"{\n  \"items\": []\n}\n",
		}},
		{"simulate list", "/api/v1/simulations", `{"items":[]}`, []string{"GET /api/v1/simulations?limit=500"}, [5]string{
			"{\n  \"items\": []\n}\n",
			"{\n  \"items\": []\n}\n",
			"error: GET /api/v1/simulations: the answer holds no page of simulations; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"error: GET /api/v1/simulations: the answer holds no page of simulations; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"{\n  \"items\": []\n}\n",
		}},
		{"autonomy list", "/api/v1/autonomy/plans", `{"items":[]}`, []string{"GET /api/v1/autonomy/plans?limit=500"}, [5]string{
			"{\n  \"items\": []\n}\n",
			"{\n  \"items\": []\n}\n",
			"error: GET /api/v1/autonomy/plans: the answer holds no page of autonomy plans; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"error: GET /api/v1/autonomy/plans: the answer holds no page of autonomy plans; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered",
			"{\n  \"items\": []\n}\n",
		}},
		{"audit-events", "/api/v1/audit-events", `[]`, []string{"GET /api/v1/audit-events"}, [5]string{
			"null\n",
			"{}\n",
			"[]\n",
			"error: EOF",
			"[]\n",
		}},
		{"runtime-qualifications list", "/api/v1/runtime-contract-qualifications", `[]`, []string{"GET /api/v1/runtime-contract-qualifications"}, [5]string{
			"null\n",
			"{}\n",
			"[]\n",
			"error: EOF",
			"[]\n",
		}},
	} {
		answers[4] = tc.controller
		for i, answer := range answers {
			var sent []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sent = append(sent, r.Method+" "+r.URL.RequestURI())
				switch {
				case r.URL.Path == tc.path && r.URL.Query().Has("kept_machines") && r.URL.Query().Has("limit"):
					// A controller that keeps machines refuses a limit on
					// that list.
					http.Error(w, "kept_machines takes no limit", http.StatusBadRequest)
				case r.URL.Path == tc.path:
					_, _ = w.Write([]byte(answer))
				case others[r.URL.Path] != "":
					_, _ = w.Write([]byte(others[r.URL.Path]))
				default:
					http.NotFound(w, r)
				}
			}))
			stdout, stderr, err := runCLI(server.URL, strings.Fields(tc.args)...)
			server.Close()
			printed, wantSent := stdout, tc.sent
			if err != nil {
				printed = "error: " + err.Error()
				// Nothing is sent after the refused answer.
				refused := slices.IndexFunc(wantSent, func(request string) bool {
					return strings.HasPrefix(request, "GET "+tc.path)
				})
				wantSent = wantSent[:refused+1]
				if stdout != "" {
					t.Errorf("kubeneuronctl %s, answer %q: printed %q before the error", tc.args, answer, stdout)
				}
			}
			if printed != tc.prints[i] || stderr != "" {
				t.Errorf("kubeneuronctl %s, answer %q: printed %q, stderr %q, want %q", tc.args, answer, printed, stderr, tc.prints[i])
			}
			if !slices.Equal(sent, wantSent) {
				t.Errorf("kubeneuronctl %s, answer %q: sent %q, want %q", tc.args, answer, sent, wantSent)
			}
		}
	}
}

// An answer of the right shape whose entry or field has the wrong type keeps
// the decoder's text, which names that entry or field.
func TestListAnswerWithAWrongEntryKeepsTheDecoderText(t *testing.T) {
	for _, tc := range []struct{ args, answer, field string }{
		{"incidents", `[1]`, "0"},
		{"nodes", `[{"name":1}]`, "0.name"},
		{"pools", `{"pools":{}}`, "pools"},
		{"readiness", `{"items":{}}`, "items"},
		{"runtime-contracts coverage --vendor nvidia", `{"items":1}`, "items"},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(tc.answer))
		}))
		_, _, err := runCLI(server.URL, strings.Fields(tc.args)...)
		server.Close()
		if err == nil || strings.Contains(err.Error(), "the answer holds no") ||
			!strings.Contains(err.Error(), "json: cannot unmarshal ") || !strings.Contains(err.Error(), tc.field) {
			t.Errorf("kubeneuronctl %s, answer %s: error %v, want the decoder's text for %s", tc.args, tc.answer, err, tc.field)
		}
	}
}

// A null entry in a list answer is skipped: the command prints what it prints
// for the same answer without it, where incidents and status ended in a panic
// and the other lists printed a row of zero values.
func TestListCommandsSkipANullEntry(t *testing.T) {
	const incident = `{"id":"inc-1","target":{"node":"n1"},"class":"xid-app","state":"OPEN"}`
	others := map[string]string{
		"/api/v1/version": `{"version":"v1"}`,
		"/api/v1/pause":   `{"paused":false}`,
	}
	for _, tc := range []struct{ args, path, answer string }{
		{"incidents", "/api/v1/incidents", `[null,` + incident + `,null]`},
		{"incidents --class xid-app", "/api/v1/incidents", `[null,` + incident + `,null]`},
		{"status", "/api/v1/incidents", `[null,` + incident + `,null]`},
		{"incidents --kept-machines", "/api/v1/incidents", `[null,{"incident":"inc-1","state":"OPEN","kept_machine":{"node":"n2"}},null]`},
		{"nodes", "/api/v1/nodes", `[null,{"name":"n1"},null]`},
		{"pools", "/api/v1/pools", `{"pools":[null,{"pool":"p1","cloud":"aws"},null]}`},
		{"pools --json", "/api/v1/pools", `{"pools":[null,{"pool":"p1","cloud":"aws"},null]}`},
		{"health", "/api/v1/accelerator-health", `{"profile_version":"v1","rows":[null,{"node":"n1","source":"agent","state":"healthy"},null]}`},
		{"health --json", "/api/v1/accelerator-health", `{"profile_version":"v1","rows":[null,{"node":"n1","source":"agent","state":"healthy"},null]}`},
		{"readiness", "/api/v1/readiness", `{"items":[null,{"node":"n1","decision":{"state":"Ready"}},null]}`},
		{"runtime-contracts coverage --vendor nvidia", "/api/v1/runtime-contracts/coverage", `{"items":[null,{"node_name":"n1","selection":"selected"},null],"coverage_version":"v1"}`},
	} {
		run := func(answer string) (stdout string) {
			t.Helper()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == tc.path:
					_, _ = w.Write([]byte(answer))
				case others[r.URL.Path] != "":
					_, _ = w.Write([]byte(others[r.URL.Path]))
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("kubeneuronctl %s, answer %s: panic: %v", tc.args, answer, r)
				}
			}()
			stdout, stderr, err := runCLI(server.URL, strings.Fields(tc.args)...)
			if err != nil || stderr != "" {
				t.Errorf("kubeneuronctl %s, answer %s: %v, stderr %q", tc.args, answer, err, stderr)
			}
			return stdout
		}
		without := strings.ReplaceAll(strings.ReplaceAll(tc.answer, "null,", ""), ",null", "")
		got, want := run(tc.answer), run(without)
		if got != want || strings.HasPrefix(want, "No ") {
			t.Errorf("kubeneuronctl %s: printed\n%s\nwant what it prints without the null entries:\n%s", tc.args, got, want)
		}
	}
}

// Skipping null entries leaves a null list null: health --json prints an
// answer without rows as it printed it before, not as an empty list.
func TestNullEntrySkipKeepsANullList(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"profile_version":"v1","rows":null}`))
	}))
	defer server.Close()
	stdout, stderr, err := runCLI(server.URL, "health", "--json")
	if want := "{\n  \"profile_version\": \"v1\",\n  \"rows\": null\n}\n"; err != nil || stderr != "" || stdout != want {
		t.Errorf("kubeneuronctl health --json: %v, stderr %q, printed\n%s\nwant\n%s", err, stderr, stdout, want)
	}
}
