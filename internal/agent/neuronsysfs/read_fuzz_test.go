// SPDX-License-Identifier: Apache-2.0

package neuronsysfs

import (
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The driver's files hold a counter or a list of component names, but what a
// read finds in them is text from the node. A device whose files hold a
// number and a list within the size limit has that number for each counter
// whose file exists, as a file or as a directory with total, and no counter
// whose file does not; its failing components are names from the closed list
// or UnknownComponent, sorted and each once. Any other text makes the device
// unreadable with a reason, never a guessed value.
func FuzzReadDevice(f *testing.F) {
	f.Add("3\n", "hbm, link_efa,hbm,something_new\n")
	f.Add("0", "")
	f.Add("lots of text from the node", "hbm")
	f.Add("5\n", strings.Repeat("hbm,", 2000))
	f.Fuzz(func(t *testing.T, counter, unhealthy string) {
		root := t.TempDir()
		writeFile(t, hw(root, 0, string(MemECCUncorrected)), counter)
		writeFile(t, hw(root, 0, string(MemECCRepairableUncorrected)+"/total"), counter)
		writeFile(t, hw(root, 0, string(SRAMECCCorrected)), counter)
		writeFile(t, hw(root, 0, "health_status/unhealthy_components"), unhealthy)
		devices, present, err := Read(root)
		if err != nil || !present || len(devices) != 1 || devices[0].Index != 0 {
			t.Fatalf("devices %+v present %v err %v", devices, present, err)
		}
		d := devices[0]
		want, parseErr := strconv.ParseUint(strings.TrimSpace(counter), 10, 64)
		if parseErr != nil || len(counter) > maxFileBytes || len(unhealthy) > maxFileBytes {
			if d.Err != ReasonUnexpectedValue || d.Counters != nil || d.Components != nil || d.HasComponents {
				t.Fatalf("device %+v from counter %q and components %q", d, counter, unhealthy)
			}
			return
		}
		if d.Err != "" || !d.HasComponents || len(d.Counters) != 3 || d.Counters[MemECCUncorrected] != want ||
			d.Counters[MemECCRepairableUncorrected] != want || d.Counters[SRAMECCCorrected] != want {
			t.Fatalf("device %+v from counter %q", d, counter)
		}
		if !slices.IsSorted(d.Components) || len(slices.Compact(slices.Clone(d.Components))) != len(d.Components) {
			t.Fatalf("components %q from %q", d.Components, unhealthy)
		}
		unknown := false
		for _, part := range strings.Split(unhealthy, ",") {
			name := strings.TrimSpace(part)
			switch {
			case name == "":
			case components[name]:
				if !slices.Contains(d.Components, name) {
					t.Fatalf("components %q without %q from %q", d.Components, name, unhealthy)
				}
			default:
				unknown = true
			}
		}
		for _, name := range d.Components {
			if !components[name] && name != UnknownComponent {
				t.Fatalf("component %q from %q", name, unhealthy)
			}
		}
		if unknown != slices.Contains(d.Components, UnknownComponent) {
			t.Fatalf("components %q from %q", d.Components, unhealthy)
		}
	})
}

// A device directory is named neuron<N>. What a name yields is that N, a
// decimal number below 1000; any other name is not a device.
func FuzzDeviceIndex(f *testing.F) {
	for _, name := range []string{"neuron0", "neuron15", "neuron_core0", "uevent", "neuron"} {
		f.Add(name)
	}
	f.Fuzz(func(t *testing.T, name string) {
		index, ok := deviceIndex(name)
		if !ok {
			return
		}
		digits, isDevice := strings.CutPrefix(name, "neuron")
		if n, err := strconv.ParseUint(digits, 10, 64); !isDevice || err != nil || strings.ContainsAny(digits, "+-_") ||
			uint64(index) != n || index < 0 || index >= 1000 {
			t.Fatalf("device %d from %q", index, name)
		}
	})
}
