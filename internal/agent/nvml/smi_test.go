// SPDX-License-Identifier: Apache-2.0

package nvml

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func hasCall(calls []string, want string) bool {
	for _, c := range calls {
		if c == want {
			return true
		}
	}
	return false
}

const smiInventory = ` 0, GPU-aaaa-1111, NVIDIA H100 80GB HBM3, 00000000:3B:00.0
1, GPU-bbbb-2222, NVIDIA H100 80GB HBM3, 00000000:AF:00.0
`

// scriptedRunner returns canned output per subcommand.
type scriptedRunner struct {
	calls []string
	fail  map[string]error
}

func (s *scriptedRunner) run(_ context.Context, name string, args ...string) ([]byte, error) {
	call := strings.Join(args, " ")
	s.calls = append(s.calls, call)
	for prefix, err := range s.fail {
		if strings.HasPrefix(call, prefix) {
			return []byte("simulated failure detail"), err
		}
	}
	if strings.HasPrefix(call, "--query-gpu=index") {
		return []byte(smiInventory), nil
	}
	return nil, nil
}

func newTestSMI(fail map[string]error) (*SMI, *scriptedRunner) {
	r := &scriptedRunner{fail: fail}
	s := NewSMI("")
	s.run = r.run
	return s, r
}

func TestSMIListGPUs(t *testing.T) {
	s, _ := newTestSMI(nil)
	if err := s.Init(); err != nil {
		t.Fatal(err)
	}
	gpus, err := s.ListGPUs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(gpus) != 2 {
		t.Fatalf("gpus = %d, want 2", len(gpus))
	}
	if gpus[0].UUID != "GPU-aaaa-1111" || gpus[0].Index != 0 || !strings.Contains(gpus[0].Model, "H100") {
		t.Fatalf("gpu[0] = %+v", gpus[0])
	}
}

// The model name reaches the controller as JSON, which replaces each byte that
// is not UTF-8. The inventory holds the name as the controller does.
func TestSMIListGPUsHoldsTheModelAsTheJSONWireCarriesIt(t *testing.T) {
	raw := "test \xff\xfemodel"
	s := NewSMI("")
	s.run = func(context.Context, string, ...string) ([]byte, error) {
		return []byte(" 0, GPU-aaaa-1111, " + raw + ", 00000000:3B:00.0\n"), nil
	}
	gpus, err := s.ListGPUs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(types.GPUInfo{Model: raw})
	if err != nil {
		t.Fatal(err)
	}
	var wire types.GPUInfo
	if err := json.Unmarshal(data, &wire); err != nil {
		t.Fatal(err)
	}
	if gpus[0].Model != "test \uFFFD\uFFFDmodel" || gpus[0].Model != wire.Model {
		t.Fatalf("model %q, want %q as the JSON wire carries %q", gpus[0].Model, wire.Model, raw)
	}
}

func TestSMIGPUByPCIAddrMatchesKmsgFormat(t *testing.T) {
	s, _ := newTestSMI(nil)
	if err := s.Init(); err != nil {
		t.Fatal(err)
	}
	// kmsg prints lowercase, no function, sometimes with PCI: prefix already
	// stripped by the watcher.
	for addr, wantUUID := range map[string]string{
		"0000:3b:00": "GPU-aaaa-1111",
		"0000:af:00": "GPU-bbbb-2222",
		"3b:00":      "GPU-aaaa-1111", // domainless spelling
	} {
		gpu, err := s.GPUByPCIAddr(context.Background(), addr)
		if err != nil {
			t.Fatalf("%s: %v", addr, err)
		}
		if gpu.UUID != wantUUID {
			t.Fatalf("%s -> %s, want %s", addr, gpu.UUID, wantUUID)
		}
	}
	if _, err := s.GPUByPCIAddr(context.Background(), "0000:ff:00"); err == nil {
		t.Fatal("unknown PCI address must fail after one refresh")
	}
}

