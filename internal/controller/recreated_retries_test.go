// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// janitorPassesAt gives the janitors of c a clock of their own and returns the
// janitor pass at a time after its start.
func janitorPassesAt(t *testing.T, c *Controller) (clock *passClock, passAt func(time.Duration)) {
	t.Helper()
	start := time.Now().Add(2 * checkTurnAge)
	clock = &passClock{t: start}
	c.janitorTurns.now = clock.now
	return clock, func(at time.Duration) {
		t.Helper()
		clock.add(start.Add(at).Sub(clock.now()))
		c.janitorPass(t.Context())
	}
}

// minuteOfPasses makes the passes of one minute, 10 s apart.
func minuteOfPasses(passAt func(time.Duration)) {
	for at := time.Duration(0); at <= time.Minute; at += 10 * time.Second {
		passAt(at)
	}
}

// askedObject counts the reads of which object the Node is.
type askedObject struct {
	nodeObjectPlatform
	reads int
}

func (p *askedObject) LiveNodeCreated(ctx context.Context, node string) (string, time.Time, bool, error) {
	p.reads++
	return p.nodeObjectPlatform.LiveNodeCreated(ctx, node)
}

// verifyingOn is an incident in VERIFYING since age, on a Node that p answers
// for as another object unless the test changes that.
func verifyingOn(t *testing.T, age time.Duration, change func(*types.Incident)) (*Controller, *sqlite.Store, *askedObject) {
	t.Helper()
	now := time.Now()
	c, st, ctx := sinceStepFixture(t, now)
	p := &askedObject{nodeObjectPlatform: nodeObjectPlatform{uid: "new", found: true, created: now.Add(-time.Minute)}}
	c.platform = p
	inc := &types.Incident{ID: "verify", Class: types.ClassDriverHang, State: types.StateVerifying,
		Target: types.Target{Node: "node-a"}, RepairNodeUID: "node-uid-a",
		OpenedAt: now.Add(-time.Hour), StateChangedAt: now.Add(-age), UpdatedAt: now}
	if change != nil {
		change(inc)
	}
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	return c, st, p
}

func requireVerifying(t *testing.T, st *sqlite.Store) {
	t.Helper()
	if inc := mustIncident(t, st, "verify"); inc.State != types.StateVerifying {
		t.Fatalf("state = %s; want VERIFYING%s", inc.State, dump(trail(t, st, "verify")))
	}
}

// Before the quiet window ends nothing leaves VERIFYING, so nobody asks which
// object the Node is.
func TestTheQuietWindowAsksNothing(t *testing.T) {
	c, st, p := verifyingOn(t, 0, nil)
	_, passAt := passesAt(t, c)
	minuteOfPasses(passAt)
	requireVerifying(t, st)
	if p.reads != 0 {
		t.Fatalf("%d reads in the quiet window, want none", p.reads)
	}
}

// An incident leaves VERIFYING only in a pass whose own read told which object
// the Node is. A read that failed is made again a minute later; until then the
// incident is neither resolved nor escalated nor handed over.
func TestAnUnreadNodeKeepsVerifying(t *testing.T) {
	recurred := func(inc *types.Incident) { inc.LastSignalAt = time.Now() }
	for _, tc := range []struct {
		name   string
		age    time.Duration
		change func(*types.Incident)
		same   types.IncidentState // once the read answers with the same object
	}{
		{"about to resolve", 12 * time.Minute, nil, types.StateResolved},
		{"the signal came back", 2 * time.Minute, recurred, types.StateNeedsHuman},
	} {
		for _, other := range []bool{false, true} {
			t.Run(tc.name+map[bool]string{false: ", same object", true: ", another object"}[other], func(t *testing.T) {
				c, st, p := verifyingOn(t, tc.age, tc.change)
				p.readErr = errors.New("unavailable")
				_, passAt := passesAt(t, c)
				minuteOfPasses(passAt)
				requireVerifying(t, st)
				if p.reads != 2 {
					t.Fatalf("%d reads in a minute, want 2", p.reads)
				}
				p.readErr = nil
				want := types.StateSuperseded
				if !other {
					p.uid, want = "node-uid-a", tc.same
				}
				passAt(110 * time.Second)
				requireVerifying(t, st)
				if p.reads != 2 {
					t.Fatalf("%d reads before the wait is over, want 2", p.reads)
				}
				passAt(120 * time.Second)
				if inc := mustIncident(t, st, "verify"); inc.State != want {
					t.Fatalf("state = %s; want %s%s", inc.State, want, dump(trail(t, st, "verify")))
				}
				if p.reads != 3 {
					t.Fatalf("%d reads, want 3", p.reads)
				}
			})
		}
	}
}

