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
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// Use the real interruption playbook and an opted-in workload. The
// replacement keeps the cordon while an interruption can warn the workload.
type takeoverQueue struct {
	*queuePlatform
	*machines
	ackErr   error
	attempts int
}

func (q *takeoverQueue) AckCloudInterruption(ctx context.Context, key string) error {
	q.attempts++
	if q.ackErr != nil {
		return q.ackErr
	}
	return q.queuePlatform.AckCloudInterruption(ctx, key)
}

// A live cloud pin requires a guarded recycler before cordoning.
func (q *takeoverQueue) RecoveryEligibility(_ context.Context, pin cloud.NodeIdentity) (cloud.RecoveryEligibility, error) {
	return cloud.RecoveryEligibility{Identity: pin, Mode: cloud.RepairOff, ReplaceAllowed: true}, nil
}

func (q *takeoverQueue) ReplacePinnedNode(context.Context, cloud.NodeIdentity) error {
	return errors.New("unexpected replace")
}

func (q *takeoverQueue) RecyclePinnedNode(context.Context, cloud.NodeIdentity) error {
	return errors.New("unexpected recycle")
}

func takeoverFixture(t *testing.T, phase cloud.RemoveFirstPhase) (*Controller, *sqlite.Store, *takeoverQueue, *types.Incident) {
	t.Helper()
	c, st, plat := queueFixture(t)
	q := &takeoverQueue{queuePlatform: plat, machines: &machines{uids: map[string]string{"n1": "n1"}}}
	c.platform = q
	pin := machineOf("n1", "n1")
	if err := st.UpsertNode(t.Context(), &types.Node{Name: pin.Node, UID: pin.NodeUID, Labels: map[string]string{"pool": "train"}}); err != nil {
		t.Fatal(err)
	}
	version := 1
	if phase == cloud.RemoveFirstPlanned {
		version = 0
	}
	inc := removingFirst(types.StateExecuting, version, phase, "", pin, pin.InstanceID)
	inc.Target.Node, inc.CloudIdentity = pin.Node, &pin
	if phase == cloud.RemoveFirstDone {
		inc.State, inc.RemoveFirst.Outcome = types.StateVerifying, types.RemoveFirstDeleteConfirmed
	}
	if err := st.CreateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
	return c, st, q, inc
}

func takeoverReceipts(t *testing.T, st *sqlite.Store, inc *types.Incident) int {
	t.Helper()
	seen := map[string]bool{}
	for _, row := range trail(t, st, inc.ID) {
		if row.Action != "interruption-taken-over" {
			continue
		}
		receipt := row.Params["receipt"]
		if receipt == "" || seen[receipt] {
			t.Error("want distinct, non-empty receipts")
		}
		seen[receipt] = true
		if row.Actor != "system" || row.Result == "" || row.FromState != row.ToState {
			t.Error("takeover must record a reason and preserve the replacement's state")
		}
		text := fmt.Sprint(row)
		for _, private := range []string{queuedSpot("n1").Key, inc.CloudIdentity.InstanceID, inc.CloudIdentity.ProviderID} {
			if strings.Contains(text, private) {
				t.Error("takeover receipt contains a queue or machine identifier")
			}
		}
	}
	return len(seen)
}

func TestQueuedInterruptionBeforeDeleteStillWarnsAndCordons(t *testing.T) {
	c, st, q, inc := takeoverFixture(t, cloud.RemoveFirstPlanned)
	n := queuedSpot("n1")
	q.deliver(n)
	c.pollInterruptions(t.Context())
	if !q.wasAcked(n.Key) || q.pending(n.Key) || takeoverReceipts(t, st, inc) != 0 {
		t.Fatal("a plan alone must not take over the interruption")
	}
	// Stop the plan so that only the interruption acts in these passes.
	endIncident(t, st, inc.ID, types.StateResolved, 0)
	id := interruptionIncident(t, st, n.Node).ID
	settle(t, c, st, id)
	if got := q.cordoned(); len(got) != 1 || got[0] != n.Node+"/"+id || q.requests["trainer"] != 1 {
		t.Fatalf("want a checkpoint and the interruption's cordon, got %v, %v: %s", q.requests, got, dump(trail(t, st, id)))
	}
}

