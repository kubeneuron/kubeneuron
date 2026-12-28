// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// StepNames checks that the reads of one kind of controller row do not take
// the rows of a playbook step with the same name for it, whatever params the
// playbook gives the step. open returns an empty store.
func StepNames(t *testing.T, open func(t *testing.T) *sqlcore.Core) {
	ctx := context.Background()
	create := func(t *testing.T, c *sqlcore.Core, id, gpu string) {
		t.Helper()
		now := time.Now()
		if err := c.CreateIncident(ctx, &types.Incident{
			ID: id, Target: types.Target{Node: "node-a", GPUUUID: gpu}, Class: types.ClassECCDBE,
			State: types.StateEvaluating, SignalSeen: 1, OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	// step appends the rows of a step called name: start, outcome and end.
	step := func(t *testing.T, c *sqlcore.Core, id, name string, params map[string]string) {
		t.Helper()
		for _, e := range []*types.AuditEntry{
			{FromState: types.StateEvaluating, ToState: types.StateExecuting, Result: "executing platform.drain"},
			{FromState: types.StateExecuting, ToState: types.StateExecuting, Result: "step-outcome: executing platform.drain"},
			{FromState: types.StateExecuting, ToState: types.StateEvaluating, Result: "step completed"},
		} {
			e.IncidentID, e.Time, e.Actor, e.Action, e.Params = id, time.Now(), "system", name, params
			if err := c.AppendAudit(ctx, e); err != nil {
				t.Fatal(err)
			}
		}
	}

	t.Run("the latest receipt on a node", func(t *testing.T) {
		c := open(t)
		create(t, c, "inc-1", "GPU-1")
		create(t, c, "inc-2", "GPU-2")
		params := map[string]string{"receipt": "one"}
		last := func(want string) {
			t.Helper()
			if err := c.WithTx(ctx, func(tx store.Tx) error {
				got, err := tx.LastNodeAuditIncident(ctx, "node-a", "taken-over", "receipt", "one")
				if err == nil && got != want {
					t.Errorf("incident %q, want %q", got, want)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		step(t, c, "inc-1", "taken-over", params)
		last("")
		if err := c.AppendAudit(ctx, &types.AuditEntry{IncidentID: "inc-1", Time: time.Now(), Actor: "system", Action: "taken-over",
			FromState: types.StateEvaluating, ToState: types.StateEvaluating, Params: params, Result: "the cloud reported it"}); err != nil {
			t.Fatal(err)
		}
		last("inc-1")
		// The step's rows are newer than the receipt and do not hide it.
		step(t, c, "inc-2", "taken-over", params)
		last("inc-1")
	})

	t.Run("the wait for a repair step", func(t *testing.T) {
		c := open(t)
		create(t, c, "holder", "")
		create(t, c, "waiting", "GPU-1")
		step(t, c, "waiting", "wait-for-repair-step", map[string]string{"owner_id": "holder"})
		claim := func(id string) (ok bool) {
			t.Helper()
			if err := c.WithTx(ctx, func(tx store.Tx) (err error) {
				ok, err = tx.ClaimRepairStep(ctx, "node-a", "uid-a", id, "", false, time.Now())
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return ok
		}
		if !claim("holder") {
			t.Fatal("the first claim is refused")
		}
		for range 2 {
			if claim("waiting") {
				t.Fatal("two incidents hold the repair step")
			}
		}
		trail, err := c.AuditTrail(ctx, "waiting")
		if err != nil {
			t.Fatal(err)
		}
		waits := 0
		for _, e := range trail {
			if e.Action == "wait-for-repair-step" && e.FromState == types.StateEvaluating && e.ToState == types.StateEvaluating {
				waits++
			}
		}
		if waits != 1 {
			t.Errorf("%d rows say what the incident waits for, want one", waits)
		}
	})
}
