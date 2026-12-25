// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"github.com/kubeneuron/kubeneuron/pkg/types"
	"testing"
)

func TestLatestNodeConditions(t *testing.T) {
	trail := []*types.AuditEntry{{Params: map[string]string{"node_conditions": `{"observed_at":"2026-01-01T00:00:00Z","node_uid":"worker"}`}}, {}}
	trail = append(trail, &types.AuditEntry{Action: "open", Params: map[string]string{"node_conditions_unavailable": "untrusted"}})
	if snap, reason := latestNodeConditions(trail); snap == nil || snap.NodeUID != "worker" || reason != "" {
		t.Fatal(snap, reason)
	}
	missing := append(trail, &types.AuditEntry{Params: map[string]string{"node_conditions_unavailable": "NodeNotFound"}})
	if snap, reason := latestNodeConditions(missing); snap != nil || reason != "NodeNotFound" {
		t.Fatalf("deleted node: %+v %q", snap, reason)
	}
	for key, value := range map[string]string{"node_conditions_unavailable": "NodeReadFailed", "node_conditions": "broken"} {
		next := append(trail, &types.AuditEntry{Params: map[string]string{key: value}})
		if snap, reason := latestNodeConditions(next); snap != nil || reason == "" {
			t.Fatal(snap, reason)
		}
	}
}

// The rows of a step have the parameters of the playbook next to what the
// controller read of the node.
func TestStepParametersAreNoNodeConditions(t *testing.T) {
	const node, static = `{"observed_at":"2026-01-01T00:00:00Z","node_uid":"node"}`, `{"observed_at":"2026-01-01T00:00:00Z","node_uid":"static"}`
	read := &types.AuditEntry{FromState: types.StateOpen, ToState: types.StateEvaluating, Actor: "system", Action: "evaluate", Params: map[string]string{"node_conditions": node}}
	step := func(params map[string]string) *types.AuditEntry {
		return &types.AuditEntry{FromState: types.StateEvaluating, ToState: types.StateExecuting, Actor: "system", Action: "drain", Result: "step-start: platform.drain", Params: params}
	}
	ended := step(map[string]string{"node_conditions": static})
	ended.FromState, ended.ToState, ended.Result = types.StateExecuting, types.StateEvaluating, types.StepCompleteNote
	for name, tc := range map[string]struct {
		trail       []*types.AuditEntry
		uid, reason string
	}{
		"nothing else read the node":        {[]*types.AuditEntry{step(map[string]string{"node_conditions": static})}, "", ""},
		"the end of a step, the same":       {[]*types.AuditEntry{ended}, "", ""},
		"a static failure, the same":        {[]*types.AuditEntry{step(map[string]string{"node_conditions_unavailable": "static"})}, "", ""},
		"a static failure next to a read":   {[]*types.AuditEntry{read, step(map[string]string{"node_conditions": node, "node_conditions_unavailable": "static"})}, "node", ""},
		"a failed read next to static ones": {[]*types.AuditEntry{read, step(map[string]string{"node_conditions": static, "node_conditions_unavailable": "NodeReadFailed"})}, "node", ""},
		"a failed read at a step":           {[]*types.AuditEntry{read, step(map[string]string{"node_conditions_unavailable": "NodeReadFailed"})}, "", "NodeReadFailed"},
	} {
		uid := ""
		snap, reason := latestNodeConditions(tc.trail)
		if snap != nil {
			uid = snap.NodeUID
		}
		if uid != tc.uid || reason != tc.reason {
			t.Errorf("%s: node %q, reason %q; want %q, %q", name, uid, reason, tc.uid, tc.reason)
		}
	}
}
