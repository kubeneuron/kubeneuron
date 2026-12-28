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
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func queueTo(n notify.Notifier, name string, drops *notify.Drops) *notify.Async {
	a := notify.NewAsync(n, slog.New(slog.DiscardHandler))
	a.Channel, a.Drops = name, drops
	return a
}

// sweepFor runs sweep every 10 seconds, as the leader's passes do.
func sweepFor(ctx context.Context, d time.Duration, sweep func(context.Context)) {
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(10 * time.Second) {
		sweep(ctx)
	}
}

// With more waiting notices than the queue takes and a channel that refuses
// them, every notice gets its turn, none is counted as lost, and a controller
// that starts on the same store once the channel is back delivers all of them.
func TestWaitingNoticesTakeTurnsInAFullQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		st := noticeStore(t)
		for i := range 200 {
			openedWaitingOn(t, st, fmt.Sprintf("inc-%03d", i), fmt.Sprintf("node-%d", i))
		}
		tried := map[string]int{}
		refusing := noticeFunc(func(ev notify.NotifyEvent) error { tried[ev.Incident.ID]++; return errors.New("down") })
		drops := notify.NewDrops()
		a := queueTo(refusing, "slack", drops)
		a.Start(ctx)
		c := noticeController(st, notify.Multi{a}, nil)
		sweepFor(ctx, 2*time.Hour, c.sweepPendingNotices)
		cancel()
		synctest.Wait()
		if len(tried) != 200 {
			t.Errorf("%d of 200 notices were tried", len(tried))
		}
		total := 0
		for _, n := range tried {
			total += n
		}
		// One worker makes four attempts per 21 seconds.
		if limit := 4 * (int(2*time.Hour/(21*time.Second)) + 1); total > limit {
			t.Errorf("%d attempts, want at most %d", total, limit)
		}
		if got := drops.Summary().QueueFull.Count; got != 0 || len(waitingNotices(t, st)) != 200 {
			t.Fatalf("lost %d, still waiting %d, want 0 and 200", got, len(waitingNotices(t, st)))
		}

		next, stop := context.WithCancel(t.Context())
		defer stop()
		back := &noticeChannel{}
		b := queueTo(back, "slack", drops)
		b.Start(next)
		restarted := noticeController(st, notify.Multi{b}, nil)
		sweepFor(next, 50*time.Second, restarted.sweepPendingNotices)
		if got := waitingNotices(t, st); len(got) != 0 || back.count() != 200 {
			t.Fatalf("after the recovery %d wait, %d sent, want 0 and 200", len(got), back.count())
		}
	})
}

// The notices of operations take turns too.
func TestOperationNoticesTakeTurnsInAFullQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		st := noticeStore(t)
		for i := range 200 {
			inc := keptIncident(types.StateResolved, "", "", "")
			inc.ID, inc.Target.Node = fmt.Sprintf("inc-%03d", i), fmt.Sprintf("node-%d", i)
			inc.Successor.Operation = fmt.Sprintf("op-%d", i)
			now := time.Now()
			inc.Successor.Outcome, inc.Successor.EndedAt = types.SuccessorHandedOver, &now
			inc.Successor.Notice, inc.Successor.NoticeState = "the notice", types.SuccessorNoticePending
			if err := st.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
		}
		tried := map[string]bool{}
		drops := notify.NewDrops()
		a := queueTo(noticeFunc(func(ev notify.NotifyEvent) error { tried[ev.Incident.ID] = true; return errors.New("down") }), "slack", drops)
		a.Start(ctx)
		c := noticeController(st, notify.Multi{a}, nil)
		sweepFor(ctx, 2*time.Hour, c.sweepSuccessorNotices)
		cancel()
		synctest.Wait()
		if got := drops.Summary().QueueFull.Count; len(tried) != 200 || got != 0 {
			t.Fatalf("%d of 200 notices were tried, %d lost", len(tried), got)
		}
	})
}