func TestQueuedInterruptionTakenOverDuringAndAfterDelete(t *testing.T) {
	for _, phase := range []cloud.RemoveFirstPhase{cloud.RemoveFirstDeleting, cloud.RemoveFirstDone} {
		t.Run(string(phase), func(t *testing.T) {
			c, st, q, inc := takeoverFixture(t, phase)
			first := queuedSpot("n1")
			second := first
			second.Key += "-another"
			q.deliver(first, second)
			c.pollInterruptions(t.Context())
			if !q.wasAcked(first.Key) || !q.wasAcked(second.Key) || q.pending(first.Key) || q.pending(second.Key) {
				t.Fatal("the replacement did not acknowledge both queued notices")
			}
			// A redelivery can carry a changed deadline for the same key.
			first.Deadline = first.Deadline.Add(time.Minute)
			q.deliver(first)
			c.pollInterruptions(t.Context())
			if q.pending(first.Key) || takeoverReceipts(t, st, inc) != 2 || len(replacedNodeSignals(t, st, inc.ID)) != 1 {
				t.Fatal("want one receipt per distinct key but only one signal for the class")
			}
			rec := c.notifier.(*recordingNotifier)
			if phase == cloud.RemoveFirstDone {
				if len(incidentsOn(t, st)) != 1 || len(rec.events) != 0 {
					t.Fatal("a confirmed delete opened an interruption or sent an update")
				}
				return
			}
			response := interruptionIncident(t, st, first.Node)
			if len(incidentsOn(t, st)) != 2 || len(rec.events) != 1 ||
				notifications(rec, response.ID, notify.EventOpened, "") != 1 || !strings.Contains(rec.events[0].Message, inc.ID) {
				t.Fatal("want only the interruption opening message naming the replacement")
			}
			items, err := c.interruptionNotices(t.Context(), response)
			if err != nil || len(items) != 2 || !items[0].Deadline.Equal(first.Deadline) || interruptionOwner(items) != inc.ID {
				t.Fatal("the response lost its link, its notices or a moved deadline")
			}
			for _, entry := range trail(t, st, response.ID) {
				if strings.Contains(fmt.Sprint(entry), first.Key) {
					t.Error("provider key appeared in a linked incident's audit")
				}
			}
		})
	}
}

func TestQueuedInterruptionTakeoverSurvivesRestartAfterFailedAck(t *testing.T) {
	c, st, q, inc := takeoverFixture(t, cloud.RemoveFirstDeleting)
	n := queuedSpot("n1")
	q.deliver(n)
	q.ackErr = errors.New("private queue error")
	var log bytes.Buffer
	c.log = slog.New(slog.NewTextHandler(&log, nil))
	c.pollInterruptions(t.Context())
	if q.attempts != 1 || !q.pending(n.Key) || takeoverReceipts(t, st, inc) != 1 {
		t.Fatal("want one committed receipt with the notice still pending after a failed acknowledgement")
	}
	for _, private := range []string{q.ackErr.Error(), n.Key, n.InstanceID} {
		if strings.Contains(log.String(), private) {
			t.Error("acknowledgement log contains a private field")
		}
	}
	// Once a person takes over, the Ready node's signals would normally
	// open their own incidents. This delivery was already accounted for.
	endIncident(t, st, inc.ID, types.StateNeedsHuman, 3*time.Hour)
	q.ackErr = nil
	c = restartWith(t, c, st, q)
	c.pollInterruptions(t.Context())
	c.pollInterruptions(t.Context())
	if q.attempts != 2 || !q.wasAcked(n.Key) || q.pending(n.Key) {
		t.Fatal("restart did not finish the acknowledgement exactly once")
	}
	if len(incidentsOn(t, st)) != 2 || interruptionIncident(t, st, n.Node).State.Terminal() || takeoverReceipts(t, st, inc) != 1 || len(c.notifier.(*recordingNotifier).events) != 0 {
		t.Fatal("redelivery after handover repeated a replacement action or opened another incident")
	}
}

