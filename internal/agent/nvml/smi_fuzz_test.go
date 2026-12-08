// SPDX-License-Identifier: Apache-2.0

package nvml

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// smiOutput is a runner that answers every nvidia-smi query with out.
func smiOutput(out string) runner {
	return func(context.Context, string, ...string) ([]byte, error) { return []byte(out), nil }
}

// The inventory takes whatever nvidia-smi prints. What it accepts is a list
// of GPUs, each with an index that is not negative, a GPU-… or MIG-… UUID and
// a model name that the JSON wire carries unchanged; the address of a kernel line resolves
// to one of them or to none, and to none where it normalizes to nothing. With
// no device directory in the sysfs, the reset capability of none of them can
// be read.
func FuzzSMIInventory(f *testing.F) {
	for _, seed := range []struct{ out, addr string }{
		{smiInventory, "0000:3b:00"},
		{smiInventory, "3b:00"},
		{"0, GPU-aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee, Tesla T4, 00000000:00:1E.0\n", "PCI:0000:00:1e"},
		{"0, [N/A], [N/A], 00000000:00:1E.0\n1, [N/A], [N/A], 00000000:00:1F.0\n", "0000:00:1e"},
		{"0, ERR!, ERR!, 00000000:00:1E.0\n", "0000:00:1e"},
		{"0, , Tesla T4, 00000000:00:1E.0\n", ""},
		{"0, GPU-aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee, Tesla T4, .\n", "."},
		{"0, GPU-aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee, Tesla \xff\xfeT4, 00000000:00:1E.0\n", "0000:00:1e"},
	} {
		f.Add(seed.out, seed.addr)
	}
	f.Fuzz(func(t *testing.T, out, addr string) {
		ctx := context.Background()
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "bus", "pci", "devices"), 0o755); err != nil {
			t.Fatal(err)
		}
		s := &SMI{SysfsRoot: root, run: smiOutput(out)}
		gpus, err := s.ListGPUs(ctx)
		if err != nil {
			if gpu, err := s.GPUByPCIAddr(ctx, addr); err == nil {
				t.Fatalf("resolved %q to %+v from an inventory that does not parse", addr, gpu)
			}
			return
		}
		if len(gpus) == 0 || len(gpus) > strings.Count(out, "\n")+1 {
			t.Fatalf("%d GPUs from %d lines", len(gpus), strings.Count(out, "\n")+1)
		}
		for _, gpu := range gpus {
			if gpu.Index < 0 {
				t.Fatalf("GPU index %d from %q", gpu.Index, out)
			}
			if !strings.HasPrefix(gpu.UUID, "GPU-") && !strings.HasPrefix(gpu.UUID, "MIG-") {
				t.Fatalf("GPU UUID %q from %q", gpu.UUID, out)
			}
			data, err := json.Marshal(gpu)
			if err != nil {
				t.Fatal(err)
			}
			var wire types.GPUInfo
			if err := json.Unmarshal(data, &wire); err != nil {
				t.Fatal(err)
			}
			if wire.UUID != gpu.UUID || wire.Index != gpu.Index || wire.Model != gpu.Model {
				t.Fatalf("the JSON wire carries GPU %d %q %q as %d %q %q", gpu.Index, gpu.UUID, gpu.Model, wire.Index, wire.UUID, wire.Model)
			}
		}
		if gpu, err := s.GPUByPCIAddr(ctx, addr); err == nil && (!slices.Contains(gpus, gpu) || types.NormalizePCIAddress(addr) == "") {
			t.Fatalf("resolved %q to %+v, which is not in the inventory %+v or names no address", addr, gpu, gpus)
		}
		for _, gpu := range gpus {
			if capability, err := s.ResetCapability(ctx, gpu.Index); err == nil {
				t.Fatalf("read the reset capability of GPU %d from %q with no device directory: %+v", gpu.Index, out, capability)
			}
		}
	})
}