// A kernel line's address that normalizes to nothing, such as ".", names no
// GPU, also where the inventory holds a GPU whose address normalizes to
// nothing; nvidia-smi is not asked again for it.
func TestSMIGPUByPCIAddrRefusesAnAddressThatNormalizesToNothing(t *testing.T) {
	var calls int
	s := NewSMI("")
	s.run = func(context.Context, string, ...string) ([]byte, error) {
		calls++
		return []byte(" 0, GPU-aaaa-1111, test model, \n"), nil
	}
	if _, err := s.ListGPUs(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, addr := range []string{".", "", " "} {
		if gpu, err := s.GPUByPCIAddr(context.Background(), addr); err == nil {
			t.Fatalf("%q resolved to %+v", addr, gpu)
		}
	}
	if calls != 1 {
		t.Fatalf("nvidia-smi called %d times, want once for the inventory", calls)
	}
}

func TestSMIResetAndHealthy(t *testing.T) {
	s, r := newTestSMI(nil)
	if err := s.ResetGPU(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, call := range r.calls {
		if call == "--gpu-reset -i 1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("calls = %v, want gpu-reset -i 1", r.calls)
	}
	if err := s.Healthy(context.Background()); err != nil {
		t.Fatal(err)
	}

	failing, _ := newTestSMI(map[string]error{"--query-gpu=count": errors.New("hang")})
	if err := failing.Healthy(context.Background()); err == nil || !strings.Contains(err.Error(), "simulated failure detail") {
		t.Fatalf("wedged driver probe = %v, want failure with output detail", err)
	}
}

// TestSMIRefreshImposesItsOwnDeadline is the regression for the unbounded
// nvidia-smi in the XID hot path. refresh runs on the agent's main Run loop with
// the process-lifetime context (no deadline); a driver that wedges nvidia-smi
// when a GPU falls off the bus would otherwise hang that loop forever. refresh
// must bound itself and return promptly instead.
func TestSMIRefreshImposesItsOwnDeadline(t *testing.T) {
	s := NewSMI("")
	s.queryTimeout = 20 * time.Millisecond
	// A wedged driver: nvidia-smi never returns on its own; it ends only when the
	// context refresh derived is cancelled.
	s.run = func(ctx context.Context, _ string, _ ...string) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}

	done := make(chan error, 1)
	go func() {
		// context.Background() carries NO deadline, exactly like the hot path.
		_, err := s.GPUByPCIAddr(context.Background(), "0000:3b:00")
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("GPUByPCIAddr must return a timeout error when nvidia-smi wedges, not succeed")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("GPUByPCIAddr hung well past refresh's own deadline; the main loop would be wedged")
	}
}

// TestSMIResetGPUByUUID is the regression for the reset landing on a renumbered
// neighbor: the reset must target the stable UUID, not an integer index.
func TestSMIResetGPUByUUID(t *testing.T) {
	s, r := newTestSMI(nil)
	if err := s.ResetGPUByUUID(context.Background(), "GPU-aaaa-1111"); err != nil {
		t.Fatal(err)
	}
	if !hasCall(r.calls, "--gpu-reset -i GPU-aaaa-1111") {
		t.Fatalf("calls = %v, want the reset issued by UUID", r.calls)
	}

	failing, _ := newTestSMI(map[string]error{"--gpu-reset": errors.New("reset failed")})
	if err := failing.ResetGPUByUUID(context.Background(), "GPU-bbbb-2222"); err == nil || !strings.Contains(err.Error(), "GPU-bbbb-2222") {
		t.Fatalf("failed reset = %v, want the UUID named in the error", err)
	}
}

// TestSMISetPersistenceModeScopesToTargetGPU is the regression for the node-wide
// persistence toggle: -pm must carry -i <index> so a per-GPU quiesce cannot flip
// persistence for every GPU on the node.
func TestSMISetPersistenceModeScopesToTargetGPU(t *testing.T) {
	s, r := newTestSMI(nil)
	if err := s.SetPersistenceMode(context.Background(), 2, true); err != nil {
		t.Fatal(err)
	}
	if !hasCall(r.calls, "-pm 1 -i 2") {
		t.Fatalf("calls = %v, want persistence enabled only on GPU 2", r.calls)
	}
	if err := s.SetPersistenceMode(context.Background(), 5, false); err != nil {
		t.Fatal(err)
	}
	if !hasCall(r.calls, "-pm 0 -i 5") {
		t.Fatalf("calls = %v, want persistence disabled only on GPU 5", r.calls)
	}
}

func TestSMIPartitionTopologyFailsClosed(t *testing.T) {
	for name, tc := range map[string]struct {
		output  string
		want    string
		wantErr bool
	}{
		"all disabled": {output: "Disabled\nDisabled\n", want: "none"},
		"one enabled":  {output: "Disabled\nEnabled\n", want: "mig"},
		// A MIG-incapable device (T4, V100, consumer parts) reports N/A.
		// That is evidence it cannot be partitioned, not missing evidence:
		// treating it as unknown would make every such GPU permanently
		// ineligible for a reset that requires verified topology.
		"MIG-incapable device":   {output: "[N/A]\n[N/A]\n", want: "none"},
		"lowercase n/a":          {output: "n/a\nn/a\n", want: "none"},
		"mixed N/A and disabled": {output: "[N/A]\nDisabled\n", want: "none"},
		"unrecognised state":     {output: "Weird\nWeird\n", want: "unknown"},
		"partial device list":    {output: "Disabled\n", want: "unknown", wantErr: true},
		"partial list sees MIG":  {output: "Enabled\n", want: "mig"},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := newTestSMI(nil)
			s.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
				if strings.HasPrefix(strings.Join(args, " "), "--query-gpu=index") {
					return []byte(smiInventory), nil
				}
				if strings.HasPrefix(strings.Join(args, " "), "--query-gpu=mig.mode.current") {
					return []byte(tc.output), nil
				}
				return nil, nil
			}
			if err := s.Init(); err != nil {
				t.Fatal(err)
			}
			got, err := s.PartitionTopology(context.Background())
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Fatalf("PartitionTopology() = %q, %v; want %q, error=%t", got, err, tc.want, tc.wantErr)
			}
		})
	}

	s, _ := newTestSMI(map[string]error{"--query-gpu=mig.mode.current": errors.New("query failed")})
	got, err := s.PartitionTopology(context.Background())
	if err == nil || got != "unknown" || !strings.Contains(err.Error(), "simulated failure detail") {
		t.Fatalf("failed MIG probe = %q, %v; want unknown with output detail", got, err)
	}
}

