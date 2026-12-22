// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// releasingPlatform answers each release with the next of answers, then with
// nil, and keeps what every call asked for.
type releasingPlatform struct {
	*successorPlatform
	answers []func(cloud.Successor) error
	asked   []cloud.Successor
	// hang holds a release until its context ends.
	hang bool
}

func (p *releasingPlatform) ReleaseSuccessor(ctx context.Context, s cloud.Successor) error {
	p.asked = append(p.asked, s)
	if p.hang {
		<-ctx.Done()
		return ctx.Err()
	}
	if len(p.answers) == 0 {
		return p.successorPlatform.ReleaseSuccessor(ctx, s)
	}
	answer := p.answers[0]
	p.answers = p.answers[1:]
	return answer(s)
}

func unreadPool(cloud.Successor) error { return errors.New("503 UnauthorizedOperation i-0secret") }

// leavingPool is a pool whose successor is leaving it; the provider noted the
// machine's name.
func leavingPool(s cloud.Successor) error {
	s.State = map[string]string{"members": s.State["members"], "leaving": "i-new"}
	return &addfirst.SuccessorLeaving{Successor: s, Cause: errors.New("successor i-0secret is leaving")}
}

// abandonedReplacement is an open incident whose replacement created a
// successor and was cancelled before the old machine's delete.
func abandonedReplacement(t *testing.T, gce bool, answers ...func(cloud.Successor) error) (*Controller, *sqlite.Store, *releasingPlatform, string) {
	t.Helper()
	sp := newSuccessorPlatform()
	sp.gce = gce
	c, st, _ := successorFixture(t, recoverymode.Automatic, sp, "")
	p := &releasingPlatform{successorPlatform: sp, answers: answers}
	c.platform = p
	id := openOn(t, c, "n1")
	inc := mustIncident(t, st, id)
	provider := "aws:///zone/i-n1"
	if gce {
		provider = "gce://project/zone/i-n1"
	}
	inc.CloudIdentity = &cloud.NodeIdentity{InstanceID: "i-n1", ProviderID: provider}
	sp.created = time.Now()
	rec := &types.SuccessorRecord{Successor: cloud.Successor{Operation: successorOperation(inc), Instance: "i-old", Pool: "train",
		Phase: cloud.SuccessorCreated, ProviderID: "aws:///zone/i-" + successorNodeName, State: map[string]string{"members": "4"}, RequestedAt: time.Now()}, Node: successorNodeName}
	if err := c.saveSuccessor(t.Context(), inc, rec, "successor-requested", "fixture"); err != nil {
		t.Fatal(err)
	}
	return c, st, p, id
}

func release(t *testing.T, c *Controller, st *sqlite.Store, id string) (*types.Incident, error) {
	t.Helper()
	err := c.releaseSuccessor(t.Context(), mustIncident(t, st, id), "cancelled")
	return mustIncident(t, st, id), err
}

func retryRecords(entries []*types.AuditEntry) int {
	n := 0
	for _, e := range entries {
		if e.Action == "successor-retrying" {
			n++
		}
	}
	return n
}

// cloudAnswerOnlyInDetails fails when the cloud's error is in the record or
// in a result of the trail: only a record's detail, which the API withholds
// from ordinary readers, keeps it.
func cloudAnswerOnlyInDetails(t *testing.T, inc *types.Incident, entries []*types.AuditEntry) {
	t.Helper()
	text := inc.Successor.Reason
	for _, e := range entries {
		text += "\n" + e.Result
	}
	if strings.Contains(text, "i-0secret") || strings.Contains(text, "UnauthorizedOperation") {
		t.Fatalf("the cloud's answer is in the incident: %s", text)
	}
}

// startedAgo moves the start of a failing cleanup back.
func startedAgo(t *testing.T, c *Controller, st *sqlite.Store, id string, ago time.Duration) {
	t.Helper()
	inc := mustIncident(t, st, id)
	rec := inc.Successor.Clone()
	at := rec.CleanupFailedAt.Add(-ago)
	rec.CleanupFailedAt = &at
	if err := c.saveSuccessor(t.Context(), inc, rec, "fixture", "time passed"); err != nil {
		t.Fatal(err)
	}
}

