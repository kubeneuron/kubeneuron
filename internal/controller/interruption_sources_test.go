// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/interruption"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A Node taint and an EventBridge warning have different keys and different
// representations of the machine ID, even for one Spot interruption.
func spotTaint(pin cloud.NodeIdentity) interruption.Notice {
	return interruption.FromNode(interruption.Node{
		Name: pin.Node, ProviderID: pin.ProviderID,
		Taints: []interruption.Taint{{Key: "aws-node-termination-handler/spot-itn", Value: "event-1"}},
	})[0]
}

func TestInterruptionSourcesShareResponse(t *testing.T) {
	for _, tc := range []struct {
		name                string
		nodePass, queuePass int
		restart             bool
	}{
		{"Node only", 1, 0, false},
		{"queue only", 0, 1, false},
		{"same poll", 1, 1, false},
		{"Node then queue", 1, 2, false},
		{"queue then Node", 2, 1, false},
		{"Node restart queue", 1, 2, true},
		{"queue restart Node", 2, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			c, st, q, owner := takeoverFixture(t, cloud.RemoveFirstDeleting)
			n := spotTaint(*owner.CloudIdentity)
			event := queuedSpot(n.Node)
			rec := c.notifier.(*recordingNotifier)
			for pass := 1; pass <= 3; pass++ {
				if pass == 2 && tc.restart {
					c = restartWith(t, c, st, q)
					c.notifier = rec
				}
				if pass == tc.nodePass {
					q.announce(n)
				}
				if pass == tc.queuePass {
					q.deliver(event)
				}
				c.pollInterruptions(ctx)
			}
			var kinds []string
			for _, ev := range rec.events {
				kinds = append(kinds, string(ev.Kind))
			}
			t.Logf("notifications %v, receipts %d, incidents %d", kinds, takeoverReceipts(t, st, owner), len(incidentsOn(t, st)))
			if len(rec.events) != 1 || rec.events[0].Kind != notify.EventOpened || !strings.Contains(rec.events[0].Message, owner.ID) {
				t.Fatal("want one opening naming the replacement and no action_taken")
			}
			response := interruptionIncident(t, st, n.Node)
			if len(incidentsOn(t, st)) != 2 || len(replacedNodeSignals(t, st, owner.ID)) != 1 || response.State.Terminal() {
				t.Fatal("want one active response and one signal on the replacement")
			}
			items, err := c.interruptionNotices(ctx, response)
			if err != nil {
				t.Fatal(err)
			}
			sources := map[string]bool{}
			for _, item := range items {
				if item.Replacement != owner.ID || item.Once != (item.Source == event.Source) || sources[item.Source] {
					t.Fatalf("incorrect link, lifetime or repeated source: %+v", item)
				}
				sources[item.Source] = true
			}
			rows := 0
			for _, entry := range trail(t, st, response.ID) {
				if entry.Action == InterruptionAction {
					rows++
					if strings.Contains(entry.Params["interruption"], n.Key) || strings.Contains(entry.Params["interruption"], event.Key) {
						t.Fatal("raw source key in the linked response")
					}
				}
			}
			if rows != len(items) {
				t.Fatal("restart changed the first observation of a repeated notice")
			}
			if sources[n.Source] != (tc.nodePass > 0) || sources[event.Source] != (tc.queuePass > 0) {
				t.Fatalf("wrong sources: %v", sources)
			}
			if q.pending(event.Key) || q.wasAcked(event.Key) != (tc.queuePass > 0) || takeoverReceipts(t, st, owner) != q.attempts || q.attempts > 1 {
				t.Fatal("want one acknowledgement and receipt for each queue delivery only")
			}
			// Removing the taint must end a Node-only response. The queue's
			// warning, when present, remains in effect.
			q.announce()
			c.pollInterruptions(ctx)
			if mustIncident(t, st, response.ID).State.Terminal() != (tc.queuePass == 0) {
				t.Fatal("the response lost track of which source remains in force")
			}
		})
	}
}

