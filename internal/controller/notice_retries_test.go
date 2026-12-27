// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/interruption"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// noticePolls gives the janitor of c a clock of its own and returns the poll at
// a time after its start.
func noticePolls(t *testing.T, c *Controller) (clock *passClock, pollAt func(time.Duration)) {
	t.Helper()
	start := time.Now().Add(2 * checkTurnAge)
	clock = &passClock{t: start}
	c.janitorTurns.now = clock.now
	return clock, func(at time.Duration) {
		t.Helper()
		clock.add(start.Add(at).Sub(clock.now()))
		c.janitorTurns.begin()
		c.pollInterruptions(withPassTurns(t.Context(), &c.janitorTurns))
		c.janitorTurns.walkedAll()
		c.janitorTurns.end()
	}
}

// triesUntil makes a pass every 10 s from from to to, both included, and
// returns the seconds of the ones that raised count.
func triesUntil(from, to time.Duration, passAt func(time.Duration), count func() int) []int {
	var tried []int
	for at := from; at <= to; at += 10 * time.Second {
		before := count()
		passAt(at)
		if count() != before {
			tried = append(tried, int(at/time.Second))
		}
	}
	return tried
}

// soonTries are the seconds of the tries of a call of retrySoon that keeps
// failing for four minutes.
var soonTries = []int{0, 10, 20, 30, 40, 50, 60, 70, 80, 90, 100, 110, 120, 180, 240}

// unsavedNotice is a queued notice whose audit entry the store refuses.
func unsavedNotice(t *testing.T) (*Controller, *sqlite.Store, *auditFailingStore, *takeoverQueue, interruption.Notice) {
	t.Helper()
	c, st, plat := queueFixture(t)
	q := &takeoverQueue{queuePlatform: plat, machines: &machines{uids: map[string]string{"n1": "n1"}}}
	failing := &auditFailingStore{Store: st, fail: true}
	c.platform, c.store = q, failing
	n := queuedSpot("n1")
	q.deliver(n)
	return c, st, failing, q, n
}

// A notice that cannot be saved is read with its node on every pass for two
// minutes, then once a minute, and it is taken by the next try after the store
// is back. A controller that starts begins again at once.
func TestANoticeThatCannotBeSavedIsTriedSoonThenOnceAMinute(t *testing.T) {
	c, st, failing, q, n := unsavedNotice(t)
	reads := func() int { return q.reads }
	_, pollAt := noticePolls(t, c)
	if got := triesUntil(0, 4*time.Minute, pollAt, reads); !slices.Equal(got, soonTries) || q.reads != 15 {
		t.Fatalf("%d reads at %v, want one at each of %v", q.reads, got, soonTries)
	}
	if q.wasAcked(n.Key) {
		t.Fatal("a notice that was not saved is acknowledged")
	}

	c = restartWith(t, c, st, q)
	c.store = failing
	_, pollAt = noticePolls(t, c)
	if got := triesUntil(0, 3*time.Minute, pollAt, reads); !slices.Equal(got, soonTries[:14]) {
		t.Fatalf("reads at %v after the restart, want %v", got, soonTries[:14])
	}
	failing.fail = false
	if got := triesUntil(190*time.Second, 250*time.Second, pollAt, reads); !slices.Equal(got, []int{240}) {
		t.Fatalf("reads at %v, want one at 240", got)
	}
	if !q.wasAcked(n.Key) {
		t.Fatal("the saved notice is not acknowledged")
	}
	if left := len(c.janitorTurns.retries.entries); left != 0 {
		t.Fatalf("%d waits left", left)
	}
}

// One failed try does not cost a notice more than the time to the next pass.
func TestANoticeIsTakenOnThePassAfterAFailedTry(t *testing.T) {
	c, _, failing, q, n := unsavedNotice(t)
	_, pollAt := noticePolls(t, c)
	pollAt(0)
	failing.fail = false
	pollAt(10 * time.Second)
	if q.reads != 2 || !q.wasAcked(n.Key) {
		t.Fatalf("%d reads, acknowledged %v; want the notice taken by the second", q.reads, q.wasAcked(n.Key))
	}
}

