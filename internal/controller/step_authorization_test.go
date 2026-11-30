// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// The shipped drain-and-reset asks before its drain and asks again before its
// reset, which does not say `approval: required`: a GPU reset, like every
// step on the node, waits for an approval whatever the step says.
func TestShippedDrainAndResetAsksAgainBeforeTheReset(t *testing.T) {
	books, err := playbook.LoadDir("../../configs/playbooks")
	if err != nil {
		t.Fatal(err)
	}
	if reset := books["drain-and-reset"].Steps[2]; reset.Action != "agent.gpu_reset" || reset.Approval == "required" {
		t.Fatalf("drain-and-reset step 2 is %s with approval %q, want a GPU reset that does not ask itself", reset.Action, reset.Approval)
	}
	f := newResetlessFixture(t, books)
	f.open(t, "inc-ask", "drain-and-reset", false)
	approve := func() {
		if err := f.c.DecideApproval(context.Background(), "inc-ask", "test-approver", "cli", types.ApprovalApproved, 0, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []struct {
		state types.IncidentState
		step  int
		then  func()
	}{
		{types.StateEvaluating, 1, nil},           // the cordon ran
		{types.StateAwaitingApproval, 1, approve}, // the drain asks
		{types.StateEvaluating, 2, nil},           // the drain ran
		{types.StateAwaitingApproval, 2, nil},     // the reset asks again
	} {
		got := f.advance(t, "inc-ask")
		if got.State != want.state || got.StepIndex != want.step {
			t.Fatalf("%s at step %d, want %s at step %d: %s", got.State, got.StepIndex, want.state, want.step, dump(trail(t, f.st, "inc-ask")))
		}
		if want.then != nil {
			want.then()
		}
	}
	if stepStarted(trail(t, f.st, "inc-ask"), "reset") {
		t.Fatal("the reset started without its own approval")
	}
}
