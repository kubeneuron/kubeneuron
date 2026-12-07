// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/agent/nvml"
	"github.com/kubeneuron/kubeneuron/internal/inventory"
)

// An agent that requires the real driver and finds no nvidia-smi stops where
// the node's PCI bus has an NVIDIA GPU or cannot be read, and says why in its
// termination message, and otherwise runs without GPUs. The child agent is
// given a plain-HTTP controller URL without --allow-insecure-http, so one
// that gets past the driver stops when it is built, before it opens anything
// on the node.
func TestRequiredDriverMissing(t *testing.T) {
	const (
		smiEnv         = "KUBENEURON_TEST_MISSING_SMI"
		sysfsEnv       = "KUBENEURON_TEST_SYSFS"
		terminationEnv = "KUBENEURON_TEST_TERMINATION_LOG"
	)
	if path := os.Getenv(smiEnv); path != "" {
		sysfsRoot, terminationLog = os.Getenv(sysfsEnv), os.Getenv(terminationEnv)
		os.Args = []string{"kubeneuron-agent", "--require-real-driver", "--nvidia-smi", path, "--controller=http://controller.invalid"}
		main()
		return
	}
	const (
		// hack/kind-agent-without-gpu.sh looks for this text in the log of
		// the agents without GPUs too.
		idle       = "; no NVIDIA GPU on the PCI bus. The agent runs without GPUs"
		gpu        = "NVIDIA GPU 0000:00:1e.0 on the PCI bus, but no nvidia-smi at "
		unreadable = ", and the PCI bus cannot be read, so the node may have an NVIDIA GPU"
		built      = "plain HTTP controller URL requires explicit insecure development mode"
	)
	cpu := map[string]string{"0000:00:00.0": "0x8086 0x060000", "0000:00:05.0": "0x1d0f 0x020000"}
	for _, tc := range []struct {
		name      string
		bus       map[string]string // nil: no PCI bus in sysfs
		exit      int
		logs, not []string
	}{
		{"NVIDIA GPU on the bus", map[string]string{"0000:00:00.0": "0x8086 0x060000", "0000:00:1e.0": "0x10de 0x030200"},
			inventory.ExitSMIMissing, []string{gpu}, []string{idle, built}},
		{"bus not readable", nil, inventory.ExitSMIMissing, []string{unreadable}, []string{idle, built}},
		{"no NVIDIA GPU on the bus", cpu, 1, []string{idle, built}, []string{gpu, unreadable}},
		{"no PCI function", map[string]string{}, 1, []string{idle, built}, []string{gpu, unreadable}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := pciBusOf(t, tc.bus)
			// The kubelet creates the file before the container starts.
			termination := filepath.Join(t.TempDir(), "termination-log")
			if err := os.WriteFile(termination, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRequiredDriverMissing$")
			cmd.Env = append(os.Environ(), smiEnv+"="+filepath.Join(t.TempDir(), "nvidia-smi"), sysfsEnv+"="+root, terminationEnv+"="+termination)
			output, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != tc.exit {
				t.Fatalf("agent: got %v, want exit %d: %s", err, tc.exit, output)
			}
			if message, err := os.ReadFile(termination); err != nil || string(message) != startRefusals[tc.exit] {
				t.Errorf("termination message = %q, %v; want %q", message, err, startRefusals[tc.exit])
			}
			for _, want := range tc.logs {
				if n := strings.Count(string(output), want); n != 1 {
					t.Errorf("agent logged %q %d times, want once: %s", want, n, output)
				}
			}
			for _, unwanted := range tc.not {
				if strings.Contains(string(output), unwanted) {
					t.Errorf("agent logged %q: %s", unwanted, output)
				}
			}
		})
	}
}

