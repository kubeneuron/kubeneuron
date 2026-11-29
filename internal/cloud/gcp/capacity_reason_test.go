// SPDX-License-Identifier: Apache-2.0

package gcp

import (
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/cloud/capacityreason"
)

func TestCapacityReason(t *testing.T) {
	for _, tc := range []struct {
		code string
		want string
	}{
		{"RESOURCE_POOL_EXHAUSTED", "no capacity for this machine type"},
		{"ZONE_RESOURCE_POOL_EXHAUSTED", "no capacity for this machine type"},
		{"ZONE_RESOURCE_POOL_EXHAUSTED_WITH_DETAILS", "no capacity for this machine type"},
		{"REGION_RESOURCE_POOL_EXHAUSTED_WITH_DETAILS", "no capacity for this machine type"},
		{"POOL_CAPACITY_INSUFFICIENT", "no capacity for this machine type"},
		{"QUOTA_EXCEEDED", "quota exceeded for this machine type"},
		{"scale.up.error.out.of.resources", "no capacity for this machine type"},
		{"scale.up.error.quota.exceeded", "quota exceeded for this machine type"},
		{"GCE_STOCKOUT", "no capacity for this machine type"},
		{"GCE_QUOTA_EXCEEDED", "quota exceeded for this machine type"},
		{"unknown", "no capacity or quota for this machine type"},
	} {
		if got := CapacityReason(tc.code); string(got) != tc.want {
			t.Errorf("CapacityReason(%q) = %q, want %q", tc.code, got, tc.want)
		}
	}
}

func TestGCEQuotaReadsOnlyTheQuotaAndTheRegion(t *testing.T) {
	for message, want := range map[string]*capacityreason.NamedQuota{
		// As a GKE node pool's instance group listed it on a live run.
		"Instance 'gke-training-gpu-a-0003' creation failed: Quota 'PREEMPTIBLE_NVIDIA_T4_GPUS' exceeded.  Limit: 1.0 in region us-central1.": {Name: "PREEMPTIBLE_NVIDIA_T4_GPUS", Region: "us-central1"},
		"Quota 'NVIDIA_T4_GPUS' exceeded. Limit: 0.0 in region europe-west4.":                                                                 {Name: "NVIDIA_T4_GPUS", Region: "europe-west4"},
		"Quota 'CPUS' exceeded.  Limit: 24.0 in region northamerica-northeast1.":                                                              {Name: "CPUS", Region: "northamerica-northeast1"},
		"Quota 'GPUS_ALL_REGIONS' exceeded.  Limit: 1.0 globally.":                                                                            {Name: "GPUS_ALL_REGIONS"},
		"Quota 'SSD_TOTAL_GB' exceeded.  Limit: 500.0 in zone us-central1-a.":                                                                 nil,
		"Quota 'nvidia_t4_gpus' exceeded.  Limit: 1.0 in region us-central1.":                                                                 nil,
		"Quota 'NVIDIA_T4_GPUS' exceeded.  Limit: 1.0 in region projects/ml-project.":                                                         nil,
		"Quota 'NVIDIA T4 GPUS' exceeded.  Limit: 1.0 in region us-central1.":                                                                 nil,
		"Quota exceeded for quota metric 'GPUs (all regions)' and limit 'GPUs (all regions) per project'":                                     nil,
		"": nil,
	} {
		got := gceQuota(message)
		if (got == nil) != (want == nil) || (got != nil && *got != *want) {
			t.Errorf("gceQuota(%q) = %+v, want %+v", message, got, want)
		}
	}
}
