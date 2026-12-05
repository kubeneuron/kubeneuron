// SPDX-License-Identifier: Apache-2.0

package store

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// IncidentActionID is the ID of the action that step stepIndex of escalation
// attempt attempt of an incident queues for the node's agent. It is derived,
// not stored: a step dispatched again after a controller restart queues the
// same ID, and the store tells an incident's current action from one of an
// earlier step by deriving it from the incident's own step and attempt.
func IncidentActionID(incidentID string, stepIndex, attempt int) string {
	h := sha256.Sum256(fmt.Appendf(nil, "%s|%d|%d", incidentID, stepIndex, attempt))
	return hex.EncodeToString(h[:8])
}

// WithdrawnActionResult is the audit sentence of an incident's action that was
// withdrawn before it ran: of is "of step <name>" or "of an earlier step", and
// taken says whether an agent had taken it and let its lease end unanswered.
func WithdrawnActionResult(id string, typ types.ActionType, of string, taken bool) string {
	if taken {
		return fmt.Sprintf("Action %s (%s) %s was withdrawn: the agent that took it did not answer before its lease ended.", id, typ, of)
	}
	return fmt.Sprintf("Action %s (%s) %s was withdrawn before any agent took it.", id, typ, of)
}
