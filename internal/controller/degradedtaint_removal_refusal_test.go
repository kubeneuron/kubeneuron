// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// removableTaintFixture is refusingTaintFixture with a degraded taint on n1
// whose only incident has closed, so every pass tries to remove it.
func removableTaintFixture(t *testing.T, failNotices int) (*Controller, *refusingTaintPlatform, *failingNotifier, func()) {
	t.Helper()
	c, st, p, notifier, logs := refusingTaintFixture(t, failNotices)
	openIncident(t, st, "inc-1", "n1", types.StateResolved)
	taint := func() {
		p.mark("n1", "PreferNoSchedule")
		p.owners["n1"], p.recorded["n1"] = []string{"inc-1"}, true
	}
	taint()
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("log:\n%s", logs)
		}
	})
	return c, p, notifier, taint
}

// A degraded taint whose removal the API server refuses on three passes in a
// row is reported once, with no incident and none of the API server's words,
// and not again while the refusals go on.
func TestDegradedTaintKeptAfterThreeRefusedRemovalsIsReportedOnce(t *testing.T) {
	c, p, notifier, _ := removableTaintFixture(t, 0)
	ctx := context.Background()
	p.removeErr = errRefusedRecord
	c.reconcileDegradedTaints(ctx)
	c.reconcileDegradedTaints(ctx)
	if len(notifier.events) != 0 {
		t.Fatalf("notices = %+v after two refused passes", notifier.events)
	}
	c.reconcileDegradedTaints(ctx)
	if len(notifier.events) != 1 {
		t.Fatalf("notices = %d after three refused passes, want one", len(notifier.events))
	}
	ev := notifier.events[0]
	want := "KubeNeuron could not remove the taint kubeneuron.io/degraded from node n1, and the node stays " +
		"tainted. KubeNeuron tries again on every pass. Find out why KubeNeuron's change to the Node does not go " +
		"through (the controller log has the last answer of the API server) and remove the cause; KubeNeuron " +
		"then removes the taint on a later pass, unless it has to keep it by then. Do not remove the taint or " +
		"edit the annotations by hand."
	if ev.Kind != notify.EventNodeKept || ev.Node != "n1" || ev.IncidentID != "" || ev.Incident != nil || ev.Message != want {
		t.Fatalf("notice = %+v", ev)
	}
	if strings.Contains(ev.Message, errRefusedRecord.Error()) || strings.Contains(ev.Message, "node-a") {
		t.Fatalf("message = %q carries the answer of the API server", ev.Message)
	}
	for range 3 {
		c.reconcileDegradedTaints(ctx)
	}
	if len(notifier.events) != 1 {
		t.Fatalf("notices = %d, want no second one while the refusals go on", len(notifier.events))
	}
}

// A removal that goes through after two refused passes starts the count
// again: two more refused passes are not reported, a third is.
func TestDegradedTaintRemovalStartsTheCountAgain(t *testing.T) {
	c, p, notifier, taint := removableTaintFixture(t, 0)
	ctx := context.Background()
	p.removeErr = errRefusedRecord
	c.reconcileDegradedTaints(ctx)
	c.reconcileDegradedTaints(ctx)
	p.removeErr = nil
	c.reconcileDegradedTaints(ctx)
	if _, ok := p.marked("n1"); ok {
		t.Fatal("the taint is still on n1 after a removal that went through")
	}
	if len(notifier.events) != 0 {
		t.Fatalf("notices = %+v", notifier.events)
	}
	taint()
	p.removeErr = errRefusedRecord
	c.reconcileDegradedTaints(ctx)
	c.reconcileDegradedTaints(ctx)
	if len(notifier.events) != 0 {
		t.Fatalf("notices = %+v after two refused passes since a removal", notifier.events)
	}
	c.reconcileDegradedTaints(ctx)
	if len(notifier.events) != 1 {
		t.Fatalf("notices = %d after three refused passes since a removal, want one", len(notifier.events))
	}
}

// A removal that goes through after a notice lets the next run of refusals be
// reported again in the same start.
func TestDegradedTaintKeptIsReportedAgainAfterARemoval(t *testing.T) {
	c, p, notifier, taint := removableTaintFixture(t, 0)
	ctx := context.Background()
	p.removeErr = errRefusedRecord
	for range 3 {
		c.reconcileDegradedTaints(ctx)
	}
	p.removeErr = nil
	c.reconcileDegradedTaints(ctx)
	taint()
	p.removeErr = errRefusedRecord
	for range 3 {
		c.reconcileDegradedTaints(ctx)
	}
	if len(notifier.events) != 2 {
		t.Fatalf("notices = %d, want a second one after a removal and three more refused passes", len(notifier.events))
	}
}

// An error that is not a refusal neither counts nor starts the count again.
func TestDegradedTaintRemovalOtherErrorsDoNotCount(t *testing.T) {
	c, p, notifier, _ := removableTaintFixture(t, 0)
	ctx := context.Background()
	p.removeErr = errUnansweredRecord
	for range 5 {
		c.reconcileDegradedTaints(ctx)
	}
	if len(notifier.events) != 0 {
		t.Fatalf("notices = %+v after errors that are not refusals", notifier.events)
	}
	p.removeErr = errRefusedRecord
	c.reconcileDegradedTaints(ctx)
	c.reconcileDegradedTaints(ctx)
	p.removeErr = errUnansweredRecord
	c.reconcileDegradedTaints(ctx)
	if len(notifier.events) != 0 {
		t.Fatalf("notices = %+v", notifier.events)
	}
	p.removeErr = errRefusedRecord
	c.reconcileDegradedTaints(ctx)
	if len(notifier.events) != 1 {
		t.Fatalf("notices = %d, want one: the other error must not start the count again", len(notifier.events))
	}
}

// A new controller start or leader keeps nothing in memory: the refusals are
// counted from the start and reported again.
func TestDegradedTaintKeptIsReportedAgainAfterALeaderChange(t *testing.T) {
	c, p, notifier, _ := removableTaintFixture(t, 0)
	ctx := context.Background()
	p.removeErr = errRefusedRecord
	for range 3 {
		c.reconcileDegradedTaints(ctx)
	}
	c.cordonReported = cordonReportedKeys{}
	c.failedReleases = failedReleases{}
	c.reconcileDegradedTaints(ctx)
	c.reconcileDegradedTaints(ctx)
	if len(notifier.events) != 1 {
		t.Fatalf("notices = %d after two refused passes under a new leader, want the first one only", len(notifier.events))
	}
	c.reconcileDegradedTaints(ctx)
	if len(notifier.events) != 2 || notifier.events[1].Node != "n1" {
		t.Fatalf("notices = %+v, want one more under the new leader", notifier.events)
	}
}

// A notice that could not be sent is logged and tried again on the next
// refused pass.
func TestDegradedTaintKeptNoticeIsSentAgainAfterAFailure(t *testing.T) {
	c, p, notifier, _ := removableTaintFixture(t, 1)
	p.removeErr = errRefusedRecord
	for range 4 {
		c.reconcileDegradedTaints(context.Background())
	}
	if len(notifier.events) != 1 || notifier.events[0].Node != "n1" {
		t.Fatalf("notices = %+v, want one after the failed one", notifier.events)
	}
}
