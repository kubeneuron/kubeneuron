// SPDX-License-Identifier: Apache-2.0

package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

// Under the readiness table, a text that several nodes share is printed once
// with its count, a text of one node after its name, and nothing for a
// decision whose summary says no more than its code.
func TestReadinessCommandExplainsTheDecisions(t *testing.T) {
	reset := "the GPUs on this node cannot be reset: the node offers no device reset for them, as on the cloud VMs tested so far. " +
		"KubeNeuron does not run a GPU reset here; diagnostics are not refused for this reason. To repair such a node, use a playbook that replaces it"
	// As in JSON: its quotes are escaped.
	none := `no AcceleratorRuntimeProfile selects this node, so KubeNeuron runs no GPU reset and no DCGM diagnostic on it. ` +
		`Observation and node replacement do not need a profile. ` +
		`To allow those actions, create an AcceleratorRuntimeProfile that selects the node; see \"DCGM runtime attestation\" in the Operations guide`
	two := "more than one AcceleratorRuntimeProfile selects this node, so KubeNeuron applies none. Change their selectors so that only one selects it"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/readiness" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"items":[
 {"node":"gpu-a","decision":{"state":"ObservedOnly","reason_codes":["ResetUnavailable"],"human_summary":"ObservedOnly: ResetUnavailable — `+reset+`"}},
 {"node":"gpu-c","decision":{"state":"ObservedOnly","reason_codes":["ResetUnavailable"],"human_summary":"ObservedOnly: ResetUnavailable — `+reset+`"}},
 {"node":"gpu-d","decision":{"state":"Blocked","reason_codes":["RuntimeNotReady"],"human_summary":"Blocked: RuntimeNotReady — the agent could not confirm the GPU runtime on this node: DCGM does not answer the agent. Check that the driver and DCGM on the node are the ones the node's AcceleratorRuntimeProfile names, then run kubeneuronctl health gpu-d"}},
 {"node":"gpu-e","decision":{"state":"Unknown","reason_codes":["EvidenceStale"],"human_summary":"Unknown: EvidenceStale"}},
 {"node":"gpu-f","decision":{"state":"ObservedOnly","reason_codes":["ResetUnavailable"],"human_summary":"ObservedOnly: ResetUnavailable — `+reset+`"}},
 {"node":"gpu-g","decision":{"state":"ObservedOnly","reason_codes":["ProfileMismatch"],"human_summary":"ObservedOnly: ProfileMismatch — `+none+`"}},
 {"node":"gpu-h","decision":{"state":"ObservedOnly","reason_codes":["ProfileMismatch"],"human_summary":"ObservedOnly: ProfileMismatch — `+two+`"}},
 {"node":"gpu-i","decision":{"state":"ObservedOnly","reason_codes":["ProfileMismatch"],"human_summary":"ObservedOnly: ProfileMismatch — `+none+`"}},
 {"node":"gpu-j","decision":{"state":"ObservedOnly","reason_codes":["ProfileMismatch"],"human_summary":"ObservedOnly: ProfileMismatch"}}]}`)
	}))
	defer server.Close()
	got, err := runCommand(t, server.URL, "readiness")
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("UPDATE_GOLDEN") != "" {
		if err := os.WriteFile("testdata/readiness.golden", []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile("testdata/readiness.golden")
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Fatalf("unexpected readiness output:\n%s", got)
	}
}
