// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/poolmarker"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// poolWaitsText is the hold of a replacement in a pool whose replacement by
// held waits for an operator.
func poolWaitsText(pool string, held *types.Incident, suffix string) string {
	return "recovery unavailable: node pool " + pool + " waits for an operator after incident " + held.ID + " (operation " + held.RemoveFirst.Operation + "): " +
		"check the pool's size, set it back if it is short, and run " + settlementCommand(held.ID) + suffix
}

const poolWaitsAction = "This replacement continues once that outcome is recorded; KubeNeuron checks again in about a minute, or later when checks for other incidents come first."

// A remove-first replacement left for an operator holds the next one in its
// pool before the node is cordoned, on each cloud's pool label: one
// notification names the incident and the command, nothing is cordoned or
// removed, and a plain resolve does not end the hold. Once the outcome is
// recorded, the held replacement goes on by itself.
func TestAPoolLeftForAnOperatorHoldsTheNextReplacementBeforeCordon(t *testing.T) {
	for _, l := range poolLabels {
		t.Run(l.cloud, func(t *testing.T) {
			p := newPlannedPlatform()
			p.labels = map[string]string{l.label: "gpu"}
			c, st := plannedFixture(t, p)
			notifier := c.notifier.(*recordingNotifier)
			ctx := context.Background()
			held := leaveForOperator(t, c, st, "n3", "gpu")
			id := openOn(t, c, "n1")
			inc := step(t, c, st, id, 20)
			hold := poolWaitsText("gpu", held, "; KubeNeuron does not start this step")
			entries := trail(t, st, id)
			if inc.State != types.StateEvaluating || inc.StepIndex != 0 || inc.RemoveFirst != nil || inc.RemediationSlotHeld || p.cordonedNode("n1") || !auditHas(entries, "recovery-unavailable", hold) {
				t.Fatalf("state=%s step=%d slot=%v, want held before the cordon with %q%s", inc.State, inc.StepIndex, inc.RemediationSlotHeld, hold, dump(entries))
			}
			if got := notices(notifier, hold+". "+poolWaitsAction); got != 1 {
				t.Fatalf("got %d notifications with the hold and the action: %+v", got, notifier.events)
			}

			if err := c.ResolveIncident(ctx, held.ID, "operator", "looked at it"); err != nil {
				t.Fatal(err)
			}
			turnsDue(c)
			inc = step(t, c, st, id, 10)
			if inc.StepIndex != 0 || p.cordonedNode("n1") || notices(notifier, "waits for an operator") != 1 {
				t.Fatalf("after a plain resolve: step=%d cordoned=%v, %d notifications; want still held, told once", inc.StepIndex, p.cordonedNode("n1"), notices(notifier, "waits for an operator"))
			}
			if requests, released, replaced, plain, drained := p.counts(); requests+released+replaced+plain+drained != 0 || len(p.plans) != 0 {
				t.Fatalf("provider acted during the hold: plans %v", p.plans)
			}

			if _, _, err := c.ResolveSettledCloudOperation(ctx, held.ID, "operator", "set the pool back", 0, "settle"); err != nil {
				t.Fatal(err)
			}
			turnsDue(c)
			inc = waitSettled(t, c, st, id, planEnded)
			if deletes, _ := p.calls(inc.RemoveFirst.Operation); deletes != 1 || inc.RemoveFirst.Outcome != types.RemoveFirstRestored || !auditHas(trail(t, st, id), "recovery-available-again", "") {
				t.Fatalf("deletes=%d plan %+v, want the replacement to go on once the outcome is recorded%s", deletes, inc.RemoveFirst, dump(trail(t, st, id)))
			}
		})
	}
}