// A saved notice whose acknowledgement fails is still on the queue on every
// pass: its node is read again like after a failure.
func TestANoticeThatIsNotAcknowledgedIsReadOnceAMinute(t *testing.T) {
	c, st, q, inc := takeoverFixture(t, cloud.RemoveFirstDone)
	n := queuedSpot("n1")
	q.deliver(n)
	q.ackErr = errors.New("no answer")
	_, pollAt := noticePolls(t, c)
	pollAt(0)
	if q.reads != 1 || takeoverReceipts(t, st, inc) != 1 {
		t.Fatalf("%d reads, %d receipts, want 1 and 1", q.reads, takeoverReceipts(t, st, inc))
	}
	want := []int{10, 20, 30, 40, 50, 60, 70, 80, 90, 100, 110, 120, 130, 190, 250}
	if got := triesUntil(10*time.Second, 250*time.Second, pollAt, func() int { return q.reads }); !slices.Equal(got, want) {
		t.Fatalf("reads at %v, want %v", got, want)
	}
	q.ackErr = nil
	pollAt(310 * time.Second)
	if !q.wasAcked(n.Key) || takeoverReceipts(t, st, inc) != 1 {
		t.Fatal("the notice is not acknowledged, or is recorded twice")
	}
}

// While a notice waits for its next try, it still counts as announced: the
// open interruption of its node is not ended and its cordon not released.
func TestANoticeThatWaitsKeepsTheInterruptionOpen(t *testing.T) {
	c, st, plat, _ := interruptionFixture(t, interruptionEngine(t, recoverymode.Approval, nil), liveLimits(), 1)
	plat.announce(spotNotice("n1", time.Now().Add(time.Hour)))
	c.pollInterruptions(t.Context())
	id := interruptionIncident(t, st, "n1").ID
	c.store = &auditFailingStore{Store: st, fail: true}
	next := spotNotice("n1", time.Now().Add(time.Hour))
	next.Key += "-another"
	plat.announce(next)
	var log strings.Builder
	c.log = slog.New(slog.NewTextHandler(&log, nil))
	_, pollAt := noticePolls(t, c)
	for at := time.Duration(0); at <= 170*time.Second; at += 10 * time.Second {
		pollAt(at)
		if inc := mustIncident(t, st, id); inc.State.Terminal() || len(plat.released) != 0 {
			t.Fatalf("at %s the incident is %s, released %v", at, inc.State, plat.released)
		}
	}
	if n := strings.Count(log.String(), "could not record an announced interruption"); n != 1 {
		t.Fatalf("logged %d times, want once:\n%s", n, log.String())
	}
}

// A queued notice that a replacement took comes back while it cannot be
// acknowledged. It does not keep another interruption of the node open, neither
// on a pass that reads it again nor on one on which it waits.
func TestATakenNoticeThatWaitsDoesNotKeepAnotherInterruptionOpen(t *testing.T) {
	for _, gone := range []time.Duration{time.Minute, 140 * time.Second, 200 * time.Second} {
		t.Run(gone.String(), func(t *testing.T) {
			c, st, q, _ := takeoverFixture(t, cloud.RemoveFirstDone)
			q.deliver(queuedSpot("n1"))
			q.ackErr = errNoAnswer
			_, pollAt := noticePolls(t, c)
			pollAt(0)
			q.mmu.Lock()
			q.uids["n1"] = "other"
			q.mmu.Unlock()
			pollAt(10 * time.Second)
			n := spotNotice("n1", time.Time{})
			n.InstanceID = machineOf("n1", "other").ProviderID
			n.Key = interruption.SourceNTHSpot + "/n1/event-9"
			q.announce(n)
			pollAt(20 * time.Second)
			id := interruptionIncident(t, st, "n1").ID
			for at := 30 * time.Second; at < gone; at += 10 * time.Second {
				pollAt(at)
				if got := mustIncident(t, st, id); got.State.Terminal() {
					t.Fatalf("at %s the incident is %s while its notice is announced", at, got.State)
				}
			}
			q.announce()
			pollAt(gone)
			if got := mustIncident(t, st, id); !got.State.Terminal() {
				t.Fatalf("the incident is %s on the pass after its notice went, want it closed", got.State)
			}
		})
	}
}

// A queued notice that could not be taken yet does keep the interruption of its
// node open, on each pass on which it waits as well.
func TestAQueuedNoticeThatWaitsKeepsTheInterruptionOpen(t *testing.T) {
	c, st, q, _ := takeoverFixture(t, cloud.RemoveFirstDone)
	q.mmu.Lock()
	q.uids["n1"] = "other"
	q.mmu.Unlock()
	n := spotNotice("n1", time.Time{})
	n.InstanceID = machineOf("n1", "other").ProviderID
	n.Key = interruption.SourceNTHSpot + "/n1/event-9"
	q.announce(n)
	unconfirmed := queuedSpot("n1")
	unconfirmed.InstanceID = "i-unknown"
	q.deliver(unconfirmed)
	_, pollAt := noticePolls(t, c)
	pollAt(0)
	id := interruptionIncident(t, st, "n1").ID
	for at := 10 * time.Second; at <= 170*time.Second; at += 10 * time.Second {
		if at == 140*time.Second {
			q.announce()
		}
		pollAt(at)
		if got := mustIncident(t, st, id); got.State.Terminal() {
			t.Fatalf("at %s the incident is %s while a notice waits", at, got.State)
		}
	}
	q.qmu.Lock()
	q.queued = nil
	q.qmu.Unlock()
	pollAt(180 * time.Second)
	if got := mustIncident(t, st, id); !got.State.Terminal() {
		t.Fatalf("the incident is %s with no notice left, want it closed", got.State)
	}
}

