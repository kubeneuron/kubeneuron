// SPDX-License-Identifier: Apache-2.0

package amdhealth

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const (
	hotReading  = `[{"gpu":0,"ecc":{"total_uncorrectable_count":5},"temperature":{"hotspot":{"value":109,"unit":"C"}}}]`
	coolReading = `[{"gpu":0,"ecc":{"total_uncorrectable_count":5},"temperature":{"hotspot":{"value":60,"unit":"C"}}}]`
)

// thermalWatcher is a watcher in boot with its record at state, reading the
// hotspot from reading, as the agent builds it after a restart.
func thermalWatcher(t *testing.T, state, boot string, reading *atomic.Value) *Watcher {
	t.Helper()
	w := testWatcher(t, amdSMIOutput(t, func() []byte { return []byte(reading.Load().(string)) }))
	w.ThermalCriticalC = 100
	w.StatePath = state
	w.BootID = boot
	return w
}

// deliver polls w and reports each event as delivered, as the agent does once
// the controller accepted it or the spool holds it.
func deliver(w *Watcher, events []types.AgentEvent) []types.AgentEvent {
	for _, ev := range events {
		w.Delivered(ev)
	}
	return events
}

// A restarted agent is a new Watcher reading the same tool output. A standing
// thermal fault delivered before the restart is not sent again in the same
// boot; after a reboot it is sent once. The counter is only baselined.
func TestRestartInTheSameBootDoesNotSendAStandingLevelFaultAgain(t *testing.T) {
	state := filepath.Join(t.TempDir(), "amdhealth-sent.json")
	var reading atomic.Value
	reading.Store(hotReading)

	first := thermalWatcher(t, state, "boot-A", &reading)
	got := eventsByCode(deliver(first, first.poll(context.Background())))
	if len(got[CodeThermal]) != 1 || len(got[CodeECCUncorr]) != 0 {
		t.Fatalf("first watcher, first poll = %+v, want one thermal event and no counter event", got)
	}
	if again := first.poll(context.Background()); len(again) != 0 {
		t.Fatalf("first watcher, second poll = %+v, want silence while the reading is unchanged", again)
	}

	restarted := thermalWatcher(t, state, "boot-A", &reading)
	if got := restarted.poll(context.Background()); len(got) != 0 {
		t.Fatalf("restarted watcher, same boot = %+v, want the delivered standing fault not sent again", got)
	}

	rebooted := thermalWatcher(t, state, "boot-B", &reading)
	got = eventsByCode(deliver(rebooted, rebooted.poll(context.Background())))
	if len(got[CodeThermal]) != 1 || len(got[CodeECCUncorr]) != 0 {
		t.Fatalf("watcher after a reboot = %+v, want the standing thermal fault sent once", got)
	}
	if again := rebooted.poll(context.Background()); len(again) != 0 {
		t.Fatalf("watcher after a reboot, second poll = %+v, want silence", again)
	}
}

// The record is written only once the event was delivered: a fault the agent
// could not deliver is sent again by the restarted watcher.
func TestRestartSendsAFaultThatWasNotDeliveredAgain(t *testing.T) {
	state := filepath.Join(t.TempDir(), "amdhealth-sent.json")
	var reading atomic.Value
	reading.Store(hotReading)

	first := thermalWatcher(t, state, "boot-A", &reading)
	if got := eventsByCode(first.poll(context.Background())); len(got[CodeThermal]) != 1 {
		t.Fatalf("first watcher = %+v, want one thermal event", got)
	}
	restarted := thermalWatcher(t, state, "boot-A", &reading)
	if got := eventsByCode(restarted.poll(context.Background())); len(got[CodeThermal]) != 1 {
		t.Fatalf("restarted watcher = %+v, want the undelivered fault sent again", got)
	}
}

