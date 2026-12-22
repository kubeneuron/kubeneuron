// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

type aksAddObservation struct {
	*honestCloud
	observed addfirst.Observation
}

func (p *aksAddObservation) ObserveSuccessorReplacement(context.Context, cloud.Successor) (addfirst.Observation, error) {
	if p.observed == addfirst.Unknown {
		return addfirst.Unknown, errors.New("fixtureMarker")
	}
	return p.observed, nil
}

type aksRemoveObservation struct {
	*plannedPlatform
	observed removefirst.Observation
}

func (p *aksRemoveObservation) ObservePinnedDelete(context.Context, cloud.NodeIdentity, string, string) (removefirst.Observation, error) {
	if p.observed == removefirst.Unknown {
		return removefirst.Unknown, errors.New("fixtureMarker")
	}
	return p.observed, nil
}

func checkAKSNotice(t *testing.T, c *Controller, reason, scenario string) {
	t.Helper()
	want := aksStillListed
	if scenario == "timeout" {
		want = aksUnconfirmed
	}
	sent := needsHuman(c.notifier.(*recordingNotifier))
	if len(sent) != 1 || !strings.Contains(sent[0], want) || !strings.Contains(reason, want) || strings.Contains(reason+sent[0], "fixtureMarker") || strings.Contains(reason+sent[0], "machine-old") || strings.Contains(reason+sent[0], "subscription") {
		t.Fatalf("reason %q, notices %q", reason, sent)
	}
}

func TestAKSAddFirstAfterRestart(t *testing.T) {
	for _, scenario := range []string{"listed", "timeout", "gone"} {
		t.Run(scenario, func(t *testing.T) {
			h := newHonestCloud(nodeGoneBeforeAnswer)
			h.hang = true
			c, st := honestFixture(t, h)
			registerSuccessorAgent(t, st, 8)
			id := openOn(t, c, "n1")
			crashWhen(t, c, st, id, func(*types.Incident) bool { return h.deleteMade() })
			h.setHang(false)
			inc := mustIncident(t, st, id)
			inc.CloudIdentity.ProviderID = "azure:///private/subscription/old"
			if err := st.UpdateIncident(t.Context(), inc); err != nil {
				t.Fatal(err)
			}
			p := &aksAddObservation{honestCloud: h}
			r := restartWith(t, c, st, p)
			passes(r, 3)
			if !mustIncident(t, st, id).Successor.Open() {
				t.Fatal("closed on unreadable list")
			}
			switch scenario {
			case "listed":
				p.observed = addfirst.ListedDeallocate
			case "timeout":
				recordedBefore(t, st, id, removeFirstDeadline+time.Minute)
			case "gone":
				p.observed = addfirst.Settled
			}
			r = restartWith(t, r, st, p)
			passes(r, 4)
			got := mustIncident(t, st, id)
			if scenario == "gone" {
				if got.Successor.Outcome != types.SuccessorReplaced {
					t.Fatalf("successor %+v", got.Successor)
				}
				return
			}
			if got.State != types.StateNeedsHuman || got.Successor.Outcome != types.SuccessorHandedOver {
				t.Fatalf("state %s, successor %+v", got.State, got.Successor)
			}
			checkAKSNotice(t, r, got.Successor.Reason, scenario)
		})
	}
}

func TestAKSRemoveFirstAfterRestart(t *testing.T) {
	for _, scenario := range []string{"listed", "timeout", "gone"} {
		t.Run(scenario, func(t *testing.T) {
			p := &aksRemoveObservation{plannedPlatform: newPlannedPlatform()}
			c, st := plannedFixture(t, p.plannedPlatform)
			id := openOn(t, c, "n1")
			inc := mustIncident(t, st, id)
			inc.State = types.StateExecuting
			inc.CloudIdentity.ProviderID = "azure:///private/subscription/old"
			if err := st.UpdateIncident(t.Context(), inc); err != nil {
				t.Fatal(err)
			}
			inc = mustIncident(t, st, id)
			if err := c.claimDeleteIntent(t.Context(), inc, *inc.CloudIdentity, "gpu", "machine-old", ""); err != nil {
				t.Fatal(err)
			}
			r := restartWith(t, c, st, p)
			r.sweepRemoveFirst(t.Context())
			inc = mustIncident(t, st, id)
			if !inc.RemoveFirst.Open() {
				t.Fatal("closed on unreadable list")
			}
			switch scenario {
			case "listed":
				p.observed = removefirst.ListedDeallocate
			case "timeout":
				inc.RemoveFirst.PlannedAt = time.Now().Add(-removeFirstDeadline - time.Minute)
				if err := st.UpdateIncident(t.Context(), inc); err != nil {
					t.Fatal(err)
				}
			case "gone":
				p.observed = removefirst.Deleted
			}
			r = restartWith(t, r, st, p)
			for range 3 {
				r.sweepRemoveFirst(t.Context())
			}
			got := mustIncident(t, st, id)
			if scenario == "gone" {
				// A legacy delete intent has no membership proof and this
				// platform cannot supply a settlement verdict.
				if got.State != types.StateNeedsHuman || got.RemoveFirst.Outcome != types.RemoveFirstNeedsOperator ||
					!strings.HasPrefix(got.RemoveFirst.Reason, "After the removal, KubeNeuron could not verify the machines, size and tags") {
					t.Fatalf("plan %+v", got.RemoveFirst)
				}
				return
			}
			if got.State != types.StateNeedsHuman || got.RemoveFirst.Outcome != types.RemoveFirstNeedsOperator {
				t.Fatalf("state %s, plan %+v", got.State, got.RemoveFirst)
			}
			checkAKSNotice(t, r, got.RemoveFirst.Reason, scenario)
		})
	}
}

