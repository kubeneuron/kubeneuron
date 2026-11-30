// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// readinessServer answers the fleet readiness route with body.
func readinessServer(t *testing.T, body string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/readiness" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return server
}

// noGPUsPage is a readiness page with the given nodes with no GPUs detected,
// after two nodes that are assessed.
func noGPUsPage(nodes ...string) string {
	const explanation = "no GPUs detected on this node: its agent reports none, and the node advertises no accelerator resources or labels, " +
		"so there is nothing to assess here. If the node has a GPU, check that its driver and device plugin are installed"
	items := []string{
		`{"node":"gpu-a","decision":{"state":"Blocked","reason_codes":["RuntimeNotReady"],"human_summary":"Blocked: RuntimeNotReady"}}`,
		`{"node":"gpu-b","decision":{"state":"Unknown","reason_codes":["EvidenceStale"],"human_summary":"Unknown: EvidenceStale"}}`,
	}
	for _, node := range nodes {
		items = append(items, fmt.Sprintf(`{"node":%q,"decision":{"state":"NotApplicable","reason_codes":["NoAccelerators"],`+
			`"human_summary":"NotApplicable: NoAccelerators — %s","explanation":%q}}`, node, explanation, explanation))
	}
	return `{"items":[` + strings.Join(items, ",") + `]}`
}

// Nodes with no GPUs detected are not in the readiness table: one line at
// the bottom gives their number and names the first ten.
func TestReadinessCommandNamesTheNodesWithNoGPUs(t *testing.T) {
	var twelve []string
	for i := 1; i <= 12; i++ {
		twelve = append(twelve, fmt.Sprintf("cpu-%02d", i))
	}
	got, err := runCommand(t, readinessServer(t, noGPUsPage(twelve...)).URL, "readiness")
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("UPDATE_GOLDEN") != "" {
		if err := os.WriteFile("testdata/readiness-no-gpus.golden", []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile("testdata/readiness-no-gpus.golden")
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Fatalf("unexpected readiness output:\n%s", got)
	}

	for _, tc := range []struct {
		nodes []string
		line  string
	}{
		{nil, ""},
		{[]string{"cpu-01"}, "1 node with no GPUs detected — nothing to assess: cpu-01"},
		{twelve[:3], "3 nodes with no GPUs detected — nothing to assess: cpu-01, cpu-02, cpu-03"},
		{twelve[:10], "10 nodes with no GPUs detected — nothing to assess: " + strings.Join(twelve[:10], ", ")},
	} {
		got, err := runCommand(t, readinessServer(t, noGPUsPage(tc.nodes...)).URL, "readiness")
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
		if last := lines[len(lines)-1]; tc.line != "" && last != tc.line || tc.line == "" && strings.Contains(got, "no GPUs detected") {
			t.Errorf("%d nodes: output ends %q, want %q", len(tc.nodes), last, tc.line)
		}
		if strings.Contains(got, "NotApplicable") {
			t.Errorf("%d nodes: a node with no GPUs detected is in the table:\n%s", len(tc.nodes), got)
		}
	}

	// --json prints the page, every node included.
	got, err = runCommand(t, readinessServer(t, noGPUsPage(twelve...)).URL, "readiness", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var page struct {
		Items []struct {
			Node string `json:"node"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(got), &page); err != nil || len(page.Items) != 14 || page.Items[13].Node != "cpu-12" {
		t.Fatalf("--json = %d items, %v:\n%s", len(page.Items), err, got)
	}
}
