// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// DecisionTrail checks that the trail for a decision leaves out the
// regrouping rows a later one replaced, and no other row: not one of a
// playbook step with the same name, and not one of another incident. open
// returns an empty store.
func DecisionTrail(t *testing.T, open func(t *testing.T) *sqlcore.Core) {
	ctx := context.Background()
	c := open(t)
	now := time.Now().UTC()
	for i, id := range []string{"inc-a", "inc-b"} {
		if err := c.CreateIncident(ctx, &types.Incident{ID: id, Target: types.Target{Node: fmt.Sprintf("n%d", i)}, Class: types.ClassFellOffBus,
			State: types.StateOpen, OpenedAt: now, StateChangedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	const openState, executing = types.StateOpen, types.StateExecuting
	regroup := func(n string) map[string]string { return map[string]string{"fault_location": `{"rule":"` + n + `"}`} }
	rows := []struct {
		keep  bool
		entry types.AuditEntry
	}{
		{true, types.AuditEntry{ToState: openState, Actor: "system", Action: "open"}},
		{true, types.AuditEntry{FromState: openState, ToState: openState, Actor: "system", Action: "evidence", Params: map[string]string{"incident_evidence": `{"fault_location":{}}`}}},
		{false, types.AuditEntry{FromState: openState, ToState: openState, Actor: "system", Action: "evidence", Params: regroup("1")}},
		{true, types.AuditEntry{FromState: openState, ToState: openState, Actor: "someone", Action: "evidence", Params: regroup("another actor")}},
		{true, types.AuditEntry{FromState: openState, ToState: openState, Actor: "system", Action: "other", Params: regroup("another action")}},
		{true, types.AuditEntry{FromState: openState, ToState: openState, Actor: "system", Action: "evidence", Params: map[string]string{"another": "parameter"}}},
		{true, types.AuditEntry{FromState: openState, ToState: openState, Actor: "system", Action: "evidence"}},
		{true, types.AuditEntry{FromState: openState, ToState: executing, Actor: "system", Action: "evidence", Params: regroup("the start of a step")}},
		{true, types.AuditEntry{FromState: executing, ToState: executing, Actor: "system", Action: "evidence", Result: "FAILED: x", Params: regroup("the result of a step")}},
		{false, types.AuditEntry{FromState: executing, ToState: executing, Actor: "system", Action: "evidence", DryRun: true, Params: regroup("2")}},
		{true, types.AuditEntry{FromState: executing, ToState: executing, Actor: "system", Action: "evidence", Params: regroup("3")}},
		{true, types.AuditEntry{FromState: executing, ToState: types.StateVerifying, Actor: "system", Action: "evidence", Params: regroup("the end of a step")}},
	}
	equal := func(when string, want []string) {
		t.Helper()
		trail, err := c.DecisionTrail(ctx, "inc-a")
		if err != nil {
			t.Fatal(err)
		}
		whole, err := c.AuditTrail(ctx, "inc-a")
		if err != nil {
			t.Fatal(err)
		}
		byID := map[int64]string{}
		for _, e := range whole {
			byID[e.ID] = fmt.Sprintf("%+v", *e)
		}
		var got []string
		for _, e := range trail {
			if row := fmt.Sprintf("%+v", *e); row != byID[e.ID] {
				t.Fatalf("%s: a row differs from the whole trail:\n%s\n%s", when, row, byID[e.ID])
			}
			got = append(got, fmt.Sprintf("%s>%s %s %s %q %v", e.FromState, e.ToState, e.Actor, e.Action, e.Result, e.Params))
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("%s: got\n%q\nwant\n%q", when, got, want)
		}
	}
	equal("no row", nil)
	var want []string
	for _, row := range rows {
		e := row.entry
		e.IncidentID, e.Time = "inc-a", now
		if err := c.AppendAudit(ctx, &e); err != nil {
			t.Fatal(err)
		}
		if row.keep {
			want = append(want, fmt.Sprintf("%s>%s %s %s %q %v", e.FromState, e.ToState, e.Actor, e.Action, e.Result, e.Params))
		}
		// A later row of the neighbour does not replace a row of this incident.
		e.IncidentID = "inc-b"
		if err := c.AppendAudit(ctx, &e); err != nil {
			t.Fatal(err)
		}
	}
	equal("all rows", want)
}
