// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func TestVerificationAfterSwitchToDryRun(t *testing.T) {
	const action = "platform.cordon"
	live := auditStepOutcomeResult(action, false, true)
	unknown := auditStepOutcomeResult(action, false, false)
	dry := auditStepOutcomeResult(action, true, true)
	for _, tc := range []struct {
		name, first            string
		second, stale, another bool
		want                   types.IncidentState
	}{
		{"live", live, false, false, false, types.StateResolved},
		{"unconfirmed", unknown, false, true, false, types.StateNeedsHuman},
		{"legacy start", auditExecutingResult(action), false, true, false, types.StateNeedsHuman},
		{"legacy start before rehearsal", auditExecutingResult(action), true, true, false, types.StateNeedsHuman},
		{"node replaced", live, false, false, true, types.StateSuperseded},
		{"later rehearsal passes", live, true, false, false, types.StateResolved},
		{"later rehearsal lacks a heartbeat", live, true, true, false, types.StateNeedsHuman},
		{"later rehearsal on another node", live, true, false, true, types.StateSuperseded},
		{"rehearsal only", dry, false, true, false, types.StateResolved},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			c, st, p := verifyingOn(t, time.Hour, nil)
			c.mutateRuntimeConfig(func(rc *RuntimeConfig) { rc.SafetyLimits = &safety.Limits{DryRun: true} })
			if !tc.another {
				p.uid = "node-uid-a"
			}
			if tc.stale {
				if err := st.UpsertNode(ctx, &types.Node{Name: "node-a", UID: "node-uid-a"}); err != nil {
					t.Fatal(err)
				}
			}
			add := func(from, to types.IncidentState, action, result string) {
				t.Helper()
				if err := st.AppendAudit(ctx, &types.AuditEntry{IncidentID: "verify", Actor: "system", Time: time.Now().Add(-time.Hour), Action: action, FromState: from, ToState: to, Result: result}); err != nil {
					t.Fatal(err)
				}
			}
			from := types.StateExecuting
			if tc.first == auditExecutingResult(action) {
				from = types.StateEvaluating
			}
			add(from, types.StateExecuting, "cordon", tc.first)
			if tc.second {
				add(types.StateVerifying, types.StateEvaluating, escalateAction, recurrence+escalatingText+"first -> second")
				add(types.StateExecuting, types.StateExecuting, "drain", auditStepOutcomeResult("platform.drain", true, true))
			}
			if err := c.advanceVerifying(ctx, mustIncident(t, st, "verify")); err != nil {
				t.Fatal(err)
			}
			got := mustIncident(t, st, "verify")
			if got.State != tc.want || (p.reads > 0) != (tc.first != dry) {
				t.Fatalf("state %s, identity reads %d, want %s%s", got.State, p.reads, tc.want, dump(trail(t, st, "verify")))
			}
		})
	}
}

func TestUncheckedResolutionText(t *testing.T) {
	const base = "No new signal arrived during the 2m30s quiet window. Recovery was not checked."
	for _, tc := range []struct {
		name      string
		simulated bool
		want      string
	}{
		{"no steps", false, base},
		{"dry run only", true, base + " All recorded steps were dry runs."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			onStores(t, func(t *testing.T, st switchedStore) {
				ctx := t.Context()
				c := historyController(t, st, st, nil)
				c.SetTimings(150*time.Second, 0)
				notices := &recordingNotifier{}
				c.notifier = notices
				now := time.Now()
				inc := incident("verify", types.ClassDriverHang, "node-a", "", types.StateVerifying, now.Add(-time.Hour), now.Add(-5*time.Minute))
				inc.DryRun = true
				if err := st.CreateIncident(ctx, inc); err != nil {
					t.Fatal(err)
				}
				if tc.simulated {
					if err := st.AppendAudit(ctx, &types.AuditEntry{
						IncidentID: inc.ID, Time: inc.StateChangedAt, Actor: "system", Action: "cordon",
						FromState: types.StateExecuting, ToState: types.StateExecuting, DryRun: true,
						Result: auditStepOutcomeResult("platform.cordon", true, true),
					}); err != nil {
						t.Fatal(err)
					}
				}
				if err := c.advanceVerifying(ctx, inc); err != nil {
					t.Fatal(err)
				}
				end := resolvingEntry(trail(t, st, inc.ID))
				if end == nil || end.Action != "resolve-unchecked" || end.Result != tc.want {
					t.Errorf("close entry %+v, want resolve-unchecked with result %q", end, tc.want)
				}
				if n, _ := notices.counts(); n != 1 {
					t.Fatalf("got %d notices, want one", n)
				}
				if got := notices.event(0); got.Kind != notify.EventResolved || got.Message != tc.want {
					t.Errorf("got %s notice %q, want resolved notice %q", got.Kind, got.Message, tc.want)
				}
			})
		})
	}
}

