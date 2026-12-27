// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// countedRecords counts the calls of refusingRecordsPlatform that can fail.
type countedRecords struct {
	refusingRecordsPlatform
	release error
	calls   int
}

func (p *countedRecords) ReleaseCordonOwners(ctx context.Context, node string, owners []string) (bool, int, error) {
	p.calls++
	if p.release != nil {
		return false, 0, p.release
	}
	return p.refusingRecordsPlatform.ReleaseCordonOwners(ctx, node, owners)
}

func (p *countedRecords) MarkCordonHeldIfOwner(ctx context.Context, node, owner string) (bool, error) {
	p.calls++
	return p.refusingRecordsPlatform.MarkCordonHeldIfOwner(ctx, node, owner)
}

func (p *countedRecords) MarkCordonUnknownIfOwner(ctx context.Context, node, owner, token string) (bool, error) {
	p.calls++
	return p.refusingRecordsPlatform.MarkCordonUnknownIfOwner(ctx, node, owner, token)
}

func (p *countedRecords) DropHoldsUncordonedByHand(ctx context.Context, node string, owners []string) (bool, error) {
	p.calls++
	return p.refusingRecordsPlatform.DropHoldsUncordonedByHand(ctx, node, owners)
}

// countedClears counts the calls that clear the records of unknown cordons,
// which every pass makes.
type countedClears struct{ *countedRecords }

func (p countedClears) ClearUnknownCordonsReleasedByHand(ctx context.Context) ([]string, error) {
	p.calls++
	return p.refusingRecordsPlatform.ClearUnknownCordonsReleasedByHand(ctx)
}

// countedTaints counts the calls of refusingTaintPlatform that write to a node.
type countedTaints struct {
	*refusingTaintPlatform
	calls int
}

func (p *countedTaints) ApplyDegradedTaint(ctx context.Context, node, value, effect string) error {
	p.calls++
	return p.refusingTaintPlatform.ApplyDegradedTaint(ctx, node, value, effect)
}

func (p *countedTaints) RemoveDegradedTaint(ctx context.Context, node string) error {
	p.calls++
	return p.refusingTaintPlatform.RemoveDegradedTaint(ctx, node)
}

func (p *countedTaints) MarkDegradedTaintUnknown(ctx context.Context, node, token string) (bool, error) {
	p.calls++
	return p.refusingTaintPlatform.MarkDegradedTaintUnknown(ctx, node, token)
}

// countedOwners counts the writes of the taint's owners alone.
type countedOwners struct {
	*refusingTaintPlatform
	calls int
}

func (p *countedOwners) UpdateDegradedTaintOwners(ctx context.Context, node string, add, drop []string) error {
	p.calls++
	return p.refusingTaintPlatform.UpdateDegradedTaintOwners(ctx, node, add, drop)
}

// countedTaintClears counts the calls that clear the records of taints a human
// removed, which every pass makes.
type countedTaintClears struct {
	*refusingTaintPlatform
	calls int
}

func (p *countedTaintClears) ClearDegradedTaintRecords(ctx context.Context) ([]string, error) {
	p.calls++
	return p.refusingTaintPlatform.ClearDegradedTaintRecords(ctx)
}

// nodeWrite is a write of the janitors to a node that fails with err until fix.
type nodeWrite struct {
	name  string
	place retryPlace
	// every is set for the calls every pass makes, also after one succeeded.
	every bool
	setup func(t *testing.T, err error) (c *Controller, notices *failingNotifier, calls *int, fix func())
}