func TestSMIDriverVersionRequiresCompleteUniformEvidence(t *testing.T) {
	for name, tc := range map[string]struct {
		output  string
		want    string
		wantErr bool
	}{
		"uniform": {output: "570.86.15\n570.86.15\n", want: "570.86.15"},
		"mixed":   {output: "570.86.15\n550.54.15\n", wantErr: true},
		"partial": {output: "570.86.15\n", wantErr: true},
		"missing": {output: "[N/A]\n[N/A]\n", wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := newTestSMI(nil)
			s.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
				query := strings.Join(args, " ")
				switch {
				case strings.HasPrefix(query, "--query-gpu=index"):
					return []byte(smiInventory), nil
				case strings.HasPrefix(query, "--query-gpu=driver_version"):
					return []byte(tc.output), nil
				default:
					return nil, nil
				}
			}
			got, err := s.DriverVersion(context.Background())
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Fatalf("DriverVersion() = %q, %v; want %q, error=%t", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

// TestSMIEnsureIdleByUUID is the regression for the reset preflight being bound
// to a stale index while the reset targets a UUID: the idle check must address
// the same stable UUID with -i.
func TestSMIEnsureIdleByUUID(t *testing.T) {
	var selector string
	s := NewSMI("")
	s.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		for i, a := range args {
			if a == "-i" && i+1 < len(args) {
				selector = args[i+1]
			}
		}
		return nil, nil
	}
	if err := s.EnsureIdleByUUID(context.Background(), "GPU-aaaa-1111"); err != nil {
		t.Fatal(err)
	}
	if selector != "GPU-aaaa-1111" {
		t.Fatalf("idle check -i selector = %q, want the UUID", selector)
	}

	busy := NewSMI("")
	busy.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if strings.Contains(strings.Join(args, " "), "query-compute-apps") {
			return []byte("12345\n"), nil
		}
		return nil, nil
	}
	if err := busy.EnsureIdleByUUID(context.Background(), "GPU-bbbb-2222"); err == nil ||
		!strings.Contains(err.Error(), "GPU-bbbb-2222") || !strings.Contains(err.Error(), "not idle") {
		t.Fatalf("busy GPU = %v, want a not-idle error naming the UUID", err)
	}
}

// TestSMISetPersistenceModeByUUID is the regression for restore re-applying
// persistence by a stale index: -pm must carry -i <uuid> so the toggle stays on
// the original device across an enumeration shift.
func TestSMISetPersistenceModeByUUID(t *testing.T) {
	s, r := newTestSMI(nil)
	if err := s.SetPersistenceModeByUUID(context.Background(), "GPU-aaaa-1111", true); err != nil {
		t.Fatal(err)
	}
	if !hasCall(r.calls, "-pm 1 -i GPU-aaaa-1111") {
		t.Fatalf("calls = %v, want persistence enabled by UUID", r.calls)
	}
	if err := s.SetPersistenceModeByUUID(context.Background(), "GPU-bbbb-2222", false); err != nil {
		t.Fatal(err)
	}
	if !hasCall(r.calls, "-pm 0 -i GPU-bbbb-2222") {
		t.Fatalf("calls = %v, want persistence disabled by UUID", r.calls)
	}
}

func TestSMIInitFailsWithoutGPUs(t *testing.T) {
	s, _ := newTestSMI(map[string]error{"--query-gpu=index": fmt.Errorf("no devices")})
	if err := s.Init(); err == nil {
		t.Fatal("Init must fail when nvidia-smi fails")
	}
}

func TestSMIEnsureIdle(t *testing.T) {
	// No processes: idle.
	idle, _ := newTestSMI(nil)
	if err := idle.EnsureIdle(context.Background(), 0); err != nil {
		t.Fatalf("idle GPU = %v", err)
	}

	// Compute process attached: busy.
	busy := NewSMI("")
	busy.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if strings.Contains(strings.Join(args, " "), "query-compute-apps") {
			return []byte("12345\n"), nil
		}
		return nil, nil
	}
	if err := busy.EnsureIdle(context.Background(), 0); err == nil || !strings.Contains(err.Error(), "not idle") {
		t.Fatalf("busy GPU = %v, want not-idle error", err)
	}

	// A process listed without its ID: the check cannot tell. It fails in its
	// own words and is not a not-idle refusal, alone or next to a real PID.
	for _, out := range []string{"[N/A]\n", "12345\n[N/A]\n", "[Insufficient Permissions]\n", "[N/A]\r\n", "\n123\n\n[N/A]\n"} {
		unlisted := NewSMI("")
		unlisted.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if strings.Contains(strings.Join(args, " "), "query-compute-apps") {
				return []byte(out), nil
			}
			return nil, nil
		}
		err := unlisted.EnsureIdle(context.Background(), 0)
		if want := "cannot tell whether GPU 0 is idle: the process list had a line that is not a process ID"; err == nil || err.Error() != want {
			t.Fatalf("%q: EnsureIdle = %v, want %q", out, err, want)
		}
		if errors.Is(err, ErrNotIdle) || !errors.Is(err, ErrCannotTell) {
			t.Fatalf("%q: a process without an ID must not count as spared work", out)
		}
	}

	// Blank and whitespace-only lines are no process; CRLF line ends are
	// tolerated on both outcomes.
	for out, busy := range map[string]bool{"\n": false, " \n\t\n": false, "\r\n": false, "123\r\n": true, "123\n\n 456 \n": true} {
		probe := NewSMI("")
		probe.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if strings.Contains(strings.Join(args, " "), "query-compute-apps") {
				return []byte(out), nil
			}
			return nil, nil
		}
		err := probe.EnsureIdle(context.Background(), 0)
		if busy != errors.Is(err, ErrNotIdle) || !busy && err != nil {
			t.Fatalf("%q: EnsureIdle = %v, want busy=%v", out, err, busy)
		}
	}

	// Probe failure fails closed.
	failing, _ := newTestSMI(map[string]error{"--query-compute-apps=pid": errors.New("hang")})
	if err := failing.EnsureIdle(context.Background(), 0); err == nil {
		t.Fatal("failed probe must fail closed")
	}
}