// Two notices of one incident have one turn, the earlier one first: with room
// for one, the later goes only while the earlier waits out its pause.
func TestNoticesOfOneIncidentKeepTheirOrderInAFullQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := noticeStore(t)
		inc := keptIncident(types.StateResolved, "", "", "")
		ended := time.Now()
		inc.Successor.Operation = "op-2"
		inc.Successor.Outcome, inc.Successor.EndedAt = types.SuccessorHandedOver, &ended
		inc.Successor.Notice, inc.Successor.NoticeState = "the later notice", types.SuccessorNoticePending
		inc.Successor.EarlierNotices = []types.EarlierNotice{{Operation: "op-1", Pool: inc.Successor.Pool, Notice: "the earlier notice"}}
		if err := st.CreateIncident(t.Context(), inc); err != nil {
			t.Fatal(err)
		}
		c := noticeController(st, nil, nil)
		// Which notice took the one place, when each pass comes after wait.
		var took []string
		pass := func(wait time.Duration) {
			ctx, cancel := context.WithCancel(t.Context())
			tried := map[string]bool{}
			a := queueTo(noticeFunc(func(ev notify.NotifyEvent) error {
				if ev.Incident.ID == "filler" {
					return nil
				}
				if op := ev.Incident.Successor.Operation; !tried[op] {
					tried[op] = true
					took = append(took, op)
				}
				return errors.New("down")
			}), "slack", notify.NewDrops())
			for i := range 63 {
				if taken, _ := notify.OfferNotice(ctx, a, notify.NotifyEvent{QueueKey: fmt.Sprint(i), Incident: &types.Incident{ID: "filler"}}); !taken {
					t.Fatal("filler refused")
				}
			}
			c.notifier = notify.Multi{a}
			c.sweepSuccessorNotices(ctx)
			a.Start(ctx)
			time.Sleep(wait)
			cancel()
			synctest.Wait()
		}
		pass(30 * time.Minute) // longer than any pause
		pass(30 * time.Minute)
		pass(30 * time.Minute)
		pass(time.Minute) // the earlier one's pause is still running
		pass(time.Minute)
		if want := []string{"op-1", "op-1", "op-1", "op-1", "op-2"}; !slices.Equal(took, want) {
			t.Fatalf("took %v, want %v", took, want)
		}
	})
}

// The two kinds of waiting notices, each swept alone.
func (c *Controller) sweepSuccessorNotices(ctx context.Context) {
	sendNoticeTurns(c.operationNoticeTurns(ctx))
}

func (c *Controller) sweepPendingNotices(ctx context.Context) {
	sendNoticeTurns(c.incidentNoticeTurns(ctx))
}

// More refused notices of one kind than there is room for do not keep the
// notices of the other kind out of the queue.
func TestBothKindsOfNoticesShareTheRoom(t *testing.T) {
	for _, many := range []string{"operation", "incident"} {
		t.Run(many+" notices fill the room", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				st := noticeStore(t)
				operations, incidents := 150, 3
				if many == "incident" {
					operations, incidents = 3, 150
				}
				addOperations := func() {
					for i := range operations {
						inc := keptIncident(types.StateResolved, "", "", "")
						inc.ID, inc.Target.Node = fmt.Sprintf("operation-%03d", i), fmt.Sprintf("op-node-%d", i)
						inc.Successor.Operation = fmt.Sprintf("op-%d", i)
						now := time.Now()
						inc.Successor.Outcome, inc.Successor.EndedAt = types.SuccessorHandedOver, &now
						inc.Successor.Notice, inc.Successor.NoticeState = "the notice", types.SuccessorNoticePending
						if err := st.CreateIncident(ctx, inc); err != nil {
							t.Fatal(err)
						}
					}
				}
				addIncidents := func() {
					for i := range incidents {
						openedWaitingOn(t, st, fmt.Sprintf("incident-%03d", i), fmt.Sprintf("node-%d", i))
					}
				}
				if many == "operation" {
					addOperations()
					time.Sleep(time.Minute)
					addIncidents()
				} else {
					addIncidents()
					time.Sleep(time.Minute)
					addOperations()
				}
				tried := map[string]bool{}
				drops := notify.NewDrops()
				a := queueTo(noticeFunc(func(ev notify.NotifyEvent) error { tried[ev.Incident.ID] = true; return errors.New("down") }), "slack", drops)
				a.Start(ctx)
				c := noticeController(st, notify.Multi{a}, nil)
				sweepFor(ctx, 2*time.Hour, c.sweepNotices)
				cancel()
				synctest.Wait()
				if got := drops.Summary().QueueFull.Count; len(tried) != 153 || got != 0 {
					t.Fatalf("%d of 153 notices were tried, %d lost", len(tried), got)
				}
			})
		})
	}
}

// One pass offers the notice stored first, whichever kind it is.
func TestOldestNoticeOfBothKindsGoesFirst(t *testing.T) {
	for _, operationFirst := range []bool{true, false} {
		st := noticeStore(t)
		inc := keptIncident(types.StateResolved, "", "", "")
		inc.ID = "operation"
		at := time.Now().Add(time.Hour)
		if operationFirst {
			at = time.Now().Add(-time.Hour)
		}
		inc.Successor.Outcome, inc.Successor.EndedAt = types.SuccessorHandedOver, &at
		inc.Successor.Notice, inc.Successor.NoticeState = "the notice", types.SuccessorNoticePending
		if err := st.CreateIncident(t.Context(), inc); err != nil {
			t.Fatal(err)
		}
		openedWaitingOn(t, st, "incident", "node-2")
		var order []string
		c := noticeController(st, notify.Multi{namedNoticeFunc{noticeFunc(func(ev notify.NotifyEvent) error {
			order = append(order, ev.Incident.ID)
			return nil
		})}}, nil)
		c.sweepNotices(t.Context())
		want := []string{"incident", "operation"}
		if operationFirst {
			want = []string{"operation", "incident"}
		}
		if !slices.Equal(order, want) {
			t.Fatalf("order %v, want %v", order, want)
		}
	}
}

