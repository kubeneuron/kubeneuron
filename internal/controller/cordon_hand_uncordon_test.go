// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/platform"
	kubernetesplatform "github.com/kubeneuron/kubeneuron/internal/platform/kubernetes"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

var (
	_ platform.HandUncordonReleaser = (*handPlatform)(nil)
	_ platform.HandUncordonReleaser = (*kubernetesplatform.Platform)(nil)
)

// handPlatform is unknownPlatform with the holds a human's uncordon leaves on
// a node, and a listing of cordoned nodes that, as on the real platform,
// leaves schedulable nodes out.
type handPlatform struct {
	unknownPlatform
	// drops records every write of DropHoldsUncordonedByHand, by node.
	drops map[string][][]string
}

func (p *handPlatform) CordonedNodes(ctx context.Context) ([]platform.CordonedNode, error) {
	nodes, err := p.unknownPlatform.CordonedNodes(ctx)
	return slices.DeleteFunc(nodes, func(n platform.CordonedNode) bool { return !p.unschedulable[n.Name] }), err
}

func (p *handPlatform) UncordonedByHand(ctx context.Context) ([]platform.CordonedNode, error) {
	nodes, err := p.unknownPlatform.CordonedNodes(ctx)
	return slices.DeleteFunc(nodes, func(n platform.CordonedNode) bool { return p.unschedulable[n.Name] }), err
}

func (p *handPlatform) DropHoldsUncordonedByHand(_ context.Context, node string, owners []string) (bool, error) {
	leaving := func(o string) bool { return slices.Contains(owners, o) }
	remaining := slices.DeleteFunc(slices.Clone(p.owners[node]), leaving)
	if p.unschedulable[node] || len(remaining) == len(p.owners[node]) {
		return false, nil
	}
	if p.drops == nil {
		p.drops = map[string][][]string{}
	}
	p.drops[node] = append(p.drops[node], slices.Clone(owners))
	p.heldOwners[node] = slices.DeleteFunc(p.heldOwners[node], leaving)
	if len(remaining) > 0 {
		p.owners[node] = remaining
		return true, nil
	}
	delete(p.owners, node)
	delete(p.reason, node)
	delete(p.held, node)
	delete(p.heldOwners, node)
	return true, nil
}

// storeIncident stores inc in state.
func storeIncident(ctx context.Context, t *testing.T, st store.Store, inc *types.Incident, state types.IncidentState) {
	t.Helper()
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	inc.State = state
	if err := st.UpdateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
}

