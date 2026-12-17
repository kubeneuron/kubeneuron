// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"

	"github.com/kubeneuron/kubeneuron/internal/controller"
	"github.com/kubeneuron/kubeneuron/internal/httpapi"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// fleetServer serves the operator API of a controller whose store has the
// given number of nodes, none of which has an agent.
func fleetServer(t *testing.T, nodes int) *httptest.Server {
	t.Helper()
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	for i := range nodes {
		if err := st.UpsertNode(t.Context(), &types.Node{Name: fmt.Sprintf("node-%04d", i), UID: fmt.Sprintf("uid-%04d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	api := httpapi.New(nil)
	api.EnableOperatorAPI(controller.New(st, st, nil, nil, nil, nil, nil, nil, slog.Default()), "test-token")
	server := httptest.NewServer(api.Routes())
	t.Cleanup(server.Close)
	return server
}

// runCommandErr is runCommand that also returns what the command wrote to
// stderr.
func runCommandErr(t *testing.T, server string, args ...string) (string, string, error) {
	t.Helper()
	root := &cobra.Command{Use: "kubeneuronctl", SilenceUsage: true, SilenceErrors: true}
	root.PersistentFlags().String("server", server, "")
	root.PersistentFlags().String("token", "test-token", "")
	root.PersistentFlags().String("token-file", "", "")
	root.AddCommand(cmdReadiness(), cmdCandidates())
	var out, errOut bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetArgs(args)
	err := root.Execute()
	return out.String(), errOut.String(), err
}

// The readiness of a fleet larger than one page of the API is read to its
// end, in the table and in --json.
func TestReadinessReadsEveryPage(t *testing.T) {
	const nodes = 1234
	server := fleetServer(t, nodes)

	out, errOut, err := runCommandErr(t, server.URL, "readiness", "--json")
	if err != nil || errOut != "" {
		t.Fatalf("readiness --json: %v, stderr %q", err, errOut)
	}
	var fleet struct {
		Items []struct {
			Node string `json:"node"`
		} `json:"items"`
		NextCursor       *string `json:"next_cursor"`
		EvaluatorVersion string  `json:"evaluator_version"`
	}
	if err := json.Unmarshal([]byte(out), &fleet); err != nil {
		t.Fatal(err)
	}
	if len(fleet.Items) != nodes || fleet.NextCursor != nil || fleet.EvaluatorVersion == "" {
		t.Fatalf("readiness --json: %d items, next_cursor %v, evaluator_version %q", len(fleet.Items), fleet.NextCursor, fleet.EvaluatorVersion)
	}
	seen := map[string]bool{}
	for _, item := range fleet.Items {
		seen[item.Node] = true
	}
	if len(seen) != nodes {
		t.Fatalf("readiness --json: %d distinct nodes, want %d", len(seen), nodes)
	}

	out, errOut, err = runCommandErr(t, server.URL, "readiness")
	if err != nil || errOut != "" {
		t.Fatalf("readiness: %v, stderr %q", err, errOut)
	}
	if want := fmt.Sprintf("NoHealthyAgent (%d nodes)", nodes); !strings.Contains(out, want) {
		t.Fatalf("readiness: no line %q in\n%s", want, out)
	}
}

// At the ceiling the command shows what it read, says on stderr that more
// remain, keeps the cursor in --json, and succeeds.
func TestReadinessSaysWhenItStopsAtTheCeiling(t *testing.T) {
	ceiling := listCeiling
	listCeiling = 700
	t.Cleanup(func() { listCeiling = ceiling })
	server := fleetServer(t, 1000)
	const notice = "showing the first 700 nodes; more remain, and this command does not list them. Use the filters on the panel's Readiness page to narrow the fleet\n"

	out, errOut, err := runCommandErr(t, server.URL, "readiness", "--json")
	if err != nil || errOut != notice {
		t.Fatalf("readiness --json: %v, stderr %q", err, errOut)
	}
	var fleet struct {
		Items      []json.RawMessage `json:"items"`
		NextCursor string            `json:"next_cursor"`
	}
	if err := json.Unmarshal([]byte(out), &fleet); err != nil {
		t.Fatal(err)
	}
	if len(fleet.Items) != 700 || fleet.NextCursor == "" {
		t.Fatalf("readiness --json: %d items, next_cursor %q", len(fleet.Items), fleet.NextCursor)
	}

	out, errOut, err = runCommandErr(t, server.URL, "readiness")
	if err != nil || errOut != notice || !strings.Contains(out, "NoHealthyAgent (700 nodes)") {
		t.Fatalf("readiness: %v, stderr %q, out\n%s", err, errOut, out)
	}
}

// A page that does not come fails the command: it prints no part of the
// list as all of it.
func TestReadinessFailsOnAMissingPage(t *testing.T) {
	fleet := fleetServer(t, 1200)
	var pages atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cursor") != "" && pages.Add(1) == 2 {
			http.Error(w, "upstream timed out", http.StatusGatewayTimeout)
			return
		}
		fleet.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	for _, args := range [][]string{{"readiness"}, {"readiness", "--json"}} {
		out, _, err := runCommandErr(t, server.URL, args...)
		if err == nil || out != "" {
			t.Fatalf("%v: error %v, out\n%s", args, err, out)
		}
		pages.Store(0)
	}
}

// The other lists without a cursor flag are read the same way.
func TestCandidatesListReadsEveryPage(t *testing.T) {
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.URL.RawQuery)
		if r.URL.Query().Get("cursor") == "" {
			_, _ = fmt.Fprint(w, `{"items":[{"id":"a"},{"id":"b"}],"next_cursor":"c1"}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"items":[{"id":"c"}]}`)
	}))
	t.Cleanup(server.Close)
	out, errOut, err := runCommandErr(t, server.URL, "candidates", "list")
	if err != nil || errOut != "" {
		t.Fatalf("candidates list: %v, stderr %q", err, errOut)
	}
	var list map[string]any
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		t.Fatal(err)
	}
	if items, _ := list["items"].([]any); len(items) != 3 || list["next_cursor"] != nil {
		t.Fatalf("candidates list: %s", out)
	}
	if want := []string{"limit=500", "cursor=c1&limit=500"}; strings.Join(requests, " ") != strings.Join(want, " ") {
		t.Fatalf("requests %q, want %q", requests, want)
	}
}

