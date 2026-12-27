// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// Status prints the controller's line for each kind of hold incidents wait
// in for their cloud provider, before the lost notifications and the
// incident counts. None waiting, or a controller that does not report them,
// adds no line; one that fails to answer leaves the rest of status alone.
func TestStatusSaysWhichIncidentsWaitForTheCloudProvider(t *testing.T) {
	unconfirmed := "2 incidents wait: the cloud provider cannot confirm the node's group (reason code repair-unconfirmed). Incidents: a, b. Recover the node yourself, or close the incident with kubeneuronctl resolve <incident>"
	pool := "1 incident waits: the node pool is being updated or has just changed (reason code pool-update-running). Incident: c. KubeNeuron checks again in about a minute, or later when checks for other incidents come first."
	for name, tc := range map[string]struct {
		code int
		body string
		want string
	}{
		"two kinds": {http.StatusOK,
			`{"holds":[{"codes":["repair-unconfirmed"],"incidents":["a","b"],"line":"` + unconfirmed + `"},{"codes":["pool-update-running"],"incidents":["c"],"line":"` + pool + `"}]}`,
			"automation paused: false\n" + unconfirmed + "\n" + pool + "\nincidents: 0 total\n"},
		"none":             {http.StatusOK, `{"holds":[]}`, "automation paused: false\nincidents: 0 total\n"},
		"older controller": {http.StatusNotFound, "404 page not found", "automation paused: false\nincidents: 0 total\n"},
		"unavailable": {http.StatusServiceUnavailable, "provider holds unavailable",
			"automation paused: false\nincidents waiting for the cloud provider unknown: "},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/version":
					_, _ = io.WriteString(w, `{"version":"v1.0.0"}`)
				case "/api/v1/incidents":
					_, _ = io.WriteString(w, "[]")
				case "/api/v1/pause":
					_, _ = io.WriteString(w, `{"paused":false}`)
				case "/api/v1/provider-holds":
					w.WriteHeader(tc.code)
					_, _ = io.WriteString(w, tc.body)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			out, err := runCommand(t, server.URL, "status")
			if err != nil {
				t.Fatalf("status = %v", err)
			}
			if !strings.Contains(out, tc.want) || !strings.Contains(out, "incidents: 0 total\n") || !strings.Contains(out, "GPU inventory") {
				t.Fatalf("status:\n%s\nwant:\n%s", out, tc.want)
			}
		})
	}
}

// A round withdrawn while the incident waits for its cloud provider says so
// instead of the approve and reject hint, and the reason it waits follows.
func TestShowRoundWithdrawnForTheProvider(t *testing.T) {
	at := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	inc := types.Incident{ID: "inc-held", OpenedAt: at, SignalSeen: 1, Class: types.ClassECCDBE, State: types.StateAwaitingApproval,
		ApprovalEpoch: 1, Playbook: "drain", Target: types.Target{Node: "n1", GPUUUID: "GPU-n1", GPUIndex: -1}}
	reason := "KubeNeuron could not confirm that EKS is not repairing the node's EKS node group: EKS, Auto Scaling or EC2 did not confirm the node's group and state. KubeNeuron checks again in about a minute, or later when checks for other incidents come first."
	audit := []types.AuditEntry{
		{Time: at, FromState: types.StateEvaluating, ToState: types.StateAwaitingApproval, Actor: "system", Action: "cordon", Result: "step requires human approval"},
		{Time: at.Add(time.Minute), FromState: types.StateAwaitingApproval, ToState: types.StateAwaitingApproval, Actor: "system", Action: "provider-recovery-unavailable",
			Result: reason, Params: map[string]string{"code": "repair-unconfirmed"}},
		{Time: at.Add(time.Minute), FromState: types.StateAwaitingApproval, ToState: types.StateAwaitingApproval, Actor: "system", Action: "approval-withdrawn",
			Result: "The approval request for step cordon is withdrawn: the step cannot run while the incident waits. You do not need to answer it; when the step can run, a new request follows if it still needs approval."},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/incidents/inc-held" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"incident": inc, "audit": audit, "decision": "withdrawn", "decision_channel": types.ApprovalChannelProviderUnavailable})
	}))
	defer server.Close()
	out, err := runCommand(t, server.URL, "incidents", "show", inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"approval:  round 1 withdrawn: the step cannot run while the incident waits for its cloud provider (the reason is below); no decision is needed, and a new request follows when the step can run if it still needs approval\n",
		"recovery:  unavailable [provider] (assessed 2026-11-30T09:01:00Z)\nreason:    " + reason + "\n",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("show:\n%s\nwant:\n%s", out, want)
		}
	}
	if strings.Contains(out, "--round") || strings.Contains(out, "confirmed on the node") {
		t.Fatalf("show asks for a decision:\n%s", out)
	}
}