// On a node a human uncordoned, the holds of incidents that halted, or that
// the store has no record of, go in one write; a hold taken to remove a
// replacement goes once that removal ended. The holds of incidents that still
// run stay, and so does a hold no incident stands behind. The node is never
// cordoned or uncordoned.
func TestHoldsOfEndedIncidentsLeaveANodeUncordonedByHand(t *testing.T) {
	p := &handPlatform{}
	c, st := stackTestController(t, p)
	ctx := context.Background()
	legacy := platform.LegacyCordonOwner("kubeneuron: ecc-dbe (inc-legacy)")
	// One incident per GPU of the node, as several remediations share it.
	gpu := 0
	onNextGPU := func(id string) *types.Incident {
		inc := sharedCordonIncident(id, types.ClassECCDBE)
		inc.Target.PCIAddr = fmt.Sprintf("0000:%02x:00.0", gpu)
		gpu++
		return inc
	}
	for _, s := range []struct {
		id    string
		state types.IncidentState
	}{
		{"inc-resolved", types.StateResolved},
		{"inc-human", types.StateNeedsHuman},
		{"inc-expired", types.StateExpired},
		{"inc-superseded", types.StateSuperseded},
		{"inc-legacy", types.StateResolved},
		{"inc-live", types.StateExecuting},
	} {
		storeIncident(ctx, t, st, onNextGPU(s.id), s.state)
	}
	removing := onNextGPU("inc-removing")
	removing.Successor = &types.SuccessorRecord{}
	removing.Successor.Pool = "gpu-pool"
	storeIncident(ctx, t, st, removing, types.StateExecuting)
	replaced := onNextGPU("inc-replaced")
	replaced.Successor = &types.SuccessorRecord{}
	replaced.Successor.Pool, replaced.Successor.Outcome = "gpu-pool", types.SuccessorReplaced
	storeIncident(ctx, t, st, replaced, types.StateExecuting)

	holds := []string{
		"inc-resolved", "inc-human", "inc-expired", "inc-superseded", "inc-gone", legacy, "inc-live",
		successorReleaseOwner("inc-removing"), successorReleaseOwner("inc-replaced"), platform.UnownedCordonOwner,
	}
	for _, owner := range holds {
		if err := p.CordonForOwner(ctx, "node-a", owner, "kubeneuron: ecc-dbe (inc-live)"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := p.MarkCordonHeldIfOwner(ctx, "node-a", "inc-human"); err != nil {
		t.Fatal(err)
	}
	p.unschedulable = map[string]bool{"node-a": false} // kubectl uncordon node-a

	c.reconcileCordonedNodes(ctx)
	c.reconcileCordonedNodes(ctx)
	wantDropped := []string{
		"inc-resolved", "inc-human", "inc-expired", "inc-superseded", "inc-gone", legacy,
		successorReleaseOwner("inc-replaced"),
	}
	if got := p.drops["node-a"]; len(got) != 1 || !slices.Equal(got[0], wantDropped) {
		t.Fatalf("drops = %v, want one write of %v", got, wantDropped)
	}
	wantKept := []string{"inc-live", successorReleaseOwner("inc-removing"), platform.UnownedCordonOwner}
	if got := p.owners["node-a"]; !slices.Equal(got, wantKept) {
		t.Fatalf("holds = %v, want %v", got, wantKept)
	}
	if len(p.uncordoned) != 0 || p.unschedulable["node-a"] {
		t.Fatalf("uncordoned = %v, unschedulable = %v; the node was cordoned or uncordoned", p.uncordoned, p.unschedulable["node-a"])
	}
}

// failingIncidentReads fails every read of one incident.
type failingIncidentReads struct {
	store.Store
}

func (s failingIncidentReads) GetIncident(context.Context, string) (*types.Incident, error) {
	return nil, errors.New("store unavailable")
}

// A store that cannot answer is no proof that an incident ended.
func TestAStoreErrorKeepsTheHoldsOnANodeUncordonedByHand(t *testing.T) {
	p := &handPlatform{}
	c, st := stackTestController(t, p)
	ctx := context.Background()
	storeIncident(ctx, t, st, sharedCordonIncident("inc-1", types.ClassECCDBE), types.StateResolved)
	if err := p.CordonForOwner(ctx, "node-a", "inc-1", "kubeneuron: ecc-dbe (inc-1)"); err != nil {
		t.Fatal(err)
	}
	p.unschedulable = map[string]bool{"node-a": false}
	c.store = failingIncidentReads{Store: c.store}

	c.reconcileCordonedNodes(ctx)
	if len(p.drops) != 0 || !slices.Equal(p.owners["node-a"], []string{"inc-1"}) {
		t.Fatalf("drops = %v, holds = %v; want the hold kept", p.drops, p.owners["node-a"])
	}
}

// A NEEDS_HUMAN incident can run again. When it cordons the node it was
// dropped from and halts again, that cordon is reported again.
func TestAHaltedIncidentThatCordonsAgainIsReportedAgain(t *testing.T) {
	p := &handPlatform{}
	c, st := stackTestController(t, p)
	notifier := &recordingNotifier{}
	c.notifier = notifier
	ctx := context.Background()
	inc := sharedCordonIncident("inc-1", types.ClassECCDBE)
	storeIncident(ctx, t, st, inc, types.StateNeedsHuman)

	p.cordon(ctx, t, inc)
	c.reconcileCordonedNodes(ctx)
	p.unschedulable["node-a"] = false // kubectl uncordon node-a
	c.reconcileCordonedNodes(ctx)
	if p.cordoned("node-a") {
		t.Fatalf("holds = %v after the human uncordoned the node", p.owners["node-a"])
	}
	p.cordon(ctx, t, inc)
	c.reconcileCordonedNodes(ctx)
	if len(notifier.events) != 2 {
		t.Fatalf("notifications = %d, want the new cordon reported as well", len(notifier.events))
	}
}

// The next incident on a node a human uncordoned returns it to service with
// its own uncordon step: the hold of the incident that ended went with the
// janitor pass after the human's uncordon, so the next cordon does not join
// it.
func TestTheNextIncidentReturnsANodeUncordonedByHand(t *testing.T) {
	for _, state := range []types.IncidentState{types.StateResolved, types.StateNeedsHuman, types.StateExpired} {
		t.Run(string(state), func(t *testing.T) {
			p := &handPlatform{}
			c, st := stackTestController(t, p)
			ctx := context.Background()
			ended := sharedCordonIncident("inc-1", types.ClassECCDBE)
			storeIncident(ctx, t, st, ended, state)
			p.cordon(ctx, t, ended)
			p.unschedulable["node-a"] = false // kubectl uncordon node-a
			c.reconcileCordonedNodes(ctx)

			next := sharedCordonIncident("inc-2", types.ClassFellOffBus)
			for _, step := range []string{"cordon", "uncordon"} {
				result, err := c.executePlatformStep(ctx, next, step, &playbook.Step{Name: step})
				if err != nil || !result.OK {
					t.Fatalf("%s step = %+v, %v", step, result, err)
				}
			}
			if !slices.Equal(p.uncordoned, []string{"node-a"}) || p.cordoned("node-a") {
				t.Fatalf("uncordoned = %v, holds = %v; want node-a returned by the next incident",
					p.uncordoned, p.owners["node-a"])
			}
		})
	}
}