// Each refusal to start says its cause in one line of fixed text: the
// diagnostic the controller names from the exit code, and the reason, with
// no path, device address or nvidia-smi output. It is written only where the
// kubelet created the file, over what was there.
func TestStartRefusalTerminationMessage(t *testing.T) {
	for code, prefix := range map[int]string{78: "SMIMissing: ", 79: "DriverUnavailable: "} {
		message := startRefusals[code]
		if !strings.HasPrefix(message, prefix) || inventory.DiagnosticMessage(strings.TrimSuffix(prefix, ": ")) == "" ||
			strings.ContainsAny(message, "\n/") || strings.Contains(message, "0000:") || len(message) > 200 {
			t.Errorf("exit %d: termination message %q", code, message)
		}
	}
	if len(startRefusals) != 2 || startRefusals[inventory.ExitSMIMissing] == "" || startRefusals[inventory.ExitDriverUnavailable] == "" {
		t.Fatalf("termination messages for %v", startRefusals)
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "termination-log")
	if err := os.WriteFile(log, []byte("an earlier, longer message"), 0o600); err != nil {
		t.Fatal(err)
	}
	recordTermination(log, "why")
	if got, err := os.ReadFile(log); err != nil || string(got) != "why" {
		t.Fatalf("termination log = %q, %v; want why", got, err)
	}
	missing := filepath.Join(dir, "absent")
	recordTermination(missing, "why")
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("outside a Pod nothing is written, got %v", err)
	}
}

