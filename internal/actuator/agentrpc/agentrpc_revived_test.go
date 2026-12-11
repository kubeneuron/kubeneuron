// SPDX-License-Identifier: Apache-2.0

package agentrpc

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/actuator"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A cancelled action that no agent ever took is the step's own again when
// the step enqueues it: nothing of it was sent, so a step with other params
// does not fail for it, and the row carries the step's own action.
func TestExecuteTakesBackACancelledActionNoAgentTook(t *testing.T) {
	st := openStore(t)
	ctx := context.Background()
	stored := types.Action{ID: "act-r", Type: types.ActionRunDiag, Params: map[string]string{"diag_level": "2"}}
	if err := st.EnqueueAction(ctx, "n1", stored); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.CancelPendingAction(ctx, "act-r"); err != nil || !ok {
		t.Fatalf("CancelPendingAction = %v, %v", ok, err)
	}
	own := types.Action{ID: "act-r", Type: types.ActionRunDiag, Params: map[string]string{"diag_level": "3"}}
	waitCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	_, err := New(st, 0).Execute(waitCtx, types.Node{Name: "n1"}, own)
	if errors.Is(err, actuator.ErrStoredActionDiffers) {
		t.Fatalf("Execute = %v; a cancelled action no agent took is not a different action", err)
	}
	q, err := st.GetAction(ctx, "act-r")
	if err != nil {
		t.Fatal(err)
	}
	if q.Cancelled || q.Done || q.Action.Params["diag_level"] != "3" {
		t.Fatalf("row = %+v; want it pending with the step's own params", q)
	}
}