type noticeFunc func(notify.NotifyEvent) error

func (f noticeFunc) Notify(_ context.Context, ev notify.NotifyEvent) error { return f(ev) }

func (f noticeFunc) RequestApproval(context.Context, *types.Incident, string) error { return nil }

type namedNoticeFunc struct{ noticeFunc }

func (namedNoticeFunc) ChannelName() string { return "slack" }

// A notice without room keeps its schedule, and is neither read nor counted.
func TestNoticeWithoutRoomKeepsItsSchedule(t *testing.T) {
	ctx := context.Background()
	st := noticeStore(t)
	openedWaiting(t, st, "inc-1")
	drops := notify.NewDrops()
	a := queueTo(&noticeChannel{}, "slack", drops) // not started
	for i := range 64 {
		if taken, _ := notify.OfferNotice(ctx, a, notify.NotifyEvent{QueueKey: fmt.Sprint(i), Incident: &types.Incident{ID: "filler"}}); !taken {
			t.Fatal("filler refused")
		}
	}
	c := noticeController(st, notify.Multi{a}, nil)
	for range 3 {
		c.sweepPendingNotices(ctx)
	}
	if n := len(c.pendingNotices.slots); n != 0 {
		t.Fatalf("%d notices scheduled without an offer", n)
	}
	inc := keptIncident(types.StateResolved, "", "", "")
	now := time.Now()
	inc.Successor.Outcome, inc.Successor.EndedAt = types.SuccessorHandedOver, &now
	inc.Successor.Notice, inc.Successor.NoticeState = "the notice", types.SuccessorNoticePending
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	c.sweepSuccessorNotices(ctx)
	if n := len(c.successorNotices.slots); n != 0 {
		t.Fatalf("%d operation notices scheduled without an offer", n)
	}
	if got := drops.Summary().QueueFull.Count; got != 0 {
		t.Fatalf("counted %d losses", got)
	}
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	a.Start(run)
	waitNotice(t, "both notices sent", func() bool {
		c.sweepPendingNotices(ctx)
		c.sweepSuccessorNotices(ctx)
		return len(waitingNotices(t, st)) == 0 && mustIncident(t, st, inc.ID).Successor.NoticeState == types.SuccessorNoticeSent
	})
}

func fillQueue(t *testing.T, a *notify.Async, from int) {
	t.Helper()
	for i := range 256 {
		_ = a.RequestApproval(context.Background(), &types.Incident{ID: fmt.Sprintf("filler-%d-%d", from, i)}, "x")
	}
	if !notify.ApprovalQueuesFull(a)[a.ChannelName()] {
		t.Fatal("the queue is not full")
	}
}

// requestChannel records the incident of each approval request it accepts.
type requestChannel struct{ got chan string }

func (r *requestChannel) Notify(context.Context, notify.NotifyEvent) error { return nil }

func (r *requestChannel) RequestApproval(_ context.Context, inc *types.Incident, _ string) error {
	if !strings.HasPrefix(inc.ID, "filler-") {
		r.got <- inc.ID
	}
	return nil
}

