// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/mutation"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

type inconsistentGroup struct {
	*crashingCloud
	phase string
}

var _ platform.SuccessorDeleteRecorder = inconsistentGroup{}

func (p inconsistentGroup) ObserveSuccessorReplacement(context.Context, cloud.Successor) (addfirst.Observation, error) {
	if p.phase == "finish" {
		return addfirst.Settled, nil
	}
	if p.phase == "repeat" {
		return addfirst.Untouched, nil
	}
	return addfirst.Unknown, fmt.Errorf("private-project: %w", mutation.ErrGroupIdentity)
}

func (inconsistentGroup) FinishSuccessorReplacement(context.Context, cloud.Successor) (bool, error) {
	return false, fmt.Errorf("private-project: %w", mutation.ErrGroupIdentity)
}

func (p inconsistentGroup) ReplacePinnedNodeWithSuccessorIntent(_ context.Context, _ cloud.NodeIdentity, _ cloud.Successor, record func() error) error {
	if p.phase == "before intent" {
		return fmt.Errorf("private-project: %w", mutation.ErrGroupIdentity)
	}
	if err := record(); err != nil {
		return err
	}
	return fmt.Errorf("private-project: %w", mutation.ErrGroupIdentity)
}

func TestAddFirstGroupIdentityHandover(t *testing.T) {
	for _, phase := range []string{"before intent", "first request", "after restart", "repeat", "finish"} {
		t.Run(phase, func(t *testing.T) {
			cc := newCrashingCloud(nodeLingers, afterIntent)
			c, st := crashingFixture(t, cc)
			plat := inconsistentGroup{cc, phase}
			first := phase == "before intent" || phase == "first request"
			if first {
				c = restartWith(t, c, st, plat)
			}
			id := openOn(t, c, "n1")
			if !first {
				crashWhen(t, c, st, id, func(*types.Incident) bool { return cc.stopped() })
				c = restartWith(t, c, st, plat)
				if phase == "repeat" {
					untouchedFor(c, mustIncident(t, st, id), 2*untouchedBeforeRepeat)
				}
			}
			reconcileUntil(t, c, st, id, func(inc *types.Incident, _ []*types.AuditEntry) bool { return inc.State == types.StateNeedsHuman })
			passes(restartWith(t, c, st, plat), 3)
			inc := mustIncident(t, st, id)
			entries := trail(t, st, id)
			if phase == "before intent" && inc.Successor.DeleteIntentAt != nil {
				t.Fatalf("recorded delete intent despite an earlier identity mismatch%s", dump(entries))
			}
			if inc.State != types.StateNeedsHuman || inc.Successor.Outcome != types.SuccessorHandedOver || handedOver(entries) != groupIdentityHandover(id).message() {
				t.Fatalf("successor %+v%s", inc.Successor, dump(entries))
			}
		})
	}
}

type inconsistentPlan struct{ *plannedPlatform }

func (inconsistentPlan) ContinueRemoveFirst(_ context.Context, _ cloud.NodeIdentity, plan cloud.RemoveFirstPlan) (cloud.RemoveFirstPlan, error) {
	return plan, fmt.Errorf("private-project: %w", mutation.ErrGroupIdentity)
}

func TestRemoveFirstGroupIdentityHandover(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart %t", restart), func(t *testing.T) {
			p := newPlannedPlatform()
			// The operation stays open, so that the crash below cannot come too late.
			p.holdResize = restart
			c, st := plannedFixture(t, p)
			if !restart {
				c = restartWith(t, c, st, inconsistentPlan{p})
			}
			id := openOn(t, c, "n1")
			if restart {
				crashWhen(t, c, st, id, func(inc *types.Incident) bool {
					return inc.RemoveFirst.Open() && inc.RemoveFirst.Phase != cloud.RemoveFirstPlanned
				})
				c = restartWith(t, c, st, inconsistentPlan{p})
			}
			reconcileUntil(t, c, st, id, func(inc *types.Incident, _ []*types.AuditEntry) bool { return planEnded(inc) })
			passes(restartWith(t, c, st, inconsistentPlan{p}), 3)
			inc := mustIncident(t, st, id)
			entries := trail(t, st, id)
			want := groupIdentityHandover(id).message()
			count := 0
			for _, e := range entries {
				if e.ToState == types.StateNeedsHuman && e.FromState != e.ToState && e.Result == want {
					count++
				}
			}
			if inc.State != types.StateNeedsHuman || inc.RemoveFirst.Outcome != types.RemoveFirstNeedsOperator || inc.RemoveFirst.Reason != want || count != 1 {
				t.Fatalf("removal %+v%s", inc.RemoveFirst, dump(entries))
			}
		})
	}
}
