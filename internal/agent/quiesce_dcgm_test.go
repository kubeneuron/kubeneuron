// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/agent/dcgm"
	"github.com/kubeneuron/kubeneuron/internal/agent/nvml"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// deadlineProber records whether each DCGM call had a deadline within
// quiesceDCGMReadTimeout.
type deadlineProber struct {
	persistenceRuntimeProber
	bounded *[]bool
}

func (p deadlineProber) DiscoverGPUs(ctx context.Context) (int, map[int]string, error) {
	p.record(ctx)
	return p.persistenceRuntimeProber.DiscoverGPUs(ctx)
}

func (p deadlineProber) PersistenceModes(ctx context.Context, ids map[int]string) (map[string]bool, error) {
	p.record(ctx)
	return p.persistenceRuntimeProber.PersistenceModes(ctx, ids)
}

func (p deadlineProber) record(ctx context.Context) {
	deadline, ok := ctx.Deadline()
	*p.bounded = append(*p.bounded, ok && time.Until(deadline) <= quiesceDCGMReadTimeout)
}

// Quiesce reads DCGM afresh, by UUID, and only while the last report found
// DCGM attested. Every failure is no reading, never an error.
func TestQuiesceReadsDCGMPersistenceModeNow(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 7, 24, 12, 0, 0, 0, time.UTC)}
	a := newTestAgent(t, "http://controller.invalid", clock, slog.New(slog.NewTextHandler(io.Discard, nil)))
	attested := staticRuntimeVersionProber{version: "gpu-operator-v24.9.2", gpus: 1}
	for _, tc := range []struct {
		name          string
		prober        runtimeVersionProber
		notAttested   bool
		uuid          string
		enabled, read bool
		calls         []string
	}{
		{name: "on", prober: persistenceRuntimeProber{staticRuntimeVersionProber: attested, modes: map[string]bool{"GPU-0001": true}},
			enabled: true, read: true, calls: []string{"discovery", "dmon"}},
		{name: "off", prober: persistenceRuntimeProber{staticRuntimeVersionProber: attested, modes: map[string]bool{"GPU-0001": false}},
			read: true, calls: []string{"discovery", "dmon"}},
		{name: "not attested", prober: persistenceRuntimeProber{staticRuntimeVersionProber: attested, modes: map[string]bool{"GPU-0001": true}},
			notAttested: true},
		{name: "no value for the GPU", prober: persistenceRuntimeProber{staticRuntimeVersionProber: attested, modes: map[string]bool{"GPU-0001": true}},
			uuid: "GPU-other", calls: []string{"discovery", "dmon"}},
		{name: "discovery maps another UUID", prober: persistenceRuntimeProber{staticRuntimeVersionProber: attested, modes: map[string]bool{"GPU-0001": true}, ids: map[int]string{0: "GPU-other"}},
			calls: []string{"discovery", "dmon"}},
		{name: "discovery failed", prober: persistenceRuntimeProber{staticRuntimeVersionProber: attested, modes: map[string]bool{"GPU-0001": true}, err: errors.New("no host engine")},
			calls: []string{"discovery"}},
		{name: "the read failed", prober: failingPersistenceRead{persistenceRuntimeProber{staticRuntimeVersionProber: attested}}},
		{name: "the read timed out", prober: timedOutPersistenceRead{persistenceRuntimeProber{staticRuntimeVersionProber: attested, modes: map[string]bool{"GPU-0001": false}}}},
		{name: "a prober without the reader", prober: attested},
		{name: "no prober"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			switch p := tc.prober.(type) {
			case persistenceRuntimeProber:
				p.calls = &calls
				tc.prober = p
			}
			a.nvidia = &nvidiaObservation{runtimeProber: tc.prober}
			a.dcgmAttested.Store(!tc.notAttested)
			uuid := tc.uuid
			if uuid == "" {
				uuid = "GPU-0001"
			}
			enabled, read := a.dcgmPersistenceModeNow(context.Background(), uuid)
			if enabled != tc.enabled || read != tc.read {
				t.Fatalf("dcgmPersistenceModeNow = (%v, %v), want (%v, %v)", enabled, read, tc.enabled, tc.read)
			}
			if len(calls) != len(tc.calls) {
				t.Fatalf("calls = %v, want %v", calls, tc.calls)
			}
			for i := range calls {
				if calls[i] != tc.calls[i] {
					t.Fatalf("calls = %v, want %v", calls, tc.calls)
				}
			}
		})
	}

	t.Run("no observation", func(t *testing.T) {
		a.nvidia = nil
		a.dcgmAttested.Store(true)
		if enabled, read := a.dcgmPersistenceModeNow(context.Background(), "GPU-0001"); enabled || read {
			t.Fatalf("dcgmPersistenceModeNow = (%v, %v), want no reading", enabled, read)
		}
	})

	t.Run("bounded", func(t *testing.T) {
		var bounded []bool
		a.nvidia = &nvidiaObservation{runtimeProber: deadlineProber{
			persistenceRuntimeProber: persistenceRuntimeProber{staticRuntimeVersionProber: attested, modes: map[string]bool{"GPU-0001": true}},
			bounded:                  &bounded,
		}}
		a.dcgmAttested.Store(true)
		if _, read := a.dcgmPersistenceModeNow(context.Background(), "GPU-0001"); !read {
			t.Fatal("want a reading")
		}
		if len(bounded) != 2 || !bounded[0] || !bounded[1] {
			t.Fatalf("deadline within %v per call = %v, want both calls bounded", quiesceDCGMReadTimeout, bounded)
		}
	})
}

