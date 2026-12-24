// SPDX-License-Identifier: Apache-2.0

package operations

import (
	"strings"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// Health-check run states as stored and listed.
const (
	HealthCheckRunQueued    = "queued"
	HealthCheckRunCompleted = "completed"
	HealthCheckRunBlocked   = "blocked"
	HealthCheckRunFailed    = "failed"
	HealthCheckRunCancelled = "cancelled"
	HealthCheckRunTimedOut  = "timed_out"
)

// listStates is every state a record of each listable kind is stored with,
// in the case it is stored in.
var listStates = map[types.OperationalResourceKind][]string{
	types.ResourceCandidateConfiguration: {"uploaded", "revoked"},
	types.ResourcePolicyImpactPreview:    {"complete"},
	types.ResourceHealthCheckRun: {
		HealthCheckRunQueued, HealthCheckRunCompleted, HealthCheckRunBlocked,
		HealthCheckRunFailed, HealthCheckRunCancelled, HealthCheckRunTimedOut,
	},
	types.ResourceRemediationSimulation: {"permitted", "blocked"},
	types.ResourceAutonomyPlan: {
		string(AutonomyDraft), string(AutonomySimulated), string(AutonomyAwaitingApproval),
		string(AutonomyCanary), string(AutonomyBaking), string(AutonomyExpanding),
		string(AutonomyEnabled), string(AutonomyPaused), string(AutonomyRolledBack), string(AutonomyExpired),
	},
	types.ResourceRuntimeContractQualification: {
		string(QualificationObserving), string(QualificationReadyForApproval),
		string(QualificationInvalidated), string(QualificationExpired),
	},
}

// ListStates is every state a list of kind can be filtered on, in the case
// it is stored in; nil for a kind that is not listed by state.
func ListStates(kind types.OperationalResourceKind) []string {
	return append([]string(nil), listStates[kind]...)
}

// ListState returns the state of kind that state names, compared without
// regard to case, and false when it names none.
func ListState(kind types.OperationalResourceKind, state string) (string, bool) {
	return MatchListState(listStates[kind], state)
}

// MatchListState returns the canonical spelling of a list filter value.
// Stored and computed states are compared exactly after this step.
func MatchListState[S ~string](states []S, state string) (S, bool) {
	for _, known := range states {
		if strings.EqualFold(string(known), state) {
			return known, true
		}
	}
	return "", false
}
