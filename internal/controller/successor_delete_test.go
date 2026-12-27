// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// crashPoint is where an add-first replacement stands when the controller
// running it ends. Between the delete and its end is honestCloud's hang.
type crashPoint int

const (
	beforeIntent crashPoint = iota // nothing recorded, nothing sent
	afterIntent                    // the delete recorded, not sent
	afterRecord                    // the delete made, and its end recorded
)

// crashingCloud is honestCloud whose first replacement stops at a point and
// stays there until the controller running it ends.
type crashingCloud struct {
	*honestCloud
	at      crashPoint
	armed   atomic.Bool
	reached chan struct{}
}

func newCrashingCloud(timing oldNodeTiming, at crashPoint) *crashingCloud {
	cc := &crashingCloud{honestCloud: newHonestCloud(timing), at: at, reached: make(chan struct{})}
	cc.armed.Store(true)
	return cc
}

// stopped reports whether the replacement reached its point.
func (cc *crashingCloud) stopped() bool {
	select {
	case <-cc.reached:
		return true
	default:
		return false
	}
}

func (cc *crashingCloud) ReplacePinnedNodeWithSuccessorIntent(ctx context.Context, pin cloud.NodeIdentity, s cloud.Successor, record func() error) error {
	if !cc.armed.CompareAndSwap(true, false) {
		return cc.honestCloud.ReplacePinnedNodeWithSuccessorIntent(ctx, pin, s, record)
	}
	stop := func() {
		close(cc.reached)
		<-ctx.Done()
	}
	switch cc.at {
	case beforeIntent:
		stop()
		return ctx.Err()
	case afterIntent:
		return cc.honestCloud.ReplacePinnedNodeWithSuccessorIntent(ctx, pin, s, func() error {
			if err := record(); err != nil {
				return err
			}
			stop()
			return ctx.Err()
		})
	}
	err := cc.honestCloud.ReplacePinnedNodeWithSuccessorIntent(ctx, pin, s, record)
	stop()
	return err
}

// crashingFixture is honestFixture run on cc, with the successor's agent
// reporting.
func crashingFixture(t *testing.T, cc *crashingCloud) (*Controller, *sqlite.Store) {
	t.Helper()
	c, st, _ := successorFixture(t, recoverymode.Automatic, cc.successorPlatform, "")
	registerSuccessorAgent(t, st, 8)
	return restartWith(t, c, st, cc), st
}

// untouchedFor has the controller have read the pool showing the incident's
// recorded delete untouched for d.
func untouchedFor(c *Controller, inc *types.Incident, d time.Duration) {
	c.untouched.Store(inc.ID+"/"+inc.Successor.Operation, untouchedDelete{since: time.Now().Add(-d)})
}

// recordedBefore moves the incident's recorded delete d into the past.
func recordedBefore(t *testing.T, st *sqlite.Store, id string, d time.Duration) {
	t.Helper()
	inc := mustIncident(t, st, id)
	at := inc.Successor.DeleteIntentAt.Add(-d)
	inc.Successor.DeleteIntentAt = &at
	if err := st.UpdateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
}

// passes runs n reconcile passes, each past the wait after a failed try.
func passes(c *Controller, n int) {
	for range n {
		afterRetryWait(c)
		c.reconcile(context.Background())
	}
}

func intents(entries []*types.AuditEntry) int {
	n := 0
	for _, e := range entries {
		if e.Action == successorDeleteIntentAction {
			n++
		}
	}
	return n
}

// handedOver is the reason of the incident's handover to a person.
func handedOver(entries []*types.AuditEntry) string {
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].ToState == types.StateNeedsHuman {
			return entries[i].Result
		}
	}
	return ""
}

// resolvedReplaced fails the test unless the incident resolved with its
// successor in the old node's place, the old machine deleted once.
func resolvedReplaced(t *testing.T, h *honestCloud, inc *types.Incident, entries []*types.AuditEntry) {
	t.Helper()
	if inc.State != types.StateResolved {
		t.Fatalf("state = %s, want RESOLVED%s", inc.State, dump(entries))
	}
	if s := inc.Successor; s == nil || s.Outcome != types.SuccessorReplaced {
		t.Fatalf("successor = %+v, want it replaced", s)
	}
	if _, released, replaced, _, _ := h.counts(); replaced != 1 || released != 0 || h.resumedCalls() != 0 {
		t.Fatalf("replaced=%d released=%d resumed=%d, want the one delete%s", replaced, released, h.resumedCalls(), dump(entries))
	}
}

