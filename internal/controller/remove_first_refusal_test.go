// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const addedID = "azure:///vm/extra"

type refusedPool struct {
	*capacityGrowPlatform
	current     int32
	addedName   string
	added, live string
	lookupErr   error
	deletes     int
	resumed     bool
}

func newRefusedPool() *refusedPool {
	return &refusedPool{capacityGrowPlatform: &capacityGrowPlatform{growPlatform: &growPlatform{
		plannedPlatform: newPlannedPlatform(), deleteState: removefirst.Listed,
		reads: []removefirst.GrowObservation{{State: removefirst.GrowApplied, Size: 3}},
	}}, current: 3, addedName: "added-node", added: addedID, live: addedID}
}

func (p *refusedPool) ReplacePinnedNodeWithIntents(_ context.Context, _ cloud.NodeIdentity, i removefirst.Intents) (string, error) {
	if !p.resumed {
		if err := i.Grow(testGrow); err != nil {
			return "", err
		}
		p.grows++
	}
	if err := i.Delete(testGrow.Pool, testGrow.Machine, p.added); err != nil {
		return "", err
	}
	p.deletes++
	return "", &removefirst.RefusedAfterGrow{Cause: removefirst.ErrRefused, GrownSize: 3, CurrentSize: p.current}
}
func (p *refusedPool) RetryPinnedDelete(_ context.Context, _ cloud.NodeIdentity, _, _ string, _ removefirst.Grow, _ removefirst.Observation, record func() error) error {
	if err := record(); err != nil {
		return err
	}
	p.deletes++
	return removefirst.ErrRefused
}
func (p *refusedPool) SuccessorNode(_ context.Context, id string) (platform.SuccessorNode, error) {
	return platform.SuccessorNode{Found: id != "" && id == p.added, Name: p.addedName, UID: p.addedName + "-uid", CreatedAt: time.Now()}, p.lookupErr
}
func (p *refusedPool) MatchCloudNodeUID(_ context.Context, name, uid string) (cloud.NodeIdentity, error) {
	if name != p.addedName {
		return machineOf(name, uid), nil
	}
	return cloud.NodeIdentity{Node: name, NodeUID: uid, ProviderID: p.live, InstanceID: "vm-extra", BootID: "boot-extra"}, nil
}

