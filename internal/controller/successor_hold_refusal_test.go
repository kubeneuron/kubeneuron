// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// errRefusedNodeChange is a change to n9 the Kubernetes API answered and did
// not take: its answer can be an admission policy's own message.
var errRefusedNodeChange = fmt.Errorf("%w (%w)",
	errors.New(`nodes "n9" is forbidden: ValidatingAdmissionPolicy 'keep-pool-7' denied request: owner-team-x`),
	platform.ErrNodeChangeRefused)

// errUnansweredNodeChange is a change to n9 that failed before the API
// server answered the write.
var errUnansweredNodeChange = errors.New("reading n9 before changing its cordon: etcd is not ready")

// refusingSuccessorPlatform answers the n-th cordon and the n-th release of
// a cordon with cordon(n) and release(n), counting from 1; nil takes the
// change.
type refusingSuccessorPlatform struct {
	*successorPlatform
	cordons, releases int
	cordon, release   func(n int) error
}

func (p *refusingSuccessorPlatform) CordonForOwner(ctx context.Context, node, owner, reason string) error {
	p.cordons++
	if p.cordon != nil {
		if err := p.cordon(p.cordons); err != nil {
			return err
		}
	}
	return p.successorPlatform.CordonForOwner(ctx, node, owner, reason)
}

func (p *refusingSuccessorPlatform) ReleaseCordonOwners(ctx context.Context, node string, owners []string) (bool, int, error) {
	p.releases++
	if p.release != nil {
		if err := p.release(p.releases); err != nil {
			return false, 0, err
		}
	}
	return p.successorPlatform.ReleaseCordonOwners(ctx, node, owners)
}

func refusedAlways(int) error { return errRefusedNodeChange }

// successorRefusal is how the sweep of inc-7's abandoned successor n9 meets
// a refused change to n9, and the notice it must send.
type successorRefusal struct {
	name string
	// busy: a workload runs on n9; releaseErr: the cloud's answer to the
	// removal.
	busy       bool
	releaseErr error
	cordon     bool
	message    string
}

func successorRefusals() []successorRefusal {
	return []successorRefusal{
		{name: "cordon refused", cordon: true, message: successorCordonKeptMessage("n9", "train", "inc-7")},
		{name: "release refused, workload on the node", busy: true,
			message: successorReleaseKeptMessage("n9", "train", "inc-7")},
	}
}

// refusedSuccessorFixture is a halted incident whose created successor n9
// must go, on a platform that answers n9's cordon changes as tc says, with the
// controller log in a buffer.
func refusedSuccessorFixture(t *testing.T, tc successorRefusal, answer func(int) error) (*Controller, *refusingSuccessorPlatform, *recordingNotifier, *bytes.Buffer) {
	t.Helper()
	p := newSuccessorPlatform()
	c, st, notifier := successorFixture(t, recoverymode.Automatic, p, "")
	p.created, p.successorWorkload, p.releaseErr = time.Now(), tc.busy, tc.releaseErr
	rp := &refusingSuccessorPlatform{successorPlatform: p}
	if tc.cordon {
		rp.cordon = answer
	} else {
		rp.release = answer
	}
	c.platform = rp
	if err := st.CreateIncident(context.Background(), keptIncident(types.StateNeedsHuman, cloud.SuccessorCreated, "aws:///zone/i-n9", "n9")); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	c.log = slog.New(slog.NewTextHandler(&logs, nil))
	return c, rp, notifier, &logs
}

// nodeKept is the node_kept notices sent.
func nodeKept(r *recordingNotifier) []notify.NotifyEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []notify.NotifyEvent
	for _, ev := range r.events {
		if ev.Kind == notify.EventNodeKept {
			out = append(out, ev)
		}
	}
	return out
}

const sweepFailedLine = "removing an abandoned successor failed; retrying"