// Refuse only the new receipt. The signal and its notification must not
// commit on their own, and the queue must retain the item for another pass.
type failedTakeoverStore struct{ *sqlite.Store }

func (s failedTakeoverStore) WithTx(ctx context.Context, fn func(store.Tx) error) error {
	return s.Store.WithTx(ctx, func(tx store.Tx) error { return fn(failedTakeoverTx{tx}) })
}

type failedTakeoverTx struct{ store.Tx }

func (tx failedTakeoverTx) AppendAudit(ctx context.Context, e *types.AuditEntry) error {
	if e.Action == "interruption-taken-over" {
		return errors.New("could not save receipt")
	}
	return tx.Tx.AppendAudit(ctx, e)
}

func TestQueuedInterruptionTakeoverRollsBackOnFailedReceipt(t *testing.T) {
	c, st, q, inc := takeoverFixture(t, cloud.RemoveFirstDeleting)
	n := queuedSpot("n1")
	q.deliver(n)
	c.store = failedTakeoverStore{st}
	c.pollInterruptions(t.Context())
	if q.attempts != 0 || !q.pending(n.Key) || len(incidentsOn(t, st)) != 1 || len(trail(t, st, inc.ID)) != 0 || len(waitingNotices(t, st)) != 0 ||
		len(c.notifier.(*recordingNotifier).events) != 0 {
		t.Fatal("failed receipt committed a signal, sent an update or acknowledged the notice")
	}
	c.store = st
	c.pollInterruptions(t.Context())
	if q.pending(n.Key) || takeoverReceipts(t, st, inc) != 1 || len(replacedNodeSignals(t, st, inc.ID)) != 1 ||
		len(c.notifier.(*recordingNotifier).events) != 1 {
		t.Fatal("retry did not record the takeover and send the update once")
	}
}

// Drive the interruption without advancing a replacement on the same node.
func advanceResponse(t *testing.T, c *Controller, st *sqlite.Store, id string) {
	t.Helper()
	for range 6 {
		if err := c.advance(t.Context(), mustIncident(t, st, id)); err != nil {
			t.Fatal(err)
		}
		waitStepDone(t, c, id)
	}
}

func TestQueuedInterruptionWarnsWithoutOwningCordon(t *testing.T) {
	for _, end := range []string{"confirmed", "ended", "gone", "reused", "reused after resolution"} {
		t.Run(end, func(t *testing.T) {
			ctx := t.Context()
			c, st, q, inc := takeoverFixture(t, cloud.RemoveFirstDeleting)
			n := queuedSpot("n1")
			q.deliver(n)
			c.pollInterruptions(ctx)
			id := interruptionIncident(t, st, n.Node).ID
			advanceResponse(t, c, st, id)
			if q.requests["trainer"] != 1 || len(q.cordoned()) != 0 {
				t.Fatalf("want one warning and no cordon, got %v, %v: %s", q.requests, q.cordoned(), dump(trail(t, st, id)))
			}
			switch end {
			case "confirmed":
				owner := mustIncident(t, st, inc.ID)
				owner.RemoveFirst.Outcome = types.RemoveFirstDeleteConfirmed
				owner.State = types.StateVerifying
				if err := st.UpdateIncident(ctx, owner); err != nil {
					t.Fatal(err)
				}
			case "ended":
				endIncident(t, st, inc.ID, types.StateResolved, 0)
				// Reconciliation can run before the next poll. The absence
				// of another open incident does not now allow a cordon.
				advanceResponse(t, c, st, id)
			case "gone":
				delete(q.uids, n.Node)
				endIncident(t, st, id, types.StateNeedsHuman, 0)
			case "reused", "reused after resolution":
				if end == "reused after resolution" {
					endIncident(t, st, inc.ID, types.StateResolved, 0)
				}
				q.uids[n.Node] = "another"
			}
			c = restartWith(t, c, st, q)
			q.deliver(n)
			c.pollInterruptions(ctx)
			if end == "ended" {
				if mustIncident(t, st, id).State.Terminal() {
					t.Fatal("resolving the replacement ended the warning on a live machine")
				}
				delete(q.uids, n.Node)
				c.pollInterruptions(ctx)
			}
			if got := mustIncident(t, st, id).State; got != types.StateResolved {
				t.Fatalf("old response remains in %s: %s", got, dump(trail(t, st, id)))
			}
			if len(q.released) != 0 || len(q.cordoned()) != 0 || q.requests["trainer"] != 1 || len(incidentsOn(t, st)) != 2 {
				t.Fatalf("the response touched the cordon, repeated the warning or reopened: release %v, cordons %v, requests %v", q.released, q.cordoned(), q.requests)
			}
		})
	}
}