func TestRefusedAfterGrowth(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*refusedPool)
		want   string
	}{
		{"confirmed", func(*refusedPool) {}, "added-node"},
		{"unknown count", func(p *refusedPool) { p.current = 0; p.deleteState = removefirst.Unknown }, "could not confirm"},
		{"ambiguous diff", func(p *refusedPool) { p.added = "" }, "could not identify"},
		{"ambiguous nodes", func(p *refusedPool) { p.lookupErr = errors.New("duplicate " + addedID) }, "could not identify"},
		{"stale node", func(p *refusedPool) { p.live = "azure:///vm/changed" }, "could not identify"},
		{"resumed", func(p *refusedPool) { p.resumed = true; p.added = "" }, "could not identify"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			p := newRefusedPool()
			tc.change(p)
			c, st := plannedFixture(t, p.plannedPlatform)
			c.platform = p
			id := openOn(t, c, "n1")
			sink := &recordingNotifier{}
			c.notifier = sink
			if _, err := c.recycleNodeStep(ctx, mustIncident(t, st, id), true); err == nil {
				t.Fatal("refusal returned success")
			}
			inc := mustIncident(t, st, id)
			held := types.RemoveFirstHeld(inc)
			if !inc.RemoveFirst.Open() || !strings.Contains(held, tc.want) || !strings.Contains(held, "bill") || !strings.Contains(held, id) || strings.Contains(held, "azure:") || strings.Contains(held, "added-node") != (tc.name == "confirmed") {
				t.Fatalf("hold %q, record %+v, deletes %d", held, inc.RemoveFirst, p.deletes)
			}
			other := &types.Incident{ID: "another", CloudIdentity: inc.CloudIdentity}
			err := st.WithTx(ctx, func(tx store.Tx) error { return poolPlanOpen(ctx, tx, other, inc.RemoveFirst) })
			if !errors.Is(err, errPoolPlanOpen) {
				t.Fatalf("another incident could claim the pool: %v", err)
			}
			stale := inc.Clone()
			stale.RemoveFirst.Phase = cloud.RemoveFirstDeleting
			if err := c.endRemoveFirst(ctx, stale, types.RemoveFirstNotStarted, "stale"); !errors.Is(err, store.ErrConflict) {
				t.Fatalf("stale deletion cleared the hold: %v", err)
			}
			if len(sink.events) != 1 || sink.events[0].Kind != notify.EventNeedsHuman || sink.events[0].Message != inc.RemoveFirst.Reason {
				t.Fatalf("events %+v", sink.events)
			}
			c = restartWith(t, c, st, p)
			c.notifier = sink
			p.readErr = errors.New("offline")
			c.sweepRemoveFirst(ctx)
			if len(c.heldResizes()["gpu"]) != 1 {
				t.Fatal("pool has no hold after restart")
			}
			p.readErr = nil
			for range 3 {
				repeatDue(t, c, st, id)
				c.sweepRemoveFirst(ctx)
			}
			if p.deletes != 1 || len(sink.events) != 1 || types.RemoveFirstHeld(mustIncident(t, st, id)) != held {
				t.Fatalf("deletes %d events %v", p.deletes, sink.events)
			}
			p.deleteState = removefirst.Listed
			p.reads[0] = removefirst.GrowObservation{State: removefirst.GrowChanged, Size: 2}
			c.sweepRemoveFirst(ctx)
			end := mustIncident(t, st, id)
			if end.RemoveFirst.Open() || types.RemoveFirstHeld(end) != "" || len(c.heldResizes()["gpu"]) != 0 || !auditHas(trail(t, st, id), "remove-first-"+types.RemoveFirstNotStarted, "back to 2") || p.deletes != 1 || p.settles != 0 {
				t.Fatalf("end %+v", end.RemoveFirst)
			}
		})
	}
}

func TestGrowthHoldPendingAtRestart(t *testing.T) {
	ctx := t.Context()
	p := newRefusedPool()
	c, st := plannedFixture(t, p.plannedPlatform)
	c.platform = p
	id := openOn(t, c, "n1")
	// An earlier undelivered row leaves the new notice waiting until restart.
	older := &store.PendingNotice{Kind: string(notify.EventOpened), IncidentID: id, Node: "n1", State: types.StateExecuting, DedupKey: "first", Message: "first"}
	if _, err := st.AddPendingNotice(ctx, older); err != nil {
		t.Fatal(err)
	}
	if _, err := c.recycleNodeStep(ctx, mustIncident(t, st, id), true); err == nil {
		t.Fatal("expected refusal")
	}
	rows, err := st.ListPendingNotices(ctx)
	if err != nil || len(rows) != 2 || !strings.Contains(rows[1].Message, "added-node") {
		t.Fatalf("waiting %v err %v", rows, err)
	}
	c = restartWith(t, c, st, p)
	sink := &recordingNotifier{}
	c.notifier = sink
	for range 3 {
		c.sweepPendingNotices(ctx)
	}
	if len(sink.events) != 2 || sink.events[1].Message != rows[1].Message {
		t.Fatalf("notices %v", sink.events)
	}
	p.deleteState = removefirst.Deleted
	p.settleErr = cloud.ErrNeedsOperator
	p.settle = removefirst.SettleResult{Size: 3, Before: 2, Extra: true}
	c.sweepRemoveFirst(ctx)
	if got := mustIncident(t, st, id); types.RemoveFirstHeld(got) == "" || len(sink.events) != 2 {
		t.Fatal("a still-grown pool lost its warning or caused another notice")
	}
	p.settleErr = nil
	p.settle = removefirst.SettleResult{Confirmed: true, Untagged: true, Size: 2, Before: 2}
	c.sweepRemoveFirst(ctx)
	if got := mustIncident(t, st, id); got.RemoveFirst.Open() || confirmedRows(t, st, id) != 1 || p.settles != 2 || p.deletes != 1 {
		t.Fatalf("record %+v", got.RemoveFirst)
	}
}

