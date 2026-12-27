// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/notify/webhook"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// stopAtHandover is the store of a controller that stops right after it saved
// a replacement as handed over: that write is made, and no later one is.
type stopAtHandover struct {
	*sqlite.Store
	stopped atomic.Bool
}

var errStopped = errors.New("the controller stopped")

func (s *stopAtHandover) WithTx(ctx context.Context, fn func(store.Tx) error) error {
	if s.stopped.Load() {
		return errStopped
	}
	saved := false
	err := s.Store.WithTx(ctx, func(tx store.Tx) error { return fn(handoverWatchTx{tx, &saved}) })
	if err == nil && saved {
		s.stopped.Store(true)
	}
	return err
}

func (s *stopAtHandover) UpdateIncident(ctx context.Context, inc *types.Incident) error {
	if s.stopped.Load() {
		return errStopped
	}
	return s.Store.UpdateIncident(ctx, inc)
}

func (s *stopAtHandover) AppendAudit(ctx context.Context, e *types.AuditEntry) error {
	if s.stopped.Load() {
		return errStopped
	}
	return s.Store.AppendAudit(ctx, e)
}

type handoverWatchTx struct {
	store.Tx
	saved *bool
}

func (tx handoverWatchTx) UpdateIncident(ctx context.Context, inc *types.Incident) error {
	if s := inc.Successor; s != nil && s.Outcome == types.SuccessorHandedOver && !inc.State.Halted() {
		*tx.saved = true
	}
	return tx.Tx.UpdateIncident(ctx, inc)
}

// savedHandoverCase is one way a replacement is saved as handed over before
// its incident goes to a person.
type savedHandoverCase struct {
	name string
	// setup returns the installation with its incident, one or more reconcile
	// passes before the hand-over.
	setup func(t *testing.T) (*Controller, *sqlite.Store, platform.Platform, *successorPlatform, string)
	// want, when set, is what the person reads.
	want func(id string) string
}

func savedHandoverCases() []savedHandoverCase {
	type installation = func(t *testing.T) (*Controller, *sqlite.Store, platform.Platform, *successorPlatform, string)
	notSent := func(err error) installation {
		return func(t *testing.T) (*Controller, *sqlite.Store, platform.Platform, *successorPlatform, string) {
			sp := newSuccessorPlatform()
			sp.replaceErr = err
			sp.observe = func() (addfirst.Observation, error) { return addfirst.Deleting, nil }
			c, st, _ := successorFixture(t, recoverymode.Automatic, sp, "")
			registerSuccessorAgent(t, st, 8)
			return c, st, sp, sp, openOn(t, c, "n1")
		}
	}
	identity := func(phase string) installation {
		return func(t *testing.T) (*Controller, *sqlite.Store, platform.Platform, *successorPlatform, string) {
			cc := newCrashingCloud(nodeLingers, afterIntent)
			c, st := crashingFixture(t, cc)
			plat := inconsistentGroup{cc, phase}
			if phase == "first request" {
				c = restartWith(t, c, st, plat)
			}
			id := openOn(t, c, "n1")
			if phase != "first request" {
				crashWhen(t, c, st, id, func(*types.Incident) bool { return cc.stopped() })
				c = restartWith(t, c, st, plat)
			}
			return c, st, plat, cc.successorPlatform, id
		}
	}
	return []savedHandoverCase{
		{name: "the pool was not as planned", setup: notSent(unsentDelete())},
		{name: "the pool could not be confirmed", setup: notSent(errors.Join(addfirst.ErrDeleteUnsent, cloud.ErrNeedsOperator))},
		{name: "another group at the request", setup: identity("first request")},
		{name: "another group after the request", setup: identity("after restart")},
		{name: "another group at the end", setup: identity("finish")},
		{name: "a late successor of a node that is gone", setup: func(t *testing.T) (*Controller, *sqlite.Store, platform.Platform, *successorPlatform, string) {
			p := newSuccessorPlatform()
			p.nodeReady = false // never ready
			c, st, _ := successorFixtureTimeout(t, recoverymode.Automatic, p, "", time.Hour)
			id := openOn(t, c, "n1")
			// The step waits for the successor until its timeout. Stop it, so
			// that a caller can replace the store before the next one starts.
			crashWhen(t, c, st, id, func(inc *types.Incident) bool {
				return inc.Successor != nil && inc.Successor.Phase == cloud.SuccessorCreated && inc.Successor.Node != ""
			})
			c = restartWith(t, c, st, p)
			p.removeOutside("n1", false)
			inc := mustIncident(t, st, id)
			inc.Successor.RequestedAt = inc.Successor.RequestedAt.Add(-2 * time.Hour)
			if err := st.UpdateIncident(t.Context(), inc); err != nil {
				t.Fatal(err)
			}
			return c, st, p, p, id
		}},
		{name: "a late successor whose removal is not confirmed", setup: func(t *testing.T) (*Controller, *sqlite.Store, platform.Platform, *successorPlatform, string) {
			p := newSuccessorPlatform()
			p.nodeReady = false // never ready
			p.releaseErr = fmt.Errorf("private-project: %w", cloud.ErrNeedsOperator)
			c, st, _ := successorFixtureTimeout(t, recoverymode.Automatic, p, "", 50*time.Millisecond)
			return c, st, p, p, openOn(t, c, "n1")
		}},
		{name: "a kept successor while its step waits for approval", setup: func(t *testing.T) (*Controller, *sqlite.Store, platform.Platform, *successorPlatform, string) {
			c, st, p, _, id := successorReadyAtReplace(t)
			p.mu.Lock()
			p.observe = func() (addfirst.Observation, error) { return addfirst.Untouched, nil }
			p.mu.Unlock()
			p.removeOutside("n1", false)
			c.resolveIncidentsOnVanishedNodes(t.Context())
			confirmNodeGoneAfter(t, 0)
			return c, st, p, p, id
		}},
		{name: "the request needs an operator", setup: func(t *testing.T) (*Controller, *sqlite.Store, platform.Platform, *successorPlatform, string) {
			p := newSuccessorPlatform()
			p.ambiguous = true
			p.ambiguousErr = fmt.Errorf("private-project: %w", cloud.ErrNeedsOperator)
			c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
			return c, st, p, p, openOn(t, c, "n1")
		}, want: providerHandoverText},
		{name: "the delete needs an operator", setup: func(t *testing.T) (*Controller, *sqlite.Store, platform.Platform, *successorPlatform, string) {
			c, st, plat, p, id := notSent(fmt.Errorf("private-project: %w", cloud.ErrNeedsOperator))(t)
			p.observe = func() (addfirst.Observation, error) { return addfirst.Unknown, nil }
			return c, st, plat, p, id
		}, want: providerHandoverText},
		{name: "no capacity, and removing what was requested is not confirmed", setup: func(t *testing.T) (*Controller, *sqlite.Store, platform.Platform, *successorPlatform, string) {
			p := newSuccessorPlatform()
			p.capacity = fmt.Errorf("private-project: %w", cloud.ErrReplacementCapacity)
			p.releaseErr = fmt.Errorf("private-project: %w", cloud.ErrNeedsOperator)
			c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
			return c, st, p, p, openOn(t, c, "n1")
		}},
	}
}

