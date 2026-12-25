// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const (
	gkePoolLabel = "cloud.google.com/gke-nodepool"

	firstNodeNotFound = "KubeNeuron found no Node n1. If it is still missing a minute from now, this incident ends: the node was removed outside KubeNeuron"
	// removedOutsideInPool ends an incident on n1 of pool train;
	// removedOutsideAwaitingApproval one whose step waited for approval.
	removedOutsideInPool           = "Node n1 no longer exists and KubeNeuron did not remove it; the cluster autoscaler, the cloud provider or a person may have. This incident ends without a recovery; KubeNeuron did not replace the node, so check that pool train has the capacity you need"
	removedOutsideAwaitingApproval = "Node n1 no longer exists and KubeNeuron did not remove it; the cluster autoscaler, the cloud provider or a person may have. This incident ends without a recovery, and its approval request no longer applies; KubeNeuron did not replace the node, so check that pool train has the capacity you need"
)

// confirmNodeGoneAfter sets how long after the recorded first read a read
// that finds no Node ends the incident, for the rest of the test.
func confirmNodeGoneAfter(t *testing.T, d time.Duration) {
	t.Helper()
	was := nodeGoneConfirmation
	nodeGoneConfirmation = d
	t.Cleanup(func() { nodeGoneConfirmation = was })
}

// inGKEPool labels n1's inventory row with its GKE node pool, train, as well
// as with the label the policies select it by.
func inGKEPool(t *testing.T, st *sqlite.Store) {
	t.Helper()
	if err := st.UpdateNodeLabels(context.Background(), "n1", "uid-n1", map[string]string{"pool": "train", gkePoolLabel: "train"}); err != nil {
		t.Fatal(err)
	}
}

// parkedAt reconciles id, approving the steps before step, until the
// incident waits for approval of step.
func parkedAt(t *testing.T, c *Controller, st *sqlite.Store, id, step string) *types.Incident {
	t.Helper()
	ctx := context.Background()
	decided := 0
	return waitSettled(t, c, st, id, func(inc *types.Incident) bool {
		if inc.State != types.StateAwaitingApproval || inc.ApprovalEpoch == decided {
			return false
		}
		request, err := st.GetApprovalRequest(ctx, id, inc.ApprovalEpoch)
		if err != nil {
			return false
		}
		if request.StepName == step {
			return true
		}
		if err := c.DecideApproval(ctx, id, "bob", "test", types.ApprovalApproved, inc.ApprovalEpoch, "ok", ""); err != nil {
			t.Fatal(err)
		}
		decided = inc.ApprovalEpoch
		return false
	})
}

// awaitingDrain is an approval-mode installation whose incident on n1, of
// pool train, waits for approval of its drain: the node is cordoned, and no
// cloud work started.
func awaitingDrain(t *testing.T) (*Controller, *sqlite.Store, *successorPlatform, *recordingNotifier, string) {
	t.Helper()
	p := newSuccessorPlatform()
	c, st, notifier := successorFixture(t, recoverymode.Approval, p, recoverymode.RemoveFirst)
	registerOldNode(t, st, 8, types.AcceleratorVendorNVIDIA)
	inGKEPool(t, st)
	id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
	parkedAt(t, c, st, id, "drain")
	return c, st, p, notifier, id
}

func countActions(entries []*types.AuditEntry, action string) int {
	n := 0
	for _, e := range entries {
		if e.Action == action {
			n++
		}
	}
	return n
}

func approvalRequests(r *recordingNotifier) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.approvals)
}

// An incident whose cloud step waits for approval loses its Node to someone
// else: the cluster autoscaler scales the cordoned node down, or a person
// deletes it, before KubeNeuron started any cloud work for it. The first
// live read that finds no Node is recorded and changes nothing, however often
// the janitor looks within the minute. A read a minute later that finds none
// ends the incident superseded: it names the pool to check and says the
// approval request no longer applies. The incident frees its remediation
// slot, notifies once, counts as superseded and neither as recovered nor as
// resolved, and leaves nothing in the cloud: a successor planned for the
// round ends as not created. A decision afterwards is refused, and the
// request's expiry leaves the incident as it is.
func TestIncidentAwaitingApprovalWhoseNodeSomeoneElseDeletedEnds(t *testing.T) {
	for _, tc := range []struct {
		name     string
		strategy recoverymode.Strategy
		step     string
		drained  int
	}{
		{"add-first, before the successor", recoverymode.AddFirst, "cordon", 0},
		{"remove-first, before the replacement", recoverymode.RemoveFirst, "replace", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			p := newSuccessorPlatform()
			c, st, notifier := successorFixture(t, recoverymode.Approval, p, tc.strategy)
			registerOldNode(t, st, 8, types.AcceleratorVendorNVIDIA)
			inGKEPool(t, st)
			c.flap = safety.NewFlapDetector(1, time.Hour)
			id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
			parked := parkedAt(t, c, st, id, tc.step)
			requests := approvalRequests(notifier)
			p.removeOutside("n1", false)

			c.resolveIncidentsOnVanishedNodes(ctx)
			c.resolveIncidentsOnVanishedNodes(ctx)
			inc, entries := mustIncident(t, st, id), trail(t, st, id)
			first := lastEntry(entries, nodeNotFoundAction)
			if inc.State != types.StateAwaitingApproval || countActions(entries, nodeNotFoundAction) != 1 || first.Result != firstNodeNotFound ||
				first.Params["pool"] != "train" || notifications(notifier, id, notify.EventResolved, "") != 0 {
				t.Fatalf("state = %s; want the incident waiting and the first read recorded once%s", inc.State, dump(entries))
			}

			confirmNodeGoneAfter(t, 0)
			c.resolveIncidentsOnVanishedNodes(ctx)
			inc, entries = mustIncident(t, st, id), trail(t, st, id)
			end := lastEntry(entries, nodeRemovedOutsideAction)
			if inc.State != types.StateSuperseded || end == nil || end.FromState != types.StateAwaitingApproval ||
				end.Result != removedOutsideAwaitingApproval || end.Params["pool"] != "train" || inc.RemediationSlotHeld {
				t.Fatalf("state = %s, slot held: %v; want SUPERSEDED with %q%s", inc.State, inc.RemediationSlotHeld, removedOutsideAwaitingApproval, dump(entries))
			}
			if n, all := notifications(notifier, id, notify.EventResolved, removedOutsideAwaitingApproval), notifications(notifier, id, notify.EventResolved, ""); n != 1 || all != 1 {
				t.Fatalf("%d closing notifications, %d saying %q; want one", all, n, removedOutsideAwaitingApproval)
			}
			if c.flap.RecordReopen(inc.Target, inc.Class) {
				t.Fatal("the end counted as a resolution, so the next fault on the name is taken as a recurrence")
			}
			report, err := c.RecoveryReport(ctx, time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			if report.Incidents != 1 || report.Superseded != 1 || report.Recovered != 0 {
				t.Fatalf("report: %d incidents, %d superseded, %d recovered; want 1, 1 and 0", report.Incidents, report.Superseded, report.Recovered)
			}

			if err := c.DecideApproval(ctx, id, "bob", "test", types.ApprovalApproved, parked.ApprovalEpoch, "ok", ""); err == nil {
				t.Fatal("a decision on the ended incident was recorded")
			}
			c.SetTimings(time.Millisecond, time.Millisecond)
			for range 5 {
				c.reconcile(ctx)
				c.sweepSuccessors(ctx)
				c.resolveIncidentsOnVanishedNodes(ctx)
				time.Sleep(2 * time.Millisecond)
			}
			inc, entries = mustIncident(t, st, id), trail(t, st, id)
			if inc.State != types.StateSuperseded || auditHas(entries, "approval-expired", "") || approvalRequests(notifier) != requests ||
				countActions(entries, nodeNotFoundAction) != 1 || notifications(notifier, id, notify.EventResolved, "") != 1 {
				t.Fatalf("state = %s, %d approval requests, want %d; want the ended incident left as it is%s", inc.State, approvalRequests(notifier), requests, dump(entries))
			}
			if s := inc.Successor; tc.strategy == recoverymode.AddFirst && (s == nil || s.Outcome != types.SuccessorNotCreated) {
				t.Fatalf("successor %+v, want the round's plan ended as not created", s)
			}
			if requested, released, replaced, removed, drained := p.counts(); requested != 0 || released != 0 || replaced != 0 || removed != 0 || drained != tc.drained {
				t.Fatalf("requests=%d releases=%d replacements=%d removals=%d drains=%d; want nothing asked of the cloud", requested, released, replaced, removed, drained)
			}
		})
	}
}

