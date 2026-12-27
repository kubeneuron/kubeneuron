// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/poolmarker"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// leftTag puts the tag of an earlier replacement in pool train, handed over
// to an operator, and that incident's record when recorded.
func leftTag(t *testing.T, st *sqlite.Store, replacing, recorded bool) poolmarker.Marker {
	t.Helper()
	old := &types.Incident{ID: "old", Target: types.Target{Node: "n3"}, Class: types.ClassFellOffBus, State: types.StateNeedsHuman, Attempt: 1}
	m := poolmarker.Marker{Pool: "train", Count: 4}
	if replacing {
		m.Tag, m.Value, m.Machine = "kubeneuron-replacing", "aks-train-3:4", "aks-train-3"
		old.RemoveFirst = &types.RemoveFirstRecord{Version: 1, Outcome: types.RemoveFirstNeedsOperator, MachineName: m.Machine,
			RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: "old-a1", Pool: "train", State: map[string]string{stateMarker: m.Value}}}
	} else {
		m.Tag, m.Successor = "kubeneuron-successor", poolmarker.SuccessorToken("old-a1")
		m.Value = m.Successor + ":4"
		old.Successor = &types.SuccessorRecord{Successor: cloud.Successor{Operation: "old-a1", Pool: "train"}, Outcome: types.SuccessorHandedOver}
	}
	if recorded {
		if err := st.CreateIncident(context.Background(), old); err != nil {
			t.Fatal(err)
		}
	}
	return m
}

// expireMarkerCheck lets the next pass read the pool's tags again.
func expireMarkerCheck(c *Controller) {
	turnsDue(c)
	c.poolMarks.mu.Lock()
	defer c.poolMarks.mu.Unlock()
	for k, e := range c.poolMarks.checks {
		e.at = time.Now().Add(-2 * addFirstCheckTTL)
		c.poolMarks.checks[k] = e
	}
}

func notices(n *recordingNotifier, text string) int {
	count := 0
	for _, e := range n.events {
		if strings.Contains(e.Message, text) {
			count++
		}
	}
	return count
}

// A tag an earlier replacement left on the pool holds the next replacement
// there before its node is cordoned, in either order. One notification says
// which tag to remove, the hold takes no remediation slot, and the
// replacement continues on its own once the tag is gone.
func TestALeftPoolTagHoldsTheNextReplacementBeforeCordon(t *testing.T) {
	for _, tc := range []struct {
		name                string
		strategy            recoverymode.Strategy
		replacing, recorded bool
		reason, action      string
	}{
		{"add-first, successor tag of a handed-over operation", "", false, true,
			"agent pool train carries the kubeneuron-successor tag of add-first operation old-a1 (incident old, NEEDS_HUMAN), which ended without removing it; no replacement starts in this pool while the tag is there",
			"Check the pool's size and machines against incident old, then remove the tag"},
		{"add-first, successor tag without a record", "", false, false,
			"agent pool train carries the kubeneuron-successor tag " + poolmarker.SuccessorToken("old-a1") + ":4 with no matching add-first operation on record for this pool; no replacement starts in this pool while the tag is there",
			"Check the pool's size and machines, then remove the tag"},
		{"add-first, replacing tag", "", true, true,
			"agent pool train carries the kubeneuron-replacing tag aks-train-3:4 of the remove-first replacement of incident old (NEEDS_HUMAN), which ended without removing it; no replacement starts in this pool while the tag is there",
			"Check the pool's size and machines against incident old, then remove the tag"},
		{"remove-first, replacing tag of a handed-over replacement", recoverymode.RemoveFirst, true, true,
			"agent pool train carries the kubeneuron-replacing tag aks-train-3:4 of the remove-first replacement of incident old (NEEDS_HUMAN), which ended without removing it; no replacement starts in this pool while the tag is there",
			"Check the pool's size and machines against incident old, then remove the tag"},
		{"remove-first, replacing tag without a record", recoverymode.RemoveFirst, true, false,
			"agent pool train carries the kubeneuron-replacing tag aks-train-3:4 with no matching remove-first replacement on record for this pool; no replacement starts in this pool while the tag is there",
			"Check the pool's size and machines, then remove the tag"},
		{"remove-first, successor tag", recoverymode.RemoveFirst, false, true,
			"agent pool train carries the kubeneuron-successor tag of add-first operation old-a1 (incident old, NEEDS_HUMAN), which ended without removing it; no replacement starts in this pool while the tag is there",
			"Check the pool's size and machines against incident old, then remove the tag"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newSuccessorPlatform()
			c, st, notifier := successorFixture(t, recoverymode.Automatic, p, tc.strategy)
			p.markers = []poolmarker.Marker{leftTag(t, st, tc.replacing, tc.recorded)}
			id := openOn(t, c, "n1")
			inc := step(t, c, st, id, 20)
			entries := trail(t, st, id)
			hold := "recovery unavailable: " + tc.reason + "; KubeNeuron does not start this step"
			if inc.State != types.StateEvaluating || inc.StepIndex != 0 || inc.Successor != nil || inc.RemediationSlotHeld || p.cordonedNode("n1") || !auditHas(entries, "recovery-unavailable", hold) {
				t.Fatalf("state=%s step=%d slot=%v, want held before the cordon with %q%s", inc.State, inc.StepIndex, inc.RemediationSlotHeld, hold, dump(entries))
			}
			action := "This replacement continues once the tag is gone; KubeNeuron checks again in about a minute, or later when checks for other incidents come first. " + tc.action +
				` as described under "When a pool needs an operator" in docs/cloud-azure.md.`
			if got := notices(notifier, hold+". "+action); got != 1 {
				t.Fatalf("got %d notifications with the reason and the action %q: %+v", got, action, notifier.events)
			}
			// A cap of one still admits another node: the hold took no slot.
			c.gate.ApplyLimits(safety.Limits{MaxConcurrentRemediations: 1, MaxConcurrentReboots: 1})
			if err := c.gate.Allow(types.Target{Node: "n2"}, types.ActionType("platform.cordon")); err != nil {
				t.Fatalf("the held replacement takes a remediation slot: %v", err)
			}
			c.gate.ReleaseRemediation(types.Target{Node: "n2"})
			c.gate.ApplyLimits(safety.Limits{MaxConcurrentRemediations: 8, MaxConcurrentReboots: 8})

			// Read again every minute, without another notification.
			reads := p.markerReads
			for range 3 {
				expireMarkerCheck(c)
				step(t, c, st, id, 5)
			}
			if p.markerReads <= reads || notices(notifier, tc.reason) != 1 {
				t.Fatalf("reads %d -> %d, %d notifications, want the tag read again and still one notification", reads, p.markerReads, notices(notifier, tc.reason))
			}
			if requests, released, replaced, plain, drained := p.counts(); requests+released+replaced+plain+drained != 0 {
				t.Fatal("provider acted during the hold")
			}

			p.mu.Lock()
			p.markers = nil
			p.mu.Unlock()
			expireMarkerCheck(c)
			registerSuccessorAgent(t, st, 8)
			inc = waitSettled(t, c, st, id, func(i *types.Incident) bool { return i.State.Halted() || i.State == types.StateVerifying })
			_, _, replaced, plain, _ := p.counts()
			if inc.State.Halted() && inc.State != types.StateResolved || replaced+plain != 1 || !auditHas(trail(t, st, id), "recovery-available-again", "") {
				t.Fatalf("state=%s replaced=%d plain=%d, want the replacement to continue once the tag is gone%s", inc.State, replaced, plain, dump(trail(t, st, id)))
			}
		})
	}
}

