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
		{"again", auditrows.Row.StartsAgain},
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
	checkRow(t, "return to the first step", types.StateEvaluating, types.StateEvaluating, "start-again", "At least one earlier step was a dry run, and KubeNeuron now runs steps for real; the playbook starts again from its first step (attempt 1)", "again")
	checkRow(t, "return to the first step while a round waits", types.StateAwaitingApproval, types.StateAwaitingApproval, "start-again", auditrows.StartAgainResult+" (attempt 1)", "again")
	checkRow(t, "return to the first step after a recurrence", types.StateVerifying, types.StateEvaluating, "start-again", auditrows.StartAgainResult+" (attempt 1)", "again")
}

// A step may have the action of any of those rows as its name.
func TestTheRowsOfAStepAreNotTheControllersOwn(t *testing.T) {
	for _, name := range []string{"drain", "recover", "escalate", "quiesce-again", "start-again", "recovery-held"} {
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
			{"end in the words of an escalation, no attempt", types.StateExecuting, types.StateEvaluating, "drain failed; escalating soft -> hard", []string{"exit"}},
			{"handover in the words of an escalation", types.StateExecuting, types.StateNeedsHuman, "drain failed; escalating soft -> hard (attempt 1)", []string{"exit"}},
			{"end in the words of a return to quiesce", types.StateExecuting, types.StateEvaluating, auditrows.QuiesceAgainResult + " (attempt 1)", []string{"exit"}},
			{"end in the words of a return to the first step", types.StateExecuting, types.StateEvaluating, auditrows.StartAgainResult + " (attempt 1)", []string{"exit"}},
			{"handover in the words of a hold", types.StateExecuting, types.StateNeedsHuman, "cloud recovery unavailable: the pool is updated (attempt 1)", []string{"exit"}},
		} {
			checkRow(t, "a step named "+name+", "+tc.row, tc.from, tc.to, name, tc.result, tc.want...)
		}
	}
}

// The vote that rejects a step and the row that hands the step over have the
// same parameter. The states tell them apart, also by the name of a step.
func TestRejectionAndItsHandoverAreTwoRows(t *testing.T) {
	const wait = string(types.StateAwaitingApproval)
	for _, actor := range []string{"Pat", "system"} {
		vote := auditrows.Row{From: wait, To: wait, Actor: actor, Action: "approval-rejected", Result: "no",
			Params: map[string]string{"approval_decision": "rejected"}}
		handover := vote
		handover.To = string(types.StateNeedsHuman)
		if !vote.ApprovalVote("rejected") || vote.StepNamed() || vote.AsksForApproval() || !vote.Control("approval-rejected") {
			t.Errorf("the vote of %s is not read as a vote only", actor)
		}
		if handover.ApprovalVote("rejected") || !handover.StepNamed() || handover.Control("approval-rejected") {
			t.Errorf("the hand-over of the step that %s rejected is not read as a step's row only", actor)
		}
	}
}

