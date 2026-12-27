// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"k8s.io/client-go/kubernetes/fake"
)

// turnsDue makes every incident's next check due.
func turnsDue(c *Controller) {
	c.turns.mu.Lock()
	defer c.turns.mu.Unlock()
	now := time.Now()
	for id, e := range c.turns.sweeps {
		e.due = now
		c.turns.sweeps[id] = e
	}
	for _, e := range c.turns.entries {
		e.at = now.Add(-checkTurnAge)
	}
}

// checkedEachPass is until, for a wait whose passes each find the incident's
// check due.
func checkedEachPass(c *Controller, until func(*types.Incident) bool) func(*types.Incident) bool {
	return func(inc *types.Incident) bool {
		turnsDue(c)
		return until(inc)
	}
}

// passClock is the clock of the turns in a test: the stand-in provider moves
// it by what a check takes, and passEvery by the time between two passes.
type passClock struct {
	mu sync.Mutex
	t  time.Time
}

func (k *passClock) now() time.Time {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.t
}

func (k *passClock) add(d time.Duration) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.t = k.t.Add(d)
}

// pacedCloud answers for the provider: each answer takes takes on the clock of
// the turns, and answer, when set, gives the answer to one node's nth question.
type pacedCloud struct {
	clock  *passClock
	takes  time.Duration
	answer func(node string, n int) (reason string, err error)

	mu    sync.Mutex
	log   []string
	count map[string]int
}

// pacedAuto and pacedSuccessor are the platforms of autoFixture and
// successorFixture with a pacedCloud for their provider's answers.
type pacedAuto struct {
	*autoCloudPlatform
	cloud *pacedCloud
}

type pacedSuccessor struct {
	*successorPlatform
	cloud *pacedCloud
}

func (p pacedAuto) RecoveryEligibility(_ context.Context, pin cloud.NodeIdentity) (cloud.RecoveryEligibility, error) {
	return p.cloud.eligibility(pin)
}

func (p pacedSuccessor) RecoveryEligibility(_ context.Context, pin cloud.NodeIdentity) (cloud.RecoveryEligibility, error) {
	return p.cloud.eligibility(pin)
}

func (p *pacedCloud) eligibility(pin cloud.NodeIdentity) (cloud.RecoveryEligibility, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.count == nil {
		p.count = map[string]int{}
	}
	p.log = append(p.log, pin.Node)
	p.count[pin.Node]++
	p.clock.add(p.takes)
	reason, err := "", error(nil)
	if p.answer != nil {
		reason, err = p.answer(pin.Node, p.count[pin.Node])
	}
	return cloud.RecoveryEligibility{Identity: pin, Mode: cloud.RepairOff, ReplaceAllowed: reason == "" && err == nil,
		RecycleAllowed: reason == "" && err == nil, Reason: reason}, err
}

// pass runs one reconcile pass, ten seconds after the one before it began,
// and returns the nodes the provider was asked about in it, in order.
func (p *pacedCloud) pass(c *Controller, began *time.Time) []string {
	*began = began.Add(10 * time.Second)
	p.clock.mu.Lock()
	if p.clock.t.Before(*began) {
		p.clock.t = *began
	}
	p.clock.mu.Unlock()
	p.mu.Lock()
	p.log = nil
	p.mu.Unlock()
	c.reconcile(context.Background())
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.log)
}

// paceChecks puts a pacedCloud in front of c's platform and its clock under
// c's turns.
func paceChecks(c *Controller, takes time.Duration, answer func(string, int) (string, error)) (*pacedCloud, *time.Time) {
	clock := &passClock{t: time.Now()}
	p := &pacedCloud{clock: clock, takes: takes, answer: answer}
	switch under := c.platform.(type) {
	case *autoCloudPlatform:
		c.platform = pacedAuto{under, p}
	case *successorPlatform:
		c.platform = pacedSuccessor{under, p}
	default:
		panic(fmt.Sprintf("no paced platform for %T", under))
	}
	c.turns.now = clock.now
	began := clock.t
	return p, &began
}

// storeWithoutPeers lists incidents only by node: an incident that opens
// compares itself with no other one, which takes long for hundreds.
type storeWithoutPeers struct{ *sqlite.Store }

func (s storeWithoutPeers) ListIncidents(ctx context.Context, f store.IncidentFilter) ([]*types.Incident, error) {
	if f.Node == "" {
		return nil, nil
	}
	return s.Store.ListIncidents(ctx, f)
}

// waitingIncidents opens n incidents on nodes of their own, and evaluates
// them: the next pass asks the provider. The dry-run gate has slots places
// for remediations.
func waitingIncidents(t *testing.T, mode recoverymode.Mode, n, slots int) (*Controller, *sqlite.Store, []string) {
	t.Helper()
	settings := autoSettings()
	settings.MaxConcurrentNodes, settings.MaxUnhealthyPercent = 0, 100
	c, st, _ := autoFixture(t, mode, settings, 0)
	c.gate = safety.NewGate(safety.Limits{MaxConcurrentRemediations: slots, MaxConcurrentReboots: slots, DryRun: true})
	c.flap = safety.NewFlapDetector(100000, time.Hour)
	ids := make([]string, n)
	c.store = storeWithoutPeers{st}
	for i := range n {
		if err := st.UpsertNode(context.Background(), &types.Node{Name: turnNode(i), Labels: map[string]string{"pool": "train"}}); err != nil {
			t.Fatal(err)
		}
		ids[i] = openOn(t, c, turnNode(i))
	}
	c.store = st
	c.reconcile(context.Background())
	return c, st, ids
}

// shownHold is the hold that kubeneuronctl status and the panel show for id.
func shownHold(t *testing.T, st *sqlite.Store, id string) string {
	t.Helper()
	entries := trail(t, st, id)
	if a := types.RecoveryAvailabilityFromAudit(entries); a != nil && a.Status == "unavailable" {
		return a.Reason
	}
	if h := types.CurrentHold(entries); h != nil {
		return h.Result
	}
	return ""
}

// The time of a pass and the wait it makes for each number of waiting
// incidents, in the figures the documents and the task state.
func TestCheckTurnsWaitAtMostTheStatedTime(t *testing.T) {
	if passCheckBudget != 2*time.Second || checkTurnAge != time.Minute || providerCheckTimeout != 30*time.Second {
		t.Fatalf("budget %s, age %s, limit of one check %s; want 2s, 1m0s, 30s", passCheckBudget, checkTurnAge, providerCheckTimeout)
	}
	for _, tc := range []struct {
		held    int
		takes   time.Duration
		perPass int
		wait    time.Duration
	}{
		{200, 20 * time.Millisecond, 100, 70 * time.Second},
		{500, 20 * time.Millisecond, 100, 70 * time.Second},
		{200, 100 * time.Millisecond, 20, 100 * time.Second},
		{500, 100 * time.Millisecond, 20, 250 * time.Second},
		{200, 500 * time.Millisecond, 4, 500 * time.Second},
		{500, 500 * time.Millisecond, 4, 1250 * time.Second},
	} {
		t.Run(fmt.Sprintf("%d held, %s a check", tc.held, tc.takes), func(t *testing.T) {
			start := time.Unix(0, 0)
			clock := &passClock{t: start}
			turns := &checkTurns{now: clock.now}
			key := cloudAssessmentKey{step: "cordon", state: types.StateEvaluating}
			lastPass := make([]int, tc.held)
			for i := range lastPass {
				lastPass[i] = -1
			}
			longest, most := 0, 0
			for pass := range 400 {
				// Passes do not start to the millisecond: a check that is a
				// little less than a minute old waits for the next one.
				late := time.Duration(1-pass/6%2) * 5 * time.Millisecond
				if next := start.Add(time.Duration(pass)*10*time.Second + late); clock.t.Before(next) {
					clock.t = next
				}
				given := 0
				ask := func(i int) {
					id := turnNode(i)
					if v, _, _ := turns.ask(id, key, turnJump{}); v != turnNow {
						return
					}
					given++
					if last := lastPass[i]; last >= 0 {
						longest = max(longest, pass-last)
					}
					lastPass[i] = pass
					began := clock.now()
					clock.add(tc.takes)
					turns.done(id, key, turnJump{}, began, false, turnHold{})
				}
				turns.begin()
				for _, id := range turns.due() {
					if !turns.room() {
						break
					}
					var i int
					if _, err := fmt.Sscanf(id, "node-%d", &i); err != nil {
						t.Fatal(err)
					}
					ask(i)
				}
				for i := range tc.held {
					ask(i)
				}
				turns.end()
				most = max(most, given)
			}
			for i, last := range lastPass {
				if last < 0 {
					t.Fatalf("incident %d never had a turn", i)
				}
				longest = max(longest, 400-1-last)
			}
			if most != tc.perPass {
				t.Errorf("%d checks in one pass, want %d", most, tc.perPass)
			}
			if got := time.Duration(longest) * 10 * time.Second; got != tc.wait {
				t.Errorf("the longest wait between two checks of one incident is %s, want %s", got, tc.wait)
			}
		})
	}
}