// The tag of a replacement still running is not left: the next replacement
// goes on as before, and the provider makes it wait.
func TestTheTagOfARunningReplacementHoldsNothing(t *testing.T) {
	p := newSuccessorPlatform()
	c, st, notifier := successorFixture(t, recoverymode.Automatic, p, "")
	running := &types.Incident{ID: "running", Target: types.Target{Node: "n3"}, Class: types.ClassFellOffBus, State: types.StateExecuting, Attempt: 1,
		Successor: &types.SuccessorRecord{Successor: cloud.Successor{Operation: "running-a1", Pool: "train", Phase: cloud.SuccessorRequested}}}
	if err := st.CreateIncident(context.Background(), running); err != nil {
		t.Fatal(err)
	}
	token := poolmarker.SuccessorToken("running-a1")
	p.markers = []poolmarker.Marker{{Pool: "train", Tag: "kubeneuron-successor", Value: token + ":4", Successor: token}}
	id := openOn(t, c, "n1")
	// The step keeps running while it waits, so its end is not waited for.
	inc := waitSettled(t, c, st, id, func(i *types.Incident) bool {
		return i.State.Halted() || auditHas(trail(t, st, id), "successor-retrying", "another replacement")
	})
	entries := trail(t, st, id)
	if auditHas(entries, "recovery-unavailable", "") || notices(notifier, "carries") != 0 || inc.Successor == nil || !auditHas(entries, "successor-retrying", "another replacement") {
		t.Fatalf("state=%s, want the replacement to wait at its request%s", inc.State, dump(entries))
	}
	if p.cordonedNode("n1") {
		t.Fatal("the node was cordoned while it waits for a successor")
	}
}