func TestInterruptionSourcesSeparateMachines(t *testing.T) {
	for _, phase := range []cloud.RemoveFirstPhase{cloud.RemoveFirstDeleting, cloud.RemoveFirstPlanned} {
		t.Run(string(phase), func(t *testing.T) {
			ctx := t.Context()
			c, st, q, owner := takeoverFixture(t, phase)
			old := spotTaint(*owner.CloudIdentity)
			q.announce(old)
			c.pollInterruptions(ctx)
			first := interruptionIncident(t, st, old.Node)
			// A new machine has the same Node name and taint value. The first
			// poll must close the old response, the next must handle the new one.
			pin := machineOf(old.Node, "new")
			q.uids[old.Node] = pin.NodeUID
			if err := st.UpsertNode(ctx, &types.Node{Name: pin.Node, UID: pin.NodeUID}); err != nil {
				t.Fatal(err)
			}
			next := spotTaint(pin)
			if next.Key != old.Key {
				t.Fatal("test needs a repeated taint key")
			}
			q.announce(next)
			c.pollInterruptions(ctx)
			c.pollInterruptions(ctx)
			second, err := st.GetOpenIncident(ctx, first.Target, first.Class)
			if err != nil {
				t.Fatal(err)
			}
			if first.ID == second.ID || mustIncident(t, st, first.ID).State != types.StateResolved || second.CloudIdentity == nil || second.CloudIdentity.ProviderID != pin.ProviderID {
				t.Fatal("second machine inherited the previous interruption")
			}
			records, err := c.interruptionNotices(ctx, second)
			if err != nil || len(records) != 1 || interruptionOwner(records) != "" {
				t.Fatalf("new occupant joined old replacement: %+v, %v", records, err)
			}
			rec := c.notifier.(*recordingNotifier)
			if notifications(rec, first.ID, notify.EventOpened, "") != 1 || notifications(rec, second.ID, notify.EventOpened, "") != 1 {
				t.Fatal("want a separate opening for each machine")
			}
			if len(q.released) != 0 {
				t.Fatal("released a cordon on the new occupant")
			}
		})
	}
}

func TestNodeInterruptionRequiresMatchingMachine(t *testing.T) {
	c, st, q, owner := takeoverFixture(t, cloud.RemoveFirstDeleting)
	pin := *owner.CloudIdentity
	n := spotTaint(pin)
	q.announce(n)
	q.err = errors.New("cannot verify identity")
	c.pollInterruptions(t.Context())
	if len(incidentsOn(t, st)) != 1 || len(replacedNodeSignals(t, st, owner.ID)) != 0 {
		t.Fatal("an unreadable identity was treated as an independent interruption")
	}
	q.err = nil
	stale := n
	stale.InstanceID = "aws:///other/" + pin.InstanceID
	q.announce(stale)
	c.pollInterruptions(t.Context())
	if len(incidentsOn(t, st)) != 1 || len(replacedNodeSignals(t, st, owner.ID)) != 0 {
		t.Fatal("a different provider identity was attached to the replacement")
	}
	q.announce(n)
	c.pollInterruptions(t.Context())
	if len(incidentsOn(t, st)) != 2 || len(replacedNodeSignals(t, st, owner.ID)) != 1 {
		t.Fatal("a stale notice prevented a matching one from opening")
	}
}