// What the time of a pass and the queue do for one incident, on the turns
// alone.
func TestCheckTurnsQueue(t *testing.T) {
	key := cloudAssessmentKey{step: "cordon", state: types.StateEvaluating}
	fixture := func() (*checkTurns, *passClock) {
		clock := &passClock{t: time.Unix(0, 0)}
		return &checkTurns{now: clock.now}, clock
	}
	turn := func(t *testing.T, turns *checkTurns, clock *passClock, id string, jump turnJump, takes time.Duration) {
		t.Helper()
		if v, _, _ := turns.ask(id, key, jump); v != turnNow {
			t.Fatalf("%s has verdict %d, want a check now", id, v)
		}
		began := clock.now()
		clock.add(takes)
		turns.done(id, key, jump, began, false, turnHold{})
	}

	t.Run("the first turn of a pass is given after refusals used its time", func(t *testing.T) {
		turns, clock := fixture()
		turns.begin()
		began := clock.now()
		clock.add(3 * time.Second)
		(&startCheck{turns: turns, id: "starting", began: began, took: 3 * time.Second, refused: &turnHold{}}).end()
		if !turns.room() {
			t.Error("a pass without a turn yet has no room for one")
		}
		turn(t, turns, clock, "first", turnJump{}, 0)
		if v, _, _ := turns.ask("second", key, turnJump{}); v != turnQueued {
			t.Errorf("the second incident has verdict %d, want it queued", v)
		}
	})

	t.Run("an incident goes before the others once for one reason", func(t *testing.T) {
		turns, clock := fixture()
		inRemediation := turnJump{step: "cordon"}
		turns.begin()
		turn(t, turns, clock, "waits", turnJump{}, time.Second)
		turn(t, turns, clock, "in-remediation", inRemediation, 3*time.Second)
		turns.end()

		clock.add(2 * checkTurnAge)
		turns.begin()
		turn(t, turns, clock, "slow", turnJump{}, 3*time.Second)
		for id, jump := range map[string]turnJump{"in-remediation": inRemediation, "waits": {}} {
			if v, _, _ := turns.ask(id, key, jump); v != turnQueued {
				t.Fatalf("%s has verdict %d, want it queued", id, v)
			}
		}
		if got := turns.due(); !slices.Equal(got, []string{"waits", "in-remediation"}) {
			t.Errorf("the turns come in the order %v, want the one checked longest ago first", got)
		}
		if v, _, _ := turns.ask("in-remediation", key, turnJump{step: "drain"}); v != turnQueued {
			t.Fatalf("in-remediation has verdict %d, want it queued", v)
		}
		if got := turns.due(); !slices.Equal(got, []string{"in-remediation", "waits"}) {
			t.Errorf("the turns come in the order %v, want the one at a new step first", got)
		}
	})

	t.Run("incidents that go before the others leave them every second turn", func(t *testing.T) {
		turns, clock := fixture()
		turns.begin()
		turn(t, turns, clock, "slow", turnJump{}, 3*time.Second)
		if v, _, _ := turns.ask("waits", key, turnJump{}); v != turnQueued {
			t.Fatalf("the incident has verdict %d, want it queued", v)
		}
		turns.end()
		// One check a pass, and one more decided round in each.
		var got []string
		for pass := range 4 {
			clock.add(10 * time.Second)
			decided := turnJump{step: "cordon", epoch: 1, decided: true}
			turns.mu.Lock()
			for _, id := range []string{"a", "b"} {
				turns.entries[fmt.Sprint(id, pass)] = &checkTurn{queued: true, due: clock.now(), jump: true, jumpAt: clock.now()}
			}
			turns.mu.Unlock()
			turns.begin()
			id := turns.due()[0]
			jump := turnJump{}
			if id != "waits" {
				jump = decided
			}
			turn(t, turns, clock, id, jump, 3*time.Second)
			got = append(got, id)
			turns.end()
		}
		if want := []string{"a0", "waits", "b0", "a1"}; !slices.Equal(got, want) {
			t.Errorf("the turns went to %v, want %v", got, want)
		}
	})

	t.Run("a place for the check right before the step passes on", func(t *testing.T) {
		turns, clock := fixture()
		pass := func(takes time.Duration) {
			clock.add(10 * time.Second)
			turns.begin()
			turn(t, turns, clock, fmt.Sprint("slow", clock.now().Unix()), turnJump{}, takes)
			turns.chooseStarter()
		}
		refuse := func(id string) {
			(&startCheck{turns: turns, id: id, began: clock.now(), refused: &turnHold{}}).end()
		}
		turns.begin()
		for _, id := range []string{"a", "b", "c"} {
			began := clock.now()
			if v, _, _ := turns.ask(id, key, turnJump{}); v != turnNow {
				t.Fatalf("%s has verdict %d, want a check now", id, v)
			}
			turns.done(id, key, turnJump{}, began, true, turnHold{})
		}
		turns.end()
		pass(3 * time.Second)
		if !turns.mayRecheck("c") {
			t.Fatal("the first check right before a step was refused")
		}
		refuse("c")
		if turns.mayRecheck("a") || turns.mayRecheck("b") {
			t.Fatal("a second check right before a step after the time was used up")
		}
		turns.end()

		// a has the place, but the gate would not admit its step now.
		pass(3 * time.Second)
		if turns.mayRecheck("b") {
			t.Error("b was asked about before a, which waits as long and comes first")
		}
		turns.leaveStart("a")
		if !turns.mayRecheck("b") {
			t.Error("the place of an incident that the gate would not admit is lost to the others")
		}
		refuse("b")
		if turns.mayRecheck("a") {
			t.Error("a was asked about after the check of the pass was used")
		}
		turns.end()

		// a has the place and does not come to its step.
		pass(3 * time.Second)
		turns.end()
		pass(3 * time.Second)
		if !turns.mayRecheck("b") {
			t.Error("a keeps the place from the others though it did not come to its step")
		}
		turns.end()
	})

	t.Run("an incident whose check expired in the pass keeps its place for the check right before the step", func(t *testing.T) {
		turns, clock := fixture()
		pass := func(ids ...string) {
			turns.begin()
			for _, id := range ids {
				if v, _, _ := turns.ask(id, key, turnJump{}); v != turnNow {
					t.Fatalf("%s has verdict %d, want a check now", id, v)
				}
				turns.done(id, key, turnJump{}, clock.now(), true, turnHold{})
			}
			turn(t, turns, clock, fmt.Sprint("slow", clock.now().Unix()), turnJump{}, 3*time.Second)
			turns.chooseStarter()
		}
		start := func(id string) bool {
			if !turns.mayRecheck(id) {
				return false
			}
			(&startCheck{turns: turns, id: id, began: clock.now()}).end()
			return true
		}
		pass("a", "b", "c")
		if !start("c") || start("a") {
			t.Fatal("want the first check right before a step for c, and none for a")
		}
		clock.add(time.Second)
		if start("b") {
			t.Fatal("a second check right before a step after the time was used up")
		}
		turns.end()

		// The last check of a stands when the pass begins and not when the
		// walk comes to it.
		clock.add(50 * time.Second)
		pass()
		clock.add(10 * time.Second)
		if v, _, _ := turns.ask("a", key, turnJump{}); v != turnQueued {
			t.Fatalf("a has verdict %d, want it queued", v)
		}
		if !start("d") {
			t.Error("the check that a cannot use is lost to the others")
		}
		turns.end()

		clock.add(10 * time.Second)
		pass("a", "b")
		if start("b") || !start("a") {
			t.Error("a lost its place to b, which waits less long")
		}
		turns.end()
	})

	t.Run("a renewed check keeps the place of its incident, a refusal or another step gives it up", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			renew func(turns *checkTurns, now time.Time)
			first string
		}{
			{"renewed", func(turns *checkTurns, now time.Time) { turns.done("a", key, turnJump{}, now, true, turnHold{}) }, "a"},
			{"refused", func(turns *checkTurns, now time.Time) { turns.done("a", key, turnJump{}, now, false, turnHold{}) }, "b"},
			{"at another step", func(turns *checkTurns, now time.Time) {
				next := key
				next.step = "drain"
				turns.done("a", next, turnJump{}, now, true, turnHold{})
			}, "b"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				turns, clock := fixture()
				allow := func(ids ...string) {
					for _, id := range ids {
						turns.done(id, key, turnJump{}, clock.now(), true, turnHold{})
					}
				}
				turns.begin()
				for _, id := range []string{"a", "b"} {
					if v, _, _ := turns.ask(id, key, turnJump{}); v != turnNow {
						t.Fatalf("%s has verdict %d, want a check now", id, v)
					}
				}
				allow("a", "b")
				(&startCheck{turns: turns, id: "starting", began: clock.now(), took: 3 * time.Second}).end()
				// a waits a second longer than b, and is refused the check
				// once more after b.
				for _, id := range []string{"a", "b", "a"} {
					if turns.mayRecheck(id) {
						t.Fatalf("%s has a check right before its step, want none left in the pass", id)
					}
					clock.add(time.Second)
				}
				turns.end()

				clock.add(checkTurnAge)
				turns.begin()
				tc.renew(turns, clock.now())
				clock.add(checkTurnAge)
				allow("a", "b")
				turns.chooseStarter()
				if turns.starter != tc.first {
					t.Errorf("the check right before a step is kept for %q, want %q", turns.starter, tc.first)
				}
				turns.end()
			})
		}
	})

	t.Run("only an incident not checked at its step waits for a first check", func(t *testing.T) {
		turns, clock := fixture()
		turns.begin()
		turn(t, turns, clock, "checked", turnJump{}, 0)
		turns.end()

		clock.add(2 * checkTurnAge)
		turns.begin()
		turn(t, turns, clock, "slow", turnJump{}, 3*time.Second)
		if v, _, first := turns.ask("checked", key, turnJump{}); v != turnQueued || first {
			t.Errorf("the checked incident has verdict %d, first %t, want it queued and not for its first check", v, first)
		}
		next := key
		next.step = "drain"
		if v, _, first := turns.ask("checked", next, turnJump{}); v != turnQueued || !first {
			t.Errorf("at its next step the incident has verdict %d, first %t, want it queued for the first check", v, first)
		}
		if v, _, first := turns.ask("new", key, turnJump{}); v != turnQueued || !first {
			t.Errorf("a new incident has verdict %d, first %t, want it queued for the first check", v, first)
		}
		round := next
		round.state = types.StateAwaitingApproval
		if v, _, first := turns.ask("open", round, turnJump{}); v != turnQueued || first {
			t.Errorf("an open approval round has verdict %d, first %t, want it queued and not for its first check", v, first)
		}
		if v, _, first := turns.ask("decided", round, turnJump{step: "drain", epoch: 1, decided: true}); v != turnQueued || !first {
			t.Errorf("a decided round has verdict %d, first %t, want it queued for the first check", v, first)
		}
	})

	t.Run("a turn that moved its incident counts against the pass and keeps no answer", func(t *testing.T) {
		turns, clock := fixture()
		turns.begin()
		if v, _, _ := turns.ask("moved", key, turnJump{}); v != turnNow {
			t.Fatalf("verdict %d, want a check now", v)
		}
		began := clock.now()
		clock.add(3 * time.Second)
		turns.drop("moved", began)
		if turns.room() {
			t.Error("the time of the turn is not counted")
		}
		if turns.waiting("moved") {
			t.Error("the incident is still queued")
		}
		turns.end()

		clock.add(10 * time.Second)
		turns.begin()
		turn(t, turns, clock, "moved", turnJump{}, 0)
	})

	t.Run("an incident that no longer waits leaves its places", func(t *testing.T) {
		turns, clock := fixture()
		turns.begin()
		began := clock.now()
		for _, id := range []string{"gone", "waits"} {
			if v, _, _ := turns.ask(id, key, turnJump{}); v != turnNow {
				t.Fatalf("%s has verdict %d, want a check now", id, v)
			}
			turns.done(id, key, turnJump{}, began, true, turnHold{})
		}
		clock.add(3 * time.Second)
		(&startCheck{turns: turns, id: "starting", began: began, took: 3 * time.Second}).end()
		for _, id := range []string{"gone", "waits"} {
			if turns.mayRecheck(id) {
				t.Fatalf("%s has a check right before its step, want none left in the pass", id)
			}
		}
		turns.end()

		turns.begin()
		turns.keep(map[string]bool{"waits": true})
		turns.chooseStarter()
		if turns.starter != "waits" {
			t.Errorf("the check right before a step is kept for %q, want the incident that waits", turns.starter)
		}
		turns.end()
		clock.add(2 * checkTurnAge)
		if due := turns.due(); !slices.Equal(due, []string{"waits"}) {
			t.Errorf("due for a check: %v, want only the incident that waits", due)
		}
	})
}

