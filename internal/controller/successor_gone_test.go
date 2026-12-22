// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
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
	return fmt.Errorf("gcp: node pool train: planned member i-0secret is gone or leaving: %w: %w", cloud.ErrNeedsOperator, addfirst.ErrDeleteUnsent)
}

// A pool that lost another machine reads like one whose old instance is on
// its way out. A delete that was not sent goes to a person at once, and the
// incident does not say that the cloud was asked for it.
func TestAddFirstDeleteNotSentFromAChangedPoolGoesToAPersonAtOnce(t *testing.T) {
	sp := newSuccessorPlatform()
	sp.replaceErr = unsentDelete()
	sp.observe = func() (addfirst.Observation, error) { return addfirst.Deleting, nil }
	c, st, _ := successorFixture(t, recoverymode.Automatic, sp, "")
	registerSuccessorAgent(t, st, 8)
	id := openOn(t, c, "n1")
	inc := waitSettled(t, c, st, id, func(inc *types.Incident) bool { return inc.State.Halted() })
	entries := trail(t, st, id)
	if s := inc.Successor; inc.State != types.StateNeedsHuman || s == nil || s.Outcome != types.SuccessorHandedOver {
		t.Fatalf("state = %s, successor %+v; want it with a person%s", inc.State, s, dump(entries))
	}
	if got := handedOver(entries); got == "" || got == unconfirmedDeleteText(id) || strings.Contains(got, "asked") {
		t.Fatalf("handover %q speaks of a delete that was not sent", got)
	}
	cloudAnswerOnlyInTheLog(t, inc, entries)
	if _, released, replaced, _, _ := sp.counts(); released != 0 || replaced != 0 {
		t.Fatalf("released=%d replaced=%d, want both machines kept", released, replaced)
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
