// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// ClaimAfterLease checks, for each incident state, whether an action that an
// agent leased and never answered is given to the agent again when its lease
// ends. An agent that starts without its action journal runs any action that
// it is given again; docs/troubleshooting.md says when the journal can be
// moved aside: when each incident of the node is in a state for which such an
// action is not given again. open returns an empty store.
func ClaimAfterLease(t *testing.T, open func(t *testing.T) *sqlcore.Core) {
	for _, tc := range []struct {
		state types.IncidentState
		again bool
	}{
		{types.StateOpen, true},
		{types.StateObserving, true},
		{types.StateEvaluating, true},
		{types.StateAwaitingApproval, true},
		{types.StateExecuting, true},
		{types.StateVerifying, true},
		{types.StateNeedsHuman, false},
		{types.StateResolved, false},
		{types.StateExpired, false},
		{types.StateSuperseded, false},
	} {
		t.Run(string(tc.state), func(t *testing.T) {
			c := open(t)
			ctx := context.Background()
			now := time.Now()
			inc := &types.Incident{
				ID: "incident-a", Target: types.Target{Node: "node-a", GPUUUID: "GPU-1"},
				Class: types.ClassECCDBE, State: types.StateOpen, SignalSeen: 1,
				OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
			}
			if err := c.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			enqueue(t, c, "node-a", types.Action{IncidentID: inc.ID, ID: "action-a", Type: types.ActionGPUReset, Timeout: time.Minute})
			claim(t, c, "node-a")
			// The agent did not answer, and the lease has ended.
			expireLease(t, c, "action-a")
			query := fmt.Sprintf(`UPDATE incidents SET state=%s WHERE id=%s`, lit(string(tc.state)), lit(inc.ID))
			if _, err := c.SQL.ExecContext(ctx, query); err != nil {
				t.Fatalf("%s: %v", query, err)
			}
			claimed, err := c.ClaimNextAction(ctx, "node-a", "", time.Minute)
			if !tc.again {
				if !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("claim = %+v, %v; want no action", claimed, err)
				}
				return
			}
			if err != nil || claimed.Action.ID != "action-a" || claimed.Attempts != 2 {
				t.Fatalf("claim = %+v, %v; want action-a again, as attempt 2", claimed, err)
			}
		})
	}
}