// TestPlaceholderUUIDsAreRefused covers what nvidia-smi prints when the driver
// is up but unhappy: "[N/A]" or "ERR!" in place of a value, rather than an
// error exit.
//
// Only the index used to be validated, so those placeholders became device
// identities — two GPUs sharing the UUID "[N/A]", which is then their
// registration entry, their accelerator-report device, and the target key of
// any incident opened for either. Two physical devices with one incident
// identity is the failure the whole per-device story exists to avoid.
func TestPlaceholderUUIDsAreRefused(t *testing.T) {
	for _, tc := range []struct {
		name string
		out  string
	}{
		{"not available", "0, [N/A], [N/A], 00000000:00:1E.0\n1, [N/A], [N/A], 00000000:00:1F.0\n"},
		{"error marker", "0, ERR!, ERR!, 00000000:00:1E.0\n"},
		{"empty", "0, , Tesla T4, 00000000:00:1E.0\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &SMI{run: func(context.Context, string, ...string) ([]byte, error) {
				return []byte(tc.out), nil
			}}
			if _, err := s.ListGPUs(context.Background()); err == nil {
				t.Fatal("a placeholder was accepted as a device identity; two GPUs can end up " +
					"sharing one UUID, and with it one incident")
			}
		})
	}

	// A real inventory still parses.
	s := &SMI{run: func(context.Context, string, ...string) ([]byte, error) {
		return []byte("0, GPU-aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee, Tesla T4, 00000000:00:1E.0\n"), nil
	}}
	gpus, err := s.ListGPUs(context.Background())
	if err != nil {
		t.Fatalf("a well-formed inventory was rejected: %v", err)
	}
	if len(gpus) != 1 || gpus[0].UUID != "GPU-aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee" {
		t.Fatalf("parsed %+v", gpus)
	}
}

