// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// drainPlaybook cordons and drains the node and runs nothing on its GPUs: its
// steps are quarantine-node and evacuate-workloads in profile terms.
func drainPlaybook() *playbook.Playbook {
	return &playbook.Playbook{Name: "cordon-and-drain", Target: "node", Steps: []playbook.Step{
		{Name: "cordon", Action: "platform.cordon"},
		{Name: "drain", Action: "platform.drain"},
	}}
}

// The runtime profile's spec.allowedActions is checked live only for a GPU
// reset. On a node selected by a profile that allows no action, a playbook
// without a reset step still cordons and drains the node, and a reboot step
// starts once approved. This test records that behaviour; it is the reproducer
// for the gap and flips once the check covers every step.
func TestAllowListIsNotCheckedForStepsOtherThanReset(t *testing.T) {
	t.Run("cordon and drain", func(t *testing.T) {
		f := newResetlessFixture(t, map[string]*playbook.Playbook{"cordon-and-drain": drainPlaybook()})
		f.profiles(t, observeOnlyProfile())
		f.readyReport(t)
		f.open(t, "inc-drain", "cordon-and-drain", false)
		for i := 0; i < 2; i++ {
			got := f.advance(t, "inc-drain")
			if got.State == types.StateNeedsHuman {
				t.Fatalf("handed over at step %d: %s", got.StepIndex, dump(trail(t, f.st, "inc-drain")))
			}
		}
		if f.platform.count("cordon ") == 0 || f.platform.count("drain ") == 0 {
			t.Fatalf("calls %v, want the cordon and drain the profile does not allow", f.platform.Calls())
		}
	})
	t.Run("reboot", func(t *testing.T) {
		f := newResetlessFixture(t, map[string]*playbook.Playbook{"reboot": rebootPlaybook()})
		f.profiles(t, observeOnlyProfile())
		f.readyReport(t)
		f.open(t, "inc-reboot", "reboot", false)
		if got := f.advance(t, "inc-reboot"); got.StepIndex != 1 {
			t.Fatalf("%s at step %d, want the cordon done: %s", got.State, got.StepIndex, dump(trail(t, f.st, "inc-reboot")))
		}
		if got := f.advance(t, "inc-reboot"); got.State != types.StateAwaitingApproval {
			t.Fatalf("%s at step %d, want the reboot waiting for approval", got.State, got.StepIndex)
		}
		if err := f.c.DecideApproval(context.Background(), "inc-reboot", "test-approver", "cli", types.ApprovalApproved, 0, "", ""); err != nil {
			t.Fatal(err)
		}
		f.advance(t, "inc-reboot")
		entries := trail(t, f.st, "inc-reboot")
		if !stepStarted(entries, "reboot") {
			t.Fatalf("the reboot step did not start: %s", dump(entries))
		}
	})
}