// An approval request that found the queue full is shown as waiting to be
// sent, is offered again on the first pass with room, without waiting out the
// resend pause, and the hold ends with that, also after a restart.
func TestApprovalRequestRefusedByAFullQueueIsSentOnceThereIsRoom(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart %v", restart), func(t *testing.T) {
			drops := notify.NewDrops()
			sink := &requestChannel{got: make(chan string, 8)}
			a := queueTo(sink, "slack", drops)
			fillQueue(t, a, 0)
			c, st, inc := redeliveryFixture(t, a)
			ctx := context.Background()
			lost := drops.Summary().QueueFull.Count
			for range 3 {
				c.reconcile(ctx)
			}
			if got := shownHold(t, st, inc.ID); got != approvalSendHold {
				t.Fatalf("hold %q", got)
			}
			if got := drops.Summary().QueueFull.Count; got != lost {
				t.Fatalf("%d more losses counted for passes without an offer", got-lost)
			}
			if restart {
				a = queueTo(sink, "slack", drops)
				c = redeliveryController(st, redeliveryEngine(t), logAnd(a))
				allowCloudApprovalFixture(c, inc)
			}
			run, cancel := context.WithCancel(ctx)
			defer cancel()
			a.Start(run)
			waitNotice(t, "room", func() bool { return !notify.ApprovalQueuesFull(a)["slack"] })
			resends := testutil.ToFloat64(metrics.ApprovalRequestRedeliveries)
			c.reconcile(ctx)
			if got := testutil.ToFloat64(metrics.ApprovalRequestRedeliveries) - resends; got != 1 {
				t.Fatalf("%v resends counted for the first send a queue took, want 1", got)
			}
			select {
			case id := <-sink.got:
				if id != inc.ID {
					t.Fatalf("sent %s", id)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the request was not sent on the first pass with room")
			}
			if got := shownHold(t, st, inc.ID); got != "" {
				t.Fatalf("hold still shown: %q", got)
			}
			waitNotice(t, "the acceptance recorded", func() bool { return accepted(t, st, inc.ID, "slack") })
			c.reconcile(ctx)
			c.reconcile(ctx)
			if n := auditCount(t, st, inc.ID, approvalQueuedAction); n != 1 || len(sink.got) != 0 {
				t.Fatalf("%d rows end the hold and %d more sends, want 1 and 0", n, len(sink.got))
			}
		})
	}
}

// One full channel beside one that took the request: no hold is shown, the
// full one gets it once there is room, and the other is not sent it again.
func TestApprovalRequestRefusedByOneChannelOnly(t *testing.T) {
	sink := &requestChannel{got: make(chan string, 8)}
	a := queueTo(sink, "slack", notify.NewDrops())
	fillQueue(t, a, 0)
	other := &channel{name: "webhook", down: true}
	c, st, inc := redeliveryFixture(t, a, other)
	ctx := context.Background()
	c.reconcile(ctx)
	if got := shownHold(t, st, inc.ID); got != "" {
		t.Fatalf("hold %q with a channel that was sent the request", got)
	}
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	a.Start(run)
	waitNotice(t, "room", func() bool { return !notify.ApprovalQueuesFull(a)["slack"] })
	c.reconcile(ctx)
	select {
	case <-sink.got:
	case <-time.After(10 * time.Second):
		t.Fatal("not sent once there was room")
	}
	if got := other.sent(); len(got) != 1 {
		t.Fatalf("the other channel was sent %d requests before its pause passed", len(got))
	}
}

// A send that could not be built stays due for the channels it was meant for,
// and changes neither the count of resends nor the others' pause.
func TestApprovalSendThatCouldNotBeBuiltIsRestored(t *testing.T) {
	var r approvalRedelivery
	now := time.Now()
	deadline, want := now.Add(time.Hour), []string{"slack", "webhook"}
	r.sent("inc", 1, deadline, now)
	r.queueFull("inc", 1)("slack")
	full := map[string]bool{"slack": true}
	if skip, _ := r.due("inc", 1, deadline, now, want, nil, full); skip != nil {
		t.Fatalf("offered while full: %v", skip)
	}
	for range 2 {
		skip, attempt := r.due("inc", 1, deadline, now, want, nil, nil)
		if skip == nil || skip["slack"] || !skip["webhook"] || attempt != 0 {
			t.Fatalf("skip %v, resend %d, want slack only and no resend counted", skip, attempt)
		}
		r.again("inc", 1)
	}
	// The other channel's resend is due while slack is still full.
	later := now.Add(10 * time.Minute)
	skip, attempt := r.due("inc", 1, deadline, later, want, nil, full)
	if skip == nil || !skip["slack"] || skip["webhook"] || attempt != 1 {
		t.Fatalf("skip %v, resend %d, want webhook only as resend 1", skip, attempt)
	}
	// It could not be built: due again at once, as the same resend.
	r.again("inc", 1)
	if skip, attempt = r.due("inc", 1, deadline, later, want, nil, full); skip == nil || attempt != 1 {
		t.Fatalf("skip %v, resend %d after a resend that was not built, want resend 1 again", skip, attempt)
	}
	if taken, allFull, _ := r.queued("inc", 1, want); taken || allFull {
		t.Fatalf("taken %v, all full %v for a request one channel was not offered", taken, allFull)
	}
	r.took("inc", 1)("webhook")
	if taken, _, _ := r.queued("inc", 1, want); !taken {
		t.Fatal("not queued although one channel took it")
	}

	// One channel refused it and the other was not offered it: no queue has
	// it, and not because each was full.
	var one approvalRedelivery
	one.sent("inc", 1, deadline, now)
	one.queueFull("inc", 1)("slack")
	if taken, allFull, _ := one.queued("inc", 1, want); taken || allFull {
		t.Fatalf("taken %v, all full %v, want neither", taken, allFull)
	}
	// A channel that took it once and refused the repeat does not have it.
	one.took("inc", 1)("webhook")
	one.queueFull("inc", 1)("webhook")
	if taken, allFull, _ := one.queued("inc", 1, want); taken || !allFull {
		t.Fatalf("taken %v, all full %v after both refused", taken, allFull)
	}
}