// A try that fails after the notice was found taken says nothing of the notice:
// it counts as announced again while it waits.
func TestATakenNoticeCountsAgainAfterAFailedRead(t *testing.T) {
	var turns checkTurns
	clock := &passClock{t: time.Now()}
	turns.now = clock.now
	ctx, key := withPassTurns(t.Context(), &turns), retryKey{"n", retryTakeNotice}
	for _, outcome := range []error{errInterruptionStands, errNoAnswer, errInterruptionStands} {
		turns.begin()
		try, done := retrySoon(ctx, key, soonNotice{key: "n"})
		if !try {
			t.Fatal("the notice was not tried")
		}
		done(outcome)
		if got := lastFailure(ctx, key); !errors.Is(got, outcome) {
			t.Fatalf("the last failure is %v, want %v", got, outcome)
		}
		turns.walkedAll()
		turns.end()
		clock.add(10 * time.Second)
	}
	turns.begin()
	_, done := retrySoon(ctx, key, soonNotice{key: "n"})
	done(nil)
	if got := lastFailure(ctx, key); got != nil {
		t.Fatalf("the last failure is %v after a try that did not fail", got)
	}
}

// slowMachines take a second for a read, which then times out.
type slowMachines struct {
	*takeoverQueue
	clock *passClock
	nodes []string
	found bool // the read answers after its second
}

func (p *slowMachines) CloudNode(ctx context.Context, node string) (cloud.NodeRef, error) {
	ref, _, err := p.CloudNodeDeleting(ctx, node)
	return ref, err
}

func (p *slowMachines) CloudNodeDeleting(ctx context.Context, node string) (cloud.NodeRef, bool, error) {
	p.clock.add(time.Second)
	p.nodes = append(p.nodes, node)
	if p.found {
		return p.takeoverQueue.CloudNodeDeleting(ctx, node)
	}
	return cloud.NodeRef{}, false, context.DeadlineExceeded
}

// The tries that failed before share two seconds of a pass, and the one that
// waits longest is made as well. The first try of a new notice waits for none
// of them, and in time each notice has its turn.
func TestFailedNoticesShareTheTimeOfAPass(t *testing.T) {
	c, st, _, q, _ := unsavedNotice(t)
	for i := 2; i <= 9; i++ {
		node := fmt.Sprintf("n%d", i)
		if err := st.UpsertNode(t.Context(), &types.Node{Name: node, UID: node}); err != nil {
			t.Fatal(err)
		}
		if i <= 8 {
			q.deliver(queuedSpot(node))
		}
	}
	clock, pollAt := noticePolls(t, c)
	p := &slowMachines{takeoverQueue: q, clock: clock}
	c.platform = p
	pollAt(0)
	if len(p.nodes) != 8 {
		t.Fatalf("%d first tries, want 8", len(p.nodes))
	}
	seen := map[string]bool{}
	for at := 10 * time.Second; at <= 80*time.Second; at += 10 * time.Second {
		p.nodes = nil
		pollAt(at)
		if len(p.nodes) > 3 {
			t.Fatalf("%d tries at %s, want 3 at most", len(p.nodes), at)
		}
		for _, node := range p.nodes {
			seen[node] = true
		}
	}
	if len(seen) != 8 {
		t.Fatalf("tried again: %v, want all 8", seen)
	}
	p.nodes = nil
	q.deliver(queuedSpot("n9"))
	pollAt(90 * time.Second)
	if !slices.Contains(p.nodes, "n9") {
		t.Fatalf("tried %v, want the new notice among them", p.nodes)
	}
}