// A negative index names no GPU: an event with index -1 is unattributed, so a
// GPU listed as -1 could never be the target of one.
func TestNegativeGPUIndexIsRefused(t *testing.T) {
	for _, out := range []string{
		"-1, GPU-aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee, Tesla T4, 00000000:00:1E.0\n",
		"0, GPU-aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee, Tesla T4, 00000000:00:1E.0\n-2, GPU-bbbbbbbb-bbbb-cccc-dddd-eeeeeeeeeeee, Tesla T4, 00000000:00:1F.0\n",
	} {
		s := &SMI{run: func(context.Context, string, ...string) ([]byte, error) {
			return []byte(out), nil
		}}
		if gpus, err := s.ListGPUs(context.Background()); err == nil {
			t.Fatalf("inventory %q parsed as %+v, want an error", out, gpus)
		}
	}
}

// The UUID reaches the controller as JSON, which replaces bytes that are not
// UTF-8: the controller would know the GPU by another UUID than the agent.
func TestUUIDThatIsNotUTF8IsRefused(t *testing.T) {
	for _, out := range []string{
		"0, GPU-aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeee\xea, Tesla T4, 00000000:00:1E.0\n",
		"0, MIG-\xff\xfe, Tesla T4, 00000000:00:1E.0\n",
	} {
		s := &SMI{run: func(context.Context, string, ...string) ([]byte, error) {
			return []byte(out), nil
		}}
		if gpus, err := s.ListGPUs(context.Background()); err == nil {
			t.Fatalf("inventory %q parsed as %+v, want an error", out, gpus)
		}
	}
}

