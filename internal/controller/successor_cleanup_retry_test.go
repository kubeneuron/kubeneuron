// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/platform"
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
	// workloadErrs: transient failures before the workloads are listed.
	workloadErrs int
	// unlisted: a poll of the request does not see the new machine yet.
	unlisted bool
}

func (p *releasingPlatform) PrepareSuccessor(ctx context.Context, pin cloud.NodeIdentity, s cloud.Successor) (cloud.Successor, error) {
	if p.unlisted {
		return s, nil
	}
	return p.successorPlatform.PrepareSuccessor(ctx, pin, s)
}

func (p *releasingPlatform) NodeWorkloads(ctx context.Context, node string) ([]platform.Workload, error) {
	if p.workloadErrs > 0 {
		p.workloadErrs--
		return nil, errors.New("the Pod list timed out")
	}
	return p.successorPlatform.NodeWorkloads(ctx, node)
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

// cloudAnswerOnlyInTheLog fails when the cloud's error is in the record or
// anywhere in the trail, the withheld details included.
func cloudAnswerOnlyInTheLog(t *testing.T, inc *types.Incident, entries []*types.AuditEntry) {
	t.Helper()
	text := inc.Successor.Reason
	for _, e := range entries {
		text += "\n" + e.Result + " " + fmt.Sprint(e.Params)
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
		cloudAnswerOnlyInTheLog(t, inc, trail(t, st, id))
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

			restarted := restartCleanup(st, p)
			inc, err := release(t, restarted, st, id)
			if err != nil {
				t.Fatal(err)
			}
			if s := inc.Successor; inc.State != types.StateNeedsHuman || s.Outcome != types.SuccessorHandedOver || s.Reason != tc.want(id) {
				t.Fatalf("state = %s, successor %+v; want it with a person, saying %q", inc.State, s, tc.want(id))
			}
			cloudAnswerOnlyInTheLog(t, inc, trail(t, st, id))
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

// An EKS group whose desired size stays raised after the cloud refused its
// launch is handed over with that cause and the way back; any other release
// that needs a person keeps the general words.
func TestARaisedGroupIsHandedOverWithItsCause(t *testing.T) {
	for name, tc := range map[string]struct {
		cause error
		want  func(id string) string
	}{
		"raised": {&addfirst.DesiredRaised{Group: "eks-train", Before: "4"}, func(id string) string {
			return "The cloud refused the new node, and the desired size of Auto Scaling group eks-train is still above 4, its size before KubeNeuron's request. KubeNeuron does not lower it. The group can still launch a machine, which can be billed. " +
				"Check the group for a machine that is being launched or was launched. If there is none, set the desired size back to 4. If there is one, decide which machine to remove before you lower the size: lowering the desired size alone lets Auto Scaling choose the machine. Then run " + settlementCommand(id)
		}},
		"other": {errors.New("503 UnauthorizedOperation i-0secret"), func(id string) string {
			return "KubeNeuron could not confirm that the replacement node for n1 was removed from pool train. The pool may not have the planned number of nodes; a node more than planned can be billed. Check which machines remain in pool train and its size, then run " + settlementCommand(id)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			c, st, p, id := abandonedReplacement(t, false, func(cloud.Successor) error { return fmt.Errorf("%w: %w", cloud.ErrNeedsOperator, tc.cause) })
			unseen(t, c, st, id, cloud.SuccessorRequested)
			p.unlisted = true
			inc, err := release(t, c, st, id)
			if err != nil || inc.State != types.StateNeedsHuman || inc.Successor.Outcome != types.SuccessorHandedOver || inc.Successor.Reason != tc.want(id) {
				t.Fatalf("release = %v, %s, successor %+v; want %q", err, inc.State, inc.Successor, tc.want(id))
			}
			cloudAnswerOnlyInTheLog(t, inc, trail(t, st, id))
		})
	}
}

// firstSeen is a release that is the first to see the new machine.
func firstSeen(s cloud.Successor) error {
	s.Phase, s.ProviderID = cloud.SuccessorCreated, "aws:///zone/i-"+successorNodeName
	return &addfirst.SuccessorUnchecked{Successor: s}
}

// unseen takes the incident's successor back to before a poll identified it.
func unseen(t *testing.T, c *Controller, st *sqlite.Store, id string, phase cloud.SuccessorPhase) {
	t.Helper()
	inc := mustIncident(t, st, id)
	rec := inc.Successor.Clone()
	rec.Phase, rec.ProviderID, rec.Node = phase, "", ""
	if err := c.saveSuccessor(t.Context(), inc, rec, "fixture", string(phase)); err != nil {
		t.Fatal(err)
	}
}

// A machine that the release is the first to see, because the answer to the
// request was lost or because it appeared after the last poll, has its node
// checked for work like any other before it is removed.
func TestCancelledReplacementChecksAMachineThatTheReleaseFound(t *testing.T) {
	for _, phase := range []cloud.SuccessorPhase{cloud.SuccessorPlanned, cloud.SuccessorRequested} {
		for name, tc := range map[string]struct {
			change  func(*releasingPlatform)
			outcome string
			reason  string
		}{
			"idle":    {func(*releasingPlatform) {}, types.SuccessorReleased, ""},
			"no node": {func(p *releasingPlatform) { p.created = time.Time{} }, types.SuccessorReleased, ""},
			"at work": {func(p *releasingPlatform) { p.successorWorkload = true }, types.SuccessorHandedOver, "is running"},
		} {
			t.Run(string(phase)+"/"+name, func(t *testing.T) {
				c, st, p, id := abandonedReplacement(t, true, firstSeen)
				unseen(t, c, st, id, phase)
				p.unlisted = true
				tc.change(p)
				inc, err := release(t, c, st, id)
				if err != nil || inc.Successor.Outcome != tc.outcome || !strings.Contains(inc.Successor.Reason, tc.reason) {
					t.Fatalf("release = %v, successor %+v; want %s", err, inc.Successor, tc.outcome)
				}
				want := 0
				if tc.outcome == types.SuccessorReleased {
					want = 1
				}
				if len(p.released) != want || want == 1 && (p.released[0].Phase != cloud.SuccessorCreated || p.released[0].ProviderID == "") {
					t.Fatalf("released %+v, want %d created successors", p.released, want)
				}
				if held := p.cordonedNode(successorNodeName); held != (name == "idle") {
					t.Fatalf("the new node cordoned: %t", held)
				}
				if inc.Successor.Phase != cloud.SuccessorCreated || inc.Successor.ProviderID == "" {
					t.Fatalf("successor %+v, want the machine recorded", inc.Successor)
				}
			})
		}
	}
}

// A machine that the release returns for another operation, or without its
// identity, is not removed.
func TestCancelledReplacementKeepsAMachineWithoutItsIdentity(t *testing.T) {
	for name, change := range map[string]func(*cloud.Successor){
		"another operation": func(s *cloud.Successor) { s.Operation = "other" },
		"another instance":  func(s *cloud.Successor) { s.Instance = "i-other" },
		"another pool":      func(s *cloud.Successor) { s.Pool = "other" },
		"not created":       func(s *cloud.Successor) { s.Phase = cloud.SuccessorRequested },
		"no provider ID":    func(s *cloud.Successor) { s.ProviderID = "" },
	} {
		t.Run(name, func(t *testing.T) {
			c, st, p, id := abandonedReplacement(t, true, func(s cloud.Successor) error {
				var found *addfirst.SuccessorUnchecked
				errors.As(firstSeen(s), &found)
				change(&found.Successor)
				return found
			})
			unseen(t, c, st, id, cloud.SuccessorRequested)
			p.unlisted = true
			inc, err := release(t, c, st, id)
			if err != nil || inc.Successor.Outcome != types.SuccessorHandedOver || len(p.released) != 0 ||
				inc.Successor.Reason != unidentifiedSuccessorHandover("n1", "train", id).message() {
				t.Fatalf("release = %v, successor %+v, released %+v; want it with an operator", err, inc.Successor, p.released)
			}
		})
	}
}

// While the new node or its workloads cannot be read, nothing is removed.
// An operator gets it at the limit, the hold on the node released.
func TestCancelledReplacementWithoutTheWorkloadCheckRemovesNothing(t *testing.T) {
	for name, fail := range map[string]func(p *releasingPlatform, n int){
		"node":      func(p *releasingPlatform, n int) { p.nodeErrs = n },
		"workloads": func(p *releasingPlatform, n int) { p.workloadErrs = n },
	} {
		for _, gce := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, gce=%t", name, gce), func(t *testing.T) {
				c, st, p, id := abandonedReplacement(t, gce)
				fail(p, 2)
				inc, err := release(t, c, st, id)
				if err == nil || !inc.Successor.Open() || inc.Successor.CleanupFailedAt == nil {
					t.Fatalf("release = %v, successor %+v; want it open", err, inc.Successor)
				}
				overdueNow(t)
				inc, err = release(t, c, st, id)
				if err != nil || inc.Successor.Outcome != types.SuccessorHandedOver || p.cordonedNode(successorNodeName) ||
					inc.Successor.Reason != unconfirmedSuccessorHandover("n1", "train", id).message() {
					t.Fatalf("release = %v, successor %+v; want it with an operator", err, inc.Successor)
				}
				if len(p.asked) != 0 {
					t.Fatalf("%d releases, want none", len(p.asked))
				}
			})
		}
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

func restartCleanup(st *sqlite.Store, p *releasingPlatform) *Controller {
	live := safety.Limits{MaxConcurrentRemediations: 8, MaxConcurrentReboots: 8}
	return New(st, st, nil, safety.NewGate(live), safety.NewFlapDetector(100, time.Hour), p, nil, &recordingNotifier{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// A successful read on the next pass may finish cleanup even after the hour.
// Only another failure at the limit hands it over.
func TestCancelledReplacementCleanupAcrossRestart(t *testing.T) {
	for name, prefix := range map[string]string{
		"EKS": "aws:///zone/i-",
		"AKS": "azure:///subscriptions/sub/resourceGroups/group/providers/Microsoft.Compute/virtualMachineScaleSets/train/virtualMachines/",
	} {
		for _, recovers := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/recovers=%t", name, recovers), func(t *testing.T) {
				c, st, p, id := abandonedReplacement(t, false, unreadPool, unreadPool)
				inc := mustIncident(t, st, id)
				inc.CloudIdentity = &cloud.NodeIdentity{Node: "n1", InstanceID: "1", ProviderID: prefix + "1"}
				inc.Successor.ProviderID = prefix + "2"
				if err := st.UpdateIncident(t.Context(), inc); err != nil {
					t.Fatal(err)
				}
				if !recovers {
					p.answers = append(p.answers, unreadPool)
				}
				inc, err := release(t, c, st, id)
				if err == nil || !inc.Successor.Open() || inc.Successor.CleanupFailedAt == nil {
					t.Fatalf("first failure: %v, successor %+v", err, inc.Successor)
				}
				startedAgo(t, c, st, id, 59*time.Minute)
				c = restartCleanup(st, p)
				since := mustIncident(t, st, id).Successor.CleanupFailedAt
				inc, err = release(t, c, st, id)
				if err == nil || !inc.Successor.Open() || inc.Successor.CleanupFailedAt == nil || !inc.Successor.CleanupFailedAt.Equal(*since) || len(p.released) != 0 {
					t.Fatalf("before the limit: %v, successor %+v, released %d", err, inc.Successor, len(p.released))
				}
				startedAgo(t, c, st, id, 2*time.Minute)
				inc, err = release(t, restartCleanup(st, p), st, id)
				entries := trail(t, st, id)
				cloudAnswerOnlyInTheLog(t, inc, entries)
				if err != nil || len(p.asked) != 3 || retryRecords(entries) != 1 {
					t.Fatalf("last pass: %v, %d release attempts%s", err, len(p.asked), dump(entries))
				}
				if recovers {
					if inc.State.Halted() || inc.Successor.Outcome != types.SuccessorReleased || len(p.released) != 1 {
						t.Fatalf("late success: %s, successor %+v", inc.State, inc.Successor)
					}
				} else if inc.State != types.StateNeedsHuman || inc.Successor.Outcome != types.SuccessorHandedOver ||
					!auditHas(entries, "successor-needs-operator", unconfirmedSuccessorHandover("n1", "train", id).message()) ||
					len(p.released) != 0 || p.cordonedNode(successorNodeName) {
					t.Fatalf("late failure: %s, successor %+v%s", inc.State, inc.Successor, dump(entries))
				}
			})
		}
	}
}

// Polling the request, finding the node and checking its workloads are parts
// of the same cleanup. Progress between reads does not start another hour.
func TestCancelledRequestKeepsCleanupTimeWhenIdentified(t *testing.T) {
	c, st, p, id := abandonedReplacement(t, false)
	unseen(t, c, st, id, cloud.SuccessorRequested)
	p.prepareErrs, p.workloadErrs = 1, 1
	if inc, err := release(t, c, st, id); err == nil || inc.Successor.CleanupFailedAt == nil {
		t.Fatalf("poll: %v, successor %+v", err, inc.Successor)
	}
	startedAgo(t, c, st, id, 61*time.Minute)
	inc, err := release(t, restartCleanup(st, p), st, id)
	if err != nil || inc.Successor.Phase != cloud.SuccessorCreated || inc.Successor.Outcome != types.SuccessorHandedOver || len(p.asked) != 0 || p.cordonedNode(successorNodeName) {
		t.Fatalf("workload read: %v, successor %+v, release attempts %d", err, inc.Successor, len(p.asked))
	}
}

func TestCancelledReplacementOriginalNodeReadDuringSweep(t *testing.T) {
	for _, gce := range []bool{false, true} {
		t.Run(fmt.Sprintf("gce=%t", gce), func(t *testing.T) {
			c, st, p, id := abandonedReplacement(t, gce)
			inc := mustIncident(t, st, id)
			inc.State = types.StateResolved
			if err := st.UpdateIncident(t.Context(), inc); err != nil {
				t.Fatal(err)
			}
			p.presenceErr = errors.New("node lookup failed")
			c.sweepSuccessors(t.Context())
			inc = mustIncident(t, st, id)
			if !inc.Successor.Open() || inc.Successor.CleanupFailedAt == nil || len(p.asked) != 0 {
				t.Fatalf("first sweep: successor %+v, releases %d", inc.Successor, len(p.asked))
			}
			startedAgo(t, c, st, id, 61*time.Minute)
			restartCleanup(st, p).sweepSuccessors(t.Context())
			inc = mustIncident(t, st, id)
			if inc.State != types.StateResolved || inc.Successor.Outcome != types.SuccessorHandedOver ||
				!inc.Successor.NoticePending() || inc.Successor.Notice == "" || len(p.asked) != 0 || retryRecords(trail(t, st, id)) != 1 {
				t.Fatalf("late sweep: %s, successor %+v, releases %d%s", inc.State, inc.Successor, len(p.asked), dump(trail(t, st, id)))
			}
		})
	}
}

func failedCordonRead(int) error {
	return &platform.CordonReadError{Node: successorNodeName, Err: errors.New("503 i-0secret")}
}

// A live read inside the cordon shares the hour with earlier lookups. The
// successor operation ends even when the incident has already closed.
func TestCancelledReplacementCordonReadAcrossRestart(t *testing.T) {
	for name, prefix := range map[string]string{
		"EKS": "aws:///zone/i-",
		"AKS": "azure:///subscriptions/sub/resourceGroups/group/providers/Microsoft.Compute/virtualMachineScaleSets/train/virtualMachines/",
		"GKE": "gce://project/zone/i-",
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, st, p, id := abandonedReplacement(t, name == "GKE")
				inc := mustIncident(t, st, id)
				inc.State = types.StateResolved
				inc.CloudIdentity = &cloud.NodeIdentity{Node: "n1", InstanceID: "1", ProviderID: prefix + "1"}
				inc.Successor.ProviderID = prefix + "2"
				if err := st.UpdateIncident(t.Context(), inc); err != nil {
					t.Fatal(err)
				}
				start := time.Now()
				p.presenceErr = errors.New("i-0secret")
				c.sweepSuccessors(t.Context())
				p.presenceErr = nil
				time.Sleep(time.Hour - time.Nanosecond)
				p.nodeErrs = 1
				restartCleanup(st, p).sweepSuccessors(t.Context())
				s := mustIncident(t, st, id).Successor
				if !s.Open() || s.CleanupFailedAt == nil || !s.CleanupFailedAt.Equal(start) || s.NoticePending() {
					t.Fatalf("before the hour: %+v", s)
				}

				held := &refusingSuccessorPlatform{successorPlatform: p.successorPlatform, cordon: failedCordonRead}
				time.Sleep(time.Nanosecond)
				for range 2 {
					c = restartCleanup(st, p)
					c.platform = held
					c.sweepSuccessors(t.Context())
					inc = mustIncident(t, st, id)
					a := trail(t, st, id)
					checkCleanupReadDetail(t, inc, a)
					if inc.State != types.StateResolved || inc.Successor.Outcome != types.SuccessorHandedOver ||
						!inc.Successor.NoticePending() || inc.Successor.Notice == "" || retryRecords(a) != 1 {
						t.Fatalf("after %v: %s, successor %+v%s", time.Since(start), inc.State, inc.Successor, dump(a))
					}
					if held.cordons != 1 || held.releases != 0 || len(p.released) != 0 || len(p.asked) != 0 || p.cordonedNode(successorNodeName) {
						t.Fatalf("cordons %d, uncordons %d, released %v, asked %v", held.cordons, held.releases, p.released, p.asked)
					}
					time.Sleep(time.Hour)
				}
			})
		})
	}
}

