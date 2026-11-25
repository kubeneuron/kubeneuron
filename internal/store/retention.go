// SPDX-License-Identifier: Apache-2.0

package store

import (
	"strconv"
	"time"
)

// The retention of the workflow store when none is configured: the
// controller's flag defaults, and what the operator reports for a KubeNeuron
// that sets no spec.workflowStore.retention. Changing a default means
// changing it here and in the documentation.
const (
	// DefaultEventRetention keeps raw events, outbox entries, finished queue
	// actions, idempotency keys and operational summaries for 90 days.
	DefaultEventRetention = 90 * 24 * time.Hour
	// DefaultIncidentRetention keeps terminal incidents with their history
	// forever.
	DefaultIncidentRetention time.Duration = 0
	// MinRetention is the shortest retention the KubeNeuron resource accepts;
	// its CRD enforces the same 24h.
	MinRetention = 24 * time.Hour
)

// InHours writes a retention window the way the KubeNeuron resource writes
// it: 2160h rather than 2160h0m0s.
func InHours(d time.Duration) string {
	return strconv.FormatFloat(d.Hours(), 'f', -1, 64) + "h"
}

// Retention is the retention a pass applies. Events covers the raw events,
// outbox, finished actions, idempotency keys and operational summaries;
// Incidents covers the terminal incidents with their history. Each applied
// window is the configured one, raised to Floor when it is shorter: Floor is
// the history the controller reads back, and FloorReason says what sets it.
// Zero keeps records until the store is deleted.
type Retention struct {
	ConfiguredEvents, ConfiguredIncidents time.Duration
	Events, Incidents                     time.Duration
	Floor                                 time.Duration
	FloorReason                           string
}

// Raised reports whether the floor lengthened either window.
func (r Retention) Raised() bool {
	return r.Events != r.ConfiguredEvents || r.Incidents != r.ConfiguredIncidents
}

// RetentionPass is how a controller's last retention pass stands: running
// since At, or finished, interrupted or failed at At. Events and Incidents are
// the windows it applies.
type RetentionPass struct {
	State             RetentionPassState
	At                time.Time
	Events, Incidents time.Duration
}

// RetentionPassState says whether a retention pass is running, finished, or
// ended before it deleted all it was to delete: interrupted when the replica
// stopped or no longer led, failed when a statement failed.
type RetentionPassState string

const (
	RetentionPassRunning     RetentionPassState = "running"
	RetentionPassFinished    RetentionPassState = "finished"
	RetentionPassInterrupted RetentionPassState = "interrupted"
	RetentionPassFailed      RetentionPassState = "failed"
)