func nodeWrites() []nodeWrite {
	records := func(state types.IncidentState, byHand bool, fail func(*countedRecords, error)) func(*testing.T, error) (*Controller, *failingNotifier, *int, func()) {
		return func(t *testing.T, err error) (*Controller, *failingNotifier, *int, func()) {
			p := &countedRecords{}
			c, notices, _ := recordRefusalController(t, p, 0)
			inc := sharedCordonIncident("inc-1", types.ClassECCDBE)
			p.cordon(t.Context(), t, inc)
			if state != "" {
				storeIncident(t.Context(), t, c.store, inc, state)
			}
			p.unschedulable[inc.Target.Node] = !byHand
			fail(p, err)
			return c, notices, &p.calls, func() { fail(p, nil) }
		}
	}
	taints := func(setup func(*testing.T, *sqlite.Store, *refusingTaintPlatform, error), wrap func(*refusingTaintPlatform) (platform.Platform, *int)) func(*testing.T, error) (*Controller, *failingNotifier, *int, func()) {
		return func(t *testing.T, err error) (*Controller, *failingNotifier, *int, func()) {
			c, st, p, notices, _ := refusingTaintFixture(t, 0)
			setup(t, st, p, err)
			counted, calls := wrap(p)
			c.platform = counted
			return c, notices, calls, func() {
				p.applyErr, p.removeErr, p.ownersErr, p.markErr, p.clear = nil, nil, nil, nil, nil
			}
		}
	}
	writes := func(p *refusingTaintPlatform) (platform.Platform, *int) {
		counted := &countedTaints{refusingTaintPlatform: p}
		return counted, &counted.calls
	}
	return []nodeWrite{
		{name: "release of a finished incident's hold", place: retryHoldRelease,
			setup: records(types.StateResolved, false, func(p *countedRecords, err error) { p.release = err })},
		{name: "release of the hold on a replacement that stays", place: retryHoldRelease,
			setup: func(t *testing.T, err error) (*Controller, *failingNotifier, *int, func()) {
				p := &countedRecords{}
				c, notices, _ := recordRefusalController(t, p, 0)
				inc := sharedCordonIncident("inc-1", types.ClassECCDBE)
				ended := time.Now()
				inc.Successor = &types.SuccessorRecord{Outcome: types.SuccessorReplaced, EndedAt: &ended}
				storeIncident(t.Context(), t, c.store, inc, types.StateResolved)
				if err := p.CordonForOwner(t.Context(), "node-a", successorReleaseOwner(inc.ID), "kubeneuron: removing an unused replacement"); err != nil {
					t.Fatal(err)
				}
				p.unschedulable = map[string]bool{"node-a": true}
				p.release = err
				return c, notices, &p.calls, func() { p.release = nil }
			}},
		{name: "mark of a held cordon", place: retryHoldMark,
			setup: records(types.StateNeedsHuman, false, func(p *countedRecords, err error) { p.markHeld = err })},
		{name: "record of an unknown cordon", place: retryHoldUnknown,
			setup: records("", false, func(p *countedRecords, err error) { p.markUnknown = err })},
		{name: "holds on a node uncordoned by hand", place: retryHoldsDropped,
			setup: records(types.StateNeedsHuman, true, func(p *countedRecords, err error) { p.drop = err })},
		{name: "records of unknown cordons", place: retryUnknownCleared, every: true,
			setup: func(t *testing.T, err error) (*Controller, *failingNotifier, *int, func()) {
				p := countedClears{&countedRecords{}}
				p.clear = func() ([]string, error) { return nil, err }
				c, notices, _ := recordRefusalController(t, p, 0)
				return c, notices, &p.calls, func() { p.clear = nil }
			}},
		{name: "placing of the taint", place: retryTaintPlacing,
			setup: taints(func(t *testing.T, st *sqlite.Store, p *refusingTaintPlatform, err error) {
				openIncident(t, st, "inc-1", "n1", types.StateEvaluating)
				p.applyErr = err
			}, writes)},
		{name: "removal of the taint", place: retryTaintRemoval,
			setup: taints(func(t *testing.T, st *sqlite.Store, p *refusingTaintPlatform, err error) {
				p.mark("n1", "PreferNoSchedule")
				p.owners["n1"], p.recorded["n1"] = []string{"inc-1"}, true
				openIncident(t, st, "inc-1", "n1", types.StateResolved)
				p.removeErr = err
			}, writes)},
		{name: "record of an unknown taint", place: retryTaintUnknown,
			setup: taints(func(_ *testing.T, _ *sqlite.Store, p *refusingTaintPlatform, err error) {
				p.mark("n1", "PreferNoSchedule")
				p.owners["n1"], p.recorded["n1"] = []string{"inc-old"}, true
				p.markErr = err
			}, writes)},
		{name: "owners of the taint", place: retryTaintOwners,
			setup: taints(func(t *testing.T, st *sqlite.Store, p *refusingTaintPlatform, err error) {
				p.mark("n1", "PreferNoSchedule")
				openIncident(t, st, "inc-1", "n1", types.StateEvaluating)
				p.ownersErr = err
			}, func(p *refusingTaintPlatform) (platform.Platform, *int) {
				counted := &countedOwners{refusingTaintPlatform: p}
				return counted, &counted.calls
			})},
		{name: "records of taints removed by hand", place: retryTaintRecords, every: true,
			setup: taints(func(_ *testing.T, _ *sqlite.Store, p *refusingTaintPlatform, err error) {
				p.clear = func() ([]string, error) { return nil, err }
			}, func(p *refusingTaintPlatform) (platform.Platform, *int) {
				counted := &countedTaintClears{refusingTaintPlatform: p}
				return counted, &counted.calls
			})},
	}
}

