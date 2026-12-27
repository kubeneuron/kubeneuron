// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// computeEngineMachines are the answers of Compute Engine about the old
// machine: only one that is deleted ends the replacement as done.
var computeEngineMachines = []oldMachine{
	{"deleted", addfirst.Terminated, nil, false, ""},
	{"pending", addfirst.Pending, nil, false, "but the machine is not deleted: the cloud provider shows it as pending. It may still be running and billed."},
	{"running", addfirst.Running, nil, false, "but the machine is not deleted: the cloud provider shows it as running. It may still be running and billed."},
	{"being stopped or deleted", addfirst.Ending, nil, true, "but the machine is not deleted yet: the cloud provider shows it as being stopped or deleted. It may still be billed."},
	{"stopped", addfirst.Stopped, nil, false, "but the machine is stopped, not deleted. Its disks can still be billed."},
	{"another state", addfirst.OtherState, nil, false, "but the cloud provider does not show the machine as deleted. It may still be running and billed."},
	{"unreadable", addfirst.NotRead, errDescribe, true, "and KubeNeuron could not read from the cloud provider whether the machine is deleted. It may still be running and billed."},
}

// wantHandedOver wants the incident with a person, saying want in the record
// and the trail, without the cloud's answer.
func wantHandedOver(t *testing.T, inc *types.Incident, entries []*types.AuditEntry, want string) {
	t.Helper()
	if s := inc.Successor; inc.State != types.StateNeedsHuman || s.Outcome != types.SuccessorHandedOver || s.Reason != want {
		t.Fatalf("state = %s, successor %+v; want it with a person, saying %q%s", inc.State, s, want, dump(entries))
	}
	noCloudAnswer(t, inc, entries)
}

func computeEngineHandover(m oldMachine, id string) string {
	return "Pool train no longer lists the old machine of node n1, " + m.what + " The new node n9 was kept." +
		" Find the old machine with your cloud provider, and delete it if nothing needs it. Then run " + settlementCommand(id)
}

// An add-first replacement on GKE whose old machine left the pool ends as
// done only when Compute Engine no longer finds that machine.
func TestAddFirstOnGKEDoesNotEndWhileTheOldMachineRemains(t *testing.T) {
	for _, tc := range computeEngineMachines {
		t.Run(tc.name, func(t *testing.T) {
			sp := newSuccessorPlatform()
			sp.gce = true
			sp.observe = func() (addfirst.Observation, error) { return addfirst.Settled, nil }
			c, st, _ := successorFixture(t, recoverymode.Automatic, sp, "")
			c.platform = &readablePlatform{foundGonePlatform: &foundGonePlatform{successorPlatform: sp, found: addfirst.InstanceGroupUnlisted}, state: tc.state, err: tc.err}
			registerOldNode(t, st, 8, types.AcceleratorVendorNVIDIA)
			registerSuccessorAgent(t, st, 8)
			id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
			if tc.waits {
				reconcileUntil(t, c, st, id, func(inc *types.Incident, _ []*types.AuditEntry) bool {
					return inc.State == types.StateEvaluating && inc.Successor != nil && inc.Successor.DeleteIntentAt != nil
				})
				passes(c, 3)
				if inc := mustIncident(t, st, id); inc.State != types.StateEvaluating || !inc.Successor.Open() {
					t.Fatalf("state = %s, successor %+v; want it read again%s", inc.State, inc.Successor, dump(trail(t, st, id)))
				}
				overdueNow(t)
				afterRetryWait(c)
			}
			inc := waitSettled(t, c, st, id, func(inc *types.Incident) bool { return inc.State.Halted() || inc.State == types.StateVerifying })
			entries := trail(t, st, id)
			if tc.what == "" {
				if inc.Successor.Outcome != types.SuccessorReplaced || inc.State.Halted() {
					t.Fatalf("state = %s, successor %+v; want it replaced%s", inc.State, inc.Successor, dump(entries))
				}
				return
			}
			wantHandedOver(t, inc, entries, computeEngineHandover(tc, id))
			if _, released, _, _, _ := sp.counts(); released != 0 {
				t.Fatalf("released=%d, want the successor kept", released)
			}
			printedSettlementReleasesTheNode(t, c, st, id)
		})
	}
}

