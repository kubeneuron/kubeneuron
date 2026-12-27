// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// Only synchronous channels are used with these counters.
type noticeReads struct {
	*overlapStore
	lists, waits, records, gets int
	lookups                     []string
	failList, failHead          bool
}

var errNoticeRead = errors.New("notice read failed")

func (s *noticeReads) ListPendingNotices(ctx context.Context) ([]*store.PendingNotice, error) {
	s.lists++
	if s.failList {
		return nil, errNoticeRead
	}
	return s.Store.ListPendingNotices(ctx)
}
func (s *noticeReads) ListIncidents(ctx context.Context, f store.IncidentFilter) ([]*types.Incident, error) {
	s.records++
	if s.failList {
		return nil, errNoticeRead
	}
	return s.Store.ListIncidents(ctx, f)
}
func (s *noticeReads) GetIncident(ctx context.Context, id string) (*types.Incident, error) {
	s.gets++
	return s.overlapStore.GetIncident(ctx, id)
}
func (s *noticeReads) OldestPendingNotice(ctx context.Context, id string) (*store.PendingNotice, error) {
	s.lookups = append(s.lookups, id)
	if s.failHead {
		return nil, errNoticeRead
	}
	return s.Store.OldestPendingNotice(ctx, id)
}
func (s *noticeReads) PendingNoticeWaits(ctx context.Context, id int64) (bool, error) {
	s.waits++
	return s.overlapStore.PendingNoticeWaits(ctx, id)
}

func TestNoticeCompletionsReadOnlyTheirIncident(t *testing.T) {
	st := &noticeReads{overlapStore: &overlapStore{Store: noticeStore(t)}}
	ch := &noticeChannel{}
	c := noticeController(st, ch, nil)
	for i := range 500 {
		id := fmt.Sprint(i)
		if _, err := st.AddPendingNotice(t.Context(), &store.PendingNotice{IncidentID: id, Node: "node-" + id, Kind: string(notify.EventOpened), DedupKey: id}); err != nil {
			t.Fatal(err)
		}
	}
	c.sweepPendingNotices(t.Context())
	if st.lists != 1 || len(st.lookups) != 500 || ch.count() != 500 || len(waitingNotices(t, st.Store)) != 0 {
		t.Fatalf("global %d, head %d, calls %d", st.lists, len(st.lookups), ch.count())
	}
	for i, id := range st.lookups {
		if id != fmt.Sprint(i) {
			t.Fatalf("completion %d read %s", i, id)
		}
	}
}

func TestNoticeContinuationSkipsExpiredHeadsAndRecovers(t *testing.T) {
	for _, fail := range []bool{false, true} {
		ch := &noticeChannel{}
		c, ov, _ := overlapFixture(t, ch)
		st := &noticeReads{overlapStore: ov, failHead: fail}
		c.store = st
		c.ConfigureStoreRetention(time.Hour, 0)
		storeNotice(t, ov, "first")
		for i := range 2 {
			if _, err := st.AddPendingNotice(t.Context(), &store.PendingNotice{IncidentID: "inc-1", Kind: string(notify.EventOpened), DedupKey: fmt.Sprint(i), CreatedAt: time.Now().Add(-24 * time.Hour)}); err != nil {
				t.Fatal(err)
			}
		}
		storeNotice(t, ov, "last")
		c.sweepPendingNotices(t.Context())
		if fail {
			if ch.count() != 1 || len(waitingNotices(t, st.Store)) != 3 {
				t.Fatal("failed lookup lost a row or let a later row through")
			}
			st.failHead = false
			c.sweepPendingNotices(t.Context())
		}
		if ch.count() != 2 || len(waitingNotices(t, st.Store)) != 0 || (!fail && len(st.lookups) != 4) {
			t.Fatalf("calls %v, heads %v", ch.got(), st.lookups)
		}
	}
}

func noticeWalk(c *Controller, f func()) {
	c.turns.begin()
	f()
	c.turns.walkedAll()
	c.turns.end()
}