// providerHandoverText is what an operator reads about a replacement the
// provider could not continue.
func providerHandoverText(id string) string {
	return "The replacement was handed to an operator: " + errorKind(cloud.ErrNeedsOperator) + cloudLogHint +
		" Check which machines remain in pool train and its size, then run " + settlementCommand(id)
}

// movedToAPerson is what the entry that moved the incident to a person says.
func movedToAPerson(entries []*types.AuditEntry) string {
	for _, e := range entries {
		if e.ToState == types.StateNeedsHuman && e.FromState != e.ToState {
			return e.Result
		}
	}
	return ""
}

// atHandover runs reconcile passes until the replacement is handed over.
func atHandover(t *testing.T, c *Controller, st *sqlite.Store, id string) {
	t.Helper()
	inc, entries := reconcileUntil(t, c, st, id, func(inc *types.Incident, _ []*types.AuditEntry) bool {
		return inc.Successor != nil && inc.Successor.Outcome == types.SuccessorHandedOver
	})
	if s := inc.Successor; s == nil || s.Outcome != types.SuccessorHandedOver {
		t.Fatalf("state = %s, successor %+v; want it handed over%s", inc.State, s, dump(entries))
	}
}

// A controller that stops after it saved a replacement as handed over, and
// before its incident went to a person, leaves that to the next one: the
// person reads what they would have read without the stop, once, and neither
// another step nor the next playbook starts.
func TestSavedHandoverReachesAPersonAfterAStop(t *testing.T) {
	for _, tc := range savedHandoverCases() {
		t.Run(tc.name, func(t *testing.T) {
			uninterrupted, ust, _, _, control := tc.setup(t)
			atHandover(t, uninterrupted, ust, control)
			text := movedToAPerson(trail(t, ust, control))
			if text == "" {
				t.Fatalf("no hand-over without a stop%s", dump(trail(t, ust, control)))
			}
			want := func(id string) string { return strings.ReplaceAll(text, control, id) }

			c, st, plat, sp, id := tc.setup(t)
			withNextPlaybook(t, c)
			stop := &stopAtHandover{Store: st}
			c.store = stop
			atHandover(t, c, st, id)
			saved := mustIncident(t, st, id)
			if !stop.stopped.Load() || saved.State.Halted() || saved.Playbook != "cloud-replace" {
				t.Fatalf("state = %s, playbook %s; want the controller stopped before the incident moved%s", saved.State, saved.Playbook, dump(trail(t, st, id)))
			}
			requests, released, replaced, plain, drained := sp.counts()

			c = restartWith(t, c, st, plat)
			for range 4 {
				c.reconcile(t.Context())
				waitStepDone(t, c, id)
				c.resolveIncidentsOnVanishedNodes(t.Context())
			}
			inc, entries := mustIncident(t, st, id), trail(t, st, id)
			if inc.State != types.StateNeedsHuman || inc.Playbook != "cloud-replace" || auditHas(entries, "escalate", "") {
				t.Fatalf("state = %s, playbook %s; want it with a person in its own playbook%s", inc.State, inc.Playbook, dump(entries))
			}
			if got := movedToAPerson(entries); got != want(id) {
				t.Fatalf("hand-over %q, want %q", got, want(id))
			}
			if s := inc.Successor; s.Outcome != types.SuccessorHandedOver || s.Reason != saved.Successor.Reason {
				t.Fatalf("successor %+v, want it as saved: %+v", s, saved.Successor)
			}
			notifier := c.notifier.(*recordingNotifier)
			if n, all := notifications(notifier, id, notify.EventNeedsHuman, want(id)), notifications(notifier, id, notify.EventNeedsHuman, ""); n != 1 || all != 1 {
				t.Fatalf("%d hand-overs sent, %d of them saying %q; want one", all, n, want(id))
			}
			if a, b, d, e, f := sp.counts(); a != requests || b != released || d != replaced || e != plain || f != drained {
				t.Fatalf("the cloud or the node was changed after the restart%s", dump(entries))
			}
		})
	}
}