// The first failed read starts the hour. After it expires, a refused or
// unanswered write still follows the rules for changes to a Node.
func TestCancelledReplacementCordonWriteAfterReadFailure(t *testing.T) {
	for name, answer := range map[string]error{
		"refused":    errRefusedNodeChange,
		"unanswered": errors.New("patch response timed out"),
	} {
		t.Run(name, func(t *testing.T) {
			c, st, p, id := abandonedReplacement(t, false)
			held := &refusingSuccessorPlatform{successorPlatform: p.successorPlatform, cordon: failedCordonRead}
			c.platform = held
			inc, err := release(t, c, st, id)
			if err == nil || !inc.Successor.Open() || inc.Successor.CleanupFailedAt == nil {
				t.Fatalf("read: %v, successor %+v", err, inc.Successor)
			}
			cloudAnswerOnlyInTheLog(t, inc, trail(t, st, id))
			startedAgo(t, c, st, id, 61*time.Minute)
			held.cordon = func(int) error { return answer }
			inc, err = release(t, c, st, id)
			var refused successorHoldRefused
			if !errors.Is(err, answer) || errors.As(err, &refused) != (name == "refused") || !inc.Successor.Open() || inc.Successor.NoticePending() || len(p.released) != 0 {
				t.Fatalf("write: %v, successor %+v", err, inc.Successor)
			}
			inc, err = release(t, restartCleanup(st, p), st, id)
			if err != nil || inc.Successor.Outcome != types.SuccessorReleased || len(p.released) != 1 {
				t.Fatalf("successful retry: %v, successor %+v", err, inc.Successor)
			}
		})
	}
}