// A read that finds the Node again after one that found none is recorded,
// once however often the janitor finds it: the next read that finds none is
// a first one again, and only a read a minute after that ends the incident.
func TestNodeFoundAgainStartsTheConfirmationOver(t *testing.T) {
	ctx := context.Background()
	c, st, p, _, id := awaitingDrain(t)
	p.removeOutside("n1", false)
	c.resolveIncidentsOnVanishedNodes(ctx)
	p.removeOutside("n1", true)
	c.resolveIncidentsOnVanishedNodes(ctx)
	c.resolveIncidentsOnVanishedNodes(ctx)
	entries := trail(t, st, id)
	if found := lastEntry(entries, nodeFoundAction); countActions(entries, nodeFoundAction) != 1 || found.Result != "Node n1 exists again, so this incident continues" {
		t.Fatalf("want the Node found again recorded once%s", dump(entries))
	}

	confirmNodeGoneAfter(t, 0)
	p.removeOutside("n1", false)
	c.resolveIncidentsOnVanishedNodes(ctx)
	inc, entries := mustIncident(t, st, id), trail(t, st, id)
	if inc.State != types.StateAwaitingApproval || countActions(entries, nodeNotFoundAction) != 2 {
		t.Fatalf("state = %s; want the read after the Node was found again recorded as a first one%s", inc.State, dump(entries))
	}
	c.resolveIncidentsOnVanishedNodes(ctx)
	if inc := mustIncident(t, st, id); inc.State != types.StateSuperseded {
		t.Fatalf("state = %s, want SUPERSEDED%s", inc.State, dump(trail(t, st, id)))
	}
}

// A read that fails says nothing about the Node: it neither ends the
// incident nor starts the confirmation over.
func TestUnreadableNodeNeitherEndsNorResetsTheConfirmation(t *testing.T) {
	ctx := context.Background()
	c, st, p, _, id := awaitingDrain(t)
	p.removeOutside("n1", false)
	c.resolveIncidentsOnVanishedNodes(ctx)
	confirmNodeGoneAfter(t, 0)
	p.mu.Lock()
	p.presenceErr = errors.New("the API server timed out")
	p.mu.Unlock()
	c.resolveIncidentsOnVanishedNodes(ctx)
	inc, entries := mustIncident(t, st, id), trail(t, st, id)
	if inc.State != types.StateAwaitingApproval || countActions(entries, nodeNotFoundAction) != 1 || auditHas(entries, nodeFoundAction, "") {
		t.Fatalf("state = %s; want a failed read to change nothing%s", inc.State, dump(entries))
	}
	p.mu.Lock()
	p.presenceErr = nil
	p.mu.Unlock()
	c.resolveIncidentsOnVanishedNodes(ctx)
	inc, entries = mustIncident(t, st, id), trail(t, st, id)
	if inc.State != types.StateSuperseded || countActions(entries, nodeNotFoundAction) != 1 {
		t.Fatalf("state = %s; want SUPERSEDED on the recorded first read%s", inc.State, dump(entries))
	}
}

// The first read is recorded, so a controller restarted between the two
// reads ends the incident a minute after the recorded one, not a minute
// after its own start, and not at once.
func TestRestartBetweenTheTwoReadsKeepsTheFirst(t *testing.T) {
	ctx := context.Background()
	c, st, p, _, id := awaitingDrain(t)
	p.removeOutside("n1", false)
	c.resolveIncidentsOnVanishedNodes(ctx)

	r := restartWith(t, c, st, p)
	r.resolveIncidentsOnVanishedNodes(ctx)
	inc, entries := mustIncident(t, st, id), trail(t, st, id)
	if inc.State != types.StateAwaitingApproval || countActions(entries, nodeNotFoundAction) != 1 {
		t.Fatalf("state = %s; want the incident waiting within the minute of the recorded read%s", inc.State, dump(entries))
	}
	confirmNodeGoneAfter(t, 0)
	r.resolveIncidentsOnVanishedNodes(ctx)
	inc, entries = mustIncident(t, st, id), trail(t, st, id)
	if inc.State != types.StateSuperseded || countActions(entries, nodeNotFoundAction) != 1 {
		t.Fatalf("state = %s; want SUPERSEDED on the recorded first read%s", inc.State, dump(entries))
	}
	if n := notifications(r.notifier.(*recordingNotifier), id, notify.EventResolved, removedOutsideAwaitingApproval); n != 1 {
		t.Fatalf("%d closing notifications from the restarted controller, want one", n)
	}
}

// An incident a person took over, with no cloud work of its own, ends the
// same way once its Node is gone: here its drain was rejected.
func TestIncidentWithAPersonWhoseNodeSomeoneElseDeletedEnds(t *testing.T) {
	ctx := context.Background()
	c, st, p, notifier, id := awaitingDrain(t)
	inc := mustIncident(t, st, id)
	if err := c.DecideApproval(ctx, id, "bob", "test", types.ApprovalRejected, inc.ApprovalEpoch, "not now", ""); err != nil {
		t.Fatal(err)
	}
	if inc := waitSettled(t, c, st, id, func(inc *types.Incident) bool { return inc.State == types.StateNeedsHuman }); inc.RemediationSlotHeld {
		t.Fatal("the incident with a person holds its slot")
	}
	p.removeOutside("n1", false)
	c.resolveIncidentsOnVanishedNodes(ctx)
	confirmNodeGoneAfter(t, 0)
	c.resolveIncidentsOnVanishedNodes(ctx)
	inc, entries := mustIncident(t, st, id), trail(t, st, id)
	if end := lastEntry(entries, nodeRemovedOutsideAction); inc.State != types.StateSuperseded || end.FromState != types.StateNeedsHuman || end.Result != removedOutsideInPool {
		t.Fatalf("state = %s; want SUPERSEDED with %q%s", inc.State, removedOutsideInPool, dump(entries))
	}
	if n := notifications(notifier, id, notify.EventResolved, removedOutsideInPool); n != 1 {
		t.Fatalf("%d closing notifications, want one", n)
	}
}

// An incident whose own replacement failed went to a person; that its Node
// is gone afterwards may be its own doing, so the janitor leaves it there.
func TestIncidentWhoseOwnReplacementFailedIsLeftToAPerson(t *testing.T) {
	ctx := context.Background()
	p := newSuccessorPlatform()
	c, st, _ := successorFixture(t, recoverymode.Approval, p, recoverymode.RemoveFirst)
	registerOldNode(t, st, 8, types.AcceleratorVendorNVIDIA)
	p.mu.Lock()
	p.lostReply = errors.New("the connection was reset")
	p.mu.Unlock()
	id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
	inc := untilState(t, c, st, id, func(inc *types.Incident) bool { return inc.State.Halted() || inc.State == types.StateNeedsHuman })
	if inc.State != types.StateNeedsHuman || !p.machineRemoved("n1") {
		t.Fatalf("state = %s; want the failed replacement with a person%s", inc.State, dump(trail(t, st, id)))
	}
	confirmNodeGoneAfter(t, 0)
	c.resolveIncidentsOnVanishedNodes(ctx)
	c.resolveIncidentsOnVanishedNodes(ctx)
	inc, entries := mustIncident(t, st, id), trail(t, st, id)
	if inc.State != types.StateNeedsHuman || auditHas(entries, nodeNotFoundAction, "") || auditHas(entries, nodeRemovedOutsideAction, "") {
		t.Fatalf("state = %s; want the incident left with a person%s", inc.State, dump(entries))
	}
}

// A second incident on a node whose machine another incident replaced ends
// with that incident, not as removed outside KubeNeuron.
func TestFollowerOfAReplacedMachineIsLeftToItsOwner(t *testing.T) {
	ctx := context.Background()
	c, st, p, notifier, owner, follower := replaceUnderFollower(t, recoverymode.RemoveFirst, "", false, false)
	confirmNodeGoneAfter(t, 0)
	c.resolveIncidentsOnVanishedNodes(ctx)
	c.resolveIncidentsOnVanishedNodes(ctx)
	if inc, entries := mustIncident(t, st, follower.ID), trail(t, st, follower.ID); inc.State.Halted() || auditHas(entries, nodeNotFoundAction, "") {
		t.Fatalf("follower state = %s; want it left to its owner%s", inc.State, dump(entries))
	}
	verifyOwnerReplacement(t, c, st, owner, poolNodeName)
	askProviderAgain(c, follower.ID)
	inc := untilState(t, c, st, follower.ID, func(inc *types.Incident) bool { return inc.State.Halted() })
	checkSuperseded(t, c, st, p, notifier, owner, inc, poolNodeName)
}