// Without a stop, a replacement handed over goes to a person too, once, and
// the next playbook does not start.
func TestHandedOverReplacementStartsNoNextPlaybook(t *testing.T) {
	for _, tc := range savedHandoverCases() {
		t.Run(tc.name, func(t *testing.T) {
			c, st, _, _, id := tc.setup(t)
			withNextPlaybook(t, c)
			atHandover(t, c, st, id)
			for range 4 {
				c.reconcile(t.Context())
				waitStepDone(t, c, id)
			}
			inc, entries := mustIncident(t, st, id), trail(t, st, id)
			if inc.State != types.StateNeedsHuman || inc.Playbook != "cloud-replace" || auditHas(entries, "escalate", "") {
				t.Fatalf("state = %s, playbook %s; want it with a person in its own playbook%s", inc.State, inc.Playbook, dump(entries))
			}
			got := movedToAPerson(entries)
			if got == "" || tc.want != nil && got != tc.want(id) {
				t.Fatalf("hand-over %q%s", got, dump(entries))
			}
			if n := notifications(c.notifier.(*recordingNotifier), id, notify.EventNeedsHuman, ""); n != 1 {
				t.Fatalf("%d hand-overs sent, want one", n)
			}
		})
	}
}

// needsHumanRefusingStore refuses the first write that sends an incident to
// a person.
type needsHumanRefusingStore struct {
	*sqlite.Store
	refused *atomic.Bool
}

func (s needsHumanRefusingStore) WithTx(ctx context.Context, fn func(store.Tx) error) error {
	return s.Store.WithTx(ctx, func(tx store.Tx) error { return fn(needsHumanRefusingTx{tx, s.refused}) })
}

type needsHumanRefusingTx struct {
	store.Tx
	refused *atomic.Bool
}

func (tx needsHumanRefusingTx) UpdateIncident(ctx context.Context, inc *types.Incident) error {
	if inc.State == types.StateNeedsHuman && tx.refused.CompareAndSwap(false, true) {
		return errors.New("store unavailable")
	}
	return tx.Tx.UpdateIncident(ctx, inc)
}

// Without a restart, a write that fails between the two leaves the incident
// to the next pass in the same way.
func TestSavedHandoverReachesAPersonAfterAFailedWrite(t *testing.T) {
	sp := newSuccessorPlatform()
	sp.replaceErr = unsentDelete()
	c, st, notifier := successorFixture(t, recoverymode.Automatic, sp, "")
	withNextPlaybook(t, c)
	var refused atomic.Bool
	c.store = needsHumanRefusingStore{st, &refused}
	registerSuccessorAgent(t, st, 8)
	id := openOn(t, c, "n1")
	inc, entries := reconcileUntil(t, c, st, id, func(inc *types.Incident, _ []*types.AuditEntry) bool {
		return inc.State.Halted() || inc.Playbook == "after"
	})
	if !refused.Load() || inc.State != types.StateNeedsHuman || inc.Playbook != "cloud-replace" || handedOver(entries) != changedPoolText(id) {
		t.Fatalf("refused=%v state=%s playbook=%s%s", refused.Load(), inc.State, inc.Playbook, dump(entries))
	}
	if n := notifications(notifier, id, notify.EventNeedsHuman, changedPoolText(id)); n != 1 {
		t.Fatalf("%d hand-overs sent, want one", n)
	}
}

// refusingHandoverStore refuses to save a replacement as handed over while
// refuse is set, and counts the refusals.
type refusingHandoverStore struct {
	*sqlite.Store
	refuse  *atomic.Bool
	refused *atomic.Int32
}

func refuseHandovers(st *sqlite.Store) refusingHandoverStore {
	s := refusingHandoverStore{st, new(atomic.Bool), new(atomic.Int32)}
	s.refuse.Store(true)
	return s
}

func (s refusingHandoverStore) WithTx(ctx context.Context, fn func(store.Tx) error) error {
	return s.Store.WithTx(ctx, func(tx store.Tx) error { return fn(refusingHandoverTx{tx, s}) })
}

type refusingHandoverTx struct {
	store.Tx
	s refusingHandoverStore
}

func (tx refusingHandoverTx) UpdateIncident(ctx context.Context, inc *types.Incident) error {
	if s := inc.Successor; s != nil && s.Outcome == types.SuccessorHandedOver && tx.s.refuse.Load() {
		tx.s.refused.Add(1)
		return errors.New("store unavailable")
	}
	return tx.Tx.UpdateIncident(ctx, inc)
}

// refusedHandover runs tc until the store refused its hand-over.
func refusedHandover(t *testing.T, tc savedHandoverCase) (*Controller, refusingHandoverStore, *successorPlatform, string) {
	t.Helper()
	c, st, _, sp, id := tc.setup(t)
	withNextPlaybook(t, c)
	refusing := refuseHandovers(st)
	c.store = refusing
	_, entries := reconcileUntil(t, c, st, id, func(inc *types.Incident, _ []*types.AuditEntry) bool {
		return refusing.refused.Load() > 0 || inc.State.Halted() || inc.Playbook == "after"
	})
	waitStepDone(t, c, id)
	if refusing.refused.Load() == 0 {
		t.Fatalf("no hand-over was refused%s", dump(entries))
	}
	return c, refusing, sp, id
}