func TestGrowthHoldWhenRetriedDeleteRefused(t *testing.T) {
	p := newRefusedPool()
	c, st, id := lostGrow(t, &lostGrowPlatform{growPlatform: p.growPlatform}, &bytes.Buffer{})
	c.platform = p
	sink := &recordingNotifier{}
	c.notifier = sink
	for range 5 {
		repeatDue(t, c, st, id)
		c.sweepRemoveFirst(t.Context())
	}
	if p.deletes != 1 || len(sink.events) != 1 || !strings.Contains(types.RemoveFirstHeld(mustIncident(t, st, id)), "bill") {
		t.Fatalf("deletes %d events %v %s", p.deletes, sink.events, dump(trail(t, st, id)))
	}
}

func TestGrowthHoldNoticeOncePerOperation(t *testing.T) {
	ctx := t.Context()
	p := newRefusedPool()
	c, st := plannedFixture(t, p.plannedPlatform)
	c.platform = p
	id := openOn(t, c, "n1")
	// Keep both notices pending together, even after the first hold ends.
	older := &store.PendingNotice{Kind: string(notify.EventOpened), IncidentID: id, Node: "n1", State: types.StateExecuting, DedupKey: "first", Message: "first"}
	if _, err := st.AddPendingNotice(ctx, older); err != nil {
		t.Fatal(err)
	}
	var reasons []string
	for attempt := range 2 {
		inc := mustIncident(t, st, id)
		if attempt != 0 {
			inc.Attempt++
			if err := st.UpdateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			inc = mustIncident(t, st, id)
			p.added, p.live, p.addedName = "azure:///vm/other", "azure:///vm/other", "other-node"
		}
		if _, err := c.recycleNodeStep(ctx, inc, true); err == nil {
			t.Fatal("expected refusal")
		}
		held := mustIncident(t, st, id)
		reason := types.RemoveFirstHeldNote(held)
		if p.grows != attempt+1 || p.deletes != attempt+1 || !strings.Contains(reason, p.addedName) {
			t.Fatalf("attempt %d grows %d deletes %d hold %q", attempt, p.grows, p.deletes, reason)
		}
		reasons = append(reasons, reason)
		c = restartWith(t, c, st, p)
		c.sweepRemoveFirst(ctx)
		rows, err := st.ListPendingNotices(ctx)
		if err != nil || len(rows) != attempt+2 || rows[attempt+1].Message != reason {
			t.Fatalf("attempt %d pending count %d err %v", attempt, len(rows), err)
		}
		if attempt == 0 {
			p.reads[0] = removefirst.GrowObservation{State: removefirst.GrowNotApplied, Size: 2}
			c.sweepRemoveFirst(ctx)
			if mustIncident(t, st, id).RemoveFirst.Open() {
				t.Fatal("hold did not clear on original size")
			}
			p.reads[0] = removefirst.GrowObservation{State: removefirst.GrowApplied, Size: 3}
		}
	}
	sink := &recordingNotifier{}
	c.notifier = sink
	for range 5 {
		c.sweepPendingNotices(ctx)
		c.sweepRemoveFirst(ctx)
	}
	if len(sink.events) != 3 || sink.events[1].Message != reasons[0] || sink.events[2].Message != reasons[1] ||
		sink.events[1].Kind != notify.EventNeedsHuman || sink.events[2].Kind != notify.EventNeedsHuman {
		t.Fatalf("notices %v", sink.events)
	}
}