// unconfirmedDeleteText is the handover of a recorded delete of which
// KubeNeuron does not know that the cloud accepted it.
func unconfirmedDeleteText(id string) string {
	return `KubeNeuron was about to ask the cloud to delete the old machine of node n1. It has no confirmation that the cloud accepted a delete request, and it could not confirm in 1 hour whether the machine was deleted. The new node n9 was kept. Check that pool train has the machines you expect, then run kubeneuronctl resolve ` + id + ` --cloud-operation-settled --reason "<what you found>"`
}

// acceptedDeleteText is the handover of a delete the cloud accepted.
func acceptedDeleteText(id string) string {
	return `The controller asked the cloud to delete the old machine of node n1 and could not confirm in 1 hour whether it was deleted. The new node n9 was kept. Check that pool train has the machines you expect, then run kubeneuronctl resolve ` + id + ` --cloud-operation-settled --reason "<what you found>"`
}

// A controller that ends during an add-first replacement, at each point of
// it, with the old Node still listed or gone. The restarted controller sends
// the delete only while nothing shows that it reached the cloud, and the
// pool is never left a node short. Between the delete and its end are the
// stub fidelity tests: AddFirstRestartAfterTheNodeIsGone,
// AddFirstRestartWhileTheNodeLingers and
// AddFirstRestartWhileTheOldInstanceTerminates.
func TestAddFirstRestartAtEachPointOfTheReplacement(t *testing.T) {
	restarted := func(t *testing.T, at crashPoint, timing oldNodeTiming, nodeGone bool) (*crashingCloud, *Controller, *sqlite.Store, string) {
		t.Helper()
		cc := newCrashingCloud(timing, at)
		c, st := crashingFixture(t, cc)
		id := openOn(t, c, "n1")
		crashWhen(t, c, st, id, func(*types.Incident) bool { return cc.stopped() })
		if nodeGone {
			// Gone while no controller runs, its machine still in the pool.
			cc.deleteNode("n1")
		}
		return cc, restartWith(t, c, st, cc), st, id
	}
	t.Run("before the intent, Node listed", func(t *testing.T) {
		cc, c, st, id := restarted(t, beforeIntent, nodeLingers, false)
		if inc := mustIncident(t, st, id); inc.Successor.DeleteIntentAt != nil {
			t.Fatalf("delete recorded before the crash: %+v", inc.Successor)
		}
		inc, entries := reconcileUntil(t, c, st, id, endedOrHeld)
		resolvedReplaced(t, cc.honestCloud, inc, entries)
		if n := intents(entries); n != 1 {
			t.Fatalf("%d recorded deletes, want the one of the step run again%s", n, dump(entries))
		}
	})
	t.Run("before the intent, Node gone", func(t *testing.T) {
		cc, c, st, id := restarted(t, beforeIntent, nodeLingers, true)
		reconcileUntil(t, c, st, id, endedOrHeld)
		passes(c, 5)
		inc, entries := mustIncident(t, st, id), trail(t, st, id)
		if _, released, replaced, _, _ := cc.counts(); replaced != 0 || released != 0 || intents(entries) != 0 {
			t.Fatalf("replaced=%d released=%d intents=%d, want nothing sent for a Node the controller cannot read%s",
				replaced, released, intents(entries), dump(entries))
		}
		if !inc.Successor.Open() {
			t.Fatalf("successor = %+v, want it kept", inc.Successor)
		}
	})
	t.Run("after the intent, Node listed", func(t *testing.T) {
		cc, c, st, id := restarted(t, afterIntent, nodeLingers, false)
		if inc := mustIncident(t, st, id); inc.Successor.DeleteIntentAt == nil || cc.deleteMade() {
			t.Fatalf("successor = %+v, delete made %t: want the delete recorded and not sent", inc.Successor, cc.deleteMade())
		}
		passes(c, 5)
		inc, entries := mustIncident(t, st, id), trail(t, st, id)
		if cc.deleteMade() || inc.State != types.StateEvaluating {
			// The pool showing the instance untouched at once may not show
			// an accepted delete yet.
			t.Fatalf("state = %s, delete made %t: want it waiting before the delete is sent again%s", inc.State, cc.deleteMade(), dump(entries))
		}
		untouchedFor(c, inc, 2*untouchedBeforeRepeat)
		afterRetryWait(c)
		inc, entries = reconcileUntil(t, c, st, id, endedOrHeld)
		resolvedReplaced(t, cc.honestCloud, inc, entries)
		if n := intents(entries); n != 2 {
			t.Fatalf("%d recorded deletes, want the step's and the repeat's%s", n, dump(entries))
		}
	})
	t.Run("after the intent, Node gone", func(t *testing.T) {
		cc, c, st, id := restarted(t, afterIntent, nodeLingers, true)
		passes(c, 5)
		untouchedFor(c, mustIncident(t, st, id), 2*untouchedBeforeRepeat)
		passes(c, 5)
		if inc := mustIncident(t, st, id); cc.deleteMade() || inc.State != types.StateEvaluating || !inc.Successor.Open() {
			t.Fatalf("state = %s, delete made %t, successor %+v: want no delete for a Node the controller cannot read, and the successor kept",
				inc.State, cc.deleteMade(), inc.Successor)
		}
		recordedBefore(t, st, id, removeFirstDeadline+time.Minute)
		passes(c, 2)
		inc, entries := mustIncident(t, st, id), trail(t, st, id)
		if inc.State != types.StateNeedsHuman || handedOver(entries) != unconfirmedDeleteText(id) {
			t.Fatalf("state = %s, handover %q, want NEEDS_HUMAN with %q%s", inc.State, handedOver(entries), unconfirmedDeleteText(id), dump(entries))
		}
		if s := inc.Successor; s.Outcome != types.SuccessorHandedOver {
			t.Fatalf("successor = %+v, want it handed over", s)
		}
		if _, released, replaced, _, _ := cc.counts(); replaced != 0 || released != 0 {
			t.Fatalf("replaced=%d released=%d, want nothing removed", replaced, released)
		}
	})
	for _, tc := range []struct {
		name   string
		timing oldNodeTiming
	}{
		{"after the record, Node listed", nodeLingers},
		{"after the record, Node gone", nodeGoneBeforeAnswer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cc, c, st, id := restarted(t, afterRecord, tc.timing, false)
			if inc := mustIncident(t, st, id); inc.Successor.Outcome != types.SuccessorReplaced {
				t.Fatalf("successor = %+v, want its replacement recorded before the crash", inc.Successor)
			}
			inc, entries := reconcileUntil(t, c, st, id, endedOrHeld)
			resolvedReplaced(t, cc.honestCloud, inc, entries)
			if !auditHas(entries, "recover-confirmed-replacement", "") || intents(entries) != 1 {
				t.Fatalf("want the step ended from its record, without another delete%s", dump(entries))
			}
		})
	}
}

