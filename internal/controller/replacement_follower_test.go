// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/resizediff"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// followerReplacements are the replacements an owner incident makes of the
// node a second incident is on: by an add-first successor, by a node that
// joined the pool after a remove-first replacement, or by the instance the
// pool's resize named.
var followerReplacements = []struct {
	name     string
	strategy recoverymode.Strategy
	newNode  string
	named    string
}{
	{"add-first", recoverymode.AddFirst, successorNodeName, ""},
	{"remove-first pool", recoverymode.RemoveFirst, poolNodeName, ""},
	{"remove-first resize diff", recoverymode.RemoveFirst, poolNodeName, "aws:///zone/i-n10"},
}

// followerEntries are how the second incident meets the replacement. It
// waits for the owner's repair before the machine goes, then checks the
// owner's result itself or asks the provider again once the owner ended and
// finds no Node. Or it opens while the machine is being replaced and is
// first assessed once the machine is gone.
var followerEntries = []struct {
	name             string
	claimed, recheck bool
}{
	{"follower", true, false},
	{"follower asking the provider", true, true},
	{"before following", false, true},
}

// A second incident on a node whose machine another incident replaced and
// verified ends superseded by that incident, however it met the replacement:
// its fault was on the removed machine. It closes what it announced, leaves
// no planned operation behind, and the report counts one recovery.
func TestFollowerOfAReplacedMachineIsSuperseded(t *testing.T) {
	for _, r := range followerReplacements {
		for _, e := range followerEntries {
			t.Run(r.name+"/"+e.name, func(t *testing.T) {
				c, st, p, notifier, owner, follower := replaceUnderFollower(t, r.strategy, r.named, e.claimed, false)
				verifyOwnerReplacement(t, c, st, owner, r.newNode)
				if e.recheck {
					askProviderAgain(c, follower.ID)
				}
				inc := untilState(t, c, st, follower.ID, func(inc *types.Incident) bool { return inc.State.Halted() })
				checkSuperseded(t, c, st, p, notifier, owner, inc, r.newNode)
			})
		}
	}
}

// The owner's successor took the last place below the pool's maximum. A
// second incident on the node waits for the owner's repair before it asks
// the provider for a recovery of its own, for which the pool has no room:
// it announces no hold, and ends superseded by the owner.
func TestFollowerInAFullPoolWaitsForTheOwner(t *testing.T) {
	ctx := context.Background()
	c, st, p, notifier := followerFixture(t, recoverymode.AddFirst, "")
	owner := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
	untilState(t, c, st, owner, func(*types.Incident) bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.held > 0
	})
	p.mu.Lock()
	p.unavailable = fmt.Errorf("no room below maxSize: %w", cloud.ErrAddFirstUnavailable)
	p.mu.Unlock()
	if err := c.ingest(ctx, signal(types.ClassAcceleratorFault, "n1", "")); err != nil {
		t.Fatal(err)
	}
	follower, err := st.GetOpenIncident(ctx, types.Target{Node: "n1"}, types.ClassAcceleratorFault)
	if err != nil {
		t.Fatal(err)
	}
	untilState(t, c, st, follower.ID, func(*types.Incident) bool {
		return auditHasParam(trail(t, st, follower.ID), "wait-for-node-repair", "owner_id", owner)
	})
	if entries := trail(t, st, follower.ID); auditHas(entries, "recovery-unavailable", "") {
		t.Fatalf("the follower announced the owner's full pool as its own hold%s", dump(entries))
	}
	close(p.gate)
	verifyOwnerReplacement(t, c, st, owner, successorNodeName)
	inc := untilState(t, c, st, follower.ID, func(inc *types.Incident) bool { return inc.State.Halted() })
	checkSuperseded(t, c, st, p, notifier, owner, inc, successorNodeName)
}

// A second incident opened while the Node could not be read has no pinned
// instance: the Node UID it recorded at open names the machine, and it ends
// superseded once the Node is gone and the owner verified its replacement.
func TestUnpinnedFollowerOfAReplacedMachineIsSuperseded(t *testing.T) {
	c, st, p, notifier, owner, follower := replaceUnderFollower(t, recoverymode.RemoveFirst, "", false, true)
	if follower.CloudIdentity != nil || follower.RepairNodeUID != "uid-n1" {
		t.Fatalf("follower identity = %+v, node UID %q, want none and uid-n1", follower.CloudIdentity, follower.RepairNodeUID)
	}
	// While the owner verifies, the second incident waits for it.
	untilState(t, c, st, follower.ID, func(*types.Incident) bool {
		return auditHasParam(trail(t, st, follower.ID), "wait-for-node-repair", "owner_id", owner)
	})
	verifyOwnerReplacement(t, c, st, owner, poolNodeName)
	askProviderAgain(c, follower.ID)
	inc := untilState(t, c, st, follower.ID, func(inc *types.Incident) bool { return inc.State.Halted() })
	checkSuperseded(t, c, st, p, notifier, owner, inc, poolNodeName)
}

