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
		{"a remove-first left for an operator", AuditEntry{Actor: "system", Action: "remove-first-" + RemoveFirstNeedsOperator, Result: "operation o ended needs-operator: x"}, true},
		// A step may be named like one of the controller's own moves, and an
		// earlier release recorded both alike.
		{"a restart, or a step named recover", AuditEntry{Actor: "system", Action: "recover", FromState: StateExecuting, ToState: StateEvaluating, Result: "controller restarted mid-step"}, true},
		// A step's own parameter of the name earlier releases never wrote.
		{"a step with a parameter named detail", AuditEntry{Actor: "system", Action: "probe", FromState: StateExecuting, ToState: StateEvaluating, Params: map[string]string{"detail": "x"}, Result: rawText}, true},
		{"a policy's recovery hold", AuditEntry{Actor: "system", Action: "recovery-unavailable", Result: "replace: the node's labels cannot be read (" + rawText + ")"}, true},
		{"a provider's recovery hold", AuditEntry{Actor: "system", Action: "provider-recovery-unavailable", Params: map[string]string{"code": "x"}, Result: rawText}, true},
		{"a recovery available again", AuditEntry{Actor: "system", Action: "recovery-available-again", Result: "the policy authorises the step"}, false},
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
			for k, v := range tc.entry.Params {
				marked.Params[k] = v
			}
			got = *WithholdDetails([]*AuditEntry{&marked})[0]
			if got.Result != tc.entry.Result || got.DetailsWithheld || len(got.Params) != len(tc.entry.Params) {
				t.Fatalf("a record written since: %+v", got)
			}
			for k, v := range tc.entry.Params {
				if got.Params[k] != v {
					t.Fatalf("a record written since lost its step's parameter %s: %+v", k, got)
				}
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

// A release before OwnReason could end an operation with the provider's text
// as the reason, whatever the outcome.
func TestWithholdRecordDetailsOfAnEndedSuccessor(t *testing.T) {
	for _, outcome := range []string{SuccessorReplaced, SuccessorReleased, SuccessorNotCreated, SuccessorHandedOver, SuccessorCapacityDenied} {
		old := &Incident{ID: "i", Successor: &SuccessorRecord{Outcome: outcome, Reason: rawText}}
		if got := WithholdRecordDetails(old).Successor.Reason; got != AuditDetailsWithheld {
			t.Errorf("%s: an ordinary reader gets %q", outcome, got)
		}
		if got := DiagnosticRecord(old).Successor.Reason; got != rawText || old.Successor.Reason != rawText {
			t.Errorf("%s: diagnostics get %q, the record has %q", outcome, got, old.Successor.Reason)
		}
		own := &Incident{ID: "i", Successor: &SuccessorRecord{Outcome: outcome, Reason: "no replacement was ready within 20m0s", OwnReason: true}}
		if WithholdRecordDetails(own) != own {
			t.Errorf("%s: an own reason was replaced", outcome)
		}
		none := &Incident{ID: "i", Successor: &SuccessorRecord{Outcome: outcome}}
		if WithholdRecordDetails(none) != none {
			t.Errorf("%s: a record without a reason was changed", outcome)
		}
	}
	settled := &Incident{ID: "i", Successor: &SuccessorRecord{Outcome: SettledByOperator, Reason: "the pool has two nodes"}}
	if WithholdRecordDetails(settled) != settled {
		t.Error("what the operator found was replaced")
	}
}

// So could a remove-first plan. The reason of a plan that runs is a growth
// hold, which every release wrote itself.
func TestWithholdRecordDetailsOfAnEndedRemoveFirstPlan(t *testing.T) {
	for name, tc := range map[string]struct {
		rec      RemoveFirstRecord
		withheld bool
	}{
		"an earlier release's": {RemoveFirstRecord{Outcome: RemoveFirstNeedsOperator, Reason: rawText}, true},
		"this release's":       {RemoveFirstRecord{Outcome: RemoveFirstNeedsOperator, Reason: "the pool did not refill", OwnReason: true}, false},
		"marked but prefixed":  {RemoveFirstRecord{Outcome: RemoveFirstNotStarted, Reason: RemoveFirstUnavailableNoted + rawText, OwnReason: true}, true},
		"settled":              {RemoveFirstRecord{Outcome: SettledByOperator, Reason: "the pool has two nodes"}, false},
		"a growth hold":        {RemoveFirstRecord{Reason: "held"}, false},
		"no reason":            {RemoveFirstRecord{Outcome: RemoveFirstNeedsOperator}, false},
	} {
		inc := &Incident{ID: "i", RemoveFirst: &tc.rec}
		want := tc.rec.Reason
		if tc.withheld {
			want = AuditDetailsWithheld
		}
		if got := WithholdRecordDetails(inc).RemoveFirst.Reason; got != want {
			t.Errorf("%s: an ordinary reader gets %q, want %q", name, got, want)
		}
		if got := DiagnosticRecord(inc).RemoveFirst.Reason; got != tc.rec.Reason {
			t.Errorf("%s: diagnostics get %q", name, got)
		}
	}
}

// Recovery availability read from withheld records says no more than they
// do: an old hold's reason is withheld there too.
func TestRecoveryAvailabilityFromWithheldRecords(t *testing.T) {
	old := []*AuditEntry{{Actor: "system", Action: "recovery-unavailable", Result: "replace: " + rawText}}
	got := RecoveryAvailabilityFromAudit(WithholdDetails(old))
	if got == nil || got.Status != "unavailable" || got.Reason != AuditDetailsWithheld {
		t.Fatalf("old hold: %+v", got)
	}
	since := []*AuditEntry{{Actor: "system", Action: "provider-recovery-unavailable", Params: map[string]string{AuditDetailParam: "", "code": "x"}, Result: "the provider holds the node"}}
	got = RecoveryAvailabilityFromAudit(WithholdDetails(since))
	if got == nil || got.Source != "provider" || got.Reason != "the provider holds the node" {
		t.Fatalf("hold written since: %+v", got)
	}
}
