// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

type receiptReadFailure struct{ store.Store }
type receiptReadTx struct{ store.Tx }

func (s receiptReadFailure) WithTx(ctx context.Context, fn func(store.Tx) error) error {
	return s.Store.WithTx(ctx, func(tx store.Tx) error { return fn(receiptReadTx{tx}) })
}

func (receiptReadTx) LastNodeAuditIncident(context.Context, string, string, string, string) (string, error) {
	return "", errors.New("private receipt lookup error")
}

// A retry must find the receipt on either backend, even if the controller
// stopped before its first attempt to acknowledge the item.
func TestQueuedInterruptionRestartBeforeAck(t *testing.T) {
	for name, open := range pauseQueueStores() {
		for _, phase := range []cloud.RemoveFirstPhase{cloud.RemoveFirstPlanned, cloud.RemoveFirstDeleting, cloud.RemoveFirstDone} {
			t.Run(name+"/"+string(phase), func(t *testing.T) {
				ctx := t.Context()
				st := open(t)
				rig := newPauseQueueRig(t, st)
				q := &takeoverQueue{
					queuePlatform: &queuePlatform{interruptionPlatform: &interruptionPlatform{}},
					machines:      &machines{uids: map[string]string{"node-a": "uid-a"}},
				}
				c := rig.c
				c.platform = q
				pin := machineOf("node-a", "uid-a")
				version := 1
				if phase == cloud.RemoveFirstPlanned {
					version = 0
				}
				inc := removingFirst(types.StateExecuting, version, phase, "", pin, pin.InstanceID)
				if phase == cloud.RemoveFirstDone {
					inc.State, inc.RemoveFirst.Outcome = types.StateVerifying, types.RemoveFirstDeleteConfirmed
				}
				inc.Target.Node, inc.CloudIdentity = pin.Node, &pin
				if err := st.CreateIncident(ctx, inc); err != nil {
					t.Fatal(err)
				}
				if err := st.UpsertNode(ctx, &types.Node{Name: pin.Node, UID: pin.NodeUID}); err != nil {
					t.Fatal(err)
				}
				n := queuedSpot(pin.Node)
				n.InstanceID = pin.InstanceID
				q.deliver(n)

				c.store = receiptReadFailure{st}
				c.pollInterruptions(ctx)
				rows, err := st.AuditTrail(ctx, inc.ID)
				if err != nil {
					t.Fatal(err)
				}
				if !q.pending(n.Key) || q.attempts != 0 || len(rows) != 0 || strings.Contains(rig.log.String(), "private receipt lookup error") {
					t.Fatal("failed receipt lookup must leave the notice queued and keep the cause private")
				}

				// Stop after committing the receipt, before calling the queue.
				c.store = st
				if _, err := c.recordInterruption(ctx, n); err != nil {
					t.Fatal(err)
				}
				if !q.pending(n.Key) || q.attempts != 0 {
					t.Fatal("premature acknowledgement")
				}
				if phase == cloud.RemoveFirstPlanned {
					// An unstarted plan has no ownership. The ordinary notice and
					// interruption incident committed before the simulated crash.
					next := newPauseQueueRig(t, st).c
					next.platform = q
					next.pollInterruptions(ctx)
					all, err := st.ListIncidents(ctx, store.IncidentFilter{Node: pin.Node})
					if err != nil {
						t.Fatal(err)
					}
					if len(all) != 2 || !q.wasAcked(n.Key) || q.pending(n.Key) || q.attempts != 1 {
						t.Fatal("want just the plan and one acknowledged interruption")
					}
					return
				}
				saved, err := st.GetIncident(ctx, inc.ID)
				if err != nil {
					t.Fatal(err)
				}
				saved.State = types.StateNeedsHuman
				if err := st.UpdateIncident(ctx, saved); err != nil {
					t.Fatal(err)
				}
				q.uids[pin.Node] = "uid-b"
				next := newPauseQueueRig(t, st).c
				next.platform = q
				next.pollInterruptions(ctx)
				if !q.wasAcked(n.Key) || q.pending(n.Key) || q.attempts != 1 {
					t.Fatal("redelivery did not acknowledge the committed receipt")
				}
				incidents, err := st.ListIncidents(ctx, store.IncidentFilter{Node: pin.Node})
				if err != nil {
					t.Fatal(err)
				}
				rows, err = st.AuditTrail(ctx, inc.ID)
				if err != nil {
					t.Fatal(err)
				}
				receipts := 0
				for _, r := range rows {
					if r.Action == "interruption-taken-over" {
						receipts++
					}
				}
				want := 1
				if phase == cloud.RemoveFirstDeleting {
					want++
					for _, item := range incidents {
						if item.ID != inc.ID && (item.Class != types.ClassCloudInterruption || item.State != types.StateResolved) {
							t.Fatalf("the former machine's interruption remained in %s", item.State)
						}
					}
				}
				if len(incidents) != want || receipts != 1 {
					t.Fatalf("want %d incidents and one receipt, got %d and %d", want, len(incidents), receipts)
				}
			})
		}
	}
}

// The receipt lives exactly as long as the replacement's audit trail.
func TestQueuedInterruptionReceiptRetention(t *testing.T) {
	ctx := t.Context()
	c, st, q, inc := takeoverFixture(t, cloud.RemoveFirstDone)
	n := queuedSpot("n1")
	q.deliver(n)
	c.pollInterruptions(ctx)
	endIncident(t, st, inc.ID, types.StateResolved, 30*time.Minute)
	for _, tc := range []struct {
		keep time.Duration
		want bool
	}{{0, true}, {40 * time.Minute, true}, {20 * time.Minute, false}} {
		if _, err := st.Prune(ctx, 0, tc.keep); err != nil {
			t.Fatal(err)
		}
		var found bool
		err := st.WithTx(ctx, func(tx store.Tx) error {
			id, err := tx.LastNodeAuditIncident(ctx, n.Node, interruptionTakenOver, "receipt", interruptionReceipt(n))
			found = id == inc.ID
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if found != tc.want {
			t.Fatalf("incident retention %s: receipt present = %t, want %t", tc.keep, found, tc.want)
		}
	}
}

func TestQueuedInterruptionReceiptIdentity(t *testing.T) {
	n := queuedSpot("n1")
	first := interruptionReceipt(n)
	again := n
	again.Deadline = again.Deadline.Add(time.Minute)
	if interruptionReceipt(again) != first {
		t.Fatal("a changed deadline alone changed the receipt")
	}
	differentNode, differentSource, differentKey := n, n, n
	differentNode.Node = "n2"
	differentSource.Source += "/other"
	differentKey.Key += "-other"
	if interruptionReceipt(differentNode) == first || interruptionReceipt(differentSource) == first || interruptionReceipt(differentKey) == first {
		t.Fatal("a distinct delivery matched the original receipt")
	}
}
