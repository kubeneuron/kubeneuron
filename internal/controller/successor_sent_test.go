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
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// answeringPool is a pool whose provider records the delete, tells that the
// cloud accepted it when sent is set, and fails with err. With atShutdown it
// does so once the controller running it ends. The pool then shows observed.
type answeringPool struct {
	*successorPlatform
	sent, atShutdown bool
	err              error
	reached          chan struct{}
	calls            int
}

var _ platform.SuccessorDeleteIntents = (*answeringPool)(nil)

func (p *answeringPool) ReplacePinnedNodeWithSuccessorIntents(ctx context.Context, _ cloud.NodeIdentity, _ cloud.Successor, record func() error, intents addfirst.Intents) error {
	if err := record(); err != nil {
		return err
	}
	p.calls++
	if p.atShutdown {
		close(p.reached)
		<-ctx.Done()
	}
	if p.sent {
		intents.Sent()
	}
	return p.err
}

// noDeleteNoteStore refuses every save of an incident that has the note of an
// accepted delete.
type noDeleteNoteStore struct {
	*sqlite.Store
	refused atomic.Int32
}

type noDeleteNoteTx struct {
	store.Tx
	refused *atomic.Int32
}

func (s *noDeleteNoteStore) WithTx(ctx context.Context, fn func(store.Tx) error) error {
	return s.Store.WithTx(ctx, func(tx store.Tx) error { return fn(noDeleteNoteTx{tx, &s.refused}) })
}

func (tx noDeleteNoteTx) UpdateIncident(ctx context.Context, inc *types.Incident) error {
	if inc.Successor != nil && inc.Successor.DeleteSentAt != nil {
		tx.refused.Add(1)
		return errors.New("storage unavailable")
	}
	return tx.Tx.UpdateIncident(ctx, inc)
}

// errSecretAnswer is a cloud answer that names a machine and its group.
var errSecretAnswer = errors.New("group gke-secret-grp: machine i-0secret: connection reset by peer")

// The text an operator gets when the pool did not show a recorded delete done
// within the hour says that the cloud was asked only when the cloud is known
// to have accepted the delete. A pool that is short reads as one whose delete
// is under way, whether or not a delete was sent.
func TestAddFirstHandoverSaysWhetherTheCloudAcceptedTheDelete(t *testing.T) {
	for _, tc := range []struct {
		name             string
		sent, atShutdown bool
		noteLost         bool // the store refuses the note, and the controller restarts
		observed         addfirst.Observation
		observeErr       error
	}{
		{name: "recorded, the group not read, the pool short", observed: addfirst.Deleting},
		{name: "recorded, no read shows the pool", observed: addfirst.Unknown, observeErr: errSecretAnswer},
		{name: "outcome unknown, no read shows the pool", observed: addfirst.Unknown},
		{name: "outcome unknown, the controller stopped", atShutdown: true, observed: addfirst.Deleting},
		{name: "accepted, its end not read", sent: true, observed: addfirst.Deleting},
		{name: "accepted, no read shows the pool", sent: true, observed: addfirst.Unknown, observeErr: errSecretAnswer},
		{name: "accepted, the controller stopped", sent: true, atShutdown: true, observed: addfirst.Deleting},
		{name: "accepted, the note of it not saved", sent: true, noteLost: true, observed: addfirst.Deleting},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sp := newSuccessorPlatform()
			sp.observe = func() (addfirst.Observation, error) { return tc.observed, tc.observeErr }
			c, st, notifier := successorFixture(t, recoverymode.Automatic, sp, "")
			registerSuccessorAgent(t, st, 8)
			p := &answeringPool{successorPlatform: sp, sent: tc.sent, atShutdown: tc.atShutdown, err: errSecretAnswer, reached: make(chan struct{})}
			if tc.observed == addfirst.Deleting {
				p.err = fmt.Errorf("%w: %w", errSecretAnswer, cloud.ErrNeedsOperator)
			}
			c.platform = p
			noNote := &noDeleteNoteStore{Store: st}
			if tc.noteLost {
				c.store = noNote
			}
			accepted := tc.sent && !tc.noteLost
			id := openOn(t, c, "n1")
			if tc.atShutdown {
				crashWhen(t, c, st, id, func(*types.Incident) bool {
					select {
					case <-p.reached:
						return true
					default:
						return false
					}
				})
				c = restartWith(t, c, st, p)
				notifier = &recordingNotifier{}
				c.notifier = notifier
			}
			reconcileUntil(t, c, st, id, func(inc *types.Incident, _ []*types.AuditEntry) bool {
				return inc.State == types.StateEvaluating && inc.Successor.Open() && inc.Successor.DeleteIntentAt != nil
			})
			passes(c, 3)
			if inc := mustIncident(t, st, id); !inc.Successor.Open() || (inc.Successor.DeleteSentAt != nil) != accepted {
				t.Fatalf("successor %+v, want it followed, its delete noted %t%s", inc.Successor, accepted, dump(trail(t, st, id)))
			}
			if tc.noteLost {
				if noNote.refused.Load() == 0 {
					t.Fatal("the store refused no note")
				}
				c = restartWith(t, c, st, p)
				notifier = &recordingNotifier{}
				c.notifier = notifier
			}
			recordedBefore(t, st, id, removeFirstDeadline+time.Minute)
			passes(c, 2)
			inc, entries := mustIncident(t, st, id), trail(t, st, id)
			want := unconfirmedDeleteText(id)
			if accepted {
				want = acceptedDeleteText(id)
			}
			if inc.State != types.StateNeedsHuman || handedOver(entries) != want || inc.Successor.Reason != want {
				t.Fatalf("state = %s, handover %q, successor %+v; want NEEDS_HUMAN with %q%s", inc.State, handedOver(entries), inc.Successor, want, dump(entries))
			}
			if n := notifications(notifier, id, notify.EventNeedsHuman, want); n != 1 {
				t.Fatalf("%d notifications saying %q, want one", n, want)
			}
			for _, e := range entries {
				if !accepted && strings.Contains(e.Result, "asked the cloud to delete") {
					t.Fatalf("entry %s says the cloud was asked: %q", e.Action, e.Result)
				}
				if tc.sent && (strings.Contains(e.Result, "sent no delete") || strings.Contains(e.Result, "no delete was sent")) {
					t.Fatalf("entry %s says no delete was sent: %q", e.Action, e.Result)
				}
				for _, secret := range []string{"i-0secret", "gke-secret-grp", "connection reset"} {
					if strings.Contains(e.Result, secret) {
						t.Fatalf("entry %s shows %q: %q", e.Action, secret, e.Result)
					}
				}
			}
			if _, released, _, _, _ := sp.counts(); released != 0 || p.calls != 1 {
				t.Fatalf("released=%d, deletes asked for %d; want the successor kept and one", released, p.calls)
			}
		})
	}
}

