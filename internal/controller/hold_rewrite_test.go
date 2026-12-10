// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const pausedHold = "playbook cloud-replace held: the node is paused, because a GPUNodeConfig for it sets paused to true. This hold ends when that is set to false or the GPUNodeConfig is deleted."

// holdResults is the text of each recovery-held row of the incident.
func holdResults(t *testing.T, c *Controller, id string) []string {
	t.Helper()
	var got []string
	for _, r := range heldRows(t, c, id) {
		got = append(got, r.Result)
	}
	return got
}

// requireHolds fails unless the incident's hold rows are want, in order, and
// the readers show the last of them.
func requireHolds(t *testing.T, c *Controller, id string, want ...string) {
	t.Helper()
	got := holdResults(t, c, id)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("recovery-held rows:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	entries, err := c.store.AuditTrail(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if cur := types.CurrentHold(entries); cur == nil || cur.Result != want[len(want)-1] {
		t.Fatalf("current hold %+v, want %q%s", cur, want[len(want)-1], dump(entries))
	}
}

// A hold that ends at a wait for something else, and then holds the step
// again, is written again: the readers show no hold after the wait. It is not
// written within a minute of the row before the wait, by this controller or
// by the next one.
func TestAHoldAfterAWaitIsWrittenAgain(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(map[bool]string{false: "same controller", true: "next controller"}[restart], func(t *testing.T) {
			holdWaitHold(t, restart)
		})
	}
}

func holdWaitHold(t *testing.T, restart bool) {
	c, st, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
	strategy := func(s recoverymode.Strategy) {
		c.SetEngine(ladderEngine(t, recoverymode.Automatic, s, false, cordonDrainThen("cloud-replace", "platform.replace_node", "")))
	}
	strategy(recoverymode.RemoveFirst)
	setNodePaused(t, st, "n1", true)
	id := openOn(t, c, "n1")
	step(t, c, st, id, 5)
	requireHolds(t, c, id, pausedHold)

	// The pause is lifted under add-first with no recycle: nothing can
	// run, and the incident says it waits for that.
	setNodePaused(t, st, "n1", false)
	strategy("")
	step(t, c, st, id, 5)
	entries := trail(t, st, id)
	if cur := types.CurrentHold(entries); cur != nil || !auditHas(entries, "recovery-unavailable", "add-first") {
		t.Fatalf("current hold %+v, want none after the wait for a usable recovery%s", cur, dump(entries))
	}
	// The node is paused again as the policy names remove-first.
	setNodePaused(t, st, "n1", true)
	strategy(recoverymode.RemoveFirst)
	if restart {
		c.holds.reset()
	}
	if inc := step(t, c, st, id, 5); inc.State != types.StateEvaluating {
		t.Fatalf("state = %s, want the paused node held", inc.State)
	}
	if got := holdResults(t, c, id); len(got) != 1 {
		t.Fatalf("rows %q, want none within a minute of the first", got)
	}
	ageHoldRow(c, id, holdRowInterval)
	step(t, c, st, id, 5)
	requireHolds(t, c, id, pausedHold, pausedHold)
}
