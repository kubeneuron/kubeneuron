// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/poolmarker"
	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

type deferredAKSDelete struct{ *capacityGrowPlatform }

func (p *deferredAKSDelete) ReplacePinnedNodeWithIntents(_ context.Context, _ cloud.NodeIdentity, intents removefirst.Intents) (string, error) {
	if !intents.DeferSettlement {
		return "", cloud.ErrNeedsOperator
	}
	g := testGrow
	g.Snapshot = "original"
	if err := intents.Grow(g); err != nil {
		return "", err
	}
	g.Snapshot = "grown"
	intents.Resume(g)
	return "", intents.Delete(g.Pool, g.Machine, "")
}

func TestAKSReplacementEntries(t *testing.T) {
	for _, entry := range []string{"recycle", "immediate", "sweep", "restart"} {
		t.Run(entry, func(t *testing.T) { testAKSSettlement(t, entry) })
	}
	for _, entry := range []string{"finish", "release", "leftover tag"} {
		t.Run(entry, func(t *testing.T) {
			t.Run("allowed", func(t *testing.T) { testAKSClose(t, entry, true) })
			t.Run("refused", func(t *testing.T) { testAKSClose(t, entry, false) })
		})
	}
}

func testAKSSettlement(t *testing.T, entry string) {
	for _, tc := range []struct {
		name               string
		confirmed, cleared bool
		err                error
	}{
		{"clear", true, true, nil},
		{"already cleared", true, false, nil},
		{"no verdict", false, false, nil},
		{"clear failed", false, false, errors.Join(removefirst.ErrTagClearUnconfirmed, cloud.ErrNeedsOperator)},
		{"short list", false, false, cloud.ErrNeedsOperator},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &growPlatform{plannedPlatform: newPlannedPlatform(), deleteState: removefirst.Deleted,
				settle: removefirst.SettleResult{Size: 2, Before: 2, Confirmed: tc.confirmed, Untagged: tc.cleared}, settleErr: tc.err}
			p := &deferredAKSDelete{&capacityGrowPlatform{growPlatform: g}}
			ctx := t.Context()
			c, st := plannedFixture(t, g.plannedPlatform)
			c.platform = p
			id := openOn(t, c, "n1")
			inc := mustIncident(t, st, id)
			inc.State = types.StateExecuting
			if err := st.UpdateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			inc = mustIncident(t, st, id)
			if entry == "recycle" {
				result, err := c.recycleNodeStep(ctx, inc, true)
				if (err == nil) != tc.confirmed || (result != nil) != tc.confirmed {
					t.Fatalf("result=%+v err=%v", result, err)
				}
			} else {
				if err := c.claimGrowIntent(ctx, inc, *inc.CloudIdentity, testGrow); err != nil {
					t.Fatal(err)
				}
				if err := c.claimDeleteIntent(ctx, inc, *inc.CloudIdentity, "gpu", "machine-old", ""); err != nil {
					t.Fatal(err)
				}
				switch entry {
				case "immediate":
					if err := c.awaitDeletedTarget(ctx, inc); (err == nil) != tc.confirmed {
						t.Fatalf("immediate err=%v", err)
					}
				case "sweep":
					c.sweepRemoveFirst(ctx)
				case "restart":
					restartWith(t, c, st, g).sweepRemoveFirst(ctx)
				}
			}
			got := mustIncident(t, st, id)
			if tc.name == "clear failed" {
				checkClearHandover(t, got, trail(t, st, id), id)
			}
			if g.settles != 1 {
				t.Fatalf("settlements=%d, want 1", g.settles)
			}
			if tc.confirmed {
				if got.RemoveFirst.Outcome != types.RemoveFirstDeleteConfirmed {
					t.Fatalf("outcome=%s", got.RemoveFirst.Outcome)
				}
			} else if got.State != types.StateNeedsHuman || got.RemoveFirst.Outcome != types.RemoveFirstNeedsOperator {
				t.Fatalf("state=%s outcome=%s", got.State, got.RemoveFirst.Outcome)
			}
			restartWith(t, c, st, p).sweepRemoveFirst(t.Context())
			if g.settles != 1 {
				t.Fatal("settlement repeated after restart")
			}
		})
	}
}

