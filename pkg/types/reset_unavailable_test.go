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