func waitsAt(c *Controller, place retryPlace) int {
	n := 0
	for key := range c.janitorTurns.retries.entries {
		if key.place == place {
			n++
		}
	}
	return n
}

// A write to a node that failed is made again a minute later, not in each of
// the passes between. Once it went through, nothing of the wait is left. After
// a restart it is tried at once.
func TestAFailedNodeWriteWaitsAMinute(t *testing.T) {
	for _, tc := range nodeWrites() {
		t.Run(tc.name, func(t *testing.T) {
			c, _, calls, fix := tc.setup(t, errUnansweredRecord)
			_, passAt := janitorPassesAt(t, c)
			minuteOfPasses(passAt)
			if *calls != 2 {
				t.Fatalf("%d calls in a minute, want 2: at once and after the minute", *calls)
			}
			if n := waitsAt(c, tc.place); n != 1 {
				t.Fatalf("%d waits, want 1", n)
			}
			c.janitorTurns.reset()
			passAt(70 * time.Second)
			if *calls != 3 {
				t.Fatalf("%d calls after a restart, want the third at once", *calls)
			}
			fix()
			passAt(80 * time.Second)
			if *calls != 3 {
				t.Fatalf("%d calls, want none before the minute is over", *calls)
			}
			passAt(130 * time.Second)
			if *calls != 4 {
				t.Fatalf("%d calls, want the fourth after the minute", *calls)
			}
			if n := waitsAt(c, tc.place); n != 0 {
				t.Fatalf("%d waits after a call that went through", n)
			}
			passAt(140 * time.Second)
			want := 4
			if tc.every {
				want = 5
			}
			if *calls != want {
				t.Fatalf("%d calls after one that went through, want %d", *calls, want)
			}
		})
	}
}

// The notices that follow three refusals count the refusals: a pass that waits
// is none. One notice goes out, with the third.
func TestThePassesThatWaitAreNoRefusals(t *testing.T) {
	for _, tc := range nodeWrites() {
		switch tc.place {
		case retryHoldRelease, retryHoldsDropped, retryTaintRemoval, retryTaintRecords:
		default:
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			var refused error = platform.NodeChangeRefused{Node: "n1", Err: errRefusedRecord}
			c, notices, calls, _ := tc.setup(t, errors.Join(refused))
			_, passAt := janitorPassesAt(t, c)
			for at := time.Duration(0); at < 2*time.Minute; at += 10 * time.Second {
				passAt(at)
			}
			if *calls != 2 || len(notices.events) != 0 {
				t.Fatalf("%d calls and notices %v before the third try, want 2 and none", *calls, notices.kinds())
			}
			for at := 2 * time.Minute; at <= 5*time.Minute; at += 10 * time.Second {
				passAt(at)
			}
			if *calls != 6 || len(notices.events) != 1 {
				t.Fatalf("%d calls and notices %v after five minutes, want 6 and one", *calls, notices.kinds())
			}
		})
	}
}

// A notice that was not sent is tried again a minute later, and sent once.
func TestAnUnsentNoticeOfAKeptRecordWaitsAMinute(t *testing.T) {
	for _, tc := range nodeWrites() {
		if tc.place != retryHoldUnknown && tc.place != retryTaintUnknown {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			c, notices, _, _ := tc.setup(t, nil)
			notices.fail = 1
			_, passAt := janitorPassesAt(t, c)
			for at := time.Duration(0); at < time.Minute; at += 10 * time.Second {
				passAt(at)
			}
			if notices.fail != 0 || len(notices.events) != 0 {
				t.Fatalf("notices %v before the minute is over, want the failed one alone", notices.kinds())
			}
			passAt(time.Minute)
			passAt(3 * time.Minute)
			if len(notices.events) != 1 {
				t.Fatalf("notices = %v, want one", notices.kinds())
			}
		})
	}
}

// unreadIncident is a store that cannot read one incident.
type unreadIncident struct {
	store.Store
	fail bool
}

func (s *unreadIncident) GetIncident(ctx context.Context, id string) (*types.Incident, error) {
	if s.fail {
		return nil, errors.New("the database is locked")
	}
	return s.Store.GetIncident(ctx, id)
}