// Reads of the pool that fail are tried again: the new machine is removed
// once they work, and nobody is called meanwhile.
func TestCancelledReplacementOnGKERetriesFailedReads(t *testing.T) {
	c, st, p, id := abandonedReplacement(t, true, unreadPool, unreadPool)
	var since time.Time
	for i := range 2 {
		inc, err := release(t, c, st, id)
		if err == nil || !inc.Successor.Open() || inc.State.Halted() || inc.Successor.CleanupFailedAt == nil {
			t.Fatalf("release %d = %v, successor %+v in %s; want it open, to be retried", i, err, inc.Successor, inc.State)
		}
		if i == 0 {
			since = *inc.Successor.CleanupFailedAt
		} else if !inc.Successor.CleanupFailedAt.Equal(since) {
			t.Fatalf("the clock moved from %s to %s", since, inc.Successor.CleanupFailedAt)
		}
		cloudAnswerOnlyInDetails(t, inc, trail(t, st, id))
	}
	if n := retryRecords(trail(t, st, id)); n != 1 {
		t.Fatalf("%d records of the retry, want one%s", n, dump(trail(t, st, id)))
	}
	inc, err := release(t, c, st, id)
	if err != nil || inc.Successor.Outcome != types.SuccessorReleased || len(p.released) != 1 || inc.State.Halted() {
		t.Fatalf("release = %v, successor %+v in %s, released %d; want the successor removed", err, inc.Successor, inc.State, len(p.released))
	}
}

