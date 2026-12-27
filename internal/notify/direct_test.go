// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"
)

func TestDirectResult(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, tc := range []struct {
		name                string
		first, second, want bool
	}{
		{"neither", false, false, false},
		{"first", true, false, true},
		{"second", false, true, true},
		{"both", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := NewAsync(&blockingNotifier{fail: !tc.first}, log), NewAsync(&blockingNotifier{fail: !tc.second}, log)
			a.sleep = func(context.Context, time.Duration) {}
			b.sleep = a.sleep
			var results []bool
			Direct(t.Context(), Multi{&Log{Logger: log}, a, Multi{b}}, testEvent(), func(_ context.Context, ok bool, err error) {
				if (err == nil) != tc.want {
					t.Errorf("send error %v for expected acceptance %t", err, tc.want)
				}
				results = append(results, ok)
			})
			if len(results) != 0 {
				t.Fatal("enqueue or log counted as delivery")
			}
			a.deliver(t.Context(), <-a.queue)
			if len(results) != 0 {
				t.Fatal("gave up before the other channel finished")
			}
			b.deliver(t.Context(), <-b.queue)
			if len(results) != 1 || results[0] != tc.want {
				t.Fatalf("results %v, want one %t", results, tc.want)
			}
		})
	}
	var ok bool
	Direct(t.Context(), Multi{&Log{Logger: log}}, testEvent(), func(_ context.Context, result bool, _ error) { ok = result })
	if !ok {
		t.Fatal("log-only configuration")
	}
}

func TestDirectStopped(t *testing.T) {
	ch := &blockingNotifier{}
	a := NewAsync(ch, slog.New(slog.NewTextHandler(io.Discard, nil)))
	var failed int
	submit := func() {
		Direct(t.Context(), a, testEvent(), func(_ context.Context, ok bool, _ error) {
			if ok {
				t.Error("false acceptance")
			}
			failed++
		})
	}
	submit()
	submit()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	a.deliver(ctx, <-a.queue)
	a.stop()
	submit()
	if failed != 3 || ch.count() != 0 {
		t.Fatalf("%d failures, %d attempts", failed, ch.count())
	}
}

func TestDirectSkipsWithdrawn(t *testing.T) {
	ch := &blockingNotifier{}
	ev := testEvent()
	ev.Dropped = func(context.Context) (bool, error) { return true, nil }
	for _, n := range []Notifier{ch, &Log{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}} {
		failed := false
		Direct(t.Context(), n, ev, func(_ context.Context, ok bool, _ error) { failed = !ok })
		if !failed || ch.count() != 0 {
			t.Fatal("accepted a withdrawn notice")
		}
	}
}

func TestDirectCancelledDuringLogOnlyNotice(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	log := &Log{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	ev := testEvent()
	ev.Dropped = func(context.Context) (bool, error) {
		cancel() // The alert still applies, but the pass ended during the check.
		return false, nil
	}
	var results []bool
	Direct(ctx, log, ev, func(_ context.Context, ok bool, _ error) {
		results = append(results, ok)
	})
	if ctx.Err() == nil || len(results) != 1 || results[0] {
		t.Fatalf("context error %v, results %v, want cancellation and one refusal", ctx.Err(), results)
	}
}