// A tag left after the preflight stops the request at once: nothing was
// asked of the cloud, so the plan is unrequested again and neither the
// successor's timeout nor the sweep runs during the hold that follows.
func TestALeftTagAtTheRequestHoldsWithoutTheTimeout(t *testing.T) {
	p := newSuccessorPlatform()
	c, st, notifier := successorFixture(t, recoverymode.Automatic, p, "")
	left := leftTag(t, st, false, true)
	p.leaveMarker = &left
	id := openOn(t, c, "n1")
	inc := step(t, c, st, id, 20)
	entries := trail(t, st, id)
	if inc.State != types.StateEvaluating || p.cordonedNode("n1") || !inc.Successor.Open() || inc.Successor.Phase != cloud.SuccessorPlanned || !inc.Successor.RequestedAt.IsZero() {
		t.Fatalf("state=%s successor=%+v, want an unrequested plan before the cordon%s", inc.State, inc.Successor, dump(entries))
	}
	if !auditHas(entries, "successor-not-requested", "carries the kubeneuron-successor tag of add-first operation old-a1") || notices(notifier, "carries the kubeneuron-successor tag") != 1 {
		t.Fatalf("want the stopped request and one notification%s", dump(entries))
	}
	if why := c.successorAbandoned(context.Background(), inc); why != "" {
		t.Fatalf("the held plan is abandoned: %s", why)
	}
	if requests, released, _, _, _ := p.counts(); requests != 0 || released != 0 {
		t.Fatalf("requests=%d released=%d during the hold", requests, released)
	}

	p.mu.Lock()
	p.markers = nil
	p.mu.Unlock()
	expireMarkerCheck(c)
	registerSuccessorAgent(t, st, 8)
	inc = waitSettled(t, c, st, id, func(i *types.Incident) bool { return i.State.Halted() || i.State == types.StateVerifying })
	if inc.State.Halted() && inc.State != types.StateResolved || inc.Successor.Outcome != types.SuccessorReplaced || inc.Successor.Operation != successorOperation(inc) {
		t.Fatalf("state=%s successor=%+v, want the same operation to go on once the tag is gone%s", inc.State, inc.Successor, dump(trail(t, st, id)))
	}
}

// A pool whose tags could not be read is not a pool without a tag, in either
// order: the replacement waits, says so, asks a person for nothing and leaves
// its node alone. It keeps that answer for a minute, then reads the tags again
// and goes on by what they say.
func TestUnreadablePoolTagsHoldTheReplacement(t *testing.T) {
	const unread = "whether an earlier replacement left its tag on the node's pool could not be read: "
	for _, strategy := range []recoverymode.Strategy{recoverymode.AddFirst, recoverymode.RemoveFirst} {
		for _, failure := range []struct {
			name string
			err  error
			says string
		}{
			{"timeout of the read", context.DeadlineExceeded, unread},
			{"no answer in time", errProviderNoAnswer, unread + errProviderNoAnswer.Error()},
			{"refused read", errors.New("azure: AuthorizationFailed"), unread + "the controller log has the error"},
		} {
			for _, tagged := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/tagged=%v", strategy, failure.name, tagged), func(t *testing.T) {
					p := newSuccessorPlatform()
					c, st, notifier := successorFixture(t, recoverymode.Automatic, p, strategy)
					p.markerErr = failure.err
					id := openOn(t, c, "n1")
					step(t, c, st, id, 5)
					rows := trail(t, st, id)
					if !auditHas(rows, "recovery-unavailable", failure.says) || !auditHas(rows, "recovery-unavailable", "KubeNeuron does not start this step") {
						t.Fatalf("want the replacement held by the unread tags%s", dump(rows))
					}
					if strings.Contains(dump(rows), "AuthorizationFailed") {
						t.Fatalf("the provider's text is on the record%s", dump(rows))
					}
					if n := notices(notifier, unread); n != 0 {
						t.Fatalf("%d notifications ask a person about a read that is made again", n)
					}

					// The tags are readable now, but the minute has not passed.
					p.mu.Lock()
					p.markerErr = nil
					if tagged {
						p.markers = []poolmarker.Marker{leftTag(t, st, false, true)}
					}
					p.mu.Unlock()
					reads := p.tagReads()
					step(t, c, st, id, 2)
					if got := p.tagReads(); got != reads || p.cordonedNode("n1") {
						t.Fatalf("%d reads within the minute, cordoned %v; want the kept failure to hold the step", got-reads, p.cordonedNode("n1"))
					}

					expireMarkerCheck(c)
					registerSuccessorAgent(t, st, 8)
					step(t, c, st, id, 3)
					rows = trail(t, st, id)
					if held := auditHas(rows, "recovery-unavailable", "carries the kubeneuron-successor tag"); held != tagged {
						t.Fatalf("held by a tag: %v, want %v%s", held, tagged, dump(rows))
					}
					if gone := auditHas(rows, "recovery-available-again", ""); gone == tagged {
						t.Fatalf("went on: %v, want %v%s", gone, !tagged, dump(rows))
					}
					if tagged && p.cordonedNode("n1") {
						t.Fatal("cordoned under a tag")
					}
				})
			}
		}
	}
}

// withoutPoolTags is a platform that cannot read a pool's tags: its method of
// that name is another one.
type withoutPoolTags struct{ *successorPlatform }

func (withoutPoolTags) PoolMarkers() {}

// A platform that reads no tags holds no replacement for them.
func TestPlatformWithoutPoolTagsHoldsNoReplacement(t *testing.T) {
	p := newSuccessorPlatform()
	c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
	c.platform = withoutPoolTags{p}
	if _, reads := c.platform.(platform.PoolMarkerReader); reads {
		t.Fatal("the platform of this test reads tags")
	}
	id := openOn(t, c, "n1")
	registerSuccessorAgent(t, st, 8)
	inc := waitSettled(t, c, st, id, func(i *types.Incident) bool { return i.State.Halted() || i.State == types.StateVerifying })
	if inc.State.Halted() && inc.State != types.StateResolved || auditHas(trail(t, st, id), "recovery-unavailable", "") {
		t.Fatalf("state=%s%s", inc.State, dump(trail(t, st, id)))
	}
}

