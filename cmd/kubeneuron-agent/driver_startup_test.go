// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
			root := t.TempDir()
			if tc.bus != nil {
				devices := filepath.Join(root, "bus", "pci", "devices")
				if err := os.MkdirAll(devices, 0o755); err != nil {
					t.Fatal(err)
				}
				for address, attributes := range tc.bus {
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
			}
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