type unreadableHeldTarget struct{ *refusedPool }

func (p unreadableHeldTarget) ObservePinnedDelete(context.Context, cloud.NodeIdentity, string, string) (removefirst.Observation, error) {
	return removefirst.Unknown, errors.New("machine list unavailable")
}

func TestGrowthHoldRetainsConfirmedDeletion(t *testing.T) {
	ctx := t.Context()
	for _, restart := range []bool{false, true} {
		p := newRefusedPool()
		c, st := plannedFixture(t, p.plannedPlatform)
		c.platform = p
		id := openOn(t, c, "n1")
		sink := &recordingNotifier{}
		c.notifier = sink
		if _, err := c.recycleNodeStep(ctx, mustIncident(t, st, id), true); err == nil {
			t.Fatal("missing refusal")
		}
		stale := mustIncident(t, st, id)
		p.deleteState = removefirst.Deleted
		p.settleErr = errors.New("tag cleanup unavailable")
		p.settle = removefirst.SettleResult{Size: 2, Before: 2}
		c.sweepRemoveFirst(ctx)
		if p.settles != 1 || types.RemoveFirstHeld(mustIncident(t, st, id)) == "" {
			t.Fatal("missing first hold")
		}
		if err := c.endRemoveFirst(ctx, stale, types.RemoveFirstNotStarted, "stale"); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("count-only exit from a stale read: %v", err)
		}
		if restart {
			c = restartWith(t, c, st, p)
		}
		c.platform = unreadableHeldTarget{p}
		p.reads[0] = removefirst.GrowObservation{State: removefirst.GrowChanged, Size: 2}
		c.sweepRemoveFirst(ctx)
		rec := mustIncident(t, st, id).RemoveFirst
		t.Logf("restart=%v settlements=%d outcome=%q open=%v", restart, p.settles, rec.Outcome, rec.Open())
		if !rec.Open() || p.settles != 2 {
			t.Fatal("lost confirmation before successful tag cleanup")
		}
		p.settleErr = nil
		p.settle.Confirmed = true
		c.sweepRemoveFirst(ctx)
		rec = mustIncident(t, st, id).RemoveFirst
		if rec.Open() || rec.Outcome != types.RemoveFirstDeleteConfirmed || p.settles != 3 || len(sink.events) != 1 {
			t.Fatalf("settlement after restart=%v: %+v, calls=%d notices=%d", restart, rec, p.settles, len(sink.events))
		}
	}
}

func TestGrowthHoldAfterTagOnlyRestart(t *testing.T) {
	ctx := t.Context()
	p := newRefusedPool()
	c, st := plannedFixture(t, p.plannedPlatform)
	c.platform = p
	id := openOn(t, c, "n1")
	inc := mustIncident(t, st, id)
	inc.State, inc.StepIndex, inc.Playbook = types.StateExecuting, 2, "cloud-replace"
	if err := st.UpdateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	inc = mustIncident(t, st, id)
	pin := *inc.CloudIdentity
	if err := st.WithTx(ctx, func(tx store.Tx) error {
		_, e := tx.ClaimNodeRemediation(ctx, pin.Node, pin.NodeUID, id, time.Now())
		return e
	}); err != nil {
		t.Fatal(err)
	}
	// azure.ReplaceWithIntents calls Delete but not Grow when resuming from the provider tag.
	if err := c.claimDeleteIntent(ctx, inc, pin, testGrow.Pool, testGrow.Machine, ""); err != nil {
		t.Fatal(err)
	}
	c = restartWith(t, c, st, p)
	sink := &recordingNotifier{}
	c.notifier = sink
	// Older delete intents lack the saved marker. Wait while the pool is busy.
	p.reads[0] = removefirst.GrowObservation{State: removefirst.GrowUnknown}
	repeatDue(t, c, st, id)
	c.sweepRemoveFirst(ctx)
	if p.deletes != 0 || len(sink.events) != 0 {
		t.Fatal("retried while busy")
	}
	p.reads = []removefirst.GrowObservation{
		{State: removefirst.GrowApplied, Size: 3, Marker: testGrow.Marker},
		{}, // Lost the post-refusal read. The saved growth must still apply.
	}
	p.growReads = 0
	for range 5 {
		repeatDue(t, c, st, id)
		c.sweepRemoveFirst(ctx)
	}
	got := mustIncident(t, st, id)
	if g, err := growOf(got.RemoveFirst); err != nil || g != testGrow || !strings.Contains(got.RemoveFirst.Reason, "could not confirm") {
		t.Fatalf("recovered grow=%+v err=%v reason=%s", g, err, got.RemoveFirst.Reason)
	}
	t.Logf("delete retries=%d notices=%d phase=%q hold=%q", p.deletes, len(sink.events), got.RemoveFirst.Phase, types.RemoveFirstHeld(got))
	if p.deletes != 1 || len(sink.events) != 1 || types.RemoveFirstHeld(got) == "" {
		t.Error("refused retry after a tag-only resume did not hold and warn once")
	}
}

