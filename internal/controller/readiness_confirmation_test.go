// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store/postgres"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func readinessSQLite(t *testing.T, test func(*testing.T, failoverStore)) {
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	test(t, st)
}

func readinessStores(t *testing.T, name string, test func(*testing.T, failoverStore)) {
	t.Helper()
	t.Run(name+"/sqlite", func(t *testing.T) { readinessSQLite(t, test) })
	t.Run(name+"/postgres", func(t *testing.T) {
		dsn := os.Getenv("KUBENEURON_TEST_POSTGRES_DSN")
		if dsn == "" {
			t.Skip("PostgreSQL test DSN not set")
		}
		st, err := postgres.Open(t.Context(), storetest.PostgresSchema(t, dsn))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		test(t, st)
	})
}

// Four of eight nodes have incidents. The answer for n8 decides whether
// the breaker trips. The first list is the ordinary read of the pass.
type changingReadiness struct {
	readyPlatform
	answers        []string
	onConfirmation func()
}

func (p *changingReadiness) NodesReady(ctx context.Context) (map[string]bool, error) {
	ready, err := p.readyPlatform.NodesReady(ctx)
	if err != nil {
		return nil, err
	}
	if p.lists == 2 && p.onConfirmation != nil {
		p.onConfirmation()
	}
	p.getErr = nil
	switch p.answers[min(p.lists, len(p.answers))-1] {
	case "down":
		ready["n8"] = false
	case "omitted":
		delete(ready, "n8")
	case "failed GET":
		delete(ready, "n8")
		p.getErr = errors.New("node read failed")
	case "failed LIST":
		return nil, errors.New("list failed")
	}
	return ready, nil
}

func TestReadinessConfirmationInAPass(t *testing.T) {
	for _, tc := range []struct {
		name         string
		answers      []string
		limit, lists int
		gets         []string
	}{
		{"one correction holds the rest at the limit", []string{"down", "up"}, 0, 2, nil},
		{"two contradictions hold the rest", []string{"down", "up", "down"}, 4, 3, nil},
		{"changed before start", []string{"up", "down", "up"}, 4, 3, nil},
		{"failed trip confirmation", []string{"down", "failed LIST", "down"}, 4, 2, nil},
		{"failed start confirmation", []string{"up", "failed LIST", "up"}, 4, 2, nil},
		{"omission needs a live read", []string{"down", "omitted"}, 0, 2, []string{"n8"}},
		{"failed live read holds the pass", []string{"up", "failed GET", "up"}, 4, 2, []string{"n8"}},
	} {
		readinessStores(t, tc.name, func(t *testing.T, st failoverStore) {
			settings := autoSettings()
			settings.MaxConcurrentNodes = tc.limit
			c, _ := autoOnStore(t, st, recoverymode.Automatic, settings, 8)
			c.SetEngine(drainFirstEngine(t, settings))
			var signals []types.Signal
			for i := 1; i <= 4; i++ {
				signals = append(signals, signal(types.ClassFellOffBus, nodeName(i), "GPU-"+nodeName(i)))
			}
			p := &changingReadiness{answers: tc.answers}
			c.platform = p
			opened := waitForOnePass(t, c, st, signals...)
			p.lists, p.gets = 0, nil
			c.reconcile(t.Context())
			if p.lists != tc.lists || !slices.Equal(p.gets, tc.gets) {
				t.Errorf("lists %d, single reads %v, want %d, %v", p.lists, p.gets, tc.lists, tc.gets)
			}
			pol, ok := c.automaticPolicyFor(t.Context(), opened[0])
			if !ok {
				t.Fatal("no automatic policy")
			}
			if tripped, err := c.breakerTripped(t.Context(), pol); err != nil || tripped {
				t.Errorf("breaker tripped = %t, err = %v", tripped, err)
			}
			if n := startedByPolicy(t, c, opened); n != 0 {
				t.Errorf("%d starts, want none", n)
			}
			for _, inc := range opened {
				if got := mustIncident(t, st, inc.ID); got.State != types.StateEvaluating {
					t.Errorf("%s reached %s, want EVALUATING", inc.Target.Node, got.State)
				}
			}
		})
	}
}

