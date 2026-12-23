// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
)

// retentionRun drives runRetention with channels the test controls and reports
// each prune on pruned. stop ends it, after which logs may be read.
func retentionRun(t *testing.T, leading bool) (firstPass chan struct{}, tick chan time.Time, pruned chan struct{}, logs *bytes.Buffer, stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	firstPass, tick, pruned = make(chan struct{}), make(chan time.Time), make(chan struct{}, 8)
	logs = &bytes.Buffer{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		runRetention(ctx, firstPass, func() string { return "open incidents: locked" }, tick, func() bool { return leading }, func(context.Context) { pruned <- struct{}{} }, slog.New(slog.NewTextHandler(logs, nil)))
	}()
	stop = func() { cancel(); <-done }
	t.Cleanup(stop)
	return firstPass, tick, pruned, logs, stop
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
	firstPass, tick, pruned, logs, stop := retentionRun(t, true)
	expectPrune(t, pruned, false, "before the janitors' first pass")
	close(firstPass)
	expectPrune(t, pruned, true, "after the janitors' first pass")
	tick <- time.Now()
	expectPrune(t, pruned, true, "on the next tick")
	stop()
	if strings.Contains(logs.String(), "store retention waits") {
		t.Fatalf("says that it waits although no tick came before the janitors' first pass:\n%s", logs)
	}
}

// No tick stands in for the janitors' first pass. Retention says on each one
// that it still waits, and prunes as soon as the pass is done.
func TestRetentionSaysOnEveryTickThatItStillWaits(t *testing.T) {
	firstPass, tick, pruned, logs, stop := retentionRun(t, true)
	tick <- time.Now()
	tick <- time.Now()
	expectPrune(t, pruned, false, "on a tick before the janitors' first pass")
	close(firstPass)
	expectPrune(t, pruned, true, "after the janitors' first pass")
	stop()
	if n := strings.Count(logs.String(), "store retention waits"); n != 2 {
		t.Fatalf("lines that say it waits = %d, want one for each tick:\n%s", n, logs)
	}
	if n := strings.Count(logs.String(), `cause="open incidents: locked"`); n != 2 {
		t.Fatalf("lines that name what the pass could not read = %d, want each:\n%s", n, logs)
	}
}

// The janitors' first pass may complete while a tick is handled. Retention
// then starts and does not say that it waits.
func TestRetentionDoesNotSayThatItWaitsOnceThePassIsDone(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	firstPass, tick, pruned := make(chan struct{}), make(chan time.Time), make(chan struct{}, 1)
	var logs bytes.Buffer
	done := make(chan struct{})
	go func() {
		defer close(done)
		gaps := func() string { close(firstPass); return "of a pass before" }
		runRetention(ctx, firstPass, gaps, tick, func() bool { return true }, func(context.Context) { pruned <- struct{}{} }, slog.New(slog.NewTextHandler(&logs, nil)))
	}()
	tick <- time.Now()
	expectPrune(t, pruned, true, "after the janitors' first pass")
	cancel()
	<-done
	if logs.Len() != 0 {
		t.Fatalf("logged after the pass was done:\n%s", &logs)
	}
}

func TestRetentionPrunesOnlyWhileLeading(t *testing.T) {
	firstPass, tick, pruned, logs, stop := retentionRun(t, false)
	tick <- time.Now()
	close(firstPass)
	tick <- time.Now()
	expectPrune(t, pruned, false, "on a replica that does not lead")
	stop()
	if logs.Len() != 0 {
		t.Fatalf("a replica that does not lead logged:\n%s", logs)
	}
}