// A delete that was recorded and not sent, and is then sent again from the
// reconcile pass, is an accepted one once the cloud accepts that call.
func TestAddFirstRepeatedDeleteTheCloudAcceptedIsWordedAsAccepted(t *testing.T) {
	for _, sent := range []bool{true, false} {
		t.Run(fmt.Sprintf("accepted %t", sent), func(t *testing.T) {
			sp := newSuccessorPlatform()
			sp.observe = func() (addfirst.Observation, error) { return addfirst.Untouched, nil }
			c, st, _ := successorFixture(t, recoverymode.Automatic, sp, "")
			registerSuccessorAgent(t, st, 8)
			p := &answeringPool{successorPlatform: sp, err: errSecretAnswer}
			c.platform = p
			id := openOn(t, c, "n1")
			reconcileUntil(t, c, st, id, func(inc *types.Incident, _ []*types.AuditEntry) bool {
				return inc.State == types.StateEvaluating && inc.Successor.Open() && inc.Successor.DeleteIntentAt != nil
			})
			p.sent = sent
			untouchedFor(c, mustIncident(t, st, id), 2*untouchedBeforeRepeat)
			passes(c, 1)
			if inc := mustIncident(t, st, id); p.calls != 2 || (inc.Successor.DeleteSentAt != nil) != sent {
				t.Fatalf("%d calls, successor %+v; want the repeat, accepted %t%s", p.calls, inc.Successor, sent, dump(trail(t, st, id)))
			}
			recordedBefore(t, st, id, removeFirstDeadline+time.Minute)
			passes(c, 2)
			want := unconfirmedDeleteText(id)
			if sent {
				want = acceptedDeleteText(id)
			}
			if got := handedOver(trail(t, st, id)); got != want {
				t.Fatalf("handover %q, want %q", got, want)
			}
		})
	}
}