// usedUpPolls returns a function that polls at a time after start, in a pass
// whose time other failed calls used up first. With others, one of those waits
// longest too. It returns the nodes that were read.
func usedUpPolls(t *testing.T, c *Controller, p *slowMachines, start time.Time, others bool) func(time.Duration) []string {
	return func(at time.Duration) []string {
		t.Helper()
		p.nodes = nil
		p.clock.add(start.Add(at).Sub(p.clock.now()))
		if c.janitorTurns.retries.entries == nil {
			c.janitorTurns.retries.entries = map[retryKey]*retryEntry{}
		}
		if others {
			c.janitorTurns.retries.entries[retryKey{"longest", retryHoldRelease}] = &retryEntry{due: start.Add(-time.Hour)}
		}
		c.janitorTurns.begin()
		c.janitorTurns.tried(retryKey{"used", retryHoldRelease}, p.clock.now().Add(-passRetryBudget), errNoAnswer)
		c.pollInterruptions(withPassTurns(t.Context(), &c.janitorTurns))
		c.janitorTurns.walkedAll()
		c.janitorTurns.end()
		return p.nodes
	}
}

// While the time of the pass is used up before a notice has its turn, the
// notice with the least time left is still tried on every pass, whatever the
// order in which the notices are read. One whose deadline is over comes last.
func TestTheNoticeWithTheLeastTimeLeftLosesNoTry(t *testing.T) {
	c, st, _, q, _ := unsavedNotice(t)
	q.queued = nil
	clock, pollAt := noticePolls(t, c)
	start := clock.now()
	for i, left := range []time.Duration{100 * time.Second, 65 * time.Second, 30 * time.Second} {
		node := fmt.Sprintf("n%d", i+1)
		if err := st.UpsertNode(t.Context(), &types.Node{Name: node, UID: node}); err != nil {
			t.Fatal(err)
		}
		n := queuedSpot(node)
		n.Deadline = start.Add(left)
		q.deliver(n)
	}
	p := &slowMachines{takeoverQueue: q, clock: clock}
	c.platform = p
	passAt := usedUpPolls(t, c, p, start, true)
	if got, want := passAt(0), []string{"n1", "n2", "n3"}; !slices.Equal(got, want) {
		t.Fatalf("first tries of %v, want %v as they came", got, want)
	}
	for _, tc := range []struct {
		at   time.Duration
		node string
	}{
		{10 * time.Second, "n3"}, {20 * time.Second, "n3"},
		{30 * time.Second, "n2"}, {40 * time.Second, "n2"}, {50 * time.Second, "n2"}, {60 * time.Second, "n2"},
		{70 * time.Second, "n1"}, {80 * time.Second, "n1"}, {90 * time.Second, "n1"},
	} {
		if got := passAt(tc.at); !slices.Equal(got, []string{tc.node}) {
			t.Fatalf("at %s tried %v, want %s", tc.at, got, tc.node)
		}
	}

	// With the time of the pass free, the order is the one of the deadlines.
	c.janitorTurns.retries.entries = nil
	for i, left := range []time.Duration{100 * time.Second, -time.Second, 30 * time.Second} {
		q.queued[i].Deadline = start.Add(200*time.Second + left)
	}
	p.nodes = nil
	pollAt(200 * time.Second)
	p.nodes = nil
	pollAt(210 * time.Second)
	if want := []string{"n3", "n1"}; len(p.nodes) < 2 || !slices.Equal(p.nodes[:2], want) {
		t.Fatalf("tried %v, want %v first", p.nodes, want)
	}
}

// A notice without a deadline counts with the time its source is taken to give.
// After two minutes no notice goes before the others of a pass.
func TestANoticeWhoseDeadlineIsAssumedLosesNoTry(t *testing.T) {
	c, st, _, q, _ := unsavedNotice(t)
	q.queued = nil
	clock, _ := noticePolls(t, c)
	start := clock.now()
	for _, node := range []string{"n1", "n2"} {
		if err := st.UpsertNode(t.Context(), &types.Node{Name: node, UID: node}); err != nil {
			t.Fatal(err)
		}
		n := queuedSpot(node)
		n.Deadline = time.Time{}
		if node == "n2" {
			n.Deadline = start.Add(10 * time.Minute)
		}
		q.deliver(n)
	}
	p := &slowMachines{takeoverQueue: q, clock: clock}
	c.platform = p
	passAt := usedUpPolls(t, c, p, start, true)
	passAt(0)
	for at := 10 * time.Second; at <= 5*time.Minute; at += 10 * time.Second {
		var want []string
		if at <= 2*time.Minute {
			want = []string{"n2"}
		}
		if at <= 30*time.Second {
			want = []string{"n1"}
		}
		if at == 30*time.Second {
			continue // the first try began at 0 s: the assumed time ends now
		}
		if got := passAt(at); !slices.Equal(got, want) {
			t.Fatalf("at %s tried %v, want %v", at, got, want)
		}
	}
}