// The check right before a step goes to an incident whose last check passed: one
// that was refused waits for its next turn.
func TestRefusedIncidentIsNotKeptAStartCheck(t *testing.T) {
	key := cloudAssessmentKey{step: "cordon", state: types.StateEvaluating}
	for _, passed := range []bool{true, false} {
		clock := &passClock{t: time.Unix(0, 0)}
		turns := &checkTurns{now: clock.now}
		turns.begin()
		began := clock.now()
		if v, _, _ := turns.ask("waits", key, turnJump{}); v != turnNow {
			t.Fatalf("the first incident of a pass has verdict %d, want its turn", v)
		}
		turns.done("waits", key, turnJump{}, began, passed, turnHold{})
		clock.add(3 * time.Second)
		(&startCheck{turns: turns, id: "starting", began: began, took: 3 * time.Second}).end()
		if turns.mayRecheck("waits") {
			t.Fatal("the pass has a check right before a step left, want none")
		}
		turns.end()

		turns.begin()
		turns.chooseStarter()
		if got := turns.starter == "waits"; got != passed {
			t.Errorf("last check passed %t: the check right before a step is kept for the incident %t", passed, got)
		}
		turns.end()
	}
}

// An incident that has a remediation slot goes before one that has waited
// longer for its check without one.
func TestIncidentWithASlotIsCheckedFirst(t *testing.T) {
	for _, slot := range []bool{false, true} {
		c, st, ids := waitingIncidents(t, recoverymode.Automatic, 3, 0)
		p, _ := paceChecks(c, 3*time.Second, func(string, int) (string, error) { return "the node's group is being changed", nil })
		ctx := context.Background()
		step := &playbook.Step{Name: "cordon", Action: "platform.cordon"}
		c.turns.begin()
		p.clock.add(time.Second)
		for i, id := range ids {
			inc := incidentState(t, st, id)
			inc.RemediationSlotHeld = slot && i == 2
			verdict, turn := c.takeTurn(ctx, inc, step, step)
			if want := map[bool]turnVerdict{true: turnNow, false: turnQueued}[i == 0]; verdict != want {
				t.Fatalf("incident %d has verdict %d, want %d", i, verdict, want)
			}
			p.clock.add(3 * time.Second)
			turn.finish(false)
		}
		c.turns.end()
		want := []string{ids[1], ids[2]}
		if slot {
			want = []string{ids[2], ids[1]}
		}
		if got := c.turns.due(); !slices.Equal(got, want) {
			t.Errorf("with a slot %t the turns come in the order %v, want %v", slot, got, want)
		}
	}
}

// An incident that has ended leaves nothing in the turns: a pass forgets it.
func TestPassForgetsTheTurnsOfEndedIncidents(t *testing.T) {
	c, st, ids := waitingIncidents(t, recoverymode.Automatic, 2, 0)
	p, began := paceChecks(c, 100*time.Millisecond, func(string, int) (string, error) { return "the node's group is being changed", nil })
	if asked := p.pass(c, began); len(asked) != 2 {
		t.Fatalf("the provider was asked about %v, want both incidents", asked)
	}
	inc := incidentState(t, st, ids[0])
	if err := c.transition(context.Background(), inc, types.StateSuperseded, "system", "test", "ended", nil); err != nil {
		t.Fatal(err)
	}
	p.pass(c, began)
	if c.turns.entries[ids[0]] != nil || c.turns.entries[ids[1]] == nil {
		t.Errorf("the turns know the ended incident %t and the waiting one %t, want only the waiting one",
			c.turns.entries[ids[0]] != nil, c.turns.entries[ids[1]] != nil)
	}
}