// While evidence is missing the read is made once a minute, whatever it
// answers. The reason to wait stays the evidence that is missing, written once.
func TestMissingEvidenceAsksForTheNodeOnceAMinute(t *testing.T) {
	c, st, p := verifyingOn(t, 6*time.Minute, nil)
	p.uid = "node-uid-a"
	c.mutateRuntimeConfig(func(rc *RuntimeConfig) { rc.VerifyQuiet = time.Minute })
	if err := st.UpsertNode(t.Context(), &types.Node{Name: "node-a", UID: "node-uid-a"}); err != nil {
		t.Fatal(err)
	}
	if _, reason, _ := c.verifyRecovery(t.Context(), mustIncident(t, st, "verify")); reason == "" {
		t.Fatal("the fixture misses no evidence")
	}
	_, passAt := passesAt(t, c)
	minuteOfPasses(passAt)
	requireVerifying(t, st)
	if p.reads != 2 {
		t.Fatalf("%d reads in a minute, want 2", p.reads)
	}
	if n := countActions(trail(t, st, "verify"), verifyWaitAction); n != 1 {
		t.Fatalf("%d reasons to wait written, want 1%s", n, dump(trail(t, st, "verify")))
	}
	p.uid = "new"
	passAt(110 * time.Second)
	requireVerifying(t, st)
	passAt(120 * time.Second)
	if inc := mustIncident(t, st, "verify"); inc.State != types.StateSuperseded {
		t.Fatalf("state = %s; want SUPERSEDED%s", inc.State, dump(trail(t, st, "verify")))
	}
}

// A read that does not tell which object the Node is becomes the reason to
// wait only where nothing else decides: evidence that is missing stays the
// reason before the deadline.
func TestTheReasonToWaitWhenTheNodeIsUnread(t *testing.T) {
	for _, tc := range []struct {
		name    string
		missing bool
		change  func(*types.Incident)
	}{
		{"about to resolve", false, nil},
		{"the signal came back", false, func(inc *types.Incident) { inc.LastSignalAt = time.Now() }},
		{"evidence missing", true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			age := 12 * time.Minute
			if tc.missing || tc.change != nil {
				age = 6 * time.Minute
			}
			c, st, p := verifyingOn(t, age, tc.change)
			p.readErr = errors.New("unavailable")
			want := "the node identity could not be confirmed"
			if tc.missing {
				c.mutateRuntimeConfig(func(rc *RuntimeConfig) { rc.VerifyQuiet = time.Minute })
				if err := st.UpsertNode(t.Context(), &types.Node{Name: "node-a", UID: "node-uid-a"}); err != nil {
					t.Fatal(err)
				}
				if _, want, _ = c.verifyRecovery(t.Context(), mustIncident(t, st, "verify")); want == "" {
					t.Fatal("the fixture misses no evidence")
				}
			}
			_, passAt := passesAt(t, c)
			minuteOfPasses(passAt)
			requireVerifying(t, st)
			entries := trail(t, st, "verify")
			if e := lastEntry(entries, verifyWaitAction); p.reads != 2 || e == nil || e.Result != want || countActions(entries, verifyWaitAction) != 1 {
				t.Fatalf("%d reads; want 2 and one reason to wait %q%s", p.reads, want, dump(entries))
			}
		})
	}
}

// The end of an incident on another object that could not be saved is tried
// again a minute later, with its own read, whether evidence was missing or not.
func TestAnUnsavedEndOfVerifyingWaitsAMinute(t *testing.T) {
	for _, tc := range []struct {
		name       string
		age, quiet time.Duration
		place      retryPlace
	}{
		{"past the evidence deadline", 12 * time.Minute, 0, retryNodeRecreated},
		{"evidence missing", 6 * time.Minute, time.Minute, retryVerifyEvidence},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, st, p := verifyingOn(t, tc.age, nil)
			if tc.quiet > 0 {
				c.mutateRuntimeConfig(func(rc *RuntimeConfig) { rc.VerifyQuiet = tc.quiet })
				if err := st.UpsertNode(t.Context(), &types.Node{Name: "node-a", UID: "node-uid-a"}); err != nil {
					t.Fatal(err)
				}
			}
			refusing := refuseUpdates(st)
			c.store = refusing
			_, passAt := passesAt(t, c)
			minuteOfPasses(passAt)
			requireVerifying(t, st)
			if p.reads != 2 {
				t.Fatalf("%d reads in a minute, want 2", p.reads)
			}
			if _, waits := c.turns.retries.entries[retryKey{"verify", tc.place}]; !waits {
				t.Fatalf("no wait at %v", tc.place)
			}
			refusing.refuse.Store(false)
			passAt(110 * time.Second)
			requireVerifying(t, st)
			passAt(120 * time.Second)
			if inc := mustIncident(t, st, "verify"); inc.State != types.StateSuperseded || p.reads != 3 {
				t.Fatalf("state = %s after %d reads; want SUPERSEDED after 3", inc.State, p.reads)
			}
		})
	}
}

