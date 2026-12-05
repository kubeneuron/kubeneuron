// SPDX-License-Identifier: Apache-2.0

package amdhealth

import (
	"context"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
)

// eccReading is gpu 0 with uncorrectable ECC at count and a cool hotspot.
func eccReading(count int) string {
	return `[{"gpu":0,"ecc":{"total_uncorrectable_count":` + strconv.Itoa(count) +
		`},"temperature":{"hotspot":{"value":60,"unit":"C"}}}]`
}

// A standing fault the agent could neither post nor spool is emitted again by
// the next poll that still reads it, and is not recorded as delivered.
func TestUndeliveredLevelFaultIsEmittedAgain(t *testing.T) {
	state := filepath.Join(t.TempDir(), "amdhealth-sent.json")
	var reading atomic.Value
	reading.Store(hotReading)
	w := thermalWatcher(t, state, "boot-A", &reading)

	first := eventsByCode(w.poll(context.Background()))[CodeThermal]
	if len(first) != 1 {
		t.Fatalf("first poll thermal = %+v, want one event", first)
	}
	w.Undelivered(first[0])
	again := eventsByCode(deliver(w, w.poll(context.Background())))[CodeThermal]
	if len(again) != 1 || again[0].GPUIndex != first[0].GPUIndex {
		t.Fatalf("poll after an undelivered fault = %+v, want it emitted again", again)
	}
	if got := w.poll(context.Background()); len(got) != 0 {
		t.Fatalf("poll after delivery = %+v, want silence", got)
	}
}

// A counter increase that was not delivered is emitted again by the next poll
// at the same value.
func TestUndeliveredCounterIncreaseIsEmittedAgain(t *testing.T) {
	var reading atomic.Value
	reading.Store(eccReading(5))
	w := thermalWatcher(t, "", "", &reading)
	if got := w.poll(context.Background()); len(got) != 0 {
		t.Fatalf("baseline poll = %+v, want none", got)
	}
	reading.Store(eccReading(7))
	first := eventsByCode(w.poll(context.Background()))[CodeECCUncorr]
	if len(first) != 1 {
		t.Fatalf("increase poll = %+v, want one ECC event", first)
	}
	w.Undelivered(first[0])
	again := eventsByCode(w.poll(context.Background()))[CodeECCUncorr]
	if len(again) != 1 || again[0].Raw != first[0].Raw {
		t.Fatalf("poll after an undelivered increase = %+v, want %+v again", again, first)
	}
	if got := w.poll(context.Background()); len(got) != 0 {
		t.Fatalf("poll after delivery = %+v, want none", got)
	}
}

// An undelivered event older than the series' last emission changes nothing:
// the newer event reports the series.
func TestUndeliveredOlderEventLeavesANewerOneAlone(t *testing.T) {
	var reading atomic.Value
	reading.Store(eccReading(5))
	w := thermalWatcher(t, "", "", &reading)
	w.poll(context.Background())
	reading.Store(eccReading(7))
	old := eventsByCode(w.poll(context.Background()))[CodeECCUncorr]
	reading.Store(eccReading(9))
	if got := eventsByCode(w.poll(context.Background()))[CodeECCUncorr]; len(got) != 1 {
		t.Fatalf("second increase = %+v, want one ECC event", got)
	}
	w.Undelivered(old[0])
	if got := w.poll(context.Background()); len(got) != 0 {
		t.Fatalf("poll after an older undelivered event = %+v, want none", got)
	}
}

// A counter that went back below an undelivered increase was reset: the
// report is not put back, so a rise after the reset is reported.
func TestUndeliveredIncreaseAfterACounterResetIsNotPutBack(t *testing.T) {
	var reading atomic.Value
	reading.Store(eccReading(5))
	w := thermalWatcher(t, "", "", &reading)
	w.poll(context.Background())
	reading.Store(eccReading(7))
	undelivered := eventsByCode(w.poll(context.Background()))[CodeECCUncorr]
	if len(undelivered) != 1 {
		t.Fatalf("increase poll = %+v, want one ECC event", undelivered)
	}
	reading.Store(eccReading(1))
	w.poll(context.Background())
	w.Undelivered(undelivered[0])
	reading.Store(eccReading(2))
	if got := eventsByCode(w.poll(context.Background()))[CodeECCUncorr]; len(got) != 1 {
		t.Fatalf("rise after the reset = %+v, want one ECC event", got)
	}
}
