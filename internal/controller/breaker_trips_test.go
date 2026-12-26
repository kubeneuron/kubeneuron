// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A policy that is changed after each trip collects one trip for each
// revision. The last one counts however many there are before it.
func TestBreakerStaysTrippedAfterManyRevisions(t *testing.T) {
	ctx := context.Background()
	c, st, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
	settings := autoSettings()
	pol := playbook.Policy{Name: "auto-fell-off-bus", Mode: recoverymode.Automatic, Automatic: settings}
	const last = 401
	for generation := int64(1); generation <= last; generation++ {
		settings.Generation = generation
		if tripped, err := c.breakerTripped(ctx, pol); err != nil || tripped {
			t.Fatalf("revision %d before its trip: tripped = %v, err = %v", generation, tripped, err)
		}
		if err := c.tripBreaker(ctx, pol, &types.Incident{ID: "inc-1"}, "too many unhealthy nodes"); err != nil {
			t.Fatal(err)
		}
		if tripped, err := c.breakerTripped(ctx, pol); err != nil || !tripped {
			t.Fatalf("revision %d after its trip: tripped = %v, err = %v", generation, tripped, err)
		}
	}
	other := pol
	other.Name = "another"
	if tripped, err := c.breakerTripped(ctx, other); err != nil || tripped {
		t.Fatalf("another policy: tripped = %v, err = %v", tripped, err)
	}

	// The same decides over a real incident: a person is asked.
	c.SetEngine(modeEngine(t, recoverymode.Automatic, settings))
	id := openOn(t, c, "n1")
	if inc := step(t, c, st, id, 50); inc.State != types.StateAwaitingApproval || !strings.Contains(parkReason(t, st, id), "tripped for this revision") {
		t.Fatalf("state = %s, reason = %s, want the incident with a person", inc.State, parkReason(t, st, id))
	}
}

// failingTripRead fails the read of the breaker's trips.
type failingTripRead struct {
	*sqlite.Store
}

func (failingTripRead) HasOperationalAudit(context.Context, types.OperationalResourceKind, string, string, string, string) (bool, error) {
	return false, errors.New("connection reset")
}

// A breaker whose state cannot be read lets no automatic step start: a person
// is asked.
func TestUnreadBreakerAsksAPerson(t *testing.T) {
	c, st, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
	c.store = failingTripRead{Store: st}
	id := openOn(t, c, "n1")
	inc := step(t, c, st, id, 50)
	if inc.State != types.StateAwaitingApproval || !strings.Contains(parkReason(t, st, id), "the circuit breaker state cannot be read") {
		t.Fatalf("state = %s, reason = %s, want the incident with a person", inc.State, parkReason(t, st, id))
	}
	if strings.Contains(parkReason(t, st, id), "authorised by policy") {
		t.Fatalf("trail = %s, want no step that the policy authorised", parkReason(t, st, id))
	}
}
