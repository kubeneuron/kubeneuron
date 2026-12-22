// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// foundGonePlatform is a pool whose provider, asked to delete the pinned
// instance, finds what found says, and sends no delete.
type foundGonePlatform struct {
	*successorPlatform
	found addfirst.Finding
}

var _ platform.SuccessorDeleteIntents = (*foundGonePlatform)(nil)

func (p *foundGonePlatform) ReplacePinnedNodeWithSuccessorIntents(ctx context.Context, pin cloud.NodeIdentity, s cloud.Successor, record func() error, intents addfirst.Intents) error {
	if p.found == 0 {
		err := p.ReplacePinnedNodeWithSuccessorIntent(ctx, pin, s, record)
		if err == nil {
			intents.Sent()
		}
		return err
	}
	if err := record(); err != nil {
		return err
	}
	intents.Found(p.found)
	switch p.found {
	case addfirst.DeleteRefused, addfirst.TerminateDenied, addfirst.MachineDeleteRefused:
		// The delete fails, and the group then shows the replacement done.
		p.mu.Lock()
		p.observe = func() (addfirst.Observation, error) { return addfirst.Settled, nil }
		p.mu.Unlock()
		return fmt.Errorf("the delete was refused: %w", cloud.ErrNeedsOperator)
	}
	return nil
}

// allFindings are the findings of the three providers, and none.
var allFindings = []addfirst.Finding{0, addfirst.GroupUnlisted, addfirst.InstanceGroupUnlisted, addfirst.DeleteRefused, addfirst.NoPoolMachine, addfirst.TerminateDenied, addfirst.MachineDeleteRefused}

// An add-first replacement says what the provider found, and not that
// KubeNeuron removed the instance, when the provider sent no delete or its
// delete was refused and the pool then shows the replacement done; one whose
// delete the provider sent still says removed.
func TestAddFirstOfAnInstanceAlreadyGone(t *testing.T) {
	const took = "; successor " + successorNodeName + " took over (operation "
	texts := map[addfirst.Finding]string{
		0:                              "removed the instance behind n1" + took,
		addfirst.GroupUnlisted:         "the Auto Scaling group no longer lists the instance behind n1, and KubeNeuron did not terminate it" + took,
		addfirst.InstanceGroupUnlisted: "the instance group no longer lists the instance behind n1, and KubeNeuron did not delete it" + took,
		addfirst.DeleteRefused:         "Compute Engine refused the delete of the instance behind n1, and the instance group no longer lists it" + took,
		addfirst.NoPoolMachine:         "the node pool lists no machine for the instance behind n1, and KubeNeuron did not delete one" + took,
		addfirst.TerminateDenied:       "Amazon EC2 Auto Scaling denied the terminate call for the instance behind n1, and the Auto Scaling group no longer lists it" + took,
		addfirst.MachineDeleteRefused:  "Azure refused the delete of the machine for the instance behind n1, and the node pool lists no machine for it" + took,
	}
	for _, found := range allFindings {
		t.Run(fmt.Sprint(found), func(t *testing.T) {
			sp := newSuccessorPlatform()
			c, st, _ := successorFixture(t, recoverymode.Automatic, sp, "")
			c.platform = &foundGonePlatform{successorPlatform: sp, found: found}
			registerSuccessorAgent(t, st, 8)
			id := openOn(t, c, "n1")
			inc := waitSettled(t, c, st, id, func(inc *types.Incident) bool { return inc.State.Halted() || inc.State == types.StateVerifying })
			entries := trail(t, st, id)
			if s := inc.Successor; s == nil || s.Outcome != types.SuccessorReplaced || s.DeleteIntentAt == nil {
				t.Fatalf("successor = %+v%s", s, dump(entries))
			}
			for f, text := range texts {
				if auditHas(entries, "replace", text) != (f == found) {
					t.Fatalf("replace result %q present=%v%s", text, f != found, dump(entries))
				}
			}
		})
	}
}

