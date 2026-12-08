// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// floorController is a controller process over st whose playbook rig has the
// given cooldown, with a fresh gate and flap detector, as after a restart.
func floorController(t *testing.T, st *sqlite.Store, cooldown time.Duration, flap *safety.FlapDetector) *Controller {
	t.Helper()
	book := &playbook.Playbook{Name: "rig", Target: "node", Cooldown: playbook.Duration(cooldown),
		Steps: []playbook.Step{{Name: "reboot", Action: "agent.reboot"}}}
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{book.Name: book}, []playbook.Policy{
		{Name: "rig", Class: types.ClassFellOffBus, Playbook: book.Name},
	})
	if err != nil {
		t.Fatal(err)
	}
	return New(st, st, engine, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 4, MaxConcurrentReboots: 1}),
		flap, nil, nil, &recordingNotifier{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func floorStore(t *testing.T) *sqlite.Store {
	t.Helper()
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// The store retention is raised to the flap window and to the longest
// playbook cooldown, since the controller reads both back from the resolved
// incidents at start; the record of a gone node keeps to its own floor.
func TestStoreRetentionCoversTheFlapWindowAndPlaybookCooldowns(t *testing.T) {
	const day = 24 * time.Hour
	for _, tc := range []struct {
		name              string
		cooldown, flapFor time.Duration
		configured        time.Duration
		want              time.Duration
		reason            string
	}{
		{"a flap window longer than the floor", time.Hour, 3 * day, day, 3 * day,
			"the flap history is read back from the incidents of the last 72h (flapWindow)"},
		{"a cooldown longer than the flap window", 4 * day, 3 * day, day, 4 * day, "playbook rig has cooldown 96h"},
		{"both within the floor", time.Hour, time.Hour, day, day, "training reports go to the incidents of the last 24h"},
		{"a retention longer than both", 4 * day, 3 * day, 10 * day, 10 * day, "playbook rig has cooldown 96h"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := floorController(t, floorStore(t), tc.cooldown, safety.NewFlapDetector(3, tc.flapFor))
			c.ConfigureStoreRetention(tc.configured, tc.configured)
			got := c.StoreRetention(context.Background())
			if got.Incidents != tc.want || got.Events != tc.want || got.FloorReason != tc.reason {
				t.Fatalf("retention = %+v, want both windows %s for %q", got, tc.want, tc.reason)
			}
			if got.Raised() != (tc.want != tc.configured) {
				t.Fatalf("Raised() = %t for %+v", got.Raised(), got)
			}
			if floor := c.HistoryFloor(context.Background()); floor.Window != day {
				t.Fatalf("history floor = %+v, want the gone-node floor of 24h unchanged", floor)
			}
		})
	}
}

// ageResolved moves incident id and its audit back, as if it had opened
// at opened ago and resolved at resolved ago.
func ageResolved(t *testing.T, st *sqlite.Store, id string, opened, resolved time.Duration) {
	t.Helper()
	ctx := context.Background()
	at := func(d time.Duration) string { return time.Now().Add(-d).UTC().Format("2006-01-02T15:04:05.000000000Z") }
	if _, err := st.SQL.ExecContext(ctx, `UPDATE incidents SET opened_at=?, updated_at=?, state_changed_at=?, resolved_at=?, last_signal_at=? WHERE id=?`,
		at(opened), at(resolved), at(resolved), at(resolved), at(opened), id); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SQL.ExecContext(ctx, `UPDATE audit_log SET time=? WHERE incident_id=?`, at(resolved), id); err != nil {
		t.Fatal(err)
	}
}

// pruneAsConfigured runs a retention pass of c with both windows configured
// to configured, and checks that the floor raised them.
func pruneAsConfigured(t *testing.T, c *Controller, st *sqlite.Store, configured, want time.Duration) {
	t.Helper()
	ctx := context.Background()
	c.ConfigureStoreRetention(configured, configured)
	retention := c.StoreRetention(ctx)
	if retention.Incidents != want || retention.Events != want {
		t.Fatalf("retention = %+v, want both windows raised to %s", retention, want)
	}
	if _, err := st.Prune(ctx, retention.Events, retention.Incidents); err != nil {
		t.Fatal(err)
	}
}

// A resolution older than the configured retention, inside the playbook's
// cooldown, is kept by the retention pass and rebuilds the cooldown after a
// restart.
func TestRetentionKeepsWhatACooldownIsRebuiltFrom(t *testing.T) {
	st := floorStore(t)
	c1 := floorController(t, st, 72*time.Hour, safety.NewFlapDetector(100, time.Hour))
	openHistoryIncident(t, st, "inc-rig", types.StateEvaluating)
	resolveAsVerified(t, c1, st, "inc-rig")
	ageResolved(t, st, "inc-rig", 49*time.Hour, 48*time.Hour)
	pruneAsConfigured(t, c1, st, 24*time.Hour, 72*time.Hour)
	if _, err := st.GetIncident(context.Background(), "inc-rig"); err != nil {
		t.Fatalf("the resolution the cooldown is rebuilt from was pruned: %v", err)
	}

	c2 := floorController(t, st, 72*time.Hour, safety.NewFlapDetector(100, time.Hour))
	c2.countGate(context.Background())
	if c2.gate.Uncounted() {
		t.Fatal("the restarted controller did not count")
	}
	remaining := c2.gate.CooldownRemaining(types.Target{Node: "n1"}, playbookCooldownAction("rig"))
	if remaining <= 23*time.Hour || remaining > 24*time.Hour {
		t.Fatalf("cooldown remaining after the restart = %s, want about 24h", remaining)
	}
}

// Resolutions older than the configured retention, inside the flap window,
// are kept by the retention pass and still count as flapping after a
// restart.
func TestRetentionKeepsWhatTheFlapHistoryIsRebuiltFrom(t *testing.T) {
	st := floorStore(t)
	c1 := floorController(t, st, time.Hour, safety.NewFlapDetector(100, time.Hour))
	openHistoryIncident(t, st, "inc-rig", types.StateEvaluating)
	resolveAsVerified(t, c1, st, "inc-rig")
	openHistoryIncident(t, st, "inc-second", types.StateEvaluating)
	resolveAsVerified(t, c1, st, "inc-second")
	ageResolved(t, st, "inc-rig", 51*time.Hour, 50*time.Hour)
	ageResolved(t, st, "inc-second", 49*time.Hour, 48*time.Hour)

	flap := safety.NewFlapDetector(2, 72*time.Hour)
	pruneAsConfigured(t, floorController(t, st, time.Hour, flap), st, 24*time.Hour, 72*time.Hour)
	for _, id := range []string{"inc-rig", "inc-second"} {
		if _, err := st.GetIncident(context.Background(), id); err != nil {
			t.Fatalf("resolution %s the flap history is rebuilt from was pruned: %v", id, err)
		}
	}

	c2 := floorController(t, st, time.Hour, flap)
	c2.countGate(context.Background())
	openHistoryIncident(t, st, "inc-third", types.StateOpen)
	c2.reconcile(context.Background())
	inc, err := st.GetIncident(context.Background(), "inc-third")
	if err != nil {
		t.Fatal(err)
	}
	if inc.State != types.StateNeedsHuman {
		t.Fatalf("the third incident is %s, want it handed over as flapping", inc.State)
	}
}
