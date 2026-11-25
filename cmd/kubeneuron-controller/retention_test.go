// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/controller"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
)

// retentionRun drives runRetention with channels the test controls and reports
// each prune on pruned.
func retentionRun(t *testing.T, leading bool) (firstPass chan struct{}, tick chan time.Time, pruned chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	firstPass, tick, pruned = make(chan struct{}), make(chan time.Time), make(chan struct{}, 8)
	done := make(chan struct{})
	go func() {
		defer close(done)
		runRetention(ctx, firstPass, tick, func() bool { return leading }, func(context.Context) { pruned <- struct{}{} })
	}()
	t.Cleanup(func() { cancel(); <-done })
	return firstPass, tick, pruned
}

func expectPrune(t *testing.T, pruned chan struct{}, want bool, why string) {
	t.Helper()
	select {
	case <-pruned:
		if !want {
			t.Fatalf("retention pruned %s", why)
		}
	case <-time.After(100 * time.Millisecond):
		if want {
			t.Fatalf("retention did not prune %s", why)
		}
	}
}

// Retention must not prune before the janitors' first pass: a resolved
// incident's cordon the janitor has not yet released would lose the only row
// that says it may be released.
func TestRetentionWaitsForTheFirstJanitorPass(t *testing.T) {
	firstPass, tick, pruned := retentionRun(t, true)
	expectPrune(t, pruned, false, "before the janitors' first pass")
	close(firstPass)
	expectPrune(t, pruned, true, "after the janitors' first pass")
	tick <- time.Now()
	expectPrune(t, pruned, true, "on the next tick")
}

// A janitor pass that never completes must not stop retention for good.
func TestRetentionStartsOnTheFirstTickWithoutAJanitorPass(t *testing.T) {
	_, tick, pruned := retentionRun(t, true)
	tick <- time.Now()
	expectPrune(t, pruned, true, "on the first tick with no janitor pass")
}

func TestRetentionPrunesOnlyWhileLeading(t *testing.T) {
	firstPass, tick, pruned := retentionRun(t, false)
	close(firstPass)
	tick <- time.Now()
	expectPrune(t, pruned, false, "on a replica that does not lead")
}

// A pass prunes with the windows the controller applies, and logs once when
// the floor raises them and once when it no longer does.
func TestRetentionPassPrunesWithTheAppliedWindowsAndLogsAChangeOnce(t *testing.T) {
	var logs bytes.Buffer
	current := controller.StoreRetention{
		ConfiguredEvents: 24 * time.Hour, ConfiguredIncidents: 24 * time.Hour,
		Events: 72 * time.Hour, Incidents: 72 * time.Hour,
		Floor: controller.HistoryFloor{Window: 72 * time.Hour, Reason: "policy gpu-repair has nodeCooldown 72h"},
	}
	var pruned [][2]time.Duration
	pass := &retentionPass{
		retention: func(context.Context) controller.StoreRetention { return current },
		prune: func(_ context.Context, events, incidents time.Duration) (sqlcore.PruneStats, error) {
			pruned = append(pruned, [2]time.Duration{events, incidents})
			return sqlcore.PruneStats{}, nil
		},
		log: slog.New(slog.NewTextHandler(&logs, nil)),
	}
	ctx := context.Background()
	pass.run(ctx)
	pass.run(ctx)
	current = controller.StoreRetention{
		ConfiguredEvents: 2160 * time.Hour, ConfiguredIncidents: 2160 * time.Hour,
		Events: 2160 * time.Hour, Incidents: 2160 * time.Hour,
		Floor: controller.HistoryFloor{Window: 72 * time.Hour, Reason: "policy gpu-repair has nodeCooldown 72h"},
	}
	pass.run(ctx)
	pass.run(ctx)

	want := [][2]time.Duration{{72 * time.Hour, 72 * time.Hour}, {72 * time.Hour, 72 * time.Hour},
		{2160 * time.Hour, 2160 * time.Hour}, {2160 * time.Hour, 2160 * time.Hour}}
	if !reflect.DeepEqual(pruned, want) {
		t.Fatalf("pruned with %v, want %v", pruned, want)
	}
	out := logs.String()
	if n := strings.Count(out, "store retention raised to the history floor"); n != 1 || !strings.Contains(out, "policy gpu-repair has nodeCooldown 72h") {
		t.Fatalf("raised lines = %d, want one naming the reason:\n%s", n, out)
	}
	if n := strings.Count(out, "store retention back to the configured windows"); n != 1 {
		t.Fatalf("back-to-configured lines = %d, want one:\n%s", n, out)
	}
}