// A delete recorded before the call may have been sent: a later call that
// finds the instance unlisted, or whose delete is refused while the group
// shows the replacement done, does not say that KubeNeuron deleted nothing.
// It says removed when the cloud accepted the earlier delete, and otherwise
// that KubeNeuron has no confirmation of it.
func TestAddFirstAfterAnEarlierRecordedDeleteSaysWhatIsKnownOfIt(t *testing.T) {
	sp := newSuccessorPlatform()
	sp.replaceErr = errors.New("no answer")
	sp.observe = func() (addfirst.Observation, error) { return addfirst.Unknown, nil }
	c, st, _ := successorFixture(t, recoverymode.Automatic, sp, "")
	registerSuccessorAgent(t, st, 8)
	id := openOn(t, c, "n1")
	inc := waitSettled(t, c, st, id, func(inc *types.Incident) bool {
		return inc.Successor != nil && inc.Successor.DeleteIntentAt != nil
	})
	inc.Attempt++
	pin := cloud.NodeIdentity{Node: "n1", InstanceID: inc.Successor.Instance}
	accepted := time.Now().UTC()
	for i, found := range slices.Concat(allFindings[1:], allFindings[1:]) {
		inc.Successor.DeleteSentAt = nil
		want := "the instance behind n1 is gone from its pool, and KubeNeuron has no confirmation that its own delete removed it; successor " + successorNodeName + " took over"
		if i >= len(allFindings)-1 {
			inc.Successor.DeleteSentAt = &accepted
			want = "removed the instance behind n1; successor " + successorNodeName + " took over"
		}
		run := inc.Clone()
		res, err := c.replaceRecordingDelete(t.Context(), run, &foundGonePlatform{successorPlatform: sp, found: found}, pin)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(res.Output, want) {
			t.Fatalf("%v: result %q, want %q", found, res.Output, want)
		}
		// Ended replaced: the next finding starts again from the open record.
		fresh := mustIncident(t, st, id)
		fresh.Successor = inc.Successor.Clone()
		if err := st.UpdateIncident(t.Context(), fresh); err != nil {
			t.Fatal(err)
		}
	}
}

// unsentDelete is a provider's refusal of a delete from a changed pool.
func unsentDelete() error {
	return fmt.Errorf("gcp: node pool train: planned member i-0secret is gone or leaving: %w: %w: %w", cloud.ErrNeedsOperator, addfirst.ErrPoolNotAsPlanned, addfirst.ErrDeleteUnsent)
}

// withNextPlaybook has the fixture's playbook escalate to one more.
func withNextPlaybook(t *testing.T, c *Controller) {
	t.Helper()
	old := c.runtimeConfig(t.Context()).Engine
	first, ok := old.Playbook("cloud-replace")
	if !ok {
		t.Fatal("the fixture has no playbook cloud-replace")
	}
	book := *first
	book.OnFailure.EscalateTo = "after"
	after := &playbook.Playbook{Name: "after", Target: "node", Steps: []playbook.Step{{Name: "cordon", Action: "platform.cordon"}}}
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{book.Name: &book, after.Name: after}, old.Policies())
	if err != nil {
		t.Fatal(err)
	}
	c.SetEngine(engine)
}

// changedPoolText is what an operator reads when no delete was sent because
// the pool was not as planned.
func changedPoolText(id string) string {
	return "Right before the delete of the old machine, the node pool was not as KubeNeuron planned this replacement. KubeNeuron sent no delete, for the old machine or the new one. " +
		"The controller log says what did not fit. Check the machines and the size of the node pool: each machine that is still there can be billed. Then run " +
		types.SettlementCommand(id)
}

// unconfirmedPoolText is what an operator reads when no delete was sent and
// the pool is not known to have changed.
func unconfirmedPoolText(id string) string {
	return "Right before the delete of the old machine, KubeNeuron could not confirm that the node pool was ready for it. KubeNeuron sent no delete, for the old machine or the new one. " +
		"The controller log says why. Check the machines and the size of the node pool: each machine that is still there can be billed. Then run " +
		types.SettlementCommand(id)
}

// A pool that lost another machine reads like one whose old instance is on
// its way out. A delete that was not sent goes to a person at once, and the
// incident says that none was sent, whatever playbook comes next.
func TestAddFirstDeleteNotSentGoesToAPersonAtOnce(t *testing.T) {
	const notRead = "gcp: operations of the pool of i-0secret not read"
	unconfirmed := fmt.Errorf("%s: %w: %w", notRead, cloud.ErrNeedsOperator, addfirst.ErrDeleteUnsent)
	for name, tc := range map[string]struct {
		err    error
		next   bool
		text   func(string) string
		result error
		logged string
		unread error // of the pool, when it is asked how far the delete got
	}{
		"changed pool":                    {unsentDelete(), false, changedPoolText, errPoolNotAsPlanned, "i-0secret is gone or leaving", nil},
		"changed pool, then not read":     {unsentDelete(), false, changedPoolText, errPoolNotAsPlanned, "i-0secret is gone or leaving", errSecretAnswer},
		"changed pool, next playbook":     {unsentDelete(), true, changedPoolText, errPoolNotAsPlanned, "i-0secret is gone or leaving", nil},
		"unconfirmed pool":                {unconfirmed, false, unconfirmedPoolText, errPoolNotConfirmed, notRead, nil},
		"unconfirmed pool, next playbook": {unconfirmed, true, unconfirmedPoolText, errPoolNotConfirmed, notRead, nil},
	} {
		t.Run(name, func(t *testing.T) {
			sp := newSuccessorPlatform()
			sp.replaceErr = tc.err
			sp.observe = func() (addfirst.Observation, error) { return addfirst.Deleting, tc.unread }
			c, st, notifier := successorFixture(t, recoverymode.Automatic, sp, "")
			if tc.next {
				withNextPlaybook(t, c)
			}
			var log bytes.Buffer
			c.log = slog.New(slog.NewTextHandler(&log, nil))
			registerSuccessorAgent(t, st, 8)
			id := openOn(t, c, "n1")
			inc := waitSettled(t, c, st, id, func(inc *types.Incident) bool { return inc.State.Halted() })
			entries, want := trail(t, st, id), tc.text(id)
			if s := inc.Successor; inc.State != types.StateNeedsHuman || s == nil || s.Outcome != types.SuccessorHandedOver || s.Reason != want {
				t.Fatalf("state = %s, successor %+v; want it with a person who reads %q%s", inc.State, s, want, dump(entries))
			}
			if got := handedOver(entries); got != want {
				t.Fatalf("handover %q, want %q", got, want)
			}
			if n := notifications(notifier, id, notify.EventNeedsHuman, want); n != 1 {
				t.Fatalf("%d notifications saying %q, want one", n, want)
			}
			failed := types.FailedStepPrefix + tc.result.Error()
			if !slices.ContainsFunc(entries, func(e *types.AuditEntry) bool { return e.Result == failed }) {
				t.Fatalf("no entry says %q%s", failed, dump(entries))
			}
			cloudAnswerOnlyInTheLog(t, inc, entries)
			if !strings.Contains(log.String(), tc.logged) {
				t.Fatalf("the log does not say what did not fit: %s", log.String())
			}
			if _, released, replaced, _, _ := sp.counts(); released != 0 || replaced != 0 {
				t.Fatalf("released=%d replaced=%d, want no delete", released, replaced)
			}
		})
	}
}