// A channel whose queue is still full gets the request once there is room, also
// when another channel's resend went out in between; that counts no resend.
func TestApprovalRequestStaysUnsentWhileAnotherChannelIsResent(t *testing.T) {
	var r approvalRedelivery
	now := time.Now()
	deadline, later, want := now.Add(time.Hour), now.Add(10*time.Minute), []string{"slack", "webhook"}
	r.sent("inc", 1, deadline, now)
	r.queueFull("inc", 1)("slack")
	if skip, attempt := r.due("inc", 1, deadline, later, want, nil, map[string]bool{"slack": true}); skip == nil || !skip["slack"] || skip["webhook"] || attempt != 1 {
		t.Fatalf("skip %v, resend %d, want webhook only as resend 1", skip, attempt)
	}
	if skip, attempt := r.due("inc", 1, deadline, later, want, nil, nil); skip == nil || skip["slack"] || !skip["webhook"] || attempt != 1 {
		t.Fatalf("skip %v, resend %d, want slack only and no other resend counted", skip, attempt)
	}
}

// A channel that accepted the round has the request, although its queue
// refused a repeat of it.
func TestAcceptedApprovalRequestIsNotReadAsRefused(t *testing.T) {
	var r approvalRedelivery
	now := time.Now()
	r.sent("inc", 1, now.Add(time.Hour), now)
	r.queueFull("inc", 1)("slack")
	r.accept("inc", 1, "slack")
	if taken, allFull, _ := r.queued("inc", 1, []string{"slack"}); !taken || allFull {
		t.Fatalf("taken %v, all full %v for a request the channel accepted", taken, allFull)
	}
}

// What the park records: one full channel of two, and both full.
func TestApprovalQueuesAreRecordedAtThePark(t *testing.T) {
	for _, bothFull := range []bool{false, true} {
		a := queueTo(&requestChannel{}, "slack", notify.NewDrops())
		b := queueTo(&requestChannel{}, "webhook", notify.NewDrops())
		fillQueue(t, a, 0)
		if bothFull {
			fillQueue(t, b, 0)
		}
		c, _, inc := redeliveryFixture(t, a, b)
		if taken, allFull, _ := c.approvalRetry.queued(inc.ID, 1, notify.Channels(c.notifier)); taken == bothFull || allFull != bothFull {
			t.Fatalf("both full %v: taken %v, all full %v", bothFull, taken, allFull)
		}
	}
}

// A stopped queue takes nothing, so the hold is not ended by it.
func TestStoppedQueueDoesNotEndTheApprovalQueueHold(t *testing.T) {
	ctx := context.Background()
	a := queueTo(&requestChannel{got: make(chan string, 8)}, "slack", notify.NewDrops())
	fillQueue(t, a, 0)
	c, st, inc := redeliveryFixture(t, a)
	c.reconcile(ctx)
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	a.Start(stopped)
	waitNotice(t, "the queue stopped", func() bool { return !notify.ApprovalQueuesFull(a)["slack"] })
	c.reconcile(ctx)
	if got, n := shownHold(t, st, inc.ID), auditCount(t, st, inc.ID, approvalQueuedAction); got != approvalSendHold || n != 0 {
		t.Fatalf("hold %q and %d rows that end it after an offer to a stopped queue", got, n)
	}
}

// A queue had room but the request could not be read: no hold says that every
// queue was full.
func TestApprovalQueueHoldIsNotRecordedWhenAQueueHadRoom(t *testing.T) {
	ctx := context.Background()
	full := queueTo(&requestChannel{got: make(chan string, 8)}, "slack", notify.NewDrops())
	fillQueue(t, full, 0)
	c, st, inc := redeliveryFixture(t, full)
	c.notifier = logAnd(queueTo(&requestChannel{got: make(chan string, 8)}, "slack", notify.NewDrops()))
	c.store = &failingRequests{Store: st, down: true}
	c.reconcile(ctx)
	if got := shownHold(t, st, inc.ID); got != "" {
		t.Fatalf("hold %q although a queue had room", got)
	}
	c.notifier = logAnd(full)
	c.reconcile(ctx)
	if got := shownHold(t, st, inc.ID); got != approvalSendHold {
		t.Fatalf("hold %q once every queue was full again", got)
	}
}

