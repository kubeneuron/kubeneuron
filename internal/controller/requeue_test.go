// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A step walked back by a restart under a node pause, whose action no agent
// took, runs again with the same action ID once the pause is lifted and its
// approval is given again: the agent is given the action once, and its
// result ends the step.
func TestAStepWithdrawnUntakenRunsAgainAfterTheNodePauseIsLifted(t *testing.T) {
	onEachStore(t, diagBook, recoverymode.Approval, func(t *testing.T, f *resumeFixture) {
		c1, _ := f.controller()
		id := actionID(f.startThenDie(c1, true, func(inc *types.Incident) { f.queued(inc) }))
		f.pauseNode()

		c2, _ := f.controller()
		ctx, stop := context.WithCancel(context.Background())
		defer func() { stop(); f.dead(c2) }()
		c2.reconcile(ctx)
		f.wait(func(i *types.Incident) bool { return i.State == types.StateEvaluating })
		if a := f.action(id); !a.Cancelled || a.Attempts != 0 {
			t.Fatalf("action = %+v, want withdrawn untaken", a)
		}

		n, err := f.st.GetNode(ctx, "n1")
		if err != nil {
			t.Fatal(err)
		}
		n.Paused = false
		if err := f.st.UpsertNode(ctx, n); err != nil {
			t.Fatal(err)
		}
		c2.reconcile(ctx)
		f.wait(func(i *types.Incident) bool { return i.State == types.StateAwaitingApproval })
		if err := c2.DecideApproval(ctx, "inc-rig", "alice", "cli", types.ApprovalApproved, 0, "", ""); err != nil {
			t.Fatal(err)
		}
		c2.reconcile(ctx)
		// The withdrawn row is there from the first run: wait until the step
		// queues it again.
		f.wait(func(i *types.Incident) bool { return i.State == types.StateExecuting && !f.action(id).Cancelled })
		q := claim(t, c2, "boot-1")
		if q == nil || q.Action.ID != id {
			t.Fatalf("claim after the pause was lifted = %+v, want %s", q, id)
		}
		if again := claim(t, c2, "boot-1"); again != nil {
			t.Fatalf("the agent was given %s a second time", again.Action.ID)
		}
		answer(t, c2, "boot-1", q, true)
		f.wait(func(i *types.Incident) bool { return i.State == types.StateVerifying })
		f.dead(c2)
		if a := f.action(id); !a.Done || a.Attempts != 1 {
			t.Fatalf("action = %+v, want run once", a)
		}
		if len(f.entries("quarantine")) != 0 || len(f.entries("escalate")) != 0 {
			t.Fatal("the step that ran again was counted as failed")
		}
	})
}