// The tag of a replacement left for an operator and its unsettled record
// hold the pool together: the notification asks for both, and removing the
// tag alone leaves the node uncordoned under a hold that names the record,
// told once. Once the outcome is recorded, the replacement goes on.
func TestATagAndAnUnsettledRecordHoldTogether(t *testing.T) {
	p := newSuccessorPlatform()
	p.labels = map[string]string{"kubernetes.azure.com/agentpool": "train"}
	c, st, notifier := successorFixture(t, recoverymode.Automatic, p, recoverymode.RemoveFirst)
	ctx := context.Background()
	p.markers = []poolmarker.Marker{leftTag(t, st, true, true)}
	old := mustIncident(t, st, "old")
	old.CloudIdentity = &cloud.NodeIdentity{Node: "n3", NodeUID: "uid-n3", ProviderID: "aws:///zone/i-n3", InstanceID: "i-n3"}
	if err := st.UpdateIncident(ctx, old); err != nil {
		t.Fatal(err)
	}
	id := openOn(t, c, "n1")
	step(t, c, st, id, 20)
	tagHold := "recovery unavailable: agent pool train carries the kubeneuron-replacing tag aks-train-3:4 of the remove-first replacement of incident old (NEEDS_HUMAN), which ended without removing it; no replacement starts in this pool while the tag is there; KubeNeuron does not start this step"
	both := tagHold + ". This replacement continues once the tag is gone and the outcome of incident old is recorded with " + settlementCommand("old") +
		`; KubeNeuron checks again in about a minute, or later when checks for other incidents come first. Check the pool's size and machines against incident old, then remove the tag as described under "When a pool needs an operator" in docs/cloud-azure.md.`
	if got := notices(notifier, both); got != 1 || notices(notifier, "continues once the tag is gone;") != 0 {
		t.Fatalf("got %d notifications asking for both, want 1: %+v", got, notifier.events)
	}

	p.mu.Lock()
	p.markers = nil
	p.mu.Unlock()
	expireMarkerCheck(c)
	inc := step(t, c, st, id, 20)
	hold := poolWaitsText("train", old, "; KubeNeuron does not start this step")
	if inc.StepIndex != 0 || p.cordonedNode("n1") || !auditHas(trail(t, st, id), "recovery-unavailable", hold) {
		t.Fatalf("after the tag is removed: step=%d cordoned=%v, want held by the record%s", inc.StepIndex, p.cordonedNode("n1"), dump(trail(t, st, id)))
	}
	if got := notices(notifier, hold+". "+poolWaitsAction); got != 1 {
		t.Fatalf("got %d notifications of the record's hold, want 1: %+v", got, notifier.events)
	}
	if requests, released, replaced, plain, drained := p.counts(); requests+released+replaced+plain+drained != 0 {
		t.Fatal("provider acted during the hold")
	}

	if _, _, err := c.ResolveSettledCloudOperation(ctx, "old", "operator", "set the pool back", 0, "settle"); err != nil {
		t.Fatal(err)
	}
	turnsDue(c)
	registerSuccessorAgent(t, st, 8)
	inc = waitSettled(t, c, st, id, func(i *types.Incident) bool { return i.State.Halted() || i.State == types.StateVerifying })
	if _, _, replaced, plain, _ := p.counts(); inc.State.Halted() && inc.State != types.StateResolved || replaced+plain != 1 {
		t.Fatalf("state=%s replaced=%d plain=%d, want the replacement to go on once the outcome is recorded%s", inc.State, replaced, plain, dump(trail(t, st, id)))
	}
}

