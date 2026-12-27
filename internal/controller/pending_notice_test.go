// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/store"
	storesqlite "github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// noticeChannel is a channel that refuses every notice while refusing is set,
// and otherwise records the kind, incident and incident state of each notice
// it accepts, in order. While hold is open
// each send waits for it to close.
type noticeChannel struct {
	mu       sync.Mutex
	refusing bool
	hold     chan struct{}
	calls    int
	accepted []string
}

func (r *noticeChannel) Notify(_ context.Context, ev notify.NotifyEvent) error {
	r.mu.Lock()
	r.calls++
	hold := r.hold
	r.mu.Unlock()
	if hold != nil {
		<-hold
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.refusing {
		return errors.New("slack is down")
	}
	r.accepted = append(r.accepted, string(ev.Kind)+" "+ev.Incident.ID+" "+string(ev.Incident.State))
	return nil
}

func (r *noticeChannel) RequestApproval(context.Context, *types.Incident, string) error {
	return errors.New("not used")
}

func (r *noticeChannel) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

func (r *noticeChannel) got() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.accepted...)
}

// shippedNoticeNotifier builds the notifier as cmd/kubeneuron-controller
// does: the log sink and one channel behind its own delivery queue.
func shippedNoticeNotifier(t *testing.T, channel *noticeChannel) (notify.Notifier, *notify.Drops) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	drops := notify.NewDrops()
	async := notify.NewAsync(channel, quiet)
	async.Channel = "slack"
	async.Drops = drops
	async.Start(ctx)
	return notify.Multi{&notify.Log{Logger: quiet}, async}, drops
}

