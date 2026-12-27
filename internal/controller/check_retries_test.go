// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/platform/kubernetes"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// afterRetryWait moves the clock of the passes past the wait after a failed
// try.
func afterRetryWait(c *Controller) {
	c.turns.mu.Lock()
	defer c.turns.mu.Unlock()
	prev := c.turns.now
	if prev == nil {
		prev = time.Now
	}
	c.turns.now = func() time.Time { return prev().Add(checkTurnAge) }
}

// passesAt gives c a clock of its own, later than any wait the fixture began,
// and returns the pass at a time after its start.
func passesAt(t *testing.T, c *Controller) (clock *passClock, passAt func(time.Duration)) {
	t.Helper()
	start := time.Now().Add(2 * checkTurnAge)
	clock = &passClock{t: start}
	c.turns.now = clock.now
	return clock, func(at time.Duration) {
		t.Helper()
		clock.add(start.Add(at).Sub(clock.now()))
		c.reconcile(t.Context())
		requireNoStep(t, c)
	}
}

// requireNoStep waits for the steps the pass started.
func requireNoStep(t *testing.T, c *Controller) {
	t.Helper()
	incidents, err := c.store.ListIncidents(t.Context(), store.IncidentFilter{})
	if err != nil {
		return // the store refuses the list in this test
	}
	for _, inc := range incidents {
		waitStepDone(t, c, inc.ID)
	}
}

// written is every incident and its audit trail as stored.
func written(t *testing.T, st *sqlite.Store) string {
	t.Helper()
	incidents, err := st.ListIncidents(t.Context(), store.IncidentFilter{})
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(incidents, func(a, b *types.Incident) int { return strings.Compare(a.ID, b.ID) })
	var out strings.Builder
	for _, inc := range incidents {
		for _, v := range []any{inc, trail(t, st, inc.ID)} {
			raw, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			out.Write(raw)
		}
	}
	return out.String()
}

// refusingUpdates is a store that refuses every change to an incident while
// refuse is set, and with it the list of workers when workers is set.
type refusingUpdates struct {
	*sqlite.Store
	refuse, workers *atomic.Bool
}

func refuseUpdates(st *sqlite.Store) refusingUpdates {
	s := refusingUpdates{st, new(atomic.Bool), new(atomic.Bool)}
	s.refuse.Store(true)
	return s
}

func (s refusingUpdates) WithTx(ctx context.Context, fn func(store.Tx) error) error {
	return s.Store.WithTx(ctx, func(tx store.Tx) error { return fn(refusingUpdatesTx{tx, s}) })
}

func (s refusingUpdates) SaveTrainingWorkers(ctx context.Context, id string, workers []types.TrainingWorker) error {
	if s.workers.Load() {
		return errors.New("store unavailable")
	}
	return s.Store.SaveTrainingWorkers(ctx, id, workers)
}

type refusingUpdatesTx struct {
	store.Tx
	s refusingUpdates
}

func (tx refusingUpdatesTx) UpdateIncident(ctx context.Context, inc *types.Incident) error {
	if tx.s.refuse.Load() {
		return errors.New("store unavailable")
	}
	return tx.Tx.UpdateIncident(ctx, inc)
}

// watchedNode counts the live reads of a node for an incident that opened on
// it, and answers with what the test sets.
type watchedNode struct {
	platform.Platform
	conditions, listings int
	status               string
	conditionsErr        error
	workers              []types.TrainingWorker
	workersErr           error
}

func (p *watchedNode) NodeConditions(context.Context, string) (*types.NodeConditionSnapshot, error) {
	p.conditions++
	if p.conditionsErr != nil {
		return nil, p.conditionsErr
	}
	return &types.NodeConditionSnapshot{ObservedAt: time.Date(2026, 1, 1, 0, 0, p.conditions, 0, time.UTC),
		Conditions: []types.NodeConditionObservation{{Type: "DiskPressure", Status: p.status}}}, nil
}

func (p *watchedNode) TrainingWorkers(context.Context, string) ([]types.TrainingWorker, error) {
	p.listings++
	return p.workers, p.workersErr
}

// openWatched is an OPEN incident on a watched node whose store refuses every
// change, so that each pass comes to it in the same state.
func openWatched(t *testing.T) (*Controller, refusingUpdates, *watchedNode, string) {
	t.Helper()
	c, st := newIngestTestController(t)
	if err := c.ingest(t.Context(), signal(types.ClassAgentDown, "n1", "")); err != nil {
		t.Fatal(err)
	}
	incidents, err := st.ListIncidents(t.Context(), store.IncidentFilter{})
	if err != nil || len(incidents) != 1 {
		t.Fatalf("incidents %v: %v", incidents, err)
	}
	p, s := &watchedNode{status: "True", workers: []types.TrainingWorker{}}, refuseUpdates(st)
	c.platform, c.store = p, s
	return c, s, p, incidents[0].ID
}

// overdueNode counts the reads of the node of an overdue interruption.
type overdueNode struct {
	*interruptionPlatform
	reads int
	err   error
}

func (p *overdueNode) NodeExists(ctx context.Context, node string) (bool, error) {
	p.reads++
	if p.err != nil {
		return false, p.err
	}
	return p.interruptionPlatform.NodeExists(ctx, node)
}

// overdueOnNode is an interruption an hour past its deadline whose node is
// not read.
func overdueOnNode(t *testing.T) (*Controller, *sqlite.Store, *overdueNode, string) {
	t.Helper()
	c, st, plat, _ := interruptionFixture(t, interruptionEngine(t, recoverymode.Automatic, autoSettings()), liveLimits(), 1)
	p := &overdueNode{interruptionPlatform: plat, err: errors.New("no answer")}
	c.platform = p
	plat.announce(spotNotice("n1", time.Now().Add(-2*time.Hour)))
	c.pollInterruptions(t.Context())
	inc := settle(t, c, st, interruptionIncident(t, st, "n1").ID)
	if inc.State != types.StateVerifying || p.reads == 0 {
		t.Fatalf("state %s after %d reads; want the interruption kept by a failed read", inc.State, p.reads)
	}
	return c, st, p, inc.ID
}

// listedCordons counts the lists of cordoned nodes.
type listedCordons struct {
	eligibleApprovalPlatform
	lists int
	err   error
}

func (p *listedCordons) CordonedNodes(context.Context) ([]platform.CordonedNode, error) {
	p.lists++
	return nil, p.err
}

func (p *listedCordons) UncordonIfReason(context.Context, string, string) (bool, error) {
	return false, nil
}

func (p *listedCordons) MarkCordonHeldIfReason(context.Context, string, string) (bool, error) {
	return false, nil
}

func (p *listedCordons) MarkCordonHeldIfOwner(context.Context, string, string) (bool, error) {
	return false, nil
}

// expiredRequests is two approval requests past their time.
func expiredRequests(t *testing.T) (*Controller, *sqlite.Store, *listedCordons, []string) {
	t.Helper()
	c, st, id := approvalEpochFixture(t)
	second := *mustIncident(t, st, id)
	second.ID, second.Target.Node, second.State, second.ApprovalEpoch = "inc-second", "n2", types.StateEvaluating, 0
	if err := st.UpsertNode(t.Context(), &types.Node{Name: "n2"}); err != nil {
		t.Fatal(err)
	}
	allowCloudApprovalFixture(c, &second)
	if err := st.CreateIncident(t.Context(), &second); err != nil {
		t.Fatal(err)
	}
	c.reconcile(t.Context())
	ids := []string{id, second.ID}
	for _, id := range ids {
		if inc := mustIncident(t, st, id); inc.State != types.StateAwaitingApproval {
			t.Fatalf("%s is %s; want it waiting for approval", id, inc.State)
		}
		backdatePark(t, c, st, id)
	}
	p := &listedCordons{err: errors.New("no answer")}
	c.platform = p
	return c, st, p, ids
}

// abandonedUnread is a replacement whose incident ended and whose removal the
// provider keeps failing.
func abandonedUnread(t *testing.T) (*Controller, *sqlite.Store, *releasingPlatform, string) {
	t.Helper()
	c, st, p, id := abandonedReplacement(t, false, slices.Repeat([]func(cloud.Successor) error{unreadPool}, 40)...)
	inc := mustIncident(t, st, id)
	inc.State = types.StateNeedsHuman
	if err := st.UpdateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
	return c, st, p, id
}