// 200 incidents that wait, at 100 ms a check: every pass asks about 20 of
// them, the ones that waited longest, whether the provider's answer is a
// refusal or an error, and each shows a hold from the first pass on.
func TestWaitingIncidentsAreCheckedInTurn(t *testing.T) {
	c, st, ids := waitingIncidents(t, recoverymode.Automatic, 200, 0)
	cleared := false
	p, began := paceChecks(c, 100*time.Millisecond, func(node string, n int) (string, error) {
		switch {
		case cleared:
			return "", nil
		case strings.HasSuffix(node, "7"):
			return "", errors.New("throttled")
		}
		return "the node's group is being changed", nil
	})
	var first []string
	for pass := range 10 {
		asked := p.pass(c, began)
		if len(asked) != 20 {
			t.Fatalf("pass %d asked the provider %d times, want 20", pass, len(asked))
		}
		first = append(first, asked...)
		if pass > 0 {
			continue
		}
		for _, id := range ids {
			if shownHold(t, st, id) == "" {
				t.Fatalf("incident %s shows no hold after the first pass:\n%s", id, dump(trail(t, st, id)))
			}
		}
	}
	requireEachOnce(t, first, 200)
	var second []string
	for range 10 {
		second = append(second, p.pass(c, began)...)
	}
	if !slices.Equal(first, second) {
		t.Errorf("the second round is not in the order of the first:\n%v\n%v", first, second)
	}
	cleared = true
	var third []string
	for range 10 {
		third = append(third, p.pass(c, began)...)
	}
	if !slices.Equal(first, third) {
		t.Errorf("the third round is not in the order of the first:\n%v\n%v", first, third)
	}
	for _, id := range ids {
		if a := types.RecoveryAvailabilityFromAudit(trail(t, st, id)); a != nil && a.Status == "unavailable" {
			t.Fatalf("incident %s still shows %q ten passes after the provider allowed it", id, a.Reason)
		}
	}
}

func requireEachOnce(t *testing.T, asked []string, n int) {
	t.Helper()
	seen := map[string]int{}
	for _, node := range asked {
		seen[node]++
	}
	for i := range n {
		if seen[turnNode(i)] != 1 {
			t.Fatalf("the provider was asked %d times about %s, want once", seen[turnNode(i)], turnNode(i))
		}
	}
	if len(seen) != n {
		t.Fatalf("the provider was asked about %d nodes, want %d", len(seen), n)
	}
}

// Many rounds approved at once go before the incidents that only wait, in
// every second turn at least, and still share the time of a pass.
func TestApprovedRoundsShareTheTimeOfAPass(t *testing.T) {
	const approved, waiting = 24, 12
	c, st, ids := waitingIncidents(t, recoverymode.Approval, approved+waiting, 1000)
	p, began := paceChecks(c, 0, func(node string, n int) (string, error) {
		if node >= turnNode(approved) {
			return "the node's group is being changed", nil
		}
		return "", nil
	})
	ctx := context.Background()
	for _, id := range ids[:approved] {
		waitSettled(t, c, st, id, func(inc *types.Incident) bool { return inc.State == types.StateAwaitingApproval })
	}
	p.takes = 500 * time.Millisecond
	*began = began.Add(5 * time.Minute) // every check is due
	for _, id := range ids[:approved] {
		if err := c.DecideApproval(ctx, id, "bob", "test", types.ApprovalApproved, 0, "ok", ""); err != nil {
			t.Fatal(err)
		}
	}
	decided, others := map[string]bool{}, 0
	for pass := 0; len(decided) < approved; pass++ {
		if pass == 12 {
			t.Fatalf("only %d of %d approved incidents were checked in %d passes", len(decided), approved, pass)
		}
		asked := p.pass(c, began)
		if len(asked) == 0 || len(asked) > 4 {
			t.Fatalf("pass %d asked the provider %d times, want 1 to 4", pass, len(asked))
		}
		for _, node := range asked {
			if node < turnNode(approved) {
				decided[node] = true
			} else if others++; others > len(decided) {
				t.Fatalf("pass %d asked about %s, the %dth that only waits, when %d of %d approved incidents had their turn",
					pass, node, others, len(decided), approved)
			}
		}
	}
	for range 40 {
		if asked := p.pass(c, began); len(asked) > 4 {
			t.Fatalf("a later pass asked the provider %d times, want at most 4", len(asked))
		}
	}
	for _, id := range ids[approved:] {
		if shownHold(t, st, id) == "" {
			t.Errorf("incident %s shows no hold", id)
		}
	}
}

// addTurnNodes puts n nodes more into the pool of a successorFixture and
// opens an incident on each.
func addTurnNodes(t *testing.T, c *Controller, st *sqlite.Store, n int) []string {
	t.Helper()
	ids := make([]string, n)
	for i := range n {
		if err := st.UpsertNode(context.Background(), &types.Node{Name: turnNode(i), Labels: map[string]string{"pool": "train"}}); err != nil {
			t.Fatal(err)
		}
		ids[i] = openVendorIncident(t, c, turnNode(i), types.AcceleratorVendorNVIDIA)
	}
	c.reconcile(context.Background())
	return ids
}

func isCordoned(p *successorPlatform, node string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.cordoned[node]) > 0
}

// The answer an incident got in its turn starts nothing: the provider is
// asked again right before the node is cordoned, and what it says then holds
// the step. The next question comes a minute later.
func TestStepIsCheckedAgainRightBeforeItStarts(t *testing.T) {
	platform := newSuccessorPlatform()
	c, st, _ := successorFixture(t, recoverymode.Approval, platform, recoverymode.RemoveFirst)
	p, began := paceChecks(c, 100*time.Millisecond, func(node string, n int) (string, error) {
		if n%2 == 0 && n < 5 {
			return "the node's group is being changed", nil
		}
		return "", nil
	})
	id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
	c.reconcile(context.Background())
	// The refusal comes 100 ms into its pass, so the pass that starts a minute
	// after that one is too early for it.
	for pass, want := range []int{2, 0, 0, 0, 0, 0, 0, 2} {
		if asked := p.pass(c, began); len(asked) != want {
			t.Fatalf("pass %d asked the provider %d times, want %d\n%s", pass, len(asked), want, dump(trail(t, st, id)))
		}
		if isCordoned(platform, "n1") {
			t.Fatalf("pass %d cordoned the node on an answer that the provider had taken back", pass)
		}
		if shownHold(t, st, id) == "" {
			t.Fatalf("pass %d: the incident shows no hold\n%s", pass, dump(trail(t, st, id)))
		}
	}
	waitSettled(t, c, st, id, func(*types.Incident) bool {
		p.pass(c, began)
		return isCordoned(platform, "n1")
	})
}

// A pool that refuses the step right before it starts is the incident's turn
// like a refusal of the provider: the next check is due a minute later, and
// each pass until then counts the step as deferred.
func TestPoolRefusalRightBeforeTheStepIsPaced(t *testing.T) {
	platform := newSuccessorPlatform()
	c, st, _ := successorFixture(t, recoverymode.Approval, platform, recoverymode.RemoveFirst)
	p, began := paceChecks(c, 100*time.Millisecond, func(_ string, n int) (string, error) {
		if n == 2 { // the check right before the step; the pool answered in the turn
			platform.markerErr = errors.New("throttled")
			c.poolMarks.mu.Lock()
			clear(c.poolMarks.checks)
			c.poolMarks.mu.Unlock()
		}
		return "", nil
	})
	id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
	c.reconcile(context.Background())
	deferred := func() float64 {
		return testutil.ToFloat64(metrics.DestructiveStepsDeferred.WithLabelValues(metrics.DeferRecoveryUnavailable))
	}
	for pass, want := range []int{2, 0, 0, 0, 0, 0, 0, 1} {
		before := deferred()
		if asked := p.pass(c, began); len(asked) != want {
			t.Fatalf("pass %d asked the provider %d times, want %d\n%s", pass, len(asked), want, dump(trail(t, st, id)))
		}
		if got := deferred() - before; got != 1 {
			t.Errorf("pass %d counts %v deferrals, want 1", pass, got)
		}
	}
	if isCordoned(platform, "n1") {
		t.Error("the node was cordoned although its pool could not be read")
	}
}