// The incident that waited for an add-first replacement whose result a
// restart lost ends superseded by it once the pool confirmed the delete and
// the successor was verified, with the old Node listed or gone: it is not
// released to a repair of its own, and no person is asked.
func TestFollowerOfAnAddFirstReplacementARestartInterruptedIsSuperseded(t *testing.T) {
	for _, tc := range []struct {
		name   string
		timing oldNodeTiming
	}{
		{"Node listed", nodeLingers},
		{"Node gone", nodeGoneBeforeAnswer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cc := newCrashingCloud(tc.timing, afterRecord)
			c, st := crashingFixture(t, cc)
			acceptFollowers(t, c)
			id := openOn(t, c, "n1")
			var follower string
			crashWhen(t, c, st, id, func(inc *types.Incident) bool {
				if follower == "" && inc.State == types.StateExecuting {
					if err := c.ingest(context.Background(), signal(types.ClassAcceleratorFault, "n1", "")); err != nil {
						t.Fatal(err)
					}
					opened, err := st.GetOpenIncident(context.Background(), types.Target{Node: "n1"}, types.ClassAcceleratorFault)
					if err != nil {
						t.Fatal(err)
					}
					follower = opened.ID
				}
				return follower != "" && cc.stopped() && auditHas(trail(t, st, follower), "wait-for-node-repair", "")
			})
			r := restartWith(t, c, st, cc)
			inc, entries := reconcileUntil(t, r, st, id, endedOrHeld)
			resolvedReplaced(t, cc.honestCloud, inc, entries)
			got, followed := reconcileUntil(t, r, st, follower, func(inc *types.Incident, _ []*types.AuditEntry) bool { return inc.State.Halted() })
			if got.State != types.StateSuperseded || !auditHasParam(followed, machineReplacedAction, "replacement_node", successorNodeName) ||
				auditHas(followed, "node-repair-released", "") {
				t.Fatalf("follower state = %s, want SUPERSEDED by %s on %s, never released%s", got.State, id, successorNodeName, dump(followed))
			}
			if _, released, replaced, _, _ := cc.counts(); replaced != 1 || released != 0 {
				t.Fatalf("replaced=%d released=%d, want the one delete for two incidents", replaced, released)
			}
		})
	}
}

