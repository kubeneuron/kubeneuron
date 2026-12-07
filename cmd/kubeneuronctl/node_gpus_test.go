// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

func nodeGPUsServer(t *testing.T, seen *[]topologyRequest, nodes map[string]string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*seen = append(*seen, topologyRequest{method: r.Method, path: r.URL.EscapedPath(), authorization: r.Header.Get("Authorization")})
		body, ok := nodes[strings.TrimPrefix(r.URL.Path, "/api/v1/nodes/")]
		if !ok || r.Method != http.MethodGet {
			http.Error(w, "resource not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
}

var nodeGPUsFixtures = map[string]string{
	"gpu-a": `{"name":"gpu-a","agent_last_seen":"2026-10-21T12:00:00Z","gpus":[` +
		`{"index":1,"uuid":"GPU-bbbb","model":"Model B"},{"index":0,"uuid":"GPU-aaaa"}]}`,
	"cpu-a": `{"name":"cpu-a","agent_last_seen":"2026-10-21T12:00:00Z"}`,
	"new-a": `{"name":"new-a"}`,
}

// TestNodesGPUsCommandListsIndexAndUUID pins the CLI surface: one
// authenticated GET on the node, a table sorted by index with the UUID that
// remediate --gpu-uuid takes, and --json for the bare list.
func TestNodesGPUsCommandListsIndexAndUUID(t *testing.T) {
	var seen []topologyRequest
	server := nodeGPUsServer(t, &seen, nodeGPUsFixtures)
	defer server.Close()

	out, err := runCommand(t, server.URL, "nodes", "gpus", "gpu-a")
	if err != nil {
		t.Fatalf("nodes gpus: %v", err)
	}
	if len(seen) != 1 || seen[0].method != http.MethodGet || seen[0].path != "/api/v1/nodes/gpu-a" || seen[0].authorization != "Bearer test-token" {
		t.Fatalf("requests = %+v, want one authenticated GET on the node", seen)
	}
	if !regexp.MustCompile(`(?s)^INDEX +UUID +MODEL\n0 +GPU-aaaa +-\n1 +GPU-bbbb +Model B\n$`).MatchString(out) {
		t.Errorf("table is not sorted by index with UUID and model:\n%s", out)
	}

	out, err = runCommand(t, server.URL, "nodes", "gpus", "gpu-a", "--json")
	if err != nil {
		t.Fatalf("nodes gpus --json: %v", err)
	}
	var gpus []map[string]any
	if err := json.Unmarshal([]byte(out), &gpus); err != nil {
		t.Fatalf("--json output is not a JSON array: %v\n%s", err, out)
	}
	if len(gpus) != 2 || gpus[0]["uuid"] != "GPU-aaaa" || gpus[0]["index"] != float64(0) || gpus[1]["uuid"] != "GPU-bbbb" {
		t.Errorf("--json = %s, want both GPUs sorted by index", out)
	}
}

// TestNodesGPUsCommandSaysWhyThereAreNone covers a node whose agent reported
// no GPUs, one whose agent never registered, and an unknown node.
func TestNodesGPUsCommandSaysWhyThereAreNone(t *testing.T) {
	var seen []topologyRequest
	server := nodeGPUsServer(t, &seen, nodeGPUsFixtures)
	defer server.Close()

	for node, want := range map[string]string{
		"cpu-a": "node cpu-a: its agent reported no GPUs, so there is no UUID for remediate --gpu-uuid; remediate without it opens an incident for the whole node\n",
		"new-a": "node new-a: its agent has not registered, so no GPUs are known; \"kubeneuronctl nodes\" shows when the agent was last seen\n",
	} {
		out, err := runCommand(t, server.URL, "nodes", "gpus", node)
		if err != nil || out != want {
			t.Errorf("nodes gpus %s = %q, %v; want %q", node, out, err, want)
		}
	}
	out, err := runCommand(t, server.URL, "nodes", "gpus", "cpu-a", "--json")
	if err != nil || strings.TrimSpace(out) != "[]" {
		t.Errorf("nodes gpus cpu-a --json = %q, %v; want []", out, err)
	}
	if _, err := runCommand(t, server.URL, "nodes", "gpus", "missing"); err == nil {
		t.Error("nodes gpus on an unknown node did not fail")
	}
}
