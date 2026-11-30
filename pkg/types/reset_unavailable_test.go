// SPDX-License-Identifier: Apache-2.0

package types

import "testing"

func TestResetUnavailable(t *testing.T) {
	for reason, want := range map[string]bool{
		ReasonPrefixResetUnavailable + "the kernel exposes no PCI reset for device 0000:00:1e.0":  true,
		ReasonPrefixResetUnavailable + `partition topology "mig" is not explicitly unpartitioned`: true,
		"physical device reset unavailable: no PCI reset":                                         false,
		ReasonDCGMNotAvailable: false,
		"":                     false,
	} {
		if got := ResetUnavailable(reason); got != want {
			t.Errorf("ResetUnavailable(%q) = %v, want %v", reason, got, want)
		}
	}
}

func TestResetUnsupported(t *testing.T) {
	for reason, want := range map[string]bool{
		ReasonPrefixResetUnavailable + "GPU 0 cannot be reset: the kernel exposes no PCI reset for device 0000:00:1e.0":              true,
		ReasonPrefixResetUnavailable + "GPU 12 cannot be reset: the kernel lists no usable reset method for PCI device 0000:00:1e.0": true,
		ReasonPrefixResetUnavailable + "PCI reset probe failed for GPU 0: permission denied":                                         false,
		ReasonPrefixResetUnavailable + "PCI reset probe could not enumerate GPUs: nvidia-smi timed out":                              false,
		ReasonPrefixResetUnavailable + "PCI reset probe found no GPUs":                                                               false,
		ReasonPrefixResetUnavailable + "adapter did not declare reset capability":                                                    false,
		ReasonPrefixResetUnavailable + `partition topology "mig" is not explicitly unpartitioned`:                                    false,
		ReasonPrefixResetUnavailable + "GPU 0 cannot be reset: ":                                                                     false,
		ReasonPrefixResetUnavailable + "GPU a cannot be reset: no PCI reset":                                                         false,
		ReasonPrefixResetUnavailable + "GPU  cannot be reset: no PCI reset":                                                          false,
		"GPU 0 cannot be reset: the kernel exposes no PCI reset for device 0000:00:1e.0":                                             false,
		"": false,
	} {
		if got := ResetUnsupported(reason); got != want {
			t.Errorf("ResetUnsupported(%q) = %v, want %v", reason, got, want)
		}
	}
}
