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