// A second incident on a node whose machine another incident removed, when
// that incident ended without a verified replacement, goes to a person: only
// once that incident ended, and with nothing left to settle afterwards.
func TestFollowerOfAnUnverifiedReplacementGoesToAPerson(t *testing.T) {
	for _, r := range followerReplacements[:2] {
		for _, e := range followerEntries {
			if !e.recheck {
				continue
			}
			t.Run(r.name+"/"+e.name, func(t *testing.T) {
				ctx := context.Background()
				c, st, p, notifier, owner, follower := replaceUnderFollower(t, r.strategy, r.named, e.claimed, false)
				askProviderAgain(c, follower.ID)
				if inc := step(t, c, st, follower.ID, 5); inc.State.Halted() {
					t.Fatalf("follower ended %s while its owner was still verifying%s", inc.State, dump(trail(t, st, follower.ID)))
				}
				if err := c.ResolveIncident(ctx, owner, "alice", "closed manually"); err != nil {
					t.Fatal(err)
				}
				before := len(trail(t, st, follower.ID))
				checked := false
				ended, err := c.endWithRemovedMachineIf(ctx, follower, func() bool {
					checked = true
					return false
				})
				if !checked || ended || err != nil || len(trail(t, st, follower.ID)) != before {
					t.Fatalf("unconfirmed Node removal: checked=%t ended=%t err=%v%s", checked, ended, err, dump(trail(t, st, follower.ID)))
				}
				askProviderAgain(c, follower.ID)
				inc := untilState(t, c, st, follower.ID, func(inc *types.Incident) bool { return inc.State.Halted() })
				entries := trail(t, st, follower.ID)
				want := fmt.Sprintf("Incident %s ended as RESOLVED with no confirmed replacement on record. The Node no longer exists. Check that the pool has the node you expect, then run kubeneuronctl resolve %s", owner, inc.ID)
				end := entries[len(entries)-1]
				for _, entry := range entries {
					if entry.ToState == types.StateNeedsHuman {
						end = entry
					}
				}
				if inc.State != types.StateNeedsHuman || end.Action != "quarantine" || end.Result != want ||
					end.Params["owner_id"] != owner || end.Params["cause"] != "" {
					t.Fatalf("follower state = %s, want NEEDS_HUMAN with %q%s", inc.State, want, dump(entries))
				}
				if n := notifications(notifier, inc.ID, notify.EventNeedsHuman, want); n != 1 {
					t.Fatalf("%d notifications of the handover, want 1", n)
				}
				if n := replacements(p); n != 1 {
					t.Fatalf("%d replacements for two incidents on one node, want 1", n)
				}
				inc = waitSettled(t, c, st, inc.ID, func(inc *types.Incident) bool { return !cloudOperationUnsettled(inc) })
				if s := inc.Successor; s != nil && s.Outcome != types.SuccessorNotCreated {
					t.Fatalf("follower's planned successor ended %s, want %s", s.Outcome, types.SuccessorNotCreated)
				}
				if err := c.ResolveIncident(ctx, inc.ID, "bob", "checked the pool"); err != nil {
					t.Fatal(err)
				}
				if got := mustIncident(t, st, inc.ID); got.State != types.StateResolved || got.CloudSettlementHint() != "" {
					t.Fatalf("after resolve: state %s, cloud operation hint %q", got.State, got.CloudSettlementHint())
				}
			})
		}
	}
}

