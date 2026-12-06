// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func TestHealthCommand(t *testing.T) {
	var query string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != types.AcceleratorHealthPath || r.Header.Get("Authorization") != "Bearer test-token" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		query = r.URL.RawQuery
		_ = json.NewEncoder(w).Encode(types.AcceleratorHealthView{ProfileVersion: "v1", Truncated: true, Rows: []types.AcceleratorHealthRow{
			{Source: "dra", State: types.HealthRowNotReadThisTerm, Why: "not read since this controller became leader"},
			{Node: "gpu-1", Source: "kubernetes-node", Profile: "nvidia", Rule: "conditions", State: "fault", Reason: "XidCriticalError",
				ReadAt: time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)},
			{Node: "gpu-1", Source: "agent", Rule: "nvidia-kmsg", Class: types.ClassECCDBE, State: "unknown", Reason: "kernel-log-unavailable"},
			{Node: "gpu-1", Source: "agent", Rule: "nvidia-kmsg", Class: types.ClassXIDApp, State: "unknown", Reason: "kernel-log-unavailable"},
			{Node: "gpu-1", Source: "kubernetes-node", Profile: "nvidia", Rule: "conditions", State: "unknown", Why: "the node reports none of the conditions AcceleratedHardwareReady, GPUMissing, NVLinkDown"},
		}})
	}))
	defer server.Close()
	run := func(args ...string) string {
		t.Helper()
		root := &cobra.Command{Use: "kubeneuronctl", SilenceUsage: true, SilenceErrors: true}
		root.PersistentFlags().String("server", server.URL, "")
		root.PersistentFlags().String("token", "test-token", "")
		root.PersistentFlags().String("token-file", "", "")
		root.AddCommand(cmdHealth())
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetArgs(args)
		if err := root.Execute(); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	out := run("health", "--node", "gpu-1")
	if positional := run("health", "gpu-1"); positional != out {
		t.Fatalf("positional health output %q, want %q", positional, out)
	}
	if query != "node=gpu-1" {
		t.Fatalf("query %q", query)
	}
	// Rows that differ only by the class a fault opens must not read as duplicates.
	lines := strings.Split(out, "\n")
	if got := strings.Join(strings.Fields(lines[0])[3:6], " "); got != "RULE CLASS DEVICE" {
		t.Fatalf("header %q", lines[0])
	}
	for i, class := range []types.ProblemClass{types.ClassECCDBE, types.ClassXIDApp} {
		if fields := strings.Fields(lines[3+i]); fields[3] != "nvidia-kmsg" || fields[4] != string(class) {
			t.Fatalf("row %q, want class %s", lines[3+i], class)
		}
	}
	for _, want := range []string{"(all)", "not-read-this-term", "gpu-1", "XidCriticalError", "2026-11-18T12:00:00Z", "Truncated at 5 rows"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in\n%s", want, out)
		}
	}
	checkGolden(t, "health-conditions.golden", []byte(out))
	var view types.AcceleratorHealthView
	if err := json.Unmarshal([]byte(run("health", "--json")), &view); err != nil || len(view.Rows) != 5 || !strings.Contains(view.Rows[4].Why, "GPUMissing") || query != "" {
		t.Fatalf("json %+v %v %q", view, err, query)
	}
}

