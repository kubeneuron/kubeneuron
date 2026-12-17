// SPDX-License-Identifier: Apache-2.0

package operations

import (
	"errors"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/internal/owntext"
)

// A simulation that is not permitted is refused with its state and reason
// codes, as ErrInvalidState and in KubeNeuron's own words, for each state a
// simulate request can end in short of Eligible.
func TestUnpermittedSimulationIsRefusedWithItsStateAndReasons(t *testing.T) {
	const next = ", so it cannot be attached: a plan takes only a permitted simulation. kubeneuronctl simulate show <simulation-id> prints its explanation"
	for _, tc := range []struct {
		state   decision.State
		reasons []decision.ReasonCode
		want    string
	}{
		{decision.StateBlocked, []decision.ReasonCode{decision.ReasonResetUnavailable}, `simulation "simulation-1" is Blocked (ResetUnavailable)` + next},
		{decision.StateBlocked, []decision.ReasonCode{decision.ReasonDriverUnsupported, decision.ReasonProfileMismatch},
			`simulation "simulation-1" is Blocked (DriverUnsupported, ProfileMismatch)` + next},
		{decision.StateUnknown, []decision.ReasonCode{decision.ReasonEvidenceStale}, `simulation "simulation-1" is Unknown (EvidenceStale)` + next},
		{decision.StateObservedOnly, []decision.ReasonCode{decision.ReasonProfileMismatch}, `simulation "simulation-1" is ObservedOnly (ProfileMismatch)` + next},
	} {
		simulation := &RemediationSimulation{ID: "simulation-1", Decision: decision.Result{State: tc.state, ReasonCodes: tc.reasons}}
		err := validateSimulationForAutonomy(&GPUAutonomyPlan{}, simulation)
		if err == nil || err.Error() != tc.want || !errors.Is(err, ErrInvalidState) || !owntext.Is(err) {
			t.Errorf("%s %v: %v, want %q as ErrInvalidState in own text", tc.state, tc.reasons, err, tc.want)
		}
	}
}
