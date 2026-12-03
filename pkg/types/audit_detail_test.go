// SPDX-License-Identifier: Apache-2.0

package types

import "testing"

const rawText = "AccessDenied for arn:aws:iam::000000000000:role/x on 10.0.0.7"

// A record written before the detail parameter is withheld by its kind,
// whatever its result looks like; one of the same kind written since is not.
func TestWithholdDetailsGoesByTheKindOfOldRecords(t *testing.T) {
	step := func(to IncidentState, result string) AuditEntry {
		return AuditEntry{Actor: "system", Action: "drain", FromState: StateExecuting, ToState: to, Result: result}
	}
	for _, tc := range []struct {
		name     string
		entry    AuditEntry
		withheld bool
	}{
		{"a step's output", step(StateEvaluating, "drained n1"), true},
		{"the last step's output", step(StateVerifying, rawText), true},
		{"a step without output", step(StateEvaluating, StepCompleteNote), false},
		{"the last step without output", step(StateVerifying, PlaybookCompleteNote), false},
		{"a simulated step", step(StateEvaluating, DryRunPrefix+" would execute platform.drain on n1"), false},
		{"a failed step", AuditEntry{Actor: "system", Action: "drain", FromState: StateExecuting, ToState: StateExecuting, Result: FailedStepPrefix + "timeout"}, true},
		{"an escalation", AuditEntry{Actor: "system", Action: "escalate", FromState: StateExecuting, ToState: StateEvaluating, Result: "x; escalating a -> b (attempt 1)"}, true},
		{"a retried successor", AuditEntry{Actor: "system", Action: "successor-retrying", Result: "operation o: retrying after: x"}, true},
		{"a replaced successor", AuditEntry{Actor: "system", Action: "successor-" + SuccessorReplaced, Result: "operation o ended replaced: x"}, true},
		{"a capacity refusal", AuditEntry{Actor: "system", Action: "successor-" + SuccessorCapacityDenied, Result: "quota"}, true},
		{"a remove-first not started", AuditEntry{Actor: "system", Action: "remove-first-" + RemoveFirstNotStarted, Result: "operation o ended not-started: x"}, true},
		{"a restart", AuditEntry{Actor: "system", Action: "recover", FromState: StateExecuting, ToState: StateEvaluating, Result: "controller restarted mid-step"}, false},
		{"a requested successor", AuditEntry{Actor: "system", Action: "successor-requested", Result: "operation o: successor requested"}, false},
		{"an operator's step", AuditEntry{Actor: "alice", Action: "drain", FromState: StateExecuting, ToState: StateEvaluating, Result: "approved"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := *WithholdDetails([]*AuditEntry{&tc.entry})[0]
			if withheld := got.Result == AuditDetailsWithheld; withheld != tc.withheld || got.DetailsWithheld != tc.withheld {
				t.Fatalf("result %q, marked %v; want withheld %v", got.Result, got.DetailsWithheld, tc.withheld)
			}
			marked := tc.entry
			marked.Params = map[string]string{AuditDetailParam: ""}
			if got := *WithholdDetails([]*AuditEntry{&marked})[0]; got.Result != tc.entry.Result || got.DetailsWithheld || got.Params != nil {
				t.Fatalf("a record written since: %+v", got)
			}
		})
	}
}

// The detail and the cause leave every record, and the record says so; the
// entries given are not changed.
func TestWithholdDetailsRemovesDetailAndCause(t *testing.T) {
	in := []*AuditEntry{{Action: "quarantine", Result: "own", Params: map[string]string{AuditCauseParam: rawText, "pool": "p"}},
		{Action: "drain", Result: StepCompleteNote, FromState: StateExecuting, ToState: StateEvaluating, Actor: "system", Params: map[string]string{AuditDetailParam: rawText}}}
	out := WithholdDetails(in)
	for i, e := range out {
		if e.Params[AuditCauseParam] != "" || e.Params[AuditDetailParam] != "" || !e.DetailsWithheld || e.Result != in[i].Result {
			t.Fatalf("entry %d: %+v", i, e)
		}
	}
	if out[0].Params["pool"] != "p" || in[0].Params[AuditCauseParam] != rawText || in[1].Params[AuditDetailParam] != rawText {
		t.Fatalf("in %+v out %+v", in, out)
	}
}

func TestWithholdRecordDetails(t *testing.T) {
	inc := &Incident{ID: "i",
		Successor:   &SuccessorRecord{Reason: SuccessorRetryReasonPrefix + rawText},
		RemoveFirst: &RemoveFirstRecord{Reason: RemoveFirstUnavailableNoted + rawText}}
	out := WithholdRecordDetails(inc)
	if out.Successor.Reason != AuditDetailsWithheld || out.RemoveFirst.Reason != AuditDetailsWithheld {
		t.Fatalf("%+v %+v", out.Successor, out.RemoveFirst)
	}
	if inc.Successor.Reason == AuditDetailsWithheld || inc.RemoveFirst.Reason == AuditDetailsWithheld {
		t.Fatal("the incident given was changed")
	}
	own := &Incident{ID: "j", Successor: &SuccessorRecord{Reason: "retrying after a failed step"}}
	if WithholdRecordDetails(own) != own {
		t.Fatal("an own reason was replaced")
	}
}
