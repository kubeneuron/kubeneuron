// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/kubeneuron/kubeneuron/internal/interruption"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A release that keeps failing is tried once a minute, and the first pass a
// minute after the last failure closes the incident once it goes through.
func TestAFailedReleaseOfAnEndedInterruptionIsTriedOnceAMinute(t *testing.T) {
	failing := true
	c, st, id, _, _ := endedInterruptionFixture(t, func(int) error {
		if failing {
			return errUnansweredNodeChange
		}
		return nil
	})
	p := c.platform.(*refusingInterruptionPlatform)
	_, passAt := janitorPassesAt(t, c)
	minuteOfPasses(passAt)
	if p.releases != 2 {
		t.Fatalf("%d releases in a minute, want 2", p.releases)
	}
	failing = false
	passAt(110 * time.Second)
	if inc := mustIncident(t, st, id); p.releases != 2 || inc.State == types.StateResolved {
		t.Fatalf("state %s after %d releases, want the incident open after 2", inc.State, p.releases)
	}
	passAt(120 * time.Second)
	if inc := mustIncident(t, st, id); p.releases != 3 || inc.State != types.StateResolved {
		t.Fatalf("state %s after %d releases, want it closed after 3", inc.State, p.releases)
	}
	passAt(130 * time.Second)
	if n := len(c.janitorTurns.retries.entries); n != 0 {
		t.Fatalf("%d waits left", n)
	}
}

// The passes that wait count as no refusal: the operator is told at the third
// refused release, once.
func TestAWaitingReleaseIsNoRefusal(t *testing.T) {
	c, _, _, notifier, _ := endedInterruptionFixture(t, refusedAlways)
	p := c.platform.(*refusingInterruptionPlatform)
	_, passAt := janitorPassesAt(t, c)
	for at := time.Duration(0); at < 2*time.Minute; at += 10 * time.Second {
		passAt(at)
	}
	if kept := nodeKept(notifier); p.releases != 2 || len(kept) != 0 {
		t.Fatalf("%d notices after %d refused releases, want none after 2", len(kept), p.releases)
	}
	for at := 2 * time.Minute; at <= 4*time.Minute; at += 10 * time.Second {
		passAt(at)
		if kept := nodeKept(notifier); len(kept) != 1 {
			t.Fatalf("%d notices at %s, want 1", len(kept), at)
		}
	}
	if p.releases != 5 {
		t.Fatalf("%d refused releases in four minutes, want 5", p.releases)
	}
}

// A controller that starts keeps no wait: it tries at once, then once a minute.
func TestARestartTriesTheReleaseAtOnce(t *testing.T) {
	c, st, _, _, _ := endedInterruptionFixture(t, refusedAlways)
	p := c.platform.(*refusingInterruptionPlatform)
	_, passAt := janitorPassesAt(t, c)
	passAt(0)
	passAt(10 * time.Second)
	if p.releases != 1 {
		t.Fatalf("%d releases, want 1", p.releases)
	}
	c = restartWith(t, c, st, p)
	_, passAt = janitorPassesAt(t, c)
	passAt(0)
	if p.releases != 2 {
		t.Fatalf("%d releases, want one at once after the restart", p.releases)
	}
	minuteOfPasses(func(at time.Duration) {
		if at > 0 {
			passAt(at)
		}
	})
	if p.releases != 3 {
		t.Fatalf("%d releases, want 3 a minute after the restart", p.releases)
	}
}

// orderedInterruption records the order of the live read and the release.
type orderedInterruption struct {
	*interruptionPlatform
	calls   []string
	gone    bool
	readErr error
}

func (p *orderedInterruption) NodeExists(context.Context, string) (bool, error) {
	p.calls = append(p.calls, "read")
	return !p.gone, p.readErr
}

func (p *orderedInterruption) ReleaseCordonOwners(context.Context, string, []string) (bool, int, error) {
	p.calls = append(p.calls, "release")
	return false, 0, errUnansweredNodeChange
}

// Each release has its own read of the Node directly before it, and a pass that
// waits makes neither. A read that failed or found no Node waits as well.
func TestEachReleaseFollowsItsOwnReadOfTheNode(t *testing.T) {
	for _, tc := range []struct {
		name    string
		gone    bool
		readErr error
		want    []string
	}{
		{"release fails", false, nil, []string{"read", "release", "read", "release"}},
		{"read fails", false, errors.New("no answer"), []string{"read", "read"}},
		{"node gone", true, nil, []string{"read", "read"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, st, id, _, _ := endedInterruptionFixture(t, refusedAlways)
			p := &orderedInterruption{interruptionPlatform: c.platform.(*refusingInterruptionPlatform).interruptionPlatform,
				gone: tc.gone, readErr: tc.readErr}
			c.platform = p
			// Only this janitor reads the Node here.
			clock := &passClock{t: time.Now().Add(2 * checkTurnAge)}
			c.janitorTurns.now = clock.now
			for range 7 {
				c.janitorTurns.begin()
				c.pollInterruptions(withPassTurns(t.Context(), &c.janitorTurns))
				c.janitorTurns.walkedAll()
				c.janitorTurns.end()
				clock.add(10 * time.Second)
			}
			if !slices.Equal(p.calls, tc.want) {
				t.Fatalf("calls %v, want %v", p.calls, tc.want)
			}
			if inc := mustIncident(t, st, id); inc.State == types.StateResolved {
				t.Fatal("the incident is closed")
			}
		})
	}
}