func TestNoticeFailedChecksShareTurns(t *testing.T) {
	for _, size := range []int{5, 50} {
		st := &noticeReads{overlapStore: &overlapStore{Store: noticeStore(t), failWaits: true}}
		ch := &noticeChannel{}
		c := noticeController(st, ch, nil)
		k := &passClock{t: time.Now()}
		c.turns.now = k.now
		for i := range size {
			id := fmt.Sprint(i)
			if _, err := st.AddPendingNotice(t.Context(), &store.PendingNotice{IncidentID: id, Node: "node-" + id, Kind: string(notify.EventOpened), DedupKey: id}); err != nil {
				t.Fatal(err)
			}
		}
		sweep := func() { c.sweepPendingNotices(t.Context()) }
		noticeWalk(c, func() { c.turns.retries.failed = passRetryBudget; sweep() })
		st.failWaits = false
		for range 5 {
			k.add(10 * time.Second)
			noticeWalk(c, sweep)
		}
		if st.waits != size || ch.count() != 0 || len(waitingNotices(t, st.Store)) != size {
			t.Fatalf("%d rows, %d checks, %d sends before due", size, st.waits, ch.count())
		}
		k.add(10 * time.Second)
		noticeWalk(c, func() { c.turns.retries.failed = passRetryBudget; sweep() })
		if st.waits != size+1 || ch.count() != 1 {
			t.Fatal("the oldest check alone must still get a turn")
		}
		noticeWalk(c, sweep)
		if ch.count() != size || len(waitingNotices(t, st.Store)) != 0 {
			t.Fatal("due rows did not recover")
		}
	}
}

func TestNoticeListsKeepFailedChecks(t *testing.T) {
	c, db, ch, id := waitingSuccessorNotice(t, "a machine was left running", nil)
	st := &noticeReads{overlapStore: &overlapStore{Store: db, getErr: errNoticeRead, failWaits: true}}
	c.store = st
	openedWaiting(t, db, "other")
	k := &passClock{t: time.Now()}
	c.turns.now = k.now
	pass := func() {
		noticeWalk(c, func() { c.sweepSuccessorNotices(t.Context()); c.sweepPendingNotices(t.Context()) })
	}
	pass()
	st.getErr = nil
	st.failWaits = false
	k.add(10 * time.Second)
	st.failList = true
	pass()
	st.failList = false
	for range 5 {
		k.add(10 * time.Second)
		pass()
	}
	if st.lists != 2 || st.records != 2 || st.gets != 1 || st.waits != 1 || len(waitingNotices(t, db)) != 1 || !mustIncident(t, db, id).Successor.NoticePending() {
		t.Fatalf("lists %d/%d, reads %d/%d", st.lists, st.records, st.gets, st.waits)
	}
	if len(c.turns.retries.entries) != 4 {
		t.Fatal("a missed listing forgot the row checks")
	}
	k.add(10 * time.Second)
	pass()
	if n, _ := ch.counts(); n != 2 || len(waitingNotices(t, db)) != 0 || mustIncident(t, db, id).Successor.NoticePending() {
		t.Fatalf("after recovery got %d sends", n)
	}
}

func TestNoticeLogWaitBlocksLaterRowsUntilRestart(t *testing.T) {
	n, logged := logOnly(t)
	c, st, _ := overlapFixture(t, n)
	storeNotice(t, st, "first")
	storeNotice(t, st, "second")
	st.failDelete = true
	noticeWalk(c, func() { c.sweepPendingNotices(t.Context()) })
	st.failDelete = false
	noticeWalk(c, func() { c.sweepPendingNotices(t.Context()) })
	if len(logged()) != 1 || len(waitingNotices(t, st.Store)) != 2 {
		t.Fatal("failed delete must keep both rows waiting")
	}
	c = noticeController(st, n, nil)
	for range 2 {
		noticeWalk(c, func() { c.sweepPendingNotices(t.Context()) })
	}
	if len(logged()) != 3 || len(waitingNotices(t, st.Store)) != 0 {
		t.Fatal("restart must retry in order")
	}
}