// Retry the ingest callback after rolling its first attempt back. The
// replacement has confirmed removal by the time the transaction retries.
type retryTakeoverStore struct {
	*sqlite.Store
	owner   string
	retried bool
}

func (s *retryTakeoverStore) WithTx(ctx context.Context, fn func(store.Tx) error) error {
	if !s.retried {
		rollback := errors.New("retry this transaction")
		err := s.Store.WithTx(ctx, func(tx store.Tx) error {
			if err := fn(tx); err != nil {
				return err
			}
			if _, err := tx.GetOpenIncident(ctx, types.Target{Node: "n1"}, types.ClassCloudInterruption); err != nil {
				return err
			}
			return rollback
		})
		if !errors.Is(err, rollback) {
			return err
		}
		s.retried = true
		owner, err := s.GetIncident(ctx, s.owner)
		if err != nil {
			return err
		}
		owner.RemoveFirst.Outcome = types.RemoveFirstDeleteConfirmed
		owner.State = types.StateVerifying
		if err := s.UpdateIncident(ctx, owner); err != nil {
			return err
		}
	}
	return s.Store.WithTx(ctx, fn)
}

func TestQueuedInterruptionRetryDiscardsRolledBackResponse(t *testing.T) {
	c, st, q, inc := takeoverFixture(t, cloud.RemoveFirstDeleting)
	retry := &retryTakeoverStore{Store: st, owner: inc.ID}
	c.store = retry
	n := queuedSpot("n1")
	q.deliver(n)
	c.pollInterruptions(t.Context())
	if !retry.retried || !q.wasAcked(n.Key) || len(incidentsOn(t, st)) != 1 || len(waitingNotices(t, st)) != 0 || takeoverReceipts(t, st, inc) != 1 || len(c.notifier.(*recordingNotifier).events) != 0 {
		t.Fatal("only the confirmed removal receipt may survive a retry")
	}
}

func TestQueuedInterruptionUsesLiveIdentityAndCloudEnd(t *testing.T) {
	c, st, q, inc := takeoverFixture(t, cloud.RemoveFirstDeleting)
	now := time.Now()
	n := queuedHealth("n1", "private-event", now, now.Add(2*time.Minute), false)
	q.deliver(n)
	q.err = errors.New("unavailable")
	c.pollInterruptions(t.Context())
	if !q.pending(n.Key) || len(incidentsOn(t, st)) != 1 || takeoverReceipts(t, st, inc) != 0 {
		t.Fatal("failed machine read allowed an acknowledgement")
	}
	q.err = nil
	c.pollInterruptions(t.Context())
	id := interruptionIncident(t, st, n.Node).ID
	q.err = errors.New("unavailable")
	c.pollInterruptions(t.Context())
	if mustIncident(t, st, id).State.Terminal() {
		t.Fatal("failed machine read credited removal")
	}
	q.err = nil
	n.Ended = true
	q.deliver(n)
	c.pollInterruptions(t.Context())
	if mustIncident(t, st, id).State != types.StateResolved || len(q.released) != 0 || q.pending(n.Key) {
		t.Fatal("cloud closure must match the digest, close the response and leave the cordon intact")
	}
	for _, entry := range trail(t, st, id) {
		if strings.Contains(fmt.Sprint(entry), "private-event") {
			t.Error("provider event key in the response trail")
		}
	}
}

