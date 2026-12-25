// SPDX-License-Identifier: Apache-2.0

package evidence

import (
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func TestStepNamedEvidence(t *testing.T) {
	trail := []*types.AuditEntry{{Actor: "system", Action: "evidence", FromState: types.StateEvaluating, ToState: types.StateExecuting,
		Result: "step-start: notify.observe",
		Params: map[string]string{"incident_evidence": `{"observed_at":"2026-11-18T12:00:00Z","fault_location":{"location":"this-node"}}`}}}
	if ev := Latest(trail); ev != nil {
		t.Errorf("a step's own parameters are read as evidence: %+v", ev)
	}
}
