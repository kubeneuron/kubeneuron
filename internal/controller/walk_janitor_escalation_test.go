// SPDX-License-Identifier: Apache-2.0

package controller

// The walk escalates an incident whose signal came back while it was being
// verified, and the janitor closes the same incident when its node is not in
// the cluster. These tests run the orders of walk_janitor_conflict_test.go
// and check that kubeneuron_escalations_total counts the escalations that
// were written: one the janitor's close refused counts as none.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// escalationOutcomeOf puts the incident of conflictTestController in
// VERIFYING on a ladder, with its signal seen again in the quiet window, runs
// writes, and returns the incident's moves and the escalations counted.
func escalationOutcomeOf(t *testing.T, uid string, writes func(context.Context, *Controller, *listHookStore)) (string, float64) {
	t.Helper()
	ctx := context.Background()
	c, hooked, _ := conflictTestController(t, uid)
	c.SetEngine(ladder(t, "reset", "agent.gpu_reset", "reboot", "agent.reboot"))
	inc, err := hooked.GetIncident(ctx, conflictIncident)
	if err != nil {
		t.Fatal(err)
	}
	inc.State, inc.Playbook = types.StateVerifying, "reset"
	inc.LastSignalAt = inc.StateChangedAt.Add(time.Second)
	if err := hooked.UpdateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	before := testutil.ToFloat64(metrics.EscalationsTotal)
	writes(ctx, c, hooked)
	if hooked.hook != nil {
		t.Fatal("the other loop never wrote")
	}
	return strings.Join(auditMoves(t, hooked.Store), ", "), testutil.ToFloat64(metrics.EscalationsTotal) - before
}

func TestEscalationsCountedAfterAConflictAreThoseWithoutIt(t *testing.T) {
	for _, tc := range vanishedNodeCases {
		t.Run(tc.name, func(t *testing.T) {
			// One after the other: the janitor's close leaves nothing to
			// escalate; the walk's escalation is written and counted, and the
			// janitor then closes the incident.
			janitorFirst := "VERIFYING>RESOLVED " + tc.action
			walkFirst := "VERIFYING>EVALUATING escalate, EVALUATING>RESOLVED " + tc.action
			for _, order := range []struct {
				name    string
				moves   string
				counted float64
				writes  func(context.Context, *Controller, *listHookStore)
			}{
				{"the janitor, then the walk", janitorFirst, 0,
					func(ctx context.Context, c *Controller, _ *listHookStore) {
						c.resolveIncidentsOnVanishedNodes(ctx)
						c.reconcile(ctx)
					}},
				{"the walk, then the janitor", walkFirst, 1,
					func(ctx context.Context, c *Controller, _ *listHookStore) {
						c.reconcile(ctx)
						c.resolveIncidentsOnVanishedNodes(ctx)
					}},
				{"the janitor closes before the walk writes the escalation", janitorFirst, 0,
					func(ctx context.Context, c *Controller, st *listHookStore) {
						st.match, st.hook = walkListing, func() { c.resolveIncidentsOnVanishedNodes(ctx) }
						c.reconcile(ctx)
					}},
				{"the walk writes the escalation before the janitor closes", walkFirst, 1,
					func(ctx context.Context, c *Controller, st *listHookStore) {
						st.match, st.hook = vanishedNodeListing, func() { c.reconcile(ctx) }
						c.resolveIncidentsOnVanishedNodes(ctx)
						c.resolveIncidentsOnVanishedNodes(ctx)
					}},
			} {
				t.Run(order.name, func(t *testing.T) {
					moves, counted := escalationOutcomeOf(t, tc.uid, order.writes)
					if moves != order.moves || counted != order.counted {
						t.Fatalf("moves %q, %v escalations counted; want %q, %v", moves, counted, order.moves, order.counted)
					}
				})
			}
		})
	}
}