func TestQueuedInterruptionRestoresDeadlineBeforeWarning(t *testing.T) {
	c, st, q, inc := takeoverFixture(t, cloud.RemoveFirstDeleting)
	ctx := t.Context()
	n := queuedSpot("n1")
	n.Deadline = time.Now().Add(12 * time.Hour)
	q.deliver(n)
	c.pollInterruptions(ctx)
	id := interruptionIncident(t, st, n.Node).ID
	advanceResponse(t, c, st, id)
	if len(q.requests) != 0 {
		t.Fatal("warning before the policy's lead time")
	}
	c = restartWith(t, c, st, q)
	c.mutateRuntimeConfig(func(rc *RuntimeConfig) { rc.Checkpoint = enabledPolicy() })
	n.Deadline = time.Now().Add(2 * time.Minute)
	q.deliver(n)
	c.pollInterruptions(ctx)
	advanceResponse(t, c, st, id)
	warning, found, _, err := c.pendingWarning(ctx, mustIncident(t, st, id))
	if err != nil || !found || !warning.DeadlineAt.Equal(n.Deadline.Add(-interruptionMargin)) || q.requests["trainer"] != 1 || len(q.cordoned()) != 0 || takeoverReceipts(t, st, inc) != 1 {
		t.Fatalf("want a single warning against the moved deadline after restart: %s", dump(trail(t, st, id)))
	}
}

func TestInterruptionWarningAfterHandover(t *testing.T) {
	checkLinkedWarning(t, false)
}

func TestInterruptionWarningAfterResolution(t *testing.T) {
	checkLinkedWarning(t, true)
}

func checkLinkedWarning(t *testing.T, resolve bool) {
	t.Helper()
	for _, source := range []string{"Node", "queue", "moved deadline"} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/restart=%t", source, restart), func(t *testing.T) {
				ctx := t.Context()
				c, st, q, owner := takeoverFixture(t, cloud.RemoveFirstDeleting)
				n := queuedSpot("n1")
				if source == "Node" {
					n = spotTaint(*owner.CloudIdentity)
					q.announce(n)
				} else {
					if source == "moved deadline" {
						n.Deadline = time.Now().Add(12 * time.Hour)
					}
					q.deliver(n)
				}
				c.pollInterruptions(ctx)
				id := interruptionIncident(t, st, n.Node).ID
				if source == "moved deadline" {
					advanceResponse(t, c, st, id)
					if len(q.requests) != 0 {
						t.Fatal("warning before the policy's lead time")
					}
				}
				endIncident(t, st, owner.ID, types.StateNeedsHuman, 0)
				c.pollInterruptions(ctx)
				if resolve {
					if err := c.ResolveIncident(ctx, owner.ID, "person", "kept the machine"); err != nil {
						t.Fatal(err)
					}
					c.pollInterruptions(ctx)
				}
				if restart {
					c = restartWith(t, c, st, q)
					c.mutateRuntimeConfig(func(rc *RuntimeConfig) { rc.Checkpoint = enabledPolicy() })
				}
				if source != "Node" {
					if source == "moved deadline" {
						n.Deadline = time.Now().Add(2 * time.Minute)
					}
					q.deliver(n)
				}
				c.pollInterruptions(ctx)
				if mustIncident(t, st, id).State.Terminal() || len(incidentsOn(t, st)) != 2 {
					t.Fatal("the same machine still needs its original warning")
				}
				advanceResponse(t, c, st, id)
				if q.requests["trainer"] != 1 || len(q.requests) != 1 || len(q.cordoned()) != 0 || len(q.released) != 0 {
					t.Fatalf("requests %v, cordons %v, releases %v", q.requests, q.cordoned(), q.released)
				}
				if source != "Node" && (q.pending(n.Key) || takeoverReceipts(t, st, owner) != 1) {
					t.Fatal("redelivery should reuse the receipt and acknowledge the notice")
				}
				if source == "moved deadline" {
					warning, found, _, err := c.pendingWarning(ctx, mustIncident(t, st, id))
					if err != nil || !found || !warning.DeadlineAt.Equal(n.Deadline.Add(-interruptionMargin)) {
						t.Fatal("the checkpoint must use the new deadline")
					}
				}
				delete(q.uids, n.Node)
				c.pollInterruptions(ctx)
				if mustIncident(t, st, id).State != types.StateResolved || len(q.released) != 0 {
					t.Fatal("the warning must end without releasing the cordon when the machine goes away")
				}
			})
		}
	}
}

