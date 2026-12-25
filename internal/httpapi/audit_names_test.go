// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/detect"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func TestStepNameInIncidentDetail(t *testing.T) {
	start := &types.AuditEntry{FromState: types.StateEvaluating, ToState: types.StateExecuting, Action: "open", Params: map[string]string{"node_conditions_unavailable": "NodeNotFound"}}
	open := &types.AuditEntry{Action: "open", Params: map[string]string{"node_conditions_unavailable": "from signal"}}
	evaluate := &types.AuditEntry{FromState: types.StateOpen, ToState: types.StateEvaluating, Action: "evaluate", Params: map[string]string{"node_conditions_unavailable": "NodeReadFailed"}}
	if _, reason := latestNodeConditions([]*types.AuditEntry{open, evaluate, start}); reason != "NodeNotFound" {
		t.Errorf("lost conditions: %q", reason)
	}
	if _, reason := latestNodeConditions([]*types.AuditEntry{open}); reason != "" {
		t.Errorf("used signal: %q", reason)
	}
	observe := &types.AuditEntry{Action: "observe-only", Params: map[string]string{detect.AgentStartRefusalParam: "refused"}}
	start.Action = "observe-only"
	if got := recordedStartRefusal([]*types.AuditEntry{observe, start}); got != "refused" {
		t.Errorf("lost refusal: %q", got)
	}
}