// A hand-over the store does not take holds the incident where it is: no
// later pass asks the cloud for anything or starts the next playbook, and
// once the store takes it the person reads, once, what they would have read
// at first.
func TestHandoverTheStoreRefusesIsSavedLater(t *testing.T) {
	for _, tc := range savedHandoverCases() {
		t.Run(tc.name, func(t *testing.T) {
			control, cst, _, _, controlID := tc.setup(t)
			atHandover(t, control, cst, controlID)
			text := movedToAPerson(trail(t, cst, controlID))
			if text == "" {
				t.Fatalf("no hand-over with a store that works%s", dump(trail(t, cst, controlID)))
			}

			c, st, sp, id := refusedHandover(t, tc)
			want := strings.ReplaceAll(text, controlID, id)
			requests, released, replaced, plain, drained := sp.counts()
			pass := func() {
				afterRetryWait(c)
				c.reconcile(t.Context())
				waitStepDone(t, c, id)
			}
			before := st.refused.Load()
			for range 3 {
				pass()
			}
			inc, entries := mustIncident(t, st.Store, id), trail(t, st.Store, id)
			if st.refused.Load() == before || inc.State.Halted() || inc.Playbook != "cloud-replace" || !inc.Successor.Open() {
				t.Fatalf("%d refusals, state %s, playbook %s, successor %+v; want the hand-over tried again and the incident held%s",
					st.refused.Load()-before, inc.State, inc.Playbook, inc.Successor, dump(entries))
			}
			st.refuse.Store(false)
			for range 4 {
				pass()
			}
			inc, entries = mustIncident(t, st.Store, id), trail(t, st.Store, id)
			if inc.State != types.StateNeedsHuman || inc.Playbook != "cloud-replace" || inc.Successor.Outcome != types.SuccessorHandedOver || !inc.Successor.OwnReason {
				t.Fatalf("state %s, playbook %s, successor %+v; want it with a person in its own playbook%s", inc.State, inc.Playbook, inc.Successor, dump(entries))
			}
			if got := movedToAPerson(entries); got != want {
				t.Fatalf("hand-over %q, want %q", got, want)
			}
			if n := notifications(c.notifier.(*recordingNotifier), id, notify.EventNeedsHuman, ""); n != 1 {
				t.Fatalf("%d hand-overs sent, want one", n)
			}
			if a, b, d, e, f := sp.counts(); a != requests || b != released || d != replaced || e != plain || f != drained {
				t.Fatalf("the cloud or the node was changed while the hand-over was not saved%s", dump(entries))
			}
		})
	}
}

// Until the store takes the hand-over, the incident can end or an operator
// can settle the replacement. The first leaves the operator a notice in place
// of the hand-over; the second needs none.
func TestIncidentEndsBeforeItsHandoverIsSaved(t *testing.T) {
	for _, tc := range savedHandoverCases() {
		for _, settled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/settled %v", tc.name, settled), func(t *testing.T) {
				c, st, _, id := refusedHandover(t, tc)
				inc := mustIncident(t, st.Store, id)
				inc.State = types.StateResolved
				if settled {
					now := time.Now()
					inc.Successor.Outcome, inc.Successor.Reason, inc.Successor.EndedAt = settledByOperator, "looked", &now
				}
				if err := st.UpdateIncident(t.Context(), inc); err != nil {
					t.Fatal(err)
				}
				st.refuse.Store(false)
				for range 2 {
					afterRetryWait(c)
					c.reconcile(t.Context())
					c.sweepSuccessorNotices(t.Context())
				}
				if _, kept := c.unsavedHandovers.Load(id); kept {
					t.Error("the hand-over is still kept to be saved")
				}
				got := mustIncident(t, st.Store, id)
				outcome, notices := types.SuccessorHandedOver, 1
				if settled {
					outcome, notices = settledByOperator, 0
				}
				if n := len(successorKept(c.notifier.(*recordingNotifier), id)); got.State != types.StateResolved || got.Successor.Outcome != outcome || n != notices {
					t.Fatalf("state %s, successor %+v, %d notices; want %s and %d notices%s", got.State, got.Successor, n, outcome, notices, dump(trail(t, st.Store, id)))
				}
			})
		}
	}
}

// uncordonFailing is a platform whose releases of a cordon fail with err while
// failing is set.
type uncordonFailing struct {
	*releasePlatform
	failing *atomic.Bool
	err     error
}

func (p uncordonFailing) ReleaseCordonOwners(ctx context.Context, node string, owners []string) (bool, int, error) {
	if p.failing.Load() {
		return false, 0, p.err
	}
	return p.releasePlatform.ReleaseCordonOwners(ctx, node, owners)
}

