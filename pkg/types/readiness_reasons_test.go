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
		"partition topology probe failed: " + marker,
		"driver version probe failed: " + marker,
		"inventory probe failed: nvidia adapter: list GPUs: " + marker,
		"capability probe failed: " + marker,
		"node health probe failed: " + marker,
		ReasonDCGMNotAvailable,
		"amd device amd-gpu-1 health is degraded",
		AdapterReason("amd inventory failed"),
		ReasonPrefixResetUnavailable + "partition topology \"unknown\" is not explicitly unpartitioned",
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
		"partition topology probe failed; the agent log has the cause",
		"driver version probe failed; the agent log has the cause",
		"inventory probe failed; the agent log has the cause",
		"capability probe failed; the agent log has the cause",
		"node health probe failed; the agent log has the cause",
		ReasonDCGMNotAvailable,
		"amd device amd-gpu-1 health is degraded",
		"amd inventory failed; the agent log has the cause",
		ReasonPrefixResetUnavailable + "partition topology \"unknown\" is not explicitly unpartitioned",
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

func TestNormalizeClientStartupReasons(t *testing.T) {
	reasons := []string{ReasonDCGMVersionClientNotStarted, ReasonDCGMDiscoveryClientNotStarted, ReasonDCGMVersionClientNotStarted + " serial-123", ReasonDCGMDiscoveryClientNotStarted + " serial-123"}
	NormalizeReadinessReasons(reasons)
	want := []string{ReasonDCGMVersionClientNotStarted, ReasonDCGMDiscoveryClientNotStarted, ReasonDCGMVersionProbeFailed, ReasonDCGMDiscoveryProbeFailed}
	if !slices.Equal(reasons, want) {
		t.Fatalf("normalized = %q, want %q", reasons, want)
	}
}