// A pass that could not read whose hold it is does not end the wait of its
// release.
func TestAnUnreadIncidentKeepsTheWaitOfItsHold(t *testing.T) {
	for _, place := range []retryPlace{retryHoldRelease, retryHoldsDropped} {
		for _, tc := range nodeWrites() {
			if tc.place != place {
				continue
			}
			t.Run(tc.name, func(t *testing.T) {
				c, _, calls, _ := tc.setup(t, errUnansweredRecord)
				st := &unreadIncident{Store: c.store}
				c.store = st
				_, passAt := janitorPassesAt(t, c)
				passAt(0)
				st.fail = true
				passAt(10 * time.Second)
				st.fail = false
				passAt(20 * time.Second)
				if *calls != 1 {
					t.Fatalf("%d calls, want the second only after the minute", *calls)
				}
			})
		}
	}
}

// nodeRecords stands for the calls that clear the records of several nodes. It
// asks for the turn of each node as the platform does, stops at an error that
// is no refusal, and counts the tries of each node.
type nodeRecords struct {
	stale  map[string]error // what a node's change ends with; nil clears it
	listed error
	tries  map[string]int
}

func (r *nodeRecords) clear(ctx context.Context) ([]string, error) {
	if r.listed != nil {
		return nil, r.listed
	}
	var cleared []string
	var refused []error
	for _, node := range slices.Sorted(maps.Keys(r.stale)) {
		try, done := platform.NodeTurn(ctx, node)
		if !try {
			continue
		}
		r.tries[node]++
		err := r.stale[node]
		done(err)
		if errors.Is(err, platform.ErrNodeChangeRefused) {
			refused = append(refused, platform.NodeChangeRefused{Node: node, Err: err})
			continue
		}
		if err != nil {
			return cleared, errors.Join(append(refused, err)...)
		}
		delete(r.stale, node)
		cleared = append(cleared, node)
	}
	return cleared, errors.Join(refused...)
}

type nodeCordonRecords struct {
	*countedRecords
	records *nodeRecords
}

func (p nodeCordonRecords) ClearUnknownCordonsReleasedByHand(ctx context.Context) ([]string, error) {
	return p.records.clear(ctx)
}

type nodeTaintRecords struct {
	*refusingTaintPlatform
	records *nodeRecords
}

func (p nodeTaintRecords) ClearDegradedTaintRecords(ctx context.Context) ([]string, error) {
	return p.records.clear(ctx)
}

// eachNodeClearing runs test for both calls that clear the records of several
// nodes.
func eachNodeClearing(t *testing.T, test func(t *testing.T, c *Controller, r *nodeRecords, notices *failingNotifier)) {
	t.Run("records of unknown cordons", func(t *testing.T) {
		r := &nodeRecords{stale: map[string]error{}, tries: map[string]int{}}
		c, notices, _ := recordRefusalController(t, nodeCordonRecords{&countedRecords{}, r}, 0)
		test(t, c, r, notices)
	})
	t.Run("records of taints removed by hand", func(t *testing.T) {
		r := &nodeRecords{stale: map[string]error{}, tries: map[string]int{}}
		c, _, p, notices, _ := refusingTaintFixture(t, 0)
		c.platform = nodeTaintRecords{p, r}
		test(t, c, r, notices)
	})
}

// A node whose change is refused waits by itself: the records of another node
// go on the pass after a human returned that node.
func TestARefusedNodeDoesNotHoldBackTheRecordsOfAnother(t *testing.T) {
	eachNodeClearing(t, func(t *testing.T, c *Controller, r *nodeRecords, _ *failingNotifier) {
		_, passAt := janitorPassesAt(t, c)
		r.stale["n1"] = errRefusedRecord
		passAt(0)
		r.stale["n2"] = nil
		passAt(10 * time.Second)
		if _, left := r.stale["n2"]; left || r.tries["n1"] != 1 {
			t.Fatalf("n2 left %t and %d tries of n1 after 10 s, want n2 cleared and one try", left, r.tries["n1"])
		}
		for at := 20 * time.Second; at <= 2*time.Minute; at += 10 * time.Second {
			passAt(at)
		}
		if r.tries["n1"] != 3 {
			t.Fatalf("%d tries of n1 in two minutes, want 3", r.tries["n1"])
		}
		c.janitorTurns.reset()
		passAt(130 * time.Second)
		if r.tries["n1"] != 4 {
			t.Fatalf("%d tries of n1 after a restart, want the fourth at once", r.tries["n1"])
		}
	})
}