// A delete that outlasts the call that sent it, the provider answering that
// its result is unknown, as the AWS and Azure providers do once the step's
// time runs out, ends replaced once the pool shows the old machine gone, gone
// already or still going, and hands nothing to a person.
func TestAddFirstDeleteThatOutlastsItsCallEndsWithoutAPerson(t *testing.T) {
	for _, timing := range []oldNodeTiming{nodeGoneBeforeAnswer, nodeLingers} {
		for _, going := range []bool{false, true} {
			t.Run(fmt.Sprintf("node gone %t, still going %t", timing == nodeGoneBeforeAnswer, going), func(t *testing.T) {
				h := newHonestCloud(timing)
				h.answer = fmt.Errorf("deleting the old machine: the result is unknown: %w: %w", cloud.ErrNeedsOperator, context.DeadlineExceeded)
				if going {
					h.leaving = 1
				}
				c, st := honestFixture(t, h)
				registerSuccessorAgent(t, st, 8)
				id := openOn(t, c, "n1")
				inc, entries := reconcileUntil(t, c, st, id, endedOrHeld)
				resolvedReplaced(t, h, inc, entries)
				if auditHas(entries, "successor-"+types.SuccessorHandedOver, "") || intents(entries) != 1 {
					t.Fatalf("want the replacement ended from the pool, with the one delete%s", dump(entries))
				}
			})
		}
	}
}

// The repeat of a delete the pool shows untouched is a new mutation: a pause
// holds it, and it is sent once the pause ends.
func TestAddFirstRepeatOfTheDeleteWaitsForThePause(t *testing.T) {
	cc := newCrashingCloud(nodeLingers, afterIntent)
	c, st := crashingFixture(t, cc)
	id := openOn(t, c, "n1")
	crashWhen(t, c, st, id, func(*types.Incident) bool { return cc.stopped() })
	c = restartWith(t, c, st, cc)
	c.gate.Pause()
	passes(c, 3)
	untouchedFor(c, mustIncident(t, st, id), 2*untouchedBeforeRepeat)
	passes(c, 5)
	if inc := mustIncident(t, st, id); cc.deleteMade() || inc.State.Halted() {
		t.Fatalf("state = %s, delete made %t, want the repeat held by the pause%s", inc.State, cc.deleteMade(), dump(trail(t, st, id)))
	}
	c.gate.Resume()
	afterRetryWait(c)
	inc, entries := reconcileUntil(t, c, st, id, endedOrHeld)
	resolvedReplaced(t, cc.honestCloud, inc, entries)
}