// A row is a step's own record by its states and by who can write such a row,
// whatever its text says.
func TestStepRecordsAndVotes(t *testing.T) {
	const wait, observing, text = types.StateAwaitingApproval, types.StateObserving, "step-outcome: executing platform.drain"
	conditions := map[string]string{"node_conditions": "{}"}
	round := map[string]string{auditrows.ApprovalRoundParam: "2"}
	yes, no := map[string]string{"approval_decision": "approved"}, map[string]string{"approval_decision": "rejected"}
	settled := map[string]string{"operation": "op-1"}
	for _, tc := range []struct {
		name                       string
		from, to                   types.IncidentState
		actor, action, result      string
		params                     map[string]string
		record, vote, named, asked bool
	}{
		{"start", types.StateEvaluating, types.StateExecuting, "system", "drain", "step-start: platform.drain", nil, true, false, true, false},
		{"start by the person who approved", wait, types.StateExecuting, "Pat", "drain", "step-start: platform.drain", nil, true, false, true, false},
		{"outcome", types.StateExecuting, types.StateExecuting, "system", "drain", text, nil, true, false, true, false},
		{"recovered outcome", types.StateEvaluating, types.StateEvaluating, "system", "drain", text, nil, true, false, true, false},
		{"outcome of a step named like a settlement", types.StateExecuting, types.StateExecuting, "system", auditrows.SettledAction, text, nil, true, false, true, false},
		{"settlement during a step", types.StateExecuting, types.StateExecuting, "Pat", auditrows.SettledAction, text, settled, false, false, false, false},
		{"settlement by a person called system", types.StateEvaluating, types.StateEvaluating, "system", auditrows.SettledAction, text, settled, false, false, false, false},
		{"settlement while a round waits", wait, wait, "Pat", auditrows.SettledAction, "re-parking: wait", settled, false, false, false, false},
		{"vote", wait, wait, "Pat", "approval-approved", text, nil, false, true, false, false},
		{"vote with the words of a request", wait, wait, "Pat", "approval-approved", "re-parking: wait", nil, false, true, false, false},
		{"vote of a person called system", wait, wait, "system", "approval-approved", "re-parking: wait", conditions, false, true, false, false},
		{"vote that names its decision", wait, wait, "Pat", "approval-approved", "re-parking: wait", yes, false, true, false, false},
		{"the same of a person called system", wait, wait, "system", "approval-approved", "re-parking: wait", yes, false, true, false, false},
		{"rejected step named like a vote", wait, types.StateNeedsHuman, "Pat", "approval-approved", "no", no, false, false, true, false},
		{"the same, a person called system", wait, types.StateNeedsHuman, "system", "approval-approved", "no", no, false, false, true, false},
		{"request", types.StateEvaluating, wait, "system", "drain", "step requires human approval", nil, false, false, true, true},
		{"repeated request", wait, wait, "system", "drain", "re-parking: wait", nil, false, false, true, true},
		{"repeated request of a step named like a vote", wait, wait, "system", "approval-approved", "re-parking: wait", nil, false, false, true, true},
		{"the same with its round", wait, wait, "system", "approval-approved", "re-parking: wait", round, false, false, true, true},
		{"rejected step", wait, types.StateNeedsHuman, "Pat", "drain", "no", no, false, false, true, false},
		{"rejected step, no parameter", wait, types.StateNeedsHuman, "Pat", "drain", "no", nil, false, false, true, false},
		{"rejected step, a person called system", wait, types.StateNeedsHuman, "system", "drain", "no", no, false, false, true, false},
		{"rejected step of v1.0.0-rc.1, a person called system", wait, types.StateNeedsHuman, "system", "approval-expired", "approval rejected", nil, false, false, true, false},
		{"the same with the state of the node", wait, types.StateNeedsHuman, "system", "node-not-found", "approval rejected", conditions, false, false, true, false},
		{"the same text while the round waits", wait, wait, "system", "drain", "approval rejected", nil, false, false, false, false},
		{"the same text from another state", observing, types.StateNeedsHuman, "system", "drain", "approval rejected", nil, false, false, false, false},
		{"a longer text of the controller", wait, types.StateNeedsHuman, "system", "approval-expired", "approval rejected: no", nil, false, false, false, false},
		{"hand-over by the controller", wait, types.StateNeedsHuman, "system", "approval-expired", "no decision", nil, false, false, false, false},
		{"controller's note", observing, observing, "system", "evidence", "recorded", nil, false, false, false, false},
		{"move to EVALUATING in the words of an outcome", types.StateVerifying, types.StateEvaluating, "system", "drain", text, nil, false, false, false, false},
		{"request of a step named like a vote, other parameters", types.StateEvaluating, wait, "system", "approval-approved", "re-parking: wait", conditions, false, false, true, true},
		{"start of a step named like a vote by the person who approved", wait, types.StateExecuting, "Pat", "approval-approved", "step-start: platform.drain", nil, true, false, true, false},
		{"repeated request with other parameters", wait, wait, "system", "drain", "re-parking: wait", conditions, false, false, true, true},
		{"vote without a name", wait, wait, "", "approval-approved", "yes", nil, false, false, false, false},
		{"hand-over by a person, no approval asked", observing, types.StateNeedsHuman, "Pat", "drain", "no", nil, false, false, false, false},
		{"the same with a rejection in its parameters", observing, types.StateNeedsHuman, "system", "drain", "no", no, false, false, false, false},
	} {
		row := auditrows.Row{From: string(tc.from), To: string(tc.to), Actor: tc.actor, Action: tc.action, Result: tc.result, Params: tc.params}
		vote := row.ApprovalVote("approved")
		if row.StepRecord() != tc.record || vote != tc.vote || row.StepNamed() != tc.named || row.AsksForApproval() != tc.asked {
			t.Errorf("%s: record %t, vote %t, step name %t, request %t; want %t, %t, %t, %t", tc.name,
				row.StepRecord(), vote, row.StepNamed(), row.AsksForApproval(), tc.record, tc.vote, tc.named, tc.asked)
		}
		if row.Control(tc.action) == tc.named {
			t.Errorf("%s: Control %t next to step name %t", tc.name, row.Control(tc.action), tc.named)
		}
		if row.ApprovalVote("rejected") {
			t.Errorf("%s: counts as a rejection", tc.name)
		}
	}
}