// Which records hold the pool of a remove-first replacement, at each step
// that would disrupt the node.
func TestRemoveFirstHoldOfAPoolLeftForAnOperator(t *testing.T) {
	steps := map[string]string{
		"platform.cordon":             "; KubeNeuron does not start this step",
		"platform.drain":              "; KubeNeuron does not start this step",
		"platform.evict_gpu_workload": "; KubeNeuron does not start this step",
		"platform.replace_node":       "; nothing is removed",
	}
	for _, tc := range []struct {
		name   string
		labels map[string]string
		change func(t *testing.T, c *Controller, st *sqlite.Store, held *types.Incident)
		holds  bool
	}{
		{"needs an operator", map[string]string{"eks.amazonaws.com/nodegroup": "gpu"}, nil, true},
		{"resolved without the outcome", map[string]string{"eks.amazonaws.com/nodegroup": "gpu"}, func(t *testing.T, c *Controller, _ *sqlite.Store, held *types.Incident) {
			if err := c.ResolveIncident(context.Background(), held.ID, "operator", "looked at it"); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"outcome recorded", map[string]string{"eks.amazonaws.com/nodegroup": "gpu"}, func(t *testing.T, c *Controller, _ *sqlite.Store, held *types.Incident) {
			if _, _, err := c.ResolveSettledCloudOperation(context.Background(), held.ID, "operator", "set the pool back", 0, "settle"); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"another pool", map[string]string{"eks.amazonaws.com/nodegroup": "cpu"}, nil, false},
		{"another provider", map[string]string{"eks.amazonaws.com/nodegroup": "gpu"}, func(t *testing.T, _ *Controller, st *sqlite.Store, held *types.Incident) {
			held.CloudIdentity.ProviderID = "other://zone/i-n3"
			if err := st.UpdateIncident(context.Background(), held); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"no pool label", map[string]string{"pool": "gpu"}, nil, false},
		{"record without a pool name", map[string]string{"eks.amazonaws.com/nodegroup": "gpu"}, func(t *testing.T, _ *Controller, st *sqlite.Store, held *types.Incident) {
			held.RemoveFirst.Pool = ""
			if err := st.UpdateIncident(context.Background(), held); err != nil {
				t.Fatal(err)
			}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPlannedPlatform()
			p.labels = tc.labels
			c, st := plannedFixture(t, p)
			held := leaveForOperator(t, c, st, "n3", "gpu")
			if tc.change != nil {
				tc.change(t, c, st, mustIncident(t, st, held.ID))
			}
			held = mustIncident(t, st, held.ID)
			next := mustIncident(t, st, openOn(t, c, "n1"))
			for action, suffix := range steps {
				hold, notice := c.removeFirstHold(context.Background(), next, &playbook.Step{Name: "s", Action: action}, nil)
				want, wantNotice := "", ""
				if tc.holds {
					want = poolWaitsText("gpu", held, suffix)
					wantNotice = want + ". " + poolWaitsAction
				}
				if hold != want || notice != wantNotice {
					t.Fatalf("%s: hold %q notice %q, want %q and %q", action, hold, notice, want, wantNotice)
				}
			}
		})
	}
}

// An add-first replacement is not held by a remove-first replacement left
// for an operator in its pool: it removes nothing before its successor is
// ready.
func TestAddFirstNotHeldByAPoolLeftForAnOperator(t *testing.T) {
	p := newSuccessorPlatform()
	p.labels = map[string]string{"cloud.google.com/gke-nodepool": "gpu"}
	c, st, notifier := successorFixture(t, recoverymode.Automatic, p, "")
	leaveForOperator(t, c, st, "n3", "gpu")
	id := openOn(t, c, "n1")
	inc := waitSettled(t, c, st, id, func(i *types.Incident) bool { return i.Successor != nil && i.Successor.Phase != "" })
	for _, e := range trail(t, st, id) {
		if strings.Contains(e.Result, "waits for an operator") {
			t.Fatalf("add-first held by the record: %s%s", e.Result, dump(trail(t, st, id)))
		}
	}
	if notices(notifier, "waits for an operator") != 0 || inc.Successor == nil {
		t.Fatalf("successor %+v, notifications %+v", inc.Successor, notifier.events)
	}
}

// A pool that comes to wait for an operator only after a replacement there
// has started to take its node out of service does not hold it: the node may
// be cordoned already, and the replacement's plan is refused instead.
func TestAPoolHeldAfterTheCordonRefusesThePlan(t *testing.T) {
	p := newPlannedPlatform()
	p.labels = map[string]string{"eks.amazonaws.com/nodegroup": "gpu"}
	c, st := plannedFixture(t, p)
	ctx := context.Background()
	next := mustIncident(t, st, openOn(t, c, "n1"))
	if err := st.AppendAudit(ctx, stepRow(&types.AuditEntry{IncidentID: next.ID, Time: time.Now(), Actor: "system", Action: "cordon", Result: auditStepStartResult("platform.cordon")})); err != nil {
		t.Fatal(err)
	}
	leaveForOperator(t, c, st, "n3", "gpu")
	for _, action := range []string{"platform.drain", "platform.replace_node"} {
		if hold, notice := c.removeFirstHold(ctx, next, &playbook.Step{Name: "s", Action: action}, nil); hold != "" || notice != "" {
			t.Fatalf("%s after the cordon: hold %q notice %q, want none", action, hold, notice)
		}
	}
	if _, handled, err := c.replaceRemoveFirst(ctx, next, p, *next.CloudIdentity); !errors.Is(err, errPoolHeldForOperator) || !handled {
		t.Fatalf("plan after the cordon: handled=%v err=%v, want refused", handled, err)
	}
}