// A provider that cannot read its pool, as one with no add-first observer:
// a delete whose answer was lost, or one a restart left unanswered, is not
// sent again and goes to a person an hour after it was recorded, the
// successor kept. Neither the provider's message nor its error reaches the
// handover.
func TestAddFirstDeleteNoPoolReadConfirmsGoesToAPersonAfterAnHour(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart %t", restart), func(t *testing.T) {
			h := newHonestCloud(nodeGoneBeforeAnswer)
			h.blind = true
			c, st := honestFixture(t, h)
			registerSuccessorAgent(t, st, 8)
			id := openOn(t, c, "n1")
			if restart {
				h.hang = true
				crashWhen(t, c, st, id, func(*types.Incident) bool { return h.deleteMade() })
				h.setHang(false)
				c = restartWith(t, c, st, h)
			} else {
				h.answer = errors.New("connection reset by peer")
			}
			reconcileUntil(t, c, st, id, func(inc *types.Incident, entries []*types.AuditEntry) bool {
				return inc.State == types.StateEvaluating && inc.Successor != nil && inc.Successor.DeleteIntentAt != nil
			})
			passes(c, 5)
			if inc := mustIncident(t, st, id); inc.State != types.StateEvaluating || !inc.Successor.Open() {
				t.Fatalf("state = %s, successor %+v, want it followed for an hour%s", inc.State, inc.Successor, dump(trail(t, st, id)))
			}
			recordedBefore(t, st, id, removeFirstDeadline+time.Minute)
			passes(c, 2)
			inc, entries := mustIncident(t, st, id), trail(t, st, id)
			if inc.State != types.StateNeedsHuman || handedOver(entries) != unconfirmedDeleteText(id) {
				t.Fatalf("state = %s, handover %q, want NEEDS_HUMAN with %q%s", inc.State, handedOver(entries), unconfirmedDeleteText(id), dump(entries))
			}
			if s := inc.Successor; s.Outcome != types.SuccessorHandedOver || strings.Contains(s.Reason, "connection reset") {
				t.Fatalf("successor = %+v, want it handed over with the handover's text", s)
			}
			if _, released, replaced, _, _ := h.counts(); replaced != 1 || released != 0 || h.resumedCalls() != 0 {
				t.Fatalf("replaced=%d released=%d resumed=%d, want the one delete and the successor kept", replaced, released, h.resumedCalls())
			}
		})
	}
}

// The successor of a delete that may have reached the cloud is never
// removed: it may be all that is left of the pool's capacity.
func TestAddFirstSuccessorOfARecordedDeleteIsNotReleased(t *testing.T) {
	cc := newCrashingCloud(nodeLingers, afterIntent)
	c, st := crashingFixture(t, cc)
	id := openOn(t, c, "n1")
	crashWhen(t, c, st, id, func(*types.Incident) bool { return cc.stopped() })
	c = restartWith(t, c, st, cc)
	inc := mustIncident(t, st, id)
	if err := c.releaseSuccessor(t.Context(), inc, "the incident ended"); err == nil {
		t.Fatal("released the successor of a recorded delete")
	}
	if _, released, _, _, _ := cc.counts(); released != 0 || !mustIncident(t, st, id).Successor.Open() {
		t.Fatalf("released=%d, want the successor kept", released)
	}
}

// poolShowsGone has the pool read the old machine gone from now on, deleted
// by the cloud or by hand, in the reads that close the operation too.
func (h *honestCloud) poolShowsGone(instance string) {
	h.live.Lock()
	h.removed[instance], h.leaving = true, 0
	h.live.Unlock()
	h.mu.Lock()
	defer h.mu.Unlock()
	h.observe = func() (addfirst.Observation, error) { return addfirst.Settled, nil }
}

// finishes is how many replacements the provider closed from the pool, on
// AKS by removing the pool's tag.
func (p *successorPlatform) finishes() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.finished
}

