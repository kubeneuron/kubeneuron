// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/auditrows"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func (f *resumeFixture) auditHistory(t *testing.T, rows ...types.AuditEntry) *types.Incident {
	ctx := t.Context()
	t.Helper()
	inc := rigIncident()
	inc.ID, inc.Target.Node = t.Name(), t.Name()
	if err := f.st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		row.IncidentID, row.Time = inc.ID, time.Now()
		if row.ToState == "" {
			row.ToState = types.StateEvaluating
		}
		if row.FromState == "" {
			row.FromState = row.ToState
		}
		if err := f.st.AppendAudit(ctx, &row); err != nil {
			t.Fatal(err)
		}
	}
	return inc
}

// Give each decision its own history. In particular a transition must not
// accidentally supply a row whose action or result the filter missed.
func TestScopedAuditEvidence(t *testing.T) {
	onEachStore(t, diagBook, "", func(t *testing.T, f *resumeFixture) {
		c, _ := f.controller()
		ctx := t.Context()
		for _, decision := range []string{"", "approval-approved", "approval-rejected", "approval-withdrawn"} {
			name := "hold"
			if decision != "" {
				name += "/" + decision
			}
			t.Run(name, func(t *testing.T) {
				rows := []types.AuditEntry{{Action: recoveryHeldAction, ToState: types.StateAwaitingApproval}}
				if decision != "" {
					rows = append(rows, types.AuditEntry{Action: decision, ToState: types.StateAwaitingApproval})
				}
				inc := f.auditHistory(t, rows...)
				trail, err := f.st.AuditMatches(ctx, inc.ID, currentHoldEvidence())
				if err != nil {
					t.Fatal(err)
				}
				if held := types.CurrentHold(trail) != nil; held != (decision == "") {
					t.Fatalf("hold after %q = %v", decision, held)
				}
			})
		}

		t.Run("policy", func(t *testing.T) {
			// The last row is the execution witness. Only the action
			// filter can fetch the earlier row naming the pool.
			const actor = policyActorPrefix + "gpu"
			inc := f.auditHistory(t,
				types.AuditEntry{Actor: actor, Action: policyAuthorisedAction, ToState: types.StateExecuting, Params: map[string]string{"pool": "west"}},
				types.AuditEntry{Action: "step", ToState: types.StateExecuting})
			facts, err := c.readTrailFacts(ctx, inc)
			if err != nil {
				t.Fatal(err)
			}
			if pool := facts.recoveries[actor].pool; pool == nil || pool.pool != "west" {
				t.Fatalf("recorded pool = %+v", pool)
			}
		})
		t.Run("execution witness", func(t *testing.T) {
			inc := f.auditHistory(t, types.AuditEntry{Action: "step", ToState: types.StateExecuting})
			facts, err := c.readTrailFacts(ctx, inc)
			if err != nil || !facts.alert.ran {
				t.Fatalf("ran = %v, error = %v", facts.alert.ran, err)
			}
		})

		t.Run("node found again", func(t *testing.T) {
			inc := f.auditHistory(t, types.AuditEntry{Action: nodeNotFoundAction}, types.AuditEntry{Action: nodeFoundAction})
			trail, err := f.st.AuditMatches(ctx, inc.ID, cloudStepEvidence())
			if err != nil || len(trail) != 2 || !lastNodeMark(trail).notFound.IsZero() {
				t.Fatalf("node marks = %d, want missing then found, error = %v", len(trail), err)
			}
		})

		for _, wire := range []string{"platform.recycle_node", "platform.replace_node"} {
			for _, result := range []string{
				auditStepStartResult(wire), auditExecutingResult(wire),
				auditStepOutcomeResult(wire, false, true), auditStepOutcomeResult(wire, false, false),
			} {
				t.Run(result, func(t *testing.T) {
					inc := f.auditHistory(t, *stepRow(&types.AuditEntry{Action: "custom", Result: result}))
					trail, err := f.st.AuditMatches(ctx, inc.ID, cloudStepEvidence())
					if err != nil || !cloudStepStarted(trail) {
						t.Fatalf("missed %q, error = %v", result, err)
					}
				})
			}
		}

		t.Run("wait-for-node-repair/terminal", func(t *testing.T) {
			// Only the terminal selector matches this same-state row.
			inc := f.auditHistory(t,
				types.AuditEntry{Action: "wait-for-node-repair"},
				types.AuditEntry{Action: "note", ToState: types.StateResolved})
			inc.State = types.StateResolved
			if err := f.st.UpdateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			if c.showsRecoveryHeld(ctx, inc, "test") {
				t.Fatal("terminal row left the node repair wait in effect")
			}
		})

		for _, tc := range []struct{ denial, release string }{
			{"wait-for-repair-step", ""},
			{"wait-for-node-repair", ""},
			{"provider-recovery-unavailable", ""},
			{"recovery-unavailable", ""},
			{"wait-for-node-repair", "verify-owner-replacement"},
			{"wait-for-node-repair", "node-repair-released"},
			{"provider-recovery-unavailable", "provider-recovery-available"},
			{"recovery-unavailable", "recovery-available"},
			{"recovery-unavailable", "recovery-available-again"},
		} {
			name := tc.denial
			if tc.release != "" {
				name += "/" + tc.release
			}
			t.Run(name, func(t *testing.T) {
				rows := []types.AuditEntry{{Action: tc.denial}}
				if tc.release != "" {
					rows = append(rows, types.AuditEntry{Action: tc.release})
				}
				inc := f.auditHistory(t, rows...)
				if held := c.showsRecoveryHeld(ctx, inc, "test"); held != (tc.release == "") {
					t.Fatalf("held after %q then %q = %v", tc.denial, tc.release, held)
				}
			})
		}
	})
}