// The other nvidia-smi queries each read one column. Each says what the
// column says or fails: MIG mode is "none" only where every GPU of the
// inventory reports Disabled or N/A, and "mig" only where one reports
// Enabled; the driver version is the one version every GPU reports; the
// persistence mode is Enabled or Disabled; the idle check fails as not idle
// exactly where a process is listed; and a minor number is the first one
// nvidia-smi -q prints, not negative.
func FuzzSMIQueries(f *testing.F) {
	f.Add(smiInventory, "Disabled\nDisabled\n", "550.54.15\n550.54.15\n", "Enabled\n", "", "GPU 00000000:3B:00.0\n    Minor Number                          : 0\n")
	f.Add(smiInventory, "[N/A]\n[N/A]\n", "550.54.15\n535.104.05\n", "Disabled\n", "[N/A]\n", "    Minor Number : [N/A]\n")
	f.Add(smiInventory, "Enabled\nDisabled\n", "[N/A]\n[N/A]\n", "[N/A]\n", "1234\n5678\n", "    Minor Number : 7\n    Minor Number : 3\n")
	f.Add("0, GPU-aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee, Tesla T4, 00000000:00:1E.0\n", "Disabled\n\n", "550.54.15\n", "enabled", "\n", "Minor Number : -1\n")
	f.Fuzz(func(t *testing.T, inventory, mig, driver, persistence, apps, query string) {
		ctx := context.Background()
		s := &SMI{run: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			switch args[0] {
			case "--query-gpu=index,uuid,name,pci.bus_id":
				return []byte(inventory), nil
			case "--query-gpu=mig.mode.current":
				return []byte(mig), nil
			case "--query-gpu=driver_version":
				return []byte(driver), nil
			case "--query-gpu=persistence_mode":
				return []byte(persistence), nil
			case "--query-compute-apps=pid":
				return []byte(apps), nil
			}
			return nil, errors.New("unexpected nvidia-smi call")
		}}
		gpus, inventoryErr := s.ListGPUs(ctx)

		mode, err := s.PartitionTopology(ctx)
		migModes := strings.Split(strings.TrimSpace(mig), "\n")
		switch {
		case mode != "mig" && mode != "none" && mode != "unknown":
			t.Fatalf("MIG mode %q", mode)
		case inventoryErr != nil && (mode != "unknown" || err == nil):
			t.Fatalf("MIG mode %q, %v without an inventory", mode, err)
		case mode == "mig" && !slices.ContainsFunc(migModes, func(m string) bool { return strings.EqualFold(strings.TrimSpace(m), "enabled") }):
			t.Fatalf("MIG mode mig from %q", mig)
		case mode == "none" && len(migModes) != len(gpus):
			t.Fatalf("MIG mode none from %d values for %d GPUs", len(migModes), len(gpus))
		case mode == "none" && slices.ContainsFunc(migModes, func(m string) bool {
			m = strings.ToLower(strings.TrimSpace(m))
			return m != "disabled" && m != "[n/a]" && m != "n/a"
		}):
			t.Fatalf("MIG mode none from %q", mig)
		}

		version, err := s.DriverVersion(ctx)
		if err == nil {
			versions := strings.Split(strings.TrimSpace(driver), "\n")
			if inventoryErr != nil || len(versions) != len(gpus) || version == "" || strings.EqualFold(version, "[N/A]") ||
				slices.ContainsFunc(versions, func(v string) bool { return strings.TrimSpace(v) != version }) {
				t.Fatalf("driver version %q from %q for %d GPUs", version, driver, len(gpus))
			}
		}

		enabled, err := s.PersistenceMode(ctx, 0)
		if err == nil {
			if want := map[bool]string{true: "enabled", false: "disabled"}[enabled]; strings.ToLower(strings.TrimSpace(persistence)) != want {
				t.Fatalf("persistence mode %t from %q", enabled, persistence)
			}
		}

		var listed []string
		for _, l := range strings.Split(apps, "\n") {
			if l = strings.TrimSpace(l); l != "" {
				listed = append(listed, l)
			}
		}
		idle := len(listed) == 0
		busy := !idle && !slices.ContainsFunc(listed, func(l string) bool { return !isProcessID(l) })
		if err := s.EnsureIdle(ctx, 0); busy != errors.Is(err, ErrNotIdle) || idle != (err == nil) {
			t.Fatalf("idle check %v for %q", err, apps)
		}

		minor, err := parseMinorNumber([]byte(query))
		if err == nil {
			first := ""
			for _, line := range strings.Split(query, "\n") {
				if key, value, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(key) == "Minor Number" {
					first = strings.TrimSpace(value)
					break
				}
			}
			if n, err := strconv.Atoi(first); err != nil || n != minor || minor < 0 {
				t.Fatalf("minor number %d from %q", minor, query)
			}
		}
	})
}

// The PCI bus listing names an NVIDIA GPU where a function's vendor is NVIDIA's
// and its class a display controller, whatever white space or case sysfs
// prints around them, and nothing otherwise.
func FuzzNVIDIAGPUOnPCI(f *testing.F) {
	f.Add("0x10de\n", "0x030200\n", "0x8086\n", "0x060000\n")
	f.Add("0x10de\n", "0x068000\n", "0x10de\n", "0x030000\n")
	f.Add("0x10DE", "0x0302", "0x1d0f", "0x020000")
	f.Fuzz(func(t *testing.T, vendor1, class1, vendor2, class2 string) {
		root := t.TempDir()
		functions := []struct{ name, vendor, class string }{
			{"0000:00:1e.0", vendor1, class1},
			{"0000:00:1f.0", vendor2, class2},
		}
		want := ""
		for _, fn := range functions {
			dir := filepath.Join(root, "bus", "pci", "devices", fn.name)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "vendor"), []byte(fn.vendor), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "class"), []byte(fn.class), 0o644); err != nil {
				t.Fatal(err)
			}
			if want == "" && strings.ToLower(strings.TrimSpace(fn.vendor)) == "0x10de" &&
				strings.HasPrefix(strings.ToLower(strings.TrimSpace(fn.class)), "0x03") {
				want = fn.name
			}
		}
		got, err := NVIDIAGPUOnPCI(root)
		if err != nil || got != want {
			t.Fatalf("NVIDIA GPU on the PCI bus = %q, %v; want %q", got, err, want)
		}
	})
}