// An operator who resolves the incident while its recorded delete is open
// leaves that delete to the reconcile pass: it is not sent again, and the
// replacement ends, on AKS with the pool's tag removed, once the pool shows
// the old machine gone. A pool that does not show it within the hour hands
// the operation over, and the incident stays resolved.
func TestAddFirstDeleteOfAnIncidentResolvedByHandIsFollowedNotSentAgain(t *testing.T) {
	for _, tc := range []struct {
		name       string
		sent, gone bool
	}{
		{"delete going, then gone", true, true},
		{"delete not sent, machine removed by hand", false, true},
		{"delete not sent, pool unchanged for an hour", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var h *honestCloud
			var c *Controller
			var st *sqlite.Store
			var id string
			if tc.sent {
				h = newHonestCloud(nodeLingers)
				h.answer = fmt.Errorf("deleting the old machine: the result is unknown: %w: %w", cloud.ErrNeedsOperator, context.DeadlineExceeded)
				h.leaving = 1 << 20
				c, st = honestFixture(t, h)
				registerSuccessorAgent(t, st, 8)
				id = openOn(t, c, "n1")
			} else {
				cc := newCrashingCloud(nodeLingers, afterIntent)
				c, st = crashingFixture(t, cc)
				id = openOn(t, c, "n1")
				crashWhen(t, c, st, id, func(*types.Incident) bool { return cc.stopped() })
				c, h = restartWith(t, c, st, cc), cc.honestCloud
			}
			reconcileUntil(t, c, st, id, func(inc *types.Incident, _ []*types.AuditEntry) bool {
				return inc.State == types.StateEvaluating && inc.Successor.Open() && inc.Successor.DeleteIntentAt != nil
			})
			if err := c.ResolveIncident(t.Context(), id, "operator", "checked the pool"); err != nil {
				t.Fatal(err)
			}
			if !tc.sent {
				// Untouched for long enough that a waiting incident would send
				// the delete again.
				untouchedFor(c, mustIncident(t, st, id), 2*untouchedBeforeRepeat)
			}
			passes(c, 5)
			if inc := mustIncident(t, st, id); inc.State != types.StateResolved || !inc.Successor.Open() {
				t.Fatalf("state = %s, successor %+v, want it resolved and its delete followed%s", inc.State, inc.Successor, dump(trail(t, st, id)))
			}
			want, finished, replaced := types.SuccessorHandedOver, 0, 0
			if tc.gone {
				h.poolShowsGone(mustIncident(t, st, id).Successor.Instance)
				want, finished = types.SuccessorReplaced, 1
			} else {
				recordedBefore(t, st, id, removeFirstDeadline+time.Minute)
			}
			if tc.sent {
				replaced = 1
			}
			passes(c, 2)
			inc, entries := mustIncident(t, st, id), trail(t, st, id)
			if inc.State != types.StateResolved || inc.Successor.Outcome != want || handedOver(entries) != "" || intents(entries) != 1 {
				t.Fatalf("state = %s, successor %+v, want it resolved and the operation %s%s", inc.State, inc.Successor, want, dump(entries))
			}
			if _, released, n, _, _ := h.counts(); n != replaced || released != 0 || h.resumedCalls() != 0 || h.finishes() != finished {
				t.Fatalf("replaced=%d released=%d resumed=%d finished=%d, want %d deletes and %d closed from the pool",
					n, released, h.resumedCalls(), h.finishes(), replaced, finished)
			}
		})
	}
}

// shrunkPool is an ASG someone else scaled in to its size before the
// successor, the pinned instance still in service: the provider reads the
// recorded delete as going, and, asked to send it, does not confirm the
// successor and sends nothing.
type shrunkPool struct{ *crashingCloud }

func (shrunkPool) ObserveSuccessorReplacement(context.Context, cloud.Successor) (addfirst.Observation, error) {
	return addfirst.Deleting, nil
}

func (shrunkPool) ReplacePinnedNodeWithSuccessorIntent(_ context.Context, _ cloud.NodeIdentity, _ cloud.Successor, record func() error) error {
	if err := record(); err != nil {
		return err
	}
	return fmt.Errorf("%w: current ASG launch does not confirm the persisted successor", cloud.ErrNeedsOperator)
}