// Count cleanup calls separately from deletes. A successful observation
// cannot substitute for the verdict of the subsequent cleanup call.
type countedAKSCleanup struct {
	*successorPlatform
	releases int
}

func (p *countedAKSCleanup) ReleaseSuccessor(ctx context.Context, s cloud.Successor) error {
	p.releases++
	return p.successorPlatform.ReleaseSuccessor(ctx, s)
}

func testAKSClose(t *testing.T, entry string, allowed bool) {
	p := &countedAKSCleanup{successorPlatform: newSuccessorPlatform()}
	p.observe = func() (addfirst.Observation, error) { return addfirst.Settled, nil }
	if !allowed {
		p.finishErr, p.releaseErr = cloud.ErrNeedsOperator, cloud.ErrNeedsOperator
	}
	c, st, _ := successorFixture(t, recoverymode.Automatic, p.successorPlatform, "")
	c.platform = p
	m := leftTag(t, st, false, true)
	recordDelete(t, st, func(rec *types.SuccessorRecord) {
		if entry != "leftover tag" {
			rec.Outcome = ""
		}
		if entry == "release" {
			rec.DeleteIntentAt = nil
			rec.DeleteActionID = ""
		}
	})
	inc := mustIncident(t, st, "old")
	ctx := t.Context()
	var err error
	switch entry {
	case "finish":
		err = c.followSuccessorDelete(ctx, inc)
	case "release":
		err = c.releaseSuccessor(ctx, inc, "test cleanup")
	case "leftover tag":
		p.markers = []poolmarker.Marker{m}
		if c.removeFinishedSuccessorTag(ctx, &leftMarker{owner: inc, marker: m}) != allowed || (len(tagRemovals(t, st)) == 1) != allowed {
			t.Fatal("incorrect tag removal")
		}
		if auditHas(trail(t, st, "old"), "successor-tag-absent", "") {
			t.Fatal("tag removal or failed check reported as an absent tag")
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	if p.replaceAttempts != 0 || p.releases+p.finished != 1 || (p.releases == 1) != (entry == "release") {
		t.Fatalf("replace=%d release=%d finish=%d", p.replaceAttempts, p.releases, p.finished)
	}
	got := mustIncident(t, st, "old").Successor.Outcome
	want := types.SuccessorHandedOver
	if allowed && entry == "finish" {
		want = types.SuccessorReplaced
	}
	if allowed && entry == "release" {
		want = types.SuccessorReleased
	}
	if got != want {
		t.Fatalf("outcome=%s want=%s", got, want)
	}
}

func TestAKSAlreadyClearedTagRecordsAbsence(t *testing.T) {
	p := newSuccessorPlatform()
	p.observe = func() (addfirst.Observation, error) { return addfirst.Settled, nil }
	c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
	// The sweep saw the tag, but the final pool read no longer lists it.
	m := leftTag(t, st, false, true)
	recordDelete(t, st, func(*types.SuccessorRecord) {})
	left := &leftMarker{owner: mustIncident(t, st, "old"), marker: m}
	before := len(trail(t, st, "old"))
	if !c.removeFinishedSuccessorTag(t.Context(), left) || p.finished != 1 {
		t.Fatal("expected successful closure after a final check")
	}
	if entries := tagRemovals(t, st); len(entries) != 0 {
		t.Fatalf("recorded removal of an absent tag: %v", entries)
	}
	entries := trail(t, st, "old")
	if len(entries) != before+1 {
		t.Fatalf("want one new entry for the absent tag%s", dump(entries))
	}
	e := entries[before]
	want := "the pool shows add-first operation old-a1 finished (the old machine gone, the successor in the pool, and the pool back at the node count it had before it grew), and the pool no longer carries the kubeneuron-successor tag. KubeNeuron did not remove it"
	if e.Action != "successor-tag-absent" || e.Result != want || e.Actor != "system" ||
		e.FromState != types.StateNeedsHuman || e.ToState != types.StateNeedsHuman ||
		e.Params["operation"] != "old-a1" || e.Params["pool"] != "train" {
		t.Fatalf("unexpected absent tag entry: %+v", e)
	}
}
