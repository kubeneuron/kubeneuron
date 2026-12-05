// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/internal/operations"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// Under the readiness table, a text that several nodes share is printed once
// with its count, a text of one node after its name, and nothing for a
// decision whose summary says no more than its code. The text is the
// decision's explanation; from an earlier controller, which sends it only in
// the summary, it is what the summary says after " — ".
func TestReadinessCommandExplainsTheDecisions(t *testing.T) {
	reset := "the GPUs on this node cannot be reset: the node offers no device reset for them, as on the cloud VMs tested so far. " +
		"KubeNeuron does not run a GPU reset here; diagnostics are not refused for this reason. To repair such a node, use a playbook that replaces it"
	// As in JSON: its quotes are escaped.
	none := `no AcceleratorRuntimeProfile selects this node, so KubeNeuron runs no GPU reset and no DCGM diagnostic on it. ` +
		`Observation and node replacement do not need a profile. ` +
		`To allow those actions, create an AcceleratorRuntimeProfile that selects the node; see \"Allow actions on a GPU node\" in docs/accelerator-runtime-profiles.md`
	two := "more than one AcceleratorRuntimeProfile selects this node, so KubeNeuron applies none. Change their selectors so that only one selects it"
	earlier := `{"items":[
 {"node":"gpu-a","snapshot":{"profile":{"name":"a10g-reviewed"}},"decision":{"state":"ObservedOnly","reason_codes":["ResetUnavailable"],"human_summary":"ObservedOnly: ResetUnavailable — ` + reset + `"}},
 {"node":"gpu-c","snapshot":{"profile":{"name":"a10g-reviewed"}},"decision":{"state":"ObservedOnly","reason_codes":["ResetUnavailable"],"human_summary":"ObservedOnly: ResetUnavailable — ` + reset + `"}},
 {"node":"gpu-d","snapshot":{"profile":{"name":"h100-reviewed"}},"decision":{"state":"Blocked","reason_codes":["RuntimeNotReady"],"human_summary":"Blocked: RuntimeNotReady — the agent could not confirm the GPU runtime on this node: DCGM does not answer the agent. Check that the driver and DCGM on the node are the ones the node's AcceleratorRuntimeProfile names, then run kubeneuronctl health gpu-d"}},
 {"node":"gpu-e","snapshot":{"profile":{"name":"h100-reviewed"}},"decision":{"state":"Unknown","reason_codes":["EvidenceStale"],"human_summary":"Unknown: EvidenceStale"}},
 {"node":"gpu-f","snapshot":{"profile":{"name":"a10g-reviewed"}},"decision":{"state":"ObservedOnly","reason_codes":["ResetUnavailable"],"human_summary":"ObservedOnly: ResetUnavailable — ` + reset + `"}},
 {"node":"gpu-g","snapshot":{"profile_selection":"none"},"decision":{"state":"ObservedOnly","reason_codes":["ProfileMismatch"],"human_summary":"ObservedOnly: ProfileMismatch — ` + none + `"}},
 {"node":"gpu-h","snapshot":{"profile_selection":"ambiguous"},"decision":{"state":"ObservedOnly","reason_codes":["ProfileMismatch"],"human_summary":"ObservedOnly: ProfileMismatch — ` + two + `"}},
 {"node":"gpu-i","snapshot":{"profile_selection":"none"},"decision":{"state":"ObservedOnly","reason_codes":["ProfileMismatch"],"human_summary":"ObservedOnly: ProfileMismatch — ` + none + `"}},
 {"node":"gpu-j","snapshot":{"profile_selection":"none"},"decision":{"state":"ObservedOnly","reason_codes":["ProfileMismatch"],"human_summary":"ObservedOnly: ProfileMismatch"}}]}`
	for _, tc := range []struct{ name, body string }{
		{"as an earlier controller sends them", earlier},
		{"with the explanation beside the summary", withExplanations(t, earlier, false)},
		{"with the explanation alone", withExplanations(t, earlier, true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/api/v1/readiness" {
					http.NotFound(w, r)
					return
				}
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			got, err := runCommand(t, server.URL, "readiness")
			if err != nil {
				t.Fatal(err)
			}
			if os.Getenv("UPDATE_GOLDEN") != "" && tc.body == earlier {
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
		})
	}
}