// A second incident on a node whose machine another incident's replacement
// removed without recording it, the reply to the cloud call lost, goes to a
// person once that incident ended: nothing else would end it.
func TestFollowerOfAFailedReplacementGoesToAPerson(t *testing.T) {
	for _, e := range followerEntries[1:] {
		t.Run(e.name, func(t *testing.T) {
			ctx := context.Background()
			c, st, p, notifier := followerFixture(t, recoverymode.RemoveFirst, "")
			p.lostReply = errors.New("terminating the instance: connection reset by peer")
			owner, follower := removeUnderFollower(t, c, st, p, e.claimed, false)
			ownerInc := untilState(t, c, st, owner, func(inc *types.Incident) bool { return inc.State.Halted() })
			askProviderAgain(c, follower.ID)
			if inc := step(t, c, st, follower.ID, 5); inc.State.Halted() {
				t.Fatalf("follower ended %s while its owner was %s%s", inc.State, ownerInc.State, dump(trail(t, st, follower.ID)))
			}
			if ownerInc.State != types.StateResolved {
				if err := c.ResolveIncident(ctx, owner, "alice", "checked: the instance is gone"); err != nil {
					t.Fatal(err)
				}
				ownerInc = mustIncident(t, st, owner)
			}
			askProviderAgain(c, follower.ID)
			inc := untilState(t, c, st, follower.ID, func(inc *types.Incident) bool { return inc.State.Halted() })
			entries := trail(t, st, follower.ID)
			want := fmt.Sprintf("Incident %s ended as %s with no confirmed replacement on record. The Node no longer exists. Check that the pool has the node you expect, then run kubeneuronctl resolve %s", owner, ownerInc.State, inc.ID)
			if inc.State != types.StateNeedsHuman || !auditHas(entries, "quarantine", want) {
				t.Fatalf("follower state = %s, want NEEDS_HUMAN with %q%s", inc.State, want, dump(entries))
			}
			if n := notifications(notifier, inc.ID, notify.EventNeedsHuman, want); n != 1 {
				t.Fatalf("%d notifications of the handover, want 1", n)
			}
			if n := replacements(p); n != 1 {
				t.Fatalf("%d replacements for two incidents on one node, want 1", n)
			}
		})
	}
}

