// SPDX-License-Identifier: Apache-2.0

package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// An agent that starts without its action journal runs any action that it is
// given again. docs/troubleshooting.md says when the journal can be moved
// aside: when each incident of the node is in a state for which an action
// that the agent leased and never answered is not given again.
func TestClaimAfterTheLeaseEndsFollowsTheIncidentState(t *testing.T) {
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
			s := openLeaseTestStore(t)
			ctx := context.Background()
			inc := testIncident("incident-a", time.Now())
			if err := s.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			if err := s.EnqueueAction(ctx, "node-a", types.Action{IncidentID: inc.ID,
				ID: "action-a", Type: types.ActionGPUReset, Timeout: time.Minute,
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.ClaimNextAction(ctx, "node-a", "boot-a", time.Minute); err != nil {
				t.Fatal(err)
			}
			// The agent did not answer, and the lease has ended.
			if _, err := s.SQL.ExecContext(ctx, `UPDATE actions SET lease_expires_at_ns=? WHERE id='action-a'`,
				time.Now().Add(-time.Second).UnixNano()); err != nil {
				t.Fatal(err)
			}
			if _, err := s.SQL.ExecContext(ctx, `UPDATE incidents SET state=? WHERE id=?`, string(tc.state), inc.ID); err != nil {
				t.Fatal(err)
			}
			claimed, err := s.ClaimNextAction(ctx, "node-a", "boot-a", time.Minute)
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
