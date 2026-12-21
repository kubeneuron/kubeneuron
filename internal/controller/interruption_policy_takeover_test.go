// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func TestQueuedInterruptionKeepsWarningPolicyAndExistingCordon(t *testing.T) {
	checkInterruptionWarningPolicy(t, false)
}

func TestNodeInterruptionKeepsWarningPolicyAndExistingCordon(t *testing.T) {
	checkInterruptionWarningPolicy(t, true)
}

// An interruption linked to a replacement still follows the installation's
// policy for warning workloads. The cordon belongs to the replacement.
func checkInterruptionWarningPolicy(t *testing.T, fromNode bool) {
	t.Helper()
	for _, tc := range []struct {
		name            string
		mode            recoverymode.Mode
		requireApproval bool
		warnings        int
	}{
		{"Approval", recoverymode.Approval, false, 1},
		{"Approval with custom warning", recoverymode.Approval, true, 0},
		{"Automatic", recoverymode.Automatic, false, 1},
		{"DryRun", recoverymode.DryRun, false, 0},
		{"no policy", "", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			c, st, q, owner := takeoverFixture(t, cloud.RemoveFirstDeleting)
			var engine *playbook.Engine
			switch tc.mode {
			case "":
				var err error
				engine, err = playbook.NewEngine(map[string]*playbook.Playbook{}, nil)
				if err != nil {
					t.Fatal(err)
				}
			case recoverymode.Automatic:
				engine = interruptionEngine(t, tc.mode, autoSettings())
			default:
				engine = interruptionEngine(t, tc.mode, nil)
			}
			if tc.requireApproval {
				book, ok := engine.Playbook("interruption")
				if !ok {
					t.Fatal("missing interruption playbook")
				}
				book.Steps[0].Approval = "required"
			}
			c.mutateRuntimeConfig(func(rc *RuntimeConfig) { rc.Engine = engine })
			node := owner.Target.Node
			if err := q.CordonForOwner(ctx, node, owner.ID, "replacement"); err != nil {
				t.Fatal(err)
			}
			var queuedKey string
			if fromNode {
				q.announce(spotTaint(*owner.CloudIdentity))
			} else {
				notice := queuedSpot(node)
				queuedKey = notice.Key
				q.deliver(notice)
			}
			c.pollInterruptions(ctx)
			id := interruptionIncident(t, st, node).ID
			advanceResponse(t, c, st, id)
			if q.requests["trainer"] != tc.warnings || len(q.requests) != tc.warnings {
				t.Fatalf("got checkpoint requests %v, want %d for trainer", q.requests, tc.warnings)
			}
			if state := mustIncident(t, st, id).State; (state == types.StateAwaitingApproval) != tc.requireApproval {
				t.Fatalf("warning requires approval=%v, state=%s", tc.requireApproval, state)
			}
			if fromNode && q.attempts != 0 {
				t.Fatal("a Node warning triggered a queue acknowledgement")
			}
			if !fromNode && !q.wasAcked(queuedKey) {
				t.Fatal("queued warning was not acknowledged")
			}
			endIncident(t, st, owner.ID, types.StateResolved, 0)
			c.pollInterruptions(ctx)
			if mustIncident(t, st, id).State.Terminal() {
				t.Fatal("resolving the replacement ended the warning on a live machine")
			}
			delete(q.uids, node)
			c.pollInterruptions(ctx)
			if state := mustIncident(t, st, id).State; state != types.StateResolved {
				t.Fatalf("interrupt response still %s", state)
			}
			if rows := q.cordoned(); len(rows) != 1 || rows[0] != node+"/"+owner.ID || len(q.released) != 0 {
				t.Fatalf("cordons %v, releases %v", rows, q.released)
			}
		})
	}
}