// The incident that left a tag is found among every record, newest first,
// and named with the state it has now.
func TestTheOwnerOfALeftTagIsReadAgain(t *testing.T) {
	p := newSuccessorPlatform()
	c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
	ctx := context.Background()
	m := leftTag(t, st, false, true)
	p.markers = []poolmarker.Marker{m}
	pin := cloud.NodeIdentity{Node: "n1", NodeUID: "uid-n1", ProviderID: "aws:///zone/i-n1", InstanceID: "i-n1"}
	marking, err := c.poolMarking(ctx, pin)
	if err != nil || marking.left == nil || marking.left.owner.ID != "old" || marking.running != nil {
		t.Fatalf("marking = %+v, %v", marking, err)
	}
	old, err := st.GetIncident(ctx, "old")
	if err != nil {
		t.Fatal(err)
	}
	old.State = types.StateResolved
	if err := st.UpdateIncident(ctx, old); err != nil {
		t.Fatal(err)
	}
	marking, err = c.poolMarking(ctx, pin)
	if err != nil || marking.left == nil || !strings.Contains(marking.left.reason(), "(incident old, RESOLVED)") {
		t.Fatalf("marking = %+v, %v, want the owner's state now", marking, err)
	}
	// Gone between the two reads: its replacement removed it.
	p.mu.Lock()
	p.markers = nil
	p.mu.Unlock()
	if marking, err := c.markingOf(ctx, pin, []poolmarker.Marker{m}); err != nil || marking.left != nil {
		t.Fatalf("marking = %+v, %v, want a tag gone at the second read not to count", marking, err)
	}
}

func TestLeftTagTexts(t *testing.T) {
	const section = `remove the tag as described under "When a pool needs an operator" in docs/cloud-azure.md`
	owner := &types.Incident{ID: "inc-7", State: types.StateNeedsHuman, Successor: &types.SuccessorRecord{Successor: cloud.Successor{Operation: "inc-7-a1"}}}
	token := poolmarker.SuccessorToken("inc-7-a1")
	successor := poolmarker.Marker{Pool: "gpu", Tag: "kubeneuron-successor", Value: token + ":3", Successor: token}
	replacing := poolmarker.Marker{Pool: "gpu", Tag: "kubeneuron-replacing", Value: "aks-gpu-1:3", Machine: "aks-gpu-1"}
	for _, tc := range []struct {
		left                        leftMarker
		code, reason, pool, holding string
	}{
		{leftMarker{successor, owner}, successorTagLeft,
			"agent pool gpu carries the kubeneuron-successor tag of add-first operation inc-7-a1 (incident inc-7, NEEDS_HUMAN), which ended without removing it; no replacement starts in this pool while the tag is there",
			"check the pool's size and machines against that incident, then " + section,
			"This replacement continues once the tag is gone; KubeNeuron checks again in about a minute, or later when checks for other incidents come first. Check the pool's size and machines against incident inc-7, then " + section},
		{leftMarker{successor, nil}, successorTagLeft,
			"agent pool gpu carries the kubeneuron-successor tag " + token + ":3 with no matching add-first operation on record for this pool; no replacement starts in this pool while the tag is there",
			"check the pool's size and machines, then " + section,
			"This replacement continues once the tag is gone; KubeNeuron checks again in about a minute, or later when checks for other incidents come first. Check the pool's size and machines, then " + section},
		{leftMarker{replacing, owner}, replacingTagLeft,
			"agent pool gpu carries the kubeneuron-replacing tag aks-gpu-1:3 of the remove-first replacement of incident inc-7 (NEEDS_HUMAN), which ended without removing it; no replacement starts in this pool while the tag is there",
			"check the pool's size and machines against that incident, then " + section,
			"This replacement continues once the tag is gone; KubeNeuron checks again in about a minute, or later when checks for other incidents come first. Check the pool's size and machines against incident inc-7, then " + section},
		{leftMarker{replacing, nil}, replacingTagLeft,
			"agent pool gpu carries the kubeneuron-replacing tag aks-gpu-1:3 with no matching remove-first replacement on record for this pool; no replacement starts in this pool while the tag is there",
			"check the pool's size and machines, then " + section,
			"This replacement continues once the tag is gone; KubeNeuron checks again in about a minute, or later when checks for other incidents come first. Check the pool's size and machines, then " + section},
	} {
		if got := tc.left.code(); got != tc.code {
			t.Errorf("code = %q, want %q", got, tc.code)
		}
		if got := tc.left.reason(); got != tc.reason {
			t.Errorf("reason = %q\nwant %q", got, tc.reason)
		}
		if got := tc.left.poolAction(); got != tc.pool {
			t.Errorf("pool action = %q\nwant %q", got, tc.pool)
		}
		if got := tc.left.holdAction(nil); got != tc.holding {
			t.Errorf("hold action = %q\nwant %q", got, tc.holding)
		}
	}
	running := poolMarking{running: owner}
	if got, want := running.runningNote(), "a replacement for incident inc-7 is running in this pool; the next one waits for it"; got != want {
		t.Errorf("note = %q, want %q", got, want)
	}
}

