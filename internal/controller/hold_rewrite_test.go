// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"strings"
	"testing"
	"time"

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

// A policy's hold that comes back after another hold is written again, as
// every other hold is: at most once a minute, with the same text, and not
// twice in a row.
func TestAPolicyHoldIsWrittenAgainAfterAnotherHold(t *testing.T) {
	c, st, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 8)
	first := openOn(t, c, "n1")
	if inc := step(t, c, st, first, 200); inc.State != types.StateResolved {
		t.Fatalf("first recovery: state=%s", inc.State)
	}
	id := openOn(t, c, "n1")
	step(t, c, st, id, 5)
	cooldown := "drain held by policy " + autoPolicy + ": this policy started a recovery of the node less than 1h0m0s ago"
	requireHolds(t, c, id, cooldown)

	setNodePaused(t, st, "n1", true)
	step(t, c, st, id, 5)
	requireHolds(t, c, id, cooldown)
	ageHoldRow(c, id, holdRowInterval)
	step(t, c, st, id, 5)
	requireHolds(t, c, id, cooldown, pausedHold)

	setNodePaused(t, st, "n1", false)
	step(t, c, st, id, 5)
	requireHolds(t, c, id, cooldown, pausedHold)
	ageHoldRow(c, id, holdRowInterval)
	step(t, c, st, id, 5)
	requireHolds(t, c, id, cooldown, pausedHold, cooldown)

	// The same hold as the last row is not written again, by this controller
	// or by the next one.
	ageHoldRow(c, id, holdRowInterval)
	step(t, c, st, id, 5)
	requireHolds(t, c, id, cooldown, pausedHold, cooldown)
	c.holds.reset()
	step(t, c, st, id, 5)
	ageHoldRow(c, id, holdRowInterval)
	step(t, c, st, id, 5)
	requireHolds(t, c, id, cooldown, pausedHold, cooldown)
}

// A hold for a configuration not loaded yet that comes back after another
// hold is written again with its text and the time the files failed; a later
// failure of the files is a new hold.
func TestAConfigurationHoldIsWrittenAgainAfterAnotherHold(t *testing.T) {
	c, st, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
	failReloads(c, 2, true)
	id := openOn(t, c, "n1")
	step(t, c, st, id, 5)
	files := "cordon held by policy " + autoPolicy + ": " + filesHeldReason
	requireHolds(t, c, id, files)
	since := heldRows(t, c, id)[0].Params["config_reload_failed_since"]
	if since == "" {
		t.Fatal("the hold row does not say when the files failed")
	}

	setNodePaused(t, st, "n1", true)
	ageHoldRow(c, id, holdRowInterval)
	step(t, c, st, id, 5)
	requireHolds(t, c, id, files, pausedHold)

	setNodePaused(t, st, "n1", false)
	step(t, c, st, id, 5)
	requireHolds(t, c, id, files, pausedHold)
	ageHoldRow(c, id, holdRowInterval)
	step(t, c, st, id, 5)
	requireHolds(t, c, id, files, pausedHold, files)
	if rows := heldRows(t, c, id); rows[2].Params["config_reload_failed_since"] != since {
		t.Fatalf("params %v, want the same failure time %s", rows[2].Params, since)
	}

	// The files load, then fail again later: the same text, a new time.
	loadWindows(t, c)
	later := time.Now().Add(2 * time.Second)
	for range 2 {
		c.ConfigReloadFailed(context.Background(), "digest-bad", false, later, true)
	}
	ageHoldRow(c, id, holdRowInterval)
	step(t, c, st, id, 5)
	requireHolds(t, c, id, files, pausedHold, files, files)
	if rows := heldRows(t, c, id); rows[3].Params["config_reload_failed_since"] == since {
		t.Fatalf("params %v, want the later failure's time", rows[3].Params)
	}
	ageHoldRow(c, id, holdRowInterval)
	step(t, c, st, id, 5)
	requireHolds(t, c, id, files, pausedHold, files, files)
	// Nor by the next controller, which reads the time from the row.
	c.holds.reset()
	step(t, c, st, id, 5)
	ageHoldRow(c, id, holdRowInterval)
	step(t, c, st, id, 5)
	requireHolds(t, c, id, files, pausedHold, files, files)
}