// A failed policy read or a failed confirmation must withhold both
// the repeat record and the provider call.
type repeatReadiness struct {
	lists  int
	reason string
}

func (p *repeatReadiness) NodesReady(ctx context.Context) (map[string]bool, error) {
	p.lists++
	if p.reason == "policy" {
		return nil, errors.New("list failed")
	}
	if p.lists == 2 {
		if p.reason == "timeout" {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		if p.reason == readinessMismatch {
			return map[string]bool{"n1": true, "n2": false, "n3": false, "n4": false}, nil
		}
		return nil, errors.New("confirmation failed")
	}
	return map[string]bool{"n1": true, "n2": true, "n3": true, "n4": true}, nil
}

func TestReadinessBeforeRepeatingAMutation(t *testing.T) {
	for name, reason := range map[string]string{
		"policy": "policy", "timeout": "timeout", "failed": "cannot be read",
		"mismatch": readinessMismatch, "turn": readinessTurn,
	} {
		t.Run(name, func(t *testing.T) { checkRepeatReadiness(t, reason) })
	}
}

func checkRepeatReadiness(t *testing.T, reason string) {
	stores := readinessStores
	wantReason := reason
	if reason == "policy" {
		wantReason = "held by policy " + autoPolicy + ": the readiness of pool node "
	}
	if reason == "timeout" {
		wantReason = "cannot be read"
		// Let the provider deadline expire on the test clock. The database
		// must run in the same bubble, without external I/O.
		stores = func(t *testing.T, name string, test func(*testing.T, failoverStore)) {
			t.Run(name+"/sqlite", func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) { readinessSQLite(t, test) })
			})
		}
	}
	begin := func(c *Controller, r *repeatReadiness) int {
		r.reason = reason
		c.facts.begin()
		if reason == "policy" {
			return 1
		}
		if reason == readinessTurn {
			c.facts.current().unwrittenChecks = 2
			return 1
		}
		return 2
	}
	checkHold := func(t *testing.T, st failoverStore, id string) {
		t.Helper()
		rows := trail(t, st, id)
		for _, row := range rows {
			if row.Params[types.HeldForParam] == types.HeldForReplacementRepeat {
				t.Fatalf("generic hold after readiness check%s", dump(rows))
			}
		}
		if h := types.CurrentHold(rows); h == nil || h.Params[types.HeldForParam] != types.HeldForRepeatReadiness || !strings.Contains(h.Result, wantReason) {
			t.Fatalf("repeat hold missing%s", dump(rows))
		}
	}
	stores(t, "remove first delete", func(t *testing.T, st failoverStore) {
		p := &retryCountingPlatform{plannedPlatform: newPlannedPlatform(), state: removefirst.Listed, stays: true}
		c, _ := successorOnStore(t, st, recoverymode.Automatic, p.successorPlatform, recoverymode.RemoveFirst, 0)
		c.platform = p.plannedPlatform
		id := prepareListedDelete(t, c, st)
		c = restartWith(t, c, st, p)
		repeatDue(t, c, st, id)
		r := new(repeatReadiness)
		c.platform = struct {
			*retryCountingPlatform
			*repeatReadiness
		}{p, r}
		wantLists := begin(c, r)
		defer c.facts.end()
		c.sweepRemoveFirst(t.Context())
		if r.lists != wantLists || p.deletes != 0 || auditHas(trail(t, st, id), deleteRepeatAction, "") {
			t.Fatalf("lists=%d deletes=%d%s", r.lists, p.deletes, dump(trail(t, st, id)))
		}
		checkHold(t, st, id)
	})
	stores(t, "add first delete", func(t *testing.T, st failoverStore) {
		p := newCrashingCloud(nodeLingers, afterIntent)
		c, _ := successorOnStore(t, st, recoverymode.Automatic, p.successorPlatform, "", 0)
		registerSuccessorAgent(t, st, 8)
		c = restartWith(t, c, st, p)
		id := openOn(t, c, "n1")
		crashWhen(t, c, st, id, func(*types.Incident) bool { return p.stopped() })
		c = restartWith(t, c, st, p)
		c.gate.Pause()
		passes(c, 3)
		c.gate.Resume()
		untouchedFor(c, mustIncident(t, st, id), 2*untouchedBeforeRepeat)
		r := new(repeatReadiness)
		c.platform = struct {
			*crashingCloud
			*repeatReadiness
		}{p, r}
		wantLists := begin(c, r)
		defer c.facts.end()
		c.sweepSuccessors(t.Context())
		if r.lists != wantLists || p.deleteMade() || intents(trail(t, st, id)) != 1 {
			t.Fatalf("lists=%d deleted=%t%s", r.lists, p.deleteMade(), dump(trail(t, st, id)))
		}
		checkHold(t, st, id)
	})
	stores(t, "resize", func(t *testing.T, st failoverStore) {
		p := newPlannedPlatform()
		c, _ := successorOnStore(t, st, recoverymode.Automatic, p.successorPlatform, recoverymode.RemoveFirst, 0)
		c.platform = p
		id := prepareResize(t, c, st, p)
		c = restartWith(t, c, st, p)
		r := new(repeatReadiness)
		c.platform = struct {
			*plannedPlatform
			*repeatReadiness
		}{p, r}
		wantLists := begin(c, r)
		defer c.facts.end()
		c.sweepRemoveFirst(t.Context())
		got := mustIncident(t, st, id)
		if _, sent := p.calls(got.RemoveFirst.Operation); r.lists != wantLists || sent != 0 || !got.RemoveFirst.Open() {
			t.Fatalf("lists=%d resizes=%d record=%+v", r.lists, sent, got.RemoveFirst)
		}
		checkHold(t, st, id)
	})
}

