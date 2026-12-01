// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/inventory"
)

type inventorySummaryOperator struct {
	*fakeOperator
	summary inventory.Summary
}

func (f *inventorySummaryOperator) InventorySummary(context.Context) (inventory.Summary, error) {
	return f.summary, nil
}

// The inventory summary says its diagnostic, and the nodes outside the agent
// selector, in the words of kubeneuronctl status, and says nothing more
// without them.
func TestInventorySummarySaysItsDiagnostic(t *testing.T) {
	now := time.Now().UTC()
	for name, tc := range map[string]struct {
		summary    inventory.Summary
		text       string
		unselected string
	}{
		"unseen":              {inventory.Summary{ObservedAt: now, LastReportAt: now, ReportingNodes: 3, AdvertisedNodes: 3, NVIDIANodes: 1, Diagnostic: "RuntimeDidNotExposeGPUs"}, "Kubernetes advertises NVIDIA GPUs on 1 node, but the agents see none.", ""},
		"operator permission": {inventory.Summary{ObservedAt: now, Diagnostic: "OperatorPermissionRequired"}, "Node-level actions are set", ""},
		"installation opt-in": {inventory.Summary{ObservedAt: now, Diagnostic: "InstallationOptInRequired"}, "Host tooling is configured", ""},
		"healthy":             {inventory.Summary{ObservedAt: now, LastReportAt: now, ReportingNodes: 1, AdvertisedNodes: 1, GPUs: 8}, "", ""},
		"outside the agent selector": {inventory.Summary{ObservedAt: now, LastReportAt: now, ReportingNodes: 1, AdvertisedNodes: 3, NVIDIANodes: 1, UnselectedNodes: 2, Diagnostic: "RuntimeDidNotExposeGPUs"},
			"Kubernetes advertises NVIDIA GPUs on 1 node, but the agents see none.", "2 nodes with GPUs are outside spec.agent.nodeSelector: no agent runs on them and KubeNeuron does not watch them"},
	} {
		t.Run(name, func(t *testing.T) {
			s := New(&registrationBackend{})
			s.EnableOperatorAPI(&inventorySummaryOperator{fakeOperator: &fakeOperator{}, summary: tc.summary}, "secret")
			rec := httptest.NewRecorder()
			s.Routes().ServeHTTP(rec, operatorRequest(http.MethodGet, "/api/v1/inventory-summary", "secret", ""))
			if rec.Code != http.StatusOK {
				t.Fatalf("GET = %d %s", rec.Code, rec.Body.String())
			}
			var data map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &data); err != nil {
				t.Fatal(err)
			}
			if got := data["diagnosticText"]; got != inventory.DiagnosticText(tc.summary) || len(got) < len(tc.text) || got[:len(tc.text)] != tc.text {
				t.Fatalf("diagnosticText = %q", got)
			}
			if got := data["unselectedText"]; got != tc.unselected {
				t.Fatalf("unselectedText = %q", got)
			}
			if parsed, err := inventory.Parse(data, now); err != nil || parsed != tc.summary {
				t.Fatalf("parsed %+v, %v", parsed, err)
			}
		})
	}
}
