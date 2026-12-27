// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// refusingInterruptionPlatform answers the n-th release of a cordon with
// release(n), counting from 1; nil takes it.
type refusingInterruptionPlatform struct {
	*interruptionPlatform
	releases int
	release  func(n int) error
}

func (p *refusingInterruptionPlatform) ReleaseCordonOwners(ctx context.Context, node string, owners []string) (bool, int, error) {
	p.releases++
	if err := p.release(p.releases); err != nil {
		return false, 0, err
	}
	return p.interruptionPlatform.ReleaseCordonOwners(ctx, node, owners)
}

// endedInterruptionFixture is a cloud interruption of n1 that cordoned the
// node and whose notice is gone, on a platform that answers the release of
// its cordon with release, with the controller log in a buffer.
func endedInterruptionFixture(t *testing.T, release func(int) error) (*Controller, *sqlite.Store, string, *recordingNotifier, *bytes.Buffer) {
	t.Helper()
	c, st, plat, _ := interruptionFixture(t, interruptionEngine(t, recoverymode.Automatic, autoSettings()), liveLimits(), 1)
	ctx := context.Background()
	plat.announce(spotNotice("n1", time.Time{}))
	c.pollInterruptions(ctx)
	id := interruptionIncident(t, st, "n1").ID
	settle(t, c, st, id)
	plat.announce()
	c.platform = &refusingInterruptionPlatform{interruptionPlatform: plat, release: release}
	notifier := &recordingNotifier{}
	c.notifier = notifier
	var logs bytes.Buffer
	c.log = slog.New(slog.NewTextHandler(&logs, nil))
	return c, st, id, notifier, &logs
}

const endedReleaseFailedLine = "could not release an ended interruption's cordon"

// An interruption that ended while the Kubernetes API keeps refusing to
// release its cordon stays open, and the node stays cordoned. After three
// refused tries in a row an operator is told once, with the incident, again
// after a restart; the release is tried again, and the incident closes once
// it goes through. The API server's answer is logged once, and with the
// notice, and goes nowhere else.
func TestARefusedReleaseOfAnEndedInterruptionIsReportedOnce(t *testing.T) {
	refused := true
	c, st, id, notifier, logs := endedInterruptionFixture(t, func(int) error {
		if refused {
			return errRefusedNodeChange
		}
		return nil
	})
	ctx := context.Background()
	for range abandonedReleaseNoticeAfter - 1 {
		c.pollInterruptions(ctx)
	}
	if kept := nodeKept(notifier); len(kept) != 0 {
		t.Fatalf("notices %+v after %d refused passes, want none yet", kept, abandonedReleaseNoticeAfter-1)
	}
	for range abandonedReleaseNoticeAfter + 2 {
		c.pollInterruptions(ctx)
	}
	kept := nodeKept(notifier)
	if len(kept) != 1 || kept[0].Node != "n1" || kept[0].IncidentID != id || kept[0].Message != interruptionKeptMessage("n1", id) {
		t.Fatalf("notices %+v, want one node_kept for n1 of %s", kept, id)
	}
	if !strings.Contains(kept[0].Message, "node n1 could not be uncordoned and stays cordoned") {
		t.Fatalf("notice %q does not say that the node stays cordoned", kept[0].Message)
	}
	if inc := mustIncident(t, st, id); inc.State.Halted() {
		t.Fatalf("state %s, want the incident open while its cordon stays", inc.State)
	}
	if n := strings.Count(logs.String(), endedReleaseFailedLine); n != 1 {
		t.Fatalf("the refused release was logged %d times, want once:\n%s", n, logs)
	}
	if n := strings.Count(logs.String(), "keep-pool-7"); n != 2 {
		t.Fatalf("the API server's answer was logged %d times, want with the first refusal and the notice:\n%s", n, logs)
	}
	if notifier.hasMessage("keep-pool-7") {
		t.Fatal("a notice carries the API server's answer")
	}

	c.cordonReported = cordonReportedKeys{}
	c.failedReleases = failedReleases{}
	c.logOnce = newLogOnce(4096)
	for range abandonedReleaseNoticeAfter {
		c.pollInterruptions(ctx)
	}
	if kept := nodeKept(notifier); len(kept) != 2 {
		t.Fatalf("notices %+v after a restart, want the second one", kept)
	}

	refused = false
	c.pollInterruptions(ctx)
	if inc := mustIncident(t, st, id); inc.State != types.StateResolved {
		t.Fatalf("state %s, want resolved as ended once the release went through", inc.State)
	}
}

