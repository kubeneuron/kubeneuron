// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	storesqlite "github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// overlapStore puts what another sender does at one place of a send. Each
// hook runs once.
type overlapStore struct {
	*storesqlite.Store
	beforeOlder  func() // before a sender asks for an older notice
	afterList    func() // after a sweep has read the waiting notices
	afterWaits   func() // after a sender has read that its notice still waits
	afterRecords func() // after a sweep has read the incidents with a kept-successor notice
	failWaits    bool   // whether a notice still waits cannot be read
	afterGet     func() // after one incident has been read
	getErr       error  // the answer to a read of one incident
	failDelete   bool   // a sent notice cannot be deleted
}

func once(hook *func()) {
	if f := *hook; f != nil {
		*hook = nil
		f()
	}
}

func (s *overlapStore) OlderPendingNotice(ctx context.Context, incidentID string, id int64) (bool, error) {
	once(&s.beforeOlder)
	return s.Store.OlderPendingNotice(ctx, incidentID, id)
}

func (s *overlapStore) ListPendingNotices(ctx context.Context) ([]*store.PendingNotice, error) {
	list, err := s.Store.ListPendingNotices(ctx)
	once(&s.afterList)
	return list, err
}

func (s *overlapStore) ListIncidents(ctx context.Context, f store.IncidentFilter) ([]*types.Incident, error) {
	list, err := s.Store.ListIncidents(ctx, f)
	if f.SuccessorNotice {
		once(&s.afterRecords)
	}
	return list, err
}

func (s *overlapStore) PendingNoticeWaits(ctx context.Context, id int64) (bool, error) {
	if s.failWaits {
		return false, errors.New("the database is down")
	}
	waits, err := s.Store.PendingNoticeWaits(ctx, id)
	once(&s.afterWaits)
	return waits, err
}

func (s *overlapStore) GetIncident(ctx context.Context, id string) (*types.Incident, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	inc, err := s.Store.GetIncident(ctx, id)
	once(&s.afterGet)
	return inc, err
}

func (s *overlapStore) DeletePendingNotice(ctx context.Context, id int64) error {
	if s.failDelete {
		return errors.New("the database is down")
	}
	return s.Store.DeletePendingNotice(ctx, id)
}