// A removal that cordoned the replacement and then went to a person returns
// the node to service also when its hand-over is saved on a later pass, for an
// incident that ended meanwhile too. While the release fails, with a refusal
// or without an answer, the person reads that the node can still be cordoned,
// and the janitor goes on trying.
func TestHandoverSavedLaterReleasesTheSuccessor(t *testing.T) {
	const cordonedCase = "a late successor whose removal is not confirmed"
	i := slices.IndexFunc(savedHandoverCases(), func(tc savedHandoverCase) bool { return tc.name == cordonedCase })
	if i < 0 {
		t.Fatalf("no case %q", cordonedCase)
	}
	for _, ended := range []bool{false, true} {
		for _, failure := range []error{nil, errors.New("private-project: the read was not answered in time"), fmt.Errorf("private-project: %w", platform.ErrNodeChangeRefused)} {
			t.Run(fmt.Sprintf("incident ended %v/release fails with %v", ended, failure), func(t *testing.T) {
				ctx := t.Context()
				c, st, sp, id := refusedHandover(t, savedHandoverCases()[i])
				if owner := successorReleaseOwner(id); !slices.Contains(sp.cordoned[successorNodeName], owner) {
					t.Fatalf("%s has the holders %v; want %s", successorNodeName, sp.cordoned[successorNodeName], owner)
				}
				plat := uncordonFailing{&releasePlatform{successorPlatform: sp}, new(atomic.Bool), failure}
				plat.failing.Store(failure != nil)
				c.platform = plat
				pass := func() {
					afterRetryWait(c)
					c.reconcile(ctx)
					waitStepDone(t, c, id)
				}
				for range 3 {
					pass() // still refused: the warning must not add up
				}
				if ended {
					inc := mustIncident(t, st.Store, id)
					inc.State = types.StateResolved
					if err := st.UpdateIncident(ctx, inc); err != nil {
						t.Fatal(err)
					}
				}
				st.refuse.Store(false)
				for range 3 {
					pass()
				}
				inc, entries := mustIncident(t, st.Store, id), trail(t, st.Store, id)
				if inc.Successor.Outcome != types.SuccessorHandedOver || len(sp.released) != 0 {
					t.Fatalf("state %s, successor %+v; want it handed over%s", inc.State, inc.Successor, dump(entries))
				}
				if cordoned := sp.cordonedNode(successorNodeName); cordoned != (failure != nil) {
					t.Fatalf("%s cordoned = %v after the hand-over was saved, without the janitor", successorNodeName, cordoned)
				}
				h := unconfirmedSuccessorHandover("n1", "train", id)
				if failure != nil {
					h.What += " " + successorHoldKeptWarning(successorNodeName)
				}
				if inc.Successor.Reason != h.message() || !inc.Successor.OwnReason {
					t.Fatalf("reason %q, want %q", inc.Successor.Reason, h.message())
				}
				said := movedToAPerson(entries)
				if ended {
					kept := successorKept(c.notifier.(*recordingNotifier), id)
					if len(kept) != 1 {
						t.Fatalf("%d notices, want one", len(kept))
					}
					said = kept[0].Message
				}
				if strings.Contains(said, successorHoldKeptWarning(successorNodeName)) != (failure != nil) || strings.Contains(said, "private-project") {
					t.Fatalf("the person reads %q", said)
				}
				plat.failing.Store(false)
				c.reconcileCordonedNodes(ctx)
				if sp.cordonedNode(successorNodeName) {
					t.Fatalf("%s has the holders %v after the janitor's pass", successorNodeName, sp.cordoned[successorNodeName])
				}
			})
		}
	}
}

// A release that failed is tried again with the hand-over that is not saved
// yet: when it succeeds first, the node is back in service and the saved text
// has no warning.
func TestHoldReleasedBeforeItsHandoverIsSavedLeavesNoWarning(t *testing.T) {
	ctx := t.Context()
	cases := savedHandoverCases()
	i := slices.IndexFunc(cases, func(tc savedHandoverCase) bool { return tc.name == "a late successor whose removal is not confirmed" })
	c, st, sp, id := refusedHandover(t, cases[i])
	plat := uncordonFailing{&releasePlatform{successorPlatform: sp}, new(atomic.Bool), errors.New("no answer")}
	plat.failing.Store(true)
	c.platform = plat
	pass := func() {
		afterRetryWait(c)
		c.reconcile(ctx)
		waitStepDone(t, c, id)
	}
	pass()
	pass()
	if !sp.cordonedNode(successorNodeName) {
		t.Fatal("the node was released while its release fails")
	}
	plat.failing.Store(false)
	pass()
	if sp.cordonedNode(successorNodeName) {
		t.Fatalf("%s has the holders %v; want none before the hand-over is saved", successorNodeName, sp.cordoned[successorNodeName])
	}
	st.refuse.Store(false)
	pass()
	h := unconfirmedSuccessorHandover("n1", "train", id)
	if inc := mustIncident(t, st.Store, id); inc.Successor.Outcome != types.SuccessorHandedOver || inc.Successor.Reason != h.message() {
		t.Fatalf("successor %+v, want the reason %q", inc.Successor, h.message())
	}
}

// The node is returned to service on the same pass also when the hand-over was
// saved with the replacement and only the incident did not follow it.
func TestHandoverSavedWithoutItsIncidentReleasesTheSuccessor(t *testing.T) {
	c, st, p, id := abandonedReplacement(t, false)
	p.releaseErr = cloud.ErrNeedsOperator
	var refused atomic.Bool
	c.store = needsHumanRefusingStore{st, &refused}
	inc, err := release(t, c, st, id)
	if err == nil || !refused.Load() || inc.Successor.Outcome != types.SuccessorHandedOver || inc.State.Halted() {
		t.Fatalf("err %v, state %s, successor %+v; want the hand-over saved with the replacement only", err, inc.State, inc.Successor)
	}
	if p.cordonedNode(successorNodeName) {
		t.Fatalf("%s has the holders %v", successorNodeName, p.cordoned[successorNodeName])
	}
}