// An abandoned successor whose node the Kubernetes API keeps refusing to
// cordon, or to give back after the cordon, stays as it is. After three
// refused sweeps in a row an operator is told once what stays, again after a
// restart; the operation stays open and every sweep tries again. The API
// server's answer is logged once, and with the notice, and goes nowhere else.
func TestARefusedChangeToAnAbandonedSuccessorsNodeIsReportedOnce(t *testing.T) {
	for _, tc := range successorRefusals() {
		t.Run(tc.name, func(t *testing.T) {
			c, p, notifier, logs := refusedSuccessorFixture(t, tc, refusedAlways)
			ctx := context.Background()
			for range abandonedReleaseNoticeAfter - 1 {
				c.sweepSuccessors(ctx)
			}
			if kept := nodeKept(notifier); len(kept) != 0 {
				t.Fatalf("notices %+v after %d refused sweeps, want none yet", kept, abandonedReleaseNoticeAfter-1)
			}
			for range abandonedReleaseNoticeAfter + 2 {
				c.sweepSuccessors(ctx)
			}
			kept := nodeKept(notifier)
			if len(kept) != 1 || kept[0].Node != "n9" || kept[0].IncidentID != "inc-7" || kept[0].Message != tc.message {
				t.Fatalf("notices %+v, want one node_kept for n9 of inc-7 saying %q", kept, tc.message)
			}
			if got := mustIncident(t, c.store.(*sqlite.Store), "inc-7").Successor; !got.Open() || len(p.released) != 0 {
				t.Fatalf("successor %+v, released %v; want the operation open and nothing removed", got, p.released)
			}
			if handed := successorKept(notifier, "inc-7"); len(handed) != 0 {
				t.Fatalf("hand-overs %+v; want none while the node's cordon is not settled", handed)
			}
			if tc.cordon == p.cordonedNode("n9") {
				t.Fatalf("n9 holders %v; want n9 cordoned only when the release was refused", p.cordoned["n9"])
			}
			if n := strings.Count(logs.String(), sweepFailedLine); n != 1 {
				t.Fatalf("the refused sweep was logged %d times, want once:\n%s", n, logs)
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
				c.sweepSuccessors(ctx)
			}
			if kept := nodeKept(notifier); len(kept) != 2 {
				t.Fatalf("notices %+v after a restart, want the second one", kept)
			}
		})
	}
}

// Only a refusal counts. A change that failed before the API answered says
// nothing about the write: on its own it is never reported and is logged on
// every sweep, as before; between two refusals it neither counts nor starts
// the count again.
func TestOnlyRefusedSuccessorSweepsCount(t *testing.T) {
	for _, tc := range successorRefusals() {
		t.Run(tc.name+"/never answered", func(t *testing.T) {
			c, _, notifier, logs := refusedSuccessorFixture(t, tc, func(int) error { return errUnansweredNodeChange })
			for range 3 * abandonedReleaseNoticeAfter {
				c.sweepSuccessors(context.Background())
			}
			if kept := nodeKept(notifier); len(kept) != 0 {
				t.Fatalf("notices %+v, want none while the write is never answered", kept)
			}
			if n := strings.Count(logs.String(), sweepFailedLine); n != 3*abandonedReleaseNoticeAfter {
				t.Fatalf("the failed sweep was logged %d times, want on each of %d sweeps", n, 3*abandonedReleaseNoticeAfter)
			}
		})
		t.Run(tc.name+"/between refusals", func(t *testing.T) {
			c, _, notifier, _ := refusedSuccessorFixture(t, tc, func(n int) error {
				if n%2 == 0 {
					return errUnansweredNodeChange
				}
				return errRefusedNodeChange
			})
			for range 2*abandonedReleaseNoticeAfter - 2 {
				c.sweepSuccessors(context.Background())
			}
			if kept := nodeKept(notifier); len(kept) != 0 {
				t.Fatalf("notices %+v after %d refusals, want none yet", kept, abandonedReleaseNoticeAfter-1)
			}
			c.sweepSuccessors(context.Background())
			if kept := nodeKept(notifier); len(kept) != 1 {
				t.Fatalf("notices %+v, want one after %d refusals with unanswered sweeps between them", kept, abandonedReleaseNoticeAfter)
			}
		})
	}
}

// A sweep that goes through ends the count with the operation.
func TestASuccessorSweepThatGoesThroughEndsTheCount(t *testing.T) {
	for _, tc := range successorRefusals() {
		t.Run(tc.name, func(t *testing.T) {
			c, _, notifier, _ := refusedSuccessorFixture(t, tc, func(n int) error {
				if n < abandonedReleaseNoticeAfter {
					return errRefusedNodeChange
				}
				return nil
			})
			for range abandonedReleaseNoticeAfter {
				c.sweepSuccessors(context.Background())
			}
			if got := mustIncident(t, c.store.(*sqlite.Store), "inc-7").Successor; got.Open() {
				t.Fatalf("successor %+v; want the operation ended once the change went through", got)
			}
			if kept := nodeKept(notifier); len(kept) != 0 {
				t.Fatalf("notices %+v, want none", kept)
			}
			if n := c.failedReleases.add("inc-7", successorSweepRefusals); n != 1 {
				t.Fatalf("the count after the sweep that went through is %d, want it started again", n-1)
			}
		})
	}
}