func TestUnreadModeKeepsVerifying(t *testing.T) {
	c, st, p := verifyingOn(t, time.Hour, nil)
	c.mutateRuntimeConfig(func(rc *RuntimeConfig) { rc.SafetyLimits = &safety.Limits{DryRun: true} })
	reads := &trailCounter{Store: st, err: errors.New("unavailable")}
	c.store = reads
	if err := c.advanceVerifying(t.Context(), mustIncident(t, st, "verify")); !errors.Is(err, reads.err) {
		t.Fatalf("verification error %v, want %v", err, reads.err)
	}
	requireVerifying(t, st)
	if reads.reads != 1 || p.reads != 0 {
		t.Fatalf("trail reads %d, identity reads %d", reads.reads, p.reads)
	}
}

// A later rehearsal does not undo an earlier cordon. Even in dry run the
// controller must check the live node before it releases that cordon.
func TestVerificationAcrossAttempts(t *testing.T) {
	for _, tc := range []struct {
		name        string
		live, stale bool
		want        types.IncidentState
	}{
		{"checked", true, false, types.StateResolved},
		{"restart before close", true, false, types.StateResolved},
		{"enabled before close", false, true, types.StateResolved},
		{"no heartbeat", true, true, types.StateNeedsHuman},
		{"rehearsal", false, true, types.StateResolved},
		{"interrupted rehearsal", false, true, types.StateResolved},
		{"interrupted stale", false, true, types.StateNeedsHuman},
		{"interrupted checked", false, false, types.StateResolved},
	} {
		t.Run(tc.name, func(t *testing.T) {
			onStores(t, func(t *testing.T, st switchedStore) {
				ctx := t.Context()
				books := map[string]*playbook.Playbook{}
				for _, name := range []string{"first", "second"} {
					books[name] = &playbook.Playbook{Name: name, Target: "node", Cooldown: playbook.Duration(time.Hour), Steps: []playbook.Step{{Name: "cordon", Action: "platform.cordon"}}}
				}
				books["first"].OnFailure.EscalateTo = "second"
				f := newSwitchedMode(t, st, books, "first")
				interrupted := strings.HasPrefix(tc.name, "interrupted")
				simulatedStart := tc.name == "interrupted rehearsal"
				if interrupted {
					// A live cordon can take effect before a crash prevents its
					// outcome being saved. Both later attempts reuse its name.
					for _, e := range []*types.AuditEntry{
						{FromState: types.StateEvaluating, ToState: types.StateExecuting, Action: "cordon", Result: auditStepStartResult("platform.cordon"), DryRun: simulatedStart},
						{FromState: types.StateExecuting, ToState: types.StateEvaluating, Action: stepRecoverAction, Params: withDetail(nil, ""), Result: stepRecoverResult},
					} {
						e.Time, e.IncidentID, e.Actor = time.Now(), switchedIncident, "system"
						if err := st.AppendAudit(ctx, e); err != nil {
							t.Fatal(err)
						}
					}
					f.restart()
				}
				mustCheck := tc.live || (interrupted && !simulatedStart)
				f.setDryRun(!tc.live)
				f.walk(true, verifying)
				f.setDryRun(true)
				f.signalAgain()
				if got := f.pass(); got.State != types.StateEvaluating || got.Playbook != "second" {
					t.Fatalf("after recurrence: %s", f.where())
				}
				inc := f.walk(true, verifying)
				if tc.live {
					f.requireDone("cordon")
				} else {
					f.requireDone()
				}
				inc.LastSignalAt = time.Now().Add(-21 * time.Minute)
				inc.StateChangedAt = time.Now().Add(-20 * time.Minute)
				if err := st.UpdateIncident(ctx, inc); err != nil {
					t.Fatal(err)
				}
				if tc.stale {
					if err := st.UpsertNode(ctx, &types.Node{Name: "node-a", UID: "node-uid-a"}); err != nil {
						t.Fatal(err)
					}
				}
				switch tc.name {
				case "restart before close":
					f.restart()
				case "enabled before close":
					f.setDryRun(false)
				}
				f.c.SetTimings(time.Millisecond, 0)
				inc = f.pass()
				rows := trail(t, st, inc.ID)
				if inc.State != tc.want {
					t.Errorf("state %s, want %s%s", inc.State, tc.want, dump(rows))
				}
				var starts, outcomes, completions int
				if interrupted {
					starts-- // exclude the constructed start
					if recordedSteps(rows).mode() != types.StepDryRun {
						t.Error("unmatched start changed the mode of the recorded results")
					}
				}
				for _, e := range rows {
					if e.Action != "cordon" {
						continue
					}
					switch {
					case auditRow(e).StartsStep():
						starts++
						if want := simulatedStart || (starts > 0 && (!tc.live || starts == 2)); e.DryRun != want {
							t.Errorf("start %d dry_run %t, want %t", starts, e.DryRun, want)
						}
						continue
					case e.ToState == types.StateVerifying:
						completions++
					case e.FromState == types.StateExecuting && e.ToState == types.StateExecuting:
						outcomes++
					default:
						continue
					}
					if want := !tc.live || outcomes == 2; e.DryRun != want {
						t.Errorf("audit dry_run %t, want %t for %q", e.DryRun, want, e.Result)
					}
				}
				if starts != 2 || outcomes != 2 || completions != 2 {
					t.Fatalf("starts %d, outcomes %d, completions %d", starts, outcomes, completions)
				}
				if tc.want == types.StateResolved {
					count, _ := f.notifier.counts()
					if count == 0 {
						t.Fatal("no close notice")
					}
					got := f.notifier.event(count - 1).Incident
					mode := types.StepDryRun
					if tc.live {
						mode = types.StepMixed
					}
					if got == nil || got.State != tc.want || got.DryRun == tc.live || got.StepMode != mode || got.RecoveryNotChecked == mustCheck {
						t.Errorf("unexpected close notice: %+v", got)
					}
					terminal := resolvingEntry(rows)
					if terminal == nil || terminal.DryRun == mustCheck || auditRow(terminal).UncheckedResolution() == mustCheck || strings.Contains(terminal.Result, "healthy") != mustCheck {
						t.Errorf("unexpected close: %+v", terminal)
					}
				}
				{
					p := &janitorPlatform{}
					if mustCheck {
						p.cordoned = []platform.CordonedNode{{Name: "node-a", Reason: cordonReason(inc)}}
					}
					f.c.platform = p
					f.c.reconcileCordonedNodes(ctx)
					if (len(p.uncordoned) == 1) != (mustCheck && tc.want == types.StateResolved) {
						t.Errorf("released %v after %s", p.uncordoned, inc.State)
					}
				}
				checkCooldown := func() {
					t.Helper()
					got := f.c.gate.CooldownRemaining(inc.Target, playbookCooldownAction(inc.Playbook))
					if (got > 0) != (mustCheck && tc.want == types.StateResolved) {
						t.Errorf("cooldown %s, dry run %t", got, f.dryRun)
					}
				}
				checkCooldown()
				f.restart()
				checkCooldown()
				f.c.flap = safety.NewFlapDetector(1, time.Hour)
				if err := f.c.RebuildGateOccupancy(ctx); err != nil {
					t.Fatal(err)
				}
				if reopened := f.c.flap.RecordReopen(inc.Target, inc.Class); reopened != (tc.want == types.StateResolved) {
					t.Errorf("flap history after %s: reopened %t", inc.State, reopened)
				}
				f.setDryRun(false)
				f.restart()
				checkCooldown()
			})
		})
	}
}

