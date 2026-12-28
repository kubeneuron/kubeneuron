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
	waitSettled(t, c, st, id, func(inc *types.Incident) bool {
		return inc.Successor != nil && inc.Successor.DeleteIntentAt != nil
	})
	// The delete time is stored before the call: let the step end first.
	waitStepDone(t, c, id)
	inc := mustIncident(t, st, id)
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

// A hand-over that cannot be written leaves the replacement open for the
// reconcile pass: the incident does not move on to its next playbook.
func TestAddFirstChangedPoolHandoverThatIsNotWrittenStaysOpen(t *testing.T) {
	sp := newSuccessorPlatform()
	sp.replaceErr = unsentDelete()
	sp.observe = func() (addfirst.Observation, error) { return addfirst.Deleting, nil }
	c, st, _ := successorFixture(t, recoverymode.Automatic, sp, "")
	withNextPlaybook(t, c)
	c.store = refuseHandovers(st)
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
	waitSettled(t, c, st, id, func(inc *types.Incident) bool {
		return inc.Successor != nil && inc.Successor.DeleteIntentAt != nil
	})
	// The delete time is stored before the call: let the step end first.
	waitStepDone(t, c, id)
	inc := mustIncident(t, st, id)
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

// replaceStart is who wrote the start row of a replace step, and the parameters it
// gave the row of inc's current step attempt.
type replaceStart struct {
	name    string
	earlier bool
	params  func(inc *types.Incident) map[string]string
}

// replaceStarts are the start rows of this version and of an earlier one, which
// copied the playbook's own parameters into the row.
var replaceStarts = []replaceStart{
	{"this version", false, func(inc *types.Incident) map[string]string {
		return map[string]string{"action_id": actionID(inc)}
	}},
	{"earlier version", true, func(*types.Incident) map[string]string { return nil }},
	{"earlier version, action_id of the playbook", true, func(*types.Incident) map[string]string {
		return map[string]string{"action_id": "order-17"}
	}},
}

// interruptedReplace is an incident on n1 whose replace step a controller
// started and did not finish, with no delete recorded and the start row that by
// wrote. The next controller, on plat, runs the step again until done.
func interruptedReplace(t *testing.T, plat func(*successorPlatform) platform.Platform, by replaceStart, done func(*types.Incident) bool) (*Controller, *sqlite.Store, *types.Incident) {
	t.Helper()
	ctx := t.Context()
	c, st, sp, _, id := successorReadyAtReplace(t)
	inc := mustIncident(t, st, id)
	inc.State = types.StateExecuting
	if err := st.UpdateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendAudit(ctx, &types.AuditEntry{
		IncidentID: id, Time: time.Now().UTC(), Actor: "system", Action: "replace",
		FromState: types.StateAwaitingApproval, ToState: types.StateExecuting,
		Result: auditStepStartResult("platform.replace_node"), Params: by.params(inc),
	}); err != nil {
		t.Fatal(err)
	}
	c.platform = plat(sp)
	decided := 0
	inc = waitSettled(t, c, st, id, func(inc *types.Incident) bool {
		if inc.State == types.StateAwaitingApproval && inc.ApprovalEpoch != decided {
			if _, err := st.GetApprovalRequest(ctx, id, inc.ApprovalEpoch); err != nil {
				return false
			}
			if err := c.DecideApproval(ctx, id, "bob", "test", types.ApprovalApproved, inc.ApprovalEpoch, "ok", ""); err != nil {
				t.Fatal(err)
			}
			decided = inc.ApprovalEpoch
		}
		return done(inc)
	})
	return c, st, inc
}

func haltedOrVerifying(inc *types.Incident) bool {
	return inc.State.Halted() || inc.State == types.StateVerifying
}

// v1.0.0-rc.2 and earlier recorded no delete before they sent it, and their
// start of a step carries no action ID but one the playbook supplied. After such a start the step does not
// say that KubeNeuron deleted nothing. After a start of this version without
// a recorded delete none was sent, and the step says what the provider found.
func TestAddFirstAfterAStartOfAnEarlierVersion(t *testing.T) {
	const unconfirmed = "the instance behind n1 is gone from its pool, and KubeNeuron has no confirmation that its own delete removed it; successor " + successorNodeName + " took over"
	for _, found := range allFindings[1:] {
		for _, by := range replaceStarts {
			t.Run(fmt.Sprint(found, " ", by.name), func(t *testing.T) {
				_, st, inc := interruptedReplace(t, func(sp *successorPlatform) platform.Platform {
					return &foundGonePlatform{successorPlatform: sp, found: found}
				}, by, haltedOrVerifying)
				entries := trail(t, st, inc.ID)
				if s := inc.Successor; s == nil || s.Outcome != types.SuccessorReplaced {
					t.Fatalf("state = %s, successor = %+v%s", inc.State, s, dump(entries))
				}
				if !auditHas(entries, stepRecoverAction, "") {
					t.Fatalf("the step was not run again%s", dump(entries))
				}
				if got := auditHas(entries, "replace", unconfirmed); got != by.earlier {
					t.Fatalf("result %q present=%v%s", unconfirmed, got, dump(entries))
				}
				own := fmt.Sprintf(foundTexts[found], "n1", successorNodeName, inc.Successor.Operation)
				if got := auditHas(entries, "replace", own); got == by.earlier {
					t.Fatalf("result %q present=%v%s", own, got, dump(entries))
				}
			})
		}
	}
}

// A delete that an earlier version may have sent also makes the pool look
// changed: that this version sent none is then not the whole of it, and the
// replacement is followed from the pool instead of told to a person as unsent.
func TestAddFirstDeleteNotSentAfterAStartOfAnEarlierVersionIsFollowed(t *testing.T) {
	for _, by := range replaceStarts {
		t.Run(by.name, func(t *testing.T) {
			_, st, inc := interruptedReplace(t, func(sp *successorPlatform) platform.Platform {
				sp.mu.Lock()
				defer sp.mu.Unlock()
				sp.replaceErr = unsentDelete()
				sp.observe = func() (addfirst.Observation, error) { return addfirst.Settled, nil }
				return sp
			}, by, haltedOrVerifying)
			entries := trail(t, st, inc.ID)
			want, unsent := types.SuccessorReplaced, false
			if !by.earlier {
				want, unsent = types.SuccessorHandedOver, true
			}
			if s := inc.Successor; s == nil || s.Outcome != want || (s.Reason == changedPoolText(inc.ID)) != unsent {
				t.Fatalf("state = %s, successor = %+v; want it %s%s", inc.State, s, want, dump(entries))
			}
		})
	}
}

// The earlier version may have sent nothing, and the pool then never shows the
// machine gone. It is followed for removeFirstDeadline from the record that
// this version writes, and then left to a person.
func TestAddFirstFollowedAfterAStartOfAnEarlierVersionEndsAtTheDeadline(t *testing.T) {
	c, st, inc := interruptedReplace(t, func(sp *successorPlatform) platform.Platform {
		sp.mu.Lock()
		defer sp.mu.Unlock()
		sp.replaceErr = unsentDelete()
		sp.observe = func() (addfirst.Observation, error) { return addfirst.Deleting, nil }
		return sp
	}, replaceStarts[1], func(inc *types.Incident) bool {
		return inc.State == types.StateEvaluating && inc.Successor.DeleteIntentAt != nil
	})
	id := inc.ID
	recordedBefore(t, st, id, removeFirstDeadline-time.Minute)
	passes(c, 3)
	if inc := mustIncident(t, st, id); !inc.Successor.Open() || inc.State != types.StateEvaluating {
		t.Fatalf("state = %s, successor = %+v before the deadline; want it followed%s", inc.State, inc.Successor, dump(trail(t, st, id)))
	}
	recordedBefore(t, st, id, 2*time.Minute)
	passes(c, 2)
	inc, entries := mustIncident(t, st, id), trail(t, st, id)
	want := unconfirmedDeleteText(id)
	if inc.State != types.StateNeedsHuman || inc.Successor.Outcome != types.SuccessorHandedOver || handedOver(entries) != want {
		t.Fatalf("state = %s, handover %q, successor %+v; want NEEDS_HUMAN with %q%s", inc.State, handedOver(entries), inc.Successor, want, dump(entries))
	}
}

// A replace step admitted live without this attempt's ID may have sent a
// delete that was never recorded. A missing outcome after a dry start does
// not imply a delete. An unreadable trail still requires the guard.
func TestReplaceStartedUnrecorded(t *testing.T) {
	start := func(action string, dryRun bool, params map[string]string) *types.AuditEntry {
		return stepRow(&types.AuditEntry{Action: "replace", Result: auditStepStartResult(action), DryRun: dryRun, Params: params})
	}
	c, st, _, _, id := successorReadyAtReplace(t)
	inc := mustIncident(t, st, id)
	own := map[string]string{"action_id": actionID(inc)}
	next := *inc
	next.Attempt++
	for name, tc := range map[string]struct {
		entry *types.AuditEntry
		err   error
		want  bool
	}{
		"earlier version":             {start("platform.replace_node", false, nil), nil, true},
		"earlier version, own params": {start("platform.replace_node", false, map[string]string{"reason": "x"}), nil, true},
		"earlier version, own ID":     {start("platform.replace_node", false, map[string]string{"action_id": "order-17"}), nil, true},
		"another attempt":             {start("platform.replace_node", false, map[string]string{"action_id": actionID(&next)}), nil, true},
		"this version":                {start("platform.replace_node", false, own), nil, false},
		"dry opening, no outcome":     {start("platform.replace_node", true, nil), nil, false},
		"another step":                {start("platform.drain", false, nil), nil, false},
		"trail not read":              {start("platform.replace_node", false, own), errors.New("no answer"), true},
	} {
		t.Run(name, func(t *testing.T) {
			c.store = &trailOf{Store: st, trail: []*types.AuditEntry{tc.entry}, err: tc.err}
			if got := c.replaceStartedUnrecorded(t.Context(), inc); got != tc.want {
				t.Fatalf("replaceStartedUnrecorded = %v, want %v", got, tc.want)
			}
		})
	}
}

// trailOf is a store whose audit trail is trail, or err.
type trailOf struct {
	store.Store
	trail []*types.AuditEntry
	err   error
}

func (s *trailOf) DecisionTrail(context.Context, string) ([]*types.AuditEntry, error) {
	return s.trail, s.err
}

func (s *trailOf) AuditMatches(context.Context, string, store.AuditFilter) ([]*types.AuditEntry, error) {
	return s.trail, s.err
}