// The report decides whether quiesce may read DCGM: attested, then not.
func TestNVIDIAReportSetsWhetherQuiesceReadsDCGM(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 7, 24, 12, 0, 0, 0, time.UTC)}
	a := newTestAgent(t, "http://controller.invalid", clock, slog.New(slog.NewTextHandler(io.Discard, nil)))
	for _, tc := range []struct {
		name string
		gpus int
		want bool
	}{
		{"DCGM's GPUs are the inventory's", 1, true},
		{"DCGM found other GPUs", 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a.nvidia = &nvidiaObservation{
				preflight: staticNVIDIAPreflight{report: eligibleNVIDIAPreflight(clock.Now())},
				runtimeProber: persistenceRuntimeProber{
					staticRuntimeVersionProber: staticRuntimeVersionProber{version: "gpu-operator-v24.9.2", gpus: tc.gpus},
					modes:                      map[string]bool{"GPU-0001": true},
				},
				driverVersion:  "550.54.15",
				runtimeVersion: "gpu-operator-v24.9.2",
				profileDigest:  "sha256:profile",
			}
			if _, err := a.nvidiaAcceleratorReport(context.Background()); err != nil {
				t.Fatalf("nvidiaAcceleratorReport() error = %v", err)
			}
			if got := a.dcgmAttested.Load(); got != tc.want {
				t.Fatalf("dcgmAttested = %v, want %v", got, tc.want)
			}
			if _, read := a.dcgmPersistenceModeNow(context.Background(), "GPU-0001"); read != tc.want {
				t.Fatalf("quiesce read DCGM = %v, want %v", read, tc.want)
			}
		})
	}
}

// fakeDCGMDiscovery is `dcgmi discovery -l` for one GPU, GPU-0001 at ID 0.
const fakeDCGMDiscovery = `1 GPU found.
+--------+----------------------------------------------------------------------+
| GPU ID | Device Information                                                   |
+--------+----------------------------------------------------------------------+
| 0      | Name: Tesla T4                                                       |
|        | Device UUID: GPU-0001                                                |
+--------+----------------------------------------------------------------------+
0 NvSwitches found.`

// fakeDCGM is an agent that reads DCGM through a dcgmi that answers
// discovery in full and dmon with the given shell lines.
func fakeDCGM(t *testing.T, dmon string) *Agent {
	t.Helper()
	clock := &testClock{now: time.Date(2026, 7, 24, 12, 0, 0, 0, time.UTC)}
	a := newTestAgent(t, "http://controller.invalid", clock, slog.New(slog.NewTextHandler(io.Discard, nil)))
	dcgmi := filepath.Join(t.TempDir(), "dcgmi")
	script := "#!/bin/sh\ncase \"$1\" in\ndiscovery) cat <<'EOF'\n" + fakeDCGMDiscovery + "\nEOF\n;;\ndmon)\n" + dmon + "\n;;\nesac\n"
	if err := os.WriteFile(dcgmi, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	a.nvidia = &nvidiaObservation{runtimeProber: dcgm.New(dcgmi)}
	a.dcgmAttested.Store(true)
	return a
}

// DCGM can stop while quiesce reads it: the platform half scales the GPU
// Operator's DCGM down. The agent reads DCGM through dcgmi, so an engine that
// goes away shows as what dcgmi prints and how it exits. Each way is no
// reading, never a value from a partial answer, and the read ends within its
// bound.
func TestQuiesceDCGMReadLostMidRead(t *testing.T) {
	for _, tc := range []struct {
		name, dmon string
	}{
		{name: "the connection closes after a value", dmon: `echo "#Entity   PMODE"
echo "ID"
echo "GPU 0     0"
echo "Error: Host engine connection invalid/disconnected." >&2
exit 255`},
		{name: "the connection closes mid-row", dmon: `echo "#Entity   PMODE"
echo "ID"
printf "GPU 0"
exit 255`},
		{name: "the output ends mid-row", dmon: `echo "#Entity   PMODE"
echo "ID"
printf "GPU 0"`},
		{name: "the engine stops answering", dmon: `echo "#Entity   PMODE"
exec sleep 60`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := fakeDCGM(t, tc.dmon)
			start := time.Now()
			if enabled, read := a.dcgmPersistenceModeNow(context.Background(), "GPU-0001"); enabled || read {
				t.Fatalf("dcgmPersistenceModeNow = (%v, %v), want no reading", enabled, read)
			}
			if took := time.Since(start); took >= quiesceDCGMReadTimeout {
				t.Fatalf("the read took %v, want it within %v", took, quiesceDCGMReadTimeout)
			}
		})
	}

	// The same fake answering in full is a reading: the cases above fail on
	// the lost answer, not on the fake.
	t.Run("the answer in full", func(t *testing.T) {
		a := fakeDCGM(t, `echo "#Entity   PMODE"
echo "ID"
echo "GPU 0     1"`)
		if enabled, read := a.dcgmPersistenceModeNow(context.Background(), "GPU-0001"); !enabled || !read {
			t.Fatalf("dcgmPersistenceModeNow = (%v, %v), want on, read", enabled, read)
		}
	})
}