// A signal can return between the end of a rehearsal and the end of the
// quiet window. The attempt counter does not count real repairs.
func TestSignalAtAttemptLimit(t *testing.T) {
	for _, tc := range []struct {
		name string
		live int
	}{
		{"rehearsal", 0},
		{"partly rehearsed", 1},
		{"live", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			onStores(t, func(t *testing.T, st switchedStore) {
				books := map[string]*playbook.Playbook{
					"first": {Name: "first", Target: "node", Steps: []playbook.Step{
						{Name: "cordon", Action: "platform.cordon"},
						{Name: "drain", Action: "platform.drain"},
					}},
				}
				f := newSwitchedMode(t, st, books, "first")
				inc := f.inc()
				inc.Attempt = maxEscalationAttempts
				if err := st.UpdateIncident(t.Context(), inc); err != nil {
					t.Fatal(err)
				}
				if tc.live == 1 {
					f.walk(true, atStep(1))
				}
				f.setDryRun(tc.live < 2)
				f.walk(true, verifying)
				f.signalAgain()
				inc = f.pass()
				entries := trail(t, st, inc.ID)
				end := lastEntry(entries, "quarantine")
				want := "The signal came back during the quiet window. KubeNeuron stopped at the playbook attempt limit."
				if tc.live == 0 {
					want += " All recorded steps were dry runs."
				}
				want += " Review the steps recorded in this incident"
				cause := "the signal came back during the quiet window"
				if inc.State != types.StateNeedsHuman || end == nil || !strings.HasPrefix(end.Result, want) || end.Params["cause"] != cause {
					t.Fatalf("want %q with cause %q%s", want, cause, dump(entries))
				}
			})
		})
	}
}