// A controller that starts while a hand-over is not saved finds the operation
// open and follows it from the cloud, whatever the store does. The incident
// ends with a person, once, and the next playbook never starts. A removal of
// the old machine that was recorded is followed until its deadline first.
func TestStopBeforeAHandoverIsSavedStartsNoNextPlaybook(t *testing.T) {
	for _, tc := range savedHandoverCases() {
		for _, refuse := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/store still refuses %v", tc.name, refuse), func(t *testing.T) {
				var plat platform.Platform
				setup := tc.setup
				tc.setup = func(t *testing.T) (*Controller, *sqlite.Store, platform.Platform, *successorPlatform, string) {
					c, st, p, sp, id := setup(t)
					plat = p
					return c, st, p, sp, id
				}
				c, st, sp, id := refusedHandover(t, tc)
				_, _, replaced, plain, _ := sp.counts()
				st.refuse.Store(refuse)
				c = restartWith(t, c, st.Store, plat)
				c.store = st
				pass := func() {
					afterRetryWait(c)
					c.reconcile(t.Context())
					waitStepDone(t, c, id)
				}
				if inc := mustIncident(t, st.Store, id); inc.Successor.DeleteIntentAt != nil {
					for range 3 {
						pass()
					}
					inc = mustIncident(t, st.Store, id)
					if inc.Successor.Open() == inc.State.Halted() || inc.Playbook != "cloud-replace" {
						t.Fatalf("state %s, playbook %s, successor %+v; want the recorded removal followed, or a person%s",
							inc.State, inc.Playbook, inc.Successor, dump(trail(t, st.Store, id)))
					}
					if inc.Successor.Open() {
						overdue := inc.Successor.DeleteIntentAt.Add(-removeFirstDeadline)
						inc.Successor.DeleteIntentAt = &overdue
						if err := st.UpdateIncident(t.Context(), inc); err != nil {
							t.Fatal(err)
						}
					}
				}
				if refuse {
					before := st.refused.Load()
					for range 6 {
						pass()
					}
					if inc := mustIncident(t, st.Store, id); st.refused.Load() == before || !inc.Successor.Open() || inc.State.Halted() || inc.Playbook != "cloud-replace" {
						t.Fatalf("%d refusals, state %s, playbook %s, successor %+v; want the operation open and the incident held%s",
							st.refused.Load()-before, inc.State, inc.Playbook, inc.Successor, dump(trail(t, st.Store, id)))
					}
					st.refuse.Store(false)
				}
				for range 6 {
					pass()
				}
				inc, entries := mustIncident(t, st.Store, id), trail(t, st.Store, id)
				if inc.State != types.StateNeedsHuman || inc.Playbook != "cloud-replace" || auditHas(entries, "escalate", "") || inc.Successor.Outcome != types.SuccessorHandedOver {
					t.Fatalf("state %s, playbook %s, successor %+v; want it with a person in its own playbook%s", inc.State, inc.Playbook, inc.Successor, dump(entries))
				}
				if n := notifications(c.notifier.(*recordingNotifier), id, notify.EventNeedsHuman, ""); n != 1 {
					t.Fatalf("%d hand-overs sent, want one", n)
				}
				if _, _, d, e, _ := sp.counts(); d != replaced || e != plain {
					t.Fatalf("a machine was replaced after the restart%s", dump(entries))
				}
			})
		}
	}
}

// A controller that stops while it keeps the successor of a gone node, for an
// incident that waits outside a step, leaves one hand-over and no notice with
// another text.
func TestStopWhileKeepingASweptSuccessorSendsOneHandover(t *testing.T) {
	ctx := t.Context()
	p := newSuccessorPlatform()
	c, st, _ := successorFixture(t, recoverymode.Approval, p, "")
	registerOldNode(t, st, 8, types.AcceleratorVendorNVIDIA)
	id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
	parked := parkedAt(t, c, st, id, "cordon")
	timeout := recoverymode.EffectiveSuccessorTimeout(c.incidentPolicy(ctx, parked).SuccessorTimeout)
	parked.Successor = &types.SuccessorRecord{Successor: cloud.Successor{Operation: successorOperation(parked), Instance: "i-n1", Pool: "train",
		Phase: cloud.SuccessorRequested, RequestedAt: time.Now().Add(-2 * timeout)}}
	if err := st.UpdateIncident(ctx, parked); err != nil {
		t.Fatal(err)
	}
	p.removeOutside("n1", false)
	stop := &stopAtHandover{Store: st}
	c.store = stop
	c.sweepSuccessors(ctx)
	if got := mustIncident(t, st, id); !stop.stopped.Load() || got.State.Halted() {
		t.Fatalf("state %s, successor %+v; want the controller stopped between the two writes", got.State, got.Successor)
	}
	c = restartWith(t, c, st, p)
	for range 3 {
		c.reconcile(ctx)
		waitStepDone(t, c, id)
		c.sweepSuccessors(ctx)
		c.sweepSuccessorNotices(ctx)
	}
	notifier, want := c.notifier.(*recordingNotifier), lateSuccessorKeptHandover(parked, timeout).message()
	if n, all := notifications(notifier, id, notify.EventNeedsHuman, want), notifications(notifier, id, notify.EventNeedsHuman, ""); n != 1 || all != 1 || len(successorKept(notifier, id)) != 0 {
		t.Fatalf("%d hand-overs, %d of them saying %q, %d notices; want one hand-over", all, n, want, len(successorKept(notifier, id)))
	}
	if got := mustIncident(t, st, id); got.State != types.StateNeedsHuman || got.Successor.NoticeState != "" {
		t.Fatalf("state %s, successor %+v; want it with a person", got.State, got.Successor)
	}
}