// The request a queue took at the park ends such a hold on the next pass, not
// only when a resend is due.
func TestApprovalRequestQueuedAtTheParkEndsAnOldHold(t *testing.T) {
	ctx := context.Background()
	c, st, inc := redeliveryFixture(t, queueTo(&requestChannel{got: make(chan string, 8)}, "slack", notify.NewDrops()))
	if err := st.AppendAudit(ctx, &types.AuditEntry{IncidentID: inc.ID, Time: time.Now(), FromState: types.StateAwaitingApproval, ToState: types.StateAwaitingApproval, Actor: "system", Action: "recovery-held", Result: approvalSendHold}); err != nil {
		t.Fatal(err)
	}
	if got := shownHold(t, st, inc.ID); got != approvalSendHold {
		t.Fatalf("hold %q before the pass", got)
	}
	c.reconcile(ctx)
	if got, n := shownHold(t, st, inc.ID), auditCount(t, st, inc.ID, approvalQueuedAction); got != "" || n != 1 {
		t.Fatalf("hold %q and %d rows that end it", got, n)
	}
}

// A queue that took the request ends no hold of another kind.
func TestApprovalRequestQueuedLeavesAnotherHold(t *testing.T) {
	ctx := context.Background()
	c, st, inc := redeliveryFixture(t, queueTo(&requestChannel{got: make(chan string, 8)}, "slack", notify.NewDrops()))
	const other = "another hold"
	if err := st.AppendAudit(ctx, &types.AuditEntry{IncidentID: inc.ID, Time: time.Now(), FromState: types.StateAwaitingApproval, ToState: types.StateAwaitingApproval, Actor: "system", Action: "recovery-held", Result: other}); err != nil {
		t.Fatal(err)
	}
	c.redeliverApprovalRequest(ctx, mustIncident(t, st, inc.ID), time.Now().Add(time.Hour))
	if taken, _, checked := c.approvalRetry.queued(inc.ID, 1, []string{"slack"}); !taken || !checked {
		t.Fatalf("taken %v, trail checked %v: the case was not reached", taken, checked)
	}
	if got, n := shownHold(t, st, inc.ID), auditCount(t, st, inc.ID, approvalQueuedAction); got != other || n != 0 {
		t.Fatalf("hold %q and %d rows that end it, want the other hold and none", got, n)
	}
}

// A hold the same advance met already is not replaced by the one about the
// full queues.
func TestApprovalQueueHoldLeavesANoteOfTheSameAdvance(t *testing.T) {
	ctx := context.Background()
	a := queueTo(&requestChannel{got: make(chan string, 8)}, "slack", notify.NewDrops())
	fillQueue(t, a, 0)
	c, st, inc := redeliveryFixture(t, a)
	parked, deadline := mustIncident(t, st, inc.ID), time.Now().Add(time.Hour)
	c.holds.take(inc.ID)
	c.redeliverApprovalRequest(ctx, parked, deadline)
	if got := c.holds.met(inc.ID); got == nil || got.text != approvalSendHold {
		t.Fatalf("note %+v with every queue full and no other note", got)
	}
	c.holds.note(inc.ID, heldNote{text: "another hold"})
	c.redeliverApprovalRequest(ctx, parked, deadline)
	if got := c.holds.met(inc.ID); got == nil || got.text != "another hold" {
		t.Fatalf("note %+v, want the one the advance met first", got)
	}
}

// Without a channel the request waits for no queue: the hold ends with a row
// that says so, once, and comes back with a channel whose queue is full.
func TestApprovalQueueHoldEndsWithoutAChannel(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart %v", restart), func(t *testing.T) {
			ctx := context.Background()
			a := queueTo(&requestChannel{got: make(chan string, 8)}, "slack", notify.NewDrops())
			fillQueue(t, a, 0)
			c, st, inc := redeliveryFixture(t, a)
			// Written over a minute ago: another hold row waits that long.
			if err := st.AppendAudit(ctx, &types.AuditEntry{IncidentID: inc.ID, Time: time.Now().Add(-2 * holdRowInterval), FromState: inc.State, ToState: inc.State, Actor: "system", Action: "recovery-held", Result: approvalSendHold}); err != nil {
				t.Fatal(err)
			}
			c.reconcile(ctx)
			if got := shownHold(t, st, inc.ID); got != approvalSendHold {
				t.Fatalf("hold %q", got)
			}
			change := func(n notify.Notifier) {
				c.notifier = n
				if restart {
					c = redeliveryController(st, redeliveryEngine(t), n)
					allowCloudApprovalFixture(c, inc)
				}
			}
			change(logAnd())
			c.reconcile(ctx)
			c.reconcile(ctx)
			if got, n, queued := shownHold(t, st, inc.ID), auditCount(t, st, inc.ID, approvalNoChannelAction), auditCount(t, st, inc.ID, approvalQueuedAction); got != "" || n != 1 || queued != 0 {
				t.Fatalf("without a channel: hold %q, %d rows that end it, %d that say the request was queued", got, n, queued)
			}
			change(logAnd(a))
			c.reconcile(ctx)
			c.reconcile(ctx)
			if got := shownHold(t, st, inc.ID); got != approvalSendHold {
				t.Fatalf("hold %q with the full channel back", got)
			}
			change(logAnd(queueTo(&requestChannel{got: make(chan string, 8)}, "slack", notify.NewDrops())))
			c.reconcile(ctx)
			if got, n := shownHold(t, st, inc.ID), auditCount(t, st, inc.ID, approvalQueuedAction); got != "" || n != 1 {
				t.Fatalf("with room: hold %q, %d rows that say the request was queued", got, n)
			}
		})
	}
}