// sixNotices are the notices of n1 to n6, which cannot be saved and whose
// reads time out after a second. The one of n1 has the least time left.
func sixNotices(t *testing.T) (*Controller, *takeoverQueue, *slowMachines, time.Time) {
	t.Helper()
	c, st, _, q, _ := unsavedNotice(t)
	q.queued = nil
	clock, _ := noticePolls(t, c)
	start := clock.now()
	for i := 1; i <= 6; i++ {
		node := fmt.Sprintf("n%d", i)
		if err := st.UpsertNode(t.Context(), &types.Node{Name: node, UID: node}); err != nil {
			t.Fatal(err)
		}
		n := queuedSpot(node)
		n.Deadline = start.Add(10*time.Minute + time.Duration(i)*time.Second)
		q.deliver(n)
	}
	p := &slowMachines{takeoverQueue: q, clock: clock}
	c.platform = p
	return c, q, p, start
}

// When the time of the pass is used up, one notice is read and the others wait.
// What its read took counts as the time of a failed try like any other.
func TestOneNoticeIsReadWhenTheTimeIsUsedUp(t *testing.T) {
	c, q, p, start := sixNotices(t)
	q.queued = append(q.queued, q.queued[0]) // reported twice, tried once
	passAt := usedUpPolls(t, c, p, start, true)
	passAt(0)
	for at := 10 * time.Second; at <= 110*time.Second; at += 10 * time.Second {
		if got := passAt(at); !slices.Equal(got, []string{"n1"}) {
			t.Fatalf("at %s read %v, want n1 alone", at, got)
		}
		if got, want := c.janitorTurns.retries.failed, 3*time.Second; got != want {
			t.Fatalf("at %s the failed tries took %s, want %s: two before the notice and its own", at, got, want)
		}
	}
}

// The other notices have their turns while every pass begins with its time used
// up: the one that waits longest is read beside the nearest.
func TestTheOtherNoticesTakeTurnsWhenTheTimeIsUsedUp(t *testing.T) {
	c, _, p, start := sixNotices(t)
	passAt := usedUpPolls(t, c, p, start, false)
	if got := passAt(0); len(got) != 6 {
		t.Fatalf("first tries of %v, want all 6", got)
	}
	for i, want := range [][]string{
		{"n1"}, // it waits longest as well
		{"n1", "n2"}, {"n1", "n3"}, {"n1", "n4"}, {"n1", "n5"}, {"n1", "n6"},
		{"n1", "n2"}, {"n1", "n3"},
	} {
		at := time.Duration(i+1) * 10 * time.Second
		if got := passAt(at); !slices.Equal(got, want) {
			t.Fatalf("at %s read %v, want %v", at, got, want)
		}
	}
}

// Beside the nearest notice, the time that is used up lets through one end: the
// one of the older interruption this notice waits for. Each is tried once.
func TestOnlyTheNearestNoticeAndItsEndAreTriedWhenTheTimeIsUsedUp(t *testing.T) {
	clock := &passClock{t: time.Now()}
	turns := &checkTurns{now: clock.now}
	ctx := withPassTurns(t.Context(), turns)
	start := clock.now()
	pass := func() (tried []retryKey) {
		for range 2 {
			for _, place := range []retryPlace{retryTakeNotice, retryInterruptionEnd} {
				for i, node := range []string{"n3", "n1", "n2"} {
					left := []time.Duration{3, 1, 2}[i]
					notice := soonNotice{key: node, deadline: start.Add(10*time.Minute + left*time.Second)}
					if try, done := retrySoon(ctx, retryKey{node, place}, notice); try {
						tried = append(tried, retryKey{node, place})
						done(errNoAnswer)
					}
				}
			}
		}
		return tried
	}
	turns.begin()
	pass()
	clock.add(10 * time.Second)
	turns.retries.entries[retryKey{"longest", retryHoldRelease}] = &retryEntry{due: start.Add(-time.Hour)}
	turns.begin()
	turns.tried(retryKey{"used", retryHoldRelease}, clock.now().Add(-passRetryBudget), errNoAnswer)
	if got, want := pass(), []retryKey{{"n1", retryTakeNotice}, {"n1", retryInterruptionEnd}}; !slices.Equal(got, want) {
		t.Fatalf("tried %v, want %v", got, want)
	}
}