// Two incidents whose Nodes someone else deleted hold the two remediation
// slots while they wait for approval; a third waits for a slot. Once both
// end, the third starts.
func TestIncidentsWhoseNodesSomeoneElseDeletedFreeTheirSlots(t *testing.T) {
	ctx := context.Background()
	p := newSuccessorPlatform()
	c, st, _ := successorFixture(t, recoverymode.Approval, p, recoverymode.RemoveFirst)
	c.gate.ApplyLimits(safety.Limits{MaxConcurrentRemediations: 2, MaxConcurrentReboots: 8})
	ended := []string{openOn(t, c, "n1"), openOn(t, c, "n2")}
	for _, id := range ended {
		parkedAt(t, c, st, id, "drain")
	}
	third := openOn(t, c, "n3")
	if inc := step(t, c, st, third, 10); inc.State == types.StateAwaitingApproval || p.cordonedNode("n3") {
		t.Fatalf("third state = %s; want it waiting for a slot%s", inc.State, dump(trail(t, st, third)))
	}
	p.removeOutside("n1", false)
	p.removeOutside("n2", false)
	c.resolveIncidentsOnVanishedNodes(ctx)
	confirmNodeGoneAfter(t, 0)
	c.resolveIncidentsOnVanishedNodes(ctx)
	for _, id := range ended {
		if inc := mustIncident(t, st, id); inc.State != types.StateSuperseded {
			t.Fatalf("%s state = %s, want SUPERSEDED%s", id, inc.State, dump(trail(t, st, id)))
		}
	}
	parkedAt(t, c, st, third, "drain")
	if !p.cordonedNode("n3") {
		t.Fatal("the third remediation did not start")
	}
}

// Cloud work of an incident's own may have removed its machine or may still
// act on it; a successor planned for an approval round, a successor that
// ended without one, and a step held before it started are none.
func TestOwnCloudOperation(t *testing.T) {
	requested := cloud.Successor{Operation: "op-1", Phase: cloud.SuccessorRequested, RequestedAt: time.Now()}
	planned := cloud.Successor{Operation: "op-1", Phase: cloud.SuccessorPlanned}
	for _, tc := range []struct {
		name  string
		inc   types.Incident
		trail []*types.AuditEntry
		own   bool
	}{
		{"nothing", types.Incident{}, nil, false},
		{"remove-first record", types.Incident{RemoveFirst: &types.RemoveFirstRecord{}}, nil, true},
		{"planned successor", types.Incident{Successor: &types.SuccessorRecord{Successor: planned}}, nil, false},
		{"requested successor", types.Incident{Successor: &types.SuccessorRecord{Successor: requested}}, nil, true},
		{"successor not created", types.Incident{Successor: &types.SuccessorRecord{Successor: requested, Outcome: types.SuccessorNotCreated}}, nil, false},
		{"successor released", types.Incident{Successor: &types.SuccessorRecord{Successor: requested, Outcome: types.SuccessorReleased}}, nil, false},
		{"successor denied capacity", types.Incident{Successor: &types.SuccessorRecord{Successor: requested, Outcome: types.SuccessorCapacityDenied}}, nil, false},
		{"successor handed over", types.Incident{Successor: &types.SuccessorRecord{Successor: requested, Outcome: types.SuccessorHandedOver}}, nil, true},
		{"replacement started", types.Incident{}, []*types.AuditEntry{stepRow(&types.AuditEntry{Result: auditStepStartResult("platform.replace_node")})}, true},
		{"recycle of unknown outcome", types.Incident{}, []*types.AuditEntry{stepRow(&types.AuditEntry{Result: auditStepOutcomeResult("platform.recycle_node", false, false)})}, true},
		{"simulated replacement", types.Incident{}, []*types.AuditEntry{stepRow(&types.AuditEntry{Result: auditStepStartResult("platform.replace_node"), DryRun: true})}, false},
		{"drain started", types.Incident{}, []*types.AuditEntry{stepRow(&types.AuditEntry{Result: auditStepStartResult("platform.drain")})}, false},
		{"replacement held", types.Incident{}, []*types.AuditEntry{{Action: "provider-recovery-unavailable", Result: "live node identity unavailable"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if own := ownCloudOperation(&tc.inc, tc.trail); own != tc.own {
				t.Fatalf("own = %v, want %v", own, tc.own)
			}
		})
	}
}

// The pool named is the one the inventory last recorded for the Node the
// incident opened on, under each cloud's pool label; a row a later Node of
// the name took over names none.
func TestLastKnownPoolIsOfTheNodeTheIncidentOpenedOn(t *testing.T) {
	ctx := context.Background()
	c, st, _ := successorFixture(t, recoverymode.Approval, newSuccessorPlatform(), recoverymode.RemoveFirst)
	registerOldNode(t, st, 8, types.AcceleratorVendorNVIDIA)
	inc := &types.Incident{Target: types.Target{Node: "n1"}, CloudIdentity: &cloud.NodeIdentity{Node: "n1", NodeUID: "uid-n1"}}
	for _, l := range poolLabels {
		if err := st.UpdateNodeLabels(ctx, "n1", "uid-n1", map[string]string{"pool": "other", l.label: "train"}); err != nil {
			t.Fatal(err)
		}
		if pool := c.lastKnownPool(ctx, inc); pool != "train" {
			t.Fatalf("%s: pool = %q, want train", l.cloud, pool)
		}
	}
	registerAgentAs(t, st, "n1", "uid-n1-new")
	if err := st.UpdateNodeLabels(ctx, "n1", "uid-n1-new", map[string]string{gkePoolLabel: "infer"}); err != nil {
		t.Fatal(err)
	}
	if pool := c.lastKnownPool(ctx, inc); pool != "" {
		t.Fatalf("pool = %q, the pool of a later Node of the name; want none", pool)
	}
}

// An add-first successor not ready within the timeout is kept when the node
// it was to replace is gone: the cluster autoscaler or a person deleted it
// while the successor came up, and removing the successor would leave the
// pool a node short. The incident goes to a person once, with a handover
// that names the successor, and the janitor leaves it there: the successor
// is its own cloud work.
func TestAddFirstTimeoutKeepsTheSuccessorOfANodeSomeoneElseDeleted(t *testing.T) {
	ctx := context.Background()
	p := newSuccessorPlatform()
	p.nodeReady = false // never ready
	c, st, notifier := successorFixtureTimeout(t, recoverymode.Automatic, p, "", 200*time.Millisecond)
	id := openOn(t, c, "n1")
	waitSettled(t, c, st, id, func(inc *types.Incident) bool {
		return inc.Successor != nil && inc.Successor.Phase == cloud.SuccessorCreated
	})
	p.removeOutside("n1", false)
	inc := waitSettled(t, c, st, id, func(inc *types.Incident) bool { return inc.State == types.StateNeedsHuman && !c.isInFlight(id) })
	const want = "no replacement was ready within 200ms; the node it was to replace is gone, so the successor is kept"
	if _, released, replaced, plain, drained := p.counts(); released != 0 || replaced+plain+drained != 0 || p.cordonedNode(successorNodeName) ||
		inc.Successor.Outcome != types.SuccessorHandedOver || inc.Successor.Reason != want {
		t.Fatalf("released=%d, successor %+v; want the successor kept with %q%s", released, inc.Successor, want, dump(trail(t, st, id)))
	}
	handover := "Node n1 was deleted from the cluster, not by KubeNeuron, while KubeNeuron was adding its replacement to pool train. The new node n9 was not ready within 200ms. " +
		"KubeNeuron kept it, because removing it could leave the pool a node short; it is a running machine that your cloud bills. " +
		"Check node n9 and whether pool train needs it, and remove the node if it does not. Then run " + settlementCommand(id)
	if n, all := notifications(notifier, id, notify.EventNeedsHuman, handover), notifications(notifier, id, notify.EventNeedsHuman, ""); n != 1 || all != 1 {
		t.Fatalf("%d handovers that name the successor of %d, want one: %q%s", n, all, handover, dump(trail(t, st, id)))
	}
	confirmNodeGoneAfter(t, 0)
	c.resolveIncidentsOnVanishedNodes(ctx)
	c.resolveIncidentsOnVanishedNodes(ctx)
	if inc := mustIncident(t, st, id); inc.State != types.StateNeedsHuman {
		t.Fatalf("state = %s, want the incident left with a person%s", inc.State, dump(trail(t, st, id)))
	}
}

// The handover of a kept late successor names what is known of it: its
// node once registered, its machine once created, or else the request. It
// never carries the providerID, which can name the cloud account.
func TestLateSuccessorKeptHandoverNamesTheSuccessor(t *testing.T) {
	const scaleSet = "azure:///subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/aks-train-1-vmss/virtualMachines/3"
	for _, tc := range []struct {
		name       string
		successor  types.SuccessorRecord
		what, then string
	}{
		{"registered", types.SuccessorRecord{Successor: cloud.Successor{Pool: "train", ProviderID: "aws:///zone/i-n9"}, Node: "n9"},
			"The new node n9 was not ready within 20m0s. KubeNeuron kept it, because removing it could leave the pool a node short; it is a running machine that your cloud bills.",
			"Check node n9 and whether pool train needs it, and remove the node if it does not. Then run"},
		{"created", types.SuccessorRecord{Successor: cloud.Successor{Pool: "train", ProviderID: "aws:///zone/i-n9"}},
			"The new machine i-n9 did not join the cluster as a node within 20m0s. KubeNeuron kept it, because removing it could leave the pool a node short; it is a running machine that your cloud bills.",
			"Check machine i-n9 in pool train and whether the pool needs it, and remove the machine if it does not. Then run"},
		{"created in a scale set", types.SuccessorRecord{Successor: cloud.Successor{Pool: "train", ProviderID: scaleSet}},
			"The new machine aks-train-1-vmss_3 did not join the cluster as a node within 20m0s. KubeNeuron kept it, because removing it could leave the pool a node short; it is a running machine that your cloud bills.",
			"Check machine aks-train-1-vmss_3 in pool train and whether the pool needs it, and remove the machine if it does not. Then run"},
		{"created without a name", types.SuccessorRecord{Successor: cloud.Successor{Pool: "train", ProviderID: "aws:///zone/"}},
			"A new machine in pool train did not join the cluster as a node within 20m0s. KubeNeuron kept it, because removing it could leave the pool a node short; it is a running machine that your cloud bills.",
			"Check the machines of pool train and whether the pool needs the new one, and remove the new machine if it does not. Then run"},
		{"requested", types.SuccessorRecord{Successor: cloud.Successor{Pool: "train"}},
			"Pool train had not created the new machine within 20m0s. KubeNeuron did not take back its request, because that could leave the pool a node short; a machine the pool creates for it is billed by your cloud.",
			"Check the machines and the size of pool train, and remove the extra machine if the pool does not need it. Then run"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inc := &types.Incident{ID: "inc-1", Target: types.Target{Node: "n1"}, Successor: &tc.successor}
			h := lateSuccessorKeptHandover(inc, 20*time.Minute)
			const gone = "Node n1 was deleted from the cluster, not by KubeNeuron, while KubeNeuron was adding its replacement to pool train. "
			if h.What != gone+tc.what || h.Check != tc.then || h.Command != settlementCommand("inc-1") {
				t.Fatalf("handover %+v, want %q, %q", h, gone+tc.what, tc.then)
			}
			if err := h.validate("inc-1"); err != nil {
				t.Fatal(err)
			}
			if id := tc.successor.ProviderID; id != "" && strings.Contains(h.message(), id) {
				t.Fatalf("handover %q carries the providerID", h.message())
			}
		})
	}
}

