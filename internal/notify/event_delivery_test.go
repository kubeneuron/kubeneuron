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