// Two minutes after its first try the nearest notice is a repeat like the
// others: it is read while the pass has time and waits when it is used up.
func TestTheNearestNoticeGoesFirstForTwoMinutes(t *testing.T) {
	const after = 2*time.Minute + time.Nanosecond
	for _, tc := range []struct {
		name   string
		at     time.Duration
		usedUp bool
		want   []string
	}{
		{"at two minutes, time used up", 2 * time.Minute, true, []string{"n1"}},
		{"after two minutes, time used up", after, true, nil},
		{"after two minutes, time left", after, false, []string{"n1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, q, p, start := sixNotices(t)
			q.queued = q.queued[:1]
			passAt := usedUpPolls(t, c, p, start, true)
			passAt(0)
			passAt(110 * time.Second)
			if tc.usedUp {
				if got := passAt(tc.at); !slices.Equal(got, tc.want) {
					t.Fatalf("read %v, want %v", got, tc.want)
				}
				return
			}
			p.nodes = nil
			p.clock.add(start.Add(tc.at).Sub(p.clock.now()))
			c.janitorTurns.begin()
			c.pollInterruptions(withPassTurns(t.Context(), &c.janitorTurns))
			if !slices.Equal(p.nodes, tc.want) {
				t.Fatalf("read %v, want %v", p.nodes, tc.want)
			}
		})
	}
}

// What the notice waits for is tried with it: the end of the old machine's
// interruption is not left out when the time of the pass is used up.
func TestTheEndANoticeWaitsForLosesNoTry(t *testing.T) {
	// The old interruption of n1 is open, and two notices of the machine that
	// has its name now wait for the end of it.
	fixture := func(t *testing.T) (*Controller, *sqlite.Store, *slowMachines, string, func(time.Duration)) {
		c, st, q, replacement := takeoverFixture(t, cloud.RemoveFirstPlanned)
		endIncident(t, st, replacement.ID, types.StateResolved, 0)
		n := spotNotice("n1", time.Time{})
		n.InstanceID, n.Key = machineOf("n1", "n1").ProviderID, interruption.SourceNTHSpot+"/n1/event-1"
		q.announce(n)
		c.pollInterruptions(t.Context())
		old := interruptionIncident(t, st, "n1").ID
		clock, pollAt := noticePolls(t, c)
		q.uids["n1"] = "other"
		n.InstanceID, n.Key = machineOf("n1", "other").ProviderID, interruption.SourceNTHSpot+"/n1/event-2"
		n.Deadline = clock.now().Add(time.Minute)
		later := n
		later.Key, later.Deadline = interruption.SourceNTHSpot+"/n1/event-3", n.Deadline.Add(time.Minute)
		q.announce(n, later)
		return c, st, &slowMachines{takeoverQueue: q, clock: clock}, old, pollAt
	}

	t.Run("others used up the time", func(t *testing.T) {
		c, st, p, old, _ := fixture(t)
		passAt := usedUpPolls(t, c, p, p.clock.now(), true)
		c.store = refuseUpdates(st)
		passAt(0)
		passAt(10 * time.Second)
		c.store = st
		if got := mustIncident(t, st, old); got.State.Terminal() {
			t.Fatalf("the old incident is %s while its end cannot be saved", got.State)
		}
		passAt(20 * time.Second)
		if got := mustIncident(t, st, old); got.State != types.StateResolved {
			t.Fatalf("the old incident is %s at 20 s, want it resolved", got.State)
		}
	})

	t.Run("the notices used up the time", func(t *testing.T) {
		c, st, p, old, pollAt := fixture(t)
		p.found = true
		c.platform = p
		c.store = refuseUpdates(st)
		pollAt(0)
		c.store = st
		if got := mustIncident(t, st, old); got.State.Terminal() {
			t.Fatalf("the old incident is %s while its end cannot be saved", got.State)
		}
		p.nodes = nil
		pollAt(10 * time.Second)
		if len(p.nodes) < 2 {
			t.Fatalf("tried %v, want both notices", p.nodes)
		}
		if got := mustIncident(t, st, old); got.State != types.StateResolved {
			t.Fatalf("the old incident is %s at 10 s, want it resolved", got.State)
		}
	})
}

// linkedWalk is a response beside a replacement whose lead is reached, and the
// pass of the reconcile walk over it at a time after the start.
func linkedWalk(t *testing.T) (c *Controller, st *sqlite.Store, q *takeoverQueue, id string, passAt func(time.Duration)) {
	t.Helper()
	c, st, q, id, _ = linkedInterruption(t)
	return c, st, q, id, walkOver(t, c, st, id)
}

