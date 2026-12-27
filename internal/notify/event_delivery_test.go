// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func (d *deliveries) event() NotifyEvent {
	return NotifyEvent{Kind: EventSuccessorKept, Incident: &types.Incident{ID: "inc-1"}, Delivered: d.context().Delivered}
}

// An event's delivery is reported as an approval request's is: by Async after
// the attempt that succeeded, never for one it dead-lettered, and through
// Multi once for each channel that accepted it, never for the log.
func TestEventDeliveryIsReportedOnlyOnceAChannelAccepts(t *testing.T) {
	for _, tc := range []struct {
		name      string
		failures  int
		delivered []string
	}{
		{"after two failures", 2, []string{"slack"}},
		{"dead-lettered", asyncMaxAttempts + 10, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				inner := &flakyNotifier{failures: tc.failures}
				a, _, _ := asyncWithRecordedSleep(inner)
				a.Channel = "slack"
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()

				var d deliveries
				_ = Multi{a}.Notify(context.Background(), d.event())
				if len(d.got()) != 0 {
					t.Fatal("reported delivered when queued")
				}
				a.Start(ctx)
				synctest.Wait()
				if got, want := inner.count(), min(tc.failures+1, asyncMaxAttempts); got != want {
					t.Fatalf("delivery attempts = %d, want %d", got, want)
				}
				if got := d.got(); !slices.Equal(got, tc.delivered) {
					t.Fatalf("delivered reported for %v, want %v", got, tc.delivered)
				}
			})
		})
	}
	log := &Log{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	for _, tc := range []struct {
		name      string
		m         Multi
		delivered []string
	}{
		{"log only", Multi{log}, nil},
		{"log, one down, one up", Multi{log, down("pagerduty"), up("slack")}, []string{"slack"}},
		{"two channels up", Multi{log, up("slack"), up("webhook")}, []string{"slack", "webhook"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var d deliveries
			_ = tc.m.Notify(context.Background(), d.event())
			if got := d.got(); !slices.Equal(got, tc.delivered) {
				t.Fatalf("delivered reported for %v, want %v", got, tc.delivered)
			}
		})
	}
}

// A stale copy can be discarded, all attempts can fail, and an accepted
// copy can lose its acknowledgement in the store. All three must permit
// another submission of the same identity.
func TestDurableEventReleased(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inner := &flakyNotifier{failures: asyncMaxAttempts}
		a, _, _ := asyncWithRecordedSleep(inner)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var d deliveries
		ev := d.event()
		ev.QueueKey = "row/1"
		ev.Dropped = func(context.Context) (bool, error) { return true, nil }
		_ = a.Notify(ctx, ev)
		a.Start(ctx)
		synctest.Wait()
		if inner.count() != 0 {
			t.Fatal("discarded event reached the channel")
		}
		ev.Dropped = nil
		for attempt := range 3 {
			_ = a.Notify(ctx, ev)
			synctest.Wait()
			if inner.count() != asyncMaxAttempts+attempt || len(d.got()) != attempt {
				t.Fatalf("round %d: %d sends, %d acceptances", attempt, inner.count(), len(d.got()))
			}
		}
	})
}

type cancelledChannel struct{ blockingNotifier }

func (n *cancelledChannel) Notify(ctx context.Context, _ NotifyEvent) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestDurableEventsCancelled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, _, _ := asyncWithRecordedSleep(&cancelledChannel{})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		a.Start(ctx)
		var d deliveries
		ev := d.event()
		for _, key := range []string{"row/1", "row/2", "row/1", "row/2"} {
			ev.QueueKey = key
			_ = a.Notify(ctx, ev)
		}
		synctest.Wait()
		if len(a.queue) != 1 || len(a.pending) != 2 {
			t.Fatalf("want one active and one queued, got %d queued and %d claims", len(a.queue), len(a.pending))
		}
		cancel()
		synctest.Wait()
		_ = a.Notify(t.Context(), ev)
		if len(a.queue) != 0 || len(a.pending) != 0 || len(d.got()) != 0 {
			t.Fatal("worker retained or acknowledged a cancelled event")
		}
	})
}
