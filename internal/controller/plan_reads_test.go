// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"reflect"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

type planReadStore struct {
	store.Store
	reads []store.IncidentFilter
}

func (s *planReadStore) ListIncidents(_ context.Context, f store.IncidentFilter) ([]*types.Incident, error) {
	s.reads = append(s.reads, f)
	return nil, nil
}

type planReadTx struct {
	store.Tx
	st *planReadStore
}

func (tx planReadTx) ListIncidents(ctx context.Context, f store.IncidentFilter) ([]*types.Incident, error) {
	return tx.st.ListIncidents(ctx, f)
}

func TestPlanGuardScopes(t *testing.T) {
	ctx := t.Context()
	s := new(planReadStore)
	c := Controller{store: s}
	inc := &types.Incident{Target: types.Target{Node: "node"}, CloudIdentity: &cloud.NodeIdentity{ProviderID: "gce://host", NodeUID: "pin"}, RepairNodeUID: "old", Successor: &types.SuccessorRecord{}}
	inc.Successor.Pool = "pool"
	scope := &store.PlanPool{Provider: "gce", Name: "pool"}
	check := func(name string, err error, want ...store.IncidentFilter) {
		t.Helper()
		if err != nil || !reflect.DeepEqual(s.reads, want) {
			t.Fatalf("%s: reads %+v, err %v, want %+v", name, s.reads, err, want)
		}
		s.reads = nil
	}
	notice := store.IncidentFilter{SuccessorNotice: true, PlanPool: scope}
	removing := store.IncidentFilter{OpenRemoveFirst: true, PlanPool: scope}
	held := store.IncidentFilter{UnsettledRemoveFirst: true, PlanPool: scope}
	_, err := openPoolSize(ctx, s, "gce", "pool")
	check("openPoolSize", err, notice)
	_, err = poolSizeBusy(ctx, s, inc)
	check("poolSizeBusy", err, store.IncidentFilter{OpenSuccessor: true, PlanPool: scope}, removing)
	_, err = c.anotherPoolSizeOpen(ctx, inc)
	check("anotherPoolSizeOpen", err, notice)
	rec := &types.RemoveFirstRecord{}
	rec.Pool, rec.Phase = "pool", cloud.RemoveFirstPlanned
	check("poolPlanOpen", poolPlanOpen(ctx, planReadTx{st: s}, inc, rec), removing, notice, held)
	_, err = c.poolHeldForOperator(ctx, inc, "pool")
	check("poolHeldForOperator", err, held)
	_, _, err = c.machineReplacer(ctx, inc)
	check("pinned", err, store.IncidentFilter{Node: "node", MachineUID: "pin"})
	inc.CloudIdentity = nil
	_, _, err = c.machineReplacer(ctx, inc)
	check("unpinned", err, store.IncidentFilter{Node: "node", MachineUID: "old"})
}