func failedReleaseRead(int) error {
	return &platform.CordonReadError{Node: successorNodeName, Release: true, Err: errors.New("503 i-0secret")}
}

func checkCleanupReadDetail(t *testing.T, inc *types.Incident, entries []*types.AuditEntry) {
	t.Helper()
	cloudAnswerOnlyInTheLog(t, inc, entries)
	if strings.Contains(inc.Successor.Notice, "i-0secret") || retryRecords(entries) != 1 {
		t.Fatalf("notice %q, retry count %d", inc.Successor.Notice, retryRecords(entries))
	}
	for _, e := range entries {
		if e.Action == "successor-retrying" && e.Params[types.AuditDetailParam] != "the step returned an error" {
			t.Fatalf("stored retry detail %q", e.Params[types.AuditDetailParam])
		}
	}
}

// A previous failure starts the hour before any cordon is attempted. Only
// one release is tried even after another controller takes over at two hours.
func TestCancelledReplacementCordonReleaseReadAcrossRestart(t *testing.T) {
	for name, tc := range map[string]struct {
		busy     bool
		provider error
		warn     bool
	}{
		"work present":      {busy: true, warn: true},
		"provider handover": {provider: cloud.ErrNeedsOperator, warn: false},
		"release failed":    {provider: errors.New("503 i-0secret"), warn: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, st, p, id := abandonedReplacement(t, false)
				inc := mustIncident(t, st, id)
				inc.State = types.StateResolved
				if err := st.UpdateIncident(t.Context(), inc); err != nil {
					t.Fatal(err)
				}
				p.presenceErr = errors.New("i-0secret")
				c.sweepSuccessors(t.Context())
				p.presenceErr = nil
				p.successorWorkload, p.releaseErr = tc.busy, tc.provider
				held := &refusingSuccessorPlatform{successorPlatform: p.successorPlatform, release: failedReleaseRead}
				const warning = "KubeNeuron could not read the replacement Node to release its hold. The Node can still be cordoned. Check which holds remain before you uncordon it."
				for range 2 {
					time.Sleep(time.Hour)
					c = restartCleanup(st, p)
					c.platform = held
					c.sweepSuccessors(t.Context())
					inc = mustIncident(t, st, id)
					a := trail(t, st, id)
					checkCleanupReadDetail(t, inc, a)
					s := inc.Successor
					if s.Outcome != types.SuccessorHandedOver || !s.NoticePending() || s.Notice == "" ||
						strings.Contains(s.Reason, warning) != tc.warn || strings.Contains(s.Notice, warning) != tc.warn {
						t.Fatalf("handover: %+v%s", s, dump(a))
					}
					if held.cordons != 1 || held.releases != 1 || len(p.released) != 0 || !p.cordonedNode(successorNodeName) {
						t.Fatalf("cordons %d, releases %d, removed %v", held.cordons, held.releases, p.released)
					}
				}
			})
		})
	}
}