// The same when the old node was deleted by someone else and the kept
// successor waits for the old machine.
func TestKeptSuccessorOnGKEDoesNotEndWhileTheOldMachineRemains(t *testing.T) {
	for _, tc := range computeEngineMachines {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			c, st, sp, _, id := successorReadyAtReplace(t)
			inc := mustIncident(t, st, id)
			inc.CloudIdentity.ProviderID = "gce://project/zone/i-n1"
			if err := st.UpdateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			c.platform = &readablePlatform{foundGonePlatform: &foundGonePlatform{successorPlatform: sp}, state: tc.state, err: tc.err}
			sp.mu.Lock()
			sp.gce = true
			sp.observe = func() (addfirst.Observation, error) { return addfirst.Settled, nil }
			sp.mu.Unlock()
			sp.removeOutside("n1", false)
			// The log's text avoids Compute Engine's word for a stopped machine.
			if err := c.checkOldInstance(ctx, inc); (err == nil) != (tc.what == "") || err != nil && strings.Contains(err.Error(), "terminated") {
				t.Fatalf("checkOldInstance = %v", err)
			}
			c.resolveIncidentsOnVanishedNodes(ctx)
			confirmNodeGoneAfter(t, 0)
			c.sweepSuccessors(ctx)
			if tc.waits {
				if inc := mustIncident(t, st, id); inc.State != types.StateAwaitingApproval || !inc.Successor.Open() {
					t.Fatalf("state = %s, successor %+v; want the incident waiting%s", inc.State, inc.Successor, dump(trail(t, st, id)))
				}
				overdueNow(t)
				c.sweepSuccessors(ctx)
			}
			inc, entries := mustIncident(t, st, id), trail(t, st, id)
			if tc.what == "" {
				if inc.State != types.StateSuperseded || inc.Successor.Outcome != types.SuccessorReplaced {
					t.Fatalf("state = %s, successor %+v; want it closed, its successor kept%s", inc.State, inc.Successor, dump(entries))
				}
				return
			}
			wantHandedOver(t, inc, entries, computeEngineHandover(tc, id))
			printedSettlementReleasesTheNode(t, c, st, id)
		})
	}
}

// A cancelled add-first replacement on GKE whose old machine left the pool
// says that the machine was deleted only when Compute Engine no longer finds
// it. The machine is read once: a person gets the incident either way. The new
// machine is called a node only by its recorded name.
func TestReleaseOnGKESaysWhatComputeEngineShowsOfTheOldMachine(t *testing.T) {
	for _, tc := range computeEngineMachines {
		for _, node := range []string{successorNodeName, ""} {
			t.Run(tc.name+"/new node "+node, func(t *testing.T) {
				sp := newSuccessorPlatform()
				sp.gce = true
				sp.releaseErr = fmt.Errorf("%w: %w", cloud.ErrNeedsOperator, addfirst.ErrOldInstanceGone)
				c, st, _ := successorFixture(t, recoverymode.Automatic, sp, "")
				p := &readablePlatform{foundGonePlatform: &foundGonePlatform{successorPlatform: sp}, state: tc.state, err: tc.err}
				c.platform = p
				id := openOn(t, c, "n1")
				inc := mustIncident(t, st, id)
				inc.CloudIdentity = &cloud.NodeIdentity{ProviderID: "gce://project/zone/i-n1"}
				rec := &types.SuccessorRecord{Successor: cloud.Successor{Operation: successorOperation(inc), Instance: "i-old", Pool: "train",
					Phase: cloud.SuccessorRequested, RequestedAt: time.Now()}, Node: node}
				if err := c.saveSuccessor(t.Context(), inc, rec, "successor-requested", "fixture"); err != nil {
					t.Fatal(err)
				}
				if err := c.releaseSuccessor(t.Context(), inc, "cancelled"); err != nil {
					t.Fatal(err)
				}
				got, entries := mustIncident(t, st, id), trail(t, st, id)
				want := computeEngineHandover(tc, id)
				if tc.what == "" {
					want = "The replacement failed after the old machine of node n1 was deleted. The new node n9 was kept, and pool train has the planned number of nodes. Check that the new node is Ready, then run " + settlementCommand(id)
				}
				if node == "" {
					want = strings.Replace(want, "The new node n9 was kept", "The new machine was kept", 1)
				}
				wantHandedOver(t, got, entries, want)
				if _, released, _, _, _ := sp.counts(); released != 0 || p.reads != 1 {
					t.Fatalf("released=%d after %d reads, want the successor kept after one", released, p.reads)
				}
			})
		}
	}
}

