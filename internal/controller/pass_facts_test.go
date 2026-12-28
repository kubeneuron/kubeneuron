// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// trailCounter counts the audit trails that are read, and can refuse them.
type trailCounter struct {
	*sqlite.Store
	reads int
	err   error
}

func (s *trailCounter) DecisionTrail(ctx context.Context, id string) ([]*types.AuditEntry, error) {
	s.reads++
	if s.err != nil {
		return nil, s.err
	}
	return s.Store.DecisionTrail(ctx, id)
}

func (s *trailCounter) AuditMatches(ctx context.Context, id string, f store.AuditFilter) ([]*types.AuditEntry, error) {
	s.reads++
	if s.err != nil {
		return nil, s.err
	}
	return s.Store.AuditMatches(ctx, id, f)
}

// The trails that a pass reads grow with the number of open incidents, not
// with its square: each decision of an Automatic policy looks at all of them.
// A pass reads none of an incident that the pass before it knows and that has
// not changed.
func TestTrailsReadInAPassGrowWithTheIncidents(t *testing.T) {
	ctx := context.Background()
	reads := func(nodes int) (first, next int) {
		settings := autoSettings()
		settings.MaxConcurrentNodes, settings.MaxUnhealthyPercent = 0, 100
		c, st, _ := autoFixture(t, recoverymode.Automatic, settings, nodes)
		for i := 1; i <= nodes; i++ {
			agentReports(t, st, nodeName(i), "GPU-other")
			if err := c.ingest(ctx, alertSignal(types.ClassFellOffBus, nodeName(i))); err != nil {
				t.Fatal(err)
			}
			agentReports(t, st, nodeName(i), "GPU-"+nodeName(i))
		}
		for range 4 {
			c.reconcile(ctx)
			for i := 1; i <= nodes; i++ {
				waitStepDone(t, c, openedIncident(t, st, nodeName(i)).ID)
			}
		}
		counter := &trailCounter{Store: st}
		c.store = counter
		c.facts.reset()
		c.reconcile(ctx)
		if c.facts.current() != nil {
			t.Fatal("the pass is still there after it")
		}
		first, counter.reads = counter.reads, 0
		c.reconcile(ctx)
		for i := 1; i <= nodes; i++ {
			inc := openedIncident(t, st, nodeName(i))
			if len(entriesOf(trail(t, st, inc.ID), recoveryHeldAction)) != 1 || inc.State != types.StateEvaluating {
				t.Fatalf("incident on %s is in %s, so its drain did not wait for the policy in this pass", nodeName(i), inc.State)
			}
		}
		return first, counter.reads
	}
	two, twoNext := reads(2)
	eight, eightNext := reads(8)
	if two < 2 || eight != 4*two {
		t.Fatalf("a pass read %d trails for 2 incidents and %d for 8, want four times as many", two, eight)
	}
	if twoNext != 0 || eightNext != 0 {
		t.Fatalf("the next pass read %d trails for 2 incidents and %d for 8, want none", twoNext, eightNext)
	}
}