// A successor whose cordon was refused and then went through, and whose
// release is refused after it, stays cordoned: that is a new state of the
// node, and an operator is told of it as well.
func TestARefusedReleaseAfterARefusedCordonIsReportedToo(t *testing.T) {
	tc := successorRefusals()[1]
	c, p, notifier, _ := refusedSuccessorFixture(t, tc, refusedAlways)
	p.cordon = func(n int) error {
		if n <= abandonedReleaseNoticeAfter {
			return errRefusedNodeChange
		}
		return nil
	}
	for range abandonedReleaseNoticeAfter + 3 {
		c.sweepSuccessors(context.Background())
	}
	kept := nodeKept(notifier)
	if len(kept) != 2 || kept[0].Message != successorCordonKeptMessage("n9", "train", "inc-7") ||
		kept[1].Message != successorReleaseKeptMessage("n9", "train", "inc-7") {
		t.Fatalf("notices %+v, want the refused cordon's and then the refused release's", kept)
	}
}

// The words of the two notices a person acts on. A try that was refused is
// made again about a minute later, not on the next pass.
func TestSuccessorKeptNoticesSayWhenKubeNeuronTriesAgain(t *testing.T) {
	const again = "While the replacement is abandoned, KubeNeuron tries again about once a minute, or less often when other calls that failed are waiting too. " +
		"Find out why KubeNeuron's change to the Node does not go through (the controller log has the last answer of the API server) and remove the cause. "
	for _, tc := range []struct{ name, got, want string }{
		{"cordon", successorCordonKeptMessage("n9", "train", "inc-7"),
			"KubeNeuron added node n9 to pool train as a replacement for incident inc-7 and has abandoned the replacement. " +
				"KubeNeuron could not cordon the node, so it has not removed it: the node stays in the pool, can take new pods, and is billed. " +
				again + "Until then, check pool train."},
		{"release", successorReleaseKeptMessage("n9", "train", "inc-7"),
			"KubeNeuron added node n9 to pool train as a replacement for incident inc-7 and has abandoned the replacement. " +
				"KubeNeuron cordoned the node to remove it, stopped because a workload runs on it, the machine it replaces is gone, or the cloud did not confirm the removal, and could not release its cordon: the node stays cordoned and may still be billed. " +
				"KubeNeuron does not evict the pods on it. " +
				again + "Until then, check pool train and decide whether this node stays."},
	} {
		if tc.got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, tc.got, tc.want)
		}
	}
}

// A notice that could not be sent is sent on a later sweep.
func TestAnUnsentSuccessorKeptNoticeIsSentOnALaterSweep(t *testing.T) {
	c, _, _, _ := refusedSuccessorFixture(t, successorRefusals()[0], refusedAlways)
	notifier := &failingNotifier{fail: 1}
	c.notifier = notifier
	checkAlertRetry(t, c, notifier, abandonedReleaseNoticeAfter, func() { c.sweepSuccessors(context.Background()) })
	if kept := nodeKept(&notifier.recordingNotifier); len(kept) != 1 {
		t.Fatalf("notices %+v, want the refused one sent once on a later sweep", kept)
	}
}

func TestCleanupHandoverSurvivesCordonRefusal(t *testing.T) {
	for _, refusals := range []int{1, 3} {
		t.Run(fmt.Sprint(refusals), func(t *testing.T) {
			c, p, n, _ := refusedSuccessorFixture(t, successorRefusal{releaseErr: errors.Join(cloud.ErrNeedsOperator, errors.New("unconfirmed removal"))}, func(i int) error {
				if i <= refusals {
					return errRefusedNodeChange
				}
				return nil
			})
			st := c.store.(*sqlite.Store)
			ctx := t.Context()
			c.sweepSuccessors(ctx)
			first := mustIncident(t, st, "inc-7").Successor.Outcome
			p.releaseErr = nil
			c = restartWith(t, c, st, p)
			for range 4 {
				c.sweepSuccessors(ctx)
				c.sweepSuccessorNotices(ctx)
				if p.cordonedNode("n9") {
					c.reconcileSuccessorRelease(ctx, nil, platform.CordonedNode{Name: "n9"}, successorReleaseOwner("inc-7"), "inc-7")
				}
			}
			notices := len(successorKept(n, "inc-7")) + len(successorKept(c.notifier.(*recordingNotifier), "inc-7"))
			last := mustIncident(t, st, "inc-7").Successor.Outcome
			if first != types.SuccessorHandedOver || last != first || notices != 1 || len(p.released) != 0 || p.releases != refusals+1 || p.cordonedNode("n9") {
				t.Fatalf("outcome %q -> %q, notices=%d removals=%d uncordon attempts=%d", first, last, notices, len(p.released), p.releases)
			}
		})
	}
}