func TestMachineNameIsTheShortNameOfAProviderID(t *testing.T) {
	for providerID, want := range map[string]string{
		"aws:///zone/i-n9":                     "i-n9",
		"gce://project/zone/gke-train-pool-n9": "gke-train-pool-n9",
		"azure:///subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/aks-train-1-vmss/virtualMachines/3": "aks-train-1-vmss_3",
		"azure:///subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachines/train-vm-n9":                                "train-vm-n9",
		"kind://docker/kind/kind-worker": "kind-worker",
		"aws:///zone/":                   "",
		"":                               "",
	} {
		if got := machineName(providerID); got != want {
			t.Errorf("machineName(%q) = %q, want %q", providerID, got, want)
		}
	}
}

// While whether the node is still there cannot be read, a successor not
// ready within the timeout is not removed. Once the node is read, and it is
// there, the successor is removed as before.
func TestAddFirstTimeoutRemovesNothingWhileTheNodeCannotBeRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newSuccessorPlatform()
		p.nodeReady = false // never ready
		c, st, _ := successorFixtureTimeout(t, recoverymode.Automatic, p, "", 50*time.Millisecond)
		id := openOn(t, c, "n1")
		waitSettled(t, c, st, id, func(inc *types.Incident) bool {
			return inc.Successor != nil && inc.Successor.Phase == cloud.SuccessorCreated
		})
		p.mu.Lock()
		p.presenceErr = errors.New("the API server timed out")
		p.mu.Unlock()
		waitSettled(t, c, st, id, func(*types.Incident) bool {
			p.mu.Lock()
			defer p.mu.Unlock()
			return p.failedPresenceReads >= 3
		})
		if mustIncident(t, st, id).Successor.CleanupFailedAt == nil || retryRecords(trail(t, st, id)) != 1 {
			t.Errorf("want one saved cleanup start while the original node cannot be read%s", dump(trail(t, st, id)))
		}
		if _, released, _, _, _ := p.counts(); released != 0 || !mustIncident(t, st, id).Successor.Open() {
			t.Fatalf("released=%d; want nothing removed while the node cannot be read%s", released, dump(trail(t, st, id)))
		}
		p.mu.Lock()
		p.presenceErr = nil
		p.mu.Unlock()
		inc := waitSettled(t, c, st, id, func(inc *types.Incident) bool { return !inc.Successor.Open() })
		if _, released, _, _, _ := p.counts(); released != 1 || inc.Successor.Outcome != types.SuccessorReleased {
			t.Fatalf("released=%d outcome=%s, want the idle successor removed%s", released, inc.Successor.Outcome, dump(trail(t, st, id)))
		}
	})
}

func TestAddFirstTimeoutHandsOverOnPersistentNodeReadFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		overdueNow(t)
		p := newSuccessorPlatform()
		p.nodeReady = false
		c, st, n := successorFixtureTimeout(t, recoverymode.Automatic, p, "", 50*time.Millisecond)
		id := openOn(t, c, "n1")
		waitSettled(t, c, st, id, func(inc *types.Incident) bool {
			return inc.Successor != nil && inc.Successor.Phase == cloud.SuccessorCreated
		})
		p.mu.Lock()
		p.presenceErr = errors.New("the API server timed out")
		p.mu.Unlock()
		// Bound the simulated wait if the read is retried forever.
		time.AfterFunc(time.Second, func() {
			p.mu.Lock()
			p.presenceErr = nil
			p.mu.Unlock()
		})
		inc := waitSettled(t, c, st, id, func(inc *types.Incident) bool { return !inc.Successor.Open() && !c.isInFlight(id) })
		entries := trail(t, st, id)
		notices := 0
		for _, k := range n.kinds() {
			if k == notify.EventNeedsHuman {
				notices++
			}
		}
		if _, released, _, _, _ := p.counts(); released != 0 || inc.State != types.StateNeedsHuman ||
			inc.Successor.Outcome != types.SuccessorHandedOver || retryRecords(entries) != 1 || notices != 1 || !n.hasMessage(inc.Successor.Reason) {
			t.Fatalf("released=%d, state=%s, outcome=%s, notices=%+v%s", released, inc.State, inc.Successor.Outcome, n.kinds(), dump(entries))
		}
	})
}

// The sweep of an ended incident's successor keeps it the same way while the
// node it was to replace is gone, and removes nothing while the node cannot
// be read.
func TestSweepKeepsTheSuccessorOfANodeThatIsGone(t *testing.T) {
	ctx := context.Background()
	p := newSuccessorPlatform()
	c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
	now := time.Now()
	inc := &types.Incident{ID: "ended", Target: types.Target{Node: "n1"}, Class: types.ClassFellOffBus, State: types.StateResolved,
		Playbook: "cloud-replace", OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
		CloudIdentity: &cloud.NodeIdentity{Node: "n1", NodeUID: "uid-n1", InstanceID: "i-n1", ProviderID: "aws:///zone/i-n1"},
		Successor: &types.SuccessorRecord{Successor: cloud.Successor{Operation: "op-1", Instance: "i-n1", Pool: "train",
			Phase: cloud.SuccessorRequested, RequestedAt: now}}}
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	p.removeOutside("n1", false)
	p.mu.Lock()
	p.presenceErr = errors.New("the API server timed out")
	p.mu.Unlock()
	c.sweepSuccessors(ctx)
	if got := mustIncident(t, st, inc.ID); !got.Successor.Open() {
		t.Fatalf("successor %+v, want it open while the node cannot be read", got.Successor)
	}
	p.mu.Lock()
	p.presenceErr = nil
	p.mu.Unlock()
	c.sweepSuccessors(ctx)
	got := mustIncident(t, st, inc.ID)
	const want = "the incident ended RESOLVED before the replacement finished; the node it was to replace is gone, so the successor is kept"
	if _, released, _, _, _ := p.counts(); released != 0 || got.Successor.Outcome != types.SuccessorHandedOver || got.Successor.Reason != want {
		t.Fatalf("released=%d, successor %+v; want it kept with %q", released, got.Successor, want)
	}
}

const (
	// registeredAgain ends an incident on n1 whose Node was registered again;
	// registeredAgainAwaitingApproval one whose step waited for approval.
	registeredAgain                 = "Node n1 was deleted and registered again as a new Node object; KubeNeuron did not remove it. This incident ends without a recovery. If the fault is reported again, a new incident opens for the new Node"
	registeredAgainAwaitingApproval = "Node n1 was deleted and registered again as a new Node object; KubeNeuron did not remove it. This incident ends without a recovery, and its approval request no longer applies. If the fault is reported again, a new incident opens for the new Node"
)