func TestReadinessHoldAfterSweepCancellation(t *testing.T) {
	readinessStores(t, "audit", func(t *testing.T, st failoverStore) {
		p := newPlannedPlatform()
		c, _ := successorOnStore(t, st, recoverymode.Automatic, p.successorPlatform, recoverymode.RemoveFirst, 0)
		c.platform = p
		id := prepareResize(t, c, st, p)
		inc := mustIncident(t, st, id)
		check := readinessCheck{step: "replace"}
		before := len(trail(t, st, id))

		// Losing leadership cancels the audit too.
		leader, stop := context.WithCancel(t.Context())
		ctx, cancel := repeatTimeout(leader)
		stop()
		check.recordRepeat(ctx, c, inc, readinessTurn)
		cancel()
		if len(trail(t, st, id)) != before {
			t.Fatal("wrote a hold after losing leadership")
		}

		// Ending only the provider call leaves the audit a chance.
		ctx, cancel = repeatTimeout(t.Context())
		cancel()
		check.recordRepeat(ctx, c, inc, readinessTurn)
		if h := types.CurrentHold(trail(t, st, id)); h == nil || !strings.Contains(h.Result, readinessTurn) {
			t.Fatal("no hold under the live parent")
		}
	})
}

func TestReadinessBeforeParkingOnAnAlert(t *testing.T) {
	readinessStores(t, "park", func(t *testing.T, st failoverStore) {
		settings := autoSettings()
		c, _ := autoOnStore(t, st, recoverymode.Automatic, settings, 4)
		setupAlertPolicy(t, c, types.ClassECCDBE, settings)
		if err := c.ingest(t.Context(), alertSignal(types.ClassECCDBE, "n1")); err != nil {
			t.Fatal(err)
		}
		id := incidentOn(t, st, "n1")
		agentReports(t, st, "n1", "GPU-n1")
		p := c.platform.(*evidencePlatform)
		r := new(repeatReadiness)
		c.platform = struct {
			*evidencePlatform
			*repeatReadiness
		}{p, r}
		for range 10 {
			c.reconcile(t.Context())
			waitStepDone(t, c, id)
			if r.lists > 0 {
				break
			}
		}
		if got := mustIncident(t, st, id); r.lists != 2 || got.State != types.StateEvaluating {
			t.Fatalf("lists=%d state=%s%s", r.lists, got.State, dump(trail(t, st, id)))
		}
		c.reconcile(t.Context())
		if got := mustIncident(t, st, id); r.lists != 4 || got.State != types.StateAwaitingApproval {
			t.Fatalf("lists=%d state=%s%s", r.lists, got.State, dump(trail(t, st, id)))
		}
	})
}