// Only a refusal counts. A release that failed before the API answered is
// never reported on its own and is logged on every pass, as before; between
// two refusals it neither counts nor starts the count again.
func TestOnlyRefusedReleasesOfAnEndedInterruptionCount(t *testing.T) {
	t.Run("never answered", func(t *testing.T) {
		c, _, _, notifier, logs := endedInterruptionFixture(t, func(int) error { return errUnansweredNodeChange })
		for range 3 * abandonedReleaseNoticeAfter {
			c.pollInterruptions(context.Background())
		}
		if kept := nodeKept(notifier); len(kept) != 0 {
			t.Fatalf("notices %+v, want none while the write is never answered", kept)
		}
		if n := strings.Count(logs.String(), endedReleaseFailedLine); n != 3*abandonedReleaseNoticeAfter {
			t.Fatalf("the failed release was logged %d times, want on each of %d passes", n, 3*abandonedReleaseNoticeAfter)
		}
	})
	t.Run("between refusals", func(t *testing.T) {
		c, _, _, notifier, _ := endedInterruptionFixture(t, func(n int) error {
			if n%2 == 0 {
				return errUnansweredNodeChange
			}
			return errRefusedNodeChange
		})
		for range 2*abandonedReleaseNoticeAfter - 2 {
			c.pollInterruptions(context.Background())
		}
		if kept := nodeKept(notifier); len(kept) != 0 {
			t.Fatalf("notices %+v after %d refusals, want none yet", kept, abandonedReleaseNoticeAfter-1)
		}
		c.pollInterruptions(context.Background())
		if kept := nodeKept(notifier); len(kept) != 1 {
			t.Fatalf("notices %+v, want one after %d refusals with unanswered passes between them", kept, abandonedReleaseNoticeAfter)
		}
	})
}

// A release that goes through starts the count again.
func TestAnEndedInterruptionsReleaseThatGoesThroughEndsTheCount(t *testing.T) {
	c, st, id, notifier, _ := endedInterruptionFixture(t, func(n int) error {
		if n < abandonedReleaseNoticeAfter {
			return errRefusedNodeChange
		}
		return nil
	})
	for range abandonedReleaseNoticeAfter {
		c.pollInterruptions(context.Background())
	}
	if inc := mustIncident(t, st, id); inc.State != types.StateResolved {
		t.Fatalf("state %s, want resolved as ended", inc.State)
	}
	if kept := nodeKept(notifier); len(kept) != 0 {
		t.Fatalf("notices %+v, want none", kept)
	}
	if n := c.failedReleases.add("n1", endedInterruptionRefusals+id); n != 1 {
		t.Fatalf("the count after the release that went through is %d, want it started again", n-1)
	}
}

// A notice that could not be sent is sent on a later pass.
func TestAnUnsentEndedInterruptionNoticeIsSentOnALaterPass(t *testing.T) {
	c, _, _, _, _ := endedInterruptionFixture(t, refusedAlways)
	notifier := &failingNotifier{fail: 1}
	c.notifier = notifier
	checkAlertRetry(t, c, notifier, abandonedReleaseNoticeAfter, func() { c.pollInterruptions(context.Background()) })
	if kept := nodeKept(&notifier.recordingNotifier); len(kept) != 1 {
		t.Fatalf("notices %+v, want the refused one sent once on a later pass", kept)
	}
}