// keptUnread is a kept new node whose old one is gone and whose pool is not
// read.
func keptUnread(t *testing.T) (*Controller, *sqlite.Store, *successorPlatform, *atomic.Int32, string) {
	t.Helper()
	c, st, p, _, id := successorReadyAtReplace(t)
	reads := new(atomic.Int32)
	observes(p, reads, addfirst.Unknown, errors.New("no answer"))
	p.removeOutside("n1", false)
	c.resolveIncidentsOnVanishedNodes(t.Context())
	confirmNodeGoneAfter(t, 0)
	return c, st, p, reads, id
}

func failNodeReads(p *successorPlatform) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.presenceErr = errors.New("no answer")
}

func observes(p *successorPlatform, reads *atomic.Int32, seen addfirst.Observation, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.observe = func() (addfirst.Observation, error) {
		reads.Add(1)
		return seen, err
	}
}

// recordedDelete is a delete of n1 that the cloud was asked for and that the
// pool shows as seen, and the reads of the pool.
func recordedDelete(t *testing.T, seen addfirst.Observation, err error) (*Controller, *sqlite.Store, *answeringPool, *atomic.Int32, string) {
	t.Helper()
	sp, reads := newSuccessorPlatform(), new(atomic.Int32)
	observes(sp, reads, seen, err)
	c, st, _ := successorFixture(t, recoverymode.Automatic, sp, "")
	registerSuccessorAgent(t, st, 8)
	p := &answeringPool{successorPlatform: sp, err: fmt.Errorf("no answer: %w", cloud.ErrNeedsOperator)}
	c.platform = p
	id := openOn(t, c, "n1")
	reconcileUntil(t, c, st, id, func(inc *types.Incident, _ []*types.AuditEntry) bool {
		return inc.State == types.StateEvaluating && inc.Successor.Open() && inc.Successor.DeleteIntentAt != nil
	})
	return c, st, p, reads, id
}

// heldRepeat is a recorded delete that the pool shows untouched and that a
// pause keeps from being sent again.
func heldRepeat(t *testing.T) (*Controller, *sqlite.Store, *answeringPool, *atomic.Int32, string) {
	t.Helper()
	c, st, p, reads, id := recordedDelete(t, addfirst.Untouched, nil)
	c.gate.Pause()
	untouchedFor(c, mustIncident(t, st, id), 2*untouchedBeforeRepeat)
	return c, st, p, reads, id
}

// failingCall is a call of the pass that keeps failing, or keeps finding a
// replacement not settled, and how often it was made.
type failingCall struct {
	name  string
	setup func(*testing.T) (*Controller, *sqlite.Store, func() int)
}

func failingCalls() []failingCall {
	return []failingCall{
		{"a hand-over the store refuses", func(t *testing.T) (*Controller, *sqlite.Store, func() int) {
			c, st, _, _ := refusedHandover(t, savedHandoverCases()[0])
			return c, st.Store, func() int { return int(st.refused.Load()) }
		}},
		{"the removal of an abandoned replacement", func(t *testing.T) (*Controller, *sqlite.Store, func() int) {
			c, st, p, _ := abandonedUnread(t)
			return c, st, func() int { return len(p.asked) }
		}},
		{"the pool of a kept replacement", func(t *testing.T) (*Controller, *sqlite.Store, func() int) {
			c, st, _, reads, _ := keptUnread(t)
			return c, st, func() int { return int(reads.Load()) }
		}},
		{"the history of a kept replacement", func(t *testing.T) (*Controller, *sqlite.Store, func() int) {
			c, st, _, _, id := keptUnread(t)
			c.store = &unreadable{Store: st, trail: id}
			logs := &jsonLog{}
			c.log = logs.logger()
			c.log.Info("the passes begin")
			return c, st, func() int {
				return len(logs.errs(t, "reading the history of a kept successor failed"))
			}
		}},
		{"the old node of a kept replacement whose pool is settled", func(t *testing.T) (*Controller, *sqlite.Store, func() int) {
			c, st, p, reads, _ := keptUnread(t)
			observes(p, reads, addfirst.Settled, nil)
			failNodeReads(p)
			return c, st, func() int { return int(reads.Load()) }
		}},
		{"the old node of a kept replacement whose pool still has the machine", func(t *testing.T) (*Controller, *sqlite.Store, func() int) {
			c, st, p, reads, _ := keptUnread(t)
			observes(p, reads, addfirst.Untouched, nil)
			failNodeReads(p)
			return c, st, func() int { return int(reads.Load()) }
		}},
		{"the end of a kept replacement at the provider", func(t *testing.T) (*Controller, *sqlite.Store, func() int) {
			c, st, p, reads, _ := keptUnread(t)
			observes(p, reads, addfirst.Settled, nil)
			p.mu.Lock()
			p.finishErr = errors.New("no answer")
			p.mu.Unlock()
			return c, st, p.finishes
		}},
		{"the pool of a kept replacement whose old node is back", func(t *testing.T) (*Controller, *sqlite.Store, func() int) {
			c, st, p, reads, _ := keptUnread(t)
			removeFirstDeadline = 0
			t.Cleanup(func() { removeFirstDeadline = time.Hour })
			p.mu.Lock()
			p.removedOutside = nil
			p.mu.Unlock()
			return c, st, func() int { return int(reads.Load()) }
		}},
		{"the settled pool of a kept replacement whose old node is back", func(t *testing.T) (*Controller, *sqlite.Store, func() int) {
			c, st, p, reads, _ := keptUnread(t)
			observes(p, reads, addfirst.Settled, nil)
			p.mu.Lock()
			p.removedOutside = nil
			p.mu.Unlock()
			return c, st, func() int { return int(reads.Load()) }
		}},
		{"the removal of a replacement that is leaving", func(t *testing.T) (*Controller, *sqlite.Store, func() int) {
			c, st, p, _ := abandonedUnread(t)
			p.answers = slices.Repeat([]func(cloud.Successor) error{leavingPool}, 10)
			return c, st, func() int { return len(p.asked) }
		}},
		{"the pool of a kept replacement that the delete still changes", func(t *testing.T) (*Controller, *sqlite.Store, func() int) {
			c, st, p, reads, _ := keptUnread(t)
			observes(p, reads, addfirst.Deleting, nil)
			return c, st, func() int { return int(reads.Load()) }
		}},
		{"the pool of a kept replacement that nothing explains", func(t *testing.T) (*Controller, *sqlite.Store, func() int) {
			c, st, p, reads, _ := keptUnread(t)
			observes(p, reads, addfirst.Unknown, nil)
			return c, st, func() int { return int(reads.Load()) }
		}},
		{"the pool of a recorded delete that is going", func(t *testing.T) (*Controller, *sqlite.Store, func() int) {
			c, st, _, reads, _ := recordedDelete(t, addfirst.Deleting, nil)
			return c, st, func() int { return int(reads.Load()) }
		}},
		{"the unread pool of a recorded delete", func(t *testing.T) (*Controller, *sqlite.Store, func() int) {
			c, st, _, reads, _ := recordedDelete(t, addfirst.Unknown, errors.New("no answer"))
			return c, st, func() int { return int(reads.Load()) }
		}},
		{"the pool of a recorded delete that may not be sent again yet", func(t *testing.T) (*Controller, *sqlite.Store, func() int) {
			c, st, _, reads, _ := heldRepeat(t)
			return c, st, func() int { return int(reads.Load()) }
		}},
		{"the node of an overdue interruption", func(t *testing.T) (*Controller, *sqlite.Store, func() int) {
			c, st, p, _ := overdueOnNode(t)
			return c, st, func() int { return p.reads }
		}},
		{"the cordoned nodes for two expired requests", func(t *testing.T) (*Controller, *sqlite.Store, func() int) {
			c, st, p, _ := expiredRequests(t)
			return c, st, func() int { return p.lists }
		}},
		{"the training workers of an open incident", func(t *testing.T) (*Controller, *sqlite.Store, func() int) {
			c, st, p, _ := openWatched(t)
			p.workersErr = errors.New("no answer")
			return c, st.Store, func() int { return p.listings }
		}},
		{"the workers whose list is not saved", func(t *testing.T) (*Controller, *sqlite.Store, func() int) {
			c, st, p, _ := openWatched(t)
			st.workers.Store(true)
			return c, st.Store, func() int { return p.listings }
		}},
		{"the conditions for a change that is not saved", func(t *testing.T) (*Controller, *sqlite.Store, func() int) {
			c, st, p, _ := openWatched(t)
			return c, st.Store, func() int { return p.conditions }
		}},
		{"unread conditions for a change that is not saved", func(t *testing.T) (*Controller, *sqlite.Store, func() int) {
			c, st, p, _ := openWatched(t)
			p.conditionsErr = errors.New("no answer")
			return c, st.Store, func() int { return p.conditions }
		}},
	}
}