// A cancelled replacement on GKE whose pool does not show the successor in the
// old machine's place reads nothing and does not say what became of that
// machine.
func TestReleaseOnGKEWithoutTheOldMachinesEndReadsNothing(t *testing.T) {
	sp := newSuccessorPlatform()
	sp.gce = true
	sp.releaseErr = cloud.ErrNeedsOperator
	c, st, _ := successorFixture(t, recoverymode.Automatic, sp, "")
	p := &readablePlatform{foundGonePlatform: &foundGonePlatform{successorPlatform: sp}, state: addfirst.Terminated}
	c.platform = p
	id := openOn(t, c, "n1")
	inc := mustIncident(t, st, id)
	inc.CloudIdentity = &cloud.NodeIdentity{ProviderID: "gce://project/zone/i-n1"}
	rec := &types.SuccessorRecord{Successor: cloud.Successor{Operation: successorOperation(inc), Instance: "i-old", Pool: "train",
		Phase: cloud.SuccessorRequested, RequestedAt: time.Now()}, Node: successorNodeName}
	if err := c.saveSuccessor(t.Context(), inc, rec, "successor-requested", "fixture"); err != nil {
		t.Fatal(err)
	}
	if err := c.releaseSuccessor(t.Context(), inc, "cancelled"); err != nil {
		t.Fatal(err)
	}
	got := mustIncident(t, st, id)
	if got.Successor.Outcome != types.SuccessorHandedOver || got.Successor.Reason == "" || strings.Contains(got.Successor.Reason, "deleted") || p.reads != 0 {
		t.Fatalf("successor %+v after %d reads; want it handed over without a read or a word on a deleted machine", got.Successor, p.reads)
	}
}

// removeFirstLeft is a remove-first plan at deleting or resizing whose
// machine left the pool, which Compute Engine shows as state.
func removeFirstLeft(t *testing.T, phase cloud.RemoveFirstPhase, m oldMachine) (*plannedPlatform, *Controller, func() *types.Incident, func() string) {
	t.Helper()
	p, c, st, id := resizeNext(t)
	inc := mustIncident(t, st, id)
	inc.RemoveFirst.Phase = phase
	if err := st.UpdateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
	if m.what != "" {
		p.set(func(p *plannedPlatform) { p.left = &removefirst.InstanceNotDeleted{State: m.state, Cause: m.err} })
	}
	return p, c, func() *types.Incident { return mustIncident(t, st, id) }, func() string { return dump(trail(t, st, id)) }
}

// A remove-first replacement on a fixed-size GKE pool whose machine left the
// pool without being deleted does not set the size back, and ends restored
// only once Compute Engine no longer finds the machine.
func TestRemoveFirstOnGKEDoesNotEndWhileTheOldMachineRemains(t *testing.T) {
	for _, phase := range []cloud.RemoveFirstPhase{cloud.RemoveFirstDeleting, cloud.RemoveFirstResizing} {
		for _, tc := range computeEngineMachines {
			t.Run(fmt.Sprintf("%s/%s", phase, tc.name), func(t *testing.T) {
				p, c, incident, audit := removeFirstLeft(t, phase, tc)
				ctx := t.Context()
				for range 4 {
					c.sweepRemoveFirst(ctx)
				}
				inc := incident()
				if tc.what == "" {
					if _, resizes := p.calls(inc.RemoveFirst.Operation); inc.RemoveFirst.Outcome != types.RemoveFirstRestored || resizes != 1 {
						t.Fatalf("plan %+v after %d resizes; want it restored%s", inc.RemoveFirst, resizes, audit())
					}
					return
				}
				if tc.waits {
					if inc.RemoveFirst.Outcome != "" || inc.RemoveFirst.Phase != phase || inc.State.Halted() {
						t.Fatalf("state = %s, plan %+v; want it read again%s", inc.State, inc.RemoveFirst, audit())
					}
					overdueNow(t)
					c.sweepRemoveFirst(ctx)
					inc = incident()
				}
				want := "Pool gpu no longer lists the old machine of node n1, " + tc.what
				if phase == cloud.RemoveFirstDeleting {
					want += " KubeNeuron did not set the size of the pool back."
				}
				want += " Find the old machine with your cloud provider, and delete it if nothing needs it." +
					" Check the size of the pool; if it is one node short, set it back to 4 nodes. Then run " + settlementCommand(inc.ID)
				if inc.State != types.StateNeedsHuman || inc.RemoveFirst.Outcome != types.RemoveFirstNeedsOperator || inc.RemoveFirst.Reason != want || !inc.RemoveFirst.OwnReason {
					t.Fatalf("state = %s, plan %+v; want it with a person, saying %q%s", inc.State, inc.RemoveFirst, want, audit())
				}
				for _, secret := range []string{"i-0secret", "111122223333", "UnauthorizedOperation"} {
					if strings.Contains(inc.RemoveFirst.Reason+audit(), secret) {
						t.Fatalf("the cloud's answer %q is in the incident%s", secret, audit())
					}
				}
				if deletes, resizes := p.calls(inc.RemoveFirst.Operation); deletes != 0 || resizes != 0 {
					t.Fatalf("deletes=%d resizes=%d, want nothing sent", deletes, resizes)
				}
			})
		}
	}
}