// Without a channel and without such a hold, no row is written.
func TestNoApprovalQueueRowWithoutAHold(t *testing.T) {
	c, st, inc := redeliveryFixture(t)
	c.reconcile(t.Context())
	if n := auditCount(t, st, inc.ID, approvalNoChannelAction); n != 0 {
		t.Fatalf("%d rows", n)
	}
}

// failingRequests cannot read a round's request while down.
type failingRequests struct {
	*sqlite.Store
	down bool
}

func (s *failingRequests) GetApprovalRequest(ctx context.Context, id string, epoch int) (*types.Approval, error) {
	if s.down {
		return nil, errors.New("store unavailable")
	}
	return s.Store.GetApprovalRequest(ctx, id, epoch)
}

// After a restart the hold stays until a queue took the request: a pass that
// could not build it writes no row that says so.
func TestApprovalQueueHoldOutlastsARequestThatCouldNotBeRead(t *testing.T) {
	ctx := context.Background()
	a := queueTo(&requestChannel{got: make(chan string, 8)}, "slack", notify.NewDrops())
	fillQueue(t, a, 0)
	c, st, inc := redeliveryFixture(t, a)
	c.reconcile(ctx)
	hooked := &failingRequests{Store: st, down: true}
	c = redeliveryController(st, redeliveryEngine(t), logAnd(queueTo(&requestChannel{got: make(chan string, 8)}, "slack", notify.NewDrops())))
	c.store = hooked
	allowCloudApprovalFixture(c, inc)
	c.reconcile(ctx)
	if got, n := shownHold(t, st, inc.ID), auditCount(t, st, inc.ID, approvalQueuedAction); got != approvalSendHold || n != 0 {
		t.Fatalf("hold %q and %d rows that end it before the request was offered", got, n)
	}
	hooked.down = false
	c.reconcile(ctx)
	if got, n := shownHold(t, st, inc.ID), auditCount(t, st, inc.ID, approvalQueuedAction); got != "" || n != 1 {
		t.Fatalf("hold %q and %d rows that end it once a queue took the request", got, n)
	}
}

func auditCount(t *testing.T, st *sqlite.Store, id, action string) (n int) {
	t.Helper()
	for _, e := range trail(t, st, id) {
		if e.Action == action {
			n++
		}
	}
	return n
}

// readHook runs before each read that asks whether a notice still waits.
type readHook struct {
	*sqlite.Store
	before func()
}

func (s readHook) PendingNoticeWaits(ctx context.Context, id int64) (bool, error) {
	s.before()
	return s.Store.PendingNoticeWaits(ctx, id)
}

func (s readHook) GetIncident(ctx context.Context, id string) (*types.Incident, error) {
	s.before()
	return s.Store.GetIncident(ctx, id)
}

// A queue that fills between the look for room and the offer takes nothing:
// the notice stays due on the next pass, and no pause is counted.
func TestQueueFilledDuringTheReadLeavesTheNoticeDue(t *testing.T) {
	ctx := context.Background()
	st := noticeStore(t)
	openedWaiting(t, st, "inc-1")
	inc := keptIncident(types.StateResolved, "", "", "")
	now := time.Now()
	inc.Successor.Outcome, inc.Successor.EndedAt = types.SuccessorHandedOver, &now
	inc.Successor.Notice, inc.Successor.NoticeState = "the notice", types.SuccessorNoticePending
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	drops := notify.NewDrops()
	var a *notify.Async
	hooked := readHook{Store: st, before: func() {
		for i := range 64 {
			_, _ = notify.OfferNotice(ctx, a, notify.NotifyEvent{QueueKey: fmt.Sprint(i), Incident: &types.Incident{ID: "filler"}})
		}
	}}
	c := noticeController(hooked, nil, nil)
	for _, sweep := range []func(context.Context){c.sweepPendingNotices, c.sweepSuccessorNotices} {
		a = queueTo(&noticeChannel{}, "slack", drops)
		c.notifier = notify.Multi{a}
		sweep(ctx)
		if notify.NoticeRoom(c.notifier) {
			t.Fatal("the queue did not fill during the read")
		}
	}
	if len(c.pendingNotices.slots) != 1 || len(c.successorNotices.slots) != 1 {
		t.Fatalf("%d and %d notices reached the offer, want one each", len(c.pendingNotices.slots), len(c.successorNotices.slots))
	}
	for id, s := range c.pendingNotices.slots {
		if s.attempt != 0 || !s.at.IsZero() || !s.offered.IsZero() {
			t.Errorf("incident notice %d: %+v", id, *s)
		}
	}
	for k, s := range c.successorNotices.slots {
		if s.attempt != 0 || !s.at.IsZero() || !s.offered.IsZero() {
			t.Errorf("operation notice %v: %+v", k, *s)
		}
	}
	if got := drops.Summary().QueueFull.Count; got != 0 {
		t.Errorf("counted %d losses", got)
	}
}

