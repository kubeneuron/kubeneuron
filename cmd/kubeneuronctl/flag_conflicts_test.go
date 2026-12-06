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
		{[]string{"remediate", "n1", "--class", "ecc-dbe", "--gpu-uuid", "GPU-3"}, "--gpu-uuid and --gpu name one GPU together"},
		{[]string{"remediate", "n1", "--class", "ecc-dbe", "--gpu", "3"}, "--gpu-uuid and --gpu name one GPU together"},
		{[]string{"remediate", "n1", "--class", "ecc-dbe", "--gpu", "-5"}, "--gpu-uuid and --gpu name one GPU together"},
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
