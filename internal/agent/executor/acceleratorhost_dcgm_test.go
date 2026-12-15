// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/agent/nvml"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// dcgmModes stands in for the agent's DCGM read. Each call takes the next
// reading; the last one repeats.
type dcgmModes struct {
	modes []bool
	read  bool
	uuids []string
}

func (d *dcgmModes) persistenceMode(_ context.Context, uuid string) (bool, bool) {
	i := len(d.uuids)
	d.uuids = append(d.uuids, uuid)
	if !d.read || len(d.modes) == 0 {
		return false, false
	}
	if i >= len(d.modes) {
		i = len(d.modes) - 1
	}
	return d.modes[i], true
}

func dcgmHostExecutor(t *testing.T, smi bool, read func(context.Context, string) (bool, bool), run *scripted) (*Executor, *uuidHostDriver) {
	t.Helper()
	old := persistenceReReadDelay
	persistenceReReadDelay = time.Millisecond
	t.Cleanup(func() { persistenceReReadDelay = old })
	t.Setenv(destructiveLabEnv, "1")
	d := &uuidHostDriver{hostDriver: &hostDriver{holdingDriver: &holdingDriver{Fake: &nvml.Fake{GPUs: []types.GPUInfo{{Index: 2, UUID: "GPU-abc"}}}}, mode: smi}}
	e := NewWithOptions(d, Options{
		EnableDestructiveActions: true,
		AcceleratorHostStatePath: t.TempDir() + "/accelerator-host-state.json",
		DCGMPersistenceMode:      read,
	})
	e.run = run.run
	return e, d
}

var dcgmQuiesceParams = map[string]string{"gpu_index": "2", "gpu_uuid": "GPU-abc", "host_state_key": "node-a"}

func dcgmQuiesce(e *Executor, id string) (*types.ActionResult, error) {
	return e.Execute(context.Background(), types.Action{ID: id, Type: types.ActionQuiesceAcceleratorHost, Params: dcgmQuiesceParams})
}

func dcgmRestore(t *testing.T, e *Executor, id string) *types.ActionResult {
	t.Helper()
	res := &types.ActionResult{}
	if err := e.dispatch(context.Background(), types.Action{ID: id, Type: types.ActionRestoreAcceleratorHost, Params: map[string]string{"host_state_key": "node-a"}}, res); err != nil {
		t.Fatalf("restore = %v", err)
	}
	return res
}

func TestQuiesceProceedsWhenDCGMAgrees(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mode       bool
		daemon     string
		quiesce    []string // host commands, by suffix
		toggles    []bool
		afterReset []string
	}{
		{name: "on", mode: true, daemon: "active",
			quiesce: []string{"systemctl is-active nvidia-persistenced", "systemctl stop nvidia-persistenced"}, toggles: []bool{false},
			afterReset: []string{"systemctl start nvidia-persistenced"}},
		{name: "off", mode: false, daemon: "inactive",
			quiesce: []string{"systemctl is-active nvidia-persistenced"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := &scripted{outputs: []string{tc.daemon, "", ""}}
			dcgm := &dcgmModes{modes: []bool{tc.mode}, read: true}
			e, d := dcgmHostExecutor(t, tc.mode, dcgm.persistenceMode, run)

			res, err := dcgmQuiesce(e, "q-"+tc.name)
			if err != nil {
				t.Fatalf("quiesce = %v", err)
			}
			if res.Output != "GPU 2 released; host persistence state quiesced" {
				t.Fatalf("output = %q, want no note when DCGM gave a reading", res.Output)
			}
			if len(dcgm.uuids) != 1 || dcgm.uuids[0] != "GPU-abc" {
				t.Fatalf("DCGM reads = %v, want one read of GPU-abc", dcgm.uuids)
			}
			assertCallSuffixes(t, run.calls, tc.quiesce)
			if !slices.Equal(d.persistence, tc.toggles) {
				t.Fatalf("persistence toggles = %v, want %v", d.persistence, tc.toggles)
			}

			if got := dcgmRestore(t, e, "r-"+tc.name).Output; got != "accelerator host state restored" {
				t.Fatalf("restore output = %q", got)
			}
			assertCallSuffixes(t, run.calls, append(tc.quiesce, tc.afterReset...))
			if tc.mode && (len(d.persistence) != 2 || !d.persistence[1]) {
				t.Fatalf("persistence toggles = %v, want it enabled again", d.persistence)
			}
		})
	}
}