// A pool that carries a tag no running replacement owns is unavailable for
// every replacement, in either order; the tag of a running one is a note.
func TestPoolsShowAPoolTag(t *testing.T) {
	allowed := cloud.RecoveryEligibility{Mode: cloud.RepairOff, ReplaceAllowed: true}
	token := poolmarker.SuccessorToken("old-a1")
	left := &leftMarker{marker: poolmarker.Marker{Pool: "gpu", Tag: "kubeneuron-successor", Value: token + ":3", Successor: token},
		owner: &types.Incident{ID: "old", State: types.StateNeedsHuman, Successor: &types.SuccessorRecord{Successor: cloud.Successor{Operation: "old-a1"}}}}
	running := "a replacement for incident inc-2 is running in this pool; the next one waits for it"
	for _, tc := range []struct {
		name        string
		order       recoverymode.Strategy
		left        *leftMarker
		note        string
		replacement string
		addFirst    string
		checked     bool
	}{
		{"add-first, left", recoverymode.AddFirst, left, "", "unavailable", "unavailable", false},
		{"remove-first, left", recoverymode.RemoveFirst, left, "", "unavailable", "", false},
		{"add-first, running", recoverymode.AddFirst, nil, running, "available", "available", true},
		{"add-first, none", recoverymode.AddFirst, nil, "", "available", "available", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var c Controller
			nodes := []types.Node{{Name: "n1", UID: "uid-1", Labels: map[string]string{"kubernetes.azure.com/agentpool": "gpu"}, Devices: tpuDevices}}
			checked := false
			check := func(types.Node, bool, recoverymode.SuccessorZone, *[]string) error { checked = true; return nil }
			replacement := func(types.Node) (cloud.RecoveryEligibility, *cloud.RecoveryHold, error) { return allowed, nil, nil }
			markers := func(types.Node) (*leftMarker, string, string) { return tc.left, tc.note, "" }
			c.inventory.recordPools(nodes, nil, &RuntimeConfig{Engine: poolOrderEngine(t, tc.order)}, time.Now().UTC(), check, replacement, markers)
			row := c.PoolAvailability().Pools[0]
			if row.ReplacementStatus != tc.replacement || row.Status != tc.addFirst || checked != tc.checked || row.ReplacementRunning != tc.note {
				t.Fatalf("replacement %q, add-first %q, checked %v: %+v", row.ReplacementStatus, row.Status, checked, row)
			}
			if tc.left == nil {
				return
			}
			if row.ReplacementReasonCode != successorTagLeft || row.ReplacementReason != left.reason() || row.ReplacementAction != left.poolAction() {
				t.Fatalf("replacement reason: %+v", row)
			}
			if tc.order == recoverymode.AddFirst && (row.ReasonCode != successorTagLeft || row.Reason != row.ReplacementReason) {
				t.Fatalf("add-first does not point at REPLACEMENT: %+v", row)
			}
		})
	}
}

// recordDelete makes the handed-over operation of incident old one that
// recorded the delete of its old machine; shape changes it further.
func recordDelete(t *testing.T, st *sqlite.Store, shape func(*types.SuccessorRecord)) {
	t.Helper()
	ctx := context.Background()
	old, err := st.GetIncident(ctx, "old")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-2 * time.Hour).UTC()
	s := old.Successor
	s.Instance, s.Phase, s.ProviderID, s.Node = "i-n3", cloud.SuccessorCreated, "aws:///zone/i-n9", "n9"
	s.DeleteIntentAt, s.DeleteActionID = &at, "old-replace"
	s.Reason = "KubeNeuron could not confirm that the old machine of node n3 was removed"
	if shape != nil {
		shape(s)
	}
	if err := st.UpdateIncident(ctx, old); err != nil {
		t.Fatal(err)
	}
}

// tagRemovals are the successor tag removals on incident old's audit trail.
func tagRemovals(t *testing.T, st *sqlite.Store) []*types.AuditEntry {
	t.Helper()
	var out []*types.AuditEntry
	for _, e := range trail(t, st, "old") {
		if e.Action == successorTagRemovedAction {
			out = append(out, e)
		}
	}
	return out
}

func (p *successorPlatform) poolTags() []poolmarker.Marker {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.markers)
}

