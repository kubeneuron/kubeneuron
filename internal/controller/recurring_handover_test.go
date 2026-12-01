// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// quarantineResult is the result of the incident's quarantine audit entry,
// and fails the test unless there is exactly one, without parameters.
func quarantineResult(t *testing.T, st store.Store, id string) string {
	t.Helper()
	trail, err := st.AuditTrail(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var found []*types.AuditEntry
	for _, e := range trail {
		if e.Action == "quarantine" {
			found = append(found, e)
		}
	}
	if len(found) != 1 || found[0].ToState != types.StateNeedsHuman || len(found[0].Params) != 0 {
		t.Fatalf("quarantine entries of %s: %+v, want one into NEEDS_HUMAN without parameters", id, found)
	}
	return found[0].Result
}

// bindTo gives the controller a policy that binds class to the shipped
// playbook named book, in place of the walk fixture's policies.
func bindTo(t *testing.T, c *Controller, class types.ProblemClass, book string) {
	t.Helper()
	books, err := playbook.LoadDir("../../configs/playbooks")
	if err != nil {
		t.Fatal(err)
	}
	engine, err := playbook.NewEngine(books, []playbook.Policy{{Class: class, Playbook: book}})
	if err != nil {
		t.Fatal(err)
	}
	c.SetEngine(engine)
}

// A problem that keeps coming back is handed to a person. The hand-over
// speaks of stopping automatic repair only where KubeNeuron would have
// repaired the incident: not for a class it only observes, nor for an
// incident whose playbook only observes or that has none.
func TestRecurringProblemHandOverSpeaksOfRepairOnlyWhereOneWouldRun(t *testing.T) {
	const check = " Review the earlier incidents for this target and check that the problem has been corrected. Then run kubeneuronctl resolve "
	for _, tc := range []struct {
		name  string
		class types.ProblemClass
		gpu   string
		// bound, when set, is the playbook a policy binds the class to.
		bound string
		what  string
	}{
		{"repair playbook", types.ClassECCDBE, "GPU-1", "",
			"The same problem (ecc-dbe) keeps coming back on n1 (GPU-1), so KubeNeuron stopped automatic repair for it."},
		{"observe-only class", types.ClassAgentDown, "", "",
			"The same problem (agent-down) keeps coming back on n1, so KubeNeuron handed it to a person."},
		{"observe-only class bound to a repair playbook", types.ClassECCDBEHistory, "GPU-1", "drain-and-reset",
			"The same problem (ecc-dbe-history) keeps coming back on n1 (GPU-1), so KubeNeuron handed it to a person."},
		{"observe playbook", types.ClassThermal, "GPU-1", "",
			"The same problem (thermal) keeps coming back on n1 (GPU-1), so KubeNeuron handed it to a person."},
		{"no playbook", types.ClassPower, "GPU-1", "",
			"The same problem (power) keeps coming back on n1 (GPU-1), so KubeNeuron handed it to a person."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, st, notifier := walkFixture(t, true)
			if tc.bound != "" {
				bindTo(t, c, tc.class, tc.bound)
			}
			ctx := context.Background()
			if err := c.ingest(ctx, signal(tc.class, "n1", tc.gpu)); err != nil {
				t.Fatal(err)
			}
			incidents, err := st.ListIncidents(ctx, store.IncidentFilter{})
			if err != nil || len(incidents) != 1 {
				t.Fatalf("incidents = %v, %v; want one", incidents, err)
			}
			inc := incidents[0]
			if tc.bound != "" && inc.Playbook != tc.bound {
				t.Fatalf("playbook %q, want %q", inc.Playbook, tc.bound)
			}
			// The same problem on this target closed three times and came
			// back twice within the window: this incident is the third return.
			for i := 0; i < 3; i++ {
				if i > 0 {
					c.flap.Reopen(inc.Target, inc.Class)
				}
				c.flap.RecordResolved(inc.Target, inc.Class)
			}
			drive(t, c, st, inc.ID, types.StateNeedsHuman)

			want := tc.what + check + inc.ID
			if got := quarantineResult(t, st, inc.ID); got != want {
				t.Fatalf("audit result %q, want %q", got, want)
			}
			var sent []string
			notifier.mu.Lock()
			for _, ev := range notifier.events {
				if ev.Kind == notify.EventNeedsHuman {
					sent = append(sent, ev.Message)
				}
			}
			notifier.mu.Unlock()
			if len(sent) != 1 || sent[0] != want {
				t.Fatalf("needs-human notifications %q, want one: %q", sent, want)
			}
		})
	}
}

// The routing that sends a fresh incident to OBSERVING and the hand-over
// text decide from the same facts.
func TestOnlyObservedIsWhereAFreshIncidentIsOnlyObserved(t *testing.T) {
	for _, tc := range []struct {
		class    types.ProblemClass
		gpu      string
		bound    string
		observed bool
	}{
		{types.ClassECCDBE, "GPU-1", "", false},
		{types.ClassFellOffBus, "GPU-1", "", false},
		{types.ClassAgentDown, "", "", true},
		{types.ClassExporterDown, "", "", true},
		{types.ClassECCDBEHistory, "GPU-1", "", true},
		{types.ClassECCDBEHistory, "GPU-1", "drain-and-reset", true},
		{types.ClassThermal, "GPU-1", "", true},
		{types.ClassXIDApp, "GPU-1", "", true},
		{types.ClassPower, "GPU-1", "", true},
	} {
		t.Run(string(tc.class)+"/"+tc.bound, func(t *testing.T) {
			c, st, _ := walkFixture(t, true)
			if tc.bound != "" {
				bindTo(t, c, tc.class, tc.bound)
			}
			ctx := context.Background()
			if err := c.ingest(ctx, signal(tc.class, "n1", tc.gpu)); err != nil {
				t.Fatal(err)
			}
			incidents, err := st.ListIncidents(ctx, store.IncidentFilter{})
			if err != nil || len(incidents) != 1 {
				t.Fatalf("incidents = %v, %v; want one", incidents, err)
			}
			if incidents[0].Playbook == "" && tc.bound != "" {
				t.Fatalf("the incident is not bound to %s", tc.bound)
			}
			observed := c.onlyObserved(ctx, incidents[0])
			if observed != tc.observed {
				t.Fatalf("onlyObserved = %v, want %v", observed, tc.observed)
			}
			c.reconcile(ctx)
			waitStepDone(t, c, incidents[0].ID)
			inc, err := st.GetIncident(ctx, incidents[0].ID)
			if err != nil {
				t.Fatal(err)
			}
			if (inc.State == types.StateObserving) != observed {
				t.Fatalf("onlyObserved = %v, but the first pass moved the incident to %s", observed, inc.State)
			}
		})
	}
}