// An agent the runtime gave no working nvidia-smi runs with no GPUs and says
// why; it never takes the fake driver, which passes every idle check, or
// stops. On a node whose PCI bus lists no NVIDIA GPU it runs with NoGPU;
// where the bus lists one or cannot be read, with NoDriver, which refuses
// every operation on a device and says what is missing.
func TestRuntimeInjectedWithoutWorkingSMI(t *testing.T) {
	dir := t.TempDir()
	broken := filepath.Join(dir, "nvidia-smi")
	if err := os.WriteFile(broken, []byte("#!/bin/sh\necho 'Failed to initialize NVML: Unknown Error' >&2\nexit 9\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cpuOnly := pciBus(t, map[string][2]string{"0000:00:00.0": {"0x8086", "0x060000"}})
	withGPU := pciBus(t, map[string][2]string{"0000:00:1e.0": {"0x10de", "0x030200"}})
	unreadable := t.TempDir()
	for name, path := range map[string]string{"not injected": filepath.Join(dir, "missing"), "injected but failing": broken} {
		for _, bus := range []struct {
			name, root string
			noGPU      bool
		}{{"no NVIDIA GPU on the bus", cpuOnly, true}, {"NVIDIA GPU on the bus", withGPU, false}, {"bus unreadable", unreadable, false}} {
			t.Run(name+"/"+bus.name, func(t *testing.T) {
				driver, why := RuntimeInjected(path, bus.root)
				if why == nil {
					t.Fatal("no reason given")
				}
				if _, fake := driver.(*Fake); fake {
					t.Fatalf("driver = %#v, want no fake driver", driver)
				}
				if err := driver.Init(); err != nil {
					t.Fatalf("the agent could not start on it: %v", err)
				}
				if gpus, err := driver.ListGPUs(context.Background()); err != nil || len(gpus) != 0 {
					t.Fatalf("ListGPUs = %v, %v; want none", gpus, err)
				}
				err := driver.EnsureIdle(context.Background(), 0)
				if !errors.Is(err, ErrNoGPU) && !errors.Is(err, ErrNoDriver) {
					t.Fatalf("EnsureIdle = %v, want a refusal for want of a device", err)
				}
				if err := driver.ResetGPU(context.Background(), 0); !errors.Is(err, ErrNoGPU) && !errors.Is(err, ErrNoDriver) {
					t.Fatalf("ResetGPU = %v, want a refusal for want of a device", err)
				}
				if _, noGPU := driver.(NoGPU); noGPU != bus.noGPU {
					t.Fatalf("driver = %#v, NoGPU %v; want NoGPU %v", driver, noGPU, bus.noGPU)
				}
				if !bus.noGPU && !strings.Contains(err.Error(), why.Error()) {
					t.Fatalf("EnsureIdle = %v, want it to say %q", err, why)
				}
			})
		}
	}
}

// TestSMIPersistenceModes reads every GPU's persistence mode by UUID from one
// query, leaves out a GPU whose mode is neither enabled nor disabled and a
// UUID listed twice, and never puts nvidia-smi's output in its error.
func TestSMIPersistenceModes(t *testing.T) {
	s := NewSMI("")
	var calls []string
	s.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args, " "))
		return []byte("GPU-aaaa-1111, Enabled\nGPU-bbbb-2222, Disabled\nGPU-cccc-3333, [N/A]\n" +
			"GPU-dddd-4444, Disabled\nGPU-dddd-4444, Enabled\nGPU-eeee-5555, Disabled\nGPU-eeee-5555, Disabled\nGPU-ffff-6666, Disabled\nno comma here\n, Enabled\n"), nil
	}
	modes, err := s.PersistenceModes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"GPU-aaaa-1111": true, "GPU-bbbb-2222": false, "GPU-ffff-6666": false}
	if fmt.Sprint(modes) != fmt.Sprint(want) {
		t.Fatalf("modes = %v, want %v", modes, want)
	}
	if len(calls) != 1 || calls[0] != "--query-gpu=uuid,persistence_mode --format=csv,noheader,nounits" {
		t.Fatalf("calls = %v, want one query of every GPU", calls)
	}

	failing, _ := newTestSMI(map[string]error{"--query-gpu=uuid,persistence_mode": errors.New("exit status 9")})
	if _, err := failing.PersistenceModes(context.Background()); err == nil || strings.Contains(err.Error(), "simulated failure detail") {
		t.Fatalf("failed query = %v, want an error without nvidia-smi's output", err)
	}
}