// Reads that fail until the limit end with an operator, the hold on the new
// node released; a restart in between does not start the limit again.
func TestCancelledReplacementOnGKEEndsWithAnOperatorAtTheLimit(t *testing.T) {
	for name, tc := range map[string]struct {
		answer func(cloud.Successor) error
		want   func(id string) string
	}{
		"unread": {unreadPool, func(id string) string {
			return "KubeNeuron could not confirm that the replacement node for n1 was removed from pool train. The pool may not have the planned number of nodes; a node more than planned can be billed. Check which machines remain in pool train and its size, then run " + settlementCommand(id)
		}},
		"leaving": {leavingPool, func(id string) string {
			return "The new machine that KubeNeuron added to pool train as a replacement for node n1 is leaving the pool or has left it, and KubeNeuron could not confirm that it is deleted. It may still be running and billed. Find the new machine with your cloud provider, and delete it if nothing needs it. Then run " + settlementCommand(id)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			c, st, p, id := abandonedReplacement(t, true, tc.answer, tc.answer, tc.answer)
			if _, err := release(t, c, st, id); err == nil {
				t.Fatal("the failed release reported no error")
			}
			startedAgo(t, c, st, id, removeFirstDeadline-time.Minute)
			if inc, err := release(t, c, st, id); err == nil || !inc.Successor.Open() {
				t.Fatalf("release = %v, successor %+v; want it open a minute before the limit", err, inc.Successor)
			}
			startedAgo(t, c, st, id, 2*time.Minute)

			live := safety.Limits{MaxConcurrentRemediations: 8, MaxConcurrentReboots: 8}
			restarted := New(st, st, nil, safety.NewGate(live), safety.NewFlapDetector(100, time.Hour), p, nil, &recordingNotifier{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
			inc, err := release(t, restarted, st, id)
			if err != nil {
				t.Fatal(err)
			}
			if s := inc.Successor; inc.State != types.StateNeedsHuman || s.Outcome != types.SuccessorHandedOver || s.Reason != tc.want(id) {
				t.Fatalf("state = %s, successor %+v; want it with a person, saying %q", inc.State, s, tc.want(id))
			}
			cloudAnswerOnlyInDetails(t, inc, trail(t, st, id))
			if len(p.released) != 0 || p.cordonedNode(successorNodeName) {
				t.Fatalf("released %d, cordoned %t; want the new node left as it was", len(p.released), p.cordonedNode(successorNodeName))
			}
		})
	}
}

// What the provider noted about a successor that is leaving is kept, and
// given back to it on the next pass.
func TestCancelledReplacementFollowsALeavingSuccessor(t *testing.T) {
	remains := func(cloud.Successor) error {
		return fmt.Errorf("%w: %w", cloud.ErrNeedsOperator, addfirst.ErrSuccessorRemains)
	}
	for _, gone := range []bool{true, false} {
		t.Run(fmt.Sprintf("gone=%t", gone), func(t *testing.T) {
			answers := []func(cloud.Successor) error{unreadPool, leavingPool, leavingPool}
			if !gone {
				answers = append(answers, remains)
			}
			c, st, p, id := abandonedReplacement(t, true, answers...)
			var since time.Time
			for i := range 3 {
				inc, err := release(t, c, st, id)
				if err == nil || !inc.Successor.Open() {
					t.Fatalf("release = %v, successor %+v; want it open", err, inc.Successor)
				}
				if i == 0 {
					since = *inc.Successor.CleanupFailedAt
				} else if !inc.Successor.CleanupFailedAt.Equal(since) {
					t.Fatalf("the clock moved from %s to %s", since, inc.Successor.CleanupFailedAt)
				}
			}
			if n := retryRecords(trail(t, st, id)); n != 2 {
				t.Fatalf("%d records of the retry, want one per cause%s", n, dump(trail(t, st, id)))
			}
			inc, err := release(t, c, st, id)
			if err != nil {
				t.Fatal(err)
			}
			if got := p.asked[len(p.asked)-1].State; got["leaving"] != "i-new" || got["members"] != "4" {
				t.Fatalf("the last release was asked with state %v", got)
			}
			if gone {
				if inc.Successor.Outcome != types.SuccessorReleased {
					t.Fatalf("successor %+v, want it released", inc.Successor)
				}
			} else if s := inc.Successor; s.Outcome != types.SuccessorHandedOver || !strings.Contains(s.Reason, "It may still be running and billed.") || inc.State != types.StateNeedsHuman {
				t.Fatalf("successor %+v in %s, want it with a person", s, inc.State)
			}
		})
	}
}

// A machine that a poll of the request could not read counts against the same
// limit: the release is not reached.
func TestCancelledRequestOnGKEThatCannotBePolledHasTheLimit(t *testing.T) {
	c, st, p, id := abandonedReplacement(t, true)
	inc := mustIncident(t, st, id)
	rec := inc.Successor.Clone()
	rec.Phase, rec.ProviderID, rec.Node = cloud.SuccessorRequested, "", ""
	if err := c.saveSuccessor(t.Context(), inc, rec, "fixture", "requested"); err != nil {
		t.Fatal(err)
	}
	p.prepareErrs = 2
	inc, err := release(t, c, st, id)
	if err == nil || inc.Successor.CleanupFailedAt == nil {
		t.Fatalf("release = %v, successor %+v; want the failure recorded", err, inc.Successor)
	}
	overdueNow(t)
	inc, err = release(t, c, st, id)
	if err != nil || inc.Successor.Outcome != types.SuccessorHandedOver || len(p.asked) != 0 {
		t.Fatalf("release = %v, successor %+v, %d releases; want it with an operator", err, inc.Successor, len(p.asked))
	}
}

// A cloud API that never answers uses up the pass's time and still starts the
// clock; a controller that is stopping records nothing.
func TestCancelledReplacementOnGKEWithAHangingAPI(t *testing.T) {
	for _, stopping := range []bool{false, true} {
		t.Run(fmt.Sprintf("stopping=%t", stopping), func(t *testing.T) {
			c, st, p, id := abandonedReplacement(t, true)
			p.hang = true
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			if stopping {
				ctx, cancel = context.WithCancel(t.Context())
				time.AfterFunc(50*time.Millisecond, cancel)
			}
			defer cancel()
			if err := c.releaseSuccessor(ctx, mustIncident(t, st, id), "cancelled"); err == nil {
				t.Fatal("the release that got no answer reported no error")
			}
			if s := mustIncident(t, st, id).Successor; !s.Open() || (s.CleanupFailedAt == nil) != stopping {
				t.Fatalf("successor %+v after stopping=%t", s, stopping)
			}
		})
	}
}

// On EKS and AKS a failed release is retried without a limit, as before.
func TestCancelledReplacementElsewhereRetriesWithoutALimit(t *testing.T) {
	overdueNow(t)
	c, st, _, id := abandonedReplacement(t, false, slices.Repeat([]func(cloud.Successor) error{unreadPool}, 3)...)
	for range 3 {
		inc, err := release(t, c, st, id)
		if err == nil || !inc.Successor.Open() || inc.Successor.CleanupFailedAt != nil || retryRecords(trail(t, st, id)) != 0 {
			t.Fatalf("release = %v, successor %+v; want it open and nothing recorded", err, inc.Successor)
		}
	}
}
