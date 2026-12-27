// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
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

func (p *countedRecords) MarkCordonUnknownIfOwner(ctx context.Context, node, owner string) (bool, error) {
	p.calls++
	return p.refusingRecordsPlatform.MarkCordonUnknownIfOwner(ctx, node, owner)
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

func (p *countedTaints) MarkDegradedTaintUnknown(ctx context.Context, node string) (bool, error) {
	p.calls++
	return p.refusingTaintPlatform.MarkDegradedTaintUnknown(ctx, node)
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
