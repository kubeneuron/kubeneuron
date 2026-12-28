// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// Give each decision its own history. In particular a transition must not
// accidentally supply a row whose action or result the filter missed.
func TestScopedAuditEvidence(t *testing.T) {
	onEachStore(t, diagBook, "", func(t *testing.T, f *resumeFixture) {
		c, _ := f.controller()
		ctx := t.Context()
		history := func(t *testing.T, rows ...types.AuditEntry) *types.Incident {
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
				row.FromState = row.ToState
				if err := f.st.AppendAudit(ctx, &row); err != nil {
					t.Fatal(err)
				}
			}
			return inc
		}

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
				inc := history(t, rows...)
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
			inc := history(t,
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
			inc := history(t, types.AuditEntry{Action: "step", ToState: types.StateExecuting})
			facts, err := c.readTrailFacts(ctx, inc)
			if err != nil || !facts.alert.ran {
				t.Fatalf("ran = %v, error = %v", facts.alert.ran, err)
			}
		})

		t.Run("node found again", func(t *testing.T) {
			inc := history(t, types.AuditEntry{Action: nodeNotFoundAction}, types.AuditEntry{Action: nodeFoundAction})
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
					inc := history(t, types.AuditEntry{Action: "custom", Result: result, ToState: types.StateExecuting})
					trail, err := f.st.AuditMatches(ctx, inc.ID, cloudStepEvidence())
					if err != nil || !cloudStepStarted(trail) {
						t.Fatalf("missed %q, error = %v", result, err)
					}
				})
			}
		}

		t.Run("wait-for-node-repair/terminal", func(t *testing.T) {
			// Only the terminal selector matches this same-state row.
			inc := history(t,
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
				inc := history(t, rows...)
				if held := c.showsRecoveryHeld(ctx, inc, "test"); held != (tc.release == "") {
					t.Fatalf("held after %q then %q = %v", tc.denial, tc.release, held)
				}
			})
		}
	})
}