// An incident pinned to its Node ends at once when the Node is deleted and
// registered again, as the kubelet registers after kubectl delete node:
// the walk finds another object under the name, nothing of the incident's
// own started in the cloud, and no other incident replaced the machine. It
// says so, frees its slot and notifies once; it ends neither as recovered
// nor as a resolution the next fault on the name would count as a
// recurrence. The next signal opens a new incident on the new Node, which
// runs as any other.
func TestIncidentWhoseNodeWasRegisteredAgainEnds(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode recoverymode.Mode
		want string
	}{
		{"approval", recoverymode.Approval, registeredAgainAwaitingApproval},
		{"automatic", recoverymode.Automatic, registeredAgain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			p := newSuccessorPlatform()
			if tc.mode == recoverymode.Automatic {
				p.ineligible = "the cloud's own repair is on for the pool"
			}
			c, st, notifier := successorFixture(t, tc.mode, p, recoverymode.RemoveFirst)
			registerOldNode(t, st, 8, types.AcceleratorVendorNVIDIA)
			c.flap = safety.NewFlapDetector(1, time.Hour)
			id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
			var parked *types.Incident
			if tc.mode == recoverymode.Approval {
				parked = parkedAt(t, c, st, id, "drain")
			} else {
				parked = waitSettled(t, c, st, id, func(inc *types.Incident) bool {
					return inc.State == types.StateEvaluating && auditHas(trail(t, st, id), "provider-recovery-unavailable", "")
				})
			}
			if parked.CloudIdentity == nil || parked.CloudIdentity.NodeUID != "uid-n1" {
				t.Fatalf("pin %+v, want the Node the incident opened on", parked.CloudIdentity)
			}

			p.registerAgain("n1")
			askProviderAgain(c, id)
			c.reconcile(ctx)
			inc, entries := mustIncident(t, st, id), trail(t, st, id)
			end := lastEntry(entries, nodeRecreatedOutsideAction)
			if inc.State != types.StateSuperseded || end == nil || end.FromState != parked.State || end.Result != tc.want ||
				inc.RemediationSlotHeld || auditHas(entries, "cloud-target-changed", "") {
				t.Fatalf("state = %s, slot held: %v; want SUPERSEDED with %q%s", inc.State, inc.RemediationSlotHeld, tc.want, dump(entries))
			}
			if n, all := notifications(notifier, id, notify.EventResolved, tc.want), notifications(notifier, id, notify.EventResolved, ""); n != 1 || all != 1 {
				t.Fatalf("%d closing notifications, %d saying %q; want one", all, n, tc.want)
			}
			report, err := c.RecoveryReport(ctx, time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			if report.Superseded != 1 || report.Recovered != 0 {
				t.Fatalf("report: %d superseded, %d recovered; want 1 and 0", report.Superseded, report.Recovered)
			}
			if tc.mode == recoverymode.Approval {
				if err := c.DecideApproval(ctx, id, "bob", "test", types.ApprovalApproved, parked.ApprovalEpoch, "ok", ""); err == nil {
					t.Fatal("a decision on the ended incident was recorded")
				}
			}

			next := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
			if next == id || mustIncident(t, st, id).SignalSeen != inc.SignalSeen {
				t.Fatalf("the signal joined the ended incident %s", id)
			}
			if pin := mustIncident(t, st, next).CloudIdentity; pin == nil || pin.NodeUID != againUID("n1") {
				t.Fatalf("new incident pinned to %+v, want the new Node", pin)
			}
			if tc.mode == recoverymode.Approval {
				parkedAt(t, c, st, next, "drain")
			} else {
				step(t, c, st, next, 5)
			}
			if got, entries := mustIncident(t, st, next), trail(t, st, next); got.State.Halted() || auditHas(entries, nodeRecreatedOutsideAction, "") {
				t.Fatalf("new incident state = %s; want it worked on as any other%s", got.State, dump(entries))
			}
		})
	}
}

// An incident opened before its cloud instance could be matched names its
// Node by the UID the inventory had when it opened. That can be the UID of
// a Node deleted before then, whose agent has not registered from the new
// Node yet, so the new Node may be the one the fault was seen on: the
// incident ends only when the Node it finds was created after it opened, and
// waits for a person otherwise.
func TestIncidentWithoutAPinEndsOnlyForANodeRegisteredAfterItOpened(t *testing.T) {
	for _, tc := range []struct {
		name   string
		before bool
	}{
		{"registered again after the incident opened", false},
		{"registered again before, the inventory still names the earlier Node", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			p := newSuccessorPlatform()
			c, st, notifier := successorFixture(t, recoverymode.Approval, p, recoverymode.RemoveFirst)
			registerOldNode(t, st, 8, types.AcceleratorVendorNVIDIA)
			if tc.before {
				p.registerAgain("n1")
			}
			p.mu.Lock()
			p.readErr = errors.New("connection refused")
			p.mu.Unlock()
			id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
			p.mu.Lock()
			p.readErr = nil
			p.mu.Unlock()
			if inc := mustIncident(t, st, id); inc.CloudIdentity != nil || inc.RepairNodeUID != "uid-n1" {
				t.Fatalf("pin %+v, UID %q; want no pin and the inventory's UID", inc.CloudIdentity, inc.RepairNodeUID)
			}
			if !tc.before {
				p.registerAgain("n1")
			}
			for range 3 {
				askProviderAgain(c, id)
				c.reconcile(ctx)
			}
			inc, entries := mustIncident(t, st, id), trail(t, st, id)
			if tc.before {
				if inc.State != types.StateEvaluating || !auditHas(entries, "provider-recovery-unavailable", recreatedCloudNodeReason(id)) ||
					auditHas(entries, nodeRecreatedOutsideAction, "") || notifications(notifier, id, notify.EventResolved, "") != 0 {
					t.Fatalf("state = %s; want the incident held for a person%s", inc.State, dump(entries))
				}
				return
			}
			if end := lastEntry(entries, nodeRecreatedOutsideAction); inc.State != types.StateSuperseded || end == nil ||
				end.FromState != types.StateEvaluating || end.Result != registeredAgain {
				t.Fatalf("state = %s; want SUPERSEDED with %q%s", inc.State, registeredAgain, dump(entries))
			}
			if n := notifications(notifier, id, notify.EventResolved, registeredAgain); n != 1 {
				t.Fatalf("%d closing notifications, want one", n)
			}
		})
	}
}

// An incident waiting for a person, with nothing of its own started in the
// cloud, ends the same way once its Node is registered again: the janitor
// finds the other object. One whose playbook has no cloud step goes on.
func TestIncidentWithAPersonWhoseNodeWasRegisteredAgainEnds(t *testing.T) {
	for _, cloudStep := range []bool{true, false} {
		t.Run(map[bool]string{true: "cloud step", false: "no cloud step"}[cloudStep], func(t *testing.T) {
			ctx := context.Background()
			c, st, p, notifier, id := awaitingDrain(t)
			inc := mustIncident(t, st, id)
			if err := c.DecideApproval(ctx, id, "bob", "test", types.ApprovalRejected, inc.ApprovalEpoch, "not now", ""); err != nil {
				t.Fatal(err)
			}
			waitSettled(t, c, st, id, func(inc *types.Incident) bool { return inc.State == types.StateNeedsHuman })
			if !cloudStep {
				engine, err := playbook.NewEngine(map[string]*playbook.Playbook{"cloud-replace": {Name: "cloud-replace", Target: "node", Steps: []playbook.Step{
					{Name: "cordon", Action: "platform.cordon"},
					{Name: "drain", Action: "platform.drain", Approval: "required"},
				}}}, nil)
				if err != nil {
					t.Fatal(err)
				}
				c.SetEngine(engine)
			}
			p.registerAgain("n1")
			c.resolveIncidentsOnVanishedNodes(ctx)
			c.resolveIncidentsOnVanishedNodes(ctx)
			inc, entries := mustIncident(t, st, id), trail(t, st, id)
			if !cloudStep {
				if inc.State != types.StateNeedsHuman || auditHas(entries, nodeRecreatedOutsideAction, "") {
					t.Fatalf("state = %s; want the incident left with a person%s", inc.State, dump(entries))
				}
				return
			}
			if end := lastEntry(entries, nodeRecreatedOutsideAction); inc.State != types.StateSuperseded || end == nil ||
				end.FromState != types.StateNeedsHuman || end.Result != registeredAgain {
				t.Fatalf("state = %s; want SUPERSEDED with %q%s", inc.State, registeredAgain, dump(entries))
			}
			if n, all := notifications(notifier, id, notify.EventResolved, registeredAgain), notifications(notifier, id, notify.EventResolved, ""); n != 1 || all != 1 {
				t.Fatalf("%d closing notifications, %d saying %q; want one", all, n, registeredAgain)
			}
		})
	}
}

// nodeObjectPlatform answers the live read of which object the Node is.
type nodeObjectPlatform struct {
	changingEligibilityPlatform
	uid     string
	created time.Time
	found   bool
	readErr error
}

func (p *nodeObjectPlatform) LiveNodeCreated(context.Context, string) (string, time.Time, bool, error) {
	return p.uid, p.created, p.found, p.readErr
}