// waitFor polls cond for up to 40 s: the queue gives up on a notice after
// four tries with 1, 4 and 16 s between them.
func waitNotice(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(40 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func noticeStore(t *testing.T) *storesqlite.Store {
	t.Helper()
	st, err := storesqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func noticeController(st store.Store, n notify.Notifier, log *slog.Logger) *Controller {
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return New(st, nil, nil, nil, nil, nil, nil, n, log)
}

// openedWaiting stores an incident that needs a person and the notice of its
// opening, as ingest leaves them when no channel has accepted that notice.
func openedWaiting(t *testing.T, st *storesqlite.Store, id string) {
	t.Helper()
	openedWaitingOn(t, st, id, "node-a")
}

func openedWaitingOn(t *testing.T, st *storesqlite.Store, id, node string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	inc := &types.Incident{
		ID: id, Target: types.Target{Node: node}, Class: types.ClassECCDBE,
		State: types.StateNeedsHuman, OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
	}
	if err := st.WithTx(ctx, func(tx store.Tx) error {
		if err := tx.CreateIncident(ctx, inc); err != nil {
			return err
		}
		_, err := tx.AddPendingNotice(ctx, &store.PendingNotice{
			Kind: string(notify.EventOpened), IncidentID: id, Node: node, State: types.StateOpen,
			DedupKey: id + "/opened", Message: "incident opened",
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func waitingNotices(t *testing.T, st *storesqlite.Store) []*store.PendingNotice {
	t.Helper()
	got, err := st.ListPendingNotices(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// makeDue lets the next pass send every waiting notice again, as if its
// pause had passed.
func makeDue(c *Controller) {
	c.pendingNotices.mu.Lock()
	defer c.pendingNotices.mu.Unlock()
	for _, s := range c.pendingNotices.slots {
		s.at = time.Time{}
	}
}

// A notice the delivery queue gave up on stays stored. The leader sends it
// again once its pause has passed, and a controller that starts on the same
// store sends it on its first pass. An incident's later notice waits behind
// it, so a channel gets opened before resolved.
func TestStoredNoticeIsSentAgainAfterTheQueueGivesUp(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for the delivery queue's retries")
	}
	ctx := context.Background()
	st := noticeStore(t)
	refusing := &noticeChannel{refusing: true}
	notifier, drops := shippedNoticeNotifier(t, refusing)
	c := noticeController(st, notifier, nil)

	openedWaiting(t, st, "inc-1")
	if err := c.ResolveIncident(ctx, "inc-1", "alice", "card reseated"); err != nil {
		t.Fatal(err)
	}
	if refusing.count() != 0 {
		t.Fatalf("the resolved notice was sent while the opened one waits: %d sends", refusing.count())
	}
	if got := waitingNotices(t, st); len(got) != 2 || got[0].Kind != "opened" || got[1].Kind != "resolved" {
		t.Fatalf("waiting = %+v, want opened then resolved", got)
	}

	c.sweepPendingNotices(ctx)
	waitNotice(t, "the dead letter", func() bool { return drops.Summary().DeadLetter.Count == 1 })
	if got := waitingNotices(t, st); len(got) != 2 {
		t.Fatalf("waiting after the dead letter = %d, want both", len(got))
	}
	sent := refusing.count()
	c.sweepPendingNotices(ctx)
	time.Sleep(200 * time.Millisecond)
	if refusing.count() != sent {
		t.Fatal("a notice was sent again before its pause passed")
	}
	makeDue(c)
	c.sweepPendingNotices(ctx)
	waitNotice(t, "the notice sent again", func() bool { return refusing.count() > sent })

	// A controller that starts on the same store, with the channel back.
	accepting := &noticeChannel{}
	again, _ := shippedNoticeNotifier(t, accepting)
	restarted := noticeController(st, again, nil)
	restarted.sweepPendingNotices(ctx)
	waitNotice(t, "both notices sent", func() bool { return len(waitingNotices(t, st)) == 0 })
	// The opened notice shows the state it was written in, not RESOLVED.
	if got := accepting.got(); len(got) != 2 || got[0] != "opened inc-1 OPEN" || got[1] != "resolved inc-1 RESOLVED" {
		t.Fatalf("channel got %q, want opened (OPEN) then resolved", got)
	}
}

// A retry can fall due while the first copy is queued or in flight. A busy
// channel keeps just that copy, without preventing another channel's retry.
func TestNoticeStillAtWorker(t *testing.T) {
	for _, name := range []string{"active", "queued", "second channel", "successor"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				st := noticeStore(t)
				log := slog.New(slog.NewTextHandler(io.Discard, nil))
				slow := &noticeChannel{hold: make(chan struct{})}
				a := notify.NewAsync(slow, log)
				a.Channel = "slack"
				a.Start(ctx)
				channels := notify.Multi{a}
				blocker := notify.NotifyEvent{Incident: &types.Incident{ID: "other"}}
				want := 1
				if name != "active" {
					_ = a.Notify(ctx, blocker)
					want++
				}
				fast := &noticeChannel{}
				b := notify.NewAsync(fast, log)
				if name == "second channel" {
					b.Channel = "webhook"
					// Full for events on the first sweep, ready for the retry.
					for range 192 {
						_ = b.Notify(ctx, blocker)
					}
					channels = append(channels, b)
				}
				c := noticeController(st, channels, log)
				sweep := c.sweepPendingNotices
				if name == "successor" {
					inc := keptIncident(types.StateResolved, cloud.SuccessorRequested, "", "")
					now := time.Now()
					inc.Successor.Outcome, inc.Successor.EndedAt = types.SuccessorHandedOver, &now
					inc.Successor.Notice, inc.Successor.NoticeState = "the notice", types.SuccessorNoticePending
					if err := st.CreateIncident(ctx, inc); err != nil {
						t.Fatal(err)
					}
					sweep = c.sweepSuccessorNotices
				} else {
					openedWaiting(t, st, "inc-2")
				}
				sweep(ctx)
				synctest.Wait()
				if slow.count() != 1 {
					t.Fatalf("before retry: %d calls", slow.count())
				}
				if name == "second channel" {
					b.Start(ctx)
					synctest.Wait()
				}
				time.Sleep(3 * time.Minute) // beyond the jittered first pause
				sweep(ctx)
				synctest.Wait()
				if name == "second channel" && fast.count() != 193 {
					t.Errorf("second channel got %d calls, want 192 fillers and one notice", fast.count())
				}
				close(slow.hold)
				synctest.Wait()
				if slow.count() != want || len(slow.got()) != want {
					t.Errorf("slow channel got %v, want %d total calls", slow.got(), want)
				}
				if name == "successor" {
					if got := mustIncident(t, st, "inc-7").Successor.NoticeState; got != types.SuccessorNoticeSent {
						t.Fatalf("successor notice %s", got)
					}
				} else if len(waitingNotices(t, st)) != 0 {
					t.Fatal("accepted notice still waits")
				}
			})
		})
	}
}

// With the log as the only channel there is nothing to wait for: the notice
// is deleted once logged.
func TestStoredNoticeWithOnlyTheLogIsDeletedAtOnce(t *testing.T) {
	ctx := context.Background()
	st := noticeStore(t)
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	c := noticeController(st, &notify.Log{Logger: log}, log)

	openedWaiting(t, st, "inc-3")
	c.sweepPendingNotices(ctx)
	if err := c.ResolveIncident(ctx, "inc-3", "alice", "card reseated"); err != nil {
		t.Fatal(err)
	}
	if got := waitingNotices(t, st); len(got) != 0 {
		t.Fatalf("waiting = %+v, want none", got)
	}
	if out := buf.String(); strings.Index(out, "incident opened") > strings.Index(out, "manually resolved") ||
		!strings.Contains(out, "incident opened") {
		t.Fatalf("log does not have opened before resolved:\n%s", out)
	}
}

// A notice no channel accepted within the events retention window is
// dropped with one warning that names it.
func TestStoredNoticeOlderThanTheEventsWindowIsDropped(t *testing.T) {
	ctx := context.Background()
	st := noticeStore(t)
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	refusing := &noticeChannel{refusing: true}
	notifier, _ := shippedNoticeNotifier(t, refusing)
	c := noticeController(st, notifier, log)
	c.ConfigureStoreRetention(time.Hour, 0)

	if _, err := st.AddPendingNotice(ctx, &store.PendingNotice{
		Kind: "opened", IncidentID: "inc-4", Node: "node-a", State: types.StateOpen,
		DedupKey: "inc-4/opened", Message: "incident opened", CreatedAt: time.Now().Add(-c.StoreRetention(ctx).Events - time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	c.sweepPendingNotices(ctx)
	if got := waitingNotices(t, st); len(got) != 0 {
		t.Fatalf("waiting = %+v, want the old notice dropped", got)
	}
	if n := strings.Count(buf.String(), "dropped an incident notice"); n != 1 || !strings.Contains(buf.String(), "incident=inc-4") {
		t.Fatalf("warnings = %d, want one naming the incident:\n%s", n, buf.String())
	}
	if refusing.count() != 0 {
		t.Fatal("a dropped notice was sent")
	}
}

// A notice sent at once after its transition commits is in flight: a sweep
// that runs before the channel accepts it does not queue it a second time.
func TestStoredNoticeInFlightIsNotSweptAgain(t *testing.T) {
	ctx := context.Background()
	st := noticeStore(t)
	slow := &noticeChannel{hold: make(chan struct{})}
	notifier, _ := shippedNoticeNotifier(t, slow)
	c := noticeController(st, notifier, nil)

	now := time.Now().UTC()
	if err := st.CreateIncident(ctx, &types.Incident{
		ID: "inc-5", Target: types.Target{Node: "node-a"}, Class: types.ClassECCDBE,
		State: types.StateNeedsHuman, OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.ResolveIncident(ctx, "inc-5", "alice", "card reseated"); err != nil {
		t.Fatal(err)
	}
	waitNotice(t, "the send at once", func() bool { return slow.count() == 1 })
	if got := waitingNotices(t, st); len(got) != 1 {
		t.Fatalf("waiting while in flight = %d, want 1", len(got))
	}
	for range 3 {
		c.sweepPendingNotices(ctx)
	}
	close(slow.hold)
	waitNotice(t, "the row deleted", func() bool { return len(waitingNotices(t, st)) == 0 })
	time.Sleep(200 * time.Millisecond)
	if got := slow.got(); len(got) != 1 || got[0] != "resolved inc-5 RESOLVED" {
		t.Fatalf("channel got %q, want the resolved notice once", got)
	}
}

// With a channel that answers at once, an incident's later notice is not
// sent while an earlier one waits, neither at once nor by the sweep; once
// the channel accepts the earlier one, the later one follows. The sweep
// warns once, on the first send again.
func TestStoredNoticesOfAnIncidentGoOldestFirst(t *testing.T) {
	ctx := context.Background()
	st := noticeStore(t)
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	channel := &noticeChannel{refusing: true}
	c := noticeController(st, channel, log)

	openedWaiting(t, st, "inc-6")
	if err := c.ResolveIncident(ctx, "inc-6", "alice", "card reseated"); err != nil {
		t.Fatal(err)
	}
	if n := channel.count(); n != 0 {
		t.Fatalf("the resolved notice was sent while the opened one waits: %d sends", n)
	}
	for range 3 {
		c.sweepPendingNotices(ctx)
		makeDue(c)
	}
	if n := channel.count(); n != 3 {
		t.Fatalf("sends = %d, want the opened notice alone, three times", n)
	}
	if n := strings.Count(buf.String(), "incident notice not accepted by a notification channel yet"); n != 1 {
		t.Fatalf("resend warnings = %d, want 1:\n%s", n, buf.String())
	}

	channel.mu.Lock()
	channel.refusing = false
	channel.mu.Unlock()
	c.sweepPendingNotices(ctx)
	if got := channel.got(); len(got) != 2 || got[0] != "opened inc-6 OPEN" || got[1] != "resolved inc-6 RESOLVED" {
		t.Fatalf("channel got %q, want opened (OPEN) then resolved", got)
	}
	if got := waitingNotices(t, st); len(got) != 0 {
		t.Fatalf("waiting = %+v, want none", got)
	}
}

func TestWaitingNoticeAfterWorkerStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		st := noticeStore(t)
		openedWaiting(t, st, "inc-2")
		log := slog.New(slog.NewTextHandler(io.Discard, nil))
		ch := &noticeChannel{refusing: true}
		a := notify.NewAsync(ch, log)
		a.Channel = "slack"
		a.Start(ctx)
		c := noticeController(st, a, log)
		c.sweepPendingNotices(ctx)
		synctest.Wait()
		cancel() // During backoff after the first failed attempt.
		synctest.Wait()
		if ch.count() != 1 || len(waitingNotices(t, st)) != 1 {
			t.Fatalf("after cancellation: %d attempts, %d pending", ch.count(), len(waitingNotices(t, st)))
		}
		next := notify.NewAsync(ch, log)
		next.Channel = "slack"
		next.Start(t.Context())
		restarted := noticeController(st, next, log)
		restarted.sweepPendingNotices(t.Context())
		time.Sleep(time.Minute)
		synctest.Wait()
		if ch.count() != 5 || len(waitingNotices(t, st)) != 1 {
			t.Fatalf("after refusal: %d attempts, %d pending", ch.count(), len(waitingNotices(t, st)))
		}
		ch.refusing = false
		time.Sleep(2 * time.Minute)
		restarted.sweepPendingNotices(t.Context())
		synctest.Wait()
		if ch.count() != 6 || len(waitingNotices(t, st)) != 0 {
			t.Fatal("no delivery after recovery")
		}
	})
}

func TestDifferentNoticesAtSameTime(t *testing.T) {
	for _, name := range []string{"recovery", "standalone"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				st := noticeStore(t)
				openedWaiting(t, st, "inc-2")
				n := &noticeChannel{}
				c := noticeController(st, n, nil)
				inc := mustIncident(t, st, "inc-2")
				for index, reason := range []string{"first", "second"} {
					if name == "standalone" {
						inc.StepIndex = index
						for range 2 {
							notice := c.addNoticeAlone(ctx, inc, "step-note/"+actionID(inc), notify.NotifyEvent{Incident: inc, Kind: notify.EventActionTaken, Message: reason})
							if err := c.sendNotice(ctx, notice); err != nil {
								t.Fatal(err)
							}
						}
					} else if err := c.notifyAddFirstHold(ctx, inc, "replace", reason, reason); err != nil {
						t.Fatal(err)
					}
				}
				rows := waitingNotices(t, st)
				if len(rows) != 3 || rows[1].Message != "first" || rows[2].Message != "second" || n.count() != 0 {
					t.Fatalf("waiting rows %d, overtook opening notice %v", len(rows), n.got())
				}
			})
		})
	}
}

func TestRepeatedNoticeKeyWaitsForSweep(t *testing.T) {
	ctx := t.Context()
	st := noticeStore(t)
	openedWaiting(t, st, "inc-2")
	n := &noticeChannel{}
	c := noticeController(st, n, nil)
	inc := mustIncident(t, st, "inc-2")
	for range 2 {
		notice := &storedNotice{incidentID: inc.ID, to: inc.State, ev: notify.NotifyEvent{Kind: notify.EventNeedsHuman, Incident: inc, Message: "help"}}
		if err := st.WithTx(ctx, func(tx store.Tx) error {
			var err error
			notice.id, err = c.addNotice(ctx, tx, notice.row(inc))
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if err := c.sendNotice(ctx, notice); err != nil {
			t.Fatal(err)
		}
	}
	if n.count() != 0 || len(waitingNotices(t, st)) != 2 {
		t.Fatalf("before sweep: %v", n.got())
	}
	c.sweepPendingNotices(ctx)
	if got := n.got(); len(got) != 2 || got[0] != "opened inc-2 OPEN" || got[1] != "needs_human inc-2 NEEDS_HUMAN" || len(waitingNotices(t, st)) != 0 {
		t.Fatalf("after sweep: %v", got)
	}
}

type noticeInsertResult struct {
	*storesqlite.Store
	err error
}

func (s noticeInsertResult) AddPendingNotice(context.Context, *store.PendingNotice) (bool, error) {
	return false, s.err
}

func TestStandaloneNoticeInsertResult(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		older bool
		want  int
	}{{"conflict", nil, true, 0}, {"failure", errors.New("cannot save"), false, 1}, {"failure behind opening", errors.New("cannot save"), true, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			st := noticeStore(t)
			openedWaiting(t, st, "inc-2")
			inc := mustIncident(t, st, "inc-2")
			n := &noticeChannel{}
			if !tc.older {
				if err := st.DeletePendingNotice(t.Context(), waitingNotices(t, st)[0].ID); err != nil {
					t.Fatal(err)
				}
			}
			c := noticeController(noticeInsertResult{st, tc.err}, n, nil)
			notice := c.addNoticeAlone(t.Context(), inc, "step-note", notify.NotifyEvent{Incident: inc, Kind: notify.EventActionTaken})
			err := c.sendNotice(t.Context(), notice)
			if tc.older && tc.err != nil {
				if !errors.Is(err, tc.err) {
					t.Fatalf("insert error = %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if got := n.count(); got != tc.want {
				t.Fatalf("sends %d, want %d", got, tc.want)
			}
		})
	}
}

type failHoldAudit struct{ *storesqlite.Store }

func (s failHoldAudit) AppendAudit(ctx context.Context, e *types.AuditEntry) error {
	if e.Action == noticeRecorded {
		return errors.New("save failed")
	}
	return s.Store.AppendAudit(ctx, e)
}

func TestPendingHoldStillStored(t *testing.T) {
	ctx := t.Context()
	st := noticeStore(t)
	openedWaiting(t, st, "inc-2")
	n := &noticeChannel{}
	c := noticeController(failHoldAudit{st}, n, nil)
	inc := mustIncident(t, st, "inc-2")
	if err := c.notifyAddFirstHold(ctx, inc, "replace", "reason", "help"); err == nil {
		t.Fatal("missing error")
	}
	restarted := noticeController(st, n, nil)
	if err := restarted.notifyAddFirstHold(ctx, inc, "replace", "reason", "help"); err != nil {
		t.Fatal(err)
	}
	if n.count() != 0 || len(waitingNotices(t, st)) != 2 {
		t.Fatalf("before sweep: %v", n.got())
	}
	restarted.sweepPendingNotices(ctx)
	if got := n.got(); len(got) != 2 || got[0] != "opened inc-2 OPEN" || got[1] != "needs_human inc-2 NEEDS_HUMAN" || len(waitingNotices(t, st)) != 0 {
		t.Fatalf("after sweep: %v", got)
	}
}

func TestPendingHoldAlreadyDelivered(t *testing.T) {
	ctx := t.Context()
	st := noticeStore(t)
	openedWaiting(t, st, "inc-2")
	n := &noticeChannel{}
	c := noticeController(failHoldAudit{st}, n, nil)
	c.sweepPendingNotices(ctx)
	inc := mustIncident(t, st, "inc-2")
	if err := c.notifyAddFirstHold(ctx, inc, "replace", "reason", "help"); err == nil {
		t.Fatal("missing error")
	}
	if n.count() != 2 || len(waitingNotices(t, st)) != 0 {
		t.Fatalf("before retry: %v", n.got())
	}
	restarted := noticeController(st, n, nil)
	if err := restarted.notifyAddFirstHold(ctx, inc, "replace", "reason", "help"); err != nil {
		t.Fatal(err)
	}
	if n.count() != 2 || len(waitingNotices(t, st)) != 0 {
		t.Fatalf("after retry: %v", n.got())
	}
}

// An absent key is no proof of delivery. The notice could have expired,
// or a controller that used the time in the key may have stored it.
func TestPendingHoldWithoutMatchingKey(t *testing.T) {
	for _, why := range []string{"expired", "old key"} {
		t.Run(why, func(t *testing.T) {
			ctx := t.Context()
			st := noticeStore(t)
			openedWaiting(t, st, "inc-2")
			n := &noticeChannel{}
			c := noticeController(failHoldAudit{st}, n, nil)
			inc := mustIncident(t, st, "inc-2")
			if err := c.notifyAddFirstHold(ctx, inc, "replace", "reason", "help"); err == nil {
				t.Fatal("missing error")
			}
			restarted := noticeController(st, n, nil)
			switch why {
			case "expired":
				restarted.ConfigureStoreRetention(24*time.Hour, 0)
				if _, err := st.SQL.ExecContext(ctx, "UPDATE pending_notices SET created_at='2000-01-01T00:00:00Z'"); err != nil {
					t.Fatal(err)
				}
				restarted.sweepPendingNotices(ctx)
				if len(waitingNotices(t, st)) != 0 {
					t.Fatal("notices did not expire")
				}
			case "old key":
				if _, err := st.SQL.ExecContext(ctx, "UPDATE pending_notices SET dedup_key='inc-2/needs_human/recovery-hold/1722222222222222222' WHERE kind='needs_human'"); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				if err := restarted.notifyAddFirstHold(ctx, inc, "replace", "reason", "help"); err != nil {
					t.Fatal(err)
				}
			}
			rows, err := st.AuditEntries(ctx, inc.ID, "notified", "notice-recorded")
			if err != nil || len(rows) != 1 || rows[0].Action != "notice-recorded" || rows[0].Result != "help" || n.count() != 0 {
				t.Fatalf("audit=%v, err=%v, sends=%d", rows, err, n.count())
			}
			if why == "old key" {
				restarted.sweepPendingNotices(ctx)
				if got := n.got(); len(got) != 2 || got[0] != "opened inc-2 OPEN" || got[1] != "needs_human inc-2 NEEDS_HUMAN" {
					t.Fatalf("sweep: %v", got)
				}
			}
		})
	}
}
