// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/auditrows"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// ExecutedStepRecords checks that the SQL behind the recovery report takes the
// same rows for a step's own record as auditrows.Row.StepRecord, over the
// states, actions, actors and parameters that tell them apart. open returns an
// empty store.
func ExecutedStepRecords(t *testing.T, open func(t *testing.T) *sqlcore.Core) {
	ctx := context.Background()
	c := open(t)
	now := time.Now().UTC()
	inc := &types.Incident{ID: "inc-records", Target: types.Target{Node: "n1"}, Class: types.ClassFellOffBus,
		State: types.StateEvaluating, OpenedAt: now, StateChangedAt: now, UpdatedAt: now}
	if err := c.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	states := []types.IncidentState{types.StateObserving, types.StateEvaluating, types.StateAwaitingApproval, types.StateExecuting, types.StateVerifying, types.StateNeedsHuman}
	params := []map[string]string{nil, {"operation": ""}, {"operation": "op-1"}, {"node_conditions": `{"operation":"x"}`},
		{"approval_decision": "approved"}, {"approval_decision": "rejected"}}
	want, seen := map[string]bool{}, 0
	for _, from := range states {
		for _, to := range states {
			for _, action := range []string{"drain", "approval-approved", "approval-rejected", "earlier-successor-settled"} {
				for _, actor := range []string{"operator", "system"} {
					for _, p := range params {
						for _, text := range []string{"step-outcome: executing platform.drain", "step-start: platform.drain", "executing platform.drain"} {
							seen++
							// The query answers with distinct results, so each row has its own.
							e := &types.AuditEntry{IncidentID: inc.ID, Time: now, FromState: from, ToState: to, Actor: actor, Action: action,
								Result: fmt.Sprintf("%s %d", text, seen), Params: p}
							if err := c.AppendAudit(ctx, e); err != nil {
								t.Fatal(err)
							}
							row := auditrows.Row{From: string(from), To: string(to), Actor: actor, Action: action, Result: e.Result, Params: p}
							outcome := strings.HasPrefix(text, "step-outcome: ")
							legacy := row.StartsStep() && !strings.HasPrefix(text, "step-start: ")
							if row.StepRecord() && (outcome || legacy) {
								want[e.Result] = true
							}
						}
					}
				}
			}
		}
	}
	got, err := c.ExecutedStepResults(ctx, []string{inc.ID})
	if err != nil {
		t.Fatal(err)
	}
	for _, result := range got[inc.ID] {
		if !want[result] {
			t.Errorf("the query counts a row that is no step record: %s", result)
		}
		delete(want, result)
	}
	missing := make([]string, 0, len(want))
	for result := range want {
		missing = append(missing, result)
	}
	slices.Sort(missing)
	for _, result := range missing {
		t.Errorf("the query leaves out a step record: %s", result)
	}
	if len(got[inc.ID]) == 0 || len(got[inc.ID]) == seen {
		t.Errorf("the query counts %d of %d rows", len(got[inc.ID]), seen)
	}
}

// ReasonIsNoExecutedStep checks that an incident whose only words of a step
// are in a person's reason has no executed step. open returns an empty store.
func ReasonIsNoExecutedStep(t *testing.T, open func(t *testing.T) *sqlcore.Core) {
	ctx := context.Background()
	c := open(t)
	now := time.Now().UTC()
	inc := &types.Incident{ID: "inc-reason", Target: types.Target{Node: "n1"}, Class: types.ClassFellOffBus,
		State: types.StateResolved, OpenedAt: now, StateChangedAt: now, UpdatedAt: now}
	if err := c.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	const wait = types.StateAwaitingApproval
	for _, e := range []*types.AuditEntry{
		{Actor: "operator", Action: "approval-approved", FromState: wait, ToState: wait, Result: "step-outcome: executing platform.drain"},
		{Actor: "system", Action: "resolve", FromState: types.StateVerifying, ToState: types.StateResolved, Result: "verified"},
	} {
		e.IncidentID, e.Time = inc.ID, now
		if err := c.AppendAudit(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	got, err := c.VerifiedStepResults(ctx, []string{inc.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(got[inc.ID]) != 0 {
		t.Errorf("a person's reason is an executed step: %q", got[inc.ID])
	}
}

// LaterRowKeepsResolution checks that a row written on a closed incident, such
// as the late release of a repair claim, does not replace the way it closed.
// open returns an empty store.
func LaterRowKeepsResolution(t *testing.T, open func(t *testing.T) *sqlcore.Core) {
	ctx := context.Background()
	c := open(t)
	now := time.Now().UTC()
	const checked, unchecked, step = "inc-checked", "inc-unchecked", "step-outcome: executing platform.drain"
	ids := []string{checked, unchecked}
	add := func(id, action string, from, to types.IncidentState, result string) {
		t.Helper()
		if err := c.AppendAudit(ctx, &types.AuditEntry{IncidentID: id, Time: now, FromState: from, ToState: to,
			Actor: "system", Action: action, Result: result}); err != nil {
			t.Fatal(err)
		}
	}
	for i, id := range ids {
		// The unchecked close counts in the report of an incident opened in dry run.
		inc := &types.Incident{ID: id, Target: types.Target{Node: fmt.Sprintf("n%d", i)}, Class: types.ClassFellOffBus,
			State: types.StateResolved, DryRun: id == unchecked, OpenedAt: now, StateChangedAt: now, UpdatedAt: now}
		if err := c.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
		add(id, "drain", types.StateExecuting, types.StateExecuting, step)
	}
	add(checked, auditrows.ResolveAction, types.StateVerifying, types.StateResolved, "healthy")
	add(unchecked, auditrows.ResolveUncheckedAction, types.StateVerifying, types.StateResolved, "not checked")
	check := func(when string) {
		t.Helper()
		verified, err := c.VerifiedStepResults(ctx, ids)
		if err != nil || len(verified) != 1 || !slices.Equal(verified[checked], []string{step}) {
			t.Errorf("%s: verified results = %v, %v; want those of %s", when, verified, err, checked)
		}
		reported, err := c.ReportStepResults(ctx, ids)
		if err != nil || len(reported) != 2 || !slices.Equal(reported[checked], []string{step}) || !slices.Equal(reported[unchecked], []string{step}) {
			t.Errorf("%s: reported results = %v, %v; want those of both incidents", when, reported, err)
		}
		_, skipped, err := c.DisplayStepResults(ctx, ids)
		if err != nil || len(skipped) != 1 || !skipped[unchecked] {
			t.Errorf("%s: closed without a check = %v, %v; want %s", when, skipped, err, unchecked)
		}
	}
	check("at the close")
	for _, id := range ids {
		add(id, "release-node-repair", types.StateResolved, types.StateResolved, "released")
	}
	check("after a later row")
}