// The note that the cloud accepted a delete goes only on the open operation
// that sent it, and keeps its first time. A store that fails leaves the note
// with the running step, whose own save writes it.
func TestRecordDeleteSent(t *testing.T) {
	first := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, tc := range []struct {
		name          string
		stored        func(*types.SuccessorRecord)
		storeErr      error
		stores, known bool
	}{
		{name: "open", stored: func(*types.SuccessorRecord) {}, stores: true, known: true},
		{name: "ended", stored: func(s *types.SuccessorRecord) { s.Outcome = types.SuccessorHandedOver }, known: true},
		{name: "another operation", stored: func(s *types.SuccessorRecord) { s.Operation = "op-other" }, known: true},
		{name: "noted before", stored: func(s *types.SuccessorRecord) { s.DeleteSentAt = &first }, known: true},
		{name: "the store fails", stored: func(*types.SuccessorRecord) {}, storeErr: errors.New("storage unavailable"), known: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sp := newSuccessorPlatform()
			sp.observe = func() (addfirst.Observation, error) { return addfirst.Unknown, nil }
			c, st, _ := successorFixture(t, recoverymode.Automatic, sp, "")
			registerSuccessorAgent(t, st, 8)
			c.platform = &answeringPool{successorPlatform: sp, err: errSecretAnswer}
			id := openOn(t, c, "n1")
			reconcileUntil(t, c, st, id, func(inc *types.Incident, _ []*types.AuditEntry) bool {
				return inc.State == types.StateEvaluating && inc.Successor.Open() && inc.Successor.DeleteIntentAt != nil
			})
			running := mustIncident(t, st, id)
			stored := running.Clone()
			tc.stored(stored.Successor)
			if err := st.UpdateIncident(t.Context(), stored); err != nil {
				t.Fatal(err)
			}
			before := mustIncident(t, st, id)
			if tc.storeErr != nil {
				c.store = &repinFaultStore{Store: st, failures: 1, err: tc.storeErr}
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel() // The controller is ending.
			c.recordDeleteSent(ctx, running)
			after := mustIncident(t, st, id)
			if tc.stores != (after.Version != before.Version) {
				t.Fatalf("version %d → %d, want written %t", before.Version, after.Version, tc.stores)
			}
			switch at := after.Successor.DeleteSentAt; {
			case tc.stores && (at == nil || !at.Equal(*running.Successor.DeleteSentAt) || running.Version != after.Version):
				t.Fatalf("stored %v at version %d, running %+v at version %d", at, after.Version, running.Successor, running.Version)
			case !tc.stores && before.Successor.DeleteSentAt == nil && at != nil:
				t.Fatalf("stored %v, want no note", at)
			case before.Successor.DeleteSentAt != nil && !at.Equal(first):
				t.Fatalf("stored %v, want the first time kept", at)
			}
			if (running.Successor.DeleteSentAt != nil) != tc.known {
				t.Fatalf("running successor %+v, want it noted %t", running.Successor, tc.known)
			}
		})
	}
}

// A note the store refused is written by the save that ends the operation,
// and the result says removed.
func TestAddFirstDeleteAcceptedWhileTheStoreFailedStillSaysRemoved(t *testing.T) {
	sp := newSuccessorPlatform()
	sp.observe = func() (addfirst.Observation, error) { return addfirst.Unknown, nil }
	c, st, _ := successorFixture(t, recoverymode.Automatic, sp, "")
	registerSuccessorAgent(t, st, 8)
	p := &answeringPool{successorPlatform: sp, err: errSecretAnswer}
	c.platform = p
	id := openOn(t, c, "n1")
	reconcileUntil(t, c, st, id, func(inc *types.Incident, _ []*types.AuditEntry) bool {
		return inc.State == types.StateEvaluating && inc.Successor.Open() && inc.Successor.DeleteIntentAt != nil
	})
	fault := &repinFaultStore{Store: st}
	c.store = fault
	accepted := &acceptedWhileStoreFails{answeringPool: p, fault: fault}
	run := mustIncident(t, st, id)
	run.Attempt++
	res, err := c.replaceRecordingDelete(t.Context(), run, accepted, cloud.NodeIdentity{Node: "n1", InstanceID: run.Successor.Instance})
	if err != nil || !strings.HasPrefix(res.Output, "removed the instance behind n1; successor ") {
		t.Fatalf("result %+v, %v; want removed", res, err)
	}
	if s := mustIncident(t, st, id).Successor; s.Outcome != types.SuccessorReplaced || s.DeleteSentAt == nil {
		t.Fatalf("successor %+v, want it replaced, its delete accepted", s)
	}
}

// acceptedWhileStoreFails is a delete that is made, the store failing its
// next write as the cloud answers.
type acceptedWhileStoreFails struct {
	*answeringPool
	fault *repinFaultStore
}

func (p *acceptedWhileStoreFails) ReplacePinnedNodeWithSuccessorIntents(_ context.Context, _ cloud.NodeIdentity, _ cloud.Successor, record func() error, intents addfirst.Intents) error {
	if err := record(); err != nil {
		return err
	}
	p.fault.failures, p.fault.err = p.fault.calls+1, errors.New("storage unavailable")
	intents.Sent()
	return nil
}