func TestQuiesceRefusesWhenDCGMDisagreesTwice(t *testing.T) {
	for _, tc := range []struct {
		name      string
		smi, dcgm bool
		daemon    string
		want      string
	}{
		{name: "nvidia-smi on, DCGM off", smi: true, dcgm: false, daemon: "active", want: "(nvidia-smi: on, DCGM: off)"},
		{name: "nvidia-smi off, DCGM on, no daemon", smi: false, dcgm: true, daemon: "inactive", want: "(nvidia-smi: off, DCGM: on)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := &scripted{outputs: []string{tc.daemon, tc.daemon}}
			dcgm := &dcgmModes{modes: []bool{tc.dcgm}, read: true}
			e, d := dcgmHostExecutor(t, tc.smi, dcgm.persistenceMode, run)

			res, err := dcgmQuiesce(e, "q-refused")
			want := "quiesce_accelerator_host: nvidia-smi and DCGM report different persistence modes for GPU GPU-abc " + tc.want +
				"; no host state was changed. Check the NVIDIA driver and DCGM on the node, then retry"
			if err == nil || err.Error() != want {
				t.Fatalf("err = %v, want %q", err, want)
			}
			if res.Refusal != types.RefusalNotStarted {
				t.Fatalf("refusal = %q, want %q", res.Refusal, types.RefusalNotStarted)
			}
			// Both sources were read twice; nothing was changed in between.
			if len(dcgm.uuids) != 2 {
				t.Fatalf("DCGM reads = %v, want the one re-read", dcgm.uuids)
			}
			assertCallSuffixes(t, run.calls, []string{"systemctl is-active nvidia-persistenced", "systemctl is-active nvidia-persistenced"})
			if len(d.persistence) != 0 {
				t.Fatalf("persistence toggles = %v, want none", d.persistence)
			}
			// No snapshot was written, so restore has nothing to put back.
			if got := dcgmRestore(t, e, "r-refused").Output; got != "no accelerator host state was recorded; nothing to restore" {
				t.Fatalf("restore output = %q", got)
			}
			if len(run.calls) != 2 || len(d.persistence) != 0 {
				t.Fatalf("calls = %v, toggles = %v: restore after a refusal must change nothing", run.calls, d.persistence)
			}
		})
	}
}

func TestQuiesceProceedsWhenTheReReadAgrees(t *testing.T) {
	run := &scripted{outputs: []string{"active", "active", "", ""}}
	dcgm := &dcgmModes{modes: []bool{false, true}, read: true}
	e, d := dcgmHostExecutor(t, true, dcgm.persistenceMode, run)

	res, err := dcgmQuiesce(e, "q-reread")
	if err != nil {
		t.Fatalf("quiesce = %v", err)
	}
	if res.Output != "GPU 2 released; host persistence state quiesced" {
		t.Fatalf("output = %q", res.Output)
	}
	if len(dcgm.uuids) != 2 {
		t.Fatalf("DCGM reads = %v, want the first read and the re-read", dcgm.uuids)
	}
	assertCallSuffixes(t, run.calls, []string{"systemctl is-active nvidia-persistenced", "systemctl is-active nvidia-persistenced", "systemctl stop nvidia-persistenced"})
	if len(d.persistence) != 1 || d.persistence[0] {
		t.Fatalf("persistence toggles = %v, want it disabled", d.persistence)
	}
	dcgmRestore(t, e, "r-reread")
	if len(d.persistence) != 2 || !d.persistence[1] {
		t.Fatalf("persistence toggles = %v, want it enabled again", d.persistence)
	}
	assertCallSuffixes(t, run.calls, []string{"systemctl is-active nvidia-persistenced", "systemctl is-active nvidia-persistenced", "systemctl stop nvidia-persistenced", "systemctl start nvidia-persistenced"})
}