// A turn reads the pool's tags again, whatever is kept of the last read: the
// incident goes on in the first turn after the tags can be read.
func TestTurnReadsThePoolTagsAgain(t *testing.T) {
	platform := newSuccessorPlatform()
	platform.markerErr = errors.New("throttled")
	c, st, _ := successorFixture(t, recoverymode.Approval, platform, recoverymode.RemoveFirst)
	p, began := paceChecks(c, 100*time.Millisecond, nil)
	id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
	c.reconcile(context.Background())
	p.pass(c, began)
	if a := types.RecoveryAvailabilityFromAudit(trail(t, st, id)); a == nil || !strings.Contains(a.Reason, "could not be read") {
		t.Fatalf("want the step held by the unread tags\n%s", dump(trail(t, st, id)))
	}
	platform.mu.Lock()
	platform.markerErr = nil
	platform.mu.Unlock()
	reads := platform.tagReads()
	// Only the clock of the turns moves: what is kept of the read is not old.
	for pass := range 5 {
		p.pass(c, began)
		if got := platform.tagReads(); got != reads {
			t.Fatalf("pass %d read the tags before the incident's turn", pass)
		}
	}
	for range 2 {
		p.pass(c, began)
	}
	if platform.tagReads() == reads {
		t.Errorf("the incident's turn did not read the tags\n%s", dump(trail(t, st, id)))
	}
	waitSettled(t, c, st, id, func(*types.Incident) bool { return isCordoned(platform, "n1") })
}

// A read of the pool's tags that failed is kept for the minute as a failure,
// not as a pool without a tag, and is not made again until then. The pools
// table has no reason to read the pool again for it.
func TestFailedReadOfThePoolTagsIsKeptAsAFailure(t *testing.T) {
	platform := newSuccessorPlatform()
	platform.markerErr = errors.New("throttled")
	c, st, _ := successorFixture(t, recoverymode.Approval, platform, recoverymode.RemoveFirst)
	inc := incidentState(t, st, openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA))
	if inc.CloudIdentity == nil {
		t.Fatal("the incident has no cloud identity, want one to read the pool by")
	}
	c.inventory.mu.Lock()
	c.inventory.nodePools = map[string]string{"n1": "train"}
	c.inventory.pools = []types.PoolAvailability{{Pool: "train", ReplacementStatus: "unavailable", ReplacementReasonCode: successorTagLeft}}
	c.inventory.changed = nil
	c.inventory.mu.Unlock()
	for n := range 2 {
		if left, err := c.leftMarkerOf(context.Background(), inc); left != nil || !errors.Is(err, platform.markerErr) {
			t.Errorf("answer %d is %v, %v, want the failure of the read", n, left, err)
		}
	}
	if got := platform.tagReads(); got != 1 {
		t.Errorf("the tags were read %d times within the minute, want once", got)
	}
	c.inventory.mu.Lock()
	defer c.inventory.mu.Unlock()
	if len(c.inventory.changed) != 0 {
		t.Error("the failed read counts as the end of the tag that the pools table shows")
	}
}

// A pool that waits for an operator is named to a held replacement although
// the pool's tags could not be read: a person can act on the first.
func TestPoolLeftForAnOperatorIsNamedBeforeItsUnreadTags(t *testing.T) {
	p := newPlannedPlatform()
	p.labels = map[string]string{poolLabels[0].label: "gpu"}
	c, st := plannedFixture(t, p)
	held := leaveForOperator(t, c, st, "n3", "gpu")
	p.mu.Lock()
	p.markerErr = errors.New("throttled")
	p.mu.Unlock()
	id := openOn(t, c, "n1")
	step(t, c, st, id, 20)
	entries := trail(t, st, id)
	if hold := poolWaitsText("gpu", held, "; KubeNeuron does not start this step"); !auditHas(entries, "recovery-unavailable", hold) {
		t.Errorf("want held with %q%s", hold, dump(entries))
	}
	if p.tagReads() == 0 || p.cordonedNode("n1") {
		t.Errorf("%d reads of the tags, cordoned %t; want the tags read and the node left alone", p.tagReads(), p.cordonedNode("n1"))
	}
}

// waitingForOneSlot is two incidents, on n2 and n3, whose step the gate
// refuses: the incident on n1 has the only remediation slot.
func waitingForOneSlot(t *testing.T) (*Controller, *sqlite.Store, []string) {
	t.Helper()
	platform := newSuccessorPlatform()
	c, st, _ := successorFixture(t, recoverymode.Approval, platform, recoverymode.RemoveFirst)
	one := safety.Limits{MaxConcurrentRemediations: 1, MaxConcurrentReboots: 1}
	config := *c.runtimeConfig(context.Background())
	config.SafetyLimits = &one
	if err := c.InstallRuntimeConfig(config); err != nil {
		t.Fatal(err)
	}
	holder := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
	parkedAt(t, c, st, holder, "drain")
	ids := []string{openVendorIncident(t, c, "n2", types.AcceleratorVendorNVIDIA), openVendorIncident(t, c, "n3", types.AcceleratorVendorNVIDIA)}
	c.reconcile(context.Background())
	return c, st, ids
}

// Incidents that the provider allows and that wait for the one remediation
// slot ask it once a minute, not again on every pass.
func TestIncidentsWaitingForASlotAskOnlyInTheirTurn(t *testing.T) {
	c, st, ids := waitingForOneSlot(t)
	platform := c.platform.(*successorPlatform)
	p, began := paceChecks(c, 100*time.Millisecond, nil)
	for pass := range 12 {
		asked := slices.DeleteFunc(p.pass(c, began), func(node string) bool { return node == "n1" })
		want := 0
		if pass%6 == 0 {
			want = len(ids)
		}
		if len(asked) != want {
			t.Fatalf("pass %d asked the provider about %v, want %d questions", pass, asked, want)
		}
	}
	for _, id := range ids {
		if got := shownHold(t, st, id); !strings.Contains(got, "the limit on targets in repair at once is reached") {
			t.Errorf("incident %s shows %q, want the remediation limit", id, got)
		}
	}
	if isCordoned(platform, "n2") || isCordoned(platform, "n3") {
		t.Error("a node was cordoned without a slot")
	}
}

// An incident that waits for a remediation slot does not keep the check right
// before a step that the pass reserves for the longest wait.
func TestIncidentWithoutASlotGivesUpItsStartCheck(t *testing.T) {
	c, _, ids := waitingForOneSlot(t)
	p, began := paceChecks(c, 100*time.Millisecond, nil)
	p.pass(c, began)
	for _, id := range ids {
		e := c.turns.entries[id]
		if e == nil || !e.passed {
			t.Fatalf("incident %s has no passed check: %+v", id, e)
		}
		e.startSince = *began
	}
	p.pass(c, began)
	for _, id := range ids {
		if e := c.turns.entries[id]; e == nil || !e.startSince.IsZero() {
			t.Errorf("incident %s keeps its place for the check right before its step: %+v", id, e)
		}
	}
}

// Approved incidents that wait for the one remediation slot ask the provider
// once a minute too.
func TestApprovedIncidentsBehindOneSlotAskOnlyInTheirTurn(t *testing.T) {
	c, st, platform, ids := approvedBehindOneSlot(t, 8)
	p, began := paceChecks(c, 10*time.Millisecond, nil)
	last := map[string]int{}
	for pass := range 20 {
		for _, node := range p.pass(c, began) {
			if at, asked := last[node]; asked && node != "n1" && pass-at < 6 {
				t.Errorf("the provider was asked about %s in passes %d and %d, less than a minute apart", node, at, pass)
			}
			last[node] = pass
		}
	}
	for i := range ids {
		if n := p.count[turnNode(i)]; n < 2 || n > 4 {
			t.Errorf("the provider was asked %d times about %s in 20 passes, want 2 to 4", n, turnNode(i))
		}
	}
	requireHeldForTheSlot(t, st, platform, ids)
}

// Checks right before the step that refuse it use the time of the pass too.
func TestRefusalsRightBeforeTheStepShareTheTimeOfAPass(t *testing.T) {
	platform := newSuccessorPlatform()
	c, st, _ := successorFixture(t, recoverymode.Approval, platform, recoverymode.RemoveFirst)
	ids := addTurnNodes(t, c, st, 8)
	p, began := paceChecks(c, 500*time.Millisecond, nil)
	inTurn := map[string]bool{}
	p.answer = func(node string, n int) (string, error) {
		// The first question about a node in a pass is its turn or, when it
		// had that in an earlier pass, the one right before the step.
		if !inTurn[node] {
			inTurn[node] = true
			return "", nil
		}
		return "the node's group is being changed", nil
	}
	for pass := range 12 {
		asked := p.pass(c, began)
		if len(asked) > 5 {
			t.Fatalf("pass %d asked the provider %d times, want at most 5: %v", pass, len(asked), asked)
		}
		for _, id := range ids {
			if shownHold(t, st, id) == "" {
				t.Fatalf("pass %d: incident %s shows no hold\n%s", pass, id, dump(trail(t, st, id)))
			}
		}
	}
	for i := range ids {
		if p.count[turnNode(i)] < 2 {
			t.Errorf("the provider was asked %d times about %s, want its turn and the check before the step", p.count[turnNode(i)], turnNode(i))
		}
		if isCordoned(platform, turnNode(i)) {
			t.Errorf("%s was cordoned", turnNode(i))
		}
	}
}

