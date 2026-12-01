// SPDX-License-Identifier: Apache-2.0

package nvml

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// nvidiaPCIVendor is NVIDIA's PCI vendor ID, as sysfs prints it.
const nvidiaPCIVendor = "0x10de"

// pciDisplayClass begins the sysfs class of a display controller. The NVIDIA
// driver takes a GPU by vendor and by one of two display classes, VGA (0x0300)
// and 3D (0x0302); NVIDIA's other PCI functions, such as the audio and USB
// functions of some boards and NVSwitch bridges, have other classes.
const pciDisplayClass = "0x03"

// NVIDIAGPUOnPCI is the address of an NVIDIA GPU on the node's PCI bus, read
// from the sysfs at sysfsRoot ("" for /sys): a function of vendor 0x10de
// whose class is a display controller, whether or not a driver is bound to
// it. It is "" where the bus lists none, or no function at all. It is an
// error where the bus or a function's vendor or class cannot be read, so
// that a caller can take a bus it cannot read for one with a GPU.
func NVIDIAGPUOnPCI(sysfsRoot string) (string, error) {
	if strings.TrimSpace(sysfsRoot) == "" {
		sysfsRoot = defaultSysfsRoot
	}
	dir := filepath.Join(sysfsRoot, "bus", "pci", "devices")
	functions, err := os.ReadDir(dir)
	if err != nil {
		return "", fmt.Errorf("reading the PCI bus: %w", err)
	}
	for _, function := range functions {
		vendor, err := pciAttribute(dir, function.Name(), "vendor")
		if err != nil {
			return "", err
		}
		if vendor != nvidiaPCIVendor {
			continue
		}
		class, err := pciAttribute(dir, function.Name(), "class")
		if err != nil {
			return "", err
		}
		if strings.HasPrefix(class, pciDisplayClass) {
			return function.Name(), nil
		}
	}
	return "", nil
}

// pciAttribute is the attribute of the PCI function at dir/address, in lower
// case, without surrounding white space.
func pciAttribute(dir, address, attribute string) (string, error) {
	data, err := os.ReadFile(filepath.Join(dir, address, attribute))
	if err != nil {
		return "", fmt.Errorf("reading the PCI bus: %w", err)
	}
	return strings.ToLower(strings.TrimSpace(string(data))), nil
}
