// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// PlanReads checks both candidate sets, including ties and collisions on
// every indexed prefix. Run inside a transaction as well as outside one.
func PlanReads(t *testing.T, c *sqlcore.Core) {
	ctx := t.Context()
	k := strings.Repeat("x", 128)
	now := time.Now().UTC()
	for _, id := range []string{"pin", "both", "delete", "provider", "pool", "dry", "node", "empty"} {
		pin := &cloud.NodeIdentity{NodeUID: k, ProviderID: k + "://host"}
		s := &types.SuccessorRecord{PoolSize: &types.PoolSizeRecord{State: types.PoolSizePending}}
		r := &types.RemoveFirstRecord{DeleteTarget: &cloud.NodeIdentity{NodeUID: k}}
		s.Pool, r.Pool = k, k
		node := k
		if id != "delete" && id != "both" {
			r.DeleteTarget = nil
		}
		if id != "pin" && id != "both" && id != "dry" && id != "node" {
			pin.NodeUID += "2"
		}
		switch id {
		case "node":
			node += "2"
		case "provider":
			pin.ProviderID = k + "2://host"
		case "pool":
			s.Pool, r.Pool = k+"2", k+"2"
		case "empty":
			pin.ProviderID = "no-scheme"
			s.Pool, r.Pool = "", ""
		case "delete":
			r.Outcome = types.RemoveFirstNeedsOperator
		}
		if err := c.CreateIncident(ctx, &types.Incident{ID: id, Target: types.Target{Node: node}, State: types.StateResolved, OpenedAt: now, UpdatedAt: now, CloudIdentity: pin, Successor: s, RemoveFirst: r, DryRun: id == "dry"}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(list func(context.Context, store.IncidentFilter) ([]*types.Incident, error)) {
		scope := &store.PlanPool{Provider: k, Name: k}
		for _, tc := range []struct {
			filter store.IncidentFilter
			want   string
		}{
			{store.IncidentFilter{OpenSuccessor: true, PlanPool: scope}, "both delete dry node pin"},
			{store.IncidentFilter{SuccessorNotice: true, PlanPool: scope}, "both delete dry node pin"},
			{store.IncidentFilter{OpenRemoveFirst: true, PlanPool: scope}, "both dry node pin"},
			{store.IncidentFilter{UnsettledRemoveFirst: true, PlanPool: scope}, "delete"},
			{store.IncidentFilter{OpenRemoveFirst: true, PlanPool: &store.PlanPool{}}, "empty"},
			{store.IncidentFilter{Node: k, MachineUID: k}, "both delete pin"},
		} {
			rows, err := list(ctx, tc.filter)
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, row := range rows {
				ids = append(ids, row.ID)
			}
			if !slices.Equal(ids, strings.Fields(tc.want)) {
				t.Fatalf("%+v returned %v, want %s", tc.filter, ids, tc.want)
			}
		}
	}
	check(c.ListIncidents)
	if err := c.WithTx(ctx, func(tx store.Tx) error {
		check(tx.ListIncidents)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