// When there is work on the Node, the release read can itself start the
// hour. A later successful release needs no warning.
func TestCancelledReplacementCordonReleaseReadStartsTheHour(t *testing.T) {
	c, st, p, id := abandonedReplacement(t, false)
	p.successorWorkload = true
	held := &refusingSuccessorPlatform{successorPlatform: p.successorPlatform, release: failedReleaseRead}
	c.platform = held
	inc, err := release(t, c, st, id)
	if err == nil || !inc.Successor.Open() || inc.Successor.CleanupFailedAt == nil || inc.Successor.NoticePending() {
		t.Fatalf("first release: %v, successor %+v", err, inc.Successor)
	}
	checkCleanupReadDetail(t, inc, trail(t, st, id))
	startedAgo(t, c, st, id, 61*time.Minute)
	c = restartCleanup(st, p)
	c.platform = held
	held.release = refusedAlways
	inc, err = release(t, c, st, id)
	var refused successorHoldRefused
	if !errors.As(err, &refused) || !inc.Successor.Open() || inc.Successor.NoticePending() {
		t.Fatalf("refusal: %v, successor %+v", err, inc.Successor)
	}
	held.release = nil
	inc, err = release(t, c, st, id)
	if err != nil || inc.Successor.Outcome != types.SuccessorHandedOver || strings.Contains(inc.Successor.Reason, "could not read") ||
		p.cordonedNode(successorNodeName) || len(p.released) != 0 {
		t.Fatalf("retry: %v, successor %+v", err, inc.Successor)
	}
}