// A controller that starts brings back the accelerator stack of a node and
// sends its incidents back to the step that stopped it. An incident whose
// replacement is saved as handed over goes to a person instead, whichever of
// the two comes first.
func TestSavedHandoverIsNotRewound(t *testing.T) {
	for _, rewindFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("rewind first %v", rewindFirst), func(t *testing.T) {
			c, st := stackTestController(t, &stackPlatform{})
			engine, err := playbook.NewEngine(map[string]*playbook.Playbook{"reset": {Name: "reset", Target: "gpu", Steps: []playbook.Step{
				{Name: "quiesce", Action: "platform.quiesce_accelerator_stack"},
				{Name: "replace", Action: "platform.replace_node"},
			}}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			c.SetEngine(engine)
			inc := resetIncident()
			inc.Playbook, inc.StepIndex, inc.State = "reset", 1, types.StateExecuting
			inc.Successor = &types.SuccessorRecord{Successor: cloud.Successor{Operation: successorOperation(inc), Pool: "train"},
				Outcome: types.SuccessorHandedOver, Reason: groupIdentityHandover(inc.ID).message(), OwnReason: true}
			if err := st.CreateIncident(t.Context(), inc); err != nil {
				t.Fatal(err)
			}
			rewind := func() {
				if !c.rewindIncidentsToQuiesce(t.Context(), inc.Target.Node) {
					t.Fatal("the accelerator stack stays down for an incident that runs no further step")
				}
			}
			if rewindFirst {
				rewind()
			}
			if err := c.advance(t.Context(), mustIncident(t, st, inc.ID)); err != nil {
				t.Fatal(err)
			}
			if !rewindFirst {
				rewind()
			}
			got, entries := mustIncident(t, st, inc.ID), trail(t, st, inc.ID)
			if got.State != types.StateNeedsHuman || got.Attempt != inc.Attempt || got.StepIndex != 1 || movedToAPerson(entries) != groupIdentityHandover(inc.ID).message() {
				t.Fatalf("state %s, attempt %d, step %d%s", got.State, got.Attempt, got.StepIndex, dump(entries))
			}
		})
	}
}

// earlierHandoverText is what an operator reads about a replacement that an
// earlier release handed over.
func earlierHandoverText(id string) string {
	return "KubeNeuron handed the replacement of n1 in pool train to an operator before this version was installed, and the saved reason is not shown here." +
		" Check the pool's size and members against the incident's record. Then run " + settlementCommand(id)
}

// Earlier releases recorded the provider's error as the reason. It can name
// machines and accounts, and can look like a reason of KubeNeuron's own, so
// the person is not sent it.
func TestSavedHandoverSendsNoTextOfTheProvider(t *testing.T) {
	inc := &types.Incident{ID: "inc-1", State: types.StateExecuting, Target: types.Target{Node: "n1"}}
	want := earlierHandoverText("inc-1")
	for _, reason := range []string{
		"",
		"instance i-0123 in private-project: cloud operation needs an operator",
		"arn:aws:iam::private-account: denied. Request req-1" + goneNodeKept,
		"the replacement was handed to an operator by private-project",
		replacementHandedOver + ": private-project" + cloudLogHint,
		"private-project. Follow up " + settlementCommand("inc-1"),
		noReplacementWithin + "20m0s" + goneNodeKept,
		groupIdentityHandover("inc-1").message(),
	} {
		inc.Successor = &types.SuccessorRecord{Successor: cloud.Successor{Operation: successorOperation(inc), Pool: "train"}, Outcome: types.SuccessorHandedOver, Reason: reason}
		h, ok := savedSuccessorHandover(inc)
		if !ok || h.message() != want {
			t.Errorf("reason %q: hand-over %q, %v; want %q", reason, h.message(), ok, want)
		}
	}
}

// A reason this release recorded is sent, whatever its form.
func TestSavedHandoverSendsOwnReason(t *testing.T) {
	inc := &types.Incident{ID: "inc-1", State: types.StateExecuting, Target: types.Target{Node: "n1"}}
	inc.Successor = &types.SuccessorRecord{Successor: cloud.Successor{Operation: successorOperation(inc), Pool: "train"}, Outcome: types.SuccessorHandedOver, OwnReason: true}
	for reason, want := range map[string]string{
		"":                                       earlierHandoverText("inc-1"),
		groupIdentityHandover("inc-1").message(): groupIdentityHandover("inc-1").message(),
		unidentifiedSuccessorHandover("n1", "train", "inc-1").message():                 unidentifiedSuccessorHandover("n1", "train", "inc-1").message(),
		replacementHandedOver + ": " + errorKind(cloud.ErrNeedsOperator) + cloudLogHint: providerHandoverText("inc-1"),
		noReplacementWithin + "20m0s" + goneNodeKept:                                    lateSuccessorKeptHandover(inc, 20*time.Minute).message(),
		"the incident moved on to another attempt" + goneNodeKept:                       goneNodeSuccessorHandover(inc).message(),
	} {
		inc.Successor.Reason = reason
		h, ok := savedSuccessorHandover(inc)
		if !ok || h.message() != want {
			t.Errorf("reason %q: hand-over %q, %v; want %q", reason, h.message(), ok, want)
		}
		if err := h.validate("inc-1"); err != nil {
			t.Errorf("reason %q: %v", reason, err)
		}
	}
}

// webhookBodies keeps the body of each webhook request and answers status.
type webhookBodies struct {
	status int
	bodies [][]byte
}

func (h *webhookBodies) RoundTrip(r *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if err != nil {
		return nil, err
	}
	h.bodies = append(h.bodies, body)
	return &http.Response{StatusCode: h.status, Body: http.NoBody}, nil
}