// Every incident gets the check right before its step in the end, also when
// each pass has time for one such check only and those that are refused come
// first in the walk: the one that waits longest for it is asked about.
func TestChecksRightBeforeTheStepGoRound(t *testing.T) {
	platform := newSuccessorPlatform()
	c, st, _ := successorFixture(t, recoverymode.Approval, platform, recoverymode.RemoveFirst)
	ids := addTurnNodes(t, c, st, 16)
	p, began := paceChecks(c, time.Second, nil)
	var mu sync.Mutex
	last := map[string]int{}
	pass := 0
	p.answer = func(node string, _ int) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		for i, id := range ids {
			if turnNode(i) == node && !c.turns.waiting(id) {
				last[node] = pass
				if i == 0 {
					return "", nil
				}
				return "the node's group is being changed", nil
			}
		}
		return "", nil
	}
	const passes = 100
	checked, putOff := map[string]bool{}, false
	for pass = range passes {
		if asked := p.pass(c, began); len(asked) > 5 {
			t.Fatalf("pass %d asked the provider %d times, want at most 5: %v", pass, len(asked), asked)
		} else {
			for _, node := range asked {
				checked[node] = true
			}
		}
		for i, id := range ids {
			held := shownHold(t, st, id)
			if checked[turnNode(i)] && strings.Contains(held, "cordon"+waitingForFirstCheck) {
				t.Fatalf("pass %d: %s was checked and shows %q", pass, turnNode(i), held)
			}
			putOff = putOff || strings.Contains(held, "cordon"+waitingForStartCheck)
		}
		if pass < 40 {
			continue
		}
		for i := 1; i < len(ids); i++ {
			if at, ok := last[turnNode(i)]; !ok || pass-at > 40 {
				t.Fatalf("pass %d: the last check right before the step of %s was in pass %d (%t), want one in 40 passes", pass, turnNode(i), at, ok)
			}
		}
	}
	if !isCordoned(platform, turnNode(0)) {
		t.Errorf("%s was not cordoned: the provider let its step start", turnNode(0))
	}
	if !putOff {
		t.Error("no incident showed that it waits for the check right before its step")
	}
}

// The same when each pass begins so late that the last checks stand no longer:
// the turns renew them first, two in a pass. An incident that has no turn in a
// pass cannot use that pass's check right before a step and keeps its place.
func TestChecksRightBeforeTheStepGoRoundInSlowPasses(t *testing.T) {
	for _, tc := range []struct {
		nodes  int
		within int // passes between two such checks of one incident
	}{{2, 3}, {8, 9}} {
		t.Run(fmt.Sprintf("%d nodes", tc.nodes), func(t *testing.T) {
			const passes = 100
			platform := newSuccessorPlatform()
			c, st, _ := successorFixture(t, recoverymode.Approval, platform, recoverymode.RemoveFirst)
			ids := addTurnNodes(t, c, st, tc.nodes)
			p, began := paceChecks(c, time.Second, nil)
			var mu sync.Mutex
			pass, live := 0, 0
			last, longest := make([]int, tc.nodes), make([]int, tc.nodes)
			p.answer = func(node string, _ int) (string, error) {
				mu.Lock()
				defer mu.Unlock()
				for i, id := range ids {
					if turnNode(i) == node && !c.turns.waiting(id) {
						live++
						longest[i], last[i] = max(longest[i], pass-last[i]), pass
						return "the node's group is being changed", nil
					}
				}
				return "", nil
			}
			for range passes {
				mu.Lock()
				pass++
				mu.Unlock()
				p.pass(c, began)
				p.clock.add(61 * time.Second)
			}
			if live < 90 || live > passes {
				t.Errorf("%d checks right before a step in %d passes, want about one in each", live, passes)
			}
			for i := range ids {
				if longest[i] = max(longest[i], pass-last[i]); longest[i] > tc.within {
					t.Errorf("%s waited %d passes for its check right before the step, want at most %d", turnNode(i), longest[i], tc.within)
				}
			}
		})
	}
}

// A check right before a step counts against the pass, also when the provider
// let the step start and something else held it.
func TestCheckWithoutAStartCountsAgainstThePass(t *testing.T) {
	platform := newSuccessorPlatform()
	c, st, _ := successorFixture(t, recoverymode.Approval, platform, recoverymode.RemoveFirst)
	ids := addTurnNodes(t, c, st, 20)
	kube := fake.NewSimpleClientset()
	c.ConfigurePublishedConfig(kube.CoreV1().ConfigMaps("kube-neuron"), "kn")
	loadDigest(t, c, "loaded")
	publishDigest(t, kube, "loaded")
	p, began := paceChecks(c, 50*time.Millisecond, nil)
	byNode := map[string]string{}
	for i, id := range ids {
		byNode[turnNode(i)] = id
	}
	live := 0
	p.answer = func(node string, _ int) (string, error) {
		if c.turns.waiting(byNode[node]) {
			return "", nil
		}
		// Right before the step, a changed configuration is published: the
		// pass read the earlier one, so only the last check before the start
		// sees it.
		live++
		p.clock.add(250 * time.Millisecond)
		publishDigest(t, kube, "changed")
		return "", nil
	}
	p.pass(c, began)
	// Six turns of 50 ms and six checks of 300 ms are 2.1 s.
	if live != 6 {
		t.Errorf("the provider was asked %d times right before a step that did not start, want 6 times", live)
	}
	published, first := 0, 0
	for _, id := range ids {
		switch held := shownHold(t, st, id); {
		case strings.Contains(held, "has not yet loaded the published configuration"):
			published++
		case strings.Contains(held, waitingForFirstCheck):
			first++
		}
	}
	if published != 6 || first != 14 {
		t.Errorf("%d incidents are held for the published configuration and %d wait for their first check, want 6 and 14", published, first)
	}
	for i := range 20 {
		if isCordoned(platform, turnNode(i)) {
			t.Errorf("%s was cordoned", turnNode(i))
		}
	}
}

// An incident queued for its next check stays in the hold it has, however long
// ago the last check was; one that is not queued leaves it.
func TestQueuedIncidentKeepsItsProviderHold(t *testing.T) {
	c, st, ids := waitingIncidents(t, recoverymode.Automatic, 12, 0)
	p, began := paceChecks(c, 0, func(string, int) (string, error) {
		return "", &cloud.RecoveryHold{Code: cloud.HoldReadFailed, Reason: "the group could not be read"}
	})
	p.pass(c, began)
	lines := func() string {
		var all []string
		for _, l := range c.ProviderHolds(context.Background()) {
			all = append(all, l.Line)
		}
		return strings.Join(all, "\n")
	}
	if got := lines(); !strings.Contains(got, "12 incidents wait") {
		t.Fatalf("status shows %q, want 12 incidents", got)
	}
	// At one check a pass, eleven stay queued.
	p.takes = 3 * time.Second
	*began = began.Add(time.Minute)
	if asked := p.pass(c, began); len(asked) != 1 {
		t.Fatalf("the provider was asked %d times, want once", len(asked))
	}
	c.providerHoldMu.Lock()
	for _, s := range c.providerHolds {
		s.at = time.Now().Add(-time.Hour)
	}
	c.providerHoldMu.Unlock()
	if got := lines(); !strings.Contains(got, "11 incidents wait") {
		t.Errorf("status shows %q, want the 11 queued incidents", got)
	}
	for _, id := range ids {
		if shownHold(t, st, id) == "" {
			t.Errorf("incident %s shows no hold", id)
		}
	}
}