func TestReadinessConfirmationPrecedesPublication(t *testing.T) {
	settings := autoSettings()
	c, st, _ := autoFixture(t, recoverymode.Automatic, settings, 4)
	c.SetEngine(drainFirstEngine(t, settings))
	opened := waitForOnePass(t, c, st, signal(types.ClassFellOffBus, "n1", "GPU-n1"))
	kube := repeatPublication(t, c, opened[0].ID)
	p := &changingReadiness{answers: []string{"up"}, onConfirmation: func() { publishDigest(t, kube, "paused") }}
	c.platform = p
	c.reconcile(t.Context())
	if n := startedByPolicy(t, c, opened); p.lists != 2 || n != 0 {
		t.Fatalf("lists=%d starts=%d", p.lists, n)
	}
	publishDigest(t, kube, "automatic")
	c.reconcile(t.Context())
	waitStepDone(t, c, opened[0].ID)
	if n := startedByPolicy(t, c, opened); p.lists != 4 || n != 1 {
		t.Fatalf("after release: lists=%d starts=%d", p.lists, n)
	}
}

func TestReadinessConfirmationFailureOutlastsListAge(t *testing.T) {
	for _, failure := range []string{"failed LIST", "failed GET"} {
		t.Run(failure, func(t *testing.T) {
			ctx := t.Context()
			settings := autoSettings()
			c, st, _ := autoFixture(t, recoverymode.Automatic, settings, 8)
			c.SetEngine(drainFirstEngine(t, settings))
			opened := waitForOnePass(t, c, st, signal(types.ClassFellOffBus, "n1", "GPU-n1"))
			p := &changingReadiness{answers: []string{"up", failure, "up"}}
			c.platform = p
			c.facts.begin()
			defer c.facts.end()
			pass := c.facts.current()
			if err := c.advance(ctx, mustIncident(t, st, opened[0].ID)); err != nil {
				t.Fatal(err)
			}
			waitStepDone(t, c, opened[0].ID)
			if n := startedByPolicy(t, c, opened); n != 0 || p.lists != 2 {
				t.Fatalf("lists=%d starts=%d", p.lists, n)
			}
			pass.readyAt = time.Now().Add(-2 * nodeReadAge)
			if ready, err := c.poolNodeReady(ctx, p, "n8"); ready || err == nil || p.lists != 2 {
				t.Fatalf("failed read discarded: ready=%v err=%v lists=%d", ready, err, p.lists)
			}
			ready, err := c.poolNodeReady(ctx, p, "n7")
			if failure == "failed LIST" && (ready || err == nil || p.lists != 2) {
				t.Fatalf("failed list discarded: ready=%v err=%v lists=%d", ready, err, p.lists)
			}
			if failure == "failed GET" && (!ready || err != nil || p.lists != 3) {
				t.Fatalf("unrelated node held: ready=%v err=%v lists=%d", ready, err, p.lists)
			}
			if ready, err := c.poolNodeReady(ctx, p, "n8"); ready || err == nil {
				t.Fatal("another read erased this node's failure")
			}
			c.facts.end()
			c.facts.begin()
			if ready, err := c.poolNodeReady(ctx, p, "n8"); !ready || err != nil {
				t.Fatal("failure carried into next pass")
			}
		})
	}
}

