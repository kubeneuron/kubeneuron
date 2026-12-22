// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func TestCancelledReplacementGKEUpdateRetryAcrossRestart(t *testing.T) {
	checkUpdateRetryAcrossRestart(t, true, func(cloud.Successor) error {
		return errors.New("gcp: a GKE operation may still be changing the node pool")
	})
}

// A failed read and an unfinished operation share the first saved failure time.
// The deadline limits a further failure. It does not prevent a successful retry.
func checkUpdateRetryAcrossRestart(t *testing.T, gce bool, running func(cloud.Successor) error) {
	t.Helper()
	for _, tc := range []struct {
		name          string
		first, second func(cloud.Successor) error
	}{
		{"read then operation", unreadPool, running},
		{"operation then read", running, unreadPool},
	} {
		for _, result := range []string{"still failing", "recovered", "identity mismatch"} {
			t.Run(tc.name+"/"+result, func(t *testing.T) {
				c, st, p, id := abandonedReplacement(t, gce, tc.first)
				restart := func() *Controller {
					live := safety.Limits{MaxConcurrentRemediations: 8, MaxConcurrentReboots: 8}
					return New(st, st, nil, safety.NewGate(live), safety.NewFlapDetector(100, time.Hour), p, nil, &recordingNotifier{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
				}
				inc, err := release(t, c, st, id)
				if err == nil || !inc.Successor.Open() || inc.Successor.CleanupFailedAt == nil || !p.cordonedNode(successorNodeName) {
					t.Fatalf("first failure: %v, record %+v", err, inc.Successor)
				}
				startedAgo(t, c, st, id, 59*time.Minute)
				since := *mustIncident(t, st, id).Successor.CleanupFailedAt
				c = restart()
				second := tc.second
				if result == "identity mismatch" {
					second = func(s cloud.Successor) error { return errors.Join(cloud.ErrNeedsOperator, unreadPool(s)) }
				}
				p.answers = append(p.answers, second)
				inc, err = release(t, c, st, id)
				attempts := 2
				if result != "identity mismatch" {
					if err == nil || !inc.Successor.Open() || inc.Successor.CleanupFailedAt == nil || !inc.Successor.CleanupFailedAt.Equal(since) || !p.cordonedNode(successorNodeName) || len(p.released) != 0 {
						t.Fatalf("59 minutes: %v, record %+v", err, inc.Successor)
					}
					startedAgo(t, c, st, id, 2*time.Minute)
					if result == "still failing" {
						p.answers = append(p.answers, tc.first)
					}
					inc, err = release(t, restart(), st, id)
					attempts++
				}
				entries := trail(t, st, id)
				cloudAnswerOnlyInTheLog(t, inc, entries)
				if err != nil || len(p.asked) != attempts || retryRecords(entries) != 1 {
					t.Fatalf("release: %v, attempts %d, retry records %d", err, len(p.asked), retryRecords(entries))
				}
				if result == "recovered" {
					if inc.State.Halted() || inc.Successor.Outcome != types.SuccessorReleased || len(p.released) != 1 {
						t.Fatalf("successful retry: %s, record %+v", inc.State, inc.Successor)
					}
					return
				}
				if inc.State != types.StateNeedsHuman || inc.Successor.Outcome != types.SuccessorHandedOver || len(p.released) != 0 || p.cordonedNode(successorNodeName) || !auditHas(entries, "successor-needs-operator", unconfirmedSuccessorHandover("n1", "train", id).message()) {
					t.Fatalf("handover: %s, record %+v", inc.State, inc.Successor)
				}
			})
		}
	}
}