// A changed identity ends an incident as registered again only when a live
// read finds another object under the name, and nothing of the incident's
// own or of another incident may have removed the machine; otherwise it ends
// as a changed target, as before. The pin was read live, so when the Node
// says it was created does not matter.
func TestChangedIdentityEndsAsRegisteredAgainOnlyForAnotherObject(t *testing.T) {
	pin := cloud.NodeIdentity{Node: "node-a", NodeUID: "uid", ProviderID: "aws:///zone/i-1", InstanceID: "i-1", BootID: "boot"}
	for _, tc := range []struct {
		name  string
		setup func(*nodeObjectPlatform, *sqlite.Store, *types.Incident)
		want  string
	}{
		{"another object", func(*nodeObjectPlatform, *sqlite.Store, *types.Incident) {}, nodeRecreatedOutsideAction},
		{"the same object, booted again", func(p *nodeObjectPlatform, _ *sqlite.Store, _ *types.Incident) {
			p.uid = pin.NodeUID
		}, "cloud-target-changed"},
		{"no Node", func(p *nodeObjectPlatform, _ *sqlite.Store, _ *types.Incident) { p.uid, p.found = "", false }, "cloud-target-changed"},
		{"unreadable", func(p *nodeObjectPlatform, _ *sqlite.Store, _ *types.Incident) {
			p.readErr = errors.New("connection refused")
		}, "cloud-target-changed"},
		{"its own replacement started", func(_ *nodeObjectPlatform, st *sqlite.Store, inc *types.Incident) {
			if err := st.AppendAudit(context.Background(), &types.AuditEntry{IncidentID: inc.ID, Time: time.Now(), FromState: types.StateEvaluating, ToState: types.StateExecuting,
				Actor: "system", Action: "replace", Result: auditStepStartResult("platform.replace_node")}); err != nil {
				t.Fatal(err)
			}
		}, "cloud-target-changed"},
		{"another incident replaced the machine", func(_ *nodeObjectPlatform, st *sqlite.Store, inc *types.Incident) {
			now := time.Now()
			owner := &types.Incident{ID: "owner", Target: inc.Target, Class: types.ClassFellOffBus, State: types.StateResolved,
				OpenedAt: now, UpdatedAt: now, StateChangedAt: now, CloudIdentity: &pin,
				Successor: &types.SuccessorRecord{Successor: cloud.Successor{Operation: "op-1", Instance: pin.InstanceID}, Outcome: types.SuccessorReplaced}}
			if err := st.CreateIncident(context.Background(), owner); err != nil {
				t.Fatal(err)
			}
		}, "cloud-target-changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &nodeObjectPlatform{uid: "other", found: true, created: time.Now().Add(-time.Hour)}
			p.verdict = cloud.RecoveryEligibility{Identity: pin, Mode: cloud.RepairOff, ReplaceAllowed: true}
			p.err = cloud.ErrIdentityChanged
			c, st := stackTestController(t, p)
			notifier := &recordingNotifier{}
			c.notifier = notifier
			ctx := context.Background()
			now := time.Now()
			inc := &types.Incident{ID: "target", State: types.StateEvaluating, Target: types.Target{Node: pin.Node}, CloudIdentity: &pin,
				OpenedAt: now, UpdatedAt: now, StateChangedAt: now}
			if err := st.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			tc.setup(p, st, inc)
			if err := c.authorizeAndStartStep(ctx, inc, &playbook.Step{Action: "platform.replace_node"}); err != nil {
				t.Fatal(err)
			}
			got, entries := mustIncident(t, st, inc.ID), trail(t, st, inc.ID)
			if got.State != types.StateSuperseded || entries[len(entries)-1].Action != tc.want {
				t.Fatalf("state = %s; want SUPERSEDED by %s%s", got.State, tc.want, dump(entries))
			}
			want := 0
			if tc.want == nodeRecreatedOutsideAction {
				want = 1
			}
			if n := notifications(notifier, inc.ID, notify.EventResolved, ""); n != want {
				t.Fatalf("%d closing notifications, want %d", n, want)
			}
		})
	}
}

const (
	// keptNotFound records the first read that found no Node n1 of an
	// incident whose successor n9 in pool train is ready; keptEnded and
	// keptEndedAwaitingApproval end it.
	keptNotFound              = "KubeNeuron found no Node n1. If it is still missing a minute from now, KubeNeuron checks whether its machine is still in pool train; node n9, which KubeNeuron added as its replacement, stays"
	keptEnded                 = "Node n1 no longer exists and KubeNeuron did not remove it; the cluster autoscaler, the cloud provider or a person may have. KubeNeuron had already added node n9 to pool train as its replacement, and that node stays. This incident ends without further steps; check that pool train has the number of nodes you need"
	keptEndedAwaitingApproval = "Node n1 no longer exists and KubeNeuron did not remove it; the cluster autoscaler, the cloud provider or a person may have. KubeNeuron had already added node n9 to pool train as its replacement, and that node stays. This incident ends without further steps, and its approval request no longer applies; check that pool train has the number of nodes you need"
	// machineStillInPool and machineRemovalUnconfirmed hand such an incident
	// to a person, before its command.
	machineStillInPool        = "Node n1 was deleted from the cluster, not by KubeNeuron, but its machine is still in pool train, and KubeNeuron had already added node n9 as its replacement. The pool has one machine more than planned. KubeNeuron deletes neither of them; decide which one to keep, then remove the other. Then run"
	machineRemovalUnconfirmed = "Node n1 was deleted from the cluster, not by KubeNeuron, and KubeNeuron had already added node n9 to pool train as its replacement. KubeNeuron could not confirm within an hour whether the machine of node n1 left the pool, so it deletes neither machine. Check that pool train has the machines you expect, then run"
)

// successorReadyAtReplace is an approval-mode installation adding first
// whose incident on n1 waits for approval of its replace step: n1 is
// drained, and its successor n9 in pool train is ready.
func successorReadyAtReplace(t *testing.T) (*Controller, *sqlite.Store, *successorPlatform, *recordingNotifier, string) {
	t.Helper()
	p := newSuccessorPlatform()
	c, st, notifier := successorFixture(t, recoverymode.Approval, p, recoverymode.AddFirst)
	registerOldNode(t, st, 8, types.AcceleratorVendorNVIDIA)
	registerSuccessorAgent(t, st, 8)
	id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
	if inc := parkedAt(t, c, st, id, "replace"); !keptSuccessor(inc) {
		t.Fatalf("successor %+v; want it ready while the replace step waits%s", inc.Successor, dump(trail(t, st, id)))
	}
	return c, st, p, notifier, id
}

// successorOfANodeGoneWhileRequested is an automatic installation adding
// first whose incident on n1 loses its node to someone else while its
// successor is requested. The janitor leaves the incident to its step
// meanwhile. The successor is created and accepted after, and the step that
// was to cordon n1 then holds without it.
func successorOfANodeGoneWhileRequested(t *testing.T) (*Controller, *sqlite.Store, *successorPlatform, *recordingNotifier, string) {
	t.Helper()
	ctx := context.Background()
	p := newSuccessorPlatform()
	p.createAfter = 1 << 30
	c, st, notifier := successorFixture(t, recoverymode.Automatic, p, recoverymode.AddFirst)
	registerOldNode(t, st, 8, types.AcceleratorVendorNVIDIA)
	id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
	waitSettled(t, c, st, id, func(inc *types.Incident) bool {
		return inc.Successor != nil && inc.Successor.Phase == cloud.SuccessorRequested && c.isInFlight(id)
	})
	p.removeOutside("n1", false)
	confirmNodeGoneAfter(t, 0)
	c.resolveIncidentsOnVanishedNodes(ctx)
	c.sweepSuccessors(ctx)
	if inc, entries := mustIncident(t, st, id), trail(t, st, id); !inc.Successor.Open() || auditHas(entries, nodeNotFoundAction, "") {
		t.Fatalf("successor %+v; want the request left to its step%s", inc.Successor, dump(entries))
	}
	confirmNodeGoneAfter(t, time.Minute)
	p.mu.Lock()
	p.createAfter = 0
	p.mu.Unlock()
	registerSuccessorAgent(t, st, 8)
	waitSettled(t, c, st, id, func(inc *types.Incident) bool { return keptSuccessor(inc) && !c.isInFlight(id) })
	return c, st, p, notifier, id
}