// The hardware exercise reads the ordinary incident, without diagnostics.
func TestRehearsalRecurrenceWithoutNextPlaybook(t *testing.T) {
	onStores(t, func(t *testing.T, st switchedStore) {
		books := map[string]*playbook.Playbook{
			"first": {Name: "first", Target: "node", Steps: []playbook.Step{{Name: "cordon", Action: "platform.cordon"}}},
		}
		f := newSwitchedMode(t, st, books, "first")
		f.setDryRun(true)
		f.walk(true, verifying)
		f.signalAgain()
		inc := f.pass()
		rows := types.WithholdDetails(trail(t, st, inc.ID))
		e := lastEntry(rows, "quarantine")
		const prefix = "The signal came back during the quiet window. KubeNeuron could not continue the repair: no next playbook is configured after playbook first."
		if e == nil || e.Actor != "system" || e.FromState != types.StateVerifying || e.ToState != types.StateNeedsHuman || !strings.HasPrefix(e.Result, prefix) || e.Params["cause"] != "" {
			t.Fatalf("no ordinary recurrence reason%s", dump(rows))
		}
		n, _ := f.notifier.counts()
		if n == 0 || !strings.HasPrefix(f.notifier.event(n-1).Message, prefix) {
			t.Error("notice lacks the recurrence")
		}
		// A step failure whose details resemble a recurrence must never
		// supply text to the ordinary hand-over.
		_, h := f.c.escalation(t.Context(), inc, failure{auditDetail: prefix + "private"})
		if strings.Contains(h.What, prefix) || strings.Contains(h.What, "private") {
			t.Fatalf("detail in hand-over: %s", h.What)
		}
	})
}
