// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/approval"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const withdrawnNotice = "is withdrawn: "

// parkedOnAlert opens an incident with one metric alert and walks it to the
// round only that alert asks for.
func parkedOnAlert(t *testing.T, c *Controller, st *sqlite.Store, run func(string) string) string {
	t.Helper()
	if err := c.ingest(context.Background(), alertSignal(types.ClassECCDBE, "n1")); err != nil {
		t.Fatal(err)
	}
	id := incidentOn(t, st, "n1")
	if got := run(id); !strings.Contains(got, unconfirmedParkText) {
		t.Fatalf("%s, want the round of an unconfirmed alert", got)
	}
	return id
}

func confirmOn(t *testing.T, c *Controller, source types.SignalSource) {
	t.Helper()
	sig := signal(types.ClassECCDBE, "n1", "GPU-n1")
	sig.Source = source
	if err := c.ingest(context.Background(), sig); err != nil {
		t.Fatal(err)
	}
}

// withdrawals counts the round's withdrawal rows and notices.
func withdrawals(t *testing.T, st *sqlite.Store, notifier *recordingNotifier, id string) (rows, notices int) {
	t.Helper()
	trail, err := st.AuditTrail(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range trail {
		if entry.Action == withdrawnAction {
			rows++
		}
	}
	notifier.mu.Lock()
	defer notifier.mu.Unlock()
	for _, ev := range notifier.events {
		if strings.Contains(ev.Message, withdrawnNotice) {
			notices++
		}
	}
	return rows, notices
}

func policyRan(t *testing.T, st *sqlite.Store, id string) bool {
	t.Helper()
	actors, _ := auditActors(t, st, id)
	for _, actor := range actors {
		if actor == policyActor(autoPolicy) {
			return true
		}
	}
	return false
}

// A round asked only because a metric alert alone reported the fault is
// withdrawn once the node confirms it, and the policy decides the step again
// through its whole gate: here it replaces the node without a person, with
// one withdrawal in the trail and one notice.
func TestNodeConfirmationWithdrawsTheAlertRound(t *testing.T) {
	ctx := context.Background()
	for _, source := range []types.SignalSource{types.SourceAgentEvent, types.SourceNodeHealth} {
		t.Run(string(source), func(t *testing.T) {
			c, st, notifier, run := alertFixtureWith(t, types.ClassECCDBE, autoSettings())
			id := parkedOnAlert(t, c, st, run)
			round, err := st.GetIncident(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			confirmOn(t, c, source)
			if got := run(id); got != string(types.StateResolved) {
				t.Fatalf("%s, want RESOLVED", got)
			}
			if !policyRan(t, st, id) {
				t.Fatal("the policy did not run the step")
			}
			decision, err := st.FirstApprovalDecision(ctx, id, round.ApprovalEpoch)
			if err != nil || decision.Decision != types.ApprovalWithdrawn || decision.Actor != "system" {
				t.Fatalf("round decision = %+v, %v; want withdrawn by the system", decision, err)
			}
			if rows, notices := withdrawals(t, st, notifier, id); rows != 1 || notices != 1 {
				t.Fatalf("%d withdrawal rows, %d notices; want 1 and 1", rows, notices)
			}
			if !notifier.hasMessage(confirmer[source] + " confirmed the fault on node n1") {
				t.Fatalf("the notice does not name %s", confirmer[source])
			}
		})
	}
}

// A round asked for another reason stays with the person when the node
// confirms an alert: here the node's profile is not one the policy
// qualifies.
func TestRoundForAnotherReasonStaysWithThePerson(t *testing.T) {
	settings := autoSettings()
	settings.QualifiedProfiles = []string{"another-profile"}
	c, st, notifier, run := alertFixtureWith(t, types.ClassECCDBE, settings)
	if err := c.ingest(context.Background(), alertSignal(types.ClassECCDBE, "n1")); err != nil {
		t.Fatal(err)
	}
	id := incidentOn(t, st, "n1")
	if got := run(id); !strings.Contains(got, "spec.automatic.qualifiedProfiles") {
		t.Fatalf("%s, want a park naming the profile", got)
	}
	confirmOn(t, c, types.SourceAgentEvent)
	if got := run(id); !strings.HasPrefix(got, string(types.StateAwaitingApproval)) {
		t.Fatalf("%s, want the round to wait", got)
	}
	if rows, notices := withdrawals(t, st, notifier, id); rows != 0 || notices != 0 || policyRan(t, st, id) {
		t.Fatalf("withdrawn: %d rows, %d notices, policy ran %v", rows, notices, policyRan(t, st, id))
	}
}

// Only the node's own report withdraws the round: another alert, a repeated
// one, or a manual signal for the same class does not.
func TestOnlyTheNodeWithdrawsTheAlertRound(t *testing.T) {
	for name, sig := range map[string]types.Signal{
		"another alert": alertSignal(types.ClassECCDBE, "n1"),
		"manual": func() types.Signal {
			s := signal(types.ClassECCDBE, "n1", "GPU-n1")
			s.Source = types.SourceManual
			return s
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			c, st, notifier, run := alertFixtureWith(t, types.ClassECCDBE, autoSettings())
			id := parkedOnAlert(t, c, st, run)
			for range 2 {
				if err := c.ingest(context.Background(), sig); err != nil {
					t.Fatal(err)
				}
			}
			if got := run(id); !strings.Contains(got, unconfirmedParkText) {
				t.Fatalf("%s, want the round to wait", got)
			}
			if rows, notices := withdrawals(t, st, notifier, id); rows != 0 || notices != 0 || policyRan(t, st, id) {
				t.Fatalf("withdrawn: %d rows, %d notices, policy ran %v", rows, notices, policyRan(t, st, id))
			}
		})
	}
}

// A person's decision and the withdrawal close the same round: the one
// written first is final, and the other is told the round is decided.
func TestPersonAndConfirmationDecideTheRoundOnce(t *testing.T) {
	ctx := context.Background()
	t.Run("person first", func(t *testing.T) {
		c, st, notifier, run := alertFixtureWith(t, types.ClassECCDBE, autoSettings())
		id := parkedOnAlert(t, c, st, run)
		if err := c.DecideApproval(ctx, id, "bob", "cli", types.ApprovalApproved, 0, "", ""); err != nil {
			t.Fatal(err)
		}
		confirmOn(t, c, types.SourceAgentEvent)
		inc, err := st.GetIncident(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if withdrawal, err := c.withdrawUnconfirmedRound(ctx, inc); err != nil || withdrawal == nil || withdrawal.Decision != types.ApprovalApproved || withdrawal.Actor != "bob" {
			t.Fatalf("withdrawal = %+v, %v; want bob's approval to stand", withdrawal, err)
		}
		run(id)
		if rows, notices := withdrawals(t, st, notifier, id); rows != 0 || notices != 0 {
			t.Fatalf("%d withdrawal rows, %d notices after the person decided", rows, notices)
		}
	})
	t.Run("confirmation first", func(t *testing.T) {
		c, st, _, run := alertFixtureWith(t, types.ClassECCDBE, autoSettings())
		id := parkedOnAlert(t, c, st, run)
		confirmOn(t, c, types.SourceAgentEvent)
		inc, err := st.GetIncident(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if withdrawal, err := c.withdrawUnconfirmedRound(ctx, inc); err != nil || withdrawal == nil || withdrawal.Decision != types.ApprovalWithdrawn {
			t.Fatalf("withdrawal = %+v, %v", withdrawal, err)
		}
		var decided approval.AlreadyDecided
		if err := c.DecideApproval(ctx, id, "bob", "cli", types.ApprovalRejected, 0, "", ""); !errors.As(err, &decided) || decided.Prior.Decision != types.ApprovalWithdrawn {
			t.Fatalf("reject after the withdrawal: %v, want already decided", err)
		}
	})
	t.Run("racing past the check", func(t *testing.T) {
		// Two writers that both found the round undecided: the second
		// written is told the first decided it.
		c, st, _, run := alertFixtureWith(t, types.ClassECCDBE, autoSettings())
		id := parkedOnAlert(t, c, st, run)
		inc, err := st.GetIncident(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		person := &types.Approval{IncidentID: id, Decision: types.ApprovalApproved, Actor: "bob", Channel: "cli", At: inc.StateChangedAt, ParkEpoch: inc.ApprovalEpoch}
		if err := approval.Record(ctx, st, person, nil); err != nil {
			t.Fatal(err)
		}
		withdrawal := &types.Approval{IncidentID: id, Decision: types.ApprovalWithdrawn, Actor: "system", Channel: "system", At: inc.StateChangedAt, ParkEpoch: inc.ApprovalEpoch}
		var decided approval.AlreadyDecided
		if err := approval.Record(ctx, st, withdrawal, nil); !errors.As(err, &decided) || decided.Prior.Actor != "bob" {
			t.Fatalf("second writer: %v, want already decided by bob", err)
		}
	})
}

// A rejected round stays rejected: the node's report afterwards starts
// nothing.
func TestConfirmationAfterARejectStartsNothing(t *testing.T) {
	ctx := context.Background()
	c, st, notifier, run := alertFixtureWith(t, types.ClassECCDBE, autoSettings())
	id := parkedOnAlert(t, c, st, run)
	if err := c.DecideApproval(ctx, id, "bob", "cli", types.ApprovalRejected, 0, "", ""); err != nil {
		t.Fatal(err)
	}
	confirmOn(t, c, types.SourceAgentEvent)
	if got := run(id); got != string(types.StateNeedsHuman) {
		t.Fatalf("%s, want NEEDS_HUMAN", got)
	}
	if rows, notices := withdrawals(t, st, notifier, id); rows != 0 || notices != 0 || policyRan(t, st, id) {
		t.Fatalf("withdrawn: %d rows, %d notices, policy ran %v", rows, notices, policyRan(t, st, id))
	}
}

// A controller that stops after the withdrawal is written, or after its
// notice, finishes it on the next pass with one row and one notice: every
// step reads what the store holds.
func TestWithdrawalFinishesAfterARestart(t *testing.T) {
	ctx := context.Background()
	for _, stop := range []string{"after the decision", "after the notice"} {
		t.Run(stop, func(t *testing.T) {
			c, st, notifier, run := alertFixtureWith(t, types.ClassECCDBE, autoSettings())
			id := parkedOnAlert(t, c, st, run)
			confirmOn(t, c, types.SourceAgentEvent)
			inc, err := st.GetIncident(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			withdrawal, err := c.withdrawUnconfirmedRound(ctx, inc)
			if err != nil || withdrawal == nil {
				t.Fatalf("withdrawal = %+v, %v", withdrawal, err)
			}
			if stop == "after the notice" {
				if err := c.announceWithdrawal(ctx, inc, withdrawal.StepName); err != nil {
					t.Fatal(err)
				}
			}
			if got := run(id); got != string(types.StateResolved) {
				t.Fatalf("%s, want RESOLVED", got)
			}
			if rows, notices := withdrawals(t, st, notifier, id); rows != 1 || notices != 1 {
				t.Fatalf("%d withdrawal rows, %d notices; want 1 and 1", rows, notices)
			}
		})
	}
}

// A withdrawn round whose step the policy holds at a limit waits for the
// limit, not for a person: the request is gone from the incident, approve and
// reject answer that the round was withdrawn, the approval TTL neither
// expires it nor sends the request again, and once the limit clears the
// policy runs the step, with still one withdrawal row and one notice.
func TestWithdrawnRoundWaitsAtALimit(t *testing.T) {
	ctx := context.Background()
	settings := autoSettings()
	settings.MaxConcurrentNodes = 1
	c, st, notifier, run := alertFixtureWith(t, types.ClassECCDBE, settings)
	id := parkedOnAlert(t, c, st, run)

	// Another node the policy is recovering takes the only slot.
	setNodePaused(t, st, "n2", true)
	busy := openOn(t, c, "n2")
	if err := st.AppendAudit(ctx, &types.AuditEntry{
		IncidentID: busy, Time: time.Now(), FromState: types.StateEvaluating, ToState: types.StateExecuting,
		Actor: policyActor(autoPolicy), Action: "cordon", Result: "step-start: platform.cordon",
	}); err != nil {
		t.Fatal(err)
	}
	// The round is withdrawn just before its TTL ends.
	ttl := c.runtimeConfig(ctx).ApprovalTTL
	inc := incidentState(t, st, id)
	inc.StateChangedAt = time.Now().Add(-ttl + 300*time.Millisecond)
	if err := st.UpdateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	notifier.mu.Lock()
	requests := len(notifier.approvals)
	notifier.mu.Unlock()

	confirmOn(t, c, types.SourceAgentEvent)
	passes := func() {
		for range 5 {
			c.reconcile(ctx)
		}
	}
	waiting := func(when string) {
		t.Helper()
		if got := incidentState(t, st, id); got.State != types.StateAwaitingApproval || got.ApprovalEpoch != inc.ApprovalEpoch {
			t.Fatalf("%s: state %s round %d, want the withdrawn round %d to wait", when, got.State, got.ApprovalEpoch, inc.ApprovalEpoch)
		}
		decision, err := st.FirstApprovalDecision(ctx, id, inc.ApprovalEpoch)
		if err != nil || decision.Decision != types.ApprovalWithdrawn {
			t.Fatalf("%s: round decision = %+v, %v", when, decision, err)
		}
		if rows, notices := withdrawals(t, st, notifier, id); rows != 1 || notices != 1 || policyRan(t, st, id) {
			t.Fatalf("%s: %d withdrawal rows, %d notices, policy ran %v; want 1, 1, false", when, rows, notices, policyRan(t, st, id))
		}
		trail, err := st.AuditTrail(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if !auditHas(trail, "recovery-held", "drain held by policy "+autoPolicy+": the policy is already recovering 1 node(s), its limit") {
			t.Fatalf("%s: the trail does not say why the step waits", when)
		}
		if step, _, err := c.PendingApproval(ctx, incidentState(t, st, id), decision.Decision); err == nil {
			t.Fatalf("%s: the incident still shows a request for step %s", when, step)
		}
		for _, decision := range []types.ApprovalDecision{types.ApprovalApproved, types.ApprovalRejected} {
			err := c.DecideApproval(ctx, id, "alice", "cli", decision, inc.ApprovalEpoch, "", "")
			var decided approval.AlreadyDecided
			if !errors.As(err, &decided) || !strings.Contains(err.Error(), "was withdrawn: the fault was confirmed on the node") {
				t.Fatalf("%s: %s = %v, want the withdrawn round named", when, decision, err)
			}
		}
		notifier.mu.Lock()
		defer notifier.mu.Unlock()
		if len(notifier.approvals) != requests {
			t.Fatalf("%s: the request was sent again", when)
		}
		for _, ev := range notifier.events {
			if strings.Contains(ev.Message, "expired") {
				t.Fatalf("%s: %s notice %q", when, ev.Kind, ev.Message)
			}
		}
	}
	passes()
	waiting("at the limit")
	time.Sleep(400 * time.Millisecond)
	passes()
	waiting("after the approval TTL")

	if err := c.ResolveIncident(ctx, busy, "alice", "repaired"); err != nil {
		t.Fatal(err)
	}
	if got := run(id); got != string(types.StateResolved) {
		t.Fatalf("%s, want RESOLVED once the limit clears", got)
	}
	if rows, notices := withdrawals(t, st, notifier, id); rows != 1 || notices != 1 || !policyRan(t, st, id) {
		t.Fatalf("%d withdrawal rows, %d notices, policy ran %v; want 1, 1, true", rows, notices, policyRan(t, st, id))
	}
}

// A person cannot record a withdrawal: the decision is refused and the round
// stays undecided.
func TestAPersonCannotWithdrawARound(t *testing.T) {
	ctx := context.Background()
	c, st, _, run := alertFixtureWith(t, types.ClassECCDBE, autoSettings())
	id := parkedOnAlert(t, c, st, run)
	round := incidentState(t, st, id).ApprovalEpoch
	var invalid approval.InvalidDecision
	if err := c.DecideApproval(ctx, id, "alice", "cli", types.ApprovalWithdrawn, round, "", ""); !errors.As(err, &invalid) {
		t.Fatalf("withdrawal by a person = %v, want it refused", err)
	}
	if err := approval.New(st, time.Hour).Decide(ctx, id, approval.StepIdentity{ParkEpoch: round}, "alice", "cli", types.ApprovalWithdrawn, nil); !errors.As(err, &invalid) {
		t.Fatalf("Decide = %v, want it refused", err)
	}
	if decision, err := st.FirstApprovalDecision(ctx, id, round); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("round decision = %+v, %v; want none", decision, err)
	}
}

// A step the policy held at a limit before its round was parked, and that
// waits at the same limit once the round is withdrawn, says again why it
// waits: the trail has a hold after the withdrawal, which incidents show
// reads.
func TestWithdrawnRoundSaysAgainWhyItWaits(t *testing.T) {
	ctx := context.Background()
	settings := autoSettings()
	settings.MaxConcurrentNodes = 1
	c, st, notifier, run := alertFixtureWith(t, types.ClassECCDBE, settings)
	busyOn := func(node string) string {
		t.Helper()
		setNodePaused(t, st, node, true)
		busy := openOn(t, c, node)
		if err := st.AppendAudit(ctx, &types.AuditEntry{
			IncidentID: busy, Time: time.Now(), FromState: types.StateEvaluating, ToState: types.StateExecuting,
			Actor: policyActor(autoPolicy), Action: "cordon", Result: "step-start: platform.cordon",
		}); err != nil {
			t.Fatal(err)
		}
		return busy
	}
	const held = "drain held by policy " + autoPolicy + ": the policy is already recovering 1 node(s), its limit"
	heldSinceWithdrawal := func(id string) string {
		t.Helper()
		trail, err := st.AuditTrail(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		last := ""
		for _, entry := range trail {
			switch entry.Action {
			case withdrawnAction:
				last = ""
			case "recovery-held":
				last = entry.Result
			}
		}
		return last
	}

	// The step waits at the limit before anything asks a person.
	busy := busyOn("n2")
	if err := c.ingest(ctx, alertSignal(types.ClassECCDBE, "n1")); err != nil {
		t.Fatal(err)
	}
	id := incidentOn(t, st, "n1")
	if got := run(id); strings.HasPrefix(got, string(types.StateAwaitingApproval)) {
		t.Fatalf("%s, want the step held at the limit", got)
	}
	if got := heldSinceWithdrawal(id); got != held {
		t.Fatalf("hold %q, want %q", got, held)
	}

	// The limit clears and the alert alone parks the round.
	if err := c.ResolveIncident(ctx, busy, "alice", "repaired"); err != nil {
		t.Fatal(err)
	}
	if got := run(id); !strings.Contains(got, unconfirmedParkText) {
		t.Fatalf("%s, want the round of an unconfirmed alert", got)
	}

	// The limit is taken again, and the node confirms the fault.
	busyOn("n3")
	confirmOn(t, c, types.SourceAgentEvent)
	for range 5 {
		c.reconcile(ctx)
	}
	if rows, notices := withdrawals(t, st, notifier, id); rows != 1 || notices != 1 || policyRan(t, st, id) {
		t.Fatalf("%d withdrawal rows, %d notices, policy ran %v; want 1, 1, false", rows, notices, policyRan(t, st, id))
	}
	if got := heldSinceWithdrawal(id); got != held {
		t.Fatalf("hold after the withdrawal %q, want %q", got, held)
	}
	// Once, not once a tick.
	for range 5 {
		c.reconcile(ctx)
	}
	trail, err := st.AuditTrail(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	rows := 0
	for _, entry := range trail {
		if entry.Action == "recovery-held" {
			rows++
		}
	}
	if rows != 2 {
		t.Fatalf("%d hold rows, want one before the park and one after the withdrawal", rows)
	}
}
