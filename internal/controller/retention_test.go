// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func TestHistoryFloorIsTheLongestWindowTheControllerReads(t *testing.T) {
	long := autoSettings()
	long.NodeCooldown = 72 * time.Hour
	for _, tc := range []struct {
		name     string
		mode     recoverymode.Mode
		settings *recoverymode.Settings
		want     HistoryFloor
	}{
		{"a cooldown shorter than a day", recoverymode.Automatic, autoSettings(),
			HistoryFloor{24 * time.Hour, "training reports go to the incidents of the last 24h"}},
		{"a cooldown longer than a day", recoverymode.Automatic, long,
			HistoryFloor{72 * time.Hour, "policy " + autoPolicy + " has nodeCooldown 72h"}},
		{"no automatic policy", recoverymode.Approval, nil,
			HistoryFloor{24 * time.Hour, "training reports go to the incidents of the last 24h"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _, _ := autoFixture(t, tc.mode, tc.settings, 1)
			if got := c.HistoryFloor(context.Background()); got != tc.want {
				t.Fatalf("floor = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// Both windows are raised to the one floor, the events window too. A window
// kept forever stays so, and a longer one is left as configured.
func TestStoreRetentionRaisesEachWindowToTheFloor(t *testing.T) {
	settings := autoSettings()
	settings.NodeCooldown = 72 * time.Hour
	c, _, _ := autoFixture(t, recoverymode.Automatic, settings, 1)
	for _, tc := range []struct {
		events, incidents         time.Duration
		wantEvents, wantIncidents time.Duration
	}{
		{24 * time.Hour, 24 * time.Hour, 72 * time.Hour, 72 * time.Hour},
		{2160 * time.Hour, 0, 2160 * time.Hour, 0},
		{0, 48 * time.Hour, 0, 72 * time.Hour},
	} {
		c.ConfigureStoreRetention(tc.events, tc.incidents)
		got := c.StoreRetention(context.Background())
		if got.Events != tc.wantEvents || got.Incidents != tc.wantIncidents {
			t.Fatalf("configured events=%s incidents=%s: applied %s and %s, want %s and %s",
				tc.events, tc.incidents, got.Events, got.Incidents, tc.wantEvents, tc.wantIncidents)
		}
		if got.ConfiguredEvents != tc.events || got.ConfiguredIncidents != tc.incidents {
			t.Fatalf("configured = %s and %s, want %s and %s", got.ConfiguredEvents, got.ConfiguredIncidents, tc.events, tc.incidents)
		}
		if raised := tc.events != tc.wantEvents || tc.incidents != tc.wantIncidents; got.Raised() != raised {
			t.Fatalf("Raised() = %t for %+v", got.Raised(), got)
		}
	}
}

// The retention pass keeps what a node cooldown reads: with the incidents
// window configured shorter than the cooldown, the node's last automatic
// recovery still holds the next one.
func TestStoreRetentionKeepsWhatTheNodeCooldownReads(t *testing.T) {
	settings := autoSettings()
	settings.NodeCooldown = 72 * time.Hour
	c, st, _ := autoFixture(t, recoverymode.Automatic, settings, 8)
	c.ConfigureStoreRetention(24*time.Hour, 24*time.Hour)
	ctx := context.Background()

	first := openOn(t, c, "n1")
	if inc := step(t, c, st, first, 200); inc.State != types.StateResolved {
		t.Fatalf("first recovery: state=%s", inc.State)
	}
	// The recovery ended two days ago: within the cooldown, past the
	// configured window.
	at := func(d time.Duration) string {
		return time.Now().Add(-d).UTC().Format("2006-01-02T15:04:05.000000000Z")
	}
	if _, err := st.SQL.ExecContext(ctx, `UPDATE incidents SET opened_at=?, updated_at=?, state_changed_at=?, resolved_at=?, last_signal_at=?`,
		at(49*time.Hour), at(48*time.Hour), at(48*time.Hour), at(48*time.Hour), at(49*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SQL.ExecContext(ctx, `UPDATE audit_log SET time=?`, at(48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	var past int
	if err := st.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM incidents WHERE updated_at < ?`, at(24*time.Hour)).Scan(&past); err != nil || past != 1 {
		t.Fatalf("incidents past the configured window = %d (%v), want the first recovery", past, err)
	}

	retention := c.StoreRetention(ctx)
	if retention.Incidents != 72*time.Hour || retention.Events != 72*time.Hour {
		t.Fatalf("retention = %+v, want both windows raised to the 72h cooldown", retention)
	}
	if _, err := st.Prune(ctx, retention.Events, retention.Incidents); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetIncident(ctx, first); err != nil {
		t.Fatalf("the recovery the cooldown reads was pruned: %v", err)
	}
	again := openOn(t, c, "n1")
	if inc := step(t, c, st, again, 20); inc.State != types.StateEvaluating {
		t.Fatalf("state=%s, want the second automatic recovery of the node held by the cooldown", inc.State)
	}
}