func TestCancelledReplacementWithoutAMachineName(t *testing.T) {
	t.Run("gke", func(t *testing.T) { cancelledWithoutMachine(t, true) })
	t.Run("eks", func(t *testing.T) { cancelledWithoutMachine(t, false) })
}

func cancelledWithoutMachine(t *testing.T, gce bool) {
	t.Helper()
	for _, ended := range []bool{true, false} {
		t.Run(fmt.Sprintf("ended_%t", ended), func(t *testing.T) {
			c, st, p, id := abandonedReplacement(t, gce, func(cloud.Successor) error {
				return fmt.Errorf("i-0secret UnauthorizedOperation: %w: %w", cloud.ErrNeedsOperator, addfirst.ErrSuccessorUnidentified)
			})
			p.unlisted = true
			inc := mustIncident(t, st, id)
			inc.Successor.Phase = cloud.SuccessorRequested
			inc.Successor.ProviderID, inc.Successor.Node = "", ""
			if ended {
				inc.State = types.StateResolved
			}
			if err := st.UpdateIncident(t.Context(), inc); err != nil {
				t.Fatal(err)
			}
			inc, err := release(t, c, st, id)
			if err != nil {
				t.Fatal(err)
			}
			s := inc.Successor
			if s.Outcome != types.SuccessorHandedOver || s.NoticePending() != ended || !strings.Contains(s.Reason, "outside the pool") || !strings.Contains(s.Reason, settlementCommand(id)) {
				t.Fatalf("successor %+v", s)
			}
			if ended {
				if inc.State != types.StateResolved || !strings.Contains(s.Notice, "outside the pool") || strings.Contains(s.Notice, "i-0secret") || strings.Contains(s.Notice, "UnauthorizedOperation") {
					t.Fatalf("state %s notice %q", inc.State, s.Notice)
				}
			} else if inc.State != types.StateNeedsHuman {
				t.Fatalf("state %s", inc.State)
			}
			cloudAnswerOnlyInTheLog(t, inc, trail(t, st, id))
			if _, err := release(t, c, st, id); err != nil || len(p.asked) != 1 {
				t.Fatalf("repeat cleanup %v, calls %d", err, len(p.asked))
			}
		})
	}
}

func TestCancelledReplacementOnEKSAfterDetach(t *testing.T) {
	c, st, p, id := abandonedReplacement(t, false, func(cloud.Successor) error {
		return fmt.Errorf("i-0secret UnauthorizedOperation: %w: %w", cloud.ErrNeedsOperator, addfirst.ErrSuccessorRemains)
	})
	inc, err := release(t, c, st, id)
	if err != nil {
		t.Fatal(err)
	}
	if s := inc.Successor; inc.State != types.StateNeedsHuman || s.Outcome != types.SuccessorHandedOver || !strings.Contains(s.Reason, "could not confirm that it is deleted") || !strings.Contains(s.Reason, settlementCommand(id)) {
		t.Fatalf("state %s successor %+v", inc.State, s)
	}
	cloudAnswerOnlyInTheLog(t, inc, trail(t, st, id))
	if _, err := release(t, c, st, id); err != nil || len(p.asked) != 1 {
		t.Fatalf("repeat cleanup %v, calls %d", err, len(p.asked))
	}
}