// A pool that reads the recorded delete as going though no delete was sent,
// as an ASG someone else scaled in reads, is followed as one going: the
// delete is not sent again, and the replacement goes to a person an hour
// after the record, the successor kept. The AWS provider cannot tell that
// group from one whose termination it sent: this is the accepted bound.
func TestAddFirstPoolScaledInByAnotherHandGoesToAPersonAfterAnHour(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart %t", restart), func(t *testing.T) {
			cc := newCrashingCloud(nodeLingers, afterIntent)
			c, st := crashingFixture(t, cc)
			if !restart {
				c = restartWith(t, c, st, shrunkPool{cc})
			}
			id := openOn(t, c, "n1")
			if restart {
				crashWhen(t, c, st, id, func(*types.Incident) bool { return cc.stopped() })
				c = restartWith(t, c, st, shrunkPool{cc})
			}
			reconcileUntil(t, c, st, id, func(inc *types.Incident, _ []*types.AuditEntry) bool {
				return inc.State == types.StateEvaluating && inc.Successor.Open() && inc.Successor.DeleteIntentAt != nil
			})
			untouchedFor(c, mustIncident(t, st, id), 2*untouchedBeforeRepeat)
			passes(c, 5)
			if inc := mustIncident(t, st, id); inc.State != types.StateEvaluating || !inc.Successor.Open() {
				t.Fatalf("state = %s, successor %+v, want it followed for an hour%s", inc.State, inc.Successor, dump(trail(t, st, id)))
			}
			recordedBefore(t, st, id, removeFirstDeadline+time.Minute)
			passes(c, 2)
			inc, entries := mustIncident(t, st, id), trail(t, st, id)
			if inc.State != types.StateNeedsHuman || handedOver(entries) != unconfirmedDeleteText(id) {
				t.Fatalf("state = %s, handover %q, want NEEDS_HUMAN with %q%s", inc.State, handedOver(entries), unconfirmedDeleteText(id), dump(entries))
			}
			if _, released, replaced, _, _ := cc.counts(); cc.deleteMade() || replaced != 0 || released != 0 || intents(entries) != 1 {
				t.Fatalf("replaced=%d released=%d intents=%d, want the delete recorded once, never sent, and the successor kept%s",
					replaced, released, intents(entries), dump(entries))
			}
		})
	}
}

// A successor whose release the provider refuses because the old machine is
// gone, and the successor serves in its place, goes to a person with the
// text for it; the provider's message is not in it.
func TestReleaseRefusedOnceTheOldMachineIsGoneSaysThePoolHasItsNodes(t *testing.T) {
	p := newSuccessorPlatform()
	p.releaseErr = fmt.Errorf("azure: machine aks-train-1 of operation op was deleted from agent pool train, and successor azure:///n9 serves in its place: %w: %w",
		cloud.ErrNeedsOperator, addfirst.ErrOldInstanceGone)
	c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
	id := openOn(t, c, "n1")
	inc := mustIncident(t, st, id)
	inc.CloudIdentity = &cloud.NodeIdentity{InstanceID: "i-old"}
	rec := &types.SuccessorRecord{Successor: cloud.Successor{Operation: successorOperation(inc), Instance: "i-old", Pool: "train",
		Phase: cloud.SuccessorRequested, RequestedAt: time.Now()}}
	rec.Node = successorNodeName
	if err := c.saveSuccessor(t.Context(), inc, rec, "successor-requested", "fixture"); err != nil {
		t.Fatal(err)
	}
	if err := c.releaseSuccessor(t.Context(), inc, "cancelled"); err != nil {
		t.Fatal(err)
	}
	got, entries := mustIncident(t, st, id), trail(t, st, id)
	want := "The replacement failed after the old machine of node n1 was deleted. The new node n9 was kept, and pool train has the planned number of nodes. Check that the new node is Ready, then run " + settlementCommand(id)
	if got.Successor.Outcome != types.SuccessorHandedOver || got.Successor.Reason != want {
		t.Fatalf("successor = %+v, want it handed over with %q", got.Successor, want)
	}
	for _, e := range entries {
		if strings.Contains(e.Result, "azure:") || strings.Contains(fmt.Sprint(e.Params), "azure:") {
			t.Fatalf("the provider's message reached the audit trail: %+v", e)
		}
	}
	if _, released, _, _, _ := p.counts(); released != 0 {
		t.Fatalf("released=%d, want the successor kept", released)
	}
}