// A workload warned from one source must not be asked again when the other
// source joins after restart. Nor may a new notice wake a repair step.
func TestInterruptionSourcesKeepWarningAcrossRestart(t *testing.T) {
	for _, nodeFirst := range []bool{true, false} {
		t.Run(map[bool]string{true: "Node first", false: "queue first"}[nodeFirst], func(t *testing.T) {
			ctx := t.Context()
			c, st, q, owner := takeoverFixture(t, cloud.RemoveFirstDeleting)
			node := spotTaint(*owner.CloudIdentity)
			event := queuedSpot(node.Node)
			for pass := 1; pass <= 2; pass++ {
				if pass == 2 {
					c = restartWith(t, c, st, q)
					c.mutateRuntimeConfig(func(rc *RuntimeConfig) { rc.Checkpoint = enabledPolicy() })
				}
				if (pass == 1) == nodeFirst {
					q.announce(node)
				} else {
					q.deliver(event)
				}
				c.pollInterruptions(ctx)
				response := interruptionIncident(t, st, node.Node)
				advanceResponse(t, c, st, response.ID)
				if q.requests["trainer"] != 1 || len(q.requests) != 1 || len(q.cordoned()) != 0 || len(q.released) != 0 || len(incidentsOn(t, st)) != 2 {
					t.Fatalf("pass %d: requests %v, cordons %v, releases %v", pass, q.requests, q.cordoned(), q.released)
				}
			}
		})
	}
}

func TestNodeInterruptionAfterRemoval(t *testing.T) {
	c, st, q, owner := takeoverFixture(t, cloud.RemoveFirstDone)
	node := spotTaint(*owner.CloudIdentity)
	q.announce(node)
	c.pollInterruptions(t.Context())
	if len(incidentsOn(t, st)) != 1 || len(replacedNodeSignals(t, st, owner.ID)) != 1 || len(c.notifier.(*recordingNotifier).events) != 0 || takeoverReceipts(t, st, owner) != 0 || q.attempts != 0 {
		t.Fatal("want only a signal on the replacement after confirmation")
	}
}

// Even if a provider is not configured the Node can carry a warning.
func TestNodeInterruptionWithoutCloudIdentity(t *testing.T) {
	c, st, q, owner := takeoverFixture(t, cloud.RemoveFirstPlanned)
	q.err = errors.New("no cloud provider is configured")
	q.announce(spotTaint(*owner.CloudIdentity))
	c.pollInterruptions(t.Context())
	response := interruptionIncident(t, st, owner.Target.Node)
	notices, err := c.interruptionNotices(t.Context(), response)
	if err != nil || len(notices) != 1 || interruptionOwner(notices) != "" || response.CloudIdentity != nil {
		t.Fatalf("want an ordinary announcement on an unpinned Node, got %+v, %v", notices, err)
	}
}

func TestNodeInterruptionRestartAfterHandover(t *testing.T) {
	ctx := t.Context()
	c, st, q, owner := takeoverFixture(t, cloud.RemoveFirstDeleting)
	node := spotTaint(*owner.CloudIdentity)
	q.announce(node)
	c.pollInterruptions(ctx)
	first := interruptionIncident(t, st, node.Node)
	endIncident(t, st, owner.ID, types.StateNeedsHuman, 0)
	c.pollInterruptions(ctx)
	if mustIncident(t, st, first.ID).State.Terminal() {
		t.Fatal("a handover ended the warning on a live machine")
	}
	endIncident(t, st, owner.ID, types.StateResolved, 0)
	c.pollInterruptions(ctx)
	if mustIncident(t, st, first.ID).State.Terminal() {
		t.Fatal("resolving the replacement ended the warning on a live machine")
	}
	endIncident(t, st, first.ID, types.StateResolved, 0)
	c = restartWith(t, c, st, q)
	c.pollInterruptions(ctx)
	if len(incidentsOn(t, st)) != 2 || len(c.notifier.(*recordingNotifier).events) != 0 {
		t.Fatal("the same taint opened another incident after handover and restart")
	}
}