// A call that failed, or found a replacement not settled, is made again a
// minute later, and not by the passes between; those change nothing. A
// controller that starts makes it at once and then waits as before.
func TestAFailedCallWaitsAMinute(t *testing.T) {
	for _, tc := range failingCalls() {
		t.Run(tc.name, func(t *testing.T) {
			c, st, calls := tc.setup(t)
			_, passAt := passesAt(t, c)
			before := calls()
			want := func(at time.Duration, n int) {
				t.Helper()
				if got := calls() - before; got != n {
					t.Fatalf("%d calls after the pass at %s, want %d", got, at, n)
				}
			}
			passAt(0)
			want(0, 1)
			stored := written(t, st)
			for at := 10 * time.Second; at < checkTurnAge; at += 10 * time.Second {
				passAt(at)
				want(at, 1)
				if now := written(t, st); now != stored {
					t.Fatalf("the pass at %s changed what is stored:\n%s\n---\n%s", at, stored, now)
				}
			}
			passAt(checkTurnAge)
			want(checkTurnAge, 2)
			c.turns.reset() // as a controller that starts
			for at := 70 * time.Second; at < 70*time.Second+checkTurnAge; at += 10 * time.Second {
				passAt(at)
				want(at, 3)
			}
			passAt(70*time.Second + checkTurnAge)
			want(70*time.Second+checkTurnAge, 4)
		})
	}
}

// slowReleases is a provider whose failed removals take a second each on the
// clock of the passes.
type slowReleases struct {
	*successorPlatform
	clock *passClock
	asked map[string]int
}

func (p *slowReleases) ReleaseSuccessor(_ context.Context, s cloud.Successor) error {
	p.clock.add(time.Second)
	p.asked[s.Operation]++
	return errors.New("no answer")
}

// The failed tries of one pass take no longer with many abandoned
// replacements than with a few, and none of them is left out.
func TestFailedTriesAreBoundedPerPass(t *testing.T) {
	for _, n := range []int{5, 50} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			sp := newSuccessorPlatform()
			c, st, _ := successorFixture(t, recoverymode.Automatic, sp, "")
			sp.created = time.Now()
			for i := range n {
				inc := keptIncident(types.StateNeedsHuman, cloud.SuccessorCreated, fmt.Sprintf("aws:///zone/i-new-%d", i), fmt.Sprintf("new-%d", i))
				inc.ID, inc.Target.Node, inc.Successor.Operation = fmt.Sprintf("inc-%02d", i), fmt.Sprintf("old-%d", i), fmt.Sprintf("op-%d", i)
				if err := st.CreateIncident(t.Context(), inc); err != nil {
					t.Fatal(err)
				}
			}
			clock, passAt := passesAt(t, c)
			p := &slowReleases{successorPlatform: sp, clock: clock, asked: map[string]int{}}
			c.platform = p
			tries := func() (sum int) {
				for calls := range maps.Values(p.asked) {
					sum += calls
				}
				return sum
			}
			passAt(0)
			if got := tries(); got != 2 {
				t.Fatalf("%d tries of a second each in the first pass, want 2", got)
			}
			for i := 1; i < n; i++ {
				before := tries()
				passAt(time.Duration(i) * 10 * time.Second)
				got := tries() - before
				if got > 3 {
					t.Fatalf("%d tries in pass %d, want at most 3", got, i+1)
				}
				if i == 1 && got < 2 {
					t.Fatalf("%d tries in the second pass, want the time of the first one given again", got)
				}
			}
			if len(p.asked) != n {
				t.Fatalf("%d of %d replacements tried within %d passes", len(p.asked), n, n)
			}
		})
	}
}

// Neither kind of call of a pass takes the time of the other.
func TestChecksAndFailedTriesHaveTheirOwnTime(t *testing.T) {
	c, _ := newIngestTestController(t)
	clock := &passClock{t: time.Now()}
	turns := &c.turns
	turns.now = clock.now

	turns.begin()
	turns.given, turns.spent = 1, passCheckBudget
	try, done := turns.retry(retryKey{"inc-1", retryAbandoned})
	if turns.room() || !try {
		t.Fatalf("room %v, try %v; want the first failed call tried after the checks used up their time", turns.room(), try)
	}
	done(nil)
	turns.end()

	turns.begin()
	_, done = turns.retry(retryKey{"inc-1", retryAbandoned})
	clock.add(passRetryBudget)
	done(errors.New("no answer"))
	turns.given = 1
	if try, _ := turns.retry(retryKey{"inc-2", retryAbandoned}); try || !turns.room() {
		t.Fatalf("try %v, room %v; want the checks to keep their time after the failed calls used up theirs", try, turns.room())
	}
	if try, _ := turns.repeat(retryKey{"inc-2", retryWorkers}); !try {
		t.Fatal("the first lookup of an incident's workers waits for the failed calls of others")
	}
	turns.end()
}

