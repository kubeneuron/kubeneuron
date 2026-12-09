// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// bundleRig runs a ladder whose first step is CollectBundle and that
// escalates to a reboot, with an agent that answers the bundle with answer
// and every other action with a success; a next step without a name leaves
// the bundle the ladder's last. It returns once the incident ended the bundle
// step: on to the next step, to a person, or escalated.
func bundleRig(t *testing.T, next playbook.Step, answer types.ActionResult) (*Controller, *sqlite.Store, *rigAgent, *types.Incident) {
	t.Helper()
	steps := []playbook.Step{{Name: "collect-bundle", Action: "agent.collect_bundle"}}
	if next.Name != "" {
		steps = append(steps, next)
	}
	c, st, _ := executionRigBooks(t,
		&playbook.Playbook{Name: "rig", Target: "node", Steps: steps, OnFailure: playbook.OnFailure{EscalateTo: "hammer"}},
		&playbook.Playbook{Name: "hammer", Target: "node", Steps: []playbook.Step{{Name: "reboot", Action: "agent.reboot"}}})
	ctx := context.Background()
	inc := rigIncident()
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	agent := &rigAgent{c: c, node: "n1", bootID: "boot-1",
		answer: func(a types.Action) types.ActionResult {
			if a.Type == types.ActionCollectBundle {
				return answer
			}
			return types.ActionResult{OK: true, Output: "rig: " + string(a.Type)}
		}}
	agent.serve(t)

	c.reconcile(ctx)
	if parked, err := st.GetIncident(ctx, inc.ID); err != nil {
		t.Fatal(err)
	} else if parked.State == types.StateAwaitingApproval {
		approveRigStep(t, ctx, c, inc.ID)
	}
	return c, st, agent, waitForIncident(t, st, inc.ID, func(i *types.Incident) bool {
		return i.State == types.StateNeedsHuman || i.Playbook != "rig" || i.StepIndex == 1 && i.State != types.StateExecuting
	})
}

// A node without nvidia-bug-report.sh: the agent refuses the bundle before
// anything runs, the step's end says so in KubeNeuron's text, and the ladder
// goes on to the ticket or the reboot, each still waiting for its approval.
func TestRigBundleRefusalGoesOnToTheNextStep(t *testing.T) {
	refused := types.ActionResult{Error: types.NoBundleScriptMessage, Refusal: types.RefusalNoBundleScript}
	for _, tc := range []struct {
		name string
		next playbook.Step
		wire types.ActionType
	}{
		{"rma", playbook.Step{Name: "open-ticket", Action: "notify.ticket", Approval: "required"}, ""},
		{"reboot", playbook.Step{Name: "reboot", Action: "agent.reboot", Approval: "required"}, types.ActionReboot},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, st, agent, got := bundleRig(t, tc.next, refused)
			ctx := context.Background()
			if got.Playbook != "rig" || got.StepIndex != 1 || got.State != types.StateEvaluating {
				t.Fatalf("incident = %s at step %d of %s, want EVALUATING at step 1 of rig", got.State, got.StepIndex, got.Playbook)
			}
			trail, err := st.AuditTrail(ctx, got.ID)
			if err != nil {
				t.Fatal(err)
			}
			var ended, outcome bool
			for _, e := range trail {
				if strings.HasPrefix(e.Result, types.FailedStepPrefix) || e.ToState == types.StateNeedsHuman {
					t.Fatalf("a refused bundle recorded as a failure: %+v", e)
				}
				if e.Action == "collect-bundle" && e.Result == auditStepNotStartedResult("agent.collect_bundle") {
					outcome = true
				}
				if e.Action == "collect-bundle" && types.StepEndRecord(e.FromState, e.ToState, e.Actor) {
					// The step list shows the refusal, not a completion, also to
					// a reader without --details.
					shown := types.WithholdDetails([]*types.AuditEntry{e})[0]
					if e.Result != types.NoBundleScriptMessage || shown.Result != types.NoBundleScriptMessage {
						t.Fatalf("step end = %q, shown %q; want the refusal text", e.Result, shown.Result)
					}
					ended = true
				}
			}
			if !ended || !outcome {
				t.Fatalf("step end recorded %v, not-started outcome %v: %+v", ended, outcome, trail)
			}

			c.reconcile(ctx)
			parked := waitForIncident(t, st, got.ID, func(i *types.Incident) bool { return i.State != types.StateEvaluating })
			if parked.State != types.StateAwaitingApproval || parked.StepIndex != 1 {
				t.Fatalf("next step = %s at %d, want it waiting for approval at 1", parked.State, parked.StepIndex)
			}
			approveRigStep(t, ctx, c, got.ID)
			waitForIncident(t, st, got.ID, func(i *types.Incident) bool { return i.State == types.StateVerifying })
			agent.mu.Lock()
			defer agent.mu.Unlock()
			want := []types.ActionType{types.ActionCollectBundle}
			if tc.wire != "" {
				want = append(want, tc.wire)
			}
			if len(agent.executed) != len(want) {
				t.Fatalf("agent executed %+v, want %v", agent.executed, want)
			}
			for i, a := range agent.executed {
				if a.Type != want[i] {
					t.Fatalf("agent executed %+v, want %v", agent.executed, want)
				}
			}
		})
	}
}