// A fault that cleared is dropped from the record, so when it returns, in the
// same process or after a restart, it is sent again.
func TestAStandingFaultThatClearedAndReturnedIsSentAgain(t *testing.T) {
	state := filepath.Join(t.TempDir(), "amdhealth-sent.json")
	var reading atomic.Value
	reading.Store(hotReading)

	first := thermalWatcher(t, state, "boot-A", &reading)
	deliver(first, first.poll(context.Background()))
	reading.Store(coolReading)
	if got := first.poll(context.Background()); len(got) != 0 {
		t.Fatalf("cleared reading = %+v, want no event", got)
	}
	reading.Store(hotReading)
	if got := eventsByCode(deliver(first, first.poll(context.Background()))); len(got[CodeThermal]) != 1 {
		t.Fatalf("returned fault, same process = %+v, want it sent again", got)
	}

	reading.Store(coolReading)
	first.poll(context.Background())
	restarted := thermalWatcher(t, state, "boot-A", &reading)
	reading.Store(hotReading)
	if got := eventsByCode(restarted.poll(context.Background())); len(got[CodeThermal]) != 1 {
		t.Fatalf("returned fault after a restart = %+v, want it sent again", got)
	}
}

// The same holds for a device past its bad-page threshold: a restart in the
// same boot does not send the exhausted state again, a reboot sends it once,
// and the retired-page counter is never replayed.
func TestRestartInTheSameBootDoesNotSendAnExhaustedPageBudgetAgain(t *testing.T) {
	state := filepath.Join(t.TempDir(), "amdhealth-sent.json")
	start := func(boot string) *Watcher {
		w := testWatcher(t, amdSMIOutput(t, func() []byte { return nil }))
		w.ROCmSMIPath = "rocm-smi"
		w.BadPageThreshold = 3
		w.StatePath = state
		w.BootID = boot
		return w
	}
	for _, step := range []struct {
		boot string
		want int
	}{{"boot-A", 1}, {"boot-A", 0}, {"boot-B", 1}, {"boot-B", 0}} {
		w := start(step.boot)
		got := eventsByCode(deliver(w, pollWithROCmPages(t, w, 3)))
		if len(got[CodePageRetireExhausted]) != step.want || len(got[CodePageRetire]) != 0 {
			t.Fatalf("watcher in %s = %+v, want %d exhausted events and no counter event", step.boot, got, step.want)
		}
		if again := pollWithROCmPages(t, w, 3); len(again) != 0 {
			t.Fatalf("watcher in %s, second poll = %+v, want silence", step.boot, again)
		}
	}
}

// A record that cannot be read is said once, and the watcher starts without
// it, so a standing fault is sent rather than lost; the next write replaces
// the record. A record that cannot be written is said once, and the watcher
// keeps what it delivered in memory only, as before the record existed: a
// restart sends a standing fault again.
func TestAnUnusableRecordFallsBackToMemory(t *testing.T) {
	dir := t.TempDir()
	garbled := filepath.Join(dir, "garbled.json")
	if err := os.WriteFile(garbled, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	readOnly := filepath.Join(dir, "read-only")
	if err := os.Mkdir(readOnly, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(readOnly, 0o700) })
	for name, tc := range map[string]struct {
		state        string
		afterRestart int
	}{
		"unreadable": {garbled, 0},
		"unwritable": {filepath.Join(readOnly, "amdhealth-sent.json"), 1},
	} {
		state := tc.state
		t.Run(name, func(t *testing.T) {
			var reading atomic.Value
			reading.Store(hotReading)
			var logged strings.Builder
			start := func() *Watcher {
				w := thermalWatcher(t, state, "boot-A", &reading)
				w.Logger = slog.New(slog.NewTextHandler(&logged, nil))
				return w
			}
			first := start()
			if got := eventsByCode(deliver(first, first.poll(context.Background()))); len(got[CodeThermal]) != 1 {
				t.Fatalf("first watcher = %+v, want one thermal event", got)
			}
			reading.Store(coolReading)
			deliver(first, first.poll(context.Background()))
			reading.Store(hotReading)
			deliver(first, first.poll(context.Background()))
			if n := strings.Count(logged.String(), "level=WARN"); n != 1 {
				t.Fatalf("%d warnings, want the unusable record said once:\n%s", n, logged.String())
			}
			first.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))

			restarted := start()
			if got := eventsByCode(restarted.poll(context.Background())); len(got[CodeThermal]) != tc.afterRestart {
				t.Fatalf("restarted watcher = %+v, want %d thermal events", got, tc.afterRestart)
			}
		})
	}
}
