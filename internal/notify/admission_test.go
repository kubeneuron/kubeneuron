// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"context"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func storedNotice(i int) NotifyEvent {
	ev := testEvent()
	ev.QueueKey = fmt.Sprintf("row/%d", i)
	return ev
}

func approvalFor(i int) *types.Incident {
	return &types.Incident{ID: fmt.Sprintf("inc-a%d", i), ApprovalEpoch: 1}
}

func stoppedWorker(inner Notifier, name string) *Async {
	a := NewAsync(inner, slog.New(slog.DiscardHandler))
	a.Channel, a.Drops = name, NewDrops()
	return a
}

// Each kind of offer is admitted up to its own length of the queue.
func TestAsyncAdmitsUpToALimitPerKind(t *testing.T) {
	ctx := context.Background()
	a := stoppedWorker(&blockingNotifier{}, "slack")
	offer := func(i int) bool {
		t.Helper()
		taken, err := OfferNotice(ctx, a, storedNotice(i))
		if err != nil {
			t.Fatal(err)
		}
		return taken
	}
	for i := range 64 {
		if !NoticeRoom(a) || !offer(i) {
			t.Fatalf("stored notice %d not taken", i)
		}
	}
	if NoticeRoom(a) || offer(64) {
		t.Fatal("a stored notice was taken beyond the first quarter")
	}
	if !offer(3) {
		t.Fatal("a notice the queue holds already reads as not taken")
	}
	for range 200 {
		_ = a.Notify(ctx, testEvent())
	}
	if got := a.Drops.Summary().QueueFull; len(a.queue) != 192 || got.Count != 72 {
		t.Fatalf("queued %d, lost %d, want 192 and 72", len(a.queue), got.Count)
	}
	for i := range 64 {
		if full := ApprovalQueuesFull(a); len(full) != 0 {
			t.Fatalf("full after %d approval requests: %v", i, full)
		}
		_ = a.RequestApproval(ctx, approvalFor(i), "reboot")
	}
	var refused []string
	_ = a.RequestApprovalWithContext(ctx, approvalFor(64), "reboot", ApprovalContext{QueueFull: func(ch string) { refused = append(refused, ch) }})
	if got := a.Drops.Summary().QueueFull; len(a.queue) != 256 || got.ApprovalRequests != 1 ||
		len(refused) != 1 || refused[0] != "slack" || !ApprovalQueuesFull(a)["slack"] {
		t.Fatalf("queued %d, lost %+v, refused %v", len(a.queue), got, refused)
	}
	a.stop()
	if len(ApprovalQueuesFull(a)) != 0 {
		t.Fatal("a stopped queue reads as full")
	}
	if NoticeRoom(a) || offer(500) || offer(0) {
		t.Fatal("a stopped queue took a stored notice")
	}
	// With another channel that takes it, the stopped one lost nothing.
	other, lost := stoppedWorker(&blockingNotifier{}, "webhook"), a.Drops.Summary().QueueFull.Count
	if taken, err := OfferNotice(ctx, Multi{a, other}, storedNotice(500)); !taken || err != nil || a.Drops.Summary().QueueFull.Count != lost {
		t.Fatalf("taken %v, %v and %d losses beside a stopped queue", taken, err, a.Drops.Summary().QueueFull.Count-lost)
	}
}

// An event sent directly to a queue is lost only when the queue has no room for
// it: not when the queue holds it already, nor when the worker has ended.
func TestNotifyCountsALossOnlyForAFullQueue(t *testing.T) {
	ctx := context.Background()
	a := stoppedWorker(&blockingNotifier{}, "slack")
	metric := metrics.NotificationsDropped.WithLabelValues("event")
	before := testutil.ToFloat64(metric)
	check := func(when string, queued, lost int) {
		t.Helper()
		count, counted := a.Drops.Summary().QueueFull.Count, testutil.ToFloat64(metric)-before
		if len(a.queue) != queued || count != lost || counted != float64(lost) {
			t.Fatalf("%s: queued %d, lost %d, metric %v, want %d queued and %d lost", when, len(a.queue), count, counted, queued, lost)
		}
	}
	for range 2 {
		_ = a.Notify(ctx, storedNotice(1))
	}
	check("the same key twice", 1, 0)
	for i := range 64 {
		_ = a.Notify(ctx, storedNotice(i+2))
	}
	check("one more than there is room for", 64, 1)
	a.stop()
	_ = a.Notify(ctx, testEvent())
	check("after the worker ended", 0, 1)
}

// A stored notice no channel has room for is not lost. When one channel takes
// it, a full one loses it, once for that offer.
func TestOfferNoticeCountsALossOnlyWhenAnotherChannelTookIt(t *testing.T) {
	ctx := context.Background()
	full, other := stoppedWorker(&blockingNotifier{}, "slack"), stoppedWorker(&blockingNotifier{}, "webhook")
	for i := range 64 {
		_, _ = OfferNotice(ctx, full, storedNotice(i))
	}
	only := Multi{&Log{Logger: slog.New(slog.DiscardHandler)}, full}
	if taken, err := OfferNotice(ctx, only, storedNotice(100)); taken || err != nil || NoticeRoom(only) {
		t.Fatalf("taken %v, %v with the only queue full", taken, err)
	}
	if got := full.Drops.Summary().QueueFull.Count; got != 0 {
		t.Fatalf("%d losses counted for a notice that stays stored", got)
	}
	both := Multi{full, other}
	if taken, err := OfferNotice(ctx, both, storedNotice(100)); !taken || err != nil || !NoticeRoom(both) {
		t.Fatalf("taken %v, %v with room on one channel", taken, err)
	}
	if a, b := full.Drops.Summary().QueueFull.Count, other.Drops.Summary().QueueFull.Count; a != 1 || b != 0 {
		t.Fatalf("losses %d and %d, want 1 and 0", a, b)
	}
	// A channel that sends directly always has room; the log alone too.
	direct := Multi{full, &blockingNotifier{}}
	if taken, _ := OfferNotice(ctx, direct, storedNotice(101)); !taken || !NoticeRoom(direct) || !NoticeRoom(Multi{only[0]}) {
		t.Fatal("a notifier without a queue reads as full")
	}
}