// Every hand-over that says that the successor was kept names its node, or,
// with no name on record, says that the new machine was kept.
func TestHandoverOfAKeptSuccessorWithoutANodeName(t *testing.T) {
	for name, handOver := range map[string]func(*types.Incident) handover{
		"old machine gone":         oldMachineGoneHandover,
		"delete unconfirmed":       unconfirmedDeleteHandover,
		"operation does not close": keptSuccessorNotClosedHandover,
		"old machine runs": func(inc *types.Incident) handover {
			h, _ := oldInstanceHandover(inc, oldInstanceRemains{addfirst.Running, "terminated"}, false)
			return h
		},
		"old machine unread": func(inc *types.Incident) handover {
			h, _ := oldInstanceHandover(inc, errOldInstanceUnread, true)
			return h
		},
	} {
		for _, provider := range []string{"aws:///zone/i-n1", "gce://project/zone/i-n1"} {
			t.Run(name+"/"+provider[:3], func(t *testing.T) {
				inc := &types.Incident{ID: "inc-7", CloudIdentity: &cloud.NodeIdentity{ProviderID: provider},
					Successor: &types.SuccessorRecord{Successor: cloud.Successor{Pool: "train"}, Node: "n9"}}
				inc.Target.Node = "n1"
				named := handOver(inc).message()
				inc.Successor.Node = ""
				got := handOver(inc).message()
				if want := strings.Replace(named, "The new node n9 was kept", "The new machine was kept", 1); got != want || got == named {
					t.Fatalf("without a node name: %q\nwith one: %q", got, named)
				}
			})
		}
	}
}

// printedSettlementReleasesTheNode runs what a hand-over of an unsettled
// successor prints: a plain resolve closes the incident but keeps the node's
// repair, and the settlement command releases it.
func printedSettlementReleasesTheNode(t *testing.T, c *Controller, st *sqlite.Store, id string) {
	t.Helper()
	ctx := t.Context()
	inc := mustIncident(t, st, id)
	owner := func() string {
		t.Helper()
		var got string
		if err := st.WithTx(ctx, func(tx store.Tx) error {
			var err error
			got, err = tx.NodeRemediationOwner(ctx, inc.Target.Node, inc.RepairNodeUID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := owner(); got != id {
		t.Fatalf("repair owner = %q, want %s before anything is run", got, id)
	}
	if err := c.ResolveIncident(ctx, id, "alice", "new node is Ready"); err != nil {
		t.Fatal(err)
	}
	if got := owner(); got != id {
		t.Fatalf("repair owner after a plain resolve = %q, want %s kept", got, id)
	}
	got, _, err := c.ResolveSettledCloudOperation(ctx, id, "alice", "new node is Ready", 0, "settle")
	if err != nil || got.State != types.StateResolved {
		t.Fatalf("settlement: %+v %v", got, err)
	}
	if got := owner(); got != "" {
		t.Fatalf("repair owner after the settlement = %q, want the node released", got)
	}
}

type changedSuccessorPublication struct {
	*crashingCloud
	change func()
}

func (p changedSuccessorPublication) ReplacePinnedNodeWithSuccessorIntent(ctx context.Context, pin cloud.NodeIdentity, s cloud.Successor, record func() error) error {
	return p.crashingCloud.ReplacePinnedNodeWithSuccessorIntent(ctx, pin, s, func() error {
		p.change()
		return record()
	})
}

func TestAddFirstRepeatChecksBeforeRecording(t *testing.T) {
	cc := newCrashingCloud(nodeLingers, afterIntent)
	c, st := crashingFixture(t, cc)
	id := openOn(t, c, "n1")
	crashWhen(t, c, st, id, func(*types.Incident) bool { return cc.stopped() })
	c = restartWith(t, c, st, cc)
	c.gate.Pause()
	passes(c, 3)
	c.gate.Resume()
	kube := repeatPublication(t, c, id)
	changed := false
	c.platform = changedSuccessorPublication{cc, func() {
		changed = true
		publishDigest(t, kube, "paused")
	}}
	ctx := t.Context()
	untouchedFor(c, mustIncident(t, st, id), 2*untouchedBeforeRepeat)
	c.sweepSuccessors(ctx)
	if !changed || cc.deleteMade() || intents(trail(t, st, id)) != 1 {
		t.Fatalf("changed=%t deleted=%t%s", changed, cc.deleteMade(), dump(trail(t, st, id)))
	}
	c.platform = cc
	publishDigest(t, kube, "automatic")
	c.sweepSuccessors(ctx)
	if !cc.deleteMade() || intents(trail(t, st, id)) != 2 {
		t.Fatalf("delete withheld after release%s", dump(trail(t, st, id)))
	}
}