func TestGrowthHoldAutoscaledRetryHasNoGrowth(t *testing.T) {
	c, st, _, id := listedAfterRestart(t)
	p := newRefusedPool()
	p.reads[0] = removefirst.GrowObservation{State: removefirst.GrowNotApplied, Size: 3}
	c.platform = p
	sink := &recordingNotifier{}
	c.notifier = sink
	repeatDue(t, c, st, id)
	c.sweepRemoveFirst(t.Context())
	got := mustIncident(t, st, id)
	if p.deletes != 1 || len(sink.events) != 0 || types.RemoveFirstHeld(got) != "" || got.RemoveFirst.State[stateCountBefore] != "" {
		t.Fatalf("autoscaled retry: deletes=%d notices=%d rec=%+v", p.deletes, len(sink.events), got.RemoveFirst)
	}
}

type changedRetryPool struct{ *refusedPool }

func (p *changedRetryPool) RetryPinnedDelete(_ context.Context, _ cloud.NodeIdentity, _, _ string, _ removefirst.Grow, _ removefirst.Observation, record func() error) error {
	if err := record(); err != nil {
		return err
	}
	p.deletes++
	return errors.Join(cloud.ErrNeedsOperator, removefirst.ErrTargetChanged)
}

func TestAKSTargetChangedOnRepeat(t *testing.T) {
	ctx := t.Context()
	p := &changedRetryPool{newRefusedPool()}
	c, st := plannedFixture(t, p.plannedPlatform)
	c.platform = p
	id := openOn(t, c, "n1")
	inc := mustIncident(t, st, id)
	inc.State, inc.StepIndex, inc.Playbook = types.StateExecuting, 2, "cloud-replace"
	if err := st.UpdateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	inc = mustIncident(t, st, id)
	pin := *inc.CloudIdentity
	if err := st.WithTx(ctx, func(tx store.Tx) error {
		_, e := tx.ClaimNodeRemediation(ctx, pin.Node, pin.NodeUID, id, time.Now())
		return e
	}); err != nil {
		t.Fatal(err)
	}
	// azure.ReplaceWithIntents calls Delete but not Grow when resuming from the provider tag.
	if err := c.claimDeleteIntent(ctx, inc, pin, testGrow.Pool, testGrow.Machine, ""); err != nil {
		t.Fatal(err)
	}
	c = restartWith(t, c, st, p)
	p.reads[0] = removefirst.GrowObservation{State: removefirst.GrowApplied, Size: 3, Marker: testGrow.Marker}
	repeatDue(t, c, st, id)
	c.sweepRemoveFirst(ctx)
	c = restartWith(t, c, st, p)
	c.sweepRemoveFirst(ctx)
	got := mustIncident(t, st, id)
	if p.deletes != 1 || got.State != types.StateNeedsHuman || got.RemoveFirst.Open() || !strings.Contains(got.RemoveFirst.Reason, aksTargetChanged) {
		t.Fatalf("attempts=%d state=%s record=%+v", p.deletes, got.State, got.RemoveFirst)
	}
}