// A bare maintenance taint says nothing about the next maintenance window.
// Do not give it the durable suppression of a provider's event ID.
func TestNodeInterruptionBareTaintCanRecur(t *testing.T) {
	ctx := t.Context()
	c, st, q, owner := takeoverFixture(t, cloud.RemoveFirstDeleting)
	pin := owner.CloudIdentity
	node := interruption.FromNode(interruption.Node{
		Name: pin.Node, ProviderID: pin.ProviderID,
		Taints: []interruption.Taint{{Key: "cloud.google.com/impending-node-termination"}},
	})[0]
	q.announce(node)
	c.pollInterruptions(ctx)
	first := interruptionIncident(t, st, node.Node)
	if first.State.Terminal() {
		t.Fatal("the first maintenance window needs a response")
	}
	q.announce()
	c.pollInterruptions(ctx)
	if mustIncident(t, st, first.ID).State != types.StateResolved {
		t.Fatal("the first maintenance window did not end")
	}
	c = restartWith(t, c, st, q)
	q.announce(node)
	c.pollInterruptions(ctx)
	inc, err := st.GetOpenIncident(ctx, first.Target, first.Class)
	if err != nil || inc.ID == first.ID || len(incidentsOn(t, st)) != 3 {
		t.Fatalf("new window was silently suppressed: %v", err)
	}
}

func TestNodeInterruptionReceiptIsBoundToEventAndMachine(t *testing.T) {
	c, st, q, owner := takeoverFixture(t, cloud.RemoveFirstDeleting)
	pin := *owner.CloudIdentity
	node := spotTaint(pin)
	event := nodeWarningMark(node, &pin)
	if event.field != "node_event" || len(event.digest) != 64 {
		t.Fatal("node event receipt missing")
	}
	other := machineOf(pin.Node, "second")
	if event == nodeWarningMark(spotTaint(other), &other) {
		t.Fatal("same taint key on a different machine got the same receipt")
	}
	changed := node
	changed.Key += "-next"
	if event == nodeWarningMark(changed, &pin) {
		t.Fatal("new taint event got the same receipt")
	}
	q.announce(node)
	c.pollInterruptions(t.Context())
	response := interruptionIncident(t, st, node.Node)
	for _, entry := range trail(t, st, response.ID) {
		if entry.Action != InterruptionAction {
			continue
		}
		if entry.Params["node_event"] != event.digest || strings.Contains(entry.Params["interruption"], pin.ProviderID) || strings.Contains(entry.Params["interruption"], node.Key) {
			t.Fatal("linked notice has the wrong receipt or contains a raw key")
		}
		return
	}
	t.Fatal("linked notice missing")
}

// If two maintenance windows are separated only while the controller is
// down, there is no way to tell a new window from the previous taint.
func TestNodeInterruptionBareTaintOnRestart(t *testing.T) {
	ctx := t.Context()
	c, st, q, owner := takeoverFixture(t, cloud.RemoveFirstDeleting)
	pin := owner.CloudIdentity
	node := interruption.FromNode(interruption.Node{
		Name: pin.Node, ProviderID: pin.ProviderID,
		Taints: []interruption.Taint{{Key: "cloud.google.com/impending-node-termination"}},
	})[0]
	q.announce(node)
	c.pollInterruptions(ctx)
	previous := interruptionIncident(t, st, node.Node)
	endIncident(t, st, owner.ID, types.StateResolved, 0)
	c.pollInterruptions(ctx)
	if mustIncident(t, st, previous.ID).State.Terminal() {
		t.Fatal("resolving the replacement ended the warning on a live machine")
	}
	endIncident(t, st, previous.ID, types.StateResolved, 0)
	for restart := 1; restart <= 2; restart++ {
		for range 3 {
			c.pollInterruptions(ctx)
		}
		if len(incidentsOn(t, st)) != restart+1 {
			t.Fatal("persistent taint reopened without a restart")
		}
		c = restartWith(t, c, st, q)
		for range 3 {
			c.pollInterruptions(ctx)
		}
		next := interruptionIncident(t, st, node.Node)
		records, err := c.interruptionNotices(ctx, next)
		if err != nil || len(records) != 1 || interruptionOwner(records) != "" || len(incidentsOn(t, st)) != restart+2 {
			t.Fatalf("restart %d: want one new ordinary response, got %v (%v)", restart, records, err)
		}
		actions, results := trailActions(t, st, next.ID)
		detail := strings.Join(results, "\n")
		if count(actions, InterruptionAction) != 1 || !strings.Contains(detail, previous.ID) || !strings.Contains(detail, "may be the same warning") || strings.Contains(detail, pin.ProviderID) {
			t.Errorf("restart %d: missing or incorrect warning about the previous incident: %s", restart, detail)
		}
		if restart == 1 {
			// Resolve while the taint remains. Still no reopening in this process.
			endIncident(t, st, next.ID, types.StateResolved, 0)
		}
		previous = next
	}
	// An open response remains responsible for its own cordon after a restart.
	c = restartWith(t, c, st, q)
	c.pollInterruptions(ctx)
	if next := interruptionIncident(t, st, node.Node); next.ID != previous.ID || len(incidentsOn(t, st)) != 4 {
		t.Fatal("restart duplicated an open response")
	}
	q.announce()
	c.pollInterruptions(ctx)
	q.announce(node)
	c.pollInterruptions(ctx)
	latest := interruptionIncident(t, st, node.Node)
	_, results := trailActions(t, st, latest.ID)
	if latest.ID == previous.ID || strings.Contains(strings.Join(results, "\n"), "may be the same warning") {
		t.Fatal("an observed clear separates two windows")
	}
}

