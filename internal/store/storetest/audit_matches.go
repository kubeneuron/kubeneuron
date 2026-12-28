// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// AuditMatches checks the complete union, the padded authorisation scan,
// and collisions on all three prefix keys on both stores.
func AuditMatches(t *testing.T, c *sqlcore.Core) {
	ctx := t.Context()
	k := strings.Repeat("x", 128)
	id, other, actor, action := k+"1", k+"2", k+"a", k+"b"
	since := time.Date(2026, 1, 1, 0, 0, 0, 500000000, time.UTC)
	for _, key := range []string{id, other} {
		if err := c.CreateIncident(ctx, &types.Incident{ID: key, Target: types.Target{Node: key}, State: types.StateOpen, OpenedAt: since, UpdatedAt: since}); err != nil {
			t.Fatal(err)
		}
	}
	const start = "step-start: platform.replace_node"
	const open, run, end = types.StateOpen, types.StateExecuting, types.StateResolved
	err := c.WithTx(ctx, func(tx store.Tx) error {
		entries := []types.AuditEntry{
			{IncidentID: other, Actor: actor, Action: action, FromState: open, ToState: run},
			{Actor: actor + "x", Action: action + "x", FromState: open, ToState: run},
			{Actor: actor, Action: action, FromState: open, ToState: run, Time: since.Add(-100 * time.Millisecond), Result: start},
			{Actor: actor, FromState: run, ToState: run, Result: start, DryRun: true},
		}
		const waiting = types.StateAwaitingApproval
		entries = append(entries,
			types.AuditEntry{Action: "evidence", FromState: waiting, ToState: waiting},
			types.AuditEntry{Action: "other", FromState: waiting, ToState: waiting, Result: "unrelated"},
			types.AuditEntry{Action: "custom", FromState: waiting, ToState: waiting, Result: "re-parking: new hash"},
			types.AuditEntry{Action: "prior", FromState: waiting, ToState: waiting, Result: "not executing approved step: changed"},
			types.AuditEntry{IncidentID: other, Action: "collision", FromState: waiting, ToState: waiting, Result: "re-parking: different incident"})
		for range 501 {
			entries = append(entries, types.AuditEntry{Action: "noise", FromState: run, ToState: run})
		}
		entries = append(entries, types.AuditEntry{Action: "simulated", FromState: run, ToState: run, DryRun: true, Result: "step-outcome: simulating platform.replace_node"},
			types.AuditEntry{Action: "witness", FromState: run, ToState: run},
			types.AuditEntry{Action: "closed", FromState: run, ToState: end},
			types.AuditEntry{Action: "again", FromState: end, ToState: end, Result: "held"})
		for i := range entries {
			e := &entries[i]
			if e.IncidentID == "" {
				e.IncidentID = id
			}
			if e.Time.IsZero() {
				e.Time = since
			}
			if err := tx.AppendAudit(ctx, e); err != nil {
				return err
			}
		}
		got, err := tx.AuditEntries(ctx, id, action)
		if err != nil {
			return err
		}
		if len(got) != 1 || got[0].Result != start {
			t.Errorf("action matched %d rows", len(got))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	check := func(at time.Time, want bool) {
		t.Helper()
		got, err := c.AuthorisedSince(ctx, id, actor, at)
		if err != nil || got != want {
			t.Fatalf("since %v got %v, %v", at, got, err)
		}
	}
	check(since, false)
	check(time.Time{}, true)
	if err := c.AppendAudit(ctx, &types.AuditEntry{IncidentID: id, Time: since, Actor: actor, Action: "new", FromState: open, ToState: run}); err != nil {
		t.Fatal(err)
	}
	check(since, true)
	check(since.Add(time.Nanosecond), false)
	for _, tc := range []struct {
		filter store.AuditFilter
		want   string
	}{
		{store.AuditFilter{}, ""},
		{store.AuditFilter{RepeatedRequests: true, Actions: []string{"custom"}}, "custom,prior"},
		{store.AuditFilter{Entered: end}, "closed"},
		{store.AuditFilter{StepOutcomes: true}, "simulated"},
		{store.AuditFilter{Actions: []string{action, "new"}, Results: []string{"held"}, StepOutcomes: true, ExecutionWitness: true, Terminal: true}, action + ",simulated,witness,closed,again,new"},
		{store.AuditFilter{Transitions: true}, action + "x," + action + ",closed,new"},
	} {
		rows, err := c.AuditMatches(ctx, id, tc.filter)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, e := range rows {
			names = append(names, e.Action)
		}
		if got := strings.Join(names, ","); got != tc.want {
			t.Errorf("%+v got %q want %q", tc.filter, got, tc.want)
		}
	}
}