func TestNoticeLogEndWaitIsPerOperation(t *testing.T) {
	n, logged := logOnly(t)
	c := noticeController(noticeStore(t), n, nil)
	inc := keptIncident(types.StateResolved, cloud.SuccessorRequested, "", "")
	k := &passClock{t: time.Now()}
	c.turns.now = k.now
	ends := 0
	send := func(op string) {
		noticeWalk(c, func() {
			err := c.sendOperationNotice(t.Context(), inc, notify.EventSuccessorKept, op, "machine", func(context.Context, string, string, string) error { ends++; return errNoticeRead })
			if err != nil && !errors.Is(err, errNoticeRead) {
				t.Fatal(err)
			}
		})
	}
	send("first")
	k.add(50 * time.Second)
	send("first")
	if ends != 1 || len(logged()) != 1 {
		t.Fatal("repeated the failed end too soon")
	}
	k.add(10 * time.Second)
	send("first")
	send("next")
	if ends != 3 || len(logged()) != 3 {
		t.Fatal("missed a due end or delayed a different operation")
	}
}

// A due row cannot use its reservation until its failed list succeeds.
// Both must make progress even when other failures use all the time.
func TestNoticeWaitingRowCannotStarveItsList(t *testing.T) {
	st := &noticeReads{overlapStore: &overlapStore{Store: noticeStore(t), failWaits: true}}
	openedWaiting(t, st.Store, "id")
	ch := &noticeChannel{}
	c := noticeController(st, ch, nil)
	k := &passClock{t: time.Now()}
	c.turns.now = k.now
	pass := func() {
		noticeWalk(c, func() { c.turns.retries.failed = passRetryBudget; c.sweepPendingNotices(t.Context()) })
	}
	pass()
	k.add(10 * time.Second)
	st.failWaits = false
	st.failList = true
	pass()
	st.failList = false
	k.add(time.Minute)
	pass()
	pass()
	if st.lists != 4 || ch.count() != 1 {
		t.Fatalf("lists %d, sends %d", st.lists, ch.count())
	}
}

// A channel accepted the notice, but its row still heads the queue.
// Do not even look for a successor until that row is gone.
func TestNoticeFailedDeleteStopsContinuation(t *testing.T) {
	ch := &noticeChannel{}
	c, ov, _ := overlapFixture(t, ch)
	st := &noticeReads{overlapStore: ov}
	c.store = st
	first := storeNotice(t, ov, "first")
	second := storeNotice(t, ov, "second")
	st.failDelete = true
	c.sweepPendingNotices(t.Context())
	rows := waitingNotices(t, st.Store)
	if ch.count() != 1 || len(st.lookups) != 0 || len(rows) != 2 || rows[0].ID != first.id || rows[1].ID != second.id {
		t.Fatalf("after failed delete: calls %d, lookups %v, waiting %v", ch.count(), st.lookups, rows)
	}

	st.failDelete = false
	c.pendingNotices.again(first.id)
	c.sweepPendingNotices(t.Context())
	if ch.count() != 3 || len(st.lookups) != 2 || len(waitingNotices(t, st.Store)) != 0 {
		t.Fatalf("after retry: calls %d, lookups %v", ch.count(), st.lookups)
	}
}

func TestSettledOperationNoticeWaitsForItsTurn(t *testing.T) {
	ctx := t.Context()
	c, st, ch, id := waitingSuccessorNotice(t, "a machine was left running", nil)
	if _, _, err := c.ResolveSettledCloudOperation(ctx, id, "bob", "removed the extra machine", 0, "settle"); err != nil {
		t.Fatal(err)
	}
	k := &passClock{t: time.Now()}
	c.turns.now = k.now
	sweep := func() { c.sweepSuccessorNotices(ctx) }
	c.store = successorLogWriteFailure{st}
	noticeWalk(c, sweep)
	c.store = st
	k.add(50 * time.Second)
	noticeWalk(c, sweep)
	if !mustIncident(t, st, id).Successor.NoticePending() {
		t.Fatal("retried the failed drop before its turn")
	}
	k.add(10 * time.Second)
	noticeWalk(c, sweep)
	got := mustIncident(t, st, id).Successor.NoticeState
	if n, _ := ch.counts(); n != 0 || got != types.SuccessorNoticeDropped {
		t.Fatalf("after the retry: %d notices, state %q", n, got)
	}
}