// A pass prunes with the windows the controller applies, and logs once when
// the floor raises them and once when it no longer does.
func TestRetentionPassPrunesWithTheAppliedWindowsAndLogsAChangeOnce(t *testing.T) {
	var logs bytes.Buffer
	current := store.Retention{
		ConfiguredEvents: 24 * time.Hour, ConfiguredIncidents: 24 * time.Hour,
		Events: 72 * time.Hour, Incidents: 72 * time.Hour,
		Floor: 72 * time.Hour, FloorReason: "policy gpu-repair has nodeCooldown 72h",
	}
	var pruned [][2]time.Duration
	pass := &retentionPass{
		retention: func(context.Context) store.Retention { return current },
		prune: func(_ context.Context, events, incidents time.Duration) (sqlcore.PruneStats, error) {
			pruned = append(pruned, [2]time.Duration{events, incidents})
			return sqlcore.PruneStats{}, nil
		},
		record: func(store.RetentionPass) {},
		log:    slog.New(slog.NewTextHandler(&logs, nil)),
	}
	ctx := context.Background()
	pass.run(ctx)
	pass.run(ctx)
	current = store.Retention{
		ConfiguredEvents: 2160 * time.Hour, ConfiguredIncidents: 2160 * time.Hour,
		Events: 2160 * time.Hour, Incidents: 2160 * time.Hour,
		Floor: 72 * time.Hour, FloorReason: "policy gpu-repair has nodeCooldown 72h",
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

// A pass records that it runs with the windows it applies and then how it
// ended, and has no deadline of its own: it runs until it is done or ctx ends.
// One that deleted something says how much and how long it took. One that ctx
// stopped says so as well, and why; one that failed on its own says so at
// error level, since the next pass is likely to fail the same way.
func TestRetentionPassRecordsHowItEndedAndLogsWhatItDeleted(t *testing.T) {
	refused := errors.New("prune audit history: FOREIGN KEY constraint failed")
	for name, tc := range map[string]struct {
		stats sqlcore.PruneStats
		stop  bool
		err   error
		state store.RetentionPassState
		log   []string
	}{
		"nothing to delete": {sqlcore.PruneStats{}, false, nil, store.RetentionPassFinished, nil},
		"deleted": {sqlcore.PruneStats{Events: 5000, Incidents: 3, Audit: 40}, false, nil, store.RetentionPassFinished,
			[]string{"level=INFO", `msg="store retention pass finished"`, "events=5000", "incidents=3", "audit=40", "took="}},
		"stopped": {sqlcore.PruneStats{Events: 10000}, true, fmt.Errorf("prune operational data: %w", context.Canceled), store.RetentionPassInterrupted,
			[]string{"level=WARN", `msg="store retention pass interrupted"`, "events=10000", "incidents=0", "took=", `err="prune operational data: context canceled"`}},
		"failed": {sqlcore.PruneStats{Events: 10000, Incidents: 500}, false, refused, store.RetentionPassFailed,
			[]string{"level=ERROR", `msg="store retention pass failed"`, "events=10000", "incidents=500", "took=", `err="prune audit history: FOREIGN KEY constraint failed"`}},
	} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			var recorded []store.RetentionPass
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			pass := &retentionPass{
				retention: func(context.Context) store.Retention {
					return store.Retention{ConfiguredEvents: 2160 * time.Hour, Events: 2160 * time.Hour,
						ConfiguredIncidents: 72 * time.Hour, Incidents: 72 * time.Hour}
				},
				prune: func(ctx context.Context, _, _ time.Duration) (sqlcore.PruneStats, error) {
					if deadline, ok := ctx.Deadline(); ok {
						t.Errorf("the pass must end by %v", deadline)
					}
					if len(recorded) != 1 || recorded[0].State != store.RetentionPassRunning {
						t.Errorf("pruning with %+v recorded, want a running pass", recorded)
					}
					if tc.stop {
						cancel()
					}
					return tc.stats, tc.err
				},
				record: func(p store.RetentionPass) { recorded = append(recorded, p) },
				log:    slog.New(slog.NewTextHandler(&logs, nil)),
			}
			before := time.Now()
			pass.run(ctx)

			if len(recorded) != 2 || recorded[1].State != tc.state {
				t.Fatalf("recorded %+v, want a running pass and then a %s one", recorded, tc.state)
			}
			for _, p := range recorded {
				if p.Events != 2160*time.Hour || p.Incidents != 72*time.Hour || p.At.Before(before) {
					t.Fatalf("recorded %+v, want the applied windows and a time of this pass", p)
				}
			}
			if recorded[1].At.Before(recorded[0].At) {
				t.Fatalf("recorded %+v, want the end after the start", recorded)
			}
			out := logs.String()
			if tc.log == nil && strings.Contains(out, "store retention pass") {
				t.Fatalf("logged a pass that deleted nothing:\n%s", out)
			}
			for _, want := range tc.log {
				if !strings.Contains(out, want) {
					t.Fatalf("log lacks %s:\n%s", want, out)
				}
			}
		})
	}
}
