// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/kubeneuron/kubeneuron/internal/owntext"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const dependencyText = "secret-host.internal:5432 denied role ops-admin"

// A reason a recovery is held for keeps the text of an error KubeNeuron
// wrote and leaves out a dependency's, which goes to the log.
func TestRecoveryHoldReasonLeavesOutADependencysText(t *testing.T) {
	c, _, _ := inventoryFixture(t)
	if got := c.ownReason("i1", apierrors.NewInternalError(errors.New(dependencyText))); strings.Contains(got, "secret-host") {
		t.Fatalf("reason %q carries the Kubernetes API's text", got)
	}
	if got := c.ownReason("i1", errors.New(dependencyText)); strings.Contains(got, "secret-host") {
		t.Fatalf("reason %q carries an unmarked dependency message", got)
	}
	if got := c.ownReason("i1", owntext.New("the node has no pool label")); got != "the node has no pool label" {
		t.Fatalf("reason %q, want KubeNeuron's own text", got)
	}
}

// A recovery-held row written now carries the detail marker, so an ordinary
// read shows its reason; an old row without it is withheld.
func TestRecoveryHeldRowsCarryTheDetailMarker(t *testing.T) {
	c, st, _ := inventoryFixture(t)
	ctx := context.Background()
	inc := &types.Incident{ID: "i1", Class: types.ClassFellOffBus, Target: types.Target{Node: "gpu-1"}, State: types.StateAwaitingApproval}
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	if err := c.recordRecoveryDenied(ctx, inc, "replace: the node is outside the policy's node pools"); err != nil {
		t.Fatal(err)
	}
	trail, err := st.AuditTrail(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	row := trail[len(trail)-1]
	if _, ok := row.Params[types.AuditDetailParam]; !ok || row.Action != "recovery-unavailable" {
		t.Fatalf("row %+v has no detail marker", row)
	}
	got := types.RecoveryAvailabilityFromAudit(types.WithholdDetails(trail))
	if got == nil || got.Reason != row.Result {
		t.Fatalf("availability %+v, want the row's reason", got)
	}
	if params := markRecoveryHeld("provider-recovery-unavailable", map[string]string{"code": "x"}); params["code"] != "x" {
		t.Fatalf("the provider's code was lost: %v", params)
	} else if _, ok := params[types.AuditDetailParam]; !ok {
		t.Fatalf("no detail marker on a provider hold: %v", params)
	}
}

// The controller's own moves out of EXECUTING, such as a restart's, carry
// the marker like a step's end, and a step's own parameters stay.
func TestStepEndRowsCarryTheDetailMarker(t *testing.T) {
	restart := markStepEnd(types.StateExecuting, types.StateEvaluating, "system", nil)
	if v, ok := restart[types.AuditDetailParam]; !ok || v != "" {
		t.Fatalf("restart row params %v, want an empty marker", restart)
	}
	step := markStepEnd(types.StateExecuting, types.StateVerifying, "system", map[string]string{"detail": "the step's own"})
	if step["detail"] != "the step's own" {
		t.Fatalf("the step's parameter was lost: %v", step)
	}
	if _, ok := step[types.AuditDetailParam]; !ok {
		t.Fatalf("no marker: %v", step)
	}
	kept := markStepEnd(types.StateExecuting, types.StateEvaluating, "system", map[string]string{types.AuditDetailParam: "agent output"})
	if kept[types.AuditDetailParam] != "agent output" {
		t.Fatalf("the controller's detail was replaced: %v", kept)
	}
	if other := markStepEnd(types.StateExecuting, types.StateEvaluating, "alice", nil); other != nil {
		t.Fatalf("an operator's row was marked: %v", other)
	}
}

// trailReads counts the reads of audit trails.
type trailReads struct {
	store.Store
	reads int
}

func (s *trailReads) DecisionTrail(ctx context.Context, id string) ([]*types.AuditEntry, error) {
	s.reads++
	return s.Store.DecisionTrail(ctx, id)
}

func (s *trailReads) AuditMatches(ctx context.Context, id string, f store.AuditFilter) ([]*types.AuditEntry, error) {
	s.reads++
	return s.Store.AuditMatches(ctx, id, f)
}

// A failed successor retry reads the incident's trail once for the detail
// of its last retry, and remembers it after.
func TestLastSuccessorRetryReadsTheTrailOnce(t *testing.T) {
	c, st, _ := inventoryFixture(t)
	ctx := context.Background()
	if err := st.CreateIncident(ctx, &types.Incident{ID: "i1", Class: types.ClassFellOffBus, Target: types.Target{Node: "gpu-1"}, State: types.StateExecuting}); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendAudit(ctx, &types.AuditEntry{IncidentID: "i1", Actor: "system", Action: "successor-retrying",
		Params: map[string]string{types.AuditDetailParam: "first"}}); err != nil {
		t.Fatal(err)
	}
	reads := &trailReads{Store: st}
	c.store = reads
	for range 3 {
		if got := c.lastSuccessorRetry(ctx, "i1"); got != "first" {
			t.Fatalf("detail %q, want first", got)
		}
	}
	c.rememberSuccessorRetry("i1", "second")
	if got := c.lastSuccessorRetry(ctx, "i1"); got != "second" || reads.reads != 1 {
		t.Fatalf("detail %q after %d reads; want second after 1", got, reads.reads)
	}
}
