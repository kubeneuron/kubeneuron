// SPDX-License-Identifier: Apache-2.0

package nvml

import (
	"os"
	"path/filepath"
	"testing"
)

// pciBus builds /sys/bus/pci/devices with one function per address, each
// with the given vendor and class files; an empty value leaves the file out.
func pciBus(t *testing.T, functions map[string][2]string) string {
	t.Helper()
	root := t.TempDir()
	devices := filepath.Join(root, "bus", "pci", "devices")
	if err := os.MkdirAll(devices, 0o755); err != nil {
		t.Fatal(err)
	}
	for address, attributes := range functions {
		dir := filepath.Join(devices, address)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for i, name := range []string{"vendor", "class"} {
			if attributes[i] == "" {
				continue
			}
			if err := os.WriteFile(filepath.Join(dir, name), []byte(attributes[i]+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	return root
}

func TestNVIDIAGPUOnPCI(t *testing.T) {
	// The host bridge, a NIC and an NVMe controller of an ordinary node.
	cpu := map[string][2]string{
		"0000:00:00.0": {"0x8086", "0x060000"},
		"0000:00:05.0": {"0x1d0f", "0x020000"},
		"0000:00:1f.0": {"0x1d0f", "0x010802"},
	}
	with := func(address, vendor, class string) map[string][2]string {
		functions := map[string][2]string{address: {vendor, class}}
		for a, attributes := range cpu {
			functions[a] = attributes
		}
		return functions
	}
	for _, tc := range []struct {
		name      string
		functions map[string][2]string
		want      string
	}{
		{"no NVIDIA function", cpu, ""},
		// Some virtual machines have no PCI function at all, their devices
		// being on another bus.
		{"no PCI function", nil, ""},
		{"NVIDIA 3D controller", with("0000:00:1e.0", "0x10de", "0x030200"), "0000:00:1e.0"},
		{"NVIDIA VGA controller", with("0000:00:1e.0", "0x10de", "0x030000"), "0000:00:1e.0"},
		{"upper-case hex", with("0000:00:1e.0", "0x10DE", "0x030200"), "0000:00:1e.0"},
		{"NVIDIA audio function", with("0000:01:00.1", "0x10de", "0x040300"), ""},
		{"NVIDIA USB function", with("0000:01:00.2", "0x10de", "0x0c0330"), ""},
		{"NVSwitch bridge", with("0000:05:00.0", "0x10de", "0x068000"), ""},
		{"AMD GPU", with("0000:03:00.0", "0x1002", "0x038000"), ""},
		// An EC2 GPU instance also has a VGA function of Amazon's beside the
		// NVIDIA GPU.
		{"Amazon VGA function", with("0000:00:03.0", "0x1d0f", "0x030000"), ""},
		{"NVIDIA GPU beside Amazon's VGA function", map[string][2]string{
			"0000:00:03.0": {"0x1d0f", "0x030000"},
			"0000:00:1e.0": {"0x10de", "0x030200"},
		}, "0000:00:1e.0"},
		{"class of another vendor's function is not read", with("0000:03:00.0", "0x1002", ""), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NVIDIAGPUOnPCI(pciBus(t, tc.functions))
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("NVIDIAGPUOnPCI = %q, want %q", got, tc.want)
			}
		})
	}
}

// A bus that cannot be read says nothing about the node's GPUs, so the caller
// gets an error rather than "no GPU".
func TestNVIDIAGPUOnPCIUnreadable(t *testing.T) {
	for _, tc := range []struct {
		name string
		root func(t *testing.T) string
	}{
		{"no PCI bus in sysfs", func(t *testing.T) string { return t.TempDir() }},
		{"vendor not readable", func(t *testing.T) string {
			return pciBus(t, map[string][2]string{"0000:00:00.0": {"0x8086", "0x060000"}, "0000:00:1e.0": {"", "0x030200"}})
		}},
		{"class of an NVIDIA function not readable", func(t *testing.T) string {
			return pciBus(t, map[string][2]string{"0000:00:1e.0": {"0x10de", ""}})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := NVIDIAGPUOnPCI(tc.root(t)); err == nil {
				t.Fatalf("NVIDIAGPUOnPCI = %q with no error, want an error", got)
			}
		})
	}
}