// DCGM can stop between the first read and the re-read: the platform half
// scales the GPU Operator's DCGM down. No reading on the re-read is no
// cross-check, not a refusal.
func TestQuiesceProceedsWhenDCGMStopsBeforeTheReRead(t *testing.T) {
	run := &scripted{outputs: []string{"active", "active", "", ""}}
	var asked []string
	read := func(_ context.Context, uuid string) (bool, bool) {
		asked = append(asked, uuid)
		return false, len(asked) == 1
	}
	e, d := dcgmHostExecutor(t, true, read, run)

	res, err := dcgmQuiesce(e, "q-lost")
	if err != nil {
		t.Fatalf("quiesce = %v, want it to proceed on nvidia-smi alone", err)
	}
	if res.Output != "GPU 2 released; host persistence state quiesced; persistence mode read by nvidia-smi only" {
		t.Fatalf("output = %q", res.Output)
	}
	if len(asked) != 2 {
		t.Fatalf("DCGM reads = %v, want the first read and the re-read", asked)
	}
	assertCallSuffixes(t, run.calls, []string{"systemctl is-active nvidia-persistenced", "systemctl is-active nvidia-persistenced", "systemctl stop nvidia-persistenced"})
	if len(d.persistence) != 1 || d.persistence[0] {
		t.Fatalf("persistence toggles = %v, want it disabled", d.persistence)
	}
	dcgmRestore(t, e, "r-lost")
	if len(d.persistence) != 2 || !d.persistence[1] {
		t.Fatalf("persistence toggles = %v, want it enabled again", d.persistence)
	}
}

// With the daemon running, nvidia-smi in the agent's container can read off
// while DCGM reads the mode the daemon holds. That is the state quiesce
// releases by stopping the daemon, not a disagreement.
func TestQuiesceProceedsWhenTheDaemonHoldsTheMode(t *testing.T) {
	run := &scripted{outputs: []string{"active", "", ""}}
	dcgm := &dcgmModes{modes: []bool{true}, read: true}
	e, d := dcgmHostExecutor(t, false, dcgm.persistenceMode, run)

	if _, err := dcgmQuiesce(e, "q-daemon"); err != nil {
		t.Fatalf("quiesce = %v", err)
	}
	if len(dcgm.uuids) != 1 {
		t.Fatalf("DCGM reads = %v, want no re-read", dcgm.uuids)
	}
	assertCallSuffixes(t, run.calls, []string{"systemctl is-active nvidia-persistenced", "systemctl stop nvidia-persistenced"})
	dcgmRestore(t, e, "r-daemon")
	assertCallSuffixes(t, run.calls, []string{"systemctl is-active nvidia-persistenced", "systemctl stop nvidia-persistenced", "systemctl start nvidia-persistenced"})
	if len(d.persistence) != 0 {
		t.Fatalf("persistence toggles = %v, want none: nvidia-smi read the mode off", d.persistence)
	}
}

func TestQuiesceWithoutADCGMReadingSaysSo(t *testing.T) {
	for _, tc := range []struct {
		name   string
		read   func(*dcgmModes) func(context.Context, string) (bool, bool)
		params map[string]string
		asked  int
	}{
		{name: "no value", read: func(d *dcgmModes) func(context.Context, string) (bool, bool) { return d.persistenceMode }, params: dcgmQuiesceParams, asked: 1},
		{name: "not configured", read: func(*dcgmModes) func(context.Context, string) (bool, bool) { return nil }, params: dcgmQuiesceParams},
		{name: "no UUID", read: func(d *dcgmModes) func(context.Context, string) (bool, bool) { return d.persistenceMode },
			params: map[string]string{"gpu_index": "2", "host_state_key": "node-a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := &scripted{outputs: []string{"active", "", ""}}
			dcgm := &dcgmModes{}
			e, d := dcgmHostExecutor(t, true, tc.read(dcgm), run)

			res := &types.ActionResult{}
			if err := e.dispatch(context.Background(), types.Action{ID: "q-none", Type: types.ActionQuiesceAcceleratorHost, Params: tc.params}, res); err != nil {
				t.Fatalf("quiesce = %v", err)
			}
			if res.Output != "GPU 2 released; host persistence state quiesced; persistence mode read by nvidia-smi only" {
				t.Fatalf("output = %q", res.Output)
			}
			if len(dcgm.uuids) != tc.asked {
				t.Fatalf("DCGM reads = %v, want %d", dcgm.uuids, tc.asked)
			}
			dcgmRestore(t, e, "r-none")
			if len(d.persistence) != 2 || d.persistence[0] || !d.persistence[1] {
				t.Fatalf("persistence toggles = %v, want [disable, enable]", d.persistence)
			}
		})
	}
}