// Within a pass, what was read stays, except for an incident that changed
// since and for an alert that nothing confirmed five seconds ago. A failed
// read is no answer, and what an agent has not confirmed in the trail does not
// stay after the pass.
func TestPassFactsEndWithTheIncidentVersionAndThePass(t *testing.T) {
	ctx := context.Background()
	c, st, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 1)
	unreadable := errors.New("connection refused")
	counter := &trailCounter{Store: st, err: unreadable}
	c.store = counter
	agentReports(t, st, "n1", "GPU-other")
	if err := c.ingest(ctx, alertSignal(types.ClassFellOffBus, "n1")); err != nil {
		t.Fatal(err)
	}
	actor := policyActor(autoPolicy)
	require := func(when string, unhealthy, started bool, reads int) {
		t.Helper()
		counter.reads = 0
		inc := openedIncident(t, st, "n1")
		for range 2 {
			ok, err := c.countsAsUnhealthy(ctx, inc)
			if err != nil {
				t.Fatalf("%s: %v", when, err)
			}
			facts, err := c.trailFactsOf(ctx, inc)
			if err != nil {
				t.Fatalf("%s: %v", when, err)
			}
			if ok != unhealthy || facts.recoveries[actor].authorised != started {
				t.Fatalf("%s: unhealthy = %v, started = %v, want %v, %v", when, ok, facts.recoveries[actor].authorised, unhealthy, started)
			}
		}
		if counter.reads != reads {
			t.Fatalf("%s: %d reads of the trail, want %d", when, counter.reads, reads)
		}
	}

	c.facts.begin()
	if _, err := c.countsAsUnhealthy(ctx, openedIncident(t, st, "n1")); err == nil {
		t.Fatal("an unreadable trail gave an answer")
	}
	c.store = &unreadableIncident{Store: st, node: "n1", err: unreadable}
	if _, err := c.countsAsUnhealthy(ctx, openedIncident(t, st, "n1")); !errors.Is(err, unreadable) {
		t.Fatalf("err = %v, want that of the unreadable node", err)
	}
	c.facts.begin()
	c.store, counter.err = counter, nil
	require("after a failed read", false, false, 1)
	agentReports(t, st, "n1", "GPU-n1")
	require("later in the same pass", false, false, 0)
	age := func(by time.Duration) {
		id := openedIncident(t, st, "n1").ID
		facts := c.facts.pass.byID[id]
		facts.readAt = time.Now().Add(-by)
		c.facts.pass.byID[id] = facts
	}
	age(4 * time.Second)
	require("four seconds later in the same pass", false, false, 0)
	age(5 * time.Second)
	require("five seconds later in the same pass", true, false, 1)
	age(time.Hour)
	require("long after the agent confirmed it in the same pass", true, false, 0)
	c.facts.end()
	require("outside a pass", true, false, 4)

	c.facts.begin()
	require("in the next pass", true, false, 1)
	inc := openedIncident(t, st, "n1")
	from := inc.State
	inc.State = types.StateExecuting
	if err := st.WithTx(ctx, func(tx store.Tx) error {
		if err := tx.UpdateIncident(ctx, inc); err != nil {
			return err
		}
		return tx.AppendAudit(ctx, &types.AuditEntry{IncidentID: inc.ID, Time: time.Now(), FromState: from,
			ToState: types.StateExecuting, Actor: actor, Action: "cordon"})
	}); err != nil {
		t.Fatal(err)
	}
	require("after a step started in the same pass", true, true, 1)
}

// Facts that no later row changes stay for the next passes while the incident
// is open and in the same version, and until the next leadership begins.
func TestSettledTrailFactsStayBetweenPasses(t *testing.T) {
	ctx := context.Background()
	c, st, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 3)
	counter := &trailCounter{Store: st}
	c.store = counter
	agentReports(t, st, "n1", "GPU-n1")
	agentReports(t, st, "n2", "GPU-other")
	agentReports(t, st, "n3", "GPU-other")
	own := alertSignal(types.ClassFellOffBus, "n1")
	own.Source, own.Evidence = types.SourceAgentEvent, nil
	for _, sig := range []types.Signal{own, alertSignal(types.ClassFellOffBus, "n2"), alertSignal(types.ClassFellOffBus, "n3")} {
		if err := c.ingest(ctx, sig); err != nil {
			t.Fatal(err)
		}
	}
	read := func(when, node string, settled bool, want int) {
		t.Helper()
		counter.reads = 0
		inc := openedIncident(t, st, node)
		facts, err := c.trailFactsOf(ctx, inc)
		if err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		rec, err := c.alertRecordOf(ctx, inc)
		if err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		if facts.alert.settled() != settled || rec.settled() != settled || counter.reads != want {
			t.Fatalf("%s: settled = %v and %v with %d reads, want %v with %d", when, facts.alert.settled(), rec.settled(), counter.reads, settled, want)
		}
	}
	pass := func(check func()) {
		t.Helper()
		c.facts.begin()
		check()
		c.facts.end()
	}

	pass(func() {
		read("own report, first pass", "n1", true, 1)
		read("alert, first pass", "n2", false, 2)
	})
	pass(func() {
		read("own report, second pass", "n1", true, 0)
		// What the check reads of an open question is not kept: the next
		// decision of the pass reads the trail itself.
		if rec, err := c.alertRecordOf(ctx, openedIncident(t, st, "n2")); err != nil || rec.settled() {
			t.Fatalf("before the match: record = %+v, err = %v", rec, err)
		}
		read("alert, second pass", "n2", false, 2)
		// The match changes no version here, because the index is the same. The
		// check sees it at once and keeps it.
		inc := openedIncident(t, st, "n2")
		node, err := c.nodeRow(ctx, inc)
		if err != nil {
			t.Fatal(err)
		}
		version := inc.Version
		if err := c.recordAlertMatch(ctx, inc, node); err != nil {
			t.Fatal(err)
		}
		if got := openedIncident(t, st, "n2").Version; got != version {
			t.Fatalf("the match changed the version from %d to %d", version, got)
		}
		counter.reads = 0
		if rec, err := c.alertRecordOf(ctx, openedIncident(t, st, "n2")); err != nil || !rec.settled() || counter.reads != 1 {
			t.Fatalf("after the match: record = %+v, err = %v, %d reads", rec, err, counter.reads)
		}
		read("after the match in the same pass", "n2", true, 0)
	})
	pass(func() {
		read("own report, third pass", "n1", true, 0)
		read("matched alert, third pass", "n2", true, 0)
	})

	// A step that ran settles the check of an alert without a match.
	inc := openedIncident(t, st, "n3")
	from := inc.State
	inc.State = types.StateExecuting
	if err := st.WithTx(ctx, func(tx store.Tx) error {
		if err := tx.UpdateIncident(ctx, inc); err != nil {
			return err
		}
		return tx.AppendAudit(ctx, &types.AuditEntry{IncidentID: inc.ID, Time: time.Now(), FromState: from,
			ToState: types.StateExecuting, Actor: "operator", Action: "cordon"})
	}); err != nil {
		t.Fatal(err)
	}
	pass(func() { read("alert with a step", "n3", true, 1) })
	pass(func() { read("alert with a step, next pass", "n3", true, 0) })

	// A new version is read again, in the pass and after it.
	inc = openedIncident(t, st, "n1")
	if err := st.UpdateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	pass(func() { read("changed incident", "n1", true, 1) })
	pass(func() { read("changed incident, next pass", "n1", true, 0) })

	// Only the open incidents of the pass keep their facts.
	pass(func() { c.facts.current().keep([]*types.Incident{openedIncident(t, st, "n1")}) })
	if len(c.facts.lasting) != 1 {
		t.Fatalf("%d facts stay, want those of the one open incident", len(c.facts.lasting))
	}
	pass(func() { read("still open", "n1", true, 0) })

	c.facts.reset()
	pass(func() { read("after a reset", "n1", true, 1) })
}

