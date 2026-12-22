// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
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

func TestAKSImmediateSettlement(t *testing.T) {
	for _, tc := range []struct {
		name               string
		confirmed, cleared bool
		err                error
	}{
		{"clear", true, true, nil},
		{"already cleared", true, false, nil},
		{"no verdict", false, false, nil},
		{"short list", false, false, cloud.ErrNeedsOperator},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &growPlatform{plannedPlatform: newPlannedPlatform(), deleteState: removefirst.Deleted,
				settle: removefirst.SettleResult{Size: 2, Before: 2, Confirmed: tc.confirmed, Untagged: tc.cleared}, settleErr: tc.err}
			p := &deferredAKSDelete{&capacityGrowPlatform{growPlatform: g}}
			c, st := plannedFixture(t, g.plannedPlatform)
			c.platform = p
			id := openOn(t, c, "n1")
			inc := mustIncident(t, st, id)
			inc.State = types.StateExecuting
			if err := st.UpdateIncident(t.Context(), inc); err != nil {
				t.Fatal(err)
			}
			inc = mustIncident(t, st, id)
			result, err := c.recycleNodeStep(t.Context(), inc, true)
			got := mustIncident(t, st, id)
			if g.settles != 1 {
				t.Fatalf("settlements=%d, want 1", g.settles)
			}
			if tc.confirmed {
				if err != nil || result == nil || got.RemoveFirst.Outcome != types.RemoveFirstDeleteConfirmed {
					t.Fatalf("result=%+v err=%v outcome=%s", result, err, got.RemoveFirst.Outcome)
				}
			} else if err == nil || result != nil || got.State != types.StateNeedsHuman || got.RemoveFirst.Outcome != types.RemoveFirstNeedsOperator {
				t.Fatalf("result=%+v err=%v state=%s outcome=%s", result, err, got.State, got.RemoveFirst.Outcome)
			}
			restartWith(t, c, st, p).sweepRemoveFirst(t.Context())
			if g.settles != 1 {
				t.Fatal("settlement repeated after restart")
			}
		})
	}
}