// Two contradictory reads in one pool must not take both chances on
// every pass while the other pool is ready.
func TestStablePoolAfterFlappingPool(t *testing.T) {
	settings := autoSettings()
	settings.PoolLabel = "group"
	settings.MaxConcurrentNodes = 3
	c, st, _ := autoFixture(t, recoverymode.Automatic, settings, 8)
	c.SetEngine(drainFirstEngine(t, settings))
	var signals []types.Signal
	for i := 1; i <= 3; i++ {
		signals = append(signals, signal(types.ClassFellOffBus, nodeName(i), "GPU-"+nodeName(i)))
	}
	opened := waitForOnePass(t, c, st, signals...)
	ctx := t.Context()
	for i := 1; i <= 8; i++ {
		n, err := st.GetNode(ctx, nodeName(i))
		if err != nil {
			t.Fatal(err)
		}
		n.Labels["group"] = "steady"
		if i >= 7 || n.Name == opened[0].Target.Node || n.Name == opened[1].Target.Node {
			n.Labels["group"] = "flapping"
		}
		if err := st.UpsertNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	p := &changingReadiness{answers: []string{"up", "down", "up"}}
	c.platform = p
	for pass := 1; pass <= 2; pass++ {
		p.lists = 0
		c.reconcile(ctx)
		for _, inc := range opened {
			waitStepDone(t, c, inc.ID)
		}
		n := startedByPolicy(t, c, opened)
		steady := startedByPolicy(t, c, opened[2:])
		if p.lists != 3 || n != pass-1 || steady != n {
			t.Fatalf("pass %d lists=%d starts=%d in steady pool=%d", pass, p.lists, n, steady)
		}
	}
}

func TestReadinessTurnsOnAFixedClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const n = 12
		var c Controller
		p := &changingReadiness{answers: []string{"up"}}
		seen := map[string]int{}
		for pass := 1; pass <= 3*n; pass++ {
			c.facts.begin()
			check := readinessCheck{pass: c.facts.current(), all: p, one: p, names: []string{"n8"}}
			before := p.lists
			for i := 1; i <= n; i++ {
				id := nodeName(i)
				// Every confirmation is followed by a hold, even
				// for the first incident in the walk.
				if why := check.confirm(t.Context(), &c, &types.Incident{ID: id}); why == "" {
					seen[id] = pass
				} else if why != readinessTurn {
					t.Fatal(why)
				}
				if pass-seen[id] >= n {
					t.Fatalf("%s waited %d passes", id, pass-seen[id])
				}
			}
			c.facts.end()
			if p.lists-before != 2 {
				t.Fatalf("pass %d made %d confirmations", pass, p.lists-before)
			}
		}
	})
}

func TestReadinessAfterRestart(t *testing.T) {
	for _, answer := range []string{"down", "up"} {
		readinessStores(t, answer, func(t *testing.T, st failoverStore) {
			checkReadinessRestart(t, st, answer)
		})
	}
	// Freeze the clock across both passes, including the new controller.
	synctest.Test(t, func(t *testing.T) {
		st, err := sqlite.Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()
		at := time.Now()
		checkReadinessRestart(t, st, "down")
		if !time.Now().Equal(at) {
			t.Fatal("clock advanced")
		}
	})
}

func checkReadinessRestart(t *testing.T, st failoverStore, answer string) {
	t.Helper()
	settings := autoSettings()
	settings.MaxConcurrentNodes = 4
	c, _ := autoOnStore(t, st, recoverymode.Automatic, settings, 8)
	c.SetEngine(drainFirstEngine(t, settings))
	var signals []types.Signal
	for i := 1; i <= 4; i++ {
		signals = append(signals, signal(types.ClassFellOffBus, nodeName(i), "GPU-"+nodeName(i)))
	}
	p := &changingReadiness{answers: []string{"down", "up", "down"}}
	c.platform = p
	opened := waitForOnePass(t, c, st, signals...)
	p.lists = 0
	c.reconcile(t.Context())
	changed, waiting := 0, 0
	for _, inc := range opened {
		h := types.CurrentHold(trail(t, st, inc.ID))
		if h == nil {
			t.Fatalf("missing hold%s", dump(trail(t, st, inc.ID)))
		}
		switch {
		case strings.HasSuffix(h.Result, readinessMismatch):
			changed++
		case strings.HasSuffix(h.Result, readinessTurn):
			waiting++
		default:
			t.Errorf("unexpected hold %s", h.Result)
		}
	}
	if changed != 2 || waiting != 2 || p.lists != 3 {
		t.Fatalf("mismatches=%d turns=%d lists=%d", changed, waiting, p.lists)
	}
	// An empty pass record after restart. A trip is confirmed once,
	// each admitted start separately, even at the same instant.
	p = &changingReadiness{answers: []string{answer}}
	c = restartWith(t, c, st, p)
	c.reconcile(t.Context())
	for _, inc := range opened {
		waitStepDone(t, c, inc.ID)
		if h := types.CurrentHold(trail(t, st, inc.ID)); h != nil {
			t.Errorf("stale hold: %s", h.Result)
		}
		if answer == "down" && mustIncident(t, st, inc.ID).State != types.StateAwaitingApproval {
			t.Errorf("missing park%s", dump(trail(t, st, inc.ID)))
		}
	}
	pol, _ := c.automaticPolicyFor(t.Context(), opened[0])
	tripped, err := c.breakerTripped(t.Context(), pol)
	starts := startedByPolicy(t, c, opened)
	if err != nil || (answer == "down" && (!tripped || p.lists != 2 || starts != 0)) || (answer == "up" && (tripped || p.lists != 5 || starts != 4)) {
		t.Fatalf("answer=%s lists=%d tripped=%t starts=%d error=%v", answer, p.lists, tripped, starts, err)
	}
}