// Only the refusal code goes on. A script that ran and failed, an agent of an
// earlier release that answers a missing script with an exec error and no
// code, and a code this build does not know all fail the step as before.
func TestRigBundleFailureWithoutTheRefusalEscalates(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer types.ActionResult
	}{
		{"script ran and failed", types.ActionResult{Error: "nvidia-bug-report.sh: exit status 1", Output: "bug report failed"}},
		{"agent of an earlier release", types.ActionResult{Error: `nvidia-bug-report.sh: exec: "nvidia-bug-report.sh": executable file not found in $PATH`}},
		{"unknown refusal code", types.ActionResult{Error: types.NoBundleScriptMessage, Refusal: "no_such_code"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, st, _, got := bundleRig(t, playbook.Step{Name: "open-ticket", Action: "notify.ticket", Approval: "required"}, tc.answer)
			if got.Playbook != "hammer" {
				t.Fatalf("incident = %s at step %d of %s, want escalated to hammer", got.State, got.StepIndex, got.Playbook)
			}
			trail, err := st.AuditTrail(context.Background(), got.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range trail {
				if e.Action == "collect-bundle" && strings.HasPrefix(e.Result, types.FailedStepPrefix) {
					return
				}
			}
			t.Fatalf("no failed bundle step in the audit trail: %+v", trail)
		})
	}
}

// A refused bundle that is the ladder's last step ends the ladder, which is
// then verified like any other.
func TestRigBundleRefusalAsTheLastStepVerifies(t *testing.T) {
	_, _, _, got := bundleRig(t, playbook.Step{}, types.ActionResult{Error: types.NoBundleScriptMessage, Refusal: types.RefusalNoBundleScript})
	if got.Playbook != "rig" || got.State != types.StateVerifying {
		t.Fatalf("incident = %s at step %d of %s, want VERIFYING in rig", got.State, got.StepIndex, got.Playbook)
	}
}

// The code goes on only from a CollectBundle step: the same code on any other
// step, or another code on this one, is not a missing script.
func TestBundleScriptMissingNeedsTheCodeOnTheBundleStep(t *testing.T) {
	for _, tc := range []struct {
		action, refusal string
		want            bool
	}{
		{"agent.collect_bundle", types.RefusalNoBundleScript, true},
		{"agent.collect_bundle", types.RefusalNotStarted, false},
		{"agent.collect_bundle", "", false},
		{"agent.reboot", types.RefusalNoBundleScript, false},
		{"agent.run_diag", types.RefusalNoBundleScript, false},
	} {
		got := bundleScriptMissing(&playbook.Step{Action: tc.action}, &types.ActionResult{Refusal: tc.refusal})
		if got != tc.want {
			t.Errorf("%s refused %q: missing script = %v, want %v", tc.action, tc.refusal, got, tc.want)
		}
	}
	if bundleScriptMissing(&playbook.Step{Action: "agent.collect_bundle"}, nil) {
		t.Error("no result read as a missing script")
	}
}