// An event without a stored copy is lost on every channel that has no room, and
// the caller learns when no channel took it.
func TestOfferEventReportsWhetherAChannelTookIt(t *testing.T) {
	ctx := context.Background()
	full, other := stoppedWorker(&blockingNotifier{}, "slack"), stoppedWorker(&blockingNotifier{}, "webhook")
	for i := range 192 {
		if taken, err := OfferEvent(ctx, full, testEvent()); !taken || err != nil {
			t.Fatalf("event %d: taken %v, %v", i, taken, err)
		}
	}
	logOnly := &Log{Logger: slog.New(slog.DiscardHandler)}
	stopped := stoppedWorker(&blockingNotifier{}, "pager")
	stopped.stop()
	down := &blockingNotifier{fail: true}
	for _, tc := range []struct {
		name          string
		n             Notifier
		taken, failed bool
		lost          int
	}{
		{"the only queue is full", Multi{logOnly, full}, false, false, 1},
		{"another queue has room", Multi{full, other}, true, false, 1},
		{"a stopped queue", stopped, false, false, 0},
		{"a channel without a queue", &blockingNotifier{}, true, false, 0},
		{"a channel without a queue that fails", down, true, true, 0},
		{"only the log", Multi{logOnly}, true, false, 0},
		{"no notifier", nil, false, false, 0},
		{"no destinations", Multi{}, false, false, 0},
	} {
		before := full.Drops.Summary().QueueFull.Count
		taken, err := OfferEvent(ctx, tc.n, testEvent())
		if lost := full.Drops.Summary().QueueFull.Count - before; taken != tc.taken || (err != nil) != tc.failed || lost != tc.lost {
			t.Errorf("%s: taken %v, %v, %d lost", tc.name, taken, err, lost)
		}
	}
	if lost := stopped.Drops.Summary().QueueFull.Count; lost != 0 {
		t.Errorf("a stopped queue counted %d events as lost to a full queue", lost)
	}
}

// A channel that refuses notices, 756 stored notices due every 15 minutes and an
// approval request in each interval: the requests are queued, no notice is
// lost, and once the channel is back everything is delivered.
func TestApprovalRequestsAreQueuedDuringANoticeBurst(t *testing.T) {
	ctx := context.Background()
	for _, waves := range []int{1, 10} {
		t.Run(fmt.Sprint(waves), func(t *testing.T) {
			sink := &blockingNotifier{fail: true}
			a := stoppedWorker(sink, "slack")
			var waited time.Duration
			a.sleep = func(_ context.Context, d time.Duration) { waited += d }
			stored := map[int]bool{}
			for i := range 756 {
				stored[i] = true
			}
			offerAll := func() (taken int) {
				for i := range 756 {
					if !stored[i] || !NoticeRoom(a) {
						continue
					}
					ev := storedNotice(i)
					ev.Delivered = func(string) { delete(stored, i) }
					if ok, err := OfferNotice(ctx, a, ev); err != nil {
						t.Fatal(err)
					} else if ok {
						taken++
					}
				}
				return taken
			}
			approved := map[string]bool{}
			for w := range waves {
				offerAll()
				inc := approvalFor(w)
				if err := a.RequestApprovalWithContext(ctx, inc, "repair", ApprovalContext{
					Delivered: func(string) { approved[inc.ID] = true },
					QueueFull: func(string) { t.Errorf("approval request %d refused", w) },
				}); err != nil {
					t.Fatal(err)
				}
				before := sink.count()
				// 43 notices, each given up after 21 s, take one interval.
				for range 43 {
					a.deliver(ctx, <-a.queue)
				}
				if got := sink.count() - before; got > 43*asyncMaxAttempts {
					t.Fatalf("%d attempts in one interval", got)
				}
			}
			if got := a.Drops.Summary().QueueFull.Count; got != 0 || len(stored) != 756 {
				t.Fatalf("lost %d offers, %d notices still stored, want 0 and 756", got, len(stored))
			}
			// Each request waited behind the 64 notices ahead of it at most,
			// less than two intervals.
			if len(approved) != waves-1 {
				t.Fatalf("%d requests delivered in %d intervals", len(approved), waves)
			}
			if want := time.Duration(waves*43-len(approved)) * 21 * time.Second; waited != want {
				t.Fatalf("paused %s, want %s", waited, want)
			}
			sink.fail = false
			for passes := 0; len(stored) > 0; passes++ {
				if passes > 13 {
					t.Fatalf("%d notices still stored after %d passes", len(stored), passes)
				}
				offerAll()
				for len(a.queue) > 0 {
					a.deliver(ctx, <-a.queue)
				}
			}
			if !approved[approvalFor(waves-1).ID] || len(approved) != waves {
				t.Fatalf("%d of %d approval requests delivered after the recovery", len(approved), waves)
			}
		})
	}
}
