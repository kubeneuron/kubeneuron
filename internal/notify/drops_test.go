// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// Each cause is counted apart, with the approval requests among it and the
// time and channel of the last loss.
func TestDropsCountEachCauseApart(t *testing.T) {
	start := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	clock := start
	d := &Drops{now: func() time.Time { return clock }, since: start}
	clock = start.Add(time.Minute)
	d.queueFullOn("slack", false)
	clock = start.Add(2 * time.Minute)
	d.queueFullOn("webhook", true)
	clock = start.Add(3 * time.Minute)
	d.deadLetterOn("pagerduty", true)

	got := d.Summary()
	want := DropSummary{
		Since:      start,
		QueueFull:  DropCount{Count: 2, ApprovalRequests: 1, Last: start.Add(2 * time.Minute), LastChannel: "webhook"},
		DeadLetter: DropCount{Count: 1, ApprovalRequests: 1, Last: start.Add(3 * time.Minute), LastChannel: "pagerduty"},
	}
	if got != want {
		t.Fatalf("summary = %+v, want %+v", got, want)
	}
	var none *Drops
	none.queueFullOn("slack", true)
	none.deadLetterOn("slack", true)
}

// A channel counts what it drops on a full queue, an event or an approval
// request, and what it dead-letters, under its own name. Events leave the last
// quarter of the queue to approval requests.
func TestAsyncCountsWhatItLoses(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	drops := NewDrops()
	full := NewAsync(&blockingNotifier{}, quiet) // never started: nothing drains the queue
	full.Channel, full.Drops = "slack", drops
	for range 192 {
		_ = full.Notify(context.Background(), testEvent())
	}
	for i := range 64 {
		_ = full.RequestApproval(context.Background(), &types.Incident{ID: fmt.Sprintf("inc-a%d", i)}, "reboot")
	}
	if got := drops.Summary().QueueFull.Count; got != 0 {
		t.Fatalf("counted %d losses before the queue was full", got)
	}
	_ = full.Notify(context.Background(), testEvent())
	_ = full.RequestApproval(context.Background(), &types.Incident{ID: "inc-2"}, "reboot")
	if got := drops.Summary().QueueFull; got.Count != 2 || got.ApprovalRequests != 1 || got.LastChannel != "slack" || got.Last.IsZero() {
		t.Fatalf("queue full = %+v, want 2 with 1 approval request, last on slack", got)
	}

	failing, _, _ := asyncWithRecordedSleep(&flakyNotifier{failures: 2*asyncMaxAttempts + 10})
	failing.Channel, failing.Drops = "webhook", drops
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	failing.Start(ctx)
	_ = failing.RequestApproval(context.Background(), &types.Incident{ID: "inc-3"}, "reboot")
	_ = failing.Notify(context.Background(), testEvent())
	deadline := time.Now().Add(5 * time.Second)
	for drops.Summary().DeadLetter.Count < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := drops.Summary().DeadLetter; got.Count != 2 || got.ApprovalRequests != 1 || got.LastChannel != "webhook" {
		t.Fatalf("dead letters = %+v, want 2 with 1 approval request, last on webhook", got)
	}
	if got := drops.Summary().QueueFull.Count; got != 2 {
		t.Fatalf("queue full = %d after dead letters, want it unchanged at 2", got)
	}
}
