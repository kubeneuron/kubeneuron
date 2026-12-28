// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// historyBook has a cooldown of an hour, and a step that disrupts, so a
// deferral of it is counted.
var historyBook = &playbook.Playbook{Name: "rig", Target: "node", Cooldown: playbook.Duration(time.Hour),
	Steps: []playbook.Step{{Name: "reboot", Action: "agent.reboot"}}}

// historyController is a controller process over st whose gate and flap
// detector start empty and keep nothing in a state store, as after a
// restart whose cooldown and flap writes were lost.
func historyController(t *testing.T, st store.Store, sink store.EventSink, flap *safety.FlapDetector) *Controller {
	t.Helper()
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{historyBook.Name: historyBook}, []playbook.Policy{
		{Name: "rig", Class: types.ClassFellOffBus, Playbook: historyBook.Name},
	})
	if err != nil {
		t.Fatal(err)
	}
	return New(st, sink, engine, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 4, MaxConcurrentReboots: 1}),
		flap, nil, nil, &recordingNotifier{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// resolveAsVerified takes the incident id from EVALUATING to RESOLVED through
// the transitions of a live recovery, and records neither the cooldown nor
// the resolution with the gate and the flap detector: the process ended
// after the RESOLVED transition committed.
func resolveAsVerified(t *testing.T, c *Controller, st store.Store, id string) {
	t.Helper()
	ctx := context.Background()
	for _, step := range []struct {
		to     types.IncidentState
		action string
	}{
		{types.StateExecuting, "reboot"},
		{types.StateVerifying, "reboot"},
		{types.StateResolved, "resolve"},
	} {
		inc, err := st.GetIncident(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.transition(ctx, inc, step.to, "system", step.action, "", nil); err != nil {
			t.Fatal(err)
		}
	}
	if inc, err := st.GetIncident(ctx, id); err != nil || inc.ResolvedAt == nil {
		t.Fatalf("incident %s = %+v (%v), want it resolved", id, inc, err)
	}
}

func openHistoryIncident(t *testing.T, st store.Store, id string, state types.IncidentState) {
	t.Helper()
	inc := rigIncident()
	inc.ID, inc.State = id, state
	if err := st.CreateIncident(context.Background(), inc); err != nil {
		t.Fatal(err)
	}
}

// A playbook's cooldown is read back from the store after a restart: a new
// incident on the target of one that resolved inside the cooldown waits for
// it, though the cooldown never reached the state store.
func TestAPlaybookCooldownHoldsAfterARestartThatLostIt(t *testing.T) {
	onEachStore(t, historyBook, "", func(t *testing.T, f *resumeFixture) {
		c1 := historyController(t, f.st, f.sink, safety.NewFlapDetector(100, time.Hour))
		resolveAsVerified(t, c1, f.st, "inc-rig")
		if c1.gate.CooldownRemaining(types.Target{Node: "n1"}, playbookCooldownAction("rig")) != 0 {
			t.Fatal("the first process recorded the cooldown")
		}

		c2 := historyController(t, f.st, f.sink, safety.NewFlapDetector(100, time.Hour))
		openHistoryIncident(t, f.st, "inc-next", types.StateEvaluating)
		c2.countGate(context.Background())
		if c2.gate.Uncounted() {
			t.Fatal("the restarted controller did not count")
		}
		remaining := c2.gate.CooldownRemaining(types.Target{Node: "n1"}, playbookCooldownAction("rig"))
		if remaining <= 50*time.Minute || remaining > time.Hour {
			t.Fatalf("cooldown remaining after the restart = %s, want most of an hour", remaining)
		}
		before := snapshotDeferrals()
		c2.reconcile(context.Background())
		assertDeferred(t, before, metrics.DeferPlaybookCooldown)
		inc, err := f.st.GetIncident(context.Background(), "inc-next")
		if err != nil {
			t.Fatal(err)
		}
		if inc.State != types.StateEvaluating || inc.StepIndex != 0 {
			t.Fatalf("the new incident is %s at step %d, want it held before its first step", inc.State, inc.StepIndex)
		}
	})
}

// The flap history is read back from the store after a restart: a pair that
// resolved and reopened before the restart, and resolved again, is flapping
// when it reopens after it, though no flap history reached the state store.
func TestFlapHistoryCountsAfterARestartThatLostIt(t *testing.T) {
	onEachStore(t, historyBook, "", func(t *testing.T, f *resumeFixture) {
		c1 := historyController(t, f.st, f.sink, safety.NewFlapDetector(100, time.Hour))
		resolveAsVerified(t, c1, f.st, "inc-rig")
		openHistoryIncident(t, f.st, "inc-second", types.StateEvaluating)
		resolveAsVerified(t, c1, f.st, "inc-second")

		c2 := historyController(t, f.st, f.sink, safety.NewFlapDetector(2, time.Hour))
		c2.countGate(context.Background())
		openHistoryIncident(t, f.st, "inc-third", types.StateOpen)
		c2.reconcile(context.Background())
		inc, err := f.st.GetIncident(context.Background(), "inc-third")
		if err != nil {
			t.Fatal(err)
		}
		if inc.State != types.StateNeedsHuman {
			t.Fatalf("the third incident is %s, want it handed over as flapping", inc.State)
		}
	})
}

// Until the store is read, an incident that may be flapping stays OPEN.
func TestAnOpenIncidentWaitsUntilTheFlapHistoryIsRead(t *testing.T) {
	onEachStore(t, historyBook, "", func(t *testing.T, f *resumeFixture) {
		c := historyController(t, f.st, f.sink, safety.NewFlapDetector(2, time.Hour))
		c.gate.SetUncounted(true)
		inc, err := f.st.GetIncident(context.Background(), "inc-rig")
		if err != nil {
			t.Fatal(err)
		}
		inc.State = types.StateOpen
		if err := c.advanceOpen(context.Background(), inc); err != nil {
			t.Fatal(err)
		}
		if got, _ := f.st.GetIncident(context.Background(), "inc-rig"); got.State != types.StateEvaluating {
			// The fixture's incident was stored in EVALUATING; advanceOpen
			// must not have written it.
			t.Fatalf("the incident moved to %s", got.State)
		}
	})
}

// These closures give no playbook cooldown. Rebuild the flap count from
// the action, including the earlier name for a vanished node, even if the
// process ended before it could record the resolution with the detector.
func TestFlapHistoryAfterRestartWithoutCooldown(t *testing.T) {
	for _, tc := range []struct {
		action string
		counts bool
	}{
		{"node-gone", true},
		{"node-replaced", true},
		{"node-unknown", true},
		{"resolve", true},
		{"resolve-unchecked", true},
		{"observe-quiet", true},
		{"agent-reports-again", true},
		{"agent-not-scheduled", false},
		{"interruption-ended", false},
		{"manual-resolve", false},
	} {
		t.Run(tc.action, func(t *testing.T) {
			onEachStore(t, historyBook, "", func(t *testing.T, f *resumeFixture) {
				ctx := t.Context()
				c, _ := f.controller()
				inc := mustIncident(t, f.st, "inc-rig")
				// A dry-run resolve counts for flapping without starting a cooldown.
				inc.DryRun = tc.action == "resolve"
				if err := c.transition(ctx, inc, types.StateResolved, "system", tc.action, "", nil); err != nil {
					t.Fatal(err)
				}
				flap := safety.NewFlapDetector(1, time.Hour)
				restarted := historyController(t, f.st, f.sink, flap)
				if err := restarted.rebuildResolvedHistory(ctx); err != nil {
					t.Fatal(err)
				}
				if got := flap.RecordReopen(inc.Target, inc.Class); got != tc.counts {
					t.Fatalf("flapping after %s = %v", tc.action, got)
				}
				if remaining := restarted.gate.CooldownRemaining(inc.Target, playbookCooldownAction(inc.Playbook)); remaining != 0 {
					t.Fatalf("cooldown after %s = %s, want none", tc.action, remaining)
				}
			})
		})
	}
}