// A start and its outcome may disagree on DryRun. Keep the intervening
// boundaries even when the next step has a different wire and name.
func TestScopedStepDecisions(t *testing.T) {
	onEachStore(t, diagBook, "", func(t *testing.T, f *resumeFixture) {
		ctx := t.Context()
		c, _ := f.controller()
		all, _ := f.controller()
		const run, eval, wait = types.StateExecuting, types.StateEvaluating, types.StateAwaitingApproval
		const replace = "platform.replace_node"
		step := func(result string, dry bool) types.AuditEntry {
			return *stepRow(&types.AuditEntry{Actor: "system", Action: "swap", Result: result, DryRun: dry})
		}
		previous := step(auditStepOutcomeResult(replace, false, true), true)
		exit := types.AuditEntry{FromState: run, ToState: eval, Action: "swap"}
		restart := types.AuditEntry{Action: auditrows.StartAgainAction, Result: auditrows.StartAgainResult, ToState: wait}
		repeated := types.AuditEntry{Action: "custom", Result: "re-parking: new hash", ToState: wait}
		check := func(t *testing.T, rows ...types.AuditEntry) {
			t.Helper()
			inc := f.auditHistory(t, rows...)
			inc.State = types.StateResolved
			inc.CloudIdentity = recycleTestPin()
			inc.Attempt = 0
			switch rows[0].Action {
			case "remove-first-" + types.RemoveFirstDeleteConfirmed, "remove-first-" + types.RemoveFirstRestored:
				rec := &types.RemoveFirstRecord{Outcome: types.RemoveFirstRestored}
				rec.Operation, rec.Instance = successorOperation(inc), inc.CloudIdentity.InstanceID
				if rows[0].Action == "remove-first-"+types.RemoveFirstDeleteConfirmed {
					rec.Version, rec.Outcome, rec.DeleteTarget = 1, types.RemoveFirstDeleteConfirmed, inc.CloudIdentity
				}
				inc.RemoveFirst = rec
			case "successor-" + types.SuccessorReplaced:
				rec := &types.SuccessorRecord{Outcome: types.SuccessorReplaced}
				rec.Operation, rec.Instance, rec.DeleteIntentAt = successorOperation(inc), inc.CloudIdentity.InstanceID, &inc.OpenedAt
				inc.Successor = rec
			}
			full, err := f.st.AuditTrail(ctx, inc.ID)
			if err != nil {
				t.Fatal(err)
			}
			read := func(filter store.AuditFilter) []*types.AuditEntry {
				t.Helper()
				scoped, err := f.st.AuditMatches(ctx, inc.ID, filter)
				if err != nil {
					t.Fatal(err)
				}
				return scoped
			}
			same := func(name string, got, want any) {
				t.Helper()
				if !reflect.DeepEqual(got, want) {
					t.Errorf("%s: scoped %+v, full %+v", name, got, want)
				}
			}
			cloud := read(cloudStepEvidence())
			same("cloud step", cloudStepStarted(cloud), cloudStepStarted(full))
			same("own operation", ownCloudOperation(inc, cloud), ownCloudOperation(inc, full))
			same("node mark", lastNodeMark(cloud), lastNodeMark(full))
			machine := read(replacementStepEvidence())
			owner := read(ownerEvidence(inc.State))
			same("owner instance", ownerFoundInstance(inc, owner, "id"), ownerFoundInstance(inc, full, "id"))
			same("machine", replacedMachine(inc, machine), replacedMachine(inc, full))
			same("machine resolution", verifiedResolution(inc, machine), verifiedResolution(inc, full))
			same("started replacement", startedReplacement(machine), startedReplacement(full))
			same("removed machine", replacedMachine(inc, owner), replacedMachine(inc, full))
			same("resolution", verifiedResolution(inc, owner), verifiedResolution(inc, full))
			release := func(trail []*types.AuditEntry) [2]bool {
				a, b, err := releasedAfterClose(inc, func() ([]*types.AuditEntry, error) { return trail, nil })
				if err != nil {
					t.Fatal(err)
				}
				return [2]bool{a, b}
			}
			same("release", release(read(replacementEvidence(inc.State))), release(full))
			found, err := c.findCloudReplacement(ctx, inc)
			if err != nil {
				t.Fatal(err)
			}
			same("replacement", found, cloudReplacementFromTrail(inc, full))
			all.store = fixedTrail{Store: f.st, trail: full}
			same("earlier delete", c.replaceStartedUnrecorded(ctx, inc), all.replaceStartedUnrecorded(ctx, inc))
			facts, err := c.readTrailFacts(ctx, inc)
			if err != nil {
				t.Fatal(err)
			}
			same("runs", facts.runs, attemptRuns(full))
			same("approval", facts.unasked, startedAgainUnasked(full))
			same("alert", facts.alert, readAlertRecord(full))
			same("policy", facts.recoveries, policyStarts(full))
		}
		for _, wire := range []string{replace, "platform.recycle_node"} {
			start := step(auditStepStartResult(wire), false)
			dry := step(auditStepStartResult(wire), true)
			sim := step(auditStepOutcomeResult(wire, true, true), true)
			// Both release candidates recorded the step name and result
			// without an action ID. Keep the stored words independent
			// of today's writers.
			tagStart := step("step-start: "+wire, false)
			tagSim := step("step-outcome: simulating "+wire, false)
			tagLive := step("step-outcome: executing "+wire, false)
			named, different := start, sim
			named.Params = map[string]string{"action_id": "first"}
			different.Params = map[string]string{"action_id": "second"}
			resumed := sim
			resumed.FromState, resumed.ToState = eval, eval
			other := step(auditStepStartResult("platform.cordon"), true)
			other.Action = "other"
			note := types.AuditEntry{Action: "note", ToState: run}
			for _, tc := range []struct {
				name string
				rows []types.AuditEntry
			}{
				{"admitted", []types.AuditEntry{start}},
				{"dry", []types.AuditEntry{dry}},
				{"tag simulation", []types.AuditEntry{tagStart, tagSim}},
				{"tag execution", []types.AuditEntry{tagStart, tagLive}},
				{"another attempt", []types.AuditEntry{named, different}},
				{"legacy", []types.AuditEntry{step(auditExecutingResult(wire), false)}},
				{"simulated", []types.AuditEntry{start, sim, note}},
				{"recovered outcome", []types.AuditEntry{start, resumed}},
				{"exit", []types.AuditEntry{start, exit, resumed}},
				{"another step", []types.AuditEntry{start, other, sim}},
				{"live", []types.AuditEntry{dry, step(auditStepOutcomeResult(wire, false, true), true)}},
				{"unknown", []types.AuditEntry{dry, step(auditStepOutcomeResult(wire, false, false), true)}},
				{"earlier replacement", []types.AuditEntry{previous, exit, start, sim}},
				{"legacy after replacement", []types.AuditEntry{previous, exit, step(auditExecutingResult(wire), false)}},
				{"first outcome", []types.AuditEntry{start, step(auditStepNotStartedResult(wire), false), sim}},
			} {
				t.Run(wire+"/"+tc.name, func(t *testing.T) { check(t, tc.rows...) })
			}
		}
		t.Run("failed read", func(t *testing.T) {
			inc := f.auditHistory(t)
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if _, err := c.readTrailFacts(ctx, inc); err == nil {
				t.Error("accepted policy facts after a failed read")
			}
			if _, err := c.findCloudReplacement(ctx, inc); err == nil {
				t.Error("ruled out a replacement after a failed read")
			}
			if !c.replaceStartedUnrecorded(ctx, inc) {
				t.Error("allowed deletion after a failed read")
			}
		})
		t.Run("missing", func(t *testing.T) { check(t, types.AuditEntry{Action: nodeNotFoundAction}) })
		t.Run("found", func(t *testing.T) {
			check(t, types.AuditEntry{Action: nodeNotFoundAction}, types.AuditEntry{Action: nodeFoundAction})
		})
		t.Run("asked again", func(t *testing.T) { check(t, restart, repeated) })
		t.Run("new attempt", func(t *testing.T) { check(t, previous, restart) })
		closeRow := types.AuditEntry{Actor: "system", FromState: types.StateVerifying, ToState: types.StateResolved,
			Action: auditrows.ResolveAction, Params: map[string]string{"infrastructure_evidence": "verified_replacement_node"}}
		t.Run("confirmed", func(t *testing.T) { check(t, previous, closeRow) })
		for _, action := range []string{"remove-first-" + types.RemoveFirstDeleteConfirmed, "remove-first-" + types.RemoveFirstRestored, "successor-" + types.SuccessorReplaced} {
			t.Run(action, func(t *testing.T) {
				check(t, types.AuditEntry{Action: action, Params: map[string]string{"operation": t.Name() + "-a0"}}, closeRow)
			})
		}
		t.Run("pool", func(t *testing.T) {
			check(t,
				types.AuditEntry{Action: replacementPoolAction, Params: map[string]string{"node": "a", "pool": "pool"}},
				types.AuditEntry{Action: replacementInstanceAction, Params: map[string]string{"node": "a", "provider_id": "id"}},
				types.AuditEntry{Action: replacedDevicesAction, Params: map[string]string{"node_uid": recycleTestPin().NodeUID, "device_count": "2"}}, previous)
		})
	})
}

func TestScopedRepeatHold(t *testing.T) {
	onEachStore(t, diagBook, "", func(t *testing.T, f *resumeFixture) {
		for _, action := range []string{"note", "add-first-delete-intent", "remove-first-delete-repeated", "remove-first-resizing", "remove-first-done"} {
			t.Run(action, func(t *testing.T) {
				hold := types.AuditEntry{Action: recoveryHeldAction, ToState: types.StateExecuting, Params: map[string]string{types.HeldForParam: types.HeldForRepeatReadiness}}
				inc := f.auditHistory(t, hold, hold, types.AuditEntry{ToState: types.StateExecuting, Action: action})
				full, err := f.st.AuditTrail(t.Context(), inc.ID)
				if err != nil {
					t.Fatal(err)
				}
				scoped, err := f.st.AuditMatches(t.Context(), inc.ID, currentHoldEvidence())
				if err != nil {
					t.Fatal(err)
				}
				got, want := types.CurrentHold(scoped), types.CurrentHold(full)
				if !reflect.DeepEqual(got, want) || got != nil && repeatChangeDue(scoped, got) != repeatChangeDue(full, want) {
					t.Fatalf("scoped hold %+v, full %+v", got, want)
				}
			})
		}
	})
}