func walkOver(t *testing.T, c *Controller, st *sqlite.Store, id string) func(time.Duration) {
	t.Helper()
	start := time.Now().Add(2 * checkTurnAge)
	clock := &passClock{t: start}
	c.turns.now = clock.now
	return func(at time.Duration) {
		t.Helper()
		clock.add(start.Add(at).Sub(clock.now()))
		c.turns.begin()
		c.advanceOne(t.Context(), mustIncident(t, st, id))
		waitStepDone(t, c, id)
		c.turns.walkedAll()
		c.turns.end()
	}
}

// Before the checkpoint warning of a linked response its machine is read on
// every pass for two minutes, then once a minute, whatever keeps the step from
// starting. No workload is asked meanwhile.
func TestTheMachineOfALinkedWarningIsReadSoonThenOnceAMinute(t *testing.T) {
	for _, tc := range []struct {
		name string
		hold func(*Controller, *takeoverQueue)
	}{
		{"not read", func(_ *Controller, q *takeoverQueue) { q.err = errNoAnswer }},
		{"machine gone", func(_ *Controller, q *takeoverQueue) { delete(q.uids, "n1") }},
		{"paused", func(c *Controller, _ *takeoverQueue) { c.gate.Pause() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, st, q, id, passAt := linkedWalk(t)
			// The first pass takes the incident to its step.
			for mustIncident(t, st, id).State != types.StateEvaluating {
				if err := c.advance(t.Context(), mustIncident(t, st, id)); err != nil {
					t.Fatal(err)
				}
			}
			tc.hold(c, q)
			reads := func() int { return q.reads }
			if got := triesUntil(0, 4*time.Minute, passAt, reads); !slices.Equal(got, soonTries) {
				t.Fatalf("reads at %v, want %v", got, soonTries)
			}
			c = restartWith(t, c, st, q)
			tc.hold(c, q)
			passAt = walkOver(t, c, st, id)
			if got := triesUntil(0, 3*time.Minute, passAt, reads); !slices.Equal(got, soonTries[:14]) {
				t.Fatalf("reads at %v after the restart, want %v", got, soonTries[:14])
			}
			if n := q.requests["trainer"]; n != 0 {
				t.Fatalf("%d checkpoint requests, want none", n)
			}
		})
	}
}

// A read that failed once does not cost the warning more than one pass.
func TestALinkedWarningIsGivenOnThePassAfterAFailedRead(t *testing.T) {
	c, st, q, id, passAt := linkedWalk(t)
	for mustIncident(t, st, id).State != types.StateEvaluating {
		if err := c.advance(t.Context(), mustIncident(t, st, id)); err != nil {
			t.Fatal(err)
		}
	}
	q.err = errNoAnswer
	passAt(0)
	q.err = nil
	passAt(10 * time.Second)
	if n := q.requests["trainer"]; n != 1 {
		t.Fatalf("%d checkpoint requests, want 1", n)
	}
}

// The warning of a linked response keeps its deadline: while other calls use up
// the time of the pass, the one that ends first is still read on every pass.
func TestTheLinkedWarningWithTheLeastTimeLeftLosesNoTry(t *testing.T) {
	c, st, q, id, _ := linkedInterruption(t)
	for mustIncident(t, st, id).State != types.StateEvaluating {
		if err := c.advance(t.Context(), mustIncident(t, st, id)); err != nil {
			t.Fatal(err)
		}
	}
	q.err = errNoAnswer
	start := time.Now()
	clock := &passClock{t: start}
	c.turns.now = clock.now
	c.turns.retries.entries = map[retryKey]*retryEntry{}
	passAt := func(at time.Duration) {
		clock.add(start.Add(at).Sub(clock.now()))
		c.turns.retries.entries[retryKey{"longest", retryHoldRelease}] = &retryEntry{due: start.Add(-time.Hour)}
		// Another warning, whose notice gives it an hour.
		c.turns.retries.entries[retryKey{"another", retryResponseEnded}] = &retryEntry{
			due: start, first: start, notice: soonNotice{key: "another", deadline: start.Add(time.Hour)},
		}
		c.turns.begin()
		c.turns.tried(retryKey{"used", retryHoldRelease}, clock.now().Add(-passRetryBudget), errNoAnswer)
		c.advanceOne(t.Context(), mustIncident(t, st, id))
		waitStepDone(t, c, id)
		c.turns.walkedAll()
		c.turns.end()
	}
	reads := func() int { return q.reads }
	want := []int{0, 10, 20, 30, 40, 50, 60}
	if got := triesUntil(0, time.Minute, passAt, reads); !slices.Equal(got, want) {
		t.Fatalf("reads at %v, want %v", got, want)
	}
}