// Only approved and rejected are decisions of a person.
func TestAVoteHasOneOfTwoDecisions(t *testing.T) {
	const wait = string(types.StateAwaitingApproval)
	for _, decision := range []string{"approved", "rejected", "expired", "withdrawn", ""} {
		row := auditrows.Row{From: wait, To: wait, Actor: "Pat", Action: "approval-" + decision}
		if got, want := row.ApprovalVote(decision), decision == "approved" || decision == "rejected"; got != want {
			t.Errorf("%q: vote %t, want %t", decision, got, want)
		}
	}
}

func TestNeedsResultInTheStatesOfAStep(t *testing.T) {
	want := map[types.IncidentState]bool{types.StateExecuting: true, types.StateEvaluating: true, types.StateAwaitingApproval: true}
	for _, from := range types.IncidentStates() {
		for _, to := range types.IncidentStates() {
			row := auditrows.Row{From: string(from), To: string(to)}
			if got := row.NeedsResult(); got != (from == to && want[to]) {
				t.Errorf("%s to %s: %t", from, to, got)
			}
		}
	}
}

func TestHowAStepRan(t *testing.T) {
	const (
		eval   = string(types.StateEvaluating)
		exec   = string(types.StateExecuting)
		verify = string(types.StateVerifying)
		wait   = string(types.StateAwaitingApproval)
	)
	if auditrows.SimulatedPrefix != types.DryRunPrefix {
		t.Fatalf("a simulated result starts with %q, and the reader looks for %q", types.DryRunPrefix, auditrows.SimulatedPrefix)
	}
	for _, tc := range []struct {
		name     string
		from, to string
		result   string
		want     auditrows.RunMode
	}{
		{"start", eval, exec, "step-start: platform.drain", auditrows.RunNotRecorded},
		{"live outcome", exec, exec, "step-outcome: executing platform.drain", auditrows.RunLive},
		{"simulated outcome", exec, exec, "step-outcome: simulating platform.drain", auditrows.RunSimulated},
		{"outcome not known", exec, exec, "step-outcome: unknown platform.drain", auditrows.RunUnknown},
		{"not started", exec, exec, "step-outcome: not started platform.drain", auditrows.RunNotRecorded},
		{"outcome recovered after a restart", eval, eval, "step-outcome: executing platform.drain", auditrows.RunLive},
		{"start of an earlier release", eval, exec, "executing platform.drain", auditrows.RunLive},
		{"simulated start of an earlier release", wait, exec, "simulating platform.drain", auditrows.RunSimulated},
		{"end of a simulated step", exec, eval, "DRY-RUN: would execute platform.drain on n1", auditrows.RunSimulated},
		{"end of a simulated last step", exec, verify, "DRY-RUN: would execute platform.drain on n1", auditrows.RunSimulated},
		{"end of a step", exec, eval, "step complete", auditrows.RunNotRecorded},
		{"note of a step", exec, exec, "executing on 3 Pods", auditrows.RunNotRecorded},
		{"vote of a person", wait, wait, "step-outcome: executing platform.drain", auditrows.RunNotRecorded},
		{"resolve by a person", exec, string(types.StateResolved), "DRY-RUN: done by hand", auditrows.RunNotRecorded},
	} {
		if got := (auditrows.Row{From: tc.from, To: tc.to, Action: "drain", Result: tc.result}).RunMode(); got != tc.want {
			t.Errorf("%s: mode %d, want %d", tc.name, got, tc.want)
		}
	}
	for mode, real := range map[auditrows.RunMode]bool{
		auditrows.RunNotRecorded: false, auditrows.RunSimulated: false, auditrows.RunLive: true, auditrows.RunUnknown: true,
	} {
		if mode.Real() != real {
			t.Errorf("mode %d: real is %t, want %t", mode, mode.Real(), real)
		}
	}
}

