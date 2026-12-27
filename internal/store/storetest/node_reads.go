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

// NodeReads checks complete ordering across overlapping prefixes, the
// nonterminal states and the padded end-time window in the same snapshot.
func NodeReads(t *testing.T, c *sqlcore.Core) {
	ctx := t.Context()
	k := strings.Repeat("n", 128)
	since := time.Date(2026, 1, 1, 0, 0, 0, 500000000, time.UTC)
	const cloud = types.ClassCloudInterruption
	for _, r := range []struct {
		id, node string
		state    types.IncidentState
		class    types.ProblemClass
		age      time.Duration
	}{
		{"b", k, types.StateNeedsHuman, cloud, time.Hour},
		{"a", k, types.StateOpen, cloud, time.Hour},
		{"c", k + "x", types.StateExecuting, cloud, time.Hour},
		{"d", k, types.StateOpen, types.ProblemClass(k), time.Hour},
		{"e", k, types.StateOpen, types.ProblemClass(k + "x"), time.Hour},
		{"f", k, types.StateResolved, cloud, 0},
		{"g", k, types.StateExpired, cloud, time.Second},
		{"h", k, types.StateSuperseded, cloud, time.Second + time.Nanosecond},
		{"i", k, "future", cloud, time.Hour},
	} {
		end := since.Add(-r.age)
		inc := &types.Incident{ID: k + r.id, Target: types.Target{Node: r.node, GPUUUID: r.id}, Class: r.class, State: r.state, OpenedAt: since.Add(-2 * time.Hour), UpdatedAt: end, StateChangedAt: end}
		if r.state == types.StateResolved {

			inc.StateChangedAt = inc.OpenedAt
		}
		if err := c.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.SQL.ExecContext(ctx, "UPDATE incidents SET resolved_at=updated_at WHERE state='RESOLVED'"); err != nil {
		t.Fatal(err)
	}
	states := []types.IncidentState{types.StateOpen, types.StateObserving, types.StateEvaluating, types.StateAwaitingApproval, types.StateExecuting, types.StateVerifying, types.StateNeedsHuman}
	for _, tc := range []struct {
		f    store.IncidentFilter
		want string
	}{
		{store.IncidentFilter{Node: k, Nonterminal: true}, "abdei"},
		{store.IncidentFilter{Node: k, States: states[:6]}, "ade"},
		{store.IncidentFilter{Node: k, States: states, Class: types.ProblemClass(k)}, "d"},
		{store.IncidentFilter{Class: cloud, States: states}, "abc"},
		{store.IncidentFilter{Node: k, ActiveSince: since}, "abdefgi"},
		{store.IncidentFilter{Node: k, ActiveSince: since, States: []types.IncidentState{types.StateResolved, types.StateNeedsHuman}, Limit: 1}, "b"},
	} {
		rows, err := c.ListIncidents(ctx, tc.f)
		if err != nil {
			t.Fatal(err)
		}
		var got string
		for _, row := range rows {
			got += strings.TrimPrefix(row.ID, k)
		}
		if got != tc.want {
			t.Fatalf("%+v: %s, want %s", tc.f, got, tc.want)
		}
	}
}