func TestQuiesceReReadWaitEndsWithTheAction(t *testing.T) {
	run := &scripted{outputs: []string{"active"}}
	dcgm := &dcgmModes{modes: []bool{false}, read: true}
	e, d := dcgmHostExecutor(t, true, dcgm.persistenceMode, run)
	persistenceReReadDelay = time.Hour

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := e.quiesceAcceleratorHost(ctx, types.Action{ID: "q-cancel", Params: dcgmQuiesceParams}, &types.ActionResult{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the action's end", err)
	}
	if len(run.calls) != 1 || len(d.persistence) != 0 {
		t.Fatalf("calls = %v, toggles = %v, want nothing changed", run.calls, d.persistence)
	}
}

// A retry after attempt 1 stopped the daemon sees DCGM on and nvidia-smi off
// with the daemon inactive. That is attempt 1's own change, not a
// disagreement: the retry must not compare again, and must not refuse with
// "no host state was changed".
func TestQuiesceRetryAfterAPartlyCompletedQuiesceDoesNotCrossCheck(t *testing.T) {
	old := deviceReleaseWaitTimeout
	deviceReleaseWaitTimeout = 30 * time.Millisecond
	oldDelay := persistenceReReadDelay
	persistenceReReadDelay = time.Millisecond
	t.Cleanup(func() { deviceReleaseWaitTimeout, persistenceReReadDelay = old, oldDelay })
	// The daemon runs until attempt 1 stops it, and stays stopped.
	run := &scripted{outputs: []string{"active", ""}, output: "inactive"}
	dcgm := &dcgmModes{modes: []bool{true}, read: true}
	e, d := dcgmHostExecutor(t, false, dcgm.persistenceMode, run)
	d.holders = []nvml.DeviceHolder{{PID: 4242, Command: "nvidia-device-plugin"}}

	if _, err := dcgmQuiesce(e, "q-1"); err == nil || !strings.Contains(err.Error(), "is still held by 1 process(es)") {
		t.Fatalf("attempt 1 err = %v, want the device still held", err)
	}
	assertCallSuffixes(t, run.calls, []string{"systemctl is-active nvidia-persistenced", "systemctl stop nvidia-persistenced"})
	before, ok, err := e.loadAcceleratorHostState("node-a")
	if err != nil || !ok || !before.ServiceWasActive {
		t.Fatalf("snapshot after attempt 1 = %+v, %v, %v; want the daemon recorded as running", before, ok, err)
	}

	d.holders = nil
	res, err := dcgmQuiesce(e, "q-2")
	if err != nil {
		t.Fatalf("attempt 2 err = %v, want the retry to go on", err)
	}
	if res.Output != "GPU 2 released; host persistence state quiesced; persistence mode read by nvidia-smi only" {
		t.Fatalf("attempt 2 output = %q", res.Output)
	}
	if len(dcgm.uuids) != 1 {
		t.Fatalf("DCGM reads = %v, want only attempt 1's", dcgm.uuids)
	}
	after, _, err := e.loadAcceleratorHostState("node-a")
	if err != nil || after != before {
		t.Fatalf("snapshot after attempt 2 = %+v, %v; want %+v unchanged", after, err, before)
	}

	dcgmRestore(t, e, "r-1")
	assertCallSuffixes(t, run.calls, []string{"systemctl is-active nvidia-persistenced", "systemctl stop nvidia-persistenced",
		"systemctl is-active nvidia-persistenced", "systemctl start nvidia-persistenced"})
}

func assertCallSuffixes(t *testing.T, calls, want []string) {
	t.Helper()
	if len(calls) != len(want) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
	for i := range want {
		if !strings.HasSuffix(calls[i], want[i]) {
			t.Fatalf("calls = %v, want %v", calls, want)
		}
	}
}