// A Node health condition is still a fault on the machine being removed.
// Only an interruption notice gets its own workload response.
func TestRemovingSignalFromNodeHealthKeepsItsOwnNotice(t *testing.T) {
	pin := machineOf("node-a", "uid-a")
	owner := removingFirst(types.StateExecuting, 1, cloud.RemoveFirstDeleting, "", pin, pin.InstanceID)
	c, st, rec, m := replacedNodeFixture(t, owner)
	clock := &fakeClock{now: time.Now()}
	plat := &healthPlatform{clock: clock}
	c.platform = struct {
		*healthPlatform
		*machines
	}{plat, m}
	c.checkpointNow = clock.Now
	snapshot := nvidiaNode(clock, pin.Node, "NvidiaXID48Error")
	snapshot.UID = pin.NodeUID
	plat.set(snapshot)
	for range 3 {
		c.pollNodeHealth(t.Context())
		clock.Advance(10 * time.Second)
	}
	rows := replacedNodeSignals(t, st, owner.ID)
	if len(rows) != 1 || rows[0].Params["signal_class"] != "ecc-dbe" || rows[0].Params[removalParam] != removalUnconfirmed {
		t.Fatalf("want one unconfirmed ecc-dbe record on the replacement, got %+v", rows)
	}
	if len(incidentsOn(t, st)) != 1 || len(rec.events) != 1 ||
		notifications(rec, owner.ID, notify.EventActionTaken, removalNoticeText("ecc-dbe", pin.Node)) != 1 {
		t.Fatalf("want only the replacement and its action_taken notice, got %+v", rec.events)
	}
}

// Only a signal with a response of its own is missing from the list of
// signals that opened no incident. Keep the other faults on that machine.
func TestInterruptionHandoverNamesOnlyUnlinkedSignals(t *testing.T) {
	ctx := t.Context()
	c, st, q, owner := takeoverFixture(t, cloud.RemoveFirstDeleting)
	q.deliver(queuedSpot(owner.Target.Node))
	c.pollInterruptions(ctx)
	id := interruptionIncident(t, st, owner.Target.Node).ID
	rows := replacedNodeSignals(t, st, owner.ID)
	if len(rows) != 1 || rows[0].Params["interruption_incident"] != id {
		t.Fatalf("want a signal linked to incident %s, got %+v", id, rows)
	}
	h := handover{What: "Check the replacement."}
	if got := c.withRemovingSignals(ctx, owner, h); got.What != h.What {
		t.Fatalf("linked interruption alone changed the hand-over: %q", got.What)
	}
	fault := agentDown(owner.Target.Node)
	// A source cannot supply the controller's link to hide a fault.
	fault.Evidence["interruption_incident"] = id
	if err := c.ingest(ctx, fault); err != nil {
		t.Fatal(err)
	}
	rows = replacedNodeSignals(t, st, owner.ID)
	if len(rows) != 2 || rows[1].Params["interruption_incident"] != "" {
		t.Fatalf("want a separate unlinked agent-down record, got %+v", rows)
	}
	got := c.withRemovingSignals(ctx, owner, h)
	if !strings.Contains(got.What, "opened no incident of their own: agent-down.") ||
		strings.Contains(got.What, string(types.ClassCloudInterruption)) {
		t.Fatalf("want only agent-down in the hand-over, got %q", got.What)
	}
}

func TestInterruptionHandoverKeepsAnUnlinkedInterruption(t *testing.T) {
	ctx := t.Context()
	c, st, q, owner := takeoverFixture(t, cloud.RemoveFirstDeleting)
	n := queuedSpot(owner.Target.Node)
	q.deliver(n)
	// The Node disappears between mapping the notice and reading the
	// machine. The replacement records the signal without a response.
	delete(q.uids, n.Node)
	c.pollInterruptions(ctx)
	rows := replacedNodeSignals(t, st, owner.ID)
	if len(incidentsOn(t, st)) != 1 || len(rows) != 1 || rows[0].Params["interruption_incident"] != "" {
		t.Fatalf("want only an unlinked signal on the replacement, got %+v", rows)
	}
	got := c.withRemovingSignals(ctx, owner, handover{What: "Check the replacement."})
	if !strings.Contains(got.What, "opened no incident of their own: cloud-interruption.") {
		t.Fatalf("want the unlinked interruption in the hand-over, got %q", got.What)
	}
}