// The kubeneuron-successor tag of a handed-over add-first operation that
// recorded the delete of its old machine is removed once the pool shows that
// replacement finished. The next replacement in the pool goes on, incident
// old's audit trail records the removal, and that incident and its record
// stay as they are.
func TestTheTagOfAFinishedAddFirstIsRemoved(t *testing.T) {
	p := newSuccessorPlatform()
	c, st, notifier := successorFixture(t, recoverymode.Automatic, p, "")
	ctx := context.Background()
	p.markers = []poolmarker.Marker{leftTag(t, st, false, true)}
	recordDelete(t, st, nil)
	before, err := st.GetIncident(ctx, "old")
	if err != nil {
		t.Fatal(err)
	}
	p.observe = func() (addfirst.Observation, error) { return addfirst.Settled, nil }
	id := openOn(t, c, "n1")
	// The step keeps running while it waits for the successor, so its end is
	// not waited for.
	inc := waitSettled(t, c, st, id, func(i *types.Incident) bool {
		requests, _, _, _, _ := p.counts()
		return i.State.Halted() || requests > 0
	})
	entries := trail(t, st, id)
	if requests, _, _, _, _ := p.counts(); auditHas(entries, "recovery-unavailable", "") || notices(notifier, "carries") != 0 || requests != 1 {
		t.Fatalf("state=%s requests=%d, want the replacement to go on%s", inc.State, requests, dump(entries))
	}
	removed := tagRemovals(t, st)
	want := "the pool shows add-first operation old-a1 finished (the old machine gone, the successor in the pool, and the pool back at the node count it had before it grew), so KubeNeuron removed its kubeneuron-successor tag"
	if len(removed) != 1 || removed[0].Action != "successor-tag-removed" || removed[0].Result != want || removed[0].FromState != types.StateNeedsHuman || removed[0].ToState != types.StateNeedsHuman ||
		removed[0].Params["operation"] != "old-a1" || removed[0].Params["pool"] != "train" {
		t.Fatalf("want one removal on incident old: %q%s", want, dump(removed))
	}
	if p.finishes() != 1 || len(p.poolTags()) != 0 {
		t.Fatalf("closed %d times, tags %+v; want the tag removed once", p.finishes(), p.poolTags())
	}
	after, err := st.GetIncident(ctx, "old")
	if err != nil {
		t.Fatal(err)
	}
	if after.State != before.State || !reflect.DeepEqual(after.Successor, before.Successor) || after.RemediationSlotHeld != before.RemediationSlotHeld {
		t.Fatalf("incident old changed: %s %+v, was %s %+v", after.State, after.Successor, before.State, before.Successor)
	}
}

// The pools table finds such a tag first, removes it and shows the pool
// with nothing left on it.
func TestPoolsRemoveTheTagOfAFinishedAddFirst(t *testing.T) {
	p := newSuccessorPlatform()
	c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
	p.markers = []poolmarker.Marker{leftTag(t, st, false, true)}
	recordDelete(t, st, nil)
	p.observe = func() (addfirst.Observation, error) { return addfirst.Settled, nil }
	left, running, unread := c.markerChecker(context.Background())(types.Node{Name: "n1", UID: "uid-n1"})
	if left != nil || running != "" || unread != "" || p.finishes() != 1 || len(tagRemovals(t, st)) != 1 || len(p.poolTags()) != 0 {
		t.Fatalf("left %+v, running %q, unread %q, closed %d times, tags %+v%s", left, running, unread, p.finishes(), p.poolTags(), dump(tagRemovals(t, st)))
	}
}

// A provider that writes no pool markers, as on EKS and GKE, is not asked
// for them, so the pools table reads no node for them.
func TestPoolsReadNoMarkersOfAProviderWithout(t *testing.T) {
	p := newSuccessorPlatform()
	c, _, _ := successorFixture(t, recoverymode.Automatic, p, "")
	p.unmarked = true
	if c.markerChecker(context.Background()) != nil {
		t.Fatal("a provider that marks no pool is asked for its markers")
	}
	p.unmarked = false
	if c.markerChecker(context.Background()) == nil {
		t.Fatal("a provider that marks its pools is not asked")
	}
}

// A check that cannot find the cloud machine of a pool's node, or cannot read
// the pool's tags, says which; the controller logs why once.
func TestPoolTagsNotReadSayWhy(t *testing.T) {
	for _, tc := range []struct {
		name, unread, log string
		shape             func(*successorPlatform)
	}{
		{"read", "", "", func(*successorPlatform) {}},
		{"tags not read", types.PoolTagsReadFailed, "could not read the replacement tags of a pool",
			func(p *successorPlatform) { p.markerErr = errors.New("azure: AuthorizationFailed") }},
		{"node not read", types.PoolTagsMachineUnknown, "could not find the cloud machine of a node",
			func(p *successorPlatform) { p.readErr = errors.New("the API server did not answer") }},
		{"node registered again", types.PoolTagsMachineUnknown, "pool node identity changed",
			func(p *successorPlatform) { p.registerAgain("n1") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newSuccessorPlatform()
			c, _, _ := successorFixture(t, recoverymode.Automatic, p, "")
			var logs bytes.Buffer
			c.log = slog.New(slog.NewTextHandler(&logs, nil))
			tc.shape(p)
			markers := c.markerChecker(context.Background())
			for range 2 {
				if left, running, unread := markers(types.Node{Name: "n1", UID: "uid-n1"}); left != nil || running != "" || unread != tc.unread {
					t.Fatalf("left %+v, running %q, unread %q, want %q", left, running, unread, tc.unread)
				}
			}
			warned := strings.Count(logs.String(), "level=WARN")
			if tc.log == "" && warned != 0 || tc.log != "" && (warned != 1 || !strings.Contains(logs.String(), tc.log)) {
				t.Fatalf("want %q logged once:\n%s", tc.log, logs.String())
			}
		})
	}
}