// The notice of a new machine waits for the incident of the machine that had
// the Node name before. The wait that an earlier try left on that incident does
// not hold its end back, and while the end fails it is tried again soon.
func TestTheNoticeOfANewMachineEndsTheOldInterruptionAtOnce(t *testing.T) {
	for _, tc := range []struct {
		name   string
		linked bool
	}{{"ordinary", false}, {"beside a replacement", true}} {
		t.Run(tc.name, func(t *testing.T) {
			phase := cloud.RemoveFirstPlanned
			if tc.linked {
				phase = cloud.RemoveFirstDeleting
			}
			c, st, q, replacement := takeoverFixture(t, phase)
			if !tc.linked {
				endIncident(t, st, replacement.ID, types.StateResolved, 0)
			}
			notice := func(uid, event string) interruption.Notice {
				n := spotNotice("n1", time.Time{})
				n.InstanceID = machineOf("n1", uid).ProviderID
				n.Key = interruption.SourceNTHSpot + "/n1/" + event
				return n
			}
			setMachine := func(uid string) {
				q.mmu.Lock()
				defer q.mmu.Unlock()
				delete(q.uids, "n1")
				if uid != "" {
					q.uids["n1"] = uid
				}
			}
			open := func() string {
				t.Helper()
				return interruptionIncident(t, st, "n1").ID
			}
			q.announce(notice("n1", "event-1"))
			c.pollInterruptions(t.Context())
			old := open()
			_, pollAt := noticePolls(t, c)

			// A try that finds the machine still there, or gone, leaves a wait.
			if tc.linked {
				pollAt(0)
			} else {
				q.announce()
				q.gone = map[string]bool{"n1": true}
				setMachine("")
				pollAt(0)
				q.gone = nil
			}
			if n := waitsAt(c, retryInterruptionEnd); n != 1 {
				t.Fatalf("%d waits for the end of the old interruption, want 1", n)
			}
			setMachine("other")
			q.announce(notice("other", "event-2"))

			// While the end cannot be saved, it is tried like the notice.
			c.store = refuseUpdates(st)
			key, tries := retryKey{old, retryInterruptionEnd}, 0
			var last time.Time
			count := func() int {
				if e := c.janitorTurns.retries.entries[key]; e != nil && !e.last.Equal(last) {
					last, tries = e.last, tries+1
				}
				return tries
			}
			count()
			want := []int{10, 20, 30, 40, 50, 60, 70, 80, 90, 100, 110, 120, 130, 190, 250}
			if got := triesUntil(10*time.Second, 250*time.Second, pollAt, count); !slices.Equal(got, want) {
				t.Fatalf("tries at %v, want %v", got, want)
			}
			if got := mustIncident(t, st, old); got.State.Terminal() {
				t.Fatalf("the old incident is %s although the store refused", got.State)
			}

			// A controller that starts tries at once, and takes the notice next.
			c = restartWith(t, c, st, q)
			_, pollAt = noticePolls(t, c)
			pollAt(0)
			if got := mustIncident(t, st, old); got.State != types.StateResolved {
				t.Fatalf("the old incident is %s, want it resolved", got.State)
			}
			pollAt(10 * time.Second)
			if open() == old {
				t.Fatal("the notice of the new machine has no incident 10 s later")
			}
		})
	}
}

// The end of the old interruption is made on the pass on which the new
// machine's notice is first seen, whatever an earlier try left.
func TestAnEarlierTryDoesNotHoldTheEndOfADisplacedInterruption(t *testing.T) {
	c, st, q, replacement := takeoverFixture(t, cloud.RemoveFirstPlanned)
	endIncident(t, st, replacement.ID, types.StateResolved, 0)
	n := spotNotice("n1", time.Time{})
	n.InstanceID, n.Key = machineOf("n1", "n1").ProviderID, interruption.SourceNTHSpot+"/n1/event-1"
	q.announce(n)
	c.pollInterruptions(t.Context())
	old := interruptionIncident(t, st, "n1").ID
	_, pollAt := noticePolls(t, c)
	q.announce()
	q.gone = map[string]bool{"n1": true}
	pollAt(0)
	q.gone, q.uids["n1"] = nil, "other"
	n.InstanceID, n.Key = machineOf("n1", "other").ProviderID, interruption.SourceNTHSpot+"/n1/event-2"
	q.announce(n)
	pollAt(10 * time.Second)
	if got := mustIncident(t, st, old); got.State != types.StateResolved || len(q.released) != 0 {
		t.Fatalf("the old incident is %s at 10 s, released %v; want it resolved and no cordon released", got.State, q.released)
	}
	pollAt(20 * time.Second)
	if interruptionIncident(t, st, "n1").ID == old {
		t.Fatal("the new notice has no incident at 20 s")
	}
}