// The hour after which an operator gets a replacement is not put off by the
// wait for the next look: the first pass after it looks and hands over.
func TestTheHourOfAReplacementIsNotPutOff(t *testing.T) {
	for _, tc := range []struct {
		name string
		// setup returns the calls made and when the hour began.
		setup func(*testing.T) (c *Controller, st *sqlite.Store, id string, calls func() int, began func() time.Time)
	}{
		{"a replacement that is not removed", func(t *testing.T) (*Controller, *sqlite.Store, string, func() int, func() time.Time) {
			c, st, p, id := abandonedUnread(t)
			return c, st, id, func() int { return len(p.asked) }, func() time.Time {
				return *mustIncident(t, st, id).Successor.CleanupFailedAt
			}
		}},
		{"a kept replacement", func(t *testing.T) (*Controller, *sqlite.Store, string, func() int, func() time.Time) {
			c, st, p, reads, id := keptUnread(t)
			observes(p, reads, addfirst.Deleting, nil)
			return c, st, id, func() int { return int(reads.Load()) }, func() time.Time {
				return lastNodeMark(trail(t, st, id)).notFound
			}
		}},
		{"a recorded delete", func(t *testing.T) (*Controller, *sqlite.Store, string, func() int, func() time.Time) {
			c, st, _, reads, id := recordedDelete(t, addfirst.Deleting, nil)
			return c, st, id, func() int { return int(reads.Load()) }, func() time.Time {
				return *mustIncident(t, st, id).Successor.DeleteIntentAt
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, st, id, calls, began := tc.setup(t)
			c.turns.reset()
			clock := &passClock{t: time.Now()}
			c.turns.now = clock.now
			before := calls()
			pass := func(want int, open bool) {
				t.Helper()
				c.reconcile(t.Context())
				requireNoStep(t, c)
				if got := calls() - before; got != want {
					t.Fatalf("%d looks, want %d", got, want)
				}
				if got := mustIncident(t, st, id).Successor.Open(); got != open {
					t.Fatalf("the replacement is open: %v, want %v", got, open)
				}
			}
			pass(1, true)
			clock.add(10 * time.Second)
			pass(1, true)
			removeFirstDeadline = time.Since(began())
			t.Cleanup(func() { removeFirstDeadline = time.Hour })
			clock.add(10 * time.Second)
			pass(2, false)
		})
	}
}

// overdueReplacements opens n replacements of each of the three kinds whose
// hour ended an hour ago, on a controller that has just started. Every look at
// one of them takes a second and finds no end; looks returns how many were
// made at each operation.
func overdueReplacements(t *testing.T, n int) (c *Controller, st *sqlite.Store, sp *successorPlatform, passAt func(time.Duration), looks func() map[string]int) {
	t.Helper()
	sp = newSuccessorPlatform()
	c, st, _ = successorFixture(t, recoverymode.Automatic, sp, "")
	sp.created = time.Now()
	began := time.Now().Add(-2 * removeFirstDeadline)
	for i := range n {
		for _, kind := range []string{"abandoned", "recorded", "kept"} {
			node, added := fmt.Sprintf("%s-%d", kind, i), fmt.Sprintf("new-%s-%d", kind, i)
			state := types.StateEvaluating
			if kind == "abandoned" {
				state = types.StateNeedsHuman
			}
			inc := keptIncident(state, cloud.SuccessorCreated, "aws:///zone/i-"+added, added)
			inc.ID, inc.Target.Node, inc.CloudIdentity.Node = "inc-"+node, node, node
			inc.Successor.Operation = successorOperation(inc)
			switch kind {
			case "abandoned":
				inc.Successor.CleanupFailedAt = &began
			case "recorded":
				inc.Successor.ReadyAt, inc.Successor.DeleteIntentAt = &began, &began
			case "kept":
				inc.Successor.ReadyAt = &began
				sp.removeOutside(node, false)
			}
			if err := st.CreateIncident(t.Context(), inc); err != nil {
				t.Fatal(err)
			}
			if kind != "kept" {
				continue
			}
			if err := st.AppendAudit(t.Context(), &types.AuditEntry{IncidentID: inc.ID, Time: began, FromState: state, ToState: state,
				Actor: "system", Action: nodeNotFoundAction, Result: "no Node"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	clock, passAt := passesAt(t, c)
	p := &slowReleases{successorPlatform: sp, clock: clock, asked: map[string]int{}}
	c.platform = &slowLooks{p}
	return c, st, sp, passAt, func() map[string]int { return maps.Clone(p.asked) }
}

// A hand-over that the store refused to the sweep is tried once more without
// the minute's wait, and after that a minute apart. The walk of the same pass
// makes that try when it has time for failed tries, or else the next pass.
func TestAnUnsavedHandoverIsTriedOnceMoreAtOnce(t *testing.T) {
	type tries map[time.Duration]int
	for _, tc := range []struct {
		name string
		slow bool
		want map[string]tries
	}{
		{"with time left", false, map[string]tries{
			"inc-recorded-0": {0: 2, 60: 1, 120: 1},
			"inc-kept-0":     {0: 2, 60: 1, 120: 1},
		}},
		{"with the time used up", true, map[string]tries{
			"inc-abandoned-0": {0: 1, 10: 1, 70: 1, 130: 1},
			"inc-recorded-0":  {0: 1, 10: 1, 70: 1, 130: 1},
			"inc-kept-0":      {0: 1, 10: 1, 70: 1, 130: 1},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, st, sp, passAt, _ := overdueReplacements(t, 1)
			if !tc.slow {
				c.platform = sp
			}
			r := &countingHandoverStore{Store: st, tries: map[string]int{}}
			c.store = r
			got := map[string]tries{}
			for at := time.Duration(0); at <= 130; at += 10 {
				clear(r.tries)
				passAt(at * time.Second)
				for id, n := range r.tries {
					if got[id] == nil {
						got[id] = tries{}
					}
					got[id][at] = n
				}
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("refused saves by second: %v, want %v", got, tc.want)
			}
		})
	}
}

// countingHandoverStore refuses every hand-over and counts them per incident.
type countingHandoverStore struct {
	*sqlite.Store
	tries map[string]int
}

func (s *countingHandoverStore) WithTx(ctx context.Context, fn func(store.Tx) error) error {
	return s.Store.WithTx(ctx, func(tx store.Tx) error { return fn(countingHandoverTx{tx, s}) })
}

type countingHandoverTx struct {
	store.Tx
	s *countingHandoverStore
}

func (tx countingHandoverTx) UpdateIncident(ctx context.Context, inc *types.Incident) error {
	if inc.Successor != nil && inc.Successor.Outcome == types.SuccessorHandedOver {
		tx.s.tries[inc.ID]++
		return errors.New("store unavailable")
	}
	return tx.Tx.UpdateIncident(ctx, inc)
}

// slowLooks is slowReleases whose looks at a pool take a second too, and find
// the machine still being deleted.
type slowLooks struct{ *slowReleases }

func (p *slowLooks) ObserveSuccessorReplacement(_ context.Context, s cloud.Successor) (addfirst.Observation, error) {
	p.clock.add(time.Second)
	p.asked[s.Operation]++
	return addfirst.Deleting, nil
}

// A controller that starts with many replacements whose hour is over looks
// once at each of them in its first pass, also when failed tries of others
// have used up their time in that pass, and hands each over with that look: no
// later pass looks again, and none starts a step.
func TestTheLookAfterTheHourIsTheLast(t *testing.T) {
	const n = 5
	_, st, _, passAt, looks := overdueReplacements(t, n)
	for i := range 3 {
		inc := keptIncident(types.StateNeedsHuman, cloud.SuccessorCreated, fmt.Sprintf("aws:///zone/i-other-%d", i), fmt.Sprintf("other-%d", i))
		inc.ID, inc.Target.Node, inc.OpenedAt = fmt.Sprintf("inc-0-%d", i), fmt.Sprintf("other-old-%d", i), inc.OpenedAt.Add(time.Minute) // listed first
		inc.Successor.Operation = successorOperation(inc)
		if err := st.CreateIncident(t.Context(), inc); err != nil {
			t.Fatal(err)
		}
	}
	for i, at := range []time.Duration{0, 10 * time.Second, 2 * time.Minute} {
		passAt(at)
		got := looks()
		others := len(got)
		maps.DeleteFunc(got, func(op string, _ int) bool { return strings.HasPrefix(op, "inc-0-") })
		if others -= len(got); i == 0 && others != 2 {
			t.Fatalf("%d failed tries of others in the first pass, want the two that use up the time", others)
		}
		if len(got) != 3*n {
			t.Fatalf("%d replacements looked at after pass %d, want %d", len(got), i+1, 3*n)
		}
		for op, calls := range got {
			if calls != 1 {
				t.Errorf("%d looks at %s after pass %d, want 1", calls, op, i+1)
			}
		}
	}
	incidents, err := st.ListIncidents(t.Context(), store.IncidentFilter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, inc := range incidents {
		if strings.HasPrefix(inc.ID, "inc-0-") {
			continue
		}
		if inc.Successor.Outcome != types.SuccessorHandedOver || inc.State != types.StateNeedsHuman {
			t.Errorf("%s is %s with its replacement ended %q, want it with an operator", inc.ID, inc.State, inc.Successor.Outcome)
		}
	}
}

// A kept replacement is not handed over while no read shows that its Node is
// still gone. The looks after the hour then keep the wait between them.
func TestAnOverdueLookThatCannotEndWaits(t *testing.T) {
	const n = 2 // both have room in one pass
	_, st, sp, passAt, looks := overdueReplacements(t, n)
	failNodeReads(sp)
	for i, tc := range []struct {
		at   time.Duration
		want int
	}{{0, 1}, {10 * time.Second, 1}, {40 * time.Second, 1}, {2 * time.Minute, 2}} {
		passAt(tc.at)
		for op, calls := range looks() {
			if strings.HasPrefix(op, "inc-kept-") && calls != tc.want {
				t.Errorf("%d looks at %s after pass %d, want %d", calls, op, i+1, tc.want)
			}
		}
	}
	for i := range n {
		if inc := mustIncident(t, st, fmt.Sprintf("inc-kept-%d", i)); !inc.Successor.Open() {
			t.Errorf("the replacement of %s ended %q without a read of its Node", inc.ID, inc.Successor.Outcome)
		}
	}
}

// The hour of a kept replacement begins with the read that found no Node.
func TestAKeptReplacementHasNoHourBeforeItsNodeIsGone(t *testing.T) {
	c, st, p, _, id := successorReadyAtReplace(t)
	if at := c.keptSuccessorDeadline(t.Context(), mustIncident(t, st, id)); !at.IsZero() {
		t.Fatalf("the hour ends at %s before any read found the node gone", at)
	}
	p.removeOutside("n1", false)
	c.resolveIncidentsOnVanishedNodes(t.Context())
	want := lastNodeMark(trail(t, st, id)).notFound.Add(time.Hour)
	if at := c.keptSuccessorDeadline(t.Context(), mustIncident(t, st, id)); !at.Equal(want) {
		t.Fatalf("the hour ends at %s, want %s", at, want)
	}
}

// A pool that a recorded delete still changes is looked at again later, and
// is no failure in the log.
func TestALookThatFoundNoEndIsNoFailureInTheLog(t *testing.T) {
	c, _, _, reads, _ := recordedDelete(t, addfirst.Deleting, nil)
	logs := &jsonLog{}
	c.log = logs.logger()
	c.log.Info("the pass begins")
	c.turns.reset()
	before := reads.Load()
	c.reconcile(t.Context())
	requireNoStep(t, c)
	if reads.Load() == before {
		t.Fatal("the pass did not look at the pool")
	}
	if got := logs.errs(t, "checking a recorded add-first delete failed"); len(got) != 0 {
		t.Fatalf("a look that found the pool still going is logged as failed: %v", got)
	}
}

// The first try after a deadline waits neither for the last one nor for the
// time of the pass, and the one after it does.
func TestTheFirstTryAfterADeadlineIsMadeAtOnce(t *testing.T) {
	c, _ := newIngestTestController(t)
	clock := &passClock{t: time.Now()}
	turns, key, deadline := &c.turns, retryKey{"inc-1", retryKept}, clock.now().Add(5*time.Second)
	turns.now = clock.now
	for _, tc := range []struct {
		at   time.Duration
		used bool // the time of the pass
		want bool
	}{{0, false, true}, {4 * time.Second, false, false}, {10 * time.Second, true, true}, {20 * time.Second, false, false}, {70 * time.Second, false, true}} {
		clock.add(deadline.Add(tc.at - 5*time.Second).Sub(clock.now()))
		turns.begin()
		if tc.used {
			turns.retries.starter, turns.retries.failed = retryKey{}, passRetryBudget
		}
		try, done := turns.retryBy(key, deadline)
		if try != tc.want {
			t.Fatalf("try %v at %s, want %v", try, tc.at, tc.want)
		}
		if try {
			done(errNotSettled)
		}
		turns.end()
	}
	// As a controller that starts after the deadline.
	turns.reset()
	turns.begin()
	turns.retries.failed = passRetryBudget
	if try, _ := turns.retryBy(key, deadline); !try {
		t.Fatal("the first try of a controller that starts after the deadline waits")
	}
	turns.end()
}

// A look that began before the deadline and ended after it is not the first
// one after it: what it read can be from before.
func TestATryThatRunsOverTheDeadlineIsNotTheOneAfterIt(t *testing.T) {
	c, _ := newIngestTestController(t)
	clock := &passClock{t: time.Now()}
	turns, key, deadline := &c.turns, retryKey{"inc-1", retryKept}, clock.now().Add(5*time.Second)
	turns.now = clock.now
	for i, want := range []bool{true, true, false} {
		turns.begin()
		try, done := turns.retryBy(key, deadline)
		if try != want {
			t.Fatalf("look %d: try %v, want %v", i+1, try, want)
		}
		if try {
			clock.add(8 * time.Second)
			done(errNotSettled)
		}
		turns.end()
		clock.add(time.Second)
	}
}

// The place of the call that waits longest is for one try, a minute runs from
// the start of a try, and outside a pass nothing waits.
func TestTheWaitOfAFailedCall(t *testing.T) {
	c, _ := newIngestTestController(t)
	clock := &passClock{t: time.Now()}
	turns, long, other := &c.turns, retryKey{place: retryCordonedNodes}, retryKey{"inc-1", retryAbandoned}
	turns.now = clock.now
	failed := errors.New("no answer")

	turns.begin()
	_, done := turns.retry(long)
	clock.add(10 * time.Second)
	done(failed)
	turns.end()
	if try, _ := turns.retry(long); !try {
		t.Fatal("a call outside a pass waits")
	}

	clock.add(checkTurnAge - 10*time.Second)
	turns.begin()
	try, done := turns.retry(other)
	if !try {
		t.Fatal("a first call waits with the time of the pass unused")
	}
	clock.add(passRetryBudget)
	done(failed)
	if try, done = turns.retry(long); !try {
		t.Fatal("no try a minute after the failed one began")
	}
	done(nil)
	if e := turns.retries.entries[long]; e != nil {
		t.Fatalf("the call that answered still waits: %+v", e)
	}
	if try, _ = turns.retry(long); try {
		t.Fatal("a second call after the time of the pass was used up")
	}
	turns.end()
}

// An incident whose call has to wait stays where it is, as after the failure:
// its pass does not count as one that went well.
func TestAWithheldCallIsNoSuccess(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*testing.T) (*Controller, *sqlite.Store, string)
	}{
		{"a hand-over the store refuses", func(t *testing.T) (*Controller, *sqlite.Store, string) {
			c, st, _, id := refusedHandover(t, savedHandoverCases()[0])
			return c, st.Store, id
		}},
		{"an expired request whose cordon is not read", func(t *testing.T) (*Controller, *sqlite.Store, string) {
			c, st, _, ids := expiredRequests(t)
			return c, st, ids[0]
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, st, id := tc.setup(t)
			_, passAt := passesAt(t, c)
			passAt(0)
			c.turns.begin()
			defer c.turns.end()
			if err := c.advance(t.Context(), mustIncident(t, st, id)); !errors.Is(err, errRetryLater) {
				t.Fatalf("a pass within the minute: %v, want %v", err, errRetryLater)
			}
		})
	}
}

// The end of an abandoned replacement that is not saved is a failed try of the
// sweep, also when the old node is gone and the provider is not asked.
func TestAnUnsavedEndIsAFailedTry(t *testing.T) {
	c, st, p, id := abandonedUnread(t)
	p.removeOutside("n1", false)
	c.store = refuseUpdates(st)
	if err := c.sweepSuccessor(t.Context(), mustIncident(t, st, id), "test"); !errors.Is(err, errHandoverUnsaved) {
		t.Fatalf("the sweep returned %v, want %v", err, errHandoverUnsaved)
	}
}

// The first lookup of an incident's workers, and the first read of its node's
// conditions for a change, are made at once: what they look for can be gone by
// the next pass. When the lookup or the change fails, the next pass over the
// same incident reads neither again within the minute.
func TestTheFirstLookupOfAChangeDoesNotWait(t *testing.T) {
	c, st, p, id := openWatched(t)
	clock := &passClock{t: time.Now()}
	c.turns.now = clock.now
	p.workersErr = errors.New("no answer")
	walk := context.WithValue(t.Context(), passWalkKey{}, true)
	for pass := range 6 {
		c.turns.begin()
		c.turns.retries.failed = passRetryBudget
		inc := mustIncident(t, st.Store, id)
		if err := c.captureTrainingWorkers(walk, inc); err != nil {
			t.Fatalf("a lookup that failed holds the incident: %v", err)
		}
		_, saved := c.transitionNodeContext(walk, inc, inc.State, types.StateEvaluating, "test")
		saved(errors.New("store unavailable"))
		c.turns.end()
		if p.listings != 1 || p.conditions != 1 {
			t.Fatalf("%d lookups and %d reads after pass %d, want one of each", p.listings, p.conditions, pass+1)
		}
		clock.add(10*time.Second - time.Millisecond)
	}
}

// A write that another writer was ahead of is tried by the next pass, and its
// time does not count.
func TestAConflictIsNoFailedTry(t *testing.T) {
	c, _ := newIngestTestController(t)
	clock := &passClock{t: time.Now()}
	turns, key := &c.turns, retryKey{"inc-1", retryUnsavedHandover}
	turns.now = clock.now
	for range 3 {
		turns.begin()
		try, done := turns.retry(key)
		if !try {
			t.Fatal("the pass after a conflict makes no try")
		}
		clock.add(passRetryBudget)
		done(fmt.Errorf("saving: %w", store.ErrConflict))
		if try, _ := turns.retry(retryKey{"inc-2", retryAbandoned}); !try {
			t.Fatal("the time of a conflict counts as a failed try")
		}
		turns.end()
	}
}

// What a failed read left open is decided by the next read only: the passes
// between do not take the failure for a node, a machine or a cordon that is
// not there.
func TestAFailedReadEndsNothingBeforeTheNext(t *testing.T) {
	for _, tc := range []struct {
		name string
		// setup returns answer, after which the read answers, and settled,
		// whether the incident ended by it.
		setup func(*testing.T) (c *Controller, st *sqlite.Store, answer func(), settled func() bool)
	}{
		{"an abandoned replacement whose old node is gone", func(t *testing.T) (*Controller, *sqlite.Store, func(), func() bool) {
			c, st, p, id := abandonedUnread(t)
			p.mu.Lock()
			p.presenceErr = errors.New("no answer")
			p.mu.Unlock()
			return c, st, func() {
				p.mu.Lock()
				p.presenceErr = nil
				p.mu.Unlock()
				p.removeOutside("n1", false)
			}, func() bool { return !mustIncident(t, st, id).Successor.Open() }
		}},
		{"a kept replacement whose pool is settled", func(t *testing.T) (*Controller, *sqlite.Store, func(), func() bool) {
			c, st, p, reads, id := keptUnread(t)
			return c, st, func() { observes(p, reads, addfirst.Settled, nil) },
				func() bool { return !mustIncident(t, st, id).Successor.Open() }
		}},
		{"a recorded delete that was going", func(t *testing.T) (*Controller, *sqlite.Store, func(), func() bool) {
			c, st, p, reads, id := recordedDelete(t, addfirst.Deleting, nil)
			return c, st, func() { observes(p.successorPlatform, reads, addfirst.Settled, nil) },
				func() bool { return mustIncident(t, st, id).Successor.Outcome == types.SuccessorReplaced }
		}},
		{"a recorded delete that a pause held", func(t *testing.T) (*Controller, *sqlite.Store, func(), func() bool) {
			c, st, p, _, id := heldRepeat(t)
			return c, st, func() { p.err = nil; c.gate.Resume() }, func() bool {
				return p.calls == 2 && mustIncident(t, st, id).Successor.Outcome == types.SuccessorReplaced
			}
		}},
		{"two requests without a cordon", func(t *testing.T) (*Controller, *sqlite.Store, func(), func() bool) {
			c, st, p, ids := expiredRequests(t)
			return c, st, func() { p.err = nil }, func() bool {
				return mustIncident(t, st, ids[0]).State == types.StateExpired && mustIncident(t, st, ids[1]).State == types.StateExpired
			}
		}},
		{"an overdue interruption whose node is there", func(t *testing.T) (*Controller, *sqlite.Store, func(), func() bool) {
			c, st, p, id := overdueOnNode(t)
			return c, st, func() { p.err = nil }, func() bool { return mustIncident(t, st, id).State == types.StateNeedsHuman }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, st, answer, settled := tc.setup(t)
			_, passAt := passesAt(t, c)
			passAt(0)
			stored := written(t, st)
			answer()
			for at := 10 * time.Second; at < checkTurnAge; at += 10 * time.Second {
				passAt(at)
				if now := written(t, st); now != stored {
					t.Fatalf("the pass at %s went on without a read:\n%s\n---\n%s", at, stored, now)
				}
			}
			passAt(checkTurnAge)
			if !settled() {
				t.Fatalf("the read a minute later settled nothing:\n%s", written(t, st))
			}
		})
	}
}

// A call that answers is not spaced: each of two expired requests reads the
// cordoned nodes in the same pass.
func TestACallThatAnswersIsNotSpaced(t *testing.T) {
	c, _, p, _ := expiredRequests(t)
	p.err = nil
	_, passAt := passesAt(t, c)
	if passAt(0); p.lists != 2 {
		t.Fatalf("%d lists for two requests, want one each", p.lists)
	}
}

// The notice about a node the Kubernetes API keeps refusing to change goes out
// after the third refusal. The passes that try nothing between them neither
// count as one nor start the count over.
func TestTheRefusalNoticeCountsTriesNotPasses(t *testing.T) {
	for _, tc := range successorRefusals() {
		t.Run(tc.name, func(t *testing.T) {
			c, p, notifier, _ := refusedSuccessorFixture(t, tc, refusedAlways)
			_, passAt := passesAt(t, c)
			for at := time.Duration(0); at < 2*checkTurnAge; at += 10 * time.Second {
				if passAt(at); len(nodeKept(notifier)) != 0 {
					t.Fatalf("a notice at %s, after %d cordons and %d releases", at, p.cordons, p.releases)
				}
			}
			passAt(2 * checkTurnAge)
			if got := nodeKept(notifier); len(got) != 1 || got[0].Message != tc.message {
				t.Fatalf("notices %+v, want %q", got, tc.message)
			}
			for at := 2*checkTurnAge + 10*time.Second; at <= 4*checkTurnAge; at += 10 * time.Second {
				passAt(at)
			}
			if got := nodeKept(notifier); len(got) != 1 {
				t.Fatalf("%d notices after more refusals, want one", len(got))
			}
		})
	}
}

// listlessStore fails the list of the incidents the pass walks.
type listlessStore struct {
	*sqlite.Store
	fail bool
}

func (s *listlessStore) ListIncidents(ctx context.Context, filter store.IncidentFilter) ([]*types.Incident, error) {
	if s.fail {
		return nil, errors.New("store unavailable")
	}
	return s.Store.ListIncidents(ctx, filter)
}

// A pass that did not come to the incidents forgets no wait; a complete one
// forgets what its incident has no more use for.
func TestWaitsEndWithTheirIncident(t *testing.T) {
	c, st, p, id := overdueOnNode(t)
	s := &listlessStore{Store: st}
	c.store = s
	_, passAt := passesAt(t, c)
	passAt(0)
	s.fail = true
	passAt(10 * time.Second)
	s.fail = false
	before := p.reads
	if passAt(20 * time.Second); p.reads != before {
		t.Fatal("a pass without the list of incidents dropped the wait")
	}
	inc := mustIncident(t, st, id)
	inc.State = types.StateResolved
	if err := st.UpdateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
	// The failed global list of successor notices has its own wait.
	passAt(30 * time.Second)
	if waits := c.turns.retries.entries; len(waits) != 1 || waits[retryKey{place: retryOperationList}] == nil {
		t.Fatalf("want only the list wait after the incident ended, got %v", waits)
	}
	if passAt(70 * time.Second); len(c.turns.retries.entries) != 0 {
		t.Fatalf("waits %v left after the list recovered", c.turns.retries.entries)
	}

	c, updates, _, id := openWatched(t)
	_, passAt = passesAt(t, c)
	if passAt(0); len(c.turns.retries.answers) != 1 {
		t.Fatalf("answers %v kept, want the conditions", c.turns.retries.answers)
	}
	inc = mustIncident(t, updates.Store, id)
	inc.State = types.StateResolved
	if err := updates.UpdateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
	if passAt(10 * time.Second); len(c.turns.retries.answers) != 0 {
		t.Fatalf("answers %v left after the incident ended", c.turns.retries.answers)
	}
}

// The list of workers that is saved in the end is the one that was read first,
// up to a minute after it was read. Then it is read again.
func TestUnsavedWorkersAreSavedAsRead(t *testing.T) {
	for _, tc := range []struct {
		savedAt  time.Duration
		want     string
		listings int
	}{
		{10 * time.Second, "first", 1},
		{checkTurnAge - time.Second, "first", 1},
		{checkTurnAge, "later", 2},
	} {
		t.Run(tc.savedAt.String(), func(t *testing.T) {
			c, st, p, id := openWatched(t)
			st.workers.Store(true)
			p.workers = []types.TrainingWorker{{PodUID: "first", OwnerUnknownReason: "unsupported-owner"}}
			_, passAt := passesAt(t, c)
			passAt(0)
			p.workers = []types.TrainingWorker{{PodUID: "later", OwnerUnknownReason: "unsupported-owner"}}
			st.workers.Store(false)
			passAt(tc.savedAt)
			got, err := c.IncidentTrainingWorkers(t.Context(), id)
			if err != nil || len(got) != 1 || got[0].PodUID != tc.want || p.listings != tc.listings {
				t.Fatalf("workers %v after %d lookups: %v; want %q after %d", got, p.listings, err, tc.want, tc.listings)
			}
		})
	}
}

// A change that is saved at a later try carries the conditions with the time
// they were read, and what they say decides nothing.
func TestALateSavedChangeKeepsTheTimeOfItsRead(t *testing.T) {
	results := map[string]types.IncidentState{}
	for name, set := range map[string]func(*watchedNode){
		"pressure": func(*watchedNode) {},
		"healthy":  func(p *watchedNode) { p.status = "False" },
		"unread":   func(p *watchedNode) { p.conditionsErr = errors.New("no answer") },
	} {
		c, st, p, id := openWatched(t)
		set(p)
		opened := len(trail(t, st.Store, id))
		_, passAt := passesAt(t, c)
		passAt(0)
		first := p.conditions
		p.status, p.conditionsErr = "Unknown", nil
		st.refuse.Store(false)
		passAt(10 * time.Second)
		entries := trail(t, st.Store, id)[opened:]
		if first != 1 || len(entries) == 0 {
			t.Fatalf("%s: %d reads, entries%s", name, first, dump(entries))
		}
		var saw types.NodeConditionSnapshot
		raw := entries[0].Params["node_conditions"]
		if name == "unread" {
			if raw != "" || entries[0].Params["node_conditions_unavailable"] != "NodeReadFailed" {
				t.Fatalf("%s: params %v", name, entries[0].Params)
			}
		} else if err := json.Unmarshal([]byte(raw), &saw); err != nil || !saw.ObservedAt.Equal(time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC)) ||
			saw.Conditions[0].Status != map[string]string{"pressure": "True", "healthy": "False"}[name] {
			t.Fatalf("%s: %v in %q; want the first read with its time", name, err, raw)
		}
		results[name] = mustIncident(t, st.Store, id).State
	}
	if results["pressure"] != results["healthy"] || results["pressure"] != results["unread"] || results["pressure"] == types.StateOpen {
		t.Fatalf("states %v; want the same one whatever the conditions say", results)
	}
}

// A person's request during a pass, and any change of another kind, reads the
// node itself.
func TestKeptConditionsServeTheSameChangeOfThePassOnly(t *testing.T) {
	c, st, p, id := openWatched(t)
	_, passAt := passesAt(t, c)
	passAt(0)
	inc := mustIncident(t, st.Store, id)
	c.turns.begin()
	defer c.turns.end()
	walk := context.WithValue(t.Context(), passWalkKey{}, true)
	var kept string
	for _, a := range c.turns.retries.answers {
		kept = a.what
	}
	parts := strings.Split(kept, "/")
	if len(parts) != 4 {
		t.Fatalf("kept for %q", kept)
	}
	from, to, action := types.IncidentState(parts[0]), types.IncidentState(parts[1]), parts[2]
	seen := func(ctx context.Context, from, to types.IncidentState, action string) (kept bool, reads int) {
		before := p.conditions
		ctx, _ = c.transitionNodeContext(ctx, inc, from, to, action)
		return ctx.Value(nodeAuditKey{"n1"}) != nil, p.conditions - before
	}
	if kept, reads := seen(walk, from, to, action); !kept || reads != 0 {
		t.Fatalf("the same change of the pass: kept %v, %d reads", kept, reads)
	}
	if kept, reads := seen(t.Context(), from, to, action); kept || reads != 0 {
		t.Fatalf("a request: kept %v, %d reads here; want the read left to the write", kept, reads)
	}
	if _, reads := seen(walk, from, types.StateNeedsHuman, action); reads != 1 {
		t.Fatalf("a change to another state: %d reads, want its own", reads)
	}
	if _, reads := seen(walk, types.StateExecuting, to, action); from == types.StateExecuting || reads != 1 {
		t.Fatalf("a change from another state than %s: %d reads, want its own", from, reads)
	}
	if _, reads := seen(walk, from, to, "other"); reads != 1 {
		t.Fatalf("another action: %d reads, want its own", reads)
	}
	c.inFlightMu.Lock()
	c.inFlight[id] = true
	c.inFlightMu.Unlock()
	if kept, reads := seen(walk, from, to, action); kept || reads != 0 {
		t.Fatalf("a running step: kept %v, %d reads here; want the read left to the write", kept, reads)
	}
	c.inFlightMu.Lock()
	delete(c.inFlight, id)
	c.inFlightMu.Unlock()

	// A change that went through ends what was kept, whether it was made with
	// it or with a read of its own. So does one that lost to another writer:
	// the incident is a different one now.
	for _, tc := range []struct {
		action string
		err    error
	}{{action, nil}, {"other", nil}, {action, store.ErrConflict}, {"other", store.ErrConflict}} {
		_, done := c.transitionNodeContext(walk, inc, from, to, action)
		done(errors.New("store unavailable"))
		if _, reads := seen(walk, from, to, action); reads != 0 {
			t.Fatalf("the same change after a failed write: %d reads", reads)
		}
		_, done = c.transitionNodeContext(walk, inc, from, to, tc.action)
		done(tc.err)
		if _, reads := seen(walk, from, to, action); reads != 1 {
			t.Fatalf("after %q ended with %v: %d reads, want a new one", tc.action, tc.err, reads)
		}
	}
}

// observedNode answers each read of the node conditions with the number of the
// read as its time.
type observedNode struct{ reads int }

func (o *observedNode) NodeConditions(context.Context, string) (*types.NodeConditionSnapshot, error) {
	o.reads++
	return &types.NodeConditionSnapshot{ObservedAt: observedAt(o.reads)}, nil
}

func observedAt(read int) time.Time { return time.Date(2026, 1, 1, 0, 0, read, 0, time.UTC) }

type observedReset struct {
	*resetlessPlatform
	o *observedNode
}

func (p observedReset) NodeConditions(ctx context.Context, node string) (*types.NodeConditionSnapshot, error) {
	return p.o.NodeConditions(ctx, node)
}

type observedRecycle struct {
	*recycleProbe
	o *observedNode
}

func (p observedRecycle) NodeConditions(ctx context.Context, node string) (*types.NodeConditionSnapshot, error) {
	return p.o.NodeConditions(ctx, node)
}

type observedReplacer struct {
	*countingReplacer
	o *observedNode
}

func (p observedReplacer) NodeConditions(ctx context.Context, node string) (*types.NodeConditionSnapshot, error) {
	return p.o.NodeConditions(ctx, node)
}

type observedLive struct {
	*kubernetes.Platform
	o *observedNode
}

func (p observedLive) NodeConditions(ctx context.Context, node string) (*types.NodeConditionSnapshot, error) {
	return p.o.NodeConditions(ctx, node)
}

// Some changes of the walk read the conditions before their last look at what
// decides them. While such a change cannot be saved, the conditions are read
// about once a minute, the last look is made on every pass, and the audit entry
// carries the time of the read.
func TestAChangeThatLooksAgainReadsTheConditionsOnce(t *testing.T) {
	type fixture struct {
		c     *Controller
		st    *sqlite.Store
		id    string
		looks func() int
		// walk is the part of a pass that comes to the change; nil for a
		// whole pass.
		walk func(context.Context)
	}
	for name, prepare := range map[string]func(*testing.T, *observedNode) fixture{
		"start of a step": func(t *testing.T, o *observedNode) fixture {
			f := newResetlessFixture(t, map[string]*playbook.Playbook{"drain-and-reset": resetPlaybook("")})
			f.readyReport(t)
			f.open(t, "inc-start", "drain-and-reset", false)
			f.c.platform = observedReset{f.platform, o}
			return fixture{c: f.c, st: f.st, id: "inc-start"}
		},
		"agent that does not start": func(t *testing.T, o *observedNode) fixture {
			f := newResetlessFixture(t, map[string]*playbook.Playbook{"drain-and-reset": resetPlaybook("")})
			f.readyReport(t)
			pods := f.withAgentPods()
			pods.set(nil, agentRefusing(78, 6, time.Now().Add(-time.Hour)))
			f.open(t, "inc-tooling", "drain-and-reset", false)
			f.c.platform = observedReset{f.platform, o}
			return fixture{c: f.c, st: f.st, id: "inc-tooling", looks: pods.count}
		},
		"refused restart": func(t *testing.T, o *observedNode) fixture {
			c, st, _, p, inc := recycleTurnFixture(t, "")
			p.answer = cloud.ErrRecycleNotViable
			c.platform = observedRecycle{p, o}
			return fixture{c: c, st: st, id: inc.ID, looks: func() int { return p.probes }}
		},
		"hand-over of a step": func(t *testing.T, o *observedNode) fixture {
			f := approvedCordons(t, 1)
			f.c.SetDestructiveNodeSelector(map[string]string{"pool": "other"})
			f.c.platform = observedLive{f.live, o}
			return fixture{c: f.c, st: f.st, id: f.incidents[0].ID}
		},
		"removed machine": func(t *testing.T, o *observedNode) fixture {
			c, st, p, _, owner := replaceRig(t, types.StateExecuting, 0)
			recordReplaceRequest(t, c, owner)
			if err := st.AppendAudit(t.Context(), &types.AuditEntry{IncidentID: owner.ID, Time: time.Now(), FromState: types.StateAwaitingApproval,
				ToState: types.StateExecuting, Actor: "alice", Action: "replace", Result: auditStepStartResult("platform.replace_node")}); err != nil {
				t.Fatal(err)
			}
			p.gone = true
			for range 3 {
				c.reconcile(t.Context())
			}
			if err := c.ResolveIncident(t.Context(), owner.ID, "alice", "checked in the provider"); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			inc := &types.Incident{ID: "inc-follower", Target: types.Target{Node: "node-a"}, CloudIdentity: recycleTestPin(),
				Class: types.ClassECCDBE, State: types.StateEvaluating, Playbook: "replace", OpenedAt: now, UpdatedAt: now, StateChangedAt: now}
			if err := st.CreateIncident(t.Context(), inc); err != nil {
				t.Fatal(err)
			}
			c.platform = observedReplacer{p, o}
			return fixture{c: c, st: st, id: inc.ID, walk: func(ctx context.Context) {
				_, _ = c.endWithRemovedMachine(ctx, mustIncident(t, st, inc.ID))
			}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			o := &observedNode{}
			f := prepare(t, o)
			s := refuseUpdates(f.st)
			f.c.store = s
			opened := len(trail(t, f.st, f.id))
			before := mustIncident(t, f.st, f.id)
			clock, passAt := passesAt(t, f.c)
			if start := clock.now(); f.walk != nil {
				passAt = func(at time.Duration) {
					clock.add(start.Add(at).Sub(clock.now()))
					f.c.turns.begin()
					defer f.c.turns.end()
					f.walk(context.WithValue(t.Context(), passWalkKey{}, true))
				}
			}
			looks := 0
			for i, at := range []time.Duration{0, 10 * time.Second, 50 * time.Second, 61 * time.Second, 70 * time.Second} {
				passAt(at)
				if want := 1 + i/3; o.reads != want {
					t.Fatalf("%d reads of the conditions at %s, want %d%s", o.reads, at, want, dump(trail(t, f.st, f.id)))
				}
				if f.looks != nil {
					if n := f.looks(); n == looks {
						t.Fatalf("no last look at %s", at)
					} else {
						looks = n
					}
				}
			}
			if got := mustIncident(t, f.st, f.id); got.State != before.State {
				t.Fatalf("state %s while the store refused it", got.State)
			}
			s.refuse.Store(false)
			passAt(80 * time.Second)
			if got := mustIncident(t, f.st, f.id); got.State == before.State && got.StepIndex == before.StepIndex {
				t.Fatalf("still %s with the store back%s", got.State, dump(trail(t, f.st, f.id)))
			}
			for _, entry := range trail(t, f.st, f.id)[opened:] {
				raw := entry.Params["node_conditions"]
				if raw == "" {
					continue
				}
				var saw types.NodeConditionSnapshot
				if err := json.Unmarshal([]byte(raw), &saw); err != nil || !saw.ObservedAt.Equal(observedAt(2)) {
					t.Fatalf("%s carries %s: %v; want the time of the second read", entry.Action, raw, err)
				}
				return
			}
			t.Fatalf("no entry carries the conditions%s", dump(trail(t, f.st, f.id)))
		})
	}
}

// A step that waits for the repair step of another incident reads the node
// conditions about once a minute, however many passes it waits, and starts with
// the time of the read it is recorded with.
func TestAStepThatWaitsForAnotherRepairReadsTheConditionsOnceAMinute(t *testing.T) {
	o := &observedNode{}
	f := newResetlessFixture(t, map[string]*playbook.Playbook{"drain": {Name: "drain",
		Steps: []playbook.Step{{Name: "drain", Action: "platform.drain"}}}})
	f.readyReport(t)
	now := time.Now()
	owner := &types.Incident{ID: "inc-owner", Target: types.Target{Node: "node-a"}, Class: types.ClassFellOffBus,
		State: types.StateNeedsHuman, RepairNodeUID: "node-uid-a", OpenedAt: now, UpdatedAt: now, StateChangedAt: now}
	waiting := &types.Incident{ID: "inc-waits", Target: types.Target{Node: "node-a", GPUUUID: "GPU-a"}, Class: types.ClassECCDBE,
		Vendor: types.AcceleratorVendorNVIDIA, State: types.StateEvaluating, Playbook: "drain",
		RepairNodeUID: "node-uid-a", OpenedAt: now, UpdatedAt: now, StateChangedAt: now}
	for _, inc := range []*types.Incident{owner, waiting} {
		if err := f.st.CreateIncident(t.Context(), inc); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.st.WithTx(t.Context(), func(tx store.Tx) error {
		claimed, err := tx.ClaimRepairStep(t.Context(), "node-a", "node-uid-a", owner.ID, "", false, now)
		if err == nil && !claimed {
			err = errors.New("the owner did not get the repair step")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	f.c.platform = observedReset{f.platform, o}
	_, passAt := passesAt(t, f.c)
	for i, at := range []time.Duration{0, 10 * time.Second, 50 * time.Second, 61 * time.Second, 70 * time.Second, 120 * time.Second, 122 * time.Second} {
		passAt(at)
		if want := 1 + i/3; o.reads != want {
			t.Fatalf("%d reads of the conditions at %s, want %d%s", o.reads, at, want, dump(trail(t, f.st, "inc-waits")))
		}
		if got := mustIncident(t, f.st, "inc-waits"); got.State != types.StateEvaluating {
			t.Fatalf("state %s at %s while another incident repairs the node", got.State, at)
		}
	}
	if err := f.st.WithTx(t.Context(), func(tx store.Tx) error { return tx.ReleaseHeldRepairStep(t.Context(), owner.ID) }); err != nil {
		t.Fatal(err)
	}
	passAt(130 * time.Second)
	for _, entry := range trail(t, f.st, "inc-waits") {
		if entry.Action != "drain" || entry.ToState != types.StateExecuting {
			continue
		}
		var saw types.NodeConditionSnapshot
		if err := json.Unmarshal([]byte(entry.Params["node_conditions"]), &saw); err != nil || !saw.ObservedAt.Equal(observedAt(3)) {
			t.Fatalf("the start carries %s: %v; want the time of the third read", entry.Params["node_conditions"], err)
		}
		return
	}
	t.Fatalf("the step did not start when the other repair ended%s", dump(trail(t, f.st, "inc-waits")))
}

// A change that its last look withdrew was not refused by the store: the next
// one reads the conditions itself.
func TestAWithdrawnChangeKeepsNoConditions(t *testing.T) {
	c, _, _, p, _ := recycleTurnFixture(t, "")
	o := &observedNode{}
	p.answer, p.onConfirm = cloud.ErrRecycleNotViable, func() { p.answer = nil }
	c.platform = observedRecycle{p, o}
	_, passAt := passesAt(t, c)
	passAt(0)
	if o.reads != 1 || p.probes != 2 || len(c.turns.retries.answers) != 0 {
		t.Fatalf("%d reads, %d probes, kept %v", o.reads, p.probes, c.turns.retries.answers)
	}
}