// An incident adding first loses the node its successor was to replace to
// someone else before its replace step: the cluster autoscaler scales the
// drained node down while the step waits for approval, or the node goes
// while the successor is still requested, and the step holds once the
// successor is ready. The janitor records the first read that finds no Node
// and ends nothing itself. A read a minute later, on the reconcile pass,
// that finds none either reads the pool: without the machine, the operation
// closes as a replacement and the incident ends superseded, naming the
// successor that stays. Nothing is released or deleted, so the pool keeps
// the size it had before the request. The incident frees its slot, notifies
// once and counts as superseded, and nothing changes afterwards.
func TestIncidentWhoseNodeSomeoneElseDeletedAfterItsSuccessorEnds(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*testing.T) (*Controller, *sqlite.Store, *successorPlatform, *recordingNotifier, string)
		from  types.IncidentState
		want  string
	}{
		{"awaiting approval of the replace step", func(t *testing.T) (*Controller, *sqlite.Store, *successorPlatform, *recordingNotifier, string) {
			c, st, p, notifier, id := successorReadyAtReplace(t)
			p.removeOutside("n1", false)
			return c, st, p, notifier, id
		}, types.StateAwaitingApproval, keptEndedAwaitingApproval},
		{"gone while the successor was requested", successorOfANodeGoneWhileRequested, types.StateEvaluating, keptEnded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			c, st, p, notifier, id := tc.setup(t)
			before := mustIncident(t, st, id)
			c.sweepSuccessors(ctx)
			c.resolveIncidentsOnVanishedNodes(ctx)
			c.resolveIncidentsOnVanishedNodes(ctx)
			c.sweepSuccessors(ctx)
			inc, entries := mustIncident(t, st, id), trail(t, st, id)
			first := lastEntry(entries, nodeNotFoundAction)
			if inc.State != tc.from || !inc.Successor.Open() || countActions(entries, nodeNotFoundAction) != 1 || first.Result != keptNotFound || first.Params["pool"] != "train" {
				t.Fatalf("state = %s, successor %+v; want the incident waiting and the first read recorded once%s", inc.State, inc.Successor, dump(entries))
			}

			confirmNodeGoneAfter(t, 0)
			c.resolveIncidentsOnVanishedNodes(ctx)
			if inc := mustIncident(t, st, id); inc.State != tc.from || !inc.Successor.Open() {
				t.Fatalf("state = %s, successor %+v; want the janitor to end nothing itself", inc.State, inc.Successor)
			}
			c.sweepSuccessors(ctx)
			inc, entries = mustIncident(t, st, id), trail(t, st, id)
			end := lastEntry(entries, nodeRemovedOutsideAction)
			if inc.State != types.StateSuperseded || end == nil || end.FromState != tc.from || end.Result != tc.want || end.Params["pool"] != "train" || inc.RemediationSlotHeld {
				t.Fatalf("state = %s, slot held: %v; want SUPERSEDED with %q%s", inc.State, inc.RemediationSlotHeld, tc.want, dump(entries))
			}
			if s := inc.Successor; s.Outcome != types.SuccessorReplaced || s.Reason != "the pool shows the original machine gone" || s.Node != successorNodeName {
				t.Fatalf("successor %+v; want it kept as the replacement", s)
			}
			check := func() {
				t.Helper()
				if n, all := notifications(notifier, id, notify.EventResolved, tc.want), notifications(notifier, id, notify.EventResolved, ""); n != 1 || all != 1 {
					t.Fatalf("%d closing notifications, %d saying %q; want one", all, n, tc.want)
				}
				if n := notifications(notifier, id, notify.EventNeedsHuman, ""); n != 0 {
					t.Fatalf("%d handovers, want none", n)
				}
				p.mu.Lock()
				finished := p.finished
				p.mu.Unlock()
				if _, released, replaced, plain, _ := p.counts(); released != 0 || replaced+plain != 0 || finished != 1 || p.cordonedNode(successorNodeName) {
					t.Fatalf("released=%d replacements=%d removals=%d closed=%d; want the successor kept and nothing deleted", released, replaced, plain, finished)
				}
			}
			check()
			report, err := c.RecoveryReport(ctx, time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			if report.Superseded != 1 || report.Recovered != 0 {
				t.Fatalf("report: %d superseded, %d recovered; want 1 and 0", report.Superseded, report.Recovered)
			}
			if tc.from == types.StateAwaitingApproval {
				if err := c.DecideApproval(ctx, id, "bob", "test", types.ApprovalApproved, before.ApprovalEpoch, "ok", ""); err == nil {
					t.Fatal("a decision on the ended incident was recorded")
				}
			}
			for range 3 {
				c.reconcile(ctx)
				c.resolveIncidentsOnVanishedNodes(ctx)
			}
			if inc := mustIncident(t, st, id); inc.State != types.StateSuperseded {
				t.Fatalf("state = %s; want the ended incident left as it is", inc.State)
			}
			check()
		})
	}
}

// The pool can show otherwise. With the machine still serving in it, only
// its Node was deleted: the pool has a machine more than planned, and the
// incident goes to a person at once. While the pool shows the machine going,
// is in a state the operation does not explain, cannot be read, or shows the
// machine gone but the operation does not close, the incident waits, and
// goes to a person once removeFirstDeadline has passed since the first read.
// Either way the successor is kept and nothing is deleted, and the janitor
// leaves the incident with the person.
func TestKeptSuccessorOfANodeSomeoneElseDeletedFollowsThePool(t *testing.T) {
	unreadable := errors.New("the cloud API timed out")
	for _, tc := range []struct {
		name     string
		observed addfirst.Observation
		err      error
		finish   error
		waits    bool
		want     func(id string) string
	}{
		{"machine still in the pool", addfirst.Untouched, nil, nil, false, func(id string) string { return machineStillInPool + " " + settlementCommand(id) }},
		{"machine going", addfirst.Deleting, nil, nil, true, func(id string) string { return machineRemovalUnconfirmed + " " + settlementCommand(id) }},
		{"pool not explained", addfirst.Unknown, nil, nil, true, func(id string) string { return machineRemovalUnconfirmed + " " + settlementCommand(id) }},
		{"pool unreadable", addfirst.Unknown, unreadable, nil, true, func(id string) string { return machineRemovalUnconfirmed + " " + settlementCommand(id) }},
		{"operation does not close", addfirst.Settled, nil, errors.New("the pool tag could not be removed"), true, func(id string) string {
			return "Node n1 was deleted from the cluster, not by KubeNeuron, and its machine has left pool train. The new node n9 was kept, and the pool has the planned number of nodes, but KubeNeuron could not close its replacement operation within an hour. Check that the new node is Ready, then run " + settlementCommand(id)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			c, st, p, notifier, id := successorReadyAtReplace(t)
			p.mu.Lock()
			p.observe = func() (addfirst.Observation, error) { return tc.observed, tc.err }
			p.finishErr = tc.finish
			p.mu.Unlock()
			p.removeOutside("n1", false)
			c.resolveIncidentsOnVanishedNodes(ctx)
			confirmNodeGoneAfter(t, 0)
			c.sweepSuccessors(ctx)
			if tc.waits {
				if inc := mustIncident(t, st, id); inc.State != types.StateAwaitingApproval || !inc.Successor.Open() {
					t.Fatalf("state = %s, successor %+v; want the incident waiting%s", inc.State, inc.Successor, dump(trail(t, st, id)))
				}
				removeFirstDeadline = 0
				t.Cleanup(func() { removeFirstDeadline = time.Hour })
				c.sweepSuccessors(ctx)
			}
			want := tc.want(id)
			inc, entries := mustIncident(t, st, id), trail(t, st, id)
			if s := inc.Successor; inc.State != types.StateNeedsHuman || s.Outcome != types.SuccessorHandedOver || s.Reason != want {
				t.Fatalf("state = %s, successor %+v; want it with a person, saying %q%s", inc.State, s, want, dump(entries))
			}
			for range 2 {
				c.sweepSuccessors(ctx)
				c.resolveIncidentsOnVanishedNodes(ctx)
			}
			if inc := mustIncident(t, st, id); inc.State != types.StateNeedsHuman {
				t.Fatalf("state = %s; want the incident left with a person%s", inc.State, dump(trail(t, st, id)))
			}
			if n, all := notifications(notifier, id, notify.EventNeedsHuman, want), notifications(notifier, id, notify.EventNeedsHuman, ""); n != 1 || all != 1 {
				t.Fatalf("%d handovers, %d saying %q; want one", all, n, want)
			}
			if n := notifications(notifier, id, notify.EventResolved, ""); n != 0 {
				t.Fatalf("%d closing notifications, want none", n)
			}
			if _, released, replaced, plain, _ := p.counts(); released != 0 || replaced+plain != 0 || p.cordonedNode(successorNodeName) {
				t.Fatalf("released=%d replacements=%d removals=%d; want the successor kept and nothing deleted", released, replaced, plain)
			}
			printedSettlementReleasesTheNode(t, c, st, id)
		})
	}
}