// The table and the line under it show the code and the explanation that the
// evaluator gives a node whose runtime profile allows no GPU action on it: a
// node whose agent reports a ready runtime and a GPU it can reset, under a
// profile with no allowed action, as the T4 node seen on AKS.
func TestReadinessCommandExplainsANodeWhoseProfileAllowsNoAction(t *testing.T) {
	now := time.Now().UTC()
	profile := &config.AcceleratorRuntimeProfile{
		Name: "nvidia-t4", NodeSelector: map[string]string{"pool": "t4"}, Vendor: types.AcceleratorVendorNVIDIA,
		ProfileDigest: "sha256:" + strings.Repeat("a", 64), DriverVersion: "550.54.15", RuntimeVersion: "dcgm-4.5",
		ProfileUID: "profile-uid", ProfileGeneration: 1, MaxReportAge: config.Duration(5 * time.Minute),
	}
	snapshot := decision.Snapshot{
		Version: decision.EvaluatorVersion, EvaluatedAt: now, Profile: profile,
		Node: types.Node{Name: "gpu-t4", UID: "uid-t4", Labels: profile.NodeSelector, AgentLastSeen: now.Add(-time.Minute)},
		Report: &types.AgentAcceleratorReport{
			Node: "gpu-t4", NodeUID: "uid-t4", Vendor: types.AcceleratorVendorNVIDIA, ObservedAt: now.Add(-time.Minute),
			ProfileDigest: profile.ProfileDigest, ProfileUID: profile.ProfileUID, ProfileGeneration: profile.ProfileGeneration,
			DriverVersion: profile.DriverVersion, RuntimeVersion: profile.RuntimeVersion,
			TopologySafety: types.AcceleratorTopologyVerifiedUnpartitioned, Readiness: types.AcceleratorReadinessReady,
			Devices: []types.AgentAcceleratorDevice{{ID: "GPU-a", Kind: types.AcceleratorDevicePhysical, Family: types.AcceleratorFamilyGPU}},
			Capabilities: []types.AgentAcceleratorCapability{
				{Action: types.AcceleratorActionVerifyHealth, Scopes: []types.AcceleratorTargetScope{types.AcceleratorScopeNode, types.AcceleratorScopePhysicalDevice}},
				{Action: types.AcceleratorActionResetDevice, Scopes: []types.AcceleratorTargetScope{types.AcceleratorScopePhysicalDevice}},
			},
		},
		Request: decision.Request{Class: decision.ActionObserve},
	}
	body, err := json.Marshal(map[string][]operations.Readiness{
		"items": {{Node: "gpu-t4", Snapshot: snapshot, Decision: decision.Evaluate(snapshot)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/readiness" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	defer server.Close()
	got, err := runCommand(t, server.URL, "readiness")
	if err != nil {
		t.Fatal(err)
	}
	want := "NODE    STATE         PROFILE    REASONS\n" +
		"gpu-t4  ObservedOnly  nvidia-t4  NoActionAllowed\n" +
		"\n" +
		"gpu-t4: the runtime profile nvidia-t4 allows none of the GPU actions that the agent reports on this node, " +
		"so KubeNeuron runs no GPU reset here. To allow a GPU reset, add an entry with action reset-device to spec.allowedActions of the profile; " +
		"see \"Allow actions on a GPU node\" in docs/accelerator-runtime-profiles.md\n"
	if got != want {
		t.Errorf("readiness output:\n%s\nwant:\n%s", got, want)
	}
}

// withExplanations gives each decision in body that says more than its codes
// its explanation, as this controller sends it. alone also cuts the summary
// to the state and codes, so that only the explanation says the rest.
func withExplanations(t *testing.T, body string, alone bool) string {
	t.Helper()
	var response struct {
		Items []struct {
			Node     string          `json:"node"`
			Snapshot json.RawMessage `json:"snapshot,omitempty"`
			Decision map[string]any  `json:"decision"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(body), &response); err != nil {
		t.Fatal(err)
	}
	for _, item := range response.Items {
		summary, _ := item.Decision["human_summary"].(string)
		if head, text, found := strings.Cut(summary, " — "); found {
			item.Decision["explanation"] = text
			if alone {
				item.Decision["human_summary"] = head
			}
		}
	}
	out, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}