// A machine that was being deleted, or could not be read, and is then deleted
// has the pool set back without an operator.
func TestRemoveFirstOnGKEGoesOnOnceTheMachineIsDeleted(t *testing.T) {
	for _, tc := range computeEngineMachines {
		if !tc.waits {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			p, c, incident, audit := removeFirstLeft(t, cloud.RemoveFirstDeleting, tc)
			c.sweepRemoveFirst(t.Context())
			p.set(func(p *plannedPlatform) { p.left = nil })
			for range 4 {
				c.sweepRemoveFirst(t.Context())
			}
			inc := incident()
			if _, resizes := p.calls(inc.RemoveFirst.Operation); inc.RemoveFirst.Outcome != types.RemoveFirstRestored || resizes != 1 {
				t.Fatalf("plan %+v after %d resizes; want it restored%s", inc.RemoveFirst, resizes, audit())
			}
		})
	}
}

// Without the size of the pool the hand-over does not name a number.
func TestRemoveFirstOnGKEHandoverWithoutThePoolSize(t *testing.T) {
	p, c, incident, audit := removeFirstLeft(t, cloud.RemoveFirstDeleting, computeEngineMachines[2])
	inc := incident()
	delete(inc.RemoveFirst.State, "size")
	if err := c.store.UpdateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
	p.set(func(p *plannedPlatform) { p.sizeErr = errors.New("unreadable") })
	c.sweepRemoveFirst(t.Context())
	if got := incident().RemoveFirst.Reason; !strings.Contains(got, "if it is one node short, set it back to its size before the replacement. Then run") {
		t.Fatalf("reason %q%s", got, audit())
	}
}

// The replace step itself does not end as done either: it fails with the
// hand-over, or, while the machine is read again, stays open.
func TestRemoveFirstStepOnGKEDoesNotEndWhileTheOldMachineRemains(t *testing.T) {
	for _, tc := range computeEngineMachines {
		t.Run(tc.name, func(t *testing.T) {
			p := newPlannedPlatform()
			if tc.what != "" {
				p.left = &removefirst.InstanceNotDeleted{State: tc.state, Cause: tc.err}
			}
			c, st := plannedFixture(t, p)
			id := openOn(t, c, "n1")
			if tc.waits {
				waitSettled(t, c, st, id, planPhase(cloud.RemoveFirstDeleting))
				passes(c, 5)
				inc := mustIncident(t, st, id)
				if !inc.RemoveFirst.Open() || inc.State.Halted() {
					t.Fatalf("state = %s, plan %+v; want it read again%s", inc.State, inc.RemoveFirst, dump(trail(t, st, id)))
				}
				// Deleted meanwhile: the same step goes on.
				p.set(func(p *plannedPlatform) { p.left = nil })
			}
			inc := waitSettled(t, c, st, id, planEnded)
			_, resizes := p.calls(inc.RemoveFirst.Operation)
			if tc.what == "" || tc.waits {
				if inc.RemoveFirst.Outcome != types.RemoveFirstRestored || resizes != 1 {
					t.Fatalf("plan %+v after %d resizes; want it restored%s", inc.RemoveFirst, resizes, dump(trail(t, st, id)))
				}
				return
			}
			inc = waitSettled(t, c, st, id, func(inc *types.Incident) bool { return inc.State.Halted() })
			if inc.State != types.StateNeedsHuman || inc.RemoveFirst.Outcome != types.RemoveFirstNeedsOperator || resizes != 0 || !strings.Contains(inc.RemoveFirst.Reason, tc.what) {
				t.Fatalf("state = %s, plan %+v after %d resizes; want it with a person%s", inc.State, inc.RemoveFirst, resizes, dump(trail(t, st, id)))
			}
		})
	}
}
