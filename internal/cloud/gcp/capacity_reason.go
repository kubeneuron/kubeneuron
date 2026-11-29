// SPDX-License-Identifier: Apache-2.0

package gcp

import (
	"regexp"

	"github.com/kubeneuron/kubeneuron/internal/cloud/capacityreason"
)

// CapacityReason interprets a provider code after the caller identifies a capacity failure.
func CapacityReason(code string) capacityreason.Reason {
	switch code {
	// https://cloud.google.com/compute/docs/reference/rest/v1/errors
	case "RESOURCE_POOL_EXHAUSTED",
		"ZONE_RESOURCE_POOL_EXHAUSTED",
		"ZONE_RESOURCE_POOL_EXHAUSTED_WITH_DETAILS",
		"REGION_RESOURCE_POOL_EXHAUSTED_WITH_DETAILS",
		"POOL_CAPACITY_INSUFFICIENT":
		return capacityreason.Unavailable
	// https://cloud.google.com/compute/docs/reference/rest/v1/errors
	case "QUOTA_EXCEEDED":
		return capacityreason.Quota
	// https://cloud.google.com/kubernetes-engine/docs/troubleshooting/cluster-autoscaler-scale-up
	case "scale.up.error.out.of.resources":
		return capacityreason.Unavailable
	// https://cloud.google.com/kubernetes-engine/docs/troubleshooting/cluster-autoscaler-scale-up
	case "scale.up.error.quota.exceeded":
		return capacityreason.Quota
	// https://cloud.google.com/kubernetes-engine/docs/reference/rest/v1/StatusCondition
	case "GCE_STOCKOUT":
		return capacityreason.Unavailable
	// https://cloud.google.com/kubernetes-engine/docs/reference/rest/v1/StatusCondition
	case "GCE_QUOTA_EXCEEDED":
		return capacityreason.Quota
	default:
		return capacityreason.Unspecified
	}
}

// gceQuotaMessage is how Compute Engine names the quota in a QUOTA_EXCEEDED
// error of an instance it could not create, as a GKE node pool's instance
// group listed it: "Quota 'PREEMPTIBLE_NVIDIA_T4_GPUS' exceeded.  Limit: 1.0
// in region us-central1." A quota of all regions ends "globally." instead.
var gceQuotaMessage = regexp.MustCompile(`Quota '([A-Z][A-Z0-9_]{0,63})' exceeded\.\s+Limit: [0-9]+(?:\.[0-9]+)? (?:in region ([a-z]+(?:-[a-z]+)*[0-9]+)|globally)\.`)

// gceQuota is the quota a Compute Engine message names, or nil when the
// message is in no form this package knows. Nothing else of the message is
// kept: it also names the instance.
func gceQuota(message string) *capacityreason.NamedQuota {
	m := gceQuotaMessage.FindStringSubmatch(message)
	if m == nil {
		return nil
	}
	q := &capacityreason.NamedQuota{Name: m[1], Region: m[2]}
	if !q.Valid() {
		return nil
	}
	return q
}
