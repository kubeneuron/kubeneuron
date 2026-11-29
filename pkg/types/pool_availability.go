// SPDX-License-Identifier: Apache-2.0

package types

import (
	"strings"
	"time"
)

const PoolAvailabilityPath = "/api/v1/pools"

// PoolAvailabilityView contains the most recent assessments of accelerator pools.
type PoolAvailabilityView struct {
	Pools []PoolAvailability `json:"pools"`
}

// PoolAvailability describes the leader's latest assessment of an accelerator pool.
type PoolAvailability struct {
	Zones             []string   `json:"zones,omitempty"`
	SuccessorZone     string     `json:"successor_zone,omitempty"`
	Pool              string     `json:"pool"`
	Cloud             string     `json:"cloud"`
	AcceleratorNodes  int        `json:"accelerator_nodes"`
	ReplacementPolicy string     `json:"replacement_policy"`
	CapabilityEnabled bool       `json:"capability_enabled"`
	Status            string     `json:"status,omitempty"`
	ReasonCode        string     `json:"reason_code,omitempty"`
	Reason            string     `json:"reason,omitempty"`
	Action            string     `json:"action,omitempty"`
	CheckedAt         *time.Time `json:"checked_at,omitempty"`
	// ReplacementStatus says whether a node of the pool could be replaced at
	// all, in any order: "available", "unavailable" (the operator must change
	// something first) or "unknown". Empty when no remediation policy
	// replaces these nodes. Status is the add-first assessment on top of it.
	ReplacementStatus             string   `json:"replacement_status,omitempty"`
	AutomaticQualificationReasons []string `json:"automatic_qualification_reasons,omitempty"`
	MissingQualifiedProfiles      []string `json:"missing_qualified_profiles,omitempty"`
	ReplacementReasonCode         string   `json:"replacement_reason_code,omitempty"`
	ReplacementReason             string   `json:"replacement_reason,omitempty"`
	ReplacementAction             string   `json:"replacement_action,omitempty"`
	// ReplacementHeld are the notes of open remove-first replacements in
	// the pool whose size is not set back yet, from their incident records.
	ReplacementHeld []string `json:"replacement_held,omitempty"`
	// ReplacementRunning notes a replacement running in the pool, whose
	// pool tag the next replacement waits for.
	ReplacementRunning string `json:"replacement_running,omitempty"`
	// TagsRead says whether the last check read the pool's replacement tags.
	// It is absent where KubeNeuron reads none: on a cloud whose pools it does
	// not tag, for a pool no remediation policy replaces, and before the first
	// check.
	TagsRead *bool `json:"tags_read,omitempty"`
	// TagsUnreadReason says why the last check did not read them, one of
	// PoolTagsMachineUnknown and PoolTagsReadFailed.
	TagsUnreadReason string `json:"tags_unread_reason,omitempty"`
	// LastCapacityRefusal is the last add-first request for a new node in
	// the pool that the cloud refused for lack of capacity or quota, within
	// CapacityRefusalWindow. A later replacement in the pool that succeeded
	// clears it. It does not say that the next request is refused too.
	LastCapacityRefusal *CapacityRefusal `json:"last_capacity_refusal,omitempty"`
}

// CapacityRefusalWindow is how far back pools shows a capacity refusal.
const CapacityRefusalWindow = 7 * 24 * time.Hour

// CapacityRefusal is when the cloud refused a new node, and the class of the
// reason. It carries no cloud text and no account identifier.
type CapacityRefusal struct {
	Reason string    `json:"reason"`
	At     time.Time `json:"at"`
}

// Why the last check of a pool did not read its replacement tags.
const (
	// PoolTagsMachineUnknown: the check could not find the cloud machine of
	// the pool's node, through which it reads the pool's tags.
	PoolTagsMachineUnknown = "node-machine-unknown"
	// PoolTagsReadFailed: the check could not read the pool's tags from the
	// cloud.
	PoolTagsReadFailed = "read-failed"
)

// MissingProfileMessage describes unresolved Automatic policy references.
func MissingProfileMessage(names []string) string {
	if len(names) == 0 {
		return ""
	}
	if len(names) == 1 {
		return "profile " + names[0] + " listed in spec.automatic.qualifiedProfiles does not exist"
	}
	return "profiles " + strings.Join(names, ", ") + " listed in spec.automatic.qualifiedProfiles do not exist"
}
