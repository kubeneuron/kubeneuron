// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// The machine reports its going from the moment the cloud starts the delete:
// agent-down, for one, comes before the cloud confirms it. A GKE pool under
// the cluster autoscaler refuses the delete after the machine reported so.
// What it reported is recorded on the replacement and opens nothing; once the
// refusal is recorded the machine is in service again, so what it reports
// next opens an incident of its own, and the hand-over to a person names what
// was recorded meanwhile.
func TestGKEAutoscaledPoolRefusedDeleteAfterTheMachineReported(t *testing.T) {
	g := newGKEPool()
	g.refuse = removefirst.ErrRefused
	c, st := gkeFixture(t, g)
	id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
	ctx := context.Background()
	var inWindow []error
	g.beforeDelete = func() {
		g.set(func(g *gkePool) { g.beforeDelete = nil })
		inWindow = append(inWindow, c.ingest(ctx, agentDown("n1")), c.ingest(ctx, agentDown("n1")))
	}
	inc, entries := reconcileUntil(t, c, st, id, endedOrHeld)
	for _, err := range inWindow {
		if err != nil {
			t.Fatal(err)
		}
	}
	if inc.State != types.StateNeedsHuman || inc.RemoveFirst.Outcome != types.RemoveFirstNotStarted {
		t.Fatalf("state = %s, record %+v; want the refused delete with a person%s", inc.State, inc.RemoveFirst, dump(entries))
	}
	got := replacedNodeSignals(t, st, id)
	if len(got) != 1 || got[0].Params["signal_class"] != "agent-down" || got[0].Params[removalParam] != removalUnconfirmed {
		t.Fatalf("recorded %+v, want agent-down once, before the delete was confirmed%s", got, dump(entries))
	}
	if want := "agent-down was reported for n1 while this incident was removing its machine, before the cloud confirmed the deletion. It is recorded here and no separate incident was opened"; got[0].Result != want {
		t.Errorf("result %q, want %q", got[0].Result, want)
	}
	if all := incidentsOn(t, st); len(all) != 1 {
		t.Fatalf("%d incidents, want only the replacement: %+v", len(all), all)
	}
	named := "Before the cloud confirmed the deletion of the machine, these signals from n1 were recorded on this incident and opened no incident of their own: agent-down."
	handover := lastEntry(entries, "quarantine")
	if handover == nil || strings.Count(handover.Result, named) != 1 {
		t.Fatalf("the hand-over does not name agent-down once%s", dump(entries))
	}
	if !c.notifier.(*recordingNotifier).hasMessage(named) {
		t.Errorf("the notification does not name agent-down: %+v", c.notifier.(*recordingNotifier).events)
	}

	if err := c.ingest(ctx, agentDown("n1")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetOpenIncident(ctx, types.Target{Node: "n1"}, types.ClassAgentDown); err != nil {
		t.Fatalf("agent-down after the refusal opened nothing: %v", err)
	}
}

// The controller ends between the record and the delete. The restarted
// controller cannot tell whether the delete was sent: the record stays open
// and the machine's signals are recorded on the replacement until the hour
// after the record, when the incident goes to a person with them named. From
// then on they open incidents of their own.
func TestGKEAutoscaledPoolRestartBetweenTheRecordAndTheDeleteTakesTheSignals(t *testing.T) {
	g := newGKEPool()
	g.holdAt = holdBeforeDelete
	c, st := gkeFixture(t, g)
	id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
	crashWhen(t, c, st, id, func(*types.Incident) bool { return g.reached() })
	c = restartWith(t, c, st, g)
	ctx := context.Background()
	for _, sig := range []types.Signal{agentDown("n1"), signal(types.ClassFellOffBus, "n1", "")} {
		if err := c.ingest(ctx, sig); err != nil {
			t.Fatal(err)
		}
	}
	inc := mustIncident(t, st, id)
	if !inc.RemoveFirst.Open() || inc.RemoveFirst.Phase != cloud.RemoveFirstDeleting {
		t.Fatalf("record %+v, want it open", inc.RemoveFirst)
	}
	got := replacedNodeSignals(t, st, id)
	if len(got) != 2 || got[0].Params[removalParam] != removalUnconfirmed || got[1].Params[removalParam] != removalUnconfirmed {
		t.Fatalf("recorded %+v, want agent-down and the fault, before the delete was confirmed", got)
	}
	if want := "fell-off-bus was reported again for n1 while this incident was removing its machine, before the cloud confirmed the deletion. It is recorded here and does not count as a recurrence"; got[1].Result != want {
		t.Errorf("result %q, want %q", got[1].Result, want)
	}
	if all := incidentsOn(t, st); len(all) != 1 {
		t.Fatalf("%d incidents, want only the replacement: %+v", len(all), all)
	}
	if after := mustIncident(t, st, id); after.SignalSeen != inc.SignalSeen {
		t.Errorf("signals %d, want %d: the fault counted", after.SignalSeen, inc.SignalSeen)
	}

	inc.RemoveFirst.PlannedAt = time.Now().Add(-removeFirstDeadline)
	if err := st.UpdateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	inc, entries := reconcileUntil(t, c, st, id, endedOrHeld)
	if inc.State != types.StateNeedsHuman || inc.RemoveFirst.Outcome != types.RemoveFirstNeedsOperator {
		t.Fatalf("state = %s, record %+v; want it with a person%s", inc.State, inc.RemoveFirst, dump(entries))
	}
	named := "these signals from n1 were recorded on this incident and opened no incident of their own: agent-down, fell-off-bus."
	if !anyEntryHas(entries, named) {
		t.Fatalf("the hand-over does not name the signals%s", dump(entries))
	}
	if err := c.ingest(ctx, agentDown("n1")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetOpenIncident(ctx, types.Target{Node: "n1"}, types.ClassAgentDown); err != nil {
		t.Fatalf("agent-down with the incident at a person opened nothing: %v", err)
	}
}

func anyEntryHas(entries []*types.AuditEntry, text string) bool {
	for _, e := range entries {
		if strings.Contains(e.Result, text) || strings.Contains(e.Params[types.AuditDetailParam], text) {
			return true
		}
	}
	return false
}

// From the record of the delete until the cloud confirms it, the machine's
// signals are recorded on the replacement as after the delete, marked as
// recorded before the confirmation: a targeted delete and a GKE plan alike,
// with the machine's Node, Ready or not, or with no Node of its name.
func TestSignalOfAMachineBeingRemovedIsRecordedOnItsReplacement(t *testing.T) {
	removals := map[string]func() *types.Incident{
		"targeted delete": func() *types.Incident {
			return removingFirst(types.StateExecuting, 1, cloud.RemoveFirstDeleting, "", machineOf("node-a", "uid-a"), "i-uid-a")
		},
		"targeted delete, after a restart": func() *types.Incident {
			return removingFirst(types.StateEvaluating, 1, cloud.RemoveFirstDeleting, "", machineOf("node-a", "uid-a"), "i-uid-a")
		},
		"GKE plan": func() *types.Incident {
			return removingFirst(types.StateExecuting, 0, cloud.RemoveFirstDeleting, "", cloud.NodeIdentity{}, "i-uid-a")
		},
	}
	for removal, incident := range removals {
		for _, node := range []string{"Ready", "not ready", "deleted"} {
			t.Run(removal+", Node "+node, func(t *testing.T) {
				inc := incident()
				c, st, rec, m := replacedNodeFixture(t, inc)
				m.notReady = map[string]bool{"node-a": node == "not ready"}
				if node == "deleted" {
					m.uids = map[string]string{}
				}
				ctx := context.Background()
				own := signal(types.ClassFellOffBus, "node-a", "")
				for _, sig := range []types.Signal{agentDown("node-a"), agentDown("node-a"), own} {
					if err := c.ingest(ctx, sig); err != nil {
						t.Fatal(err)
					}
				}
				if all := incidentsOn(t, st); len(all) != 1 {
					t.Fatalf("%d incidents, want only the replacement: %+v", len(all), all[1:])
				}
				if len(rec.events) != 0 {
					t.Fatalf("notified %+v, want nothing", rec.events)
				}
				after := mustIncident(t, st, inc.ID)
				if after.SignalSeen != inc.SignalSeen || !after.LastSignalAt.Equal(inc.LastSignalAt) || after.State != inc.State {
					t.Errorf("the replacement changed: signals %d, state %s", after.SignalSeen, after.State)
				}
				when := "while this incident was removing its machine, before the cloud confirmed the deletion"
				uid, deleted := "uid-a", ""
				if node == "deleted" {
					when = "after its Node was deleted, while this incident was removing its machine and before the cloud confirmed the deletion"
					uid, deleted = "", "deleted"
				}
				want := []string{
					"agent-down was reported for node-a " + when + ". It is recorded here and no separate incident was opened",
					"fell-off-bus was reported again for node-a " + when + ". It is recorded here and does not count as a recurrence",
				}
				got := replacedNodeSignals(t, st, inc.ID)
				if len(got) != len(want) {
					t.Fatalf("%d recorded signals, want agent-down and the fault once each: %+v", len(got), got)
				}
				for i, e := range got {
					if e.Params[removalParam] != removalUnconfirmed || e.Params["signal_node_uid"] != uid || e.Params["signal_node"] != deleted {
						t.Errorf("recorded as %+v", e.Params)
					}
					if e.Result != want[i] {
						t.Errorf("result %q, want %q", e.Result, want[i])
					}
				}
				if !c.RemovedMachineOf(ctx, "node-a") {
					t.Error("the alerts of the deleted Node do not go to the incident removing its machine")
				}
			})
		}
	}
}

// Once the cloud confirms the delete, the signals are recorded as after the
// removal, without the mark; one recorded before stays as it was.
func TestSignalAfterTheConfirmedDeleteIsNoLongerMarked(t *testing.T) {
	inc := removingFirst(types.StateExecuting, 1, cloud.RemoveFirstDeleting, "", machineOf("node-a", "uid-a"), "i-uid-a")
	c, st, _, _ := replacedNodeFixture(t, inc)
	ctx := context.Background()
	if err := c.ingest(ctx, agentDown("node-a")); err != nil {
		t.Fatal(err)
	}
	inc = mustIncident(t, st, inc.ID)
	inc.RemoveFirst.Phase, inc.RemoveFirst.Outcome = cloud.RemoveFirstDone, types.RemoveFirstDeleteConfirmed
	if err := st.UpdateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	if err := c.ingest(ctx, eccAlert("node-a", "GPU-1")); err != nil {
		t.Fatal(err)
	}
	got := replacedNodeSignals(t, st, inc.ID)
	if len(got) != 2 || got[0].Params[removalParam] != removalUnconfirmed || got[1].Params[removalParam] != "" ||
		got[1].Result != "ecc-dbe was reported for node-a after this incident removed its machine. It is recorded here and no separate incident was opened" {
		t.Fatalf("recorded %+v", got)
	}
	if h := c.withRemovingSignals(ctx, inc, handover{What: "x"}); h.What != "x" {
		t.Errorf("the hand-over after the confirmed delete names the signals: %q", h.What)
	}
}

// RemovedMachineOf hands the alerts of a deleted Node to an incident removing
// its machine only while automation works on it.
func TestRemovedMachineOfWhileTheDeleteIsUnconfirmed(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		inc  *types.Incident
		want bool
	}{
		{"being sent", removingFirst(types.StateExecuting, 1, cloud.RemoveFirstDeleting, "", machineOf("node-a", "uid-a"), "i-uid-a"), true},
		{"GKE plan deleting", removingFirst(types.StateExecuting, 0, cloud.RemoveFirstDeleting, "", cloud.NodeIdentity{}, "i-uid-a"), true},
		{"growing", removingFirst(types.StateExecuting, 1, removefirst.PhaseGrowing, "", machineOf("node-a", "uid-a"), "i-uid-a"), false},
		{"refused", removingFirst(types.StateEvaluating, 1, cloud.RemoveFirstDeleting, types.RemoveFirstNotStarted, machineOf("node-a", "uid-a"), "i-uid-a"), false},
		{"with a person", removingFirst(types.StateNeedsHuman, 1, cloud.RemoveFirstDeleting, "", machineOf("node-a", "uid-a"), "i-uid-a"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := time.Now().Add(-time.Minute)
			tc.inc.UpdatedAt, tc.inc.StateChangedAt = at, at
			c, _, _, _ := replacedNodeFixture(t, tc.inc)
			if got := c.RemovedMachineOf(ctx, "node-a"); got != tc.want {
				t.Errorf("RemovedMachineOf = %v, want %v", got, tc.want)
			}
		})
	}
}