// A pool's row says whether its last check read the pool's tags, and why
// not, until the next check; a provider that tags no pool says nothing.
func TestPoolsSayWhetherTheirTagsWereRead(t *testing.T) {
	allowed := cloud.RecoveryEligibility{Mode: cloud.RepairOff, ReplaceAllowed: true}
	nodes := []types.Node{{Name: "n1", UID: "uid-1", Labels: map[string]string{"kubernetes.azure.com/agentpool": "gpu"}, Devices: tpuDevices}}
	check := func(types.Node, bool, recoverymode.SuccessorZone, *[]string) error { return nil }
	replacement := func(types.Node) (cloud.RecoveryEligibility, *cloud.RecoveryHold, error) { return allowed, nil, nil }
	rc := &RuntimeConfig{Engine: poolOrderEngine(t, recoverymode.AddFirst)}
	for _, unread := range []string{"", types.PoolTagsReadFailed, types.PoolTagsMachineUnknown} {
		var c Controller
		reads := 0
		markers := func(types.Node) (*leftMarker, string, string) { reads++; return nil, "", unread }
		at := time.Now().UTC()
		for _, after := range []time.Duration{0, time.Minute} {
			c.inventory.recordPools(nodes, nil, rc, at.Add(after), check, replacement, markers)
			row := c.PoolAvailability().Pools[0]
			if row.TagsRead == nil || *row.TagsRead != (unread == "") || row.TagsUnreadReason != unread || reads != 1 {
				t.Fatalf("unread %q, after %s: tags read %v, reason %q, %d reads", unread, after, row.TagsRead, row.TagsUnreadReason, reads)
			}
		}
	}
	var c Controller
	c.inventory.recordPools(nodes, nil, rc, time.Now().UTC(), check, replacement, nil)
	if row := c.PoolAvailability().Pools[0]; row.TagsRead != nil || row.TagsUnreadReason != "" {
		t.Fatalf("a provider that tags no pool: tags read %v, reason %q", row.TagsRead, row.TagsUnreadReason)
	}
}

// No other tag is removed: one no record names, the replacing tag of a
// remove-first replacement, the tag of an operation that recorded no delete
// or that an operator settled, and none while the pool does not show the
// replacement finished: the old machine still there or going, another size
// than the tag's, or a pool that cannot be read. The tag stays and holds
// the pool.
func TestALeftTagStaysUnlessItsAddFirstFinished(t *testing.T) {
	otherSize := fmt.Errorf("azure: agent pool train has 5 nodes after operation old-a1, not 4; it was not shrunk: %w", cloud.ErrNeedsOperator)
	for _, tc := range []struct {
		name                         string
		replacing, recorded, deleted bool
		shape                        func(*types.SuccessorRecord)
		observed                     addfirst.Observation
		observeErr, finishErr        error
		finishes                     int
	}{
		{name: "no record of the operation", observed: addfirst.Settled},
		{name: "a remove-first replacing tag", replacing: true, recorded: true, observed: addfirst.Settled},
		{name: "no recorded delete", recorded: true, observed: addfirst.Settled},
		{name: "settled by an operator", recorded: true, deleted: true, observed: addfirst.Settled,
			shape: func(s *types.SuccessorRecord) { s.Outcome = "settled-by-operator" }},
		{name: "the old machine still there", recorded: true, deleted: true, observed: addfirst.Untouched},
		{name: "the old machine going", recorded: true, deleted: true, observed: addfirst.Deleting},
		{name: "a pool the operation does not explain", recorded: true, deleted: true, observed: addfirst.Unknown},
		{name: "another size than the tag's", recorded: true, deleted: true, observed: addfirst.Settled, finishErr: otherSize, finishes: 1},
		{name: "an unreadable pool", recorded: true, deleted: true, observeErr: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newSuccessorPlatform()
			c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
			m := leftTag(t, st, tc.replacing, tc.recorded)
			if tc.deleted {
				recordDelete(t, st, tc.shape)
			}
			p.markers, p.finishErr = []poolmarker.Marker{m}, tc.finishErr
			p.observe = func() (addfirst.Observation, error) { return tc.observed, tc.observeErr }
			pin := cloud.NodeIdentity{Node: "n1", NodeUID: "uid-n1", ProviderID: "aws:///zone/i-n1", InstanceID: "i-n1"}
			marking, err := c.poolMarking(context.Background(), pin)
			if err != nil || marking.left == nil || marking.left.marker != m {
				t.Fatalf("marking = %+v, %v; want the tag left", marking, err)
			}
			if p.finishes() != tc.finishes || !slices.Equal(p.poolTags(), []poolmarker.Marker{m}) || tc.recorded && len(tagRemovals(t, st)) != 0 {
				t.Fatalf("closed %d times, tags %+v; want the tag kept%s", p.finishes(), p.poolTags(), dump(trail(t, st, "old")))
			}
		})
	}
}