// An unanswered change ends the call. The next pass leaves that node out and
// comes to the others, and a node the call did not come to keeps its wait.
func TestAnUnansweredNodeWaitsByItself(t *testing.T) {
	eachNodeClearing(t, func(t *testing.T, c *Controller, r *nodeRecords, _ *failingNotifier) {
		_, passAt := janitorPassesAt(t, c)
		r.stale["n2"] = errRefusedRecord
		passAt(0)
		r.stale["n1"], r.stale["n3"] = errUnansweredRecord, nil
		passAt(10 * time.Second)
		if _, left := r.stale["n3"]; !left {
			t.Fatal("n3 was cleared by the call that ended at n1")
		}
		passAt(20 * time.Second)
		if _, left := r.stale["n3"]; left {
			t.Fatal("n3 waits for n1")
		}
		for at := 30 * time.Second; at < time.Minute; at += 10 * time.Second {
			passAt(at)
		}
		if r.tries["n1"] != 1 || r.tries["n2"] != 1 {
			t.Fatalf("tries = %v within the minute, want one of n1 and of n2", r.tries)
		}
		passAt(time.Minute)
		passAt(70 * time.Second)
		if r.tries["n1"] != 2 || r.tries["n2"] != 2 {
			t.Fatalf("tries = %v after the minute, want two of n1 and of n2", r.tries)
		}
	})
}

// A list of the nodes that failed has a wait of its own.
func TestAnUnreadNodeListWaitsAMinute(t *testing.T) {
	eachNodeClearing(t, func(t *testing.T, c *Controller, r *nodeRecords, _ *failingNotifier) {
		_, passAt := janitorPassesAt(t, c)
		r.listed = errUnansweredRecord
		passAt(0)
		r.listed, r.stale["n1"] = nil, nil
		passAt(50 * time.Second)
		if len(r.tries) != 0 {
			t.Fatalf("tries = %v before the minute is over, want none", r.tries)
		}
		passAt(time.Minute)
		if r.tries["n1"] != 1 {
			t.Fatalf("tries = %v after the minute, want one", r.tries)
		}
	})
}

// Each node's refusals are counted by themselves: the notice about a node goes
// out with its own third refused try, and the passes between, in which the node
// waits, do not end the count.
func TestTheNoticeOfKeptTaintRecordsCountsItsOwnNode(t *testing.T) {
	r := &nodeRecords{stale: map[string]error{"n1": errRefusedRecord}, tries: map[string]int{}}
	c, _, p, notices, _ := refusingTaintFixture(t, 0)
	c.platform = nodeTaintRecords{p, r}
	_, passAt := janitorPassesAt(t, c)
	told := map[string]time.Duration{}
	for at := time.Duration(0); at <= 3*time.Minute; at += 10 * time.Second {
		if at == 30*time.Second {
			r.stale["n2"] = errRefusedRecord
		}
		passAt(at)
		for _, e := range notices.events[len(told):] {
			told[e.Node] = at
		}
	}
	if len(notices.events) != 2 || told["n1"] != 2*time.Minute || told["n2"] != 150*time.Second {
		t.Fatalf("notices = %v, want n1 at 2m0s and n2 at 2m30s", told)
	}
}

// A pass that leaves the whole clean-up out, because the calls before it used
// up its time, does not ask about the nodes. A node whose change was refused
// still waits its minute.
func TestARefusedNodeWaitsWhenItsCleanUpIsLeftOut(t *testing.T) {
	eachNodeClearing(t, func(t *testing.T, c *Controller, r *nodeRecords, _ *failingNotifier) {
		clock, passAt := janitorPassesAt(t, c)
		r.stale["n1"] = errRefusedRecord
		passAt(0)
		clock.add(10 * time.Second)
		c.janitorTurns.begin()
		ctx := withPassTurns(t.Context(), &c.janitorTurns)
		_, done := retryIn(ctx, retryKey{"other", retryStackRestore})
		clock.add(3 * time.Second)
		done(errUnansweredRecord)
		if _, ok := c.platform.(nodeTaintRecords); ok {
			c.clearDegradedTaintRecords(ctx)
		} else {
			c.clearUnknownCordonsReleasedByHand(ctx)
		}
		c.janitorTurns.walkedAll()
		c.janitorTurns.end()
		for _, at := range []time.Duration{20 * time.Second, 30 * time.Second, 50 * time.Second} {
			passAt(at)
			if r.tries["n1"] != 1 {
				t.Fatalf("%d tries of n1 after %v, want 1", r.tries["n1"], at)
			}
		}
		passAt(time.Minute)
		if r.tries["n1"] != 2 {
			t.Fatalf("%d tries of n1 after a minute, want 2", r.tries["n1"])
		}
	})
}