// handoverRefusingStore refuses to write the end of a handed-over operation.
type handoverRefusingStore struct{ *sqlite.Store }

func (s handoverRefusingStore) WithTx(ctx context.Context, fn func(store.Tx) error) error {
	return s.Store.WithTx(ctx, func(tx store.Tx) error { return fn(handoverRefusingTx{tx}) })
}

type handoverRefusingTx struct{ store.Tx }

func (tx handoverRefusingTx) UpdateIncident(ctx context.Context, inc *types.Incident) error {
	if inc.Successor != nil && inc.Successor.Outcome == types.SuccessorHandedOver {
		return errors.New("store unavailable")
	}
	return tx.Tx.UpdateIncident(ctx, inc)
}

// A hand-over that cannot be written leaves the replacement open for the
// reconcile pass: the incident does not move on to its next playbook.
func TestAddFirstChangedPoolHandoverThatIsNotWrittenStaysOpen(t *testing.T) {
	sp := newSuccessorPlatform()
	sp.replaceErr = unsentDelete()
	sp.observe = func() (addfirst.Observation, error) { return addfirst.Deleting, nil }
	c, st, _ := successorFixture(t, recoverymode.Automatic, sp, "")
	withNextPlaybook(t, c)
	c.store = handoverRefusingStore{st}
	registerSuccessorAgent(t, st, 8)
	id := openOn(t, c, "n1")
	inc, entries := reconcileUntil(t, c, st, id, func(inc *types.Incident, _ []*types.AuditEntry) bool {
		return inc.Successor != nil && inc.Successor.DeleteIntentAt != nil
	})
	if inc.State != types.StateEvaluating || inc.Playbook != "cloud-replace" || !inc.Successor.Open() || auditHas(entries, "escalate", "") {
		t.Fatalf("state = %s, playbook %s, successor %+v; want it open in its own playbook%s", inc.State, inc.Playbook, inc.Successor, dump(entries))
	}
}

// With a delete recorded before the call the pool may be short because of
// it: the delete is followed from the pool.
func TestAddFirstDeleteNotSentAfterAnEarlierRecordedOneIsFollowed(t *testing.T) {
	sp := newSuccessorPlatform()
	sp.replaceErr = errors.New("no answer")
	sp.observe = func() (addfirst.Observation, error) { return addfirst.Deleting, nil }
	c, st, _ := successorFixture(t, recoverymode.Automatic, sp, "")
	registerSuccessorAgent(t, st, 8)
	id := openOn(t, c, "n1")
	inc := waitSettled(t, c, st, id, func(inc *types.Incident) bool {
		return inc.Successor != nil && inc.Successor.DeleteIntentAt != nil
	})
	sp.mu.Lock()
	sp.replaceErr = unsentDelete()
	sp.mu.Unlock()
	inc.Attempt++
	run := inc.Clone()
	pin := cloud.NodeIdentity{Node: "n1", InstanceID: inc.Successor.Instance}
	if _, err := c.replaceRecordingDelete(t.Context(), run, sp, pin); !errors.Is(err, errSuccessorDeletePending) || !run.Successor.Open() {
		t.Fatalf("replace = %v, successor %+v; want the earlier delete followed", err, run.Successor)
	}
}
