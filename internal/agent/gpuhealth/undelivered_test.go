// SPDX-License-Identifier: Apache-2.0

package gpuhealth

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// dcgmWatcher reads the last XID of each GPU from *xids.
func dcgmWatcher(t *testing.T, statePath, boot string, xids *map[int]int) *Watcher {
	t.Helper()
	w := &Watcher{NodeName: "gpu-node", DCGMPath: "dcgmi", StatePath: statePath, BootID: boot}
	w.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if !isDCGM(args) {
			t.Fatalf("unexpected non-dcgm call: %v", args)
		}
		return dmonForXIDs(*xids), nil
	}
	return w
}

// An XID the agent could neither post nor spool is emitted again by the next
// poll that still reads it, and only once more after that is delivered.
func TestUndeliveredXIDIsEmittedAgain(t *testing.T) {
	xids := map[int]int{1: 79}
	w := dcgmWatcher(t, "", "", &xids)
	first := w.poll(context.Background())
	if len(first) != 1 || first[0].XID != 79 || first[0].GPUIndex != 1 {
		t.Fatalf("first poll = %+v, want one XID 79 on GPU 1", first)
	}
	w.Undelivered(first[0])
	again := w.poll(context.Background())
	if len(again) != 1 || again[0].XID != 79 || again[0].GPUIndex != 1 {
		t.Fatalf("poll after an undelivered XID = %+v, want it emitted again", again)
	}
	if got := w.poll(context.Background()); len(got) != 0 {
		t.Fatalf("poll after the XID was delivered = %+v, want none", got)
	}
}

// In durable mode the record is put back too: an XID that was not delivered is
// not recorded as emitted, so a restart in the same boot emits it as well.
func TestUndeliveredXIDIsNotRecordedAsEmitted(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "gpuhealth-state.json")
	xids := map[int]int{}
	w := dcgmWatcher(t, statePath, "boot-A", &xids)
	if got := w.poll(context.Background()); len(got) != 0 {
		t.Fatalf("clean first poll = %+v, want none", got)
	}
	xids = map[int]int{1: 79}
	got := w.poll(context.Background())
	if len(got) != 1 || got[0].XID != 79 {
		t.Fatalf("fault poll = %+v, want one XID 79", got)
	}
	w.Undelivered(got[0])

	restarted := dcgmWatcher(t, statePath, "boot-A", &xids)
	if got := restarted.poll(context.Background()); len(got) != 1 || got[0].XID != 79 || got[0].GPUIndex != 1 {
		t.Fatalf("restart in the same boot = %+v, want the undelivered XID emitted", got)
	}
	if got := w.poll(context.Background()); len(got) != 1 || got[0].XID != 79 {
		t.Fatalf("same process, next poll = %+v, want the undelivered XID emitted again", got)
	}
}

// A counter increase that was not delivered is emitted again by the next poll
// at the same value.
func TestUndeliveredCounterIncreaseIsEmittedAgain(t *testing.T) {
	fixture := "nvidia-smi-q-healthy.txt"
	w := &Watcher{NodeName: "gpu-node", NVIDIASMIPath: "nvidia-smi"}
	w.run = func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		return []byte(readFixture(t, fixture)), nil
	}
	if got := w.poll(context.Background()); len(got) != 0 {
		t.Fatalf("baseline poll = %+v, want none", got)
	}
	fixture = "nvidia-smi-q-faults.txt"
	first := w.poll(context.Background())
	if len(first) != 2 {
		t.Fatalf("increase poll = %+v, want the ECC and the remap event", first)
	}
	for _, ev := range first {
		w.Undelivered(ev)
	}
	again := w.poll(context.Background())
	if len(again) != 2 {
		t.Fatalf("poll after undelivered increases = %+v, want both emitted again", again)
	}
	for i := range again {
		if again[i].GPUIndex != first[i].GPUIndex || again[i].Fault.Code != first[i].Fault.Code {
			t.Fatalf("emitted again = %+v, want %+v", again, first)
		}
	}
	if got := w.poll(context.Background()); len(got) != 0 {
		t.Fatalf("poll after delivery = %+v, want none", got)
	}
}

// An undelivered event older than the series' last emission changes nothing:
// the newer event reports the series.
func TestUndeliveredOlderEventLeavesANewerOneAlone(t *testing.T) {
	xids := map[int]int{1: 79}
	w := dcgmWatcher(t, "", "", &xids)
	old := w.poll(context.Background())
	xids = map[int]int{1: 94}
	if got := w.poll(context.Background()); len(got) != 1 || got[0].XID != 94 {
		t.Fatalf("changed XID poll = %+v, want XID 94", got)
	}
	w.Undelivered(old[0])
	if got := w.poll(context.Background()); len(got) != 0 {
		t.Fatalf("poll after an older undelivered event = %+v, want none", got)
	}
}

// A counter that went back below an undelivered increase was reset: the
// increase is not put back, so the lower value is a new baseline and not an
// increase over the value before the undelivered one.
func TestUndeliveredIncreaseAfterACounterResetIsNotPutBack(t *testing.T) {
	fixture := readFixture(t, "nvidia-smi-q-healthy.txt")
	w := &Watcher{NodeName: "gpu-node", NVIDIASMIPath: "nvidia-smi"}
	w.run = func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		return []byte(fixture), nil
	}
	w.poll(context.Background())
	faults := readFixture(t, "nvidia-smi-q-faults.txt")
	fixture = faults
	var ecc types.AgentEvent
	for _, ev := range w.poll(context.Background()) {
		if ev.Fault != nil && ev.Fault.Code == codeECCDBE {
			ecc = ev
		}
	}
	if ecc.Fault == nil {
		t.Fatal("increase poll gave no ECC event")
	}
	// GPU 0's volatile uncorrectable ECC goes from 2 back to 1.
	fixture = strings.Replace(faults, "DRAM Uncorrectable            : 2", "DRAM Uncorrectable            : 1", 1)
	w.poll(context.Background())
	w.Undelivered(ecc)
	for _, ev := range w.poll(context.Background()) {
		if ev.Fault != nil && ev.Fault.Code == codeECCDBE {
			t.Fatalf("poll after a reset = %+v, want no ECC event", ev)
		}
	}
}