// A step's note that could not be stored is only as good as its one send: the
// step fails when no channel took it, and otherwise does not.
func TestStepNoteThatNothingTookFailsTheStep(t *testing.T) {
	for _, tc := range []struct {
		name         string
		insertErr    error
		full, failed bool
		waiting      int
	}{
		{"not stored, no room", errors.New("cannot save"), true, true, 0},
		{"not stored, room", errors.New("cannot save"), false, false, 0},
		{"stored, no room", nil, true, false, 1},
		{"stored, room", nil, false, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := noticeStore(t)
			openedWaiting(t, st, "inc-2")
			if err := st.DeletePendingNotice(t.Context(), waitingNotices(t, st)[0].ID); err != nil {
				t.Fatal(err)
			}
			drops := notify.NewDrops()
			a := queueTo(&noticeChannel{}, "slack", drops)
			if tc.full {
				for range 192 {
					_ = a.Notify(t.Context(), notify.NotifyEvent{Kind: notify.EventActionTaken})
				}
			}
			c := noticeController(st, notify.Multi{a}, nil)
			if tc.insertErr != nil {
				c = noticeController(noticeInsertResult{st, tc.insertErr}, notify.Multi{a}, nil)
			}
			if err := c.InstallRuntimeConfig(RuntimeConfig{SafetyLimits: &safety.Limits{}}); err != nil {
				t.Fatal(err)
			}
			inc := mustIncident(t, st, "inc-2")
			res, err := c.executeStep(t.Context(), inc, &playbook.Step{
				Name: "tell", Action: "notify.observe", Params: map[string]string{"note": "look at the node"},
			})
			if tc.failed != errors.Is(err, errNoteNotTaken) || (err == nil) != (res != nil && res.OK) || (!tc.failed && err != nil) {
				t.Fatalf("result %+v, error %v", res, err)
			}
			if !tc.failed {
				want := "notify.observe notice recorded"
				if tc.insertErr != nil {
					want = "notify.observe send requested"
				}
				if res.Output != want {
					t.Errorf("output %q, want %q", res.Output, want)
				}
			}
			lost := 0
			if tc.failed {
				lost = 1
				if got := stepFailureDetail(err); got != errNoteNotTaken.Error() {
					t.Errorf("the audit trail would say %q", got)
				}
			}
			if got := drops.Summary().QueueFull.Count; got != lost || len(waitingNotices(t, st)) != tc.waiting {
				t.Errorf("%d lost, %d waiting, want %d and %d", got, len(waitingNotices(t, st)), lost, tc.waiting)
			}
		})
	}
}

func TestStepNoteAfterInsertFailure(t *testing.T) {
	for _, tc := range []struct {
		name      string
		older     bool
		wantCalls int
	}{
		{"behind an older notice", true, 0},
		{"send failed", false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := noticeStore(t)
			openedWaiting(t, st, "inc-2")
			if !tc.older {
				if err := st.DeletePendingNotice(t.Context(), waitingNotices(t, st)[0].ID); err != nil {
					t.Fatal(err)
				}
			}
			n := &noticeChannel{refusing: true}
			saveErr := errors.New("cannot save")
			c := noticeController(noticeInsertResult{st, saveErr}, n, nil)
			if err := c.InstallRuntimeConfig(RuntimeConfig{SafetyLimits: &safety.Limits{}}); err != nil {
				t.Fatal(err)
			}
			res, err := c.executeStep(t.Context(), mustIncident(t, st, "inc-2"), &playbook.Step{
				Name: "tell", Action: "notify.ticket", Params: map[string]string{"note": "look at the node"},
			})
			if res != nil || err == nil || errors.Is(err, saveErr) != tc.older || errors.Is(err, errNoteNotTaken) || n.count() != tc.wantCalls {
				t.Fatalf("result %+v, error %v, calls %d", res, err, n.count())
			}
		})
	}
}