// linkedInterruption is a response that opened beside a replacement and whose
// notice stands. pass makes one poll as the janitor's, at a time after its
// start.
func linkedInterruption(t *testing.T) (c *Controller, st *sqlite.Store, q *takeoverQueue, id string, pass func(time.Duration)) {
	t.Helper()
	c, st, q, _ = takeoverFixture(t, cloud.RemoveFirstDeleting)
	q.deliver(queuedSpot("n1"))
	c.pollInterruptions(t.Context())
	id = interruptionIncident(t, st, "n1").ID
	start := time.Now().Add(2 * checkTurnAge)
	clock := &passClock{t: start}
	c.janitorTurns.now = clock.now
	return c, st, q, id, func(at time.Duration) {
		t.Helper()
		clock.add(start.Add(at).Sub(clock.now()))
		c.janitorTurns.begin()
		c.pollInterruptions(withPassTurns(t.Context(), &c.janitorTurns))
		c.janitorTurns.walkedAll()
		c.janitorTurns.end()
	}
}

// Whether a linked response ended is asked once a minute, both while the
// machine is still there and while it cannot be read. The pass that finds the
// machine gone asks once more before it closes the incident.
func TestALinkedInterruptionReadsItsMachineOnceAMinute(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{{"still there", nil}, {"not read", errors.New("no answer")}} {
		t.Run(tc.name, func(t *testing.T) {
			_, st, q, id, pass := linkedInterruption(t)
			q.mmu.Lock()
			q.err = tc.err
			before := q.reads
			q.mmu.Unlock()
			minuteOfPasses(pass)
			if n := q.reads - before; n != 2 {
				t.Fatalf("%d reads in a minute, want 2", n)
			}
			q.mmu.Lock()
			q.err = nil
			delete(q.uids, "n1")
			q.mmu.Unlock()
			pass(110 * time.Second)
			if inc := mustIncident(t, st, id); q.reads-before != 2 || inc.State == types.StateResolved {
				t.Fatalf("state %s after %d reads, want the incident open after 2", inc.State, q.reads-before)
			}
			pass(120 * time.Second)
			if inc := mustIncident(t, st, id); q.reads-before != 4 || inc.State != types.StateResolved {
				t.Fatalf("state %s after %d reads, want it closed after 4", inc.State, q.reads-before)
			}
		})
	}
}

// countedWorkloads counts the lists of the workloads of a node.
type countedWorkloads struct {
	*interruptionPlatform
	lists   int
	listErr error
}

func (p *countedWorkloads) NodeWorkloads(ctx context.Context, node string) ([]platform.Workload, error) {
	p.lists++
	if p.listErr != nil {
		return nil, p.listErr
	}
	return p.interruptionPlatform.NodeWorkloads(ctx, node)
}

// warnedInterruption is an interruption whose checkpoint warning is past its
// deadline unanswered, on a store that refuses audit rows.
func warnedInterruption(t *testing.T) (*Controller, *sqlite.Store, *auditFailingStore, *countedWorkloads, string) {
	t.Helper()
	c, st, plat, clock := interruptionFixture(t, interruptionEngine(t, recoverymode.Approval, nil), liveLimits(), 1)
	plat.announce(spotNotice("n1", time.Time{}))
	c.pollInterruptions(t.Context())
	id := interruptionIncident(t, st, "n1").ID
	settle(t, c, st, id)
	clock.Advance(5 * time.Minute)
	failing := &auditFailingStore{Store: st, fail: true}
	c.store = failing
	return c, st, failing, &countedWorkloads{interruptionPlatform: plat}, id
}

// The outcome of a warning that could not be recorded is tried once a minute
// and counted once, when it is recorded, also when the workloads cannot be read
// at the deadline.
func TestAnUnrecordedWarningOutcomeIsTriedOnceAMinute(t *testing.T) {
	for name, listErr := range map[string]error{"workloads read": nil, "workloads unread": errNoAnswer} {
		t.Run(name, func(t *testing.T) {
			c, st, failing, p, id := warnedInterruption(t)
			c.platform, p.listErr = p, listErr
			counted := func() float64 {
				n := 0.0
				for _, outcome := range []string{"missed", "unknown", "checkpointed-in-time"} {
					n += testutil.ToFloat64(metrics.CloudInterruptions.WithLabelValues(
						interruptionNotice{Source: interruption.SourceNTHSpot}.provider(), string(cloud.InterruptionSpotReclaim), outcome))
				}
				return n
			}
			before := counted()
			start := time.Now().Add(2 * checkTurnAge)
			clock := &passClock{t: start}
			c.janitorTurns.now = clock.now
			pass := func(at time.Duration) {
				clock.add(start.Add(at).Sub(clock.now()))
				c.janitorTurns.begin()
				incidents, err := c.openInterruptionIncidents(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				c.observeInterruptionWarnings(withPassTurns(t.Context(), &c.janitorTurns), incidents)
				c.janitorTurns.walkedAll()
				c.janitorTurns.end()
			}
			minuteOfPasses(pass)
			if p.lists != 2 || counted() != before {
				t.Fatalf("%d tries, %v outcomes counted; want 2 and none", p.lists, counted()-before)
			}
			failing.fail = false
			pass(110 * time.Second)
			if p.lists != 2 {
				t.Fatalf("%d tries before the minute was over, want 2", p.lists)
			}
			pass(120 * time.Second)
			pass(130 * time.Second)
			actions, _ := trailActions(t, st, id)
			if n := count(actions, interruptionOutcomeAction); p.lists != 3 || n != 1 || counted() != before+1 {
				t.Fatalf("%d tries, %d outcomes recorded, %v counted; want 3, 1 and 1", p.lists, n, counted()-before)
			}
		})
	}
}