// Past the deadline an incident goes to a person only in a pass that asked.
func TestTheDeadlineHandsOverOnlyAfterARead(t *testing.T) {
	c, st, p := verifyingOn(t, 40*time.Minute, nil)
	p.readErr = errors.New("unavailable")
	clock, passAt := passesAt(t, c)
	c.turns.begin()
	failFor(t, withPassTurns(t.Context(), &c.turns), clock, retryKey{"verify", retryNodeRecreated}, 0)
	c.turns.end()
	passAt(10 * time.Second)
	requireVerifying(t, st)
	if p.reads != 0 {
		t.Fatalf("%d reads while the call waits", p.reads)
	}
	passAt(time.Minute)
	if inc := mustIncident(t, st, "verify"); inc.State != types.StateNeedsHuman || p.reads != 1 {
		t.Fatalf("state = %s after %d reads; want NEEDS_HUMAN after 1", inc.State, p.reads)
	}
}

// askedSuccessor fails and counts the same read beside a whole platform.
type askedSuccessor struct {
	*successorPlatform
	reads int
	fail  bool
}

func (p *askedSuccessor) LiveNodeCreated(ctx context.Context, node string) (string, time.Time, bool, error) {
	p.reads++
	if p.fail {
		return "", time.Time{}, false, errors.New("unavailable")
	}
	return p.successorPlatform.LiveNodeCreated(ctx, node)
}

// The janitor's read for an incident waiting for a person is made again a
// minute after it failed, and until then the incident stays.
func TestAParkedIncidentsUnchangedNodeWaitsAMinute(t *testing.T) {
	ctx := t.Context()
	c, st, base, _, id := awaitingDrain(t)
	inc := mustIncident(t, st, id)
	if err := c.DecideApproval(ctx, id, "bob", "test", types.ApprovalRejected, inc.ApprovalEpoch, "not now", ""); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, c, st, id, func(inc *types.Incident) bool { return inc.State == types.StateNeedsHuman })
	c.sweepSuccessors(ctx)
	p := &askedSuccessor{successorPlatform: base}
	c.platform = p
	_, passAt := janitorPassesAt(t, c)
	minuteOfPasses(passAt)
	if inc := mustIncident(t, st, id); p.reads != 2 || inc.State != types.StateNeedsHuman {
		t.Fatalf("state = %s after %d reads in a minute; want NEEDS_HUMAN after 2", inc.State, p.reads)
	}
	base.registerAgain("n1")
	passAt(110 * time.Second)
	if inc := mustIncident(t, st, id); p.reads != 2 || inc.State != types.StateNeedsHuman {
		t.Fatalf("state = %s after %d reads; want NEEDS_HUMAN after 2", inc.State, p.reads)
	}
	passAt(120 * time.Second)
	if inc := mustIncident(t, st, id); p.reads != 3 || inc.State != types.StateSuperseded {
		t.Fatalf("state = %s after %d reads; want SUPERSEDED after 3%s", inc.State, p.reads, dump(trail(t, st, id)))
	}
}

func TestTheParkedIncidentsReadWaitsAMinute(t *testing.T) {
	ctx := t.Context()
	c, st, base, _, id := awaitingDrain(t)
	inc := mustIncident(t, st, id)
	if err := c.DecideApproval(ctx, id, "bob", "test", types.ApprovalRejected, inc.ApprovalEpoch, "not now", ""); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, c, st, id, func(inc *types.Incident) bool { return inc.State == types.StateNeedsHuman })
	base.registerAgain("n1")
	c.sweepSuccessors(ctx)
	p := &askedSuccessor{successorPlatform: base, fail: true}
	c.platform = p
	_, passAt := janitorPassesAt(t, c)
	minuteOfPasses(passAt)
	if p.reads != 2 {
		t.Fatalf("%d reads in a minute, want 2", p.reads)
	}
	p.fail = false
	passAt(110 * time.Second)
	if inc := mustIncident(t, st, id); p.reads != 2 || inc.State != types.StateNeedsHuman {
		t.Fatalf("state = %s after %d reads; want NEEDS_HUMAN after 2", inc.State, p.reads)
	}
	passAt(120 * time.Second)
	if inc := mustIncident(t, st, id); p.reads != 3 || inc.State != types.StateSuperseded {
		t.Fatalf("state = %s after %d reads; want SUPERSEDED after 3%s", inc.State, p.reads, dump(trail(t, st, id)))
	}
	if n := len(c.janitorTurns.retries.entries); n != 0 {
		t.Fatalf("%d waits left", n)
	}
}