// A node whose agent found no accelerator is one line after the table, and
// a view of such nodes only has no table.
func TestHealthNodeWithoutAnAccelerator(t *testing.T) {
	none := "the agent found no accelerator on this node, so it reads no accelerator sources here"
	rows := []types.AcceleratorHealthRow{
		{Node: "cpu-1", Source: "agent", State: types.HealthRowNoAccelerator, Why: none},
		{Node: "cpu-2", Source: "agent", State: types.HealthRowNoAccelerator, Why: none},
		{Node: "gpu-1", Source: "agent", Rule: "nvidia-kmsg", Class: types.ClassXIDApp, State: "unknown", Reason: "kernel-log-unavailable",
			Why: `the agent cannot read the kernel log on this node: /dev/kmsg is not readable and the journal is not set up; see "Kernel log from the node's journal" in docs/install.md`},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		view := types.AcceleratorHealthView{ProfileVersion: "v1", Rows: rows}
		if r.URL.Query().Get("node") == "cpu-1" {
			view.Rows = rows[:1]
		}
		_ = json.NewEncoder(w).Encode(view)
	}))
	defer server.Close()
	run := func(args ...string) string {
		t.Helper()
		root := &cobra.Command{Use: "kubeneuronctl", SilenceUsage: true, SilenceErrors: true}
		root.PersistentFlags().String("server", server.URL, "")
		root.PersistentFlags().String("token", "test-token", "")
		root.PersistentFlags().String("token-file", "", "")
		root.AddCommand(cmdHealth())
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetArgs(args)
		if err := root.Execute(); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	checkGolden(t, "health-no-accelerator.golden", []byte(run("health")))
	if got, want := run("health", "--node", "cpu-1"), "cpu-1: "+none+"\n"; got != want {
		t.Fatalf("one node without an accelerator:\n%s\nwant:\n%s", got, want)
	}
	var view types.AcceleratorHealthView
	if err := json.Unmarshal([]byte(run("health", "--json")), &view); err != nil || len(view.Rows) != 3 || view.Rows[0].State != types.HealthRowNoAccelerator {
		t.Fatalf("json %+v %v", view, err)
	}
}

func TestHealthAgentReportGuidance(t *testing.T) {
	for _, tc := range []struct{ reason, why string }{
		{"agent-report-unavailable", "No agent report is available for this node."},
		{"agent-report-stale", "The last agent report for this node was at 2026-11-18T12:00:00Z."},
	} {
		var out bytes.Buffer
		printHealth(&out, types.AcceleratorHealthView{Rows: []types.AcceleratorHealthRow{{Node: "worker", Source: "agent", State: "unknown", Reason: tc.reason, Why: tc.why}}})
		want := "worker: " + tc.why + " Check the agent Pod: kubectl -n <namespace> get pods -o wide --field-selector spec.nodeName=worker\n"
		if out.String() != want {
			t.Fatalf("got %q, want %q", out.String(), want)
		}
	}
}

// A DRA read that failed is one table row in the usual columns, and the JSON
// keeps its reason and time.
func TestHealthDRAReadFailedRow(t *testing.T) {
	failedAt := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(types.AcceleratorHealthView{ProfileVersion: "v1", Rows: []types.AcceleratorHealthRow{
			{Source: "dra", State: "unknown", Reason: "forbidden", ReadAt: failedAt,
				Why: "the ResourceSlices could not be read at 2026-12-05T09:00:00Z; the pending faults of their devices are held"},
		}})
	}))
	defer server.Close()
	run := func(args ...string) string {
		t.Helper()
		root := &cobra.Command{Use: "kubeneuronctl", SilenceUsage: true, SilenceErrors: true}
		root.PersistentFlags().String("server", server.URL, "")
		root.PersistentFlags().String("token", "test-token", "")
		root.PersistentFlags().String("token-file", "", "")
		root.AddCommand(cmdHealth())
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetArgs(args)
		if err := root.Execute(); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	lines := strings.Split(strings.TrimRight(run("health"), "\n"), "\n")
	if len(lines) != 2 || strings.Join(strings.Fields(lines[0]), " ") != "NODE SOURCE PROFILE RULE CLASS DEVICE STATE REASON READ WHY" {
		t.Fatalf("table %q", lines)
	}
	fields := strings.Fields(lines[1])
	if got := strings.Join(fields[:9], " "); got != "(all) dra - - - - unknown forbidden 2026-12-05T09:00:00Z" {
		t.Fatalf("row %q", lines[1])
	}
	var view types.AcceleratorHealthView
	if err := json.Unmarshal([]byte(run("health", "--json")), &view); err != nil || len(view.Rows) != 1 ||
		view.Rows[0].Reason != "forbidden" || !view.Rows[0].ReadAt.Equal(failedAt) {
		t.Fatalf("json %+v %v", view, err)
	}
}
