// SPDX-License-Identifier: Apache-2.0

package main

import (
	"reflect"
	"strings"
	"testing"
)

// The hints on the nodes follow the explanations under the readiness table:
// after its node's name, or once with its code and the number of nodes where
// several nodes share its text. An earlier controller sends no hints.
func TestReadinessCommandPrintsTheHints(t *testing.T) {
	for _, tc := range []struct {
		name, page string
		want       []string
	}{{
		name: "hints",
		page: `{"items":[
 {"node":"gpu-a","decision":{"state":"Eligible","reason_codes":[],"human_summary":"Eligible"},"hints":[{"code":"PersistenceModeOff","text":"persistence mode is off on GPU 0."}]},
 {"node":"gpu-b","decision":{"state":"ObservedOnly","reason_codes":["ProfileMismatch"],"human_summary":"ObservedOnly: ProfileMismatch","explanation":"no profile selects the node"}},
 {"node":"gpu-c","decision":{"state":"Eligible","reason_codes":[],"human_summary":"Eligible"},"hints":[{"code":"PersistenceModeOff","text":"persistence mode is off on GPUs 0 and 1."}]},
 {"node":"gpu-d","decision":{"state":"Eligible","reason_codes":[],"human_summary":"Eligible"},"hints":[{"code":"PersistenceModeOff","text":"persistence mode is off on GPUs 0 and 1."}]}]}`,
		want: []string{
			"NODE   STATE         PROFILE  REASONS",
			"gpu-a  Eligible      -",
			"gpu-b  ObservedOnly  -        ProfileMismatch",
			"gpu-c  Eligible      -",
			"gpu-d  Eligible      -",
			"",
			"gpu-b: no profile selects the node",
			"gpu-a: persistence mode is off on GPU 0.",
			"hint PersistenceModeOff (2 nodes): persistence mode is off on GPUs 0 and 1.",
		},
	}, {
		name: "only a hint",
		page: `{"items":[
 {"node":"gpu-a","decision":{"state":"Eligible","reason_codes":[],"human_summary":"Eligible"},"hints":[{"code":"PersistenceModeOff","text":"persistence mode is off on GPU 0."}]}]}`,
		want: []string{
			"NODE   STATE     PROFILE  REASONS",
			"gpu-a  Eligible  -",
			"",
			"gpu-a: persistence mode is off on GPU 0.",
		},
	}, {
		name: "an earlier controller",
		page: `{"items":[
 {"node":"gpu-a","decision":{"state":"Eligible","reason_codes":[],"human_summary":"Eligible"}}]}`,
		want: []string{
			"NODE   STATE     PROFILE  REASONS",
			"gpu-a  Eligible  -",
		},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			server := readinessServer(t, tc.page)
			got, err := runCommand(t, server.URL, "readiness")
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
			for i := range lines {
				lines[i] = strings.TrimRight(lines[i], " ")
			}
			if !reflect.DeepEqual(lines, tc.want) {
				t.Fatalf("readiness output:\n%s\nwant:\n%s", strings.Join(lines, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}
}