// An incident that waits for its first check says so once, not on every pass
// and not again after a restart, and the first check's answer replaces it.
func TestFirstCheckIsAnnouncedOnce(t *testing.T) {
	c, st, ids := waitingIncidents(t, recoverymode.Automatic, 3, 0)
	p, began := paceChecks(c, 3*time.Second, func(string, int) (string, error) { return "the node's group is being changed", nil })
	asked := p.pass(c, began)
	if len(asked) != 1 {
		t.Fatalf("the provider was asked %d times, want once", len(asked))
	}
	waitRows := func(id string) int {
		n := 0
		for _, row := range holdRows(t, st, id) {
			if strings.HasSuffix(row.Result, waitingForFirstCheck) {
				n++
			}
		}
		return n
	}
	for i, id := range ids {
		want := 1
		if turnNode(i) == asked[0] {
			want = 0
		}
		if got := waitRows(id); got != want {
			t.Errorf("incident on %s has %d rows about its first check, want %d", turnNode(i), got, want)
		}
	}
	// A new leader knows no turns and no holds: every incident is queued
	// again, and shows the hold it has.
	c.turns.reset()
	c.holds.reset()
	if asked := p.pass(c, began); len(asked) != 1 {
		t.Fatalf("the provider was asked %d times, want once", len(asked))
	}
	for range 4 {
		p.pass(c, began)
	}
	for i, id := range ids {
		if got := waitRows(id); got > 1 || (got == 1) == (turnNode(i) == asked[0]) {
			t.Errorf("incident on %s has %d rows about its first check", turnNode(i), got)
		}
		if got := shownHold(t, st, id); !strings.Contains(got, "the node's group is being changed") {
			t.Errorf("incident on %s shows %q, want the provider's answer", turnNode(i), got)
		}
	}
	// An incident that shows the provider's answer keeps it while a new
	// leader has not checked it yet.
	var before []int
	for _, id := range ids {
		before = append(before, waitRows(id))
	}
	c.turns.reset()
	c.holds.reset()
	checked := map[string]bool{}
	for pass := range 2 {
		asked := p.pass(c, began)
		if len(asked) != 1 {
			t.Fatalf("pass %d asked the provider %d times, want once", pass, len(asked))
		}
		checked[asked[0]] = true
		for i, id := range ids {
			if _, known := c.holds.last(id); !known && !checked[turnNode(i)] {
				t.Errorf("pass %d left the hold that the trail shows for %s unknown, so every pass reads the trail", pass, turnNode(i))
			}
			ageHoldRow(c, id, holdRowInterval)
		}
	}
	for i, id := range ids {
		if got := waitRows(id); got != before[i] {
			t.Errorf("incident on %s has %d rows about its first check after a restart, want %d as before", turnNode(i), got, before[i])
		}
	}
}

// The row about the first check does not delay the row of what holds the
// incident once it was checked.
func TestFirstCheckRowGivesWayToTheNextHold(t *testing.T) {
	c, st, ids := waitingForOneSlot(t)
	p, began := paceChecks(c, 3*time.Second, nil)
	p.pass(c, began)
	waited := 0
	for _, id := range ids {
		if strings.HasSuffix(shownHold(t, st, id), waitingForFirstCheck) {
			waited++
		}
	}
	if waited == 0 {
		t.Fatal("no incident waits for its first check")
	}
	for range 3 {
		p.pass(c, began)
	}
	for _, id := range ids {
		if got := shownHold(t, st, id); !strings.Contains(got, "the limit on targets in repair at once is reached") {
			t.Errorf("incident %s shows %q, want the remediation limit", id, got)
		}
	}
}

// Turns go to the incident that waits longest for one. A free slot does not:
// it goes to the first in the walk, whichever was checked first.
func TestFreeSlotGoesInTheOrderOfTheWalk(t *testing.T) {
	ctx := context.Background()
	platform := newSuccessorPlatform()
	c, st, _ := successorFixture(t, recoverymode.Approval, platform, recoverymode.RemoveFirst)
	config := *c.runtimeConfig(ctx)
	config.SafetyLimits = &safety.Limits{MaxConcurrentRemediations: 1, MaxConcurrentReboots: 1}
	if err := c.InstallRuntimeConfig(config); err != nil {
		t.Fatal(err)
	}
	addTurnNodes(t, c, st, 2)
	refused := true
	p, began := paceChecks(c, 100*time.Millisecond, func(string, int) (string, error) {
		if refused {
			return "the node's group is being changed", nil
		}
		return "", nil
	})
	if asked := p.pass(c, began); len(asked) != 2 {
		t.Fatalf("the provider was asked about %v, want both nodes", asked)
	}
	walk, err := st.ListIncidents(ctx, store.IncidentFilter{States: []types.IncidentState{types.StateEvaluating}})
	if err != nil || len(walk) != 2 {
		t.Fatalf("%d incidents wait (%v), want 2", len(walk), err)
	}
	first, second := walk[0], walk[1]
	c.turns.mu.Lock()
	c.turns.entries[second.ID].at = c.turns.entries[first.ID].at.Add(-time.Second)
	c.turns.mu.Unlock()
	refused = false
	*began = began.Add(checkTurnAge)
	// Both turns, then the check right before the step of the one that starts.
	// The step itself asks once more, on its own time.
	want := []string{second.Target.Node, first.Target.Node, first.Target.Node}
	asked := p.pass(c, began)
	c.waitBackground()
	if len(asked) < len(want) || !slices.Equal(asked[:len(want)], want) {
		t.Errorf("the provider was asked about %v, want %v", asked, want)
	}
	if platform.cordonedNode(second.Target.Node) || !platform.cordonedNode(first.Target.Node) {
		t.Errorf("cordoned %s: %v, %s: %v; want only the first in the walk", first.Target.Node, platform.cordonedNode(first.Target.Node),
			second.Target.Node, platform.cordonedNode(second.Target.Node))
	}
}

// An incident that a pass held for another reason, before it came to its
// check, has no answer that still stands: it is checked in the pass after
// that hold ended.
func TestIncidentIsCheckedOnceAnotherHoldEnds(t *testing.T) {
	platform := newSuccessorPlatform()
	c, st, _ := successorFixture(t, recoverymode.Approval, platform, recoverymode.RemoveFirst)
	addTurnNodes(t, c, st, 1)
	p, began := paceChecks(c, 100*time.Millisecond, func(string, int) (string, error) {
		return "the node's group is being changed", nil
	})
	node := turnNode(0)
	for pass, now := range []struct {
		paused bool
		asked  int
	}{{false, 1}, {false, 0}, {true, 0}, {false, 1}, {false, 0}} {
		setNodePaused(t, st, node, now.paused)
		if asked := p.pass(c, began); len(asked) != now.asked {
			t.Fatalf("pass %d asked the provider %d times, want %d", pass, len(asked), now.asked)
		}
	}
}

// An incident whose step still runs is the step's to change: a check that is
// due waits until the step has ended.
func TestRunningStepGetsNoCheck(t *testing.T) {
	c, _, ids := waitingIncidents(t, recoverymode.Automatic, 1, 0)
	p, began := paceChecks(c, 100*time.Millisecond, func(string, int) (string, error) {
		return "the node's group is being changed", nil
	})
	if asked := p.pass(c, began); len(asked) != 1 {
		t.Fatalf("the provider was asked %d times, want once", len(asked))
	}
	running := func(is bool) {
		c.inFlightMu.Lock()
		defer c.inFlightMu.Unlock()
		if is {
			c.inFlight[ids[0]] = true
		} else {
			delete(c.inFlight, ids[0])
		}
	}
	running(true)
	*began = began.Add(checkTurnAge)
	if asked := p.pass(c, began); len(asked) != 0 {
		t.Fatalf("the provider was asked about %v while its step runs", asked)
	}
	running(false)
	if asked := p.pass(c, began); len(asked) != 1 {
		t.Fatalf("the provider was asked %d times after the step ended, want once", len(asked))
	}
}

// A turn that moves its incident leaves no answer and no place behind, and
// counts against the pass.
func TestTurnThatMovesItsIncidentLeavesNoAnswer(t *testing.T) {
	for name, move := range map[string]func(*types.Incident){
		"another state":    func(inc *types.Incident) { inc.State = types.StateNeedsHuman },
		"another step":     func(inc *types.Incident) { inc.StepIndex++ },
		"another playbook": func(inc *types.Incident) { inc.Playbook += "-next" },
		"another attempt":  func(inc *types.Incident) { inc.Attempt++ },
	} {
		t.Run(name, func(t *testing.T) {
			c, st, ids := waitingIncidents(t, recoverymode.Automatic, 1, 0)
			inc := incidentState(t, st, ids[0])
			clock := &passClock{t: time.Now()}
			c.turns.now = clock.now
			c.turns.begin()
			step := &playbook.Step{Name: "cordon", Action: "platform.cordon"}
			verdict, turn := c.takeTurn(context.Background(), inc, step, step)
			if verdict != turnNow {
				t.Fatalf("the first incident of a pass has verdict %d, want its turn", verdict)
			}
			clock.add(3 * time.Second)
			move(inc)
			turn.finish(true)
			if e := c.turns.entries[inc.ID]; e != nil {
				t.Errorf("the turn left %+v, want nothing", *e)
			}
			if c.turns.room() {
				t.Error("the pass has time left after a turn of 3 s")
			}
		})
	}
}

