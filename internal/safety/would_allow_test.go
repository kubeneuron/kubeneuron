// SPDX-License-Identifier: Apache-2.0

package safety

import (
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// WouldAllow and WouldAllowHeld answer as Allow and AllowHeld do, for the same
// reason, and leave the gate as it was: a step that only asked holds no slot.
func TestWouldAllowAnswersAsAllowAndReservesNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		limits  Limits
		prepare func(*Gate)
		allowed bool
	}{
		"an idle gate": {limits: Limits{MaxConcurrentRemediations: 1, MaxConcurrentReboots: 1}, allowed: true},
		"every slot taken": {limits: Limits{MaxConcurrentRemediations: 1, MaxConcurrentReboots: 1},
			prepare: func(g *Gate) { g.OccupyRemediation(target("other")) }},
		"every reboot taken": {limits: Limits{MaxConcurrentRemediations: 4, MaxConcurrentReboots: 1},
			prepare: func(g *Gate) {
				g.OccupyRemediation(target("other"))
				g.OccupyStep(target("other"), types.ActionReboot)
			}},
		"a paused gate": {limits: Limits{MaxConcurrentRemediations: 1, MaxConcurrentReboots: 1},
			prepare: func(g *Gate) { g.Pause() }},
		"a target in its cooldown": {limits: Limits{MaxConcurrentRemediations: 1, MaxConcurrentReboots: 1},
			prepare: func(g *Gate) { g.StepDone(target("node"), types.ActionReboot, time.Hour) }},
		"counts not read yet": {limits: Limits{MaxConcurrentRemediations: 1, MaxConcurrentReboots: 1},
			prepare: func(g *Gate) { g.uncounted = true }},
	} {
		t.Run(name, func(t *testing.T) {
			for _, held := range []bool{false, true} {
				g := NewGate(tc.limits)
				if tc.prepare != nil {
					tc.prepare(g)
				}
				would, allow := g.WouldAllow, g.Allow
				if held {
					would, allow = g.WouldAllowHeld, g.AllowHeld
				}
				first, second := would(target("node"), types.ActionReboot), would(target("node"), types.ActionReboot)
				got := allow(target("node"), types.ActionReboot)
				if text(first) != text(got) || text(second) != text(got) {
					t.Errorf("held %v: would answer %q, then %q; the gate answers %q", held, text(first), text(second), text(got))
				}
				if !held && (got == nil) != tc.allowed {
					t.Errorf("the gate answers %q, want allowed %v", text(got), tc.allowed)
				}
			}
		})
	}
}

func text(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