func TestInterruptionNotesOtherIncidentOnce(t *testing.T) {
	ctx := t.Context()
	c, st, q, owner := takeoverFixture(t, cloud.RemoveFirstDeleting)
	other := *owner
	other.ID, other.Class, other.State, other.RemoveFirst, other.CloudIdentity = "other", types.ClassECCDBE, types.StateNeedsHuman, nil, nil
	if err := st.CreateIncident(ctx, &other); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		q.deliver(queuedSpot("n1"))
		c.pollInterruptions(ctx)
	}
	id := interruptionIncident(t, st, "n1").ID
	actions, results := trailActions(t, st, other.ID)
	if count(actions, InterruptionAction) != 1 || !strings.Contains(strings.Join(results, "\n"), id) {
		t.Errorf("other incident should name the response once: %v", results)
	}
	actions, _ = trailActions(t, st, owner.ID)
	if count(actions, InterruptionAction) != 0 || len(replacedNodeSignals(t, st, owner.ID)) != 1 {
		t.Errorf("duplicate on replacement: %v", actions)
	}
}

func TestInterruptionLaterReplacement(t *testing.T) {
	for _, secondSource := range []bool{false, true} {
		t.Run(fmt.Sprintf("second-source=%t", secondSource), func(t *testing.T) {
			ctx := t.Context()
			c, st, q, owner := takeoverFixture(t, cloud.RemoveFirstDeleting)
			q.announce(spotTaint(*owner.CloudIdentity))
			c.pollInterruptions(ctx)
			id := interruptionIncident(t, st, owner.Target.Node).ID
			endIncident(t, st, owner.ID, types.StateNeedsHuman, 0)
			if _, _, err := c.ResolveSettledCloudOperation(ctx, owner.ID, "person", "kept the machine", 0, "settle"); err != nil {
				t.Fatal(err)
			}
			later := *owner
			later.ID = "later"
			plan := *owner.RemoveFirst
			plan.Operation = "op-2"
			later.RemoveFirst = &plan
			if err := st.CreateIncident(ctx, &later); err != nil {
				t.Fatal(err)
			}
			c = restartWith(t, c, st, q)
			event := queuedSpot(owner.Target.Node)
			if secondSource {
				q.ackErr = errors.New("lost acknowledgement")
				q.deliver(event)
				c.pollInterruptions(ctx)
				if len(c.notifier.(*recordingNotifier).events) != 0 {
					t.Fatal("a second source repeated the opening notice")
				}
				q.ackErr = nil
				c = restartWith(t, c, st, q)
			}
			c.pollInterruptions(ctx)
			child := mustIncident(t, st, id)
			if child.State.Terminal() || len(incidentsOn(t, st)) != 3 || len(c.notifier.(*recordingNotifier).events) != 0 {
				t.Fatal("another replacement ended or reopened the warning")
			}
			if secondSource {
				notices, err := c.interruptionNotices(ctx, child)
				if err != nil || len(notices) != 2 || q.pending(event.Key) || takeoverReceipts(t, st, &later) != 1 || takeoverReceipts(t, st, owner) != 0 {
					t.Fatalf("want two sources and one receipt on the later replacement: %v %v", notices, err)
				}
			}
			current := mustIncident(t, st, later.ID)
			current.State, current.RemoveFirst.Outcome = types.StateVerifying, types.RemoveFirstDeleteConfirmed
			if err := st.UpdateIncident(ctx, current); err != nil {
				t.Fatal(err)
			}
			c = restartWith(t, c, st, q)
			c.mutateRuntimeConfig(func(rc *RuntimeConfig) { rc.Checkpoint = enabledPolicy() })
			advanceResponse(t, c, st, id)
			c.pollInterruptions(ctx)
			if mustIncident(t, st, id).State != types.StateResolved || len(q.requests)+len(q.cordoned())+len(q.released) != 0 {
				t.Fatal("another replacement confirmed deletion of the same machine")
			}
		})
	}
}

