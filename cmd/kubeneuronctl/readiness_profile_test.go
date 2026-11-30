// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// The PROFILE column of the readiness table names the runtime profile that
// selects each node, as the panel's Profile column does, and says "-" where
// no profile selects the node or more than one does. A node with no GPUs
// detected is not a row: it is named under the table. --json prints the
// items as the controller sent them.
func TestReadinessCommandNamesTheProfileOfEachNode(t *testing.T) {
	page := `{"items":[
 {"node":"gpu-a","snapshot":{"profile":{"name":"h100-reviewed","vendor":"nvidia"}},"decision":{"state":"Eligible","reason_codes":[],"human_summary":"Eligible"}},
 {"node":"gpu-b","snapshot":{"profile_selection":"none"},"decision":{"state":"ObservedOnly","reason_codes":["ProfileMismatch"],"human_summary":"ObservedOnly: ProfileMismatch"}},
 {"node":"gpu-c","snapshot":{"profile_selection":"ambiguous"},"decision":{"state":"ObservedOnly","reason_codes":["ProfileMismatch"],"human_summary":"ObservedOnly: ProfileMismatch"}},
 {"node":"gpu-d","snapshot":{"profile":{"name":"t4-reviewed","vendor":"nvidia"},"first_report_due":true},"decision":{"state":"Unknown","reason_codes":["EvidenceStale"],"human_summary":"Unknown: EvidenceStale"}},
 {"node":"cpu-1","snapshot":{"accelerator_presence":"none"},"decision":{"state":"NotApplicable","reason_codes":["NoAccelerators"],"human_summary":"NotApplicable: NoAccelerators"}}]}`
	server := readinessServer(t, page)
	got, err := runCommand(t, server.URL, "readiness")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"NODE   STATE         PROFILE        REASONS",
		"gpu-a  Eligible      h100-reviewed",
		"gpu-b  ObservedOnly  -              ProfileMismatch",
		"gpu-c  ObservedOnly  -              ProfileMismatch",
		"gpu-d  Unknown       t4-reviewed    EvidenceStale",
		"",
		"1 node with no GPUs detected — nothing to assess: cpu-1",
	}
	lines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " ")
	}
	if !reflect.DeepEqual(lines, want) {
		t.Fatalf("readiness output:\n%s\nwant:\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}

	got, err = runCommand(t, server.URL, "readiness", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var sent, printed struct {
		Items []any `json:"items"`
	}
	if err := json.Unmarshal([]byte(page), &sent); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(got), &printed); err != nil {
		t.Fatalf("--json is not JSON: %v\n%s", err, got)
	}
	if !reflect.DeepEqual(printed.Items, sent.Items) {
		t.Fatalf("--json items differ from the controller's:\n%s", got)
	}
}
