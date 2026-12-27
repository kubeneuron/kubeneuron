// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
)

type interruptedHoldNotifier struct {
	*recordingNotifier
	afterDispatch bool
}

func (n interruptedHoldNotifier) Notify(ctx context.Context, event notify.NotifyEvent) error {
	if n.afterDispatch {
		_ = n.recordingNotifier.Notify(ctx, event)
	}
	panic(n)
}

func TestPendingHoldNotificationAfterControllerRestart(t *testing.T) {
	for _, tc := range []struct {
		name          string
		afterDispatch bool
		calls         int
	}{
		{"before dispatch", false, 1}, {"after dispatch before acknowledgement", true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, st, n := successorFixture(t, recoverymode.Automatic, newSuccessorPlatform(), "")
			inc := mustIncident(t, st, openOn(t, c, "n1"))
			interrupted := interruptedHoldNotifier{n, tc.afterDispatch}
			c.notifier = interrupted
			const reason, msg = "node group spans several zones", "recovery unavailable. Use a single-zone pool."
			func() {
				defer func() {
					if got := recover(); got != interrupted {
						t.Fatalf("interruption = %v", got)
					}
				}()
				_ = c.notifyAddFirstHold(t.Context(), inc, "cordon", reason, msg)
			}()
			entries := trail(t, st, inc.ID)
			if !auditHas(entries, "recovery-unavailable", reason) || !auditHas(entries, "notify-pending", msg) || auditHas(entries, noticeRecorded, msg) {
				t.Fatal("interruption did not leave an unacknowledged intent")
			}
			restarted := restartWith(t, c, st, newSuccessorPlatform())
			restarted.notifier = n
			for range 3 {
				if err := restarted.notifyAddFirstHold(t.Context(), inc, "cordon", reason, msg); err != nil {
					t.Fatal(err)
				}
			}
			count := 0
			for _, ev := range n.events {
				if ev.Kind == notify.EventNeedsHuman {
					count++
				}
			}
			if count != tc.calls || !auditHas(trail(t, st, inc.ID), noticeRecorded, msg) {
				t.Fatalf("got %d dispatches, want %d and a persisted acknowledgement", count, tc.calls)
			}
		})
	}
}

// A hold is notified again when its text in the channels changes, or when
// recovery was available in between; a new reason that reads the same in
// the channels is only audited.
func TestHoldNotificationEpisodes(t *testing.T) {
	said := map[string]string{"A": "held: A", "A2": "held: A", "B": "held: B"}
	for _, middle := range []string{"B", "A2", "available"} {
		t.Run(middle, func(t *testing.T) {
			c, st, n := successorFixture(t, recoverymode.Automatic, newSuccessorPlatform(), "")
			inc := mustIncident(t, st, openOn(t, c, "n1"))
			for _, reason := range []string{"A", middle, "A"} {
				if reason == "available" {
					if err := c.recordRecoveryAvailable(t.Context(), inc); err != nil {
						t.Fatal(err)
					}
					continue
				}
				for range 2 {
					if err := c.notifyAddFirstHold(t.Context(), inc, "cordon", reason, said[reason]); err != nil {
						t.Fatal(err)
					}
				}
			}
			want := map[string]int{"B": 3, "A2": 1, "available": 2}[middle]
			got := 0
			for _, ev := range n.events {
				if ev.Kind == notify.EventNeedsHuman {
					got++
				}
			}
			if got != want {
				t.Fatalf("got %d notifications, want %d", got, want)
			}
			if middle == "A2" && !auditHas(trail(t, st, inc.ID), "recovery-unavailable", "A2") {
				t.Fatal("the new reason is not in the audit")
			}
		})
	}
}

func TestHoldNotificationMessage(t *testing.T) {
	for _, action := range []string{"provide room for one more node", "Provide room for one more node."} {
		if got := holdNotificationMessage("node not cordoned or drained", action); got != "node not cordoned or drained. Provide room for one more node." {
			t.Fatal(got)
		}
	}
}