// An incident that shows the provider's answer, and never waited for a first
// check, is remembered as such while a new leader has not checked it: its
// trail is not read again on every pass.
func TestQueuedIncidentWithAnAnswerIsRemembered(t *testing.T) {
	c, _, ids := waitingIncidents(t, recoverymode.Automatic, 3, 0)
	held := func(string, int) (string, error) { return "the node's group is being changed", nil }
	p, began := paceChecks(c, 500*time.Millisecond, held)
	if asked := p.pass(c, began); len(asked) != 3 {
		t.Fatalf("the provider was asked %d times, want for each incident", len(asked))
	}
	c.turns.reset()
	c.holds.reset()
	p.takes = 3 * time.Second
	asked := p.pass(c, began)
	if len(asked) != 1 {
		t.Fatalf("the provider was asked %d times, want once", len(asked))
	}
	for i, id := range ids {
		if _, known := c.holds.last(id); !known && turnNode(i) != asked[0] {
			t.Errorf("the hold of %s is not remembered", turnNode(i))
		}
	}
}

// An answer counts for the state it was given in: an incident that goes on to
// wait for approval is checked again there.
func TestIncidentThatGoesOnToApprovalIsCheckedAgain(t *testing.T) {
	c, st, platform, _ := approvedBehindOneSlot(t, 0)
	ids := addTurnNodes(t, c, st, 2)
	p, began := paceChecks(c, 3*time.Second, nil)
	asked := map[string]int{}
	for pass := range 5 {
		want := 1 // each check takes the time of a pass, also the second of an incident
		if pass == 4 {
			want = 0
		}
		got := 0
		for _, node := range p.pass(c, began) {
			if node == turnNode(0) || node == turnNode(1) {
				got++
				asked[node]++
			}
		}
		if got != want {
			t.Fatalf("pass %d asked the provider %d times, want %d", pass, got, want)
		}
	}
	for i, id := range ids {
		if n := asked[turnNode(i)]; n != 2 {
			t.Errorf("the provider was asked %d times for %s, want once before and once after it moved", n, turnNode(i))
		}
		if state := incidentState(t, st, id).State; state != types.StateAwaitingApproval {
			t.Errorf("the incident on %s is %s, want it to wait for approval", turnNode(i), state)
		}
		if isCordoned(platform, turnNode(i)) {
			t.Errorf("%s was cordoned without a decision", turnNode(i))
		}
	}
}

// A controller that begins to lead knows no turns: another one may have led
// in between.
func TestWalkBeginsWithoutTurns(t *testing.T) {
	c, _, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 1)
	c.turns.entries = map[string]*checkTurn{"checked": {at: time.Now()}}
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	c.runWalk(ended)
	c.waitBackground()
	if len(c.turns.entries) != 0 {
		t.Fatalf("%d incidents have a turn when the walk begins, want none", len(c.turns.entries))
	}
}

// A replacement that waits between two checks counts as deferred on every
// pass, as one that is checked on every pass does.
func TestWaitBetweenTwoChecksCountsAsDeferred(t *testing.T) {
	platform := newSuccessorPlatform()
	platform.markerErr = errors.New("throttled")
	c, st, _ := successorFixture(t, recoverymode.Approval, platform, recoverymode.RemoveFirst)
	addTurnNodes(t, c, st, 1)
	p, began := paceChecks(c, 0, nil)
	deferred := func() float64 {
		return testutil.ToFloat64(metrics.DestructiveStepsDeferred.WithLabelValues(metrics.DeferRecoveryUnavailable))
	}
	for pass, want := range []int{1, 0, 0} {
		before := deferred()
		if asked := p.pass(c, began); len(asked) != want {
			t.Fatalf("pass %d asked the provider %d times, want %d", pass, len(asked), want)
		}
		if got := deferred() - before; got != 1 {
			t.Errorf("pass %d counts %v deferrals, want 1", pass, got)
		}
	}
}

// A provider that does not answer in time holds the step with a reason that
// says so, whatever the client makes of the ended call.
func TestProviderCheckEndsAtItsLimit(t *testing.T) {
	ctx := context.WithValue(context.Background(), checkDeadlineKey{}, time.Now().Add(10*time.Millisecond))
	for name, end := range map[string]func(context.Context) error{
		"the context's error":  func(ctx context.Context) error { return ctx.Err() },
		"an error of its own":  func(context.Context) error { return errors.New("request canceled") },
		"a wrapped cause":      func(ctx context.Context) error { return fmt.Errorf("get: %w", context.Cause(ctx)) },
		"a hold of the client": func(context.Context) error { return &cloud.RecoveryHold{Code: cloud.HoldReadFailed} },
		"a late success":       func(context.Context) error { return nil },
	} {
		got, err := answerInTime(ctx, func(ctx context.Context) (string, error) { <-ctx.Done(); return "late", end(ctx) })
		if err != errProviderNoAnswer || got != "" {
			t.Errorf("%s: %q, %v, want no answer and %v", name, got, err, errProviderNoAnswer)
		}
	}
	if err := answerErrInTime(context.Background(), func(ctx context.Context) error {
		if at, ok := ctx.Deadline(); !ok || time.Until(at) > providerCheckTimeout || time.Until(at) < providerCheckTimeout-5*time.Second {
			t.Errorf("a call without a check's limit ends at %v (%v), want in %s", at, ok, providerCheckTimeout)
		}
		return nil
	}); err != nil {
		t.Error(err)
	}
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	if err := answerErrInTime(stopped, func(ctx context.Context) error { return ctx.Err() }); !errors.Is(err, context.Canceled) {
		t.Errorf("a controller that stops: %v, want %v", err, context.Canceled)
	}
}

// The texts that say that a step waits for its turn, as they are printed.
func TestTurnHoldTexts(t *testing.T) {
	for got, want := range map[string]string{
		waitingForFirstCheck: " held: waiting for its turn for the next check with the cloud provider; KubeNeuron has not made that check yet",
		waitingForStartCheck: " held: waiting for its turn for the check with the cloud provider that KubeNeuron makes right before the step",
	} {
		if got != want {
			t.Errorf("the hold says %q, want %q", got, want)
		}
	}
}

// The hold of a check that the limit ended says that the check did not finish
// in time, it is shown as a read that failed, and the next check is a turn like
// any other.
func TestUnansweredCheckIsHeldAsUnanswered(t *testing.T) {
	c, st, ids := waitingIncidents(t, recoverymode.Automatic, 1, 0)
	p, began := paceChecks(c, 30*time.Second, func(string, int) (string, error) { return "", errProviderNoAnswer })
	if asked := p.pass(c, began); len(asked) != 1 {
		t.Fatalf("the provider was asked %d times, want once", len(asked))
	}
	if got := shownHold(t, st, ids[0]); !strings.Contains(got, "the check with the cloud provider did not finish within 30 seconds") {
		t.Errorf("the incident shows %q, want that the check did not finish", got)
	}
	if lines := c.ProviderHolds(context.Background()); len(lines) != 1 || !slices.Equal(lines[0].Codes, []string{cloud.HoldReadFailed}) {
		t.Errorf("status shows %+v, want the one hold with the reason code %s", lines, cloud.HoldReadFailed)
	}
	if asked := p.pass(c, began); len(asked) != 0 {
		t.Errorf("the next pass asked the provider again: %v", asked)
	}
}

// A check of the pool that the limit ended is kept as that, not as a call that
// failed: its hold says that the check did not finish and names no log line.
func TestUnansweredPoolCheckIsNotAFailedCall(t *testing.T) {
	for _, strategy := range []recoverymode.Strategy{recoverymode.AddFirst, recoverymode.RemoveFirst} {
		t.Run(string(strategy), func(t *testing.T) {
			platform := newSuccessorPlatform()
			platform.unavailable, platform.removeFirstRefusal = errProviderNoAnswer, errProviderNoAnswer
			c, st, _ := successorFixture(t, recoverymode.Approval, platform, strategy)
			p, began := paceChecks(c, 0, nil)
			id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
			c.reconcile(context.Background())
			p.pass(c, began)
			got := shownHold(t, st, id)
			if !strings.Contains(got, "the check with the cloud provider did not finish within 30 seconds") ||
				strings.Contains(got, "cloud operation failed") || strings.Contains(got, cloudLogHint) {
				t.Errorf("the incident shows %q, want only that the check did not finish\n%s", got, dump(trail(t, st, id)))
			}
		})
	}
}