func TestSuccessorTagBelongsOnlyToItsPool(t *testing.T) {
	for _, running := range []bool{true, false} {
		t.Run(fmt.Sprintf("running=%t", running), func(t *testing.T) {
			p := newSuccessorPlatform()
			c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
			original := leftTag(t, st, false, true)
			recordDelete(t, st, func(s *types.SuccessorRecord) {
				if running {
					s.Outcome = ""
				}
			})
			p.observe = func() (addfirst.Observation, error) { return addfirst.Settled, nil }
			copied := original
			copied.Pool = "infer"
			p.markers = []poolmarker.Marker{copied}
			before := len(trail(t, st, "old"))
			for range 2 {
				for _, pool := range []string{"train", "TRAIN"} {
					original.Pool = pool
					owner, open, err := c.markerOwner(t.Context(), original)
					if err != nil || owner == nil || owner.ID != "old" || open != running {
						t.Fatalf("original pool %q: owner %v, open %t, err %v", pool, owner, open, err)
					}
				}
				mark, err := c.poolMarking(t.Context(), cloud.NodeIdentity{Node: "n1"})
				if err != nil || mark.running != nil || mark.left == nil || mark.left.marker != copied || mark.left.owner != nil {
					t.Fatalf("copied tag must stay unowned: %+v, err %v", mark, err)
				}
			}
			if p.finishes() != 0 || !slices.Equal(p.poolTags(), []poolmarker.Marker{copied}) || len(trail(t, st, "old")) != before {
				t.Fatalf("copied tag triggered cleanup: finishes %d, tags %+v%s", p.finishes(), p.poolTags(), dump(trail(t, st, "old")))
			}
		})
	}
}

// Read the checked pool but finish against the pool on the saved operation.
// A copied token must never let the controller cross that boundary.
type twoPoolTags struct {
	*successorPlatform
	tags              map[string]poolmarker.Marker
	finish            []string
	writes            int
	clearBeforeFinish bool
}

func (p *twoPoolTags) PoolMarkers(_ context.Context, pin cloud.NodeIdentity) ([]poolmarker.Marker, error) {
	if m, ok := p.tags[pin.Node]; ok {
		return []poolmarker.Marker{m}, nil
	}
	return nil, nil
}

func (p *twoPoolTags) FinishSuccessorReplacement(_ context.Context, s cloud.Successor) (bool, error) {
	p.finish = append(p.finish, s.Pool)
	if p.clearBeforeFinish {
		delete(p.tags, s.Pool)
	}
	if _, ok := p.tags[s.Pool]; !ok {
		return false, nil
	}
	delete(p.tags, s.Pool)
	p.writes++
	return true, nil
}

func TestSuccessorTagCleanupAcrossPools(t *testing.T) {
	for _, tc := range []struct {
		name, pool          string
		cleared, otherToken bool
	}{
		{"same-present", "train", false, false},
		{"same-cleared", "train", true, false},
		{"different-token", "infer", false, true},
		{"copied-original-cleared", "infer", true, false},
		{"copied-original-present", "infer", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &twoPoolTags{successorPlatform: newSuccessorPlatform()}
			c, st, _ := successorFixture(t, recoverymode.Automatic, p.successorPlatform, "")
			c.platform = p
			original := leftTag(t, st, false, true)
			recordDelete(t, st, nil)
			p.tags = map[string]poolmarker.Marker{"train": original}
			checked := original
			if tc.pool == "infer" {
				checked.Pool = tc.pool
				if tc.otherToken {
					checked.Successor = poolmarker.SuccessorToken("other-op")
					checked.Value = checked.Successor + ":4"
				}
				p.tags[tc.pool] = checked
				if tc.cleared {
					delete(p.tags, "train")
				}
			} else {
				p.clearBeforeFinish = tc.cleared
			}
			before := len(trail(t, st, "old"))
			mark, err := c.poolMarking(t.Context(), cloud.NodeIdentity{Node: tc.pool})
			if err != nil {
				t.Fatal(err)
			}
			entries := trail(t, st, "old")[before:]
			if tc.pool == "infer" {
				_, present := p.tags["train"]
				if mark.running != nil || mark.left == nil || mark.left.owner != nil || mark.left.marker != checked ||
					len(p.finish) != 0 || p.writes != 0 || len(entries) != 0 || p.tags["infer"] != checked || present == tc.cleared {
					t.Fatalf("want an unowned tag and no cleanup: mark %+v, tags %+v, finish %v, writes %d%s", mark, p.tags, p.finish, p.writes, dump(entries))
				}
				return
			}
			action, writes := successorTagRemovedAction, 1
			if tc.cleared {
				action, writes = successorTagAbsentAction, 0
			}
			if mark.left != nil || mark.running != nil || len(p.tags) != 0 || !slices.Equal(p.finish, []string{"train"}) || p.writes != writes ||
				len(entries) != 1 || entries[0].Action != action || entries[0].Params["pool"] != "train" {
				t.Fatalf("want %s on train: mark %+v, finish %v, writes %d%s", action, mark, p.finish, p.writes, dump(entries))
			}
		})
	}
}