// An empty list prints "items": [], as the API sends it, not null.
func TestEmptyListPrintsAnEmptyItemsList(t *testing.T) {
	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"items":[]}`)
	}))
	t.Cleanup(empty.Close)
	for _, tc := range []struct{ args, server string }{
		{"readiness --json", fleetServer(t, 0).URL},
		{"candidates list", empty.URL},
		{"health-check list", empty.URL},
		{"simulate list", empty.URL},
		{"autonomy list", empty.URL},
	} {
		t.Run(tc.args, func(t *testing.T) {
			out, err := executeCLI(tc.server, append([]string{"--token", "test-token"}, strings.Fields(tc.args)...)...)
			if err != nil {
				t.Fatal(err)
			}
			var list map[string]json.RawMessage
			if err := json.Unmarshal([]byte(out), &list); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			if string(list["items"]) != "[]" {
				t.Fatalf("items %s, want []: %s", list["items"], out)
			}
		})
	}
}

func TestExplicitPageLimit(t *testing.T) {
	for _, path := range []string{"audit-events", "runtime-contracts coverage --vendor nvidia", "runtime-qualifications list"} {
		for _, limit := range []string{"", "1", "500", "0", "-1", "501"} {
			t.Run(path+"/"+limit, func(t *testing.T) {
				invalid := limit == "0" || limit == "-1" || limit == "501"
				called := false
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					called = true
					if r.URL.Query().Get("limit") != limit || r.URL.Query().Has("limit") != (limit != "") {
						t.Errorf("query %s for limit %q", r.URL, limit)
					}
					_, _ = fmt.Fprint(w, "{}")
				}))
				defer server.Close()
				args := strings.Fields(path)
				if limit != "" {
					args = append(args, "--limit", limit)
				}
				out, err := executeCLI(server.URL, args...)
				if invalid {
					if err == nil || !strings.Contains(err.Error(), "1-500") || called || out != "" {
						t.Fatalf("called %t, output %q, error %v", called, out, err)
					}
				} else if err != nil || !called {
					t.Fatalf("called %t, error %v", called, err)
				}
			})
		}
	}
}