func TestAKSDeallocatePreflightNotice(t *testing.T) {
	const why = "This AKS pool has scale-down mode Deallocate. A removal can leave the old machine in the pool, and a later scale-up can start it again."
	const notice = "recovery unavailable: This AKS pool has scale-down mode Deallocate. A removal can leave the old machine in the pool, and a later scale-up can start it again. The node is not cordoned or drained. Check the pool configuration."
	checkAKSPreflightNotice(t, recoverymode.AddFirst, why, notice)
	checkAKSPreflightNotice(t, recoverymode.RemoveFirst, why, notice)
}

func TestAKSIdentityPreflightNotice(t *testing.T) {
	const why = "KubeNeuron could not match the original machine to a single machine in the AKS pool."
	const notice = "recovery unavailable: KubeNeuron could not match the original machine to a single machine in the AKS pool. The node is not cordoned or drained. Check the pool configuration."
	checkAKSPreflightNotice(t, recoverymode.RemoveFirst, why, notice)
}

func checkAKSPreflightNotice(t *testing.T, order recoverymode.Strategy, why, notice string) {
	t.Helper()
	for _, mode := range []recoverymode.Mode{recoverymode.Automatic, recoverymode.Approval} {
		t.Run(string(order)+"/"+string(mode), func(t *testing.T) {
			p := newSuccessorPlatform()
			p.unavailable = &cloud.PoolRefusal{Code: cloud.HoldUnconfirmed, Reason: why}
			p.removeFirstRefusal = &removefirst.PoolRestriction{Reason: why, Notify: true}
			c, st, n := successorFixture(t, mode, p, order)
			id := openOn(t, c, "n1")
			for pass := 0; pass < 2; pass++ {
				inc := step(t, c, st, id, 12)
				sent := needsHuman(n)
				if inc.State != types.StateEvaluating || inc.StepIndex != 0 || p.cordonedNode("n1") || !auditHas(trail(t, st, id), "recovery-unavailable", why) {
					t.Fatalf("pass %d: expected a hold before cordon%s", pass, dump(trail(t, st, id)))
				}
				if pass == 0 {
					if len(sent) != 1 || sent[0] != notice {
						t.Fatalf("missing hold notice: %q", sent)
					}
					c = restartWith(t, c, st, p)
					n = c.notifier.(*recordingNotifier)
				} else if len(sent) != 0 {
					t.Fatalf("duplicate after restart: %q", sent)
				}
			}
		})
	}
}

type aksMismatch struct{ *capacityGrowPlatform }

func (*aksMismatch) ReplacePinnedNodeWithIntents(_ context.Context, _ cloud.NodeIdentity, intents removefirst.Intents) (string, error) {
	if err := intents.Grow(testGrow); err != nil {
		return "", err
	}
	if err := intents.Delete(testGrow.Pool, testGrow.Machine, ""); err != nil {
		return "", err
	}
	return "", errors.Join(cloud.ErrNeedsOperator, removefirst.ErrTargetChanged)
}

func TestAKSMismatchAfterGrowth(t *testing.T) {
	p := &aksMismatch{&capacityGrowPlatform{growPlatform: &growPlatform{plannedPlatform: newPlannedPlatform()}}}
	c, st := plannedFixture(t, p.plannedPlatform)
	c.platform = p
	id := openOn(t, c, "n1")
	_, err := c.recycleNodeStep(t.Context(), mustIncident(t, st, id), true)
	got := mustIncident(t, st, id)
	if err == nil || got.State != types.StateNeedsHuman || got.RemoveFirst.Open() || !strings.Contains(got.RemoveFirst.Reason, aksTargetChanged) {
		t.Fatalf("step=%v state=%s record=%+v", err, got.State, got.RemoveFirst)
	}
}