func TestInterruptionOutlivesReplacementRetention(t *testing.T) {
	for _, queueFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("queue-first=%t", queueFirst), func(t *testing.T) {
			ctx := t.Context()
			c, st, q, owner := takeoverFixture(t, cloud.RemoveFirstDeleting)
			now := time.Now()
			n := queuedHealth("n1", "health", now, now.Add(12*time.Hour), false)
			if queueFirst {
				q.deliver(n)
			} else {
				q.announce(spotTaint(*owner.CloudIdentity))
			}
			c.pollInterruptions(ctx)
			id := interruptionIncident(t, st, n.Node).ID
			endIncident(t, st, owner.ID, types.StateNeedsHuman, 0)
			if _, _, err := c.ResolveSettledCloudOperation(ctx, owner.ID, "person", "kept the machine", 0, "settle"); err != nil {
				t.Fatal(err)
			}
			endIncident(t, st, owner.ID, types.StateResolved, 30*time.Minute)
			if _, err := st.Prune(ctx, 0, 20*time.Minute); err != nil {
				t.Fatal(err)
			}
			if _, err := st.GetIncident(ctx, owner.ID); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("owner still present: %v", err)
			}
			entries := len(trail(t, st, owner.ID))
			c = restartWith(t, c, st, q)
			q.announce()
			q.deliver(n)
			c.pollInterruptions(ctx)
			if q.pending(n.Key) || mustIncident(t, st, id).State.Terminal() || len(incidentsOn(t, st)) != 1 {
				t.Fatal("the open response did not retain the queue notice")
			}
			c = restartWith(t, c, st, q)
			c.mutateRuntimeConfig(func(rc *RuntimeConfig) { rc.Checkpoint = enabledPolicy() })
			n.At, n.Deadline = now.Add(time.Second), now.Add(2*time.Minute)
			q.deliver(n)
			c.pollInterruptions(ctx)
			advanceResponse(t, c, st, id)
			if q.pending(n.Key) || q.requests["trainer"] != 1 || len(q.cordoned())+len(q.released) != 0 {
				t.Fatalf("want just the checkpoint request: %v", q.requests)
			}
			if queueFirst {
				w, found, _, err := c.pendingWarning(ctx, mustIncident(t, st, id))
				if err != nil || !found || !w.DeadlineAt.Equal(n.Deadline.Add(-interruptionMargin)) {
					t.Fatal("moved deadline did not survive pruning")
				}
			}
			q.deliver(queuedHealth("n1", "health", now.Add(time.Minute), n.Deadline, true))
			c.pollInterruptions(ctx)
			if mustIncident(t, st, id).State != types.StateResolved {
				t.Fatal("notice ended but response stayed open")
			}
			c = restartWith(t, c, st, q)
			q.deliver(n)
			c.pollInterruptions(ctx)
			if q.pending(n.Key) || len(incidentsOn(t, st)) != 1 || len(q.released) != 0 {
				t.Fatal("redelivery reopened a closed warning after pruning")
			}
			if len(trail(t, st, owner.ID)) != entries {
				t.Fatal("a notice wrote to the pruned replacement")
			}
		})
	}
}