// A second read that fails ends nothing, and neither does a Node found again
// before the second read: the janitor records it, the count starts over, and
// the incident waits for its step as before, its successor open.
func TestKeptSuccessorOfANodeFoundAgainWaitsAsBefore(t *testing.T) {
	ctx := context.Background()
	c, st, p, notifier, id := successorReadyAtReplace(t)
	p.removeOutside("n1", false)
	c.resolveIncidentsOnVanishedNodes(ctx)
	confirmNodeGoneAfter(t, 0)
	removeFirstDeadline = 0
	t.Cleanup(func() { removeFirstDeadline = time.Hour })
	p.mu.Lock()
	p.presenceErr = errors.New("the API server timed out")
	p.mu.Unlock()
	c.sweepSuccessors(ctx)
	if inc := mustIncident(t, st, id); inc.State != types.StateAwaitingApproval || !inc.Successor.Open() {
		t.Fatalf("state = %s, successor %+v; want a failed read to end nothing%s", inc.State, inc.Successor, dump(trail(t, st, id)))
	}
	p.mu.Lock()
	p.presenceErr = nil
	p.mu.Unlock()
	p.removeOutside("n1", true)
	c.sweepSuccessors(ctx)
	c.resolveIncidentsOnVanishedNodes(ctx)
	c.sweepSuccessors(ctx)
	inc, entries := mustIncident(t, st, id), trail(t, st, id)
	if inc.State != types.StateAwaitingApproval || !inc.Successor.Open() || countActions(entries, nodeFoundAction) != 1 {
		t.Fatalf("state = %s, successor %+v; want the incident waiting with its successor and the Node found again recorded%s", inc.State, inc.Successor, dump(entries))
	}
	if n := notifications(notifier, id, notify.EventResolved, "") + notifications(notifier, id, notify.EventNeedsHuman, ""); n != 0 {
		t.Fatalf("%d closing notifications or handovers; want none", n)
	}
}

// keptSuccessor holds only for an incident that waits, held or for
// approval, with the accepted successor of its current attempt open, and
// nothing recorded that could delete the node it was to replace.
func TestKeptSuccessor(t *testing.T) {
	now := time.Now()
	kept := func(change func(*types.Incident)) *types.Incident {
		inc := &types.Incident{ID: "inc", State: types.StateEvaluating, Successor: &types.SuccessorRecord{
			Successor: cloud.Successor{Operation: "inc-a0", Phase: cloud.SuccessorCreated}, Node: successorNodeName, ReadyAt: &now}}
		if change != nil {
			change(inc)
		}
		return inc
	}
	for _, tc := range []struct {
		name string
		inc  *types.Incident
		kept bool
	}{
		{"held", kept(nil), true},
		{"awaiting approval", kept(func(inc *types.Incident) { inc.State = types.StateAwaitingApproval }), true},
		{"executing", kept(func(inc *types.Incident) { inc.State = types.StateExecuting }), false},
		{"with a person", kept(func(inc *types.Incident) { inc.State = types.StateNeedsHuman }), false},
		{"not ready", kept(func(inc *types.Incident) { inc.Successor.ReadyAt = nil }), false},
		{"delete recorded", kept(func(inc *types.Incident) { inc.Successor.DeleteIntentAt = &now }), false},
		{"ended", kept(func(inc *types.Incident) { inc.Successor.Outcome = types.SuccessorReplaced }), false},
		{"earlier attempt", kept(func(inc *types.Incident) { inc.Attempt = 1 }), false},
		{"remove-first record", kept(func(inc *types.Incident) { inc.RemoveFirst = &types.RemoveFirstRecord{} }), false},
		{"no successor", kept(func(inc *types.Incident) { inc.Successor = nil }), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := keptSuccessor(tc.inc); got != tc.kept {
				t.Fatalf("kept = %v, want %v", got, tc.kept)
			}
		})
	}
}

// A recycle or replace step of the incident's own that started may have
// acted on the machine, so the incident is left to that step's outcome:
// started before the first read, the janitor records none, and started after
// it, the reconcile pass ends nothing.
func TestKeptSuccessorAfterItsOwnCloudStepStartedIsLeftToIt(t *testing.T) {
	for _, tc := range []struct {
		name        string
		beforeFirst bool
	}{
		{"started before the first read", true},
		{"started after the first read", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			c, st, p, notifier, id := successorReadyAtReplace(t)
			started := func() {
				if err := st.AppendAudit(ctx, &types.AuditEntry{IncidentID: id, Time: time.Now(), FromState: types.StateEvaluating, ToState: types.StateExecuting,
					Actor: "system", Action: "replace", Result: auditStepStartResult("platform.replace_node")}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.beforeFirst {
				started()
			}
			p.removeOutside("n1", false)
			c.resolveIncidentsOnVanishedNodes(ctx)
			if !tc.beforeFirst {
				started()
			}
			confirmNodeGoneAfter(t, 0)
			removeFirstDeadline = 0
			t.Cleanup(func() { removeFirstDeadline = time.Hour })
			c.sweepSuccessors(ctx)
			c.resolveIncidentsOnVanishedNodes(ctx)
			c.sweepSuccessors(ctx)
			inc, entries := mustIncident(t, st, id), trail(t, st, id)
			if inc.State != types.StateAwaitingApproval || !inc.Successor.Open() || auditHas(entries, nodeNotFoundAction, "") == tc.beforeFirst {
				t.Fatalf("state = %s, successor %+v; want the incident left to its step%s", inc.State, inc.Successor, dump(entries))
			}
			if n := notifications(notifier, id, notify.EventResolved, "") + notifications(notifier, id, notify.EventNeedsHuman, ""); n != 0 {
				t.Fatalf("%d closing notifications or handovers; want none", n)
			}
		})
	}
}

// The registration and the signal stream can both lag a live UID change.
// Neither a heartbeat nor a recurrence belongs to the old incident then.
func TestVerificationChecksTheLiveNodeBeforeRecoveryOrRecurrence(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name                                                 string
		uid                                                  string
		failed, earlier, pin, recurrence, cloudStep, expired bool
		want                                                 types.IncidentState
	}{
		{name: "same object", uid: "node-uid-a", want: types.StateResolved},
		{name: "new object with fresh heartbeat in old registration", uid: "new", want: types.StateSuperseded},
		{name: "signal before quiet window ends", uid: "new", recurrence: true, want: types.StateSuperseded},
		{name: "stale inventory when incident opened", uid: "new", earlier: true, want: types.StateVerifying},
		{name: "live pin at open", uid: "new", earlier: true, pin: true, want: types.StateSuperseded},
		{name: "read failed", failed: true, want: types.StateVerifying},
		{name: "no live node", want: types.StateVerifying},
		{name: "deadline without proof", failed: true, expired: true, want: types.StateNeedsHuman},
		{name: "own replacement awaits its evidence", uid: "new", cloudStep: true, want: types.StateVerifying},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, st, ctx := sinceStepFixture(t, now)
			p := &nodeObjectPlatform{uid: tc.uid, found: tc.uid != "", created: now.Add(-time.Minute)}
			c.platform = p
			notifier := &recordingNotifier{}
			c.notifier = notifier
			inc := &types.Incident{ID: "verify", Class: types.ClassDriverHang, State: types.StateVerifying,
				Target: types.Target{Node: "node-a"}, RepairNodeUID: "node-uid-a",
				OpenedAt: now.Add(-time.Hour), StateChangedAt: now.Add(-12 * time.Minute), UpdatedAt: now}
			if tc.earlier {
				p.created = inc.OpenedAt.Add(-time.Minute)
			}
			if tc.failed {
				p.readErr = errors.New("unavailable")
			}
			if tc.recurrence {
				inc.StateChangedAt = now.Add(-2 * time.Minute)
				inc.LastSignalAt = now
			}
			if tc.pin {
				inc.CloudIdentity = &cloud.NodeIdentity{Node: inc.Target.Node, NodeUID: inc.RepairNodeUID,
					ProviderID: "aws:///zone/i-1", InstanceID: "i-1", BootID: "boot"}
			}
			if tc.expired {
				inc.StateChangedAt = now.Add(-40 * time.Minute)
			}
			if err := st.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			if tc.cloudStep {
				if err := st.AppendAudit(ctx, &types.AuditEntry{IncidentID: inc.ID, Time: inc.StateChangedAt, FromState: types.StateEvaluating, ToState: types.StateExecuting,
					Actor: "system", Action: "step", Result: auditStepStartResult("platform.replace_node")}); err != nil {
					t.Fatal(err)
				}
			}
			if err := c.advance(ctx, mustIncident(t, st, inc.ID)); err != nil {
				t.Fatal(err)
			}
			got := mustIncident(t, st, inc.ID)
			entries := trail(t, st, inc.ID)
			if got.State != tc.want {
				t.Fatalf("state %s, want %s, audit %v", got.State, tc.want, entries)
			}
			if tc.want == types.StateSuperseded {
				const want = "Node node-a was registered again with a different UID before KubeNeuron could verify the recovery, so the recovery was not verified. This incident ends without a recovery. Check the node for the fault. If the fault is reported again, a new incident can open"
				end := lastEntry(entries, nodeRecreatedOutsideAction)
				if end == nil || end.Result != want || countActions(entries, nodeRecreatedOutsideAction) != 1 ||
					lastEntry(entries, "resolve") != nil || lastEntry(entries, "escalate") != nil {
					t.Fatalf("expected one externally recreated closure with %q, got %s", want, dump(entries))
				}
				if n, all := notifications(notifier, inc.ID, notify.EventResolved, want), notifications(notifier, inc.ID, notify.EventResolved, ""); n != 1 || all != 1 {
					t.Fatalf("%d closing notifications, %d saying %q; want one", all, n, want)
				}
			} else if lastEntry(entries, nodeRecreatedOutsideAction) != nil {
				t.Fatal("recorded an unproved external replacement")
			}
		})
	}
}