// A reconcile pass forgets the facts of closed incidents, and a controller
// that begins to lead starts without any.
func TestTrailFactsOfClosedIncidentsGo(t *testing.T) {
	ctx := context.Background()
	c, _, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 1)
	known := func() {
		c.facts.lasting = map[string]trailFacts{"closed": {version: 1}}
	}
	known()
	c.reconcile(ctx)
	if len(c.facts.lasting) != 0 {
		t.Fatalf("facts = %v after a pass without open incidents, want none", c.facts.lasting)
	}
	known()
	ended, cancel := context.WithCancel(ctx)
	cancel()
	c.runWalk(ended)
	c.waitBackground()
	if len(c.facts.lasting) != 0 {
		t.Fatalf("facts = %v when the walk begins, want none", c.facts.lasting)
	}
}

// Only an entry into EXECUTING by a policy is a start of that policy, and only
// the row that authorised a step says in which pool it was authorised.
func TestPolicyStartsReadOnlyTheRowsThatStartAStep(t *testing.T) {
	first, second := policyActorPrefix+"first", policyActorPrefix+"second"
	starts := policyStarts([]*types.AuditEntry{
		{Actor: first, Action: policyAuthorisedAction, Params: map[string]string{"pool_label": "pool", "pool": "train"}},
		{Actor: first, FromState: types.StateExecuting, ToState: types.StateExecuting, Action: "note"},
		{Actor: first, Action: "note", Params: map[string]string{"pool_label": "pool", "pool": "other"}},
		{Actor: second, FromState: types.StateEvaluating, ToState: types.StateExecuting, Action: "cordon"},
		{Actor: "operator", FromState: types.StateEvaluating, ToState: types.StateExecuting, Action: "cordon"},
	})
	if len(starts) != 2 {
		t.Fatalf("starts = %v, want those of the two policies", starts)
	}
	if got := starts[first]; got.authorised || got.pool == nil || *got.pool != (recordedPool{label: "pool", pool: "train"}) {
		t.Fatalf("first = %+v, want no start and the pool of the authorised step", got)
	}
	if got := starts[second]; !got.authorised || got.pool != nil {
		t.Fatalf("second = %+v, want a start without a pool", got)
	}
}