// pciBusOf builds bus/pci/devices under a new sysfs root with one function
// per address, given as "vendor class"; a nil bus leaves the bus out.
func pciBusOf(t *testing.T, bus map[string]string) string {
	t.Helper()
	root := t.TempDir()
	if bus == nil {
		return root
	}
	devices := filepath.Join(root, "bus", "pci", "devices")
	if err := os.MkdirAll(devices, 0o755); err != nil {
		t.Fatal(err)
	}
	for address, attributes := range bus {
		vendor, class, _ := strings.Cut(attributes, " ")
		dir := filepath.Join(devices, address)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for name, value := range map[string]string{"vendor": vendor, "class": class} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(value+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	return root
}

// The driver an agent without nvidia-smi ends on, per path to it. The
// operator renders the agent's flags: node-level actions on and no
// spec.agent.hostTooling (P1) and deviceAccess None (P3) render no driver
// flag, node-level actions off with deviceAccess NvidiaRuntime (P2) renders
// --nvidia-runtime-devices, and host tooling with node-level actions
// renders --require-real-driver (internal/operator/resources.go). None of
// them ends on the fake driver, which passes every idle check and reset:
// where the PCI bus lists no NVIDIA GPU they end on NoGPU, and otherwise on
// NoDriver, which refuses every step on a device and names the missing
// nvidia-smi (on P1 also spec.agent.hostTooling, which is to be set), or the
// agent does not start. Only -fake-gpu takes the fake
// driver.
func TestSelectDriverWithoutSMI(t *testing.T) {
	smi := filepath.Join(t.TempDir(), "nvidia-smi")
	cpu := map[string]string{"0000:00:00.0": "0x8086 0x060000"}
	gpu := map[string]string{"0000:00:1e.0": "0x10de 0x030200"}
	const (
		noGPU    = "NoGPU"
		noDriver = "NoDriver"
		fake     = "Fake"
		refused  = "refused"
	)
	for _, tc := range []struct {
		name  string
		flags driverFlags
		bus   map[string]string // nil: no PCI bus in sysfs
		want  string
		says  string
	}{
		{"P1 node-level actions, no NVIDIA GPU", driverFlags{nodeActions: true}, cpu, noGPU, "no NVIDIA GPU on this node"},
		{"P1 node-level actions, NVIDIA GPU", driverFlags{nodeActions: true}, gpu, noDriver, "no nvidia-smi at " + smi + ": set spec.agent.hostTooling"},
		{"P1 node-level actions, bus not readable", driverFlags{nodeActions: true}, nil, noDriver, "no nvidia-smi at " + smi + ": set spec.agent.hostTooling"},
		{"P3 no driver flag, no NVIDIA GPU", driverFlags{}, cpu, noGPU, "no NVIDIA GPU on this node"},
		{"P3 no driver flag, NVIDIA GPU", driverFlags{}, gpu, noDriver, "no nvidia-smi at " + smi},
		{"P3 no driver flag, bus not readable", driverFlags{}, nil, noDriver, "no nvidia-smi at " + smi},
		{"P2 runtime devices, no NVIDIA GPU", driverFlags{runtimeDevices: true}, cpu, noGPU, "no NVIDIA GPU on this node"},
		{"P2 runtime devices, NVIDIA GPU", driverFlags{runtimeDevices: true}, gpu, noDriver, "the container runtime injected no nvidia-smi"},
		{"P2 runtime devices, bus not readable", driverFlags{runtimeDevices: true}, nil, noDriver, "the container runtime injected no nvidia-smi"},
		{"require real driver, no NVIDIA GPU", driverFlags{requireReal: true}, cpu, noGPU, "no NVIDIA GPU on this node"},
		{"require real driver, NVIDIA GPU", driverFlags{requireReal: true}, gpu, refused, ""},
		{"-fake-gpu", driverFlags{fake: true}, gpu, fake, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.flags.smiPath = smi
			driver, exit := selectDriver(slog.New(slog.NewTextHandler(io.Discard, nil)), tc.flags, pciBusOf(t, tc.bus))
			var got string
			switch driver.(type) {
			case nvml.NoGPU:
				got = noGPU
			case nvml.NoDriver:
				got = noDriver
			case *nvml.Fake:
				got = fake
			case nil:
				if exit == inventory.ExitSMIMissing {
					got = refused
				}
			}
			if got != tc.want || (driver != nil && exit != 0) {
				t.Fatalf("driver = %#v, exit %d; want %s", driver, exit, tc.want)
			}
			if tc.says == "" {
				return
			}
			if gpus, err := driver.ListGPUs(context.Background()); err != nil || len(gpus) != 0 {
				t.Fatalf("ListGPUs = %v, %v; want none", gpus, err)
			}
			for name, err := range map[string]error{
				"EnsureIdle": driver.EnsureIdle(context.Background(), 0),
				"ResetGPU":   driver.ResetGPU(context.Background(), 0),
			} {
				if err == nil || !strings.HasSuffix(err.Error(), tc.says) {
					t.Errorf("%s = %v, want a refusal ending in %q", name, err, tc.says)
				}
			}
		})
	}
}

// Without --require-real-driver, an agent that finds no nvidia-smi, by
// default or with --nvidia-runtime-devices, starts without the fake driver.
// The child agent stops when it is built, as in TestRequiredDriverMissing.
func TestAgentWithoutSMIStartsWithoutTheFakeDriver(t *testing.T) {
	const (
		smiEnv   = "KUBENEURON_TEST_NO_SMI"
		sysfsEnv = "KUBENEURON_TEST_NO_SMI_SYSFS"
		modeEnv  = "KUBENEURON_TEST_NO_SMI_MODE"
	)
	if path := os.Getenv(smiEnv); path != "" {
		sysfsRoot = os.Getenv(sysfsEnv)
		os.Args = []string{"kubeneuron-agent", "--nvidia-smi", path, "--controller=http://controller.invalid"}
		if os.Getenv(modeEnv) == "runtime" {
			os.Args = append(os.Args, "--nvidia-runtime-devices")
		}
		main()
		return
	}
	const built = "plain HTTP controller URL requires explicit insecure development mode"
	for _, tc := range []struct {
		name, mode string
		bus        map[string]string
		want       string
	}{
		{"default, no NVIDIA GPU", "", map[string]string{"0000:00:00.0": "0x8086 0x060000"}, "no NVIDIA GPU on the PCI bus. The agent runs without GPUs"},
		{"default, NVIDIA GPU", "", map[string]string{"0000:00:1e.0": "0x10de 0x030200"}, "the agent runs without GPUs and refuses GPU steps"},
		{"runtime devices, no NVIDIA GPU", "runtime", map[string]string{"0000:00:00.0": "0x8086 0x060000"}, "the container runtime injected no nvidia-smi"},
		{"runtime devices, NVIDIA GPU", "runtime", map[string]string{"0000:00:1e.0": "0x10de 0x030200"}, "the container runtime injected no nvidia-smi"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAgentWithoutSMIStartsWithoutTheFakeDriver$")
			cmd.Env = append(os.Environ(), smiEnv+"="+filepath.Join(t.TempDir(), "nvidia-smi"), sysfsEnv+"="+pciBusOf(t, tc.bus), modeEnv+"="+tc.mode)
			output, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				t.Fatalf("agent: got %v, want exit 1: %s", err, output)
			}
			for _, want := range []string{tc.want, built} {
				if !strings.Contains(string(output), want) {
					t.Errorf("agent did not log %q: %s", want, output)
				}
			}
			if strings.Contains(string(output), "fake GPU driver") {
				t.Errorf("agent took the fake driver: %s", output)
			}
		})
	}
}
