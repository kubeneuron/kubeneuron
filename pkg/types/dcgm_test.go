// SPDX-License-Identifier: Apache-2.0

package types

import "testing"

// An agent without dcgmi in its container says that DCGM is not available to
// it; one whose dcgmi DCGM does not answer says which probe failed. Only the
// first is no DCGM client, and a failed probe beside it is a client after all.
func TestNoDCGMClient(t *testing.T) {
	const reset = ReasonPrefixResetUnavailable + "the kernel exposes no PCI reset for device 0000:00:1e.0"
	for _, tc := range []struct {
		reasons []string
		want    bool
	}{
		{[]string{ReasonDCGMNotAvailable}, true},
		{[]string{reset, ReasonDCGMNotAvailable}, true},
		{[]string{ReasonDCGMNotAvailable, ReasonRuntimeNotAttested, ReasonDCGMAttestationUnavailable}, true},
		{[]string{reset, ReasonPrefixDCGMVersionProbe + "no host engine"}, false},
		{[]string{reset, ReasonPrefixDCGMDiscoveryProbe + "timed out"}, false},
		// What an agent older than v1.0.0-rc.2 says without dcgmi.
		{[]string{reset, ReasonPrefixDCGMVersionProbe + "dcgmi --version: fork/exec /usr/bin/dcgmi: no such file or directory"}, false},
		{[]string{ReasonDCGMNotAvailable, ReasonPrefixDCGMDiscoveryProbe + "timed out"}, false},
		{[]string{ReasonPrefixDCGMVersionProbe + "no host engine", ReasonDCGMNotAvailable}, false},
		{[]string{reset, ReasonDCGMAttestationUnavailable}, false},
		{[]string{reset}, false},
		{nil, false},
	} {
		if got := NoDCGMClient(tc.reasons); got != tc.want {
			t.Errorf("NoDCGMClient(%q) = %v, want %v", tc.reasons, got, tc.want)
		}
		for _, reason := range tc.reasons {
			if reason != reset && !DCGMNotAvailable(reason) && reason != ReasonRuntimeNotAttested {
				t.Errorf("DCGMNotAvailable(%q) = false, want true", reason)
			}
		}
	}
}