// overlapFixture is a controller over an overlapStore that holds incident
// inc-1, waiting for a person, and the log the controller writes.
func overlapFixture(t *testing.T, n notify.Notifier) (*Controller, *overlapStore, *bytes.Buffer) {
	t.Helper()
	st := &overlapStore{Store: noticeStore(t)}
	var buf bytes.Buffer
	c := noticeController(st, n, slog.New(slog.NewTextHandler(&buf, nil)))
	now := time.Now().UTC()
	if err := st.CreateIncident(t.Context(), &types.Incident{
		ID: "inc-1", Target: types.Target{Node: "node-a"}, Class: types.ClassECCDBE,
		State: types.StateNeedsHuman, OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	return c, st, &buf
}

// storeNotice stores a notice of inc-1 and returns what its sender holds.
func storeNotice(t *testing.T, st *overlapStore, key string) *storedNotice {
	t.Helper()
	inc := mustIncident(t, st.Store, "inc-1")
	p := &store.PendingNotice{Kind: string(notify.EventActionTaken), IncidentID: inc.ID, Node: "node-a",
		State: inc.State, DedupKey: key, Message: "step done"}
	if _, err := st.AddPendingNotice(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	return &storedNotice{incidentID: inc.ID, id: p.ID, ev: waitingEvent(p, inc)}
}

// overlapNotifiers are a notifier with a channel and one with only the log,
// each with a count of the notices it got.
func overlapNotifiers(t *testing.T) map[string]func() (notify.Notifier, func() int) {
	return map[string]func() (notify.Notifier, func() int){
		"a channel": func() (notify.Notifier, func() int) {
			ch := &noticeChannel{}
			return ch, ch.count
		},
		"only the log": func() (notify.Notifier, func() int) {
			n, logged := logOnly(t)
			return n, func() int { return len(logged()) }
		},
	}
}

// A pass's sweep can send a notice between the commit that stores it and the
// send of the one that stored it. The notice is then not sent again.
func TestNoticeTheSweepSentIsNotSentByItsSender(t *testing.T) {
	for name, build := range overlapNotifiers(t) {
		t.Run(name, func(t *testing.T) {
			n, sends := build()
			c, st, _ := overlapFixture(t, n)
			swept := -1
			st.beforeOlder = func() {
				c.sweepPendingNotices(t.Context())
				swept = sends()
			}
			if err := c.ResolveIncident(t.Context(), "inc-1", "alice", "card reseated"); err != nil {
				t.Fatal(err)
			}
			c.sweepPendingNotices(t.Context())
			if swept != 1 || sends() != 1 {
				t.Fatalf("%d sends by the sweep, %d in all; want one and one", swept, sends())
			}
			if got := waitingNotices(t, st.Store); len(got) != 0 {
				t.Fatalf("waiting = %+v, want none", got)
			}
		})
	}
}

// The one that stored a notice can send it after a pass's sweep has read the
// waiting notices. The sweep does not send it again.
func TestNoticeItsSenderSentIsNotSentByTheSweep(t *testing.T) {
	for name, build := range overlapNotifiers(t) {
		t.Run(name, func(t *testing.T) {
			n, sends := build()
			c, st, _ := overlapFixture(t, n)
			stored := storeNotice(t, st, "k1")
			sent := -1
			st.afterList = func() {
				if err := c.sendNotice(t.Context(), stored); err != nil {
					t.Error(err)
				}
				sent = sends()
			}
			c.sweepPendingNotices(t.Context())
			if got := c.pendingNotices.known(); len(got) != 0 {
				t.Fatalf("sends recorded for %v; want none", got)
			}
			c.sweepPendingNotices(t.Context())
			if sent != 1 || sends() != 1 {
				t.Fatalf("%d sends by the sender, %d in all; want one and one", sent, sends())
			}
		})
	}
}

// The sweep can come while a sender is between the read of its notice's row
// and the send. The sender has recorded its send by then, so the sweep leaves
// the notice to it.
func TestNoticeBeingSentIsLeftToItsSender(t *testing.T) {
	for name, build := range overlapNotifiers(t) {
		t.Run(name, func(t *testing.T) {
			n, sends := build()
			c, st, _ := overlapFixture(t, n)
			swept := -1
			st.afterWaits = func() {
				c.sweepPendingNotices(t.Context())
				swept = sends()
			}
			if err := c.ResolveIncident(t.Context(), "inc-1", "alice", "card reseated"); err != nil {
				t.Fatal(err)
			}
			if swept != 0 || sends() != 1 {
				t.Fatalf("%d sends by the sweep, %d in all; want none and one", swept, sends())
			}
		})
	}
}

// contextChannel is a noticeChannel that sends nothing once ctx has ended.
type contextChannel struct{ *noticeChannel }

func (r contextChannel) Notify(ctx context.Context, ev notify.NotifyEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return r.noticeChannel.Notify(ctx, ev)
}

// A send that was recorded and did not reach the channel loses no notice: the
// notice stays stored, the same process sends it once the pause is over, and
// another process on the same store sends it on its first pass.
func TestNoticeOfASendThatDidNotFinishIsSentLater(t *testing.T) {
	for _, tc := range []struct {
		name string
		// send sends stored through c and ends before ch accepts it.
		send func(t *testing.T, c *Controller, st *overlapStore, ch *noticeChannel, stored *storedNotice)
	}{
		{"the sender stops after it recorded the send", func(t *testing.T, c *Controller, st *overlapStore, _ *noticeChannel, stored *storedNotice) {
			st.afterWaits = runtime.Goexit
			done := make(chan struct{})
			go func() {
				defer close(done)
				_ = c.sendNotice(t.Context(), stored)
				t.Error("the sender did not stop")
			}()
			<-done
		}},
		{"leadership is lost after the send was recorded", func(t *testing.T, c *Controller, st *overlapStore, _ *noticeChannel, stored *storedNotice) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			st.afterWaits = cancel
			if err := c.sendNotice(ctx, stored); !errors.Is(err, context.Canceled) {
				t.Errorf("send = %v, want it canceled", err)
			}
		}},
		{"the channel refuses the send", func(t *testing.T, c *Controller, _ *overlapStore, ch *noticeChannel, stored *storedNotice) {
			ch.refusing = true
			if err := c.sendNotice(t.Context(), stored); err == nil {
				t.Error("the channel accepted the send")
			}
			ch.refusing, ch.calls = false, 0
		}},
	} {
		for _, later := range []string{"the same process", "another process"} {
			t.Run(tc.name+", "+later, func(t *testing.T) {
				ch := &noticeChannel{}
				c, st, _ := overlapFixture(t, contextChannel{ch})
				stored := storeNotice(t, st, "k1")
				tc.send(t, c, st, ch, stored)
				c.sweepPendingNotices(t.Context())
				if got := waitingNotices(t, st.Store); ch.count() != 0 || len(got) != 1 {
					t.Fatalf("%d sends before the pause is over, waiting %+v; want none and the notice", ch.count(), got)
				}
				if later == "another process" {
					c = noticeController(st, contextChannel{ch}, nil)
				} else {
					// The first pause is 2 min, give or take a tenth.
					passTime(c, 3*time.Minute)
				}
				c.sweepPendingNotices(t.Context())
				c.sweepPendingNotices(t.Context())
				if got := waitingNotices(t, st.Store); ch.count() != 1 || len(got) != 0 {
					t.Fatalf("%d sends, waiting %+v; want one and none", ch.count(), got)
				}
			})
		}
	}
}

// passTime moves every recorded send of c back by d, as if d had passed.
func passTime(c *Controller, d time.Duration) {
	c.pendingNotices.mu.Lock()
	defer c.pendingNotices.mu.Unlock()
	for _, s := range c.pendingNotices.slots {
		s.at = s.at.Add(-d)
	}
}

// A notice stored and sent after a sweep has read the waiting notices is not
// in the sweep's list. The sweep must not forget that send: the channel can
// still be trying it.
func TestSweepKeepsASendItDidNotList(t *testing.T) {
	ch := &noticeChannel{refusing: true}
	c, st, _ := overlapFixture(t, ch)
	st.afterList = func() { _ = c.sendNotice(t.Context(), storeNotice(t, st, "k1")) }
	c.sweepPendingNotices(t.Context())
	c.sweepPendingNotices(t.Context())
	if n := ch.count(); n != 1 {
		t.Fatalf("%d sends before the pause is over; want one", n)
	}
	if got := waitingNotices(t, st.Store); len(got) != 1 {
		t.Fatalf("waiting = %+v, want the notice", got)
	}
}

// A sweep forgets the send of a notice that is gone, such as one retention
// dropped, so the schedule does not grow.
func TestSweepForgetsTheSendOfANoticeThatIsGone(t *testing.T) {
	c, st, _ := overlapFixture(t, &noticeChannel{refusing: true})
	stored := storeNotice(t, st, "k1")
	c.sweepPendingNotices(t.Context())
	if n := len(c.pendingNotices.known()); n != 1 {
		t.Fatalf("%d sends recorded; want one", n)
	}
	if err := st.DeletePendingNotice(t.Context(), stored.id); err != nil {
		t.Fatal(err)
	}
	c.sweepPendingNotices(t.Context())
	if got := c.pendingNotices.known(); len(got) != 0 {
		t.Fatalf("sends recorded for %v; want none", got)
	}
}

// A notice whose row cannot be read is not sent, stays stored, and goes out
// on the next pass that can read it, as a first send.
func TestNoticeThatCannotBeReadIsSentByTheNextPass(t *testing.T) {
	for name, build := range overlapNotifiers(t) {
		t.Run(name, func(t *testing.T) {
			n, sends := build()
			c, st, buf := overlapFixture(t, n)
			st.failWaits = true
			if err := c.ResolveIncident(t.Context(), "inc-1", "alice", "card reseated"); err != nil {
				t.Fatal(err)
			}
			if got := waitingNotices(t, st.Store); sends() != 0 || len(got) != 1 {
				t.Fatalf("%d sends, waiting %+v; want none sent and the notice waiting", sends(), got)
			}
			st.failWaits = false
			c.sweepPendingNotices(t.Context())
			if got := waitingNotices(t, st.Store); sends() != 1 || len(got) != 0 {
				t.Fatalf("%d sends, waiting %+v; want one and none", sends(), got)
			}
			if !strings.Contains(buf.String(), "could not read whether an incident notice still waits") ||
				strings.Contains(buf.String(), "not accepted by a notification channel yet") {
				t.Fatalf("want a line on the failed read and none on a refused send:\n%s", buf)
			}
		})
	}
}

// With no channel, a notice the log has but the store could not delete is
// logged again by the next pass, not after a pause.
func TestLoggedNoticeThatCannotBeDeletedIsLoggedByTheNextPass(t *testing.T) {
	n, logged := logOnly(t)
	c, st, _ := overlapFixture(t, n)
	storeNotice(t, st, "k1")
	st.failDelete = true
	c.sweepPendingNotices(t.Context())
	st.failDelete = false
	c.sweepPendingNotices(t.Context())
	c.sweepPendingNotices(t.Context())
	if got := logged(); len(got) != 2 {
		t.Fatalf("logged %+v; want the notice twice", got)
	}
}

// A channel can accept an earlier send of a kept-successor notice after the
// pass has read the incident. The pass does not send that notice again; the
// others on the record are sent.
func TestKeptSuccessorNoticeAcceptedAfterTheListIsNotSentAgain(t *testing.T) {
	const own, first, second = "a machine was left running", "check pool one", "check pool two"
	all := []types.EarlierNotice{{Operation: "op-a", Pool: "one", Notice: first}, {Operation: "op-b", Pool: "two", Notice: second}}
	for _, tc := range []struct {
		name  string
		taken string
		want  []string
	}{
		{"the operation's own", "op-1", []string{first, second}},
		{"an earlier operation's", "op-a", []string{second, own}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			c, st, ch, id := waitingSuccessorNotice(t, own, all)
			ov := &overlapStore{Store: st}
			c.store = ov
			var took error
			ov.afterRecords = func() {
				if tc.taken == "op-1" {
					took = c.endSuccessorNotice(ctx, id, tc.taken, types.SuccessorNoticeSent, "successor-notice-sent", "notifier")
				} else {
					took = c.endEarlierNotice(ctx, id, tc.taken, "successor-notice-sent", "notifier")
				}
			}
			c.sweepSuccessorNotices(ctx)
			if n := len(c.successorNotices.slots); n != 0 {
				t.Fatalf("%d sends recorded; want none", n)
			}
			c.sweepSuccessorNotices(ctx)
			if took != nil || ov.afterRecords != nil {
				t.Fatalf("the earlier send was not recorded: %v", took)
			}
			var got []string
			events, _ := ch.counts()
			for i := range events {
				got = append(got, ch.event(i).Message)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("sent %q; want %q", got, tc.want)
			}
			if s := mustIncident(t, st, id).Successor; s.NoticePending() || len(s.EarlierNotices) != 0 {
				t.Fatalf("still waiting: %+v", s)
			}
		})
	}
}

// The incident is read again only once the send is recorded: no other send
// can come between that read and this one.
func TestKeptSuccessorNoticeIsReadAgainOnceTheSendIsRecorded(t *testing.T) {
	c, st, ch, id := waitingSuccessorNotice(t, "a machine was left running", nil)
	ov := &overlapStore{Store: st}
	c.store = ov
	operation := mustIncident(t, st, id).Successor.Operation
	recorded := false
	ov.afterGet = func() {
		due, _ := c.successorNotices.due(id, operation, time.Now())
		recorded = !due
	}
	c.sweepSuccessorNotices(t.Context())
	if n, _ := ch.counts(); n != 1 || !recorded {
		t.Fatalf("%d sends, recorded before the read: %v; want one, recorded", n, recorded)
	}
}

// Retention can delete an ended incident after the pass has read it: its
// notice is not sent, and no send stays recorded.
func TestKeptSuccessorNoticeOfADeletedIncidentIsNotSent(t *testing.T) {
	c, st, ch, _ := waitingSuccessorNotice(t, "a machine was left running", nil)
	var buf bytes.Buffer
	c.log = slog.New(slog.NewTextHandler(&buf, nil))
	c.store = &overlapStore{Store: st, getErr: store.ErrNotFound}
	c.sweepSuccessorNotices(t.Context())
	if ev, _ := ch.counts(); ev != 0 || len(c.successorNotices.slots) != 0 || buf.Len() != 0 {
		t.Fatalf("%d sends, %d recorded; want none and no log line:\n%s", ev, len(c.successorNotices.slots), buf.String())
	}
}

// A kept-successor notice whose incident cannot be read is not sent, stays
// on the record, and goes out on the next pass, as a first send.
func TestKeptSuccessorNoticeThatCannotBeReadIsSentByTheNextPass(t *testing.T) {
	ctx := t.Context()
	c, st, ch, id := waitingSuccessorNotice(t, "a machine was left running", nil)
	var buf bytes.Buffer
	c.log = slog.New(slog.NewTextHandler(&buf, nil))
	ov := &overlapStore{Store: st, getErr: errors.New("the database is down")}
	c.store = ov
	c.sweepSuccessorNotices(ctx)
	if n, _ := ch.counts(); n != 0 || !mustIncident(t, st, id).Successor.NoticePending() {
		t.Fatalf("%d sends; want none, and the notice still waiting", n)
	}
	if !strings.Contains(buf.String(), "read whether the notice still waits: the database is down") {
		t.Fatalf("want a line on the failed read:\n%s", buf.String())
	}
	for key, s := range c.successorNotices.slots {
		if s.attempt != 0 {
			t.Fatalf("%v: %d sends recorded; want none", key, s.attempt)
		}
	}
	ov.getErr = nil
	c.sweepSuccessorNotices(ctx)
	c.sweepSuccessorNotices(ctx)
	if n, _ := ch.counts(); n != 1 || mustIncident(t, st, id).Successor.NoticePending() {
		t.Fatalf("%d sends; want one, and the notice recorded as sent", n)
	}
}

// waitingSuccessorNotice stores an ended incident whose kept-successor notice
// waits, with those of earlier operations, and returns the channel that would
// get them.
func waitingSuccessorNotice(t *testing.T, notice string, earlier []types.EarlierNotice) (*Controller, *storesqlite.Store, *recordingNotifier, string) {
	t.Helper()
	c, st, ch := successorFixture(t, recoverymode.Automatic, newSuccessorPlatform(), "")
	inc := keptIncident(types.StateResolved, cloud.SuccessorRequested, "", "")
	inc.Successor.Outcome = types.SuccessorHandedOver
	inc.Successor.NoticeState = types.SuccessorNoticePending
	inc.Successor.Notice = notice
	inc.Successor.EarlierNotices = earlier
	if err := st.CreateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
	return c, st, ch, inc.ID
}
