// SPDX-License-Identifier: Apache-2.0

package types

import (
	"slices"
	"testing"
)

// Reasons an older agent wrote with a probe's or an adapter's text become
// the reasons current agents write; the classifiers read them the same way.
func TestNormalizeReadinessReasonsDropsTheCause(t *testing.T) {
	const marker = "dependency-marker-7f3a"
	reasons := []string{
		ReasonPrefixDCGMVersionProbe + "dcgmi --version: " + marker,
		ReasonPrefixDCGMDiscoveryProbe + "dcgmi discovery -l: " + marker,
		"amd accelerator adapter is unavailable: " + marker,
		"amd inventory failed: " + marker,
		"intel inventory is invalid: " + marker,
		"amd capabilities unavailable: " + marker,
		"amd capabilities are invalid: " + marker,
		"amd device amd-gpu-0 has no valid target: " + marker,
		"amd health check of amd-gpu-0 failed: " + marker,
		ReasonDCGMNotAvailable,
		"amd device amd-gpu-1 health is degraded",
		AdapterReason("amd inventory failed"),
	}
	NormalizeReadinessReasons(reasons)
	want := []string{
		ReasonDCGMVersionProbeFailed,
		ReasonDCGMDiscoveryProbeFailed,
		"amd accelerator adapter is unavailable; the agent log has the cause",
		"amd inventory failed; the agent log has the cause",
		"intel inventory is invalid; the agent log has the cause",
		"amd capabilities unavailable; the agent log has the cause",
		"amd capabilities are invalid; the agent log has the cause",
		"amd device amd-gpu-0 has no valid target; the agent log has the cause",
		"amd health check of amd-gpu-0 failed; the agent log has the cause",
		ReasonDCGMNotAvailable,
		"amd device amd-gpu-1 health is degraded",
		"amd inventory failed; the agent log has the cause",
	}
	if !slices.Equal(reasons, want) {
		t.Fatalf("NormalizeReadinessReasons() =\n%q\nwant\n%q", reasons, want)
	}
	for _, reason := range reasons[:2] {
		if !DCGMNotAvailable(reason) {
			t.Fatalf("DCGMNotAvailable(%q) = false, want a probe that failed", reason)
		}
	}
	if NoDCGMClient(reasons) {
		t.Fatal("NoDCGMClient() = true; a probe that failed is a client DCGM does not answer")
	}
}
