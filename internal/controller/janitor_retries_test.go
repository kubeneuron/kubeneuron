// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

// twoLoops gives the reconcile walk and the janitors of one controller the same
// clock.
func twoLoops(t *testing.T) (c *Controller, clock *passClock, walk, janitors context.Context) {
	t.Helper()
	c, _ = newIngestTestController(t)
	clock = &passClock{t: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	c.turns.now, c.janitorTurns.now = clock.now, clock.now
	return c, clock, withPassTurns(t.Context(), &c.turns), withPassTurns(t.Context(), &c.janitorTurns)
}

// failFor makes the call of key fail after d, and fails the test when the call
// has to wait.
func failFor(t *testing.T, ctx context.Context, clock *passClock, key retryKey, d time.Duration) {
	t.Helper()
	try, done := retryIn(ctx, key)
	if !try {
		t.Fatalf("%+v waits", key)
	}
	clock.add(d)
	done(errors.New("no answer"))
}

func requireWaits(t *testing.T, ctx context.Context, key retryKey) {
	t.Helper()
	if try, _ := retryIn(ctx, key); try {
		t.Fatalf("%+v is made", key)
	}
}

// The failed calls of one loop take nothing of the other's time, and hold back
// none of its calls.
func TestEachLoopHasItsOwnTimeForFailedCalls(t *testing.T) {
	c, clock, walk, janitors := twoLoops(t)
	for _, tc := range []struct {
		name       string
		used, free context.Context
	}{{"the walk used its time", walk, janitors}, {"the janitors used theirs", janitors, walk}} {
		t.Run(tc.name, func(t *testing.T) {
			c.turns.begin()
			c.janitorTurns.begin()
			defer c.turns.end()
			defer c.janitorTurns.end()
			key := retryKey{"a", retryAbandoned}
			failFor(t, tc.used, clock, key, passRetryBudget)
			requireWaits(t, tc.used, retryKey{"b", retryAbandoned})
			failFor(t, tc.free, clock, key, passRetryBudget)
			requireWaits(t, tc.free, retryKey{"b", retryAbandoned})
			c.turns.reset()
			c.janitorTurns.reset()
		})
	}
}

// A complete pass of one loop ends no wait of the other.
func TestACompletePassEndsOnlyItsOwnWaits(t *testing.T) {
	c, clock, walk, janitors := twoLoops(t)
	loops := []struct {
		turns *checkTurns
		ctx   context.Context
	}{{&c.turns, walk}, {&c.janitorTurns, janitors}}
	key := retryKey{"a", retryAbandoned}
	for i, waiting := range loops {
		other := loops[1-i]
		waiting.turns.begin()
		failFor(t, waiting.ctx, clock, key, 0)
		waiting.turns.end()

		other.turns.begin()
		other.turns.walkedAll()
		other.turns.end()

		waiting.turns.begin()
		requireWaits(t, waiting.ctx, key)
		waiting.turns.walkedAll()
		waiting.turns.end()
		waiting.turns.begin()
		waiting.turns.walkedAll()
		waiting.turns.end()
		if n := len(waiting.turns.retries.entries); n != 0 {
			t.Fatalf("loop %d: %d waits left after its own complete pass without the call", i, n)
		}
	}
}

// Between two janitor passes only the interruptions are polled: such a pass
// ends no wait, and counts its own time.
func TestAnInterruptionPassEndsNoWait(t *testing.T) {
	c, clock, _, janitors := twoLoops(t)
	key := retryKey{"node-a", retryAbandoned}
	c.janitorTurns.begin()
	failFor(t, janitors, clock, key, passRetryBudget)
	c.janitorTurns.walkedAll()
	c.janitorTurns.end()

	c.interruptionPass(t.Context())
	if n := len(c.janitorTurns.retries.entries); n != 1 {
		t.Fatalf("%d waits after an interruption pass, want 1", n)
	}
	if c.janitorTurns.inPass {
		t.Fatal("the interruption pass did not end")
	}
	if got := c.janitorTurns.retries.failed; got != 0 {
		t.Fatalf("the interruption pass began with %s used", got)
	}

	c.janitorPass(t.Context())
	if n := len(c.janitorTurns.retries.entries); n != 0 {
		t.Fatalf("%d waits after a complete janitor pass, want 0", n)
	}
}

// The janitors' waits hold while the walk is between two passes.
func TestTheJanitorsWaitWithoutAWalk(t *testing.T) {
	c, clock, walk, janitors := twoLoops(t)
	key, calls := retryKey{"node-a", retryAbandoned}, 0
	for range 7 { // 0 s to 60 s
		c.janitorTurns.begin()
		if try, done := retryIn(janitors, key); try {
			calls++
			done(errors.New("no answer"))
		}
		c.janitorTurns.walkedAll()
		c.janitorTurns.end()
		if try, _ := retryIn(walk, key); !try {
			t.Fatal("a call outside a pass of the walk waits")
		}
		clock.add(10 * time.Second)
	}
	if calls != 2 {
		t.Fatalf("%d calls in a minute, want 2", calls)
	}
}

// A new leader begins without waits, in both loops.
func TestResetEndsTheWaitsOfBothLoops(t *testing.T) {
	c, clock, walk, janitors := twoLoops(t)
	for _, loop := range []struct {
		turns *checkTurns
		ctx   context.Context
	}{{&c.turns, walk}, {&c.janitorTurns, janitors}} {
		loop.turns.begin()
		failFor(t, loop.ctx, clock, retryKey{"a", retryAbandoned}, 0)
		loop.turns.end()
		loop.turns.reset()
		loop.turns.begin()
		failFor(t, loop.ctx, clock, retryKey{"a", retryAbandoned}, 0)
		loop.turns.end()
	}
}

// A janitor pass that could not read what its calls are for keeps the waits
// that still run. It drops the ones that are over: else those of calls nobody
// needs any more would take the place of the call that waits longest.
func TestAPassThatMissedSomeKeepsRunningWaits(t *testing.T) {
	c, clock, _, janitors := twoLoops(t)
	over, running := retryKey{"node-a", retryAbandoned}, retryKey{"node-b", retryAbandoned}
	c.janitorTurns.begin()
	failFor(t, janitors, clock, over, 0)
	clock.add(30 * time.Second)
	failFor(t, janitors, clock, running, 0)
	c.janitorTurns.end()

	clock.add(30 * time.Second)
	c.janitorTurns.begin()
	passMissed(janitors)
	c.janitorTurns.walkedAll()
	c.janitorTurns.end()
	if c.janitorTurns.retries.entries[over] != nil {
		t.Error("a wait that is over was kept")
	}
	if c.janitorTurns.retries.entries[running] == nil {
		t.Error("a wait that still runs was dropped")
	}

	c.janitorTurns.begin()
	c.janitorTurns.walkedAll()
	c.janitorTurns.end()
	if n := len(c.janitorTurns.retries.entries); n != 0 {
		t.Errorf("%d waits after a pass that missed none", n)
	}
}

// A janitor pass whose incidents could not be listed is one that missed some.
func TestAJanitorPassWithoutTheListMissedSome(t *testing.T) {
	c, base, _, _ := interruptionFixture(t, nil, liveLimits(), 1)
	st := &listlessStore{Store: base, fail: true}
	c.store = st
	c.janitorPass(t.Context())
	if !c.janitorTurns.retries.missed {
		t.Error("the pass counts as one that came to every call")
	}
	st.fail = false
	c.janitorPass(t.Context())
	if c.janitorTurns.retries.missed || !c.janitorTurns.retries.walked {
		t.Error("a pass that could read everything does not count as complete")
	}
}

// A janitor pass that could not list the checkpoint requests is one that missed
// some, although every other janitor came to its calls.
func TestAJanitorPassWithoutTheRequestsMissedSome(t *testing.T) {
	plat := &checkpointPlatform{}
	c, _, _ := checkpointFixture(t, plat, enabledPolicy())
	for _, err := range []error{errors.New("no answer"), nil} {
		plat.stampErr = err
		c.janitorPass(t.Context())
		if got := c.janitorTurns.retries.missed; got != (err != nil) {
			t.Errorf("listing error %v: missed = %v", err, got)
		}
	}
}

// Calls outside any pass never wait.
func TestACallOutsideAPassNeverWaits(t *testing.T) {
	_, clock, walk, janitors := twoLoops(t)
	for i, ctx := range []context.Context{t.Context(), walk, janitors} {
		for n := range 3 {
			t.Run(fmt.Sprintf("%d/%d", i, n), func(t *testing.T) {
				failFor(t, ctx, clock, retryKey{"a", retryAbandoned}, passRetryBudget)
			})
		}
	}
	passMissed(t.Context())
}