func TestReadinessWaitAcrossSweepTurns(t *testing.T) {
	for _, kind := range []string{"remove first delete", "resize", "add first delete"} {
		t.Run(kind, func(t *testing.T) {
			var c Controller
			at := time.Unix(10, 0)
			c.turns.now = func() time.Time { return at }
			const id = "deferred"
			plan := &types.Incident{ID: id, RemoveFirst: &types.RemoveFirstRecord{}}
			plan.RemoveFirst.PlannedAt = at
			plan.RemoveFirst.Phase = cloud.RemoveFirstResizing
			if kind == "remove first delete" {
				plan.RemoveFirst.Version = 1
				plan.RemoveFirst.Phase = cloud.RemoveFirstDeleting
			}
			// The repeat is deferred at the first look.
			// A younger wait competes for the reservation just before it is due.
			for i := 0; i <= 6; i++ {
				c.facts.beginWithTurns(&c.turns)
				c.turns.begin()
				pass := c.facts.current()
				want := ""
				switch i {
				case 5:
					want = "younger"
				case 6:
					want = id
				}
				if pass.reserved != want {
					t.Fatalf("pass %d reserved %q, want %q", i, pass.reserved, want)
				}
				if kind == "add first delete" {
					try, done := c.turns.retryBy(retryKey{id, retryRecordedDelete}, at.Add(time.Hour))
					if try != (i == 0 || i == 6) {
						t.Fatalf("pass %d try=%t", i, try)
					}
					if try {
						done(errNotSettled)
					}
				} else {
					_, due := c.turns.sweepPlaces([]*types.Incident{plan})
					if (len(due) == 1) != (i == 0 || i == 6) {
						t.Fatalf("pass %d due=%v", i, due)
					}
					if len(due) != 0 {
						c.turns.sweep(plan, func() {})
					}
				}
				if i == 0 {
					pass.deferReadiness(id)
				}
				if i == 4 || i == 5 {
					pass.deferReadiness("younger")
				}
				c.turns.walkedAll()
				c.turns.end()
				c.facts.end()
				at = at.Add(10 * time.Second)
			}
		})
	}
}

func TestReadinessWaitEndsAtPausedDelete(t *testing.T) {
	readinessSQLite(t, func(t *testing.T, st failoverStore) {
		p := newCrashingCloud(nodeLingers, afterIntent)
		c, _ := successorOnStore(t, st, recoverymode.Automatic, p.successorPlatform, "", 0)
		registerSuccessorAgent(t, st, 8)
		c = restartWith(t, c, st, p)
		id := openOn(t, c, "n1")
		crashWhen(t, c, st, id, func(*types.Incident) bool { return p.stopped() })
		c = restartWith(t, c, st, p)
		c.gate.Pause()
		untouchedFor(c, mustIncident(t, st, id), 2*untouchedBeforeRepeat)

		// The sweep got its turn but a pause now holds it before the
		// readiness guard. Do not carry the earlier deferral forward.
		c.facts.begin()
		c.facts.current().deferReadiness(id)
		c.turns.begin()
		c.sweepSuccessors(t.Context())
		c.turns.end()
		c.facts.end()
		if _, waiting := c.facts.waiting[id]; waiting || p.deleteMade() {
			t.Fatalf("still waiting=%t, deleted=%t", waiting, p.deleteMade())
		}
	})
}