func TestGrowthHoldRequiresTheOriginalMachineAndSize(t *testing.T) {
	const unconfirmed = "After one hour KubeNeuron could not confirm that the old machine left the AKS pool. The machine may still exist and be billed."
	const listed = "More than an hour has passed since the replacement was planned. AKS still listed the old machine at the last check, and KubeNeuron could not compare the size of the pool with its size before the growth. The machine may still exist and be billed."
	for _, name := range []string{"target unread", "unknown", "changed", "deallocating", "size unread", "no size", "missing original size", "late listing", "late deletion"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			p := newRefusedPool()
			c, st := plannedFixture(t, p.plannedPlatform)
			c.platform = p
			id := openOn(t, c, "n1")
			if _, err := c.recycleNodeStep(ctx, mustIncident(t, st, id), true); err == nil {
				t.Fatal("expected refusal")
			}
			sink := &recordingNotifier{}
			c.notifier = sink
			reason := unconfirmed
			p.reads[0] = removefirst.GrowObservation{State: removefirst.GrowNotApplied, Size: 2}
			switch name {
			case "unknown":
				p.deleteState = removefirst.Unknown
			case "changed":
				p.deleteState = removefirst.IdentityChanged
			case "deallocating":
				p.deleteState = removefirst.ListedDeallocate
			case "size unread":
				p.readErr = errors.New("pool unread")
				reason = listed
			case "no size":
				p.reads[0] = removefirst.GrowObservation{}
				reason = listed
			case "missing original size":
				held := mustIncident(t, st, id)
				delete(held.RemoveFirst.State, stateCountBefore)
				if err := st.UpdateIncident(ctx, held); err != nil {
					t.Fatal(err)
				}
				reason = listed
			default:
				c.platform = unreadableHeldTarget{p}
			}
			c.sweepRemoveFirst(ctx)
			inc := mustIncident(t, st, id)
			if !inc.RemoveFirst.Open() || types.RemoveFirstHeld(inc) == "" || p.deletes != 1 || p.settles != 0 {
				t.Fatalf("lost hold or retried: %+v", inc.RemoveFirst)
			}
			inc.RemoveFirst.PlannedAt = time.Now().Add(-removeFirstDeadline - time.Minute)
			if err := st.UpdateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			want, settles := types.RemoveFirstNeedsOperator, 0
			switch name {
			case "late listing":
				c.platform = p
				want = types.RemoveFirstNotStarted
			case "late deletion":
				c.platform = p
				p.deleteState = removefirst.Deleted
				p.settle = removefirst.SettleResult{Confirmed: true}
				want, settles = types.RemoveFirstDeleteConfirmed, 1
			}
			c.sweepRemoveFirst(ctx)
			got := mustIncident(t, st, id)
			if got.RemoveFirst.Open() || got.RemoveFirst.Outcome != want || p.deletes != 1 || p.settles != settles {
				t.Fatalf("want %s, got %+v deletes=%d settlements=%d", want, got.RemoveFirst, p.deletes, p.settles)
			}
			if want == types.RemoveFirstNeedsOperator {
				msg := reason + " Check the machine and the size of the pool, then run " + settlementCommand(id)
				sent := needsHuman(sink)
				if got.RemoveFirst.Reason != msg || !auditHas(trail(t, st, id), "remove-first-needs-operator", msg) || len(sent) != 1 || !strings.Contains(sent[0], msg) {
					t.Fatalf("want %q in record, audit and notice, got %q and %q", msg, got.RemoveFirst.Reason, sent)
				}
			}
		})
	}
}
