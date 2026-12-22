// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func TestAKSGuardRefusalNotice(t *testing.T) {
	for _, test := range []string{"busy-control", "needs-operator"} {
		t.Run(test, func(t *testing.T) {
			tc := successorRefusal{releaseErr: cloud.ErrNeedsOperator}
			if test == "busy-control" {
				tc = successorRefusal{busy: true}
			}
			c, p, n, _ := refusedSuccessorFixture(t, tc, refusedAlways)
			st := c.store.(*sqlite.Store)
			ctx := t.Context()
			c.sweepSuccessors(ctx)
			c.sweepSuccessorNotices(ctx)
			handed := len(successorKept(n, "inc-7"))
			c = restartWith(t, c, st, p)
			for range 6 {
				c.sweepSuccessors(ctx)
				c.sweepSuccessorNotices(ctx)
				if p.cordonedNode("n9") {
					c.reconcileSuccessorRelease(ctx, nil, platform.CordonedNode{Name: "n9"}, successorReleaseOwner("inc-7"), "inc-7")
				}
			}
			n = c.notifier.(*recordingNotifier)
			handed += len(successorKept(n, "inc-7"))
			final := mustIncident(t, st, "inc-7")
			t.Logf("state=%s outcome=%s still cordoned=%v refusals=%d successor_kept=%d node_kept=%d", final.State, final.Successor.Outcome, p.cordonedNode("n9"), p.releases, handed, len(nodeKept(n)))
			if (test == "needs-operator" && handed != 1) || len(nodeKept(n)) != 1 {
				t.Error("missing alert for persistent refusal")
			}
		})
	}
}

func TestAKSGuardGrowthRecord(t *testing.T) {
	for _, test := range []string{"saved", "resumed", "tag-only", "matching-control"} {
		t.Run(test, func(t *testing.T) {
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
			var resumed removefirst.Grow
			if test == "resumed" {
				resumed = testGrow
			} else if test != "tag-only" {
				if err := c.claimGrowIntent(ctx, inc, pin, testGrow); err != nil {
					t.Fatal(err)
				}
				inc = mustIncident(t, st, id)
			}
			if err := c.recordDeleteIntent(ctx, inc, pin, testGrow.Pool, testGrow.Machine, "", resumed); err != nil {
				t.Fatal(err)
			}
			c = restartWith(t, c, st, p)
			if test != "matching-control" {
				p.reads[0] = removefirst.GrowObservation{State: removefirst.GrowChanged, Detail: "it is marked for another replacement"}
			}
			if test != "tag-only" {
				if g, e := growOf(mustIncident(t, st, id).RemoveFirst); e != nil || g != testGrow {
					t.Fatalf("unexpected stored growth: %+v %v", g, e)
				}
			}
			repeatDue(t, c, st, id)
			c.sweepRemoveFirst(ctx)
			got := mustIncident(t, st, id)
			t.Logf("state=%s phase=%s open=%v reads including post-refusal=%d retries=%d reason=%q", got.State, got.RemoveFirst.Phase, got.RemoveFirst.Open(), p.growReads, p.deletes, got.RemoveFirst.Reason)
			if test == "matching-control" {
				if p.deletes != 1 {
					t.Error("control never retried")
				}
			} else if p.deletes > 0 || got.RemoveFirst.Open() || got.State != types.StateNeedsHuman {
				t.Error("mismatch did not immediately hand over without retry")
			}
		})
	}
}

type resolveAtSuccessorCleanup struct {
	*successorPlatform
	resolve func()
}

func (p *resolveAtSuccessorCleanup) ReleaseSuccessor(_ context.Context, _ cloud.Successor) error {
	p.resolve()
	return cloud.ErrNeedsOperator
}

func TestAKSGuardResolution(t *testing.T) {
	for _, test := range []string{"resolved-before-control", "resolved-during-release"} {
		t.Run(test, func(t *testing.T) {
			ctx := t.Context()
			base := newSuccessorPlatform()
			c, st, n := successorFixture(t, recoverymode.Automatic, base, "")
			base.created = time.Now()
			inc := keptIncident(types.StateEvaluating, cloud.SuccessorCreated, "aws:///zone/i-n9", "n9")
			inc.Successor.Operation = successorOperation(inc)
			inc.Successor.RequestedAt = time.Now().Add(-3 * time.Hour)
			if err := st.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			resolve := func() {
				if err := c.ResolveIncident(ctx, inc.ID, "fixture", "resolved during cleanup"); err != nil {
					t.Fatal(err)
				}
			}
			p := &resolveAtSuccessorCleanup{base, resolve}
			if test == "resolved-before-control" {
				resolve()
				p.resolve = func() {}
			}
			c.platform = p
			err := c.releaseSuccessor(ctx, mustIncident(t, st, inc.ID), "timed out")
			if err != nil {
				t.Fatal(err)
			}
			if msg := mustIncident(t, st, inc.ID).Successor.Notice; !strings.Contains(msg, "ended as RESOLVED") {
				t.Fatalf("stale notice: %s", msg)
			}
			notices := len(successorKept(n, inc.ID))
			normal := len(needsHuman(n))
			c = restartWith(t, c, st, p)
			for range 3 {
				c.sweepSuccessors(ctx)
				c.sweepSuccessorNotices(ctx)
			}
			n = c.notifier.(*recordingNotifier)
			notices += len(successorKept(n, inc.ID))
			normal += len(needsHuman(n))
			got := mustIncident(t, st, inc.ID)
			t.Logf("cleanup error=%v state=%s outcome=%s successor_kept=%d needs_human=%d", err, got.State, got.Successor.Outcome, notices, normal)
			if got.State != types.StateResolved || got.Successor.Outcome != types.SuccessorHandedOver || notices != 1 || normal != 0 {
				t.Error("expected one separate handover after resolution")
			}
		})
	}
}
