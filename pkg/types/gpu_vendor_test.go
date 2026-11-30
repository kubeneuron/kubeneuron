// SPDX-License-Identifier: Apache-2.0

package types

import "testing"

// The vendor of a node's GPUs is what every GPU's model or UUID says, and
// nothing where one says nothing or they disagree.
func TestGPUVendor(t *testing.T) {
	for _, tc := range []struct {
		name string
		gpus []GPUInfo
		want AcceleratorVendor
	}{
		{"none", nil, ""},
		{"nvidia-smi UUIDs", []GPUInfo{{UUID: "GPU-a"}, {UUID: "MIG-b"}}, AcceleratorVendorNVIDIA},
		{"NVIDIA model", []GPUInfo{{UUID: "dev-0", Model: "nvidia H100"}}, AcceleratorVendorNVIDIA},
		{"AMD model", []GPUInfo{{UUID: "dev-0", Model: "AMD Instinct MI300X"}, {UUID: "dev-1", Model: "AMD Instinct MI300X"}}, AcceleratorVendorAMD},
		{"one says nothing", []GPUInfo{{UUID: "GPU-a"}, {UUID: "dev-1", Model: "Gaudi"}}, ""},
		{"both vendors", []GPUInfo{{UUID: "GPU-a"}, {UUID: "dev-1", Model: "AMD Instinct MI300X"}}, ""},
	} {
		if got := GPUVendor(tc.gpus); got != tc.want {
			t.Errorf("%s: GPUVendor = %q, want %q", tc.name, got, tc.want)
		}
	}
}