// An owner whose step outcome a restart lost, the end of its cloud operation
// recording that it removed the machine, replaced it as one whose step
// returned: the incidents that waited for its repair are not released to a
// repair of their own, and end superseded by it, with their Node read or
// gone.
func TestFollowerOfAReplacementWhoseOutcomeARestartLostIsSuperseded(t *testing.T) {
	for _, tc := range []struct {
		name     string
		end      func(t *testing.T, c *Controller, p *plannedPlatform, inc *types.Incident)
		recovery string
	}{
		{"pinned delete", func(t *testing.T, c *Controller, _ *plannedPlatform, inc *types.Incident) {
			if err := c.claimDeleteIntent(t.Context(), inc, *inc.CloudIdentity, "train", "machine", ""); err != nil {
				t.Fatal(err)
			}
			if err := c.endRemoveFirst(t.Context(), inc, types.RemoveFirstDeleteConfirmed, ""); err != nil {
				t.Fatal(err)
			}
		}, "recover-confirmed-delete"},
		{"GKE plan", func(t *testing.T, c *Controller, p *plannedPlatform, inc *types.Incident) {
			plan, err := p.PlanRemoveFirst(t.Context(), *inc.CloudIdentity, successorOperation(inc))
			if err != nil {
				t.Fatal(err)
			}
			if err := c.claimRemoveFirst(t.Context(), inc, plan); err != nil {
				t.Fatal(err)
			}
			if err := c.endRemoveFirst(t.Context(), inc, types.RemoveFirstRestored, finalStateEvidence); err != nil {
				t.Fatal(err)
			}
		}, "recover-restored-plan"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			p := newPlannedPlatform()
			c, st := plannedFixture(t, p)
			id := openOn(t, c, "n1")
			inc := mustIncident(t, st, id)
			inc.Playbook, inc.StepIndex, inc.State = "cloud-replace", 2, types.StateEvaluating
			if err := st.UpdateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			followers := map[string]types.ProblemClass{"node-read": types.ClassAcceleratorFault, "node-gone": types.ClassGPULost}
			if err := st.WithTx(ctx, func(tx store.Tx) error {
				if _, err := tx.ClaimNodeRemediation(ctx, "n1", inc.RepairNodeUID, id, time.Now()); err != nil {
					return err
				}
				for f, class := range followers {
					now := time.Now()
					follower := &types.Incident{ID: f, Target: types.Target{Node: "n1"}, Class: class, State: types.StateEvaluating,
						CloudIdentity: inc.CloudIdentity, RepairNodeUID: inc.RepairNodeUID, OpenedAt: now, UpdatedAt: now, StateChangedAt: now}
					if err := tx.CreateIncident(ctx, follower); err != nil {
						return err
					}
					if owner, err := tx.ClaimNodeRemediation(ctx, "n1", inc.RepairNodeUID, f, now); err != nil || owner != id {
						return fmt.Errorf("repair owner of %s = %q: %v", f, owner, err)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			tc.end(t, c, p, mustIncident(t, st, id))
			r := restartWith(t, c, st, p)
			if err := r.advanceEvaluating(ctx, mustIncident(t, st, id)); err != nil {
				t.Fatal(err)
			}
			if got := mustIncident(t, st, id); got.State != types.StateVerifying || !auditHas(trail(t, st, id), tc.recovery, "") {
				t.Fatalf("owner state = %s, want VERIFYING after %s%s", got.State, tc.recovery, dump(trail(t, st, id)))
			}
			if err := r.transition(ctx, mustIncident(t, st, id), types.StateResolved, "system", "resolve", "verified the replacement",
				map[string]string{"infrastructure_evidence": "verified_replacement_node", "replacement_node": "n2"}); err != nil {
				t.Fatal(err)
			}
			for f := range followers {
				if entries := trail(t, st, f); auditHas(entries, "node-repair-released", "") {
					t.Fatalf("%s was released to a repair of its own%s", f, dump(entries))
				}
			}
			if err := r.verifyAfterOwnersReplacement(ctx, mustIncident(t, st, "node-read"), id); err != nil {
				t.Fatal(err)
			}
			r.platform = &scriptedPresence{Platform: r.platform, answer: nodeAbsent}
			if ended, err := r.endWithRemovedMachine(ctx, mustIncident(t, st, "node-gone")); err != nil || !ended {
				t.Fatalf("node-gone ended %t: %v", ended, err)
			}
			for f := range followers {
				got, entries := mustIncident(t, st, f), trail(t, st, f)
				if got.State != types.StateSuperseded || !auditHasParam(entries, machineReplacedAction, "replacement_node", "n2") {
					t.Fatalf("%s state = %s, want SUPERSEDED by %s on n2%s", f, got.State, id, dump(entries))
				}
			}
		})
	}
}

// An incident whose Node is gone, when no incident removed its machine,
// holds as before: nothing proves what happened to the machine.
func TestIncidentHoldsWhenNoIncidentRemovedItsMachine(t *testing.T) {
	p := newSuccessorPlatform()
	c, st, _ := successorFixture(t, recoverymode.Automatic, p, recoverymode.RemoveFirst)
	id := openOn(t, c, "n1")
	if inc := mustIncident(t, st, id); inc.CloudIdentity == nil {
		t.Fatal("the incident pinned no instance")
	}
	p.mu.Lock()
	p.plain = append(p.plain, "i-n1") // as if a person replaced the machine
	p.mu.Unlock()
	inc := step(t, c, st, id, 5)
	if inc.State != types.StateEvaluating || !auditHas(trail(t, st, id), "provider-recovery-unavailable", "live node identity unavailable") {
		t.Fatalf("state %s, want a provider hold%s", inc.State, dump(trail(t, st, id)))
	}
}

// When no incident recorded removing the machine, of two incidents pinned to
// it that started a live replacement step, the newer is the one that may have
// removed it, though the older was created first and has the smaller ID.
func TestMachineReplacerIsTheNewerIncidentThatStartedAReplacement(t *testing.T) {
	ctx := context.Background()
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	pin := &cloud.NodeIdentity{Node: "n1", NodeUID: "uid-n1", ProviderID: "aws:///zone/i-n1", InstanceID: "i-n1"}
	opened := time.Now().UTC().Add(-time.Hour)
	for i, id := range []string{"inc-a", "inc-b", "inc-c"} {
		at := opened.Add(time.Duration(i) * time.Minute)
		inc := &types.Incident{ID: id, Target: types.Target{Node: "n1"}, Class: types.ClassFellOffBus, State: types.StateResolved,
			CloudIdentity: pin, RepairNodeUID: pin.NodeUID, OpenedAt: at, UpdatedAt: at, StateChangedAt: at}
		if id == "inc-c" {
			inc.State = types.StateEvaluating
		}
		if err := st.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
		if id == "inc-c" {
			continue
		}
		start := &types.AuditEntry{IncidentID: id, Time: at, FromState: types.StateEvaluating, ToState: types.StateExecuting,
			Actor: "system", Action: "replace", Result: auditStepStartResult("platform.replace_node")}
		if err := st.AppendAudit(ctx, start); err != nil {
			t.Fatal(err)
		}
	}
	c := Controller{store: st}
	follower := mustIncident(t, st, "inc-c")
	owner, entries, err := c.machineReplacer(ctx, follower)
	if err != nil {
		t.Fatal(err)
	}
	if owner == nil || owner.ID != "inc-b" || len(entries) != 1 || entries[0].IncidentID != "inc-b" {
		t.Fatalf("machine replacer = %+v with %d entries, want inc-b with its own", owner, len(entries))
	}
}

// Only the machine an incident opened on is the one another incident's
// replacement removed: the same Node object, and the same instance when the
// incident pinned one. A Node created later under the name never is.
func TestRemovedThisMachineNeedsTheSameNodeAndInstance(t *testing.T) {
	removed := &cloud.NodeIdentity{Node: "n1", NodeUID: "uid-n1", ProviderID: "aws:///zone/i-n1", InstanceID: "i-n1", BootID: "boot-1"}
	pinned := func(change func(*cloud.NodeIdentity)) *types.Incident {
		pin := *removed
		change(&pin)
		return &types.Incident{Target: types.Target{Node: "n1"}, CloudIdentity: &pin, RepairNodeUID: pin.NodeUID}
	}
	unpinned := func(uid string) *types.Incident {
		return &types.Incident{Target: types.Target{Node: "n1"}, RepairNodeUID: uid}
	}
	for _, tc := range []struct {
		name    string
		inc     *types.Incident
		removed *cloud.NodeIdentity
		want    bool
	}{
		{"same machine", pinned(func(*cloud.NodeIdentity) {}), removed, true},
		{"same machine after a reboot", pinned(func(p *cloud.NodeIdentity) { p.BootID = "boot-2" }), removed, true},
		{"new Node under the name", pinned(func(p *cloud.NodeIdentity) {
			p.NodeUID, p.InstanceID, p.ProviderID = "uid-n1-new", "i-n1-new", "aws:///zone/i-n1-new"
		}), removed, false},
		{"same Node object, other instance", pinned(func(p *cloud.NodeIdentity) { p.InstanceID = "i-other" }), removed, false},
		{"unpinned, same Node object", unpinned("uid-n1"), removed, true},
		{"unpinned, new Node under the name", unpinned("uid-n1-new"), removed, false},
		{"unpinned, no Node UID", unpinned(""), removed, false},
		{"nothing removed", pinned(func(*cloud.NodeIdentity) {}), nil, false},
		{"machine of another node", &types.Incident{Target: types.Target{Node: "n2"}, RepairNodeUID: "uid-n1"}, removed, false},
	} {
		if got := removedThisMachine(tc.inc, tc.removed); got != tc.want {
			t.Errorf("%s: removedThisMachine = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A resolution that names an instance the owner never recorded is not
// evidence for the follower: it goes to an operator.
func TestFollowerRefusesAnUnrecordedResizeDiffInstance(t *testing.T) {
	inc := &types.Incident{ID: "owner"}
	trail := []*types.AuditEntry{{Action: replacementInstanceAction, Params: map[string]string{"provider_id": "aws:///zone/i-n10"}}}
	if !ownerFoundInstance(inc, trail, "aws:///zone/i-n10") {
		t.Fatal("the recorded instance was not found")
	}
	if ownerFoundInstance(inc, trail, "aws:///zone/i-n11") {
		t.Fatal("an instance the owner did not record was accepted")
	}
	trail[0].DryRun = true
	if ownerFoundInstance(inc, trail, "aws:///zone/i-n10") {
		t.Fatal("a dry-run row was accepted")
	}
	plan := &types.RemoveFirstRecord{RemoveFirstPlan: cloud.RemoveFirstPlan{Phase: cloud.RemoveFirstDone,
		State: resizediff.WithInstance(nil, "gce://p/us-central1-a/n10")}, Outcome: types.RemoveFirstRestored}
	inc.RemoveFirst = plan
	if !ownerFoundInstance(inc, nil, "gce://p/us-central1-a/n10") {
		t.Fatal("the instance of a restored plan was not found")
	}
	plan.Outcome = types.RemoveFirstNeedsOperator
	if ownerFoundInstance(inc, nil, "gce://p/us-central1-a/n10") {
		t.Fatal("the instance of a plan left for an operator was accepted")
	}
}

// replaceUnderFollower opens an owner incident and, while the owner's
// replacement of n1's machine waits, a second incident of another class on
// n1, then runs the owner to VERIFYING. named is the instance the owner's
// replacement reports its pool's resize added. claimed has the second
// incident wait for the owner's repair before the machine goes; otherwise it
// is first assessed once the machine is gone. unpinned opens it while the
// Node cannot be read.
func replaceUnderFollower(t *testing.T, strategy recoverymode.Strategy, named string, claimed, unpinned bool) (*Controller, *sqlite.Store, *poolPlatform, *recordingNotifier, string, *types.Incident) {
	t.Helper()
	c, st, p, notifier := followerFixture(t, strategy, named)
	owner, follower := removeUnderFollower(t, c, st, p, claimed, unpinned)
	untilState(t, c, st, owner, func(inc *types.Incident) bool { return inc.State == types.StateVerifying })
	if waited := auditHas(trail(t, st, follower.ID), "wait-for-node-repair", ""); waited != claimed {
		t.Fatalf("follower waited for the owner's repair: %v, want %v%s", waited, claimed, dump(trail(t, st, follower.ID)))
	}
	return c, st, p, notifier, owner, follower
}

// followerFixture replaces nodes by strategy for incidents of two classes.
// named is the instance a remove-first replacement reports its pool's resize
// added. Each replacement waits for the platform's gate.
func followerFixture(t *testing.T, strategy recoverymode.Strategy, named string) (*Controller, *sqlite.Store, *poolPlatform, *recordingNotifier) {
	t.Helper()
	p := &poolPlatform{successorPlatform: newSuccessorPlatform(), named: named}
	p.gate = make(chan struct{})
	c, st, notifier := successorFixture(t, recoverymode.Automatic, p.successorPlatform, strategy)
	c.platform = p
	acceptFollowers(t, c)
	registerSuccessorAgent(t, st, 8)
	registerOldNode(t, st, 8, types.AcceleratorVendorNVIDIA)
	return c, st, p, notifier
}

// acceptFollowers has c repair incidents of class accelerator-fault as it
// repairs those of fell-off-bus.
func acceptFollowers(t *testing.T, c *Controller) {
	t.Helper()
	engine := c.runtimeConfig(context.Background()).Engine
	book, _ := engine.Playbook("cloud-replace")
	a, _ := engine.PolicyFor(types.ClassFellOffBus, "")
	b := a
	b.Name, b.Class = "accelerator-fault", types.ClassAcceleratorFault
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{book.Name: book}, []playbook.Policy{a, b})
	if err != nil {
		t.Fatal(err)
	}
	c.SetEngine(engine)
}

// removeUnderFollower opens the owner incident and the second incident, as
// replaceUnderFollower describes, and lets the owner's replacement remove
// n1's machine.
func removeUnderFollower(t *testing.T, c *Controller, st *sqlite.Store, p *poolPlatform, claimed, unpinned bool) (string, *types.Incident) {
	t.Helper()
	ctx := context.Background()
	owner := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
	untilState(t, c, st, owner, func(*types.Incident) bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.held > 0
	})
	if unpinned {
		p.mu.Lock()
		p.readErr = errors.New("connection refused")
		p.mu.Unlock()
	}
	if err := c.ingest(ctx, signal(types.ClassAcceleratorFault, "n1", "")); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	p.readErr = nil
	p.mu.Unlock()
	follower, err := st.GetOpenIncident(ctx, types.Target{Node: "n1"}, types.ClassAcceleratorFault)
	if err != nil {
		t.Fatal(err)
	}
	if claimed {
		untilState(t, c, st, follower.ID, func(*types.Incident) bool {
			return auditHas(trail(t, st, follower.ID), "wait-for-node-repair", "")
		})
	}
	close(p.gate)
	deadline := time.Now().Add(10 * time.Second)
	for !p.machineRemoved("n1") {
		if time.Now().After(deadline) {
			t.Fatal("the owner's replacement did not remove the machine")
		}
		time.Sleep(time.Millisecond)
	}
	return owner, follower
}

// verifyOwnerReplacement has newNode report its accelerators ready and the
// owner resolve on it.
func verifyOwnerReplacement(t *testing.T, c *Controller, st *sqlite.Store, owner, newNode string) {
	t.Helper()
	if newNode != successorNodeName {
		registerAgentAs(t, st, newNode, "uid-"+newNode)
	}
	reportFrom(t, st, newNode, "uid-"+newNode, types.AcceleratorVendorNVIDIA, types.AcceleratorReadinessReady)
	// Wait for the owner to end, not merely to leave VERIFYING: before the
	// report lands it may still be EXECUTING its replace step.
	if inc := untilState(t, c, st, owner, func(inc *types.Incident) bool { return inc.State.Halted() }); inc.State != types.StateResolved {
		t.Fatalf("owner state = %s%s", inc.State, dump(trail(t, st, owner)))
	}
}

// checkSuperseded checks that inc ended superseded by owner, which replaced
// its machine with newNode.
func checkSuperseded(t *testing.T, c *Controller, st *sqlite.Store, p *poolPlatform, notifier *recordingNotifier, owner string, inc *types.Incident, newNode string) {
	t.Helper()
	entries := trail(t, st, inc.ID)
	want := fmt.Sprintf("Incident %s replaced the machine of this node and resolved. This incident ends without a recovery of its own: its fault was on the removed machine. Replacement node: %s", owner, newNode)
	var end *types.AuditEntry
	for _, entry := range entries {
		if entry.ToState == types.StateSuperseded {
			end = entry
		}
	}
	if inc.State != types.StateSuperseded || end == nil || end.Action != machineReplacedAction || end.Result != want ||
		end.Params["owner_id"] != owner || end.Params["replacement_node"] != newNode {
		t.Fatalf("follower state = %s, want SUPERSEDED with %q%s", inc.State, want, dump(entries))
	}
	if inc.Target != (types.Target{Node: "n1"}) {
		t.Fatalf("follower target changed to %+v", inc.Target)
	}
	for _, id := range []string{owner, inc.ID} {
		if opened, closed := notifications(notifier, id, notify.EventOpened, ""), notifications(notifier, id, notify.EventResolved, ""); opened != 1 || closed != 1 {
			t.Fatalf("%s: %d opened and %d closing notifications, want 1 and 1", id, opened, closed)
		}
	}
	if n := notifications(notifier, inc.ID, notify.EventResolved, want); n != 1 {
		t.Fatalf("the closing notification does not say %q", want)
	}
	if n := replacements(p); n != 1 {
		t.Fatalf("%d replacements for two incidents on one node, want 1", n)
	}
	inc = waitSettled(t, c, st, inc.ID, func(inc *types.Incident) bool { return !cloudOperationUnsettled(inc) })
	if s := inc.Successor; s != nil && s.Outcome != types.SuccessorNotCreated {
		t.Fatalf("follower's planned successor ended %s, want %s", s.Outcome, types.SuccessorNotCreated)
	}
	report, err := c.RecoveryReport(context.Background(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if report.Incidents != 2 || report.Recovered != 1 || report.Superseded != 1 {
		t.Fatalf("report: %d incidents, %d recovered, %d superseded; want 2, 1 and 1", report.Incidents, report.Recovered, report.Superseded)
	}
}

// askProviderAgain ends the minute for which the controller keeps the
// provider's answer about id, so the next pass asks again.
func askProviderAgain(c *Controller, id string) {
	c.cloudAssessmentMu.Lock()
	if a := c.cloudAssessments[id]; a != nil {
		a.at = time.Now().Add(-time.Minute)
	}
	c.cloudAssessmentMu.Unlock()
	c.turns.mu.Lock()
	if e := c.turns.entries[id]; e != nil {
		e.at = time.Now().Add(-checkTurnAge)
	}
	c.turns.mu.Unlock()
}

// notifications counts the notifications of kind about id whose message is
// message, or any message when it is empty.
func notifications(r *recordingNotifier, id string, kind notify.EventKind, message string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, ev := range r.events {
		if ev.Incident != nil && ev.Incident.ID == id && ev.Kind == kind && (message == "" || ev.Message == message) {
			n++
		}
	}
	return n
}

// replacements counts the replacements the platform was asked for.
func replacements(p *poolPlatform) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.replacedBy) + len(p.plain)
}

// A person can close the owner without recording a repair. Only RESOLVED
// reaches the comparison of the two saved machine identities.
func TestFollowerWithUnconfirmedIdentityAfterOwnerEnds(t *testing.T) {
	for _, state := range types.IncidentStates() {
		t.Run(string(state), func(t *testing.T) {
			ctx := t.Context()
			c, st, notifier := walkFixture(t, false)
			owner := rigIncident()
			owner.ID, owner.State = "owner", state
			owner.CloudIdentity = &cloud.NodeIdentity{Node: "n1", NodeUID: "uid-1", BootID: "first"}
			if state == types.StateResolved {
				owner.State = types.StateNeedsHuman
			}
			// The claim is shared by Node UID, but the saved boot IDs differ.
			follower := rigIncident()
			follower.Class = types.ClassAcceleratorFault
			follower.CloudIdentity = &cloud.NodeIdentity{Node: "n1", NodeUID: "uid-1", BootID: "second"}
			var ownerID string
			if err := st.WithTx(ctx, func(tx store.Tx) error {
				for _, inc := range []*types.Incident{owner, follower} {
					if err := tx.CreateIncident(ctx, inc); err != nil {
						return err
					}
					var err error
					ownerID, err = tx.ClaimNodeRemediation(ctx, inc.Target.Node, repairNodeUID(inc), inc.ID, time.Now())
					if err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if ownerID != owner.ID {
				t.Fatalf("claimed owner = %s, want %s", ownerID, owner.ID)
			}
			// A manual resolution releases the claim. It can come after
			// holdForRepairOwner got the ID and before it reads the owner.
			if state == types.StateResolved {
				if err := c.ResolveIncident(ctx, owner.ID, "alice", "closed manually"); err != nil {
					t.Fatal(err)
				}
			}
			if err := c.verifyAfterOwnersReplacement(ctx, follower, ownerID); err != nil {
				t.Fatal(err)
			}
			sent := needsHuman(notifier)
			if state != types.StateResolved {
				if got := mustIncident(t, st, follower.ID); got.State != types.StateEvaluating || len(sent) != 0 {
					t.Fatalf("owner %s: follower %s, notices %q", state, got.State, sent)
				}
				return
			}
			const want = "Incident owner for node n1 ended, but KubeNeuron cannot confirm that it and this incident concern the same machine. Check whether node n1 still has the problem. Then run kubeneuronctl resolve inc-rig"
			if row := handoverRow(t, st, follower.ID, "quarantine"); row.Result != want || len(sent) != 1 || sent[0] != want {
				t.Fatalf("quarantine %q, notices %q, want %q in both", row.Result, sent, want)
			}
		})
	}
}

// A closed owner whose cloud work is not settled gives no answer yet, and one
// that ran in dry run replaced nothing: the follower's state does not change.
func TestFollowerIsNotDecidedByUnsettledOrDryRunOwner(t *testing.T) {
	for _, tc := range []struct {
		name  string
		set   func(owner *types.Incident)
		waits bool
	}{
		{"settled", func(*types.Incident) {}, false},
		{"dry run", func(owner *types.Incident) { owner.DryRun = true }, true},
		{"open successor", func(owner *types.Incident) { owner.Successor = &types.SuccessorRecord{} }, true},
		{"handed over", func(owner *types.Incident) {
			owner.Successor = &types.SuccessorRecord{Outcome: types.SuccessorHandedOver}
		}, true},
		{"needs an operator", func(owner *types.Incident) {
			owner.RemoveFirst = &types.RemoveFirstRecord{Outcome: types.RemoveFirstNeedsOperator}
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			c, st, notifier := walkFixture(t, false)
			owner := rigIncident()
			owner.ID, owner.State = "owner", types.StateResolved
			owner.CloudIdentity = &cloud.NodeIdentity{Node: "n1", NodeUID: "uid-1", BootID: "first"}
			tc.set(owner)
			follower := rigIncident()
			follower.Class = types.ClassAcceleratorFault
			follower.CloudIdentity = &cloud.NodeIdentity{Node: "n1", NodeUID: "uid-1", BootID: "second"}
			for _, inc := range []*types.Incident{owner, follower} {
				if err := st.CreateIncident(ctx, inc); err != nil {
					t.Fatal(err)
				}
			}
			if err := c.verifyAfterOwnersReplacement(ctx, follower, owner.ID); err != nil {
				t.Fatal(err)
			}
			want, notices := types.StateNeedsHuman, 1
			if tc.waits {
				want, notices = types.StateEvaluating, 0
			}
			if got := mustIncident(t, st, follower.ID); got.State != want || len(needsHuman(notifier)) != notices {
				t.Fatalf("follower %s, notices %q, want %s", got.State, needsHuman(notifier), want)
			}
		})
	}
}