// The webhook sends the incident with the message, at once and again from the
// store when no channel took the notice. A reason an earlier release saved
// can be the provider's text, so neither request has it anywhere, and an
// ordinary reader of the incident gets none either. This release's own reason
// is sent.
func TestSavedHandoverWebhookHasNoTextOfTheProvider(t *testing.T) {
	const private, incident = "private-project", "INCIDENT"
	command := settlementCommand(incident)
	for name, tc := range map[string]struct {
		reason string
		own    bool
		sent   string // the reason in the incident; own text is sent as it is
	}{
		"none":                     {},
		"an earlier release's":     {reason: "instance i-0123 in " + private + ": cloud operation needs an operator", sent: types.AuditDetailsWithheld},
		"an earlier retry":         {reason: types.SuccessorRetryReasonPrefix + private, sent: types.AuditDetailsWithheld},
		"with a command after it":  {reason: private + ". Follow up " + command, sent: types.AuditDetailsWithheld},
		"between texts of our own": {reason: replacementHandedOver + ": " + private + cloudLogHint, sent: types.AuditDetailsWithheld},
		"this release's reason":    {reason: groupIdentityHandover(incident).message(), own: true, sent: groupIdentityHandover(incident).message()},
	} {
		t.Run(name, func(t *testing.T) {
			p := newSuccessorPlatform()
			c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
			withNextPlaybook(t, c)
			id := openOn(t, c, "n1")
			tc.reason, tc.sent = strings.ReplaceAll(tc.reason, incident, id), strings.ReplaceAll(tc.sent, incident, id)
			message := earlierHandoverText(id)
			if tc.own {
				message = tc.reason
			}
			inc := mustIncident(t, st, id)
			inc.State, inc.Playbook = types.StateExecuting, "cloud-replace"
			inc.CloudIdentity = &cloud.NodeIdentity{Node: "n1", InstanceID: "i-1"}
			inc.Successor = &types.SuccessorRecord{Successor: cloud.Successor{Operation: successorOperation(inc), Pool: "train"},
				Outcome: types.SuccessorHandedOver, Reason: tc.reason, OwnReason: tc.own}
			if err := st.UpdateIncident(t.Context(), inc); err != nil {
				t.Fatal(err)
			}
			for _, send := range []string{"at once", "from the store"} {
				c = restartWith(t, c, st, p)
				hook := &webhookBodies{status: http.StatusOK}
				channel := webhook.New("https://example.invalid/", "")
				channel.HTTPClient = &http.Client{Transport: hook}
				c.notifier = channel
				if send == "at once" {
					hook.status = http.StatusServiceUnavailable
					c.reconcile(t.Context())
					waitStepDone(t, c, id)
				} else {
					c.sweepPendingNotices(t.Context())
				}
				if len(hook.bodies) != 1 {
					t.Fatalf("%s: %d requests, want one", send, len(hook.bodies))
				}
				var sent webhook.Payload
				if err := json.Unmarshal(hook.bodies[0], &sent); err != nil {
					t.Fatal(err)
				}
				if sent.Kind != string(notify.EventNeedsHuman) || sent.Message != message || sent.Incident == nil || sent.Incident.Successor == nil {
					t.Fatalf("%s: not the hand-over: %s", send, hook.bodies[0])
				}
				if got := sent.Incident.Successor.Reason; got != tc.sent {
					t.Errorf("%s: reason %q, want %q", send, got, tc.sent)
				}
				if bytes.Contains(hook.bodies[0], []byte(private)) {
					t.Errorf("%s: the request has the provider's text: %s", send, hook.bodies[0])
				}
			}
			if got := movedToAPerson(trail(t, st, id)); got != message {
				t.Errorf("the audit has %q, want %q", got, message)
			}
			if got := mustIncident(t, st, id).Successor.Reason; got != tc.reason {
				t.Errorf("the record has %q, want its own %q", got, tc.reason)
			}
		})
	}
}

// A hand-over this release writes says that its reason is its own.
func TestHandoverReasonIsMarkedAsOwn(t *testing.T) {
	sp := newSuccessorPlatform()
	sp.replaceErr = unsentDelete()
	c, st, _ := successorFixture(t, recoverymode.Automatic, sp, "")
	registerSuccessorAgent(t, st, 8)
	id := openOn(t, c, "n1")
	inc, entries := reconcileUntil(t, c, st, id, func(inc *types.Incident, _ []*types.AuditEntry) bool { return inc.State.Halted() })
	if s := inc.Successor; s == nil || s.Outcome != types.SuccessorHandedOver || s.Reason == "" || !s.OwnReason || types.WithholdRecordDetails(inc).Successor.Reason != s.Reason {
		t.Fatalf("successor %+v%s", s, dump(entries))
	}
}

// Only the replacement of the incident's current attempt, handed over and
// not yet with a person, sends it to one.
func TestSavedHandoverIsThatOfTheCurrentAttempt(t *testing.T) {
	incident := func(change func(*types.Incident)) *types.Incident {
		inc := &types.Incident{ID: "inc-1", State: types.StateEvaluating, Target: types.Target{Node: "n1"}, CloudIdentity: &cloud.NodeIdentity{Node: "n1", InstanceID: "i-1"}}
		inc.Successor = &types.SuccessorRecord{Successor: cloud.Successor{Operation: successorOperation(inc), Pool: "train"}, Outcome: types.SuccessorHandedOver,
			Reason: groupIdentityHandover(inc.ID).message(), OwnReason: true}
		change(inc)
		return inc
	}
	h, ok := savedSuccessorHandover(incident(func(*types.Incident) {}))
	if !ok || h.message() != groupIdentityHandover("inc-1").message() {
		t.Fatalf("hand-over %+v, %v; want the saved one", h, ok)
	}
	if err := h.validate("inc-1"); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*types.Incident){
		"no replacement":     func(inc *types.Incident) { inc.Successor = nil },
		"an earlier attempt": func(inc *types.Incident) { inc.Successor.Operation = "an earlier one" },
		"still open":         func(inc *types.Incident) { inc.Successor.Outcome = "" },
		"released":           func(inc *types.Incident) { inc.Successor.Outcome = types.SuccessorReleased },
		"settled":            func(inc *types.Incident) { inc.Successor.Outcome = settledByOperator },
		"with a person":      func(inc *types.Incident) { inc.State = types.StateNeedsHuman },
	} {
		if h, ok := savedSuccessorHandover(incident(change)); ok {
			t.Errorf("%s: hand-over %+v, want none", name, h)
		}
	}
}