func TestTheRunsOfTheLatestAttempt(t *testing.T) {
	row := func(from, to types.IncidentState, action, result string) auditrows.Row {
		return auditrows.Row{From: string(from), To: string(to), Actor: "system", Action: action, Result: result}
	}
	outcome := func(step, mode string) auditrows.Row {
		return row(types.StateExecuting, types.StateExecuting, step, "step-outcome: "+mode+" platform."+step)
	}
	opened := row("", types.StateOpen, "open", "opened")
	for _, tc := range []struct {
		name      string
		rows      []auditrows.Row
		simulated []string
		real      []string
	}{
		{"nothing ran", []auditrows.Row{opened}, nil, nil},
		{"latest first", []auditrows.Row{opened, outcome("cordon", "simulating"), outcome("drain", "simulating")}, []string{"drain", "cordon"}, nil},
		{"both kinds", []auditrows.Row{opened, outcome("cordon", "executing"), outcome("drain", "simulating")}, []string{"drain"}, []string{"cordon"}},
		{"simulated, then for real", []auditrows.Row{opened, outcome("drain", "simulating"), outcome("drain", "executing")}, nil, []string{"drain"}},
		{"for real, then simulated", []auditrows.Row{opened, outcome("drain", "executing"), outcome("drain", "simulating")}, []string{"drain"}, []string{"drain"}},
		{"simulated, then sent with no known result", []auditrows.Row{opened, outcome("drain", "simulating"), outcome("drain", "unknown")}, nil, []string{"drain"}},
		{"simulated, then not started", []auditrows.Row{opened, outcome("drain", "simulating"), outcome("drain", "not started")}, []string{"drain"}, nil},
		{"admitted for real, then simulated, in an earlier release", []auditrows.Row{
			opened,
			row(types.StateEvaluating, types.StateExecuting, "drain", "executing platform.drain"),
			row(types.StateExecuting, types.StateEvaluating, "drain", "DRY-RUN: would execute platform.drain on n1"),
		}, []string{"drain"}, []string{"drain"}},
		{"an earlier playbook", []auditrows.Row{
			opened, outcome("cordon", "simulating"),
			row(types.StateVerifying, types.StateEvaluating, "escalate", "recurred; escalating soft -> hard (attempt 1)"),
			outcome("drain", "executing"),
		}, nil, []string{"drain"}},
		{"started again", []auditrows.Row{
			opened, outcome("cordon", "simulating"),
			row(types.StateEvaluating, types.StateEvaluating, "start-again", auditrows.StartAgainResult+" (attempt 1)"),
		}, nil, nil},
		{"returned to the quiesce step", []auditrows.Row{
			opened, outcome("cordon", "simulating"),
			row(types.StateEvaluating, types.StateEvaluating, "quiesce-again", auditrows.QuiesceAgainResult+" (attempt 1)"),
		}, []string{"cordon"}, nil},
	} {
		got := auditrows.AttemptRuns(tc.rows)
		if !slices.Equal(got.Simulated, tc.simulated) || !slices.Equal(got.Real, tc.real) {
			t.Errorf("%s: simulated %v, real %v; want %v, %v", tc.name, got.Simulated, got.Real, tc.simulated, tc.real)
		}
	}
}
