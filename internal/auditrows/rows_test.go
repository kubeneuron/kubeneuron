// SPDX-License-Identifier: Apache-2.0

package auditrows_test

import (
	"slices"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/auditrows"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// rowKinds names each method of Row that r satisfies.
func rowKinds(r auditrows.Row) []string {
	var kinds []string
	for _, k := range []struct {
		name string
		is   func(auditrows.Row) bool
	}{
		{"start", auditrows.Row.StartsStep}, {"exit", auditrows.Row.LeavesStep}, {"restart", auditrows.Row.RestartsStep},
		{"hold", auditrows.Row.HoldsStep}, {"escalation", auditrows.Row.Escalates}, {"return", auditrows.Row.ReturnsToQuiesce},
	} {
		if k.is(r) {
			kinds = append(kinds, k.name)
		}
	}
	return kinds
}

func checkRow(t *testing.T, name string, from, to types.IncidentState, action, result string, want ...string) {
	t.Helper()
	if got := rowKinds(auditrows.Row{From: string(from), To: string(to), Action: action, Result: result}); !slices.Equal(got, want) {
		t.Errorf("%s: %v, want %v", name, got, want)
	}
}

// The texts are written out: a change of one would no longer match the rows
// that v1.0.0-rc.1 and v1.0.0-rc.2 wrote.
func TestTheControllersOwnRowsAreRecognised(t *testing.T) {
	const escalated = "step drain failed; escalating soft -> hard (attempt 1)"
	checkRow(t, "restart", types.StateExecuting, types.StateEvaluating, "recover",
		"controller restarted mid-step; re-evaluating (idempotent action IDs)", "exit", "restart")
	checkRow(t, "escalation of a failed step", types.StateExecuting, types.StateEvaluating, "escalate", escalated, "exit", "escalation")
	checkRow(t, "escalation of a recurrence", types.StateVerifying, types.StateEvaluating, "escalate", escalated, "escalation")
	checkRow(t, "escalation from EVALUATING", types.StateEvaluating, types.StateEvaluating, "escalate", escalated, "escalation")
	checkRow(t, "handover", types.StateExecuting, types.StateNeedsHuman, "escalate", "no next playbook", "exit")
	checkRow(t, "return to the quiesce step", types.StateEvaluating, types.StateEvaluating, "quiesce-again", auditrows.QuiesceAgainResult+" (attempt 1)", "return")
}

// A step may have the action of any of those rows as its name.
func TestTheRowsOfAStepAreNotTheControllersOwn(t *testing.T) {
	for _, name := range []string{"drain", "recover", "escalate", "quiesce-again", "recovery-held"} {
		for _, tc := range []struct {
			row      string
			from, to types.IncidentState
			result   string
			want     []string
		}{
			{"start", types.StateEvaluating, types.StateExecuting, "step-start: platform.drain", []string{"start"}},
			{"start after an approval", types.StateAwaitingApproval, types.StateExecuting, "step-start: platform.drain", []string{"start"}},
			{"outcome", types.StateExecuting, types.StateExecuting, "step-outcome: platform.drain", nil},
			{"failure", types.StateExecuting, types.StateExecuting, "FAILED: drain", nil},
			{"checkpoint note", types.StateExecuting, types.StateExecuting, "checkpoint: asked", nil},
			{"end", types.StateExecuting, types.StateEvaluating, types.StepCompleteNote, []string{"exit"}},
			{"end of the playbook", types.StateExecuting, types.StateVerifying, types.PlaybookCompleteNote, []string{"exit"}},
			{"hold", types.StateExecuting, types.StateEvaluating, "cloud recovery unavailable: the pool is updated (attempt 1)", []string{"exit", "hold"}},
			{"request for approval", types.StateEvaluating, types.StateAwaitingApproval, "step requires human approval", nil},
		} {
			checkRow(t, "a step named "+name+", "+tc.row, tc.from, tc.to, name, tc.result, tc.want...)
		}
	}
}