func TestInterruptionOtherSourceAfterHandover(t *testing.T) {
	checkLinkedSources(t, false)
}

func TestInterruptionOtherSourceAfterResolution(t *testing.T) {
	checkLinkedSources(t, true)
}

func checkLinkedSources(t *testing.T, resolve bool) {
	t.Helper()
	for _, nodeFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("node-first=%t", nodeFirst), func(t *testing.T) {
			ctx := t.Context()
			c, st, q, owner := takeoverFixture(t, cloud.RemoveFirstDeleting)
			node := spotTaint(*owner.CloudIdentity)
			event := queuedSpot(node.Node)
			if nodeFirst {
				q.announce(node)
			} else {
				q.deliver(event)
			}
			c.pollInterruptions(ctx)
			id := interruptionIncident(t, st, node.Node).ID
			// The plan is closed for automation, without confirmed removal.
			current := mustIncident(t, st, owner.ID)
			current.State, current.RemoveFirst.Outcome = types.StateNeedsHuman, types.RemoveFirstNeedsOperator
			if err := st.UpdateIncident(ctx, current); err != nil {
				t.Fatal(err)
			}
			if resolve {
				if _, _, err := c.ResolveSettledCloudOperation(ctx, owner.ID, "person", "kept the machine", 0, "settle"); err != nil {
					t.Fatal(err)
				}
			}
			entries := len(trail(t, st, owner.ID))
			c = restartWith(t, c, st, q)
			if nodeFirst {
				q.deliver(event)
			} else {
				q.announce(node)
			}
			c.pollInterruptions(ctx)
			if resolve && len(trail(t, st, owner.ID)) != entries {
				t.Fatal("second source wrote to a resolved replacement")
			}
			child := mustIncident(t, st, id)
			notices, err := c.interruptionNotices(ctx, child)
			if err != nil || child.State.Terminal() || len(notices) != 2 || notices[0].Replacement != owner.ID || notices[1].Replacement != owner.ID {
				t.Fatalf("second source did not join the warning: %v, %v", notices, err)
			}
			want := 1
			if nodeFirst && resolve {
				want = 0 // A new notice need not write to a resolved replacement.
			}
			if q.pending(event.Key) || takeoverReceipts(t, st, owner) != want || len(c.notifier.(*recordingNotifier).events) != 0 {
				t.Fatal("want one queue receipt and no new opening after restart")
			}
		})
	}
}