// A queue redelivery can refer to a closed response while an unrelated
// Node notice on the same machine has just disappeared.
func TestQueuedInterruptionReplayWhileOtherNoticeEnds(t *testing.T) {
	ctx := t.Context()
	c, st, q, owner := takeoverFixture(t, cloud.RemoveFirstDeleting)
	now := time.Now()
	n := queuedHealth("n1", "health", now, now.Add(12*time.Hour), false)
	q.deliver(n)
	c.pollInterruptions(ctx)
	first := interruptionIncident(t, st, n.Node)
	endIncident(t, st, owner.ID, types.StateNeedsHuman, 0)
	if err := c.ResolveIncident(ctx, owner.ID, "person", "kept the machine"); err != nil {
		t.Fatal(err)
	}
	q.deliver(queuedHealth("n1", "health", now.Add(time.Minute), n.Deadline, true))
	c.pollInterruptions(ctx)
	if mustIncident(t, st, first.ID).State != types.StateResolved {
		t.Fatal("the original warning did not close")
	}

	c = restartWith(t, c, st, q)
	q.announce(spotTaint(*owner.CloudIdentity))
	c.pollInterruptions(ctx)
	next, err := st.GetOpenIncident(ctx, first.Target, first.Class)
	if err != nil {
		t.Fatal(err)
	}
	q.deliver(n)
	c.pollInterruptions(ctx)
	if q.pending(n.Key) || mustIncident(t, st, next.ID).State.Terminal() || len(q.released) != 0 {
		t.Fatal("the ongoing Node notice still applies")
	}
	q.announce()
	q.deliver(n)
	c.pollInterruptions(ctx)
	if q.pending(n.Key) || mustIncident(t, st, next.ID).State != types.StateResolved || len(q.released) != 1 || q.released[0] != n.Node+"/"+next.ID {
		t.Fatalf("redelivery kept a different incident open or released the wrong cordon: %v", q.released)
	}
}

// After a warning, moving its deadline outside the lead does not make
// the following step eligible to run at a later time.
func TestLinkedHoldAcrossResolutionAndDeadlineChange(t *testing.T) {
	ctx := t.Context()
	c, st, q, owner := takeoverFixture(t, cloud.RemoveFirstDeleting)
	n := queuedSpot("n1")
	q.deliver(n)
	c.pollInterruptions(ctx)
	id := interruptionIncident(t, st, n.Node).ID
	check := func() {
		t.Helper()
		advanceResponse(t, c, st, id)
		row := types.CurrentHold(trail(t, st, id))
		want := "cordon held: This response opened alongside replacement incident " + owner.ID + ". Only the checkpoint warning can run here."
		if row == nil || row.Result != want {
			t.Errorf("wrong hold: %+v", row)
		}
		if q.requests["trainer"] != 1 || len(q.cordoned())+len(q.released) != 0 {
			t.Fatalf("requests %v, cordons %v, releases %v", q.requests, q.cordoned(), q.released)
		}
	}
	check()
	endIncident(t, st, owner.ID, types.StateNeedsHuman, 0)
	if err := c.ResolveIncident(ctx, owner.ID, "person", "kept the machine"); err != nil {
		t.Fatal(err)
	}
	c = restartWith(t, c, st, q)
	c.mutateRuntimeConfig(func(rc *RuntimeConfig) { rc.Checkpoint = enabledPolicy() })
	for _, d := range []time.Duration{12 * time.Hour, 2 * time.Minute} {
		n.Deadline = time.Now().Add(d).UTC()
		q.deliver(n)
		c.pollInterruptions(ctx)
		notices, err := c.interruptionNotices(ctx, mustIncident(t, st, id))
		if err != nil || len(notices) != 1 || !notices[0].Deadline.Equal(n.Deadline) || q.pending(n.Key) {
			t.Fatalf("redelivery %v: %+v, %v", d, notices, err)
		}
		check()
	}
	delete(q.uids, n.Node)
	c.pollInterruptions(ctx)
	if !auditHas(trail(t, st, id), interruptionEndedAction, "The interruption response ended. It opened alongside replacement incident "+owner.ID+" and ran no repair.") {
		t.Fatal("missing closing text")
	}
}
