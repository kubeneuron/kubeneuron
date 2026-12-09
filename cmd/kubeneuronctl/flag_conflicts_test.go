// SPDX-License-Identifier: Apache-2.0

package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A flag the command would drop, or a pair of flags that would name the wrong
// GPU, is refused before any request is sent.
func TestFlagsTheCommandWouldNotHonourAreRefused(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
	}))
	defer server.Close()
	plan := filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(plan, []byte(`{"actor":"alice"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"remediate", "n1", "--class", "ecc-dbe", "--gpu", "3"}, "--gpu needs --gpu-uuid: pass the UUID of the GPU, with or without its index, or neither for the whole node"},
		{[]string{"remediate", "n1", "--class", "ecc-dbe", "--gpu", "-5"}, "--gpu needs --gpu-uuid: pass the UUID of the GPU, with or without its index, or neither for the whole node"},
		{[]string{"remediate", "n1", "--class", "ecc-dbe", "--gpu-uuid", "GPU-3", "--gpu", "-5"}, "--gpu must be the index of the GPU that --gpu-uuid names, not -5"},
		{[]string{"runtime-contracts", "coverage", "n1", "--vendor", "nvidia", "--tenant", "t1"}, "--tenant applies to the fleet list only: leave it out when you name a node"},
		{[]string{"runtime-contracts", "coverage", "n1", "--vendor", "nvidia", "--cluster", "c1"}, "--cluster applies to the fleet list only: leave it out when you name a node"},
		{[]string{"runtime-contracts", "coverage", "n1", "--vendor", "nvidia", "--cursor", "x"}, "--cursor applies to the fleet list only: leave it out when you name a node"},
		{[]string{"runtime-contracts", "coverage", "n1", "--vendor", "nvidia", "--limit", "5"}, "--limit applies to the fleet list only: leave it out when you name a node"},
		{[]string{"autonomy", "create", plan, "--actor", "bob"}, `--actor "bob" and the plan's actor "alice" differ: remove one of them`},
		{[]string{"approve", "inc-1", "--round", "-1"}, "--round must be the round number shown by \"incidents show\", not -"},
		{[]string{"reject", "inc-1", "--round", "-1"}, "--round must be the round number shown by \"incidents show\", not -"},
		{[]string{"incidents", "impact", "inc-1", "--round", "-2"}, "--round must be the round number shown by \"incidents show\", not -"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			_, err := executeCLI(server.URL, tc.args...)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %v, want %q", err, tc.want)
			}
		})
	}
}

// The plan's own actor stays when --actor is not given or names the same one,
// and a GPU named by both flags is sent as given.
func TestFlagsThatAgreeAreSent(t *testing.T) {
	var bodies []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := new(strings.Builder)
		_, _ = io.Copy(b, r.Body)
		bodies = append(bodies, r.URL.Path+" "+b.String())
		switch r.URL.Path {
		case "/api/v1/incidents":
			w.WriteHeader(http.StatusAccepted)
		case "/api/v1/autonomy/plans":
			_, _ = w.Write([]byte(`{"id":"plan-1"}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer server.Close()
	plan := filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(plan, []byte(`{"actor":"alice"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"autonomy", "create", plan},
		{"autonomy", "create", plan, "--actor", "alice"},
		{"remediate", "n1", "--class", "ecc-dbe", "--gpu-uuid", "GPU-3", "--gpu", "3", "--actor", "alice"},
	} {
		if _, err := executeCLI(server.URL, args...); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	if len(bodies) != 3 || !strings.Contains(bodies[0], `"actor":"alice"`) || !strings.Contains(bodies[1], `"actor":"alice"`) ||
		!strings.Contains(bodies[2], `"gpu_index":3`) || !strings.Contains(bodies[2], `"gpu_uuid":"GPU-3"`) {
		t.Fatalf("bodies = %q", bodies)
	}
}

// With --gpu-uuid and no --gpu, remediate sends the index that the node's
// agent reported for that UUID, so a controller of an earlier version does
// not take index 0; a UUID the node did not report is refused before sending.
func TestRemediateReadsTheGPUIndexFromTheNode(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		nodeCode int
		reads    int
		sent     string
		wantErr  string
	}{
		{name: "UUID found", args: []string{"--gpu-uuid", "GPU-3"}, nodeCode: http.StatusOK, reads: 1, sent: `"gpu_index":3`},
		{name: "UUID not found", args: []string{"--gpu-uuid", "GPU-9"}, nodeCode: http.StatusOK, reads: 1,
			wantErr: `GPU "GPU-9" is not among the GPUs that the agent of node "n1" reported: take a UUID from "kubeneuronctl nodes gpus n1"`},
		{name: "node read fails", args: []string{"--gpu-uuid", "GPU-3"}, nodeCode: http.StatusServiceUnavailable, reads: 1, wantErr: "503"},
		{name: "index given", args: []string{"--gpu-uuid", "GPU-3", "--gpu", "3"}, nodeCode: http.StatusOK, sent: `"gpu_index":3`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads, sent := 0, ""
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/nodes/n1":
					reads++
					if tc.nodeCode != http.StatusOK {
						http.Error(w, "node inventory unavailable", tc.nodeCode)
						return
					}
					_, _ = w.Write([]byte(`{"name":"n1","gpus":[{"index":0,"uuid":"GPU-0"},{"index":3,"uuid":"GPU-3"}]}`))
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/incidents":
					b := new(strings.Builder)
					_, _ = io.Copy(b, r.Body)
					sent = b.String()
					w.WriteHeader(http.StatusAccepted)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
				}
			}))
			defer server.Close()
			_, err := executeCLI(server.URL, append([]string{"remediate", "n1", "--class", "ecc-dbe", "--actor", "alice"}, tc.args...)...)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error %v, want %q", err, tc.wantErr)
				}
				if sent != "" {
					t.Fatalf("request sent after a refusal: %s", sent)
				}
			} else if err != nil || !strings.Contains(sent, tc.sent) || !strings.Contains(sent, `"gpu_uuid":"GPU-3"`) {
				t.Fatalf("err %v, sent %q, want %s", err, sent, tc.sent)
			}
			if reads != tc.reads {
				t.Fatalf("node reads = %d, want %d", reads, tc.reads)
			}
		})
	}
}
