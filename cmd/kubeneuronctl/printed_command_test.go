// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A command the CLI prints for a person to copy reaches the controller this
// invocation reached: it names the --server it was given unless that is the
// default, in which case it is printed as before.
func TestPrintedCommandsNameTheServerTheyWereGiven(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"incident":              types.Incident{ID: "parked", State: types.StateAwaitingApproval, ApprovalEpoch: 3},
			"approval_step":         "drain",
			"impact_preview_digest": "sha256:abc",
		})
	}))
	defer server.Close()
	for _, tc := range []struct {
		name, flagDefault string
		args              []string
		prefix            string
	}{
		{"default server", server.URL, nil, "kubeneuronctl "},
		{"another server", "http://localhost:8080", []string{"--server", server.URL}, "kubeneuronctl --server " + server.URL + " "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runCommand(t, tc.flagDefault, append(tc.args, "incidents", "show", "parked")...)
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{tc.prefix + "approve parked --round 3 --impact-digest sha256:abc\n", tc.prefix + "reject parked --round 3\n"} {
				if !strings.Contains(out, "\n"+want) {
					t.Errorf("output lacks the line %q:\n%s", want, out)
				}
			}
		})
	}

	var seen []impactRequest
	previews := impactServer(t, &seen, true)
	defer previews.Close()
	_, err := runCommand(t, "http://localhost:8080", "--server", previews.URL, "approve", "inc-1", "--actor", "alice", "--round", "2")
	if want := "\n  kubeneuronctl --server " + previews.URL + " approve inc-1 --round 2 --impact-digest sha256:cur"; err == nil || !strings.HasSuffix(err.Error(), want) {
		t.Fatalf("approve without the digest: %v, want it to end with %q", err, want)
	}
}

func TestPrintedCommandServer(t *testing.T) {
	for _, tc := range []struct{ server, want string }{
		{"http://localhost:8080", "kubeneuronctl reject inc-1 --round 2"},
		{"http://127.0.0.1:8080", "kubeneuronctl --server http://127.0.0.1:8080 reject inc-1 --round 2"},
		{"https://kubeneuron.example.com:8443/api-gateway", "kubeneuronctl --server https://kubeneuron.example.com:8443/api-gateway reject inc-1 --round 2"},
		// A shell would expand the brackets, so the address is quoted.
		{"http://[::1]:8080", "kubeneuronctl --server 'http://[::1]:8080' reject inc-1 --round 2"},
		{"https://proxy.example.com/it's?x=1&y=2", `kubeneuronctl --server 'https://proxy.example.com/it'\''s?x=1&y=2' reject inc-1 --round 2`},
		// Credentials in the address are not printed.
		{"https://alice:secret@kubeneuron.example.com", "kubeneuronctl --server https://kubeneuron.example.com reject inc-1 --round 2"},
	} {
		cmd := &cobra.Command{}
		cmd.Flags().String("server", "http://localhost:8080", "")
		if err := cmd.Flags().Set("server", tc.server); err != nil {
			t.Fatal(err)
		}
		if got := printedCommand(cmd, "kubeneuronctl reject inc-1 --round 2"); got != tc.want {
			t.Errorf("server %q: got %q, want %q", tc.server, got, tc.want)
		}
	}
	cmd := &cobra.Command{}
	cmd.Flags().String("server", "http://localhost:8080", "")
	_ = cmd.Flags().Set("server", "http://127.0.0.1:8080")
	if got := printedCommand(cmd, "kubectl -n kube-neuron get pods"); got != "kubectl -n kube-neuron get pods" {
		t.Errorf("another program's command changed: %q", got)
	}
}