func TestSkippedSweepDoesNotKeepReadinessTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var c Controller
		at := time.Now()
		c.turns.sweeps = map[string]sweepTurn{"s": {due: at}}
		c.facts.waiting = map[string]time.Time{"s": at.Add(-time.Minute), "b": at}
		p := &changingReadiness{answers: []string{"up"}}
		last := 0
		for i := 1; i <= 12; i++ {
			c.facts.beginWithTurns(&c.turns)
			// The active list shows a newer version on every pass, so
			// the oldest sweep never reaches its readiness check.
			c.checkDue(t.Context(), []*types.Incident{{ID: "s", Version: 2}}, []checkPlace{{id: "s", at: at, plan: &types.Incident{ID: "s", Version: 1}}})
			check := readinessCheck{pass: c.facts.current(), all: p, one: p, names: []string{"n8"}}
			if why := check.confirm(t.Context(), &c, &types.Incident{ID: "a"}); why != "" {
				t.Fatal(why)
			}
			if why := check.confirm(t.Context(), &c, &types.Incident{ID: "b"}); why == "" {
				last = i
			} else if why != readinessTurn {
				t.Fatal(why)
			}
			if i-last >= 2 {
				t.Fatalf("b still waiting on pass %d", i)
			}
			c.facts.end()
		}
	})
}

// Two confirmations without a saved decision would exhaust the allowance
// for this pass. Each saved repeat must leave the next incident a turn.
func TestSavedDeleteRepeatsLeaveAnotherTurn(t *testing.T) {
	for _, order := range []recoverymode.Strategy{recoverymode.RemoveFirst, recoverymode.AddFirst} {
		readinessStores(t, string(order), func(t *testing.T, st failoverStore) {
			ctx := t.Context()
			p := &retryCountingPlatform{plannedPlatform: newPlannedPlatform(), state: removefirst.Listed, stays: true}
			c, _ := successorOnStore(t, st, recoverymode.Automatic, p.successorPlatform, order, 0)
			a := &repeatAnswers{}
			c.platform = struct {
				*retryCountingPlatform
				*repeatAnswers
			}{p, a}
			// Keep the three incidents within the pool's breaker limit.
			for i := 5; i <= 6; i++ {
				if err := st.UpsertNode(ctx, &types.Node{Name: nodeName(i), Labels: map[string]string{"pool": "train"}}); err != nil {
					t.Fatal(err)
				}
			}
			// Use distinct cloud pools: a remove-first delete reserves its pool.
			var ids []string
			for i := 1; i <= 3; i++ {
				ids = append(ids, prepareDeleteRepeat(t, c, st, nodeName(i), "cloud-"+nodeName(i), order))
			}
			// Same-class incidents opened together would otherwise look shared.
			for _, id := range ids {
				c.appendEvidenceRow(ctx, mustIncident(t, st, id), map[string]string{"fault_location": `{"location":"this-node","rule":"test"}`})
			}
			c.facts.begin()
			defer c.facts.end()
			for _, id := range ids {
				inc := mustIncident(t, st, id)
				var sent bool
				var err error
				if order == recoverymode.AddFirst {
					sent, err = c.repeatSuccessorDelete(ctx, inc)
				} else {
					sent, err = c.retryTargetedDelete(ctx, inc, removefirst.Listed)
				}
				rows := trail(t, st, id)
				saved := auditHas(rows, deleteRepeatAction, "")
				if order == recoverymode.AddFirst {
					saved = intents(rows) == 2
				}
				if err != nil || !sent || !saved {
					t.Fatalf("%s: sent=%t saved=%t err=%v%s", inc.Target.Node, sent, saved, err, dump(rows))
				}
			}
			if a.lists != 4 {
				t.Fatalf("readiness lists=%d, want one initial read and three confirmations", a.lists)
			}
		})
	}
}