// Quiesce reads DCGM from the action loop while the report loop reads it
// through the same prober. The prober holds only its path, endpoint and
// runner, set once; each read is its own dcgmi process. The report's cached
// reading belongs to the report loop alone, and quiesce shares with it only
// dcgmAttested, an atomic. Run with -race.
func TestQuiesceDCGMReadWhileTheReportReadsDCGM(t *testing.T) {
	a := fakeDCGM(t, `echo "#Entity   PMODE"
echo "ID"
echo "GPU 0     1"`)
	dcgmi := a.nvidia.runtimeProber.(*dcgm.Prober).Path
	script := "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'dcgmi version: 4.1.2'; exit 0; fi\nexec " + filepath.Join(filepath.Dir(dcgmi), "dcgmi.real") + " \"$@\"\n"
	if err := os.Rename(dcgmi, dcgmi+".real"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dcgmi, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	a.nvidia.preflight = staticNVIDIAPreflight{report: eligibleNVIDIAPreflight(a.now())}
	a.nvidia.driverVersion = "550.54.15"
	a.nvidia.runtimeVersion = "dcgm-4.1.2"
	a.nvidia.profileDigest = "sha256:profile"

	const rounds = 8
	var wg sync.WaitGroup
	reportErrs := make(chan error, rounds)
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range rounds {
			// Every report reads the mode afresh, not from its cache.
			a.nvidia.persistenceReadAt = time.Time{}
			report, err := a.nvidiaAcceleratorReport(context.Background())
			if err == nil && report.Devices[0].Attributes[types.DeviceAttributeNVIDIAPersistenceMode] == "" {
				err = errors.New("the report carries no persistence mode")
			}
			reportErrs <- err
		}
	}()
	quiesceReads := make(chan bool, rounds)
	go func() {
		defer wg.Done()
		for range rounds {
			enabled, read := a.dcgmPersistenceModeNow(context.Background(), "GPU-0001")
			quiesceReads <- enabled && read
		}
	}()
	wg.Wait()
	close(reportErrs)
	close(quiesceReads)
	for err := range reportErrs {
		if err != nil {
			t.Fatalf("report: %v", err)
		}
	}
	for ok := range quiesceReads {
		if !ok {
			t.Fatal("a quiesce read returned no reading, want on")
		}
	}
}

// smiOffDriver is a GPU whose nvidia-smi reads persistence mode off.
type smiOffDriver struct{ *nvml.Fake }

func (smiOffDriver) PersistenceMode(context.Context, int) (bool, error) { return false, nil }

// New hands quiesce the agent's DCGM read: with DCGM on, nvidia-smi off and
// the daemon stopped, the agent's executor refuses on the disagreement, which
// it can only see through that read.
func TestNewWiresTheDCGMReadIntoQuiesce(t *testing.T) {
	t.Setenv("KUBENEURON_DESTRUCTIVE_LAB", "1")
	dir := t.TempDir()
	// The host namespace entry answers the daemon check and the reboot probe.
	enter := filepath.Join(dir, "enter")
	if err := os.WriteFile(enter, []byte("#!/bin/sh\nshift\n[ \"$*\" = 'systemctl is-active nvidia-persistenced' ] && echo inactive\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	a, err := New(Config{
		NodeName:               "gpu-node-1",
		ControllerURL:          "http://controller.invalid",
		AllowInsecureHTTP:      true,
		SpoolPath:              dir + "/spool.jsonl",
		ActionJournalPath:      dir + "/actions.jsonl",
		HealthListenAddress:    "127.0.0.1:0",
		RegistrationInterval:   10 * time.Second,
		RegistrationStaleAfter: 30 * time.Second,
		RebootCommand:          []string{enter, "--", "reboot"},
	}, smiOffDriver{&nvml.Fake{GPUs: []types.GPUInfo{{Index: 0, UUID: "GPU-0001", Model: "test"}}}}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	withDCGM := fakeDCGM(t, `echo "#Entity   PMODE"
echo "ID"
echo "GPU 0     1"`)
	a.nvidia = withDCGM.nvidia
	a.dcgmAttested.Store(true)
	// Armed as the controller arms it; the flag needs the real nvidia-smi.
	a.armed.Store(true)

	_, err = a.executor.Execute(context.Background(), types.Action{ID: "q-1", Type: types.ActionQuiesceAcceleratorHost,
		Params: map[string]string{"gpu_index": "0", "gpu_uuid": "GPU-0001", "host_state_key": "gpu-node-1"}})
	if err == nil || !strings.Contains(err.Error(), "(nvidia-smi: off, DCGM: on)") {
		t.Fatalf("quiesce err = %v, want the refusal on DCGM's reading", err)
	}
}
