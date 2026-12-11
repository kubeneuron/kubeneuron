// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// errRefusedRecord is what the platform returns when the API server refused a
// write of the janitor's records on every attempt: its answer can be an
// admission policy's own message.
var errRefusedRecord = fmt.Errorf("node node-a changed under every attempt: %w (%w)",
	errors.New(`nodes "node-a" is invalid: ValidatingAdmissionPolicy 'keep-cordon-7' denied request: owner-team-x`),
	platform.ErrNodeChangeRefused)

// errUnansweredRecord is a write that failed before the API server answered.
var errUnansweredRecord = errors.New("reading node-a before keeping its cordon: etcd is not ready")

// refusingRecordsPlatform is handPlatform whose record writes answer with the
// errors set here, and otherwise as handPlatform does.
type refusingRecordsPlatform struct {
	handPlatform
	markHeld, markUnknown, forget, drop error
	clear                               func() ([]string, error)
}

func (p *refusingRecordsPlatform) MarkCordonHeldIfOwner(ctx context.Context, node, owner string) (bool, error) {
	if p.markHeld != nil {
		return false, p.markHeld
	}
	return p.handPlatform.MarkCordonHeldIfOwner(ctx, node, owner)
}

func (p *refusingRecordsPlatform) MarkCordonUnknownIfOwner(ctx context.Context, node, owner string) (bool, error) {
	if p.markUnknown != nil {
		return false, p.markUnknown
	}
	return p.handPlatform.MarkCordonUnknownIfOwner(ctx, node, owner)
}

func (p *refusingRecordsPlatform) ForgetUnknownCordon(ctx context.Context, node, owner string) error {
	if p.forget != nil {
		return p.forget
	}
	return p.handPlatform.ForgetUnknownCordon(ctx, node, owner)
}

func (p *refusingRecordsPlatform) DropHoldsUncordonedByHand(ctx context.Context, node string, owners []string) (bool, error) {
	if p.drop != nil {
		return false, p.drop
	}
	return p.handPlatform.DropHoldsUncordonedByHand(ctx, node, owners)
}

func (p *refusingRecordsPlatform) ClearUnknownCordonsReleasedByHand(ctx context.Context) ([]string, error) {
	if p.clear != nil {
		return p.clear()
	}
	return p.handPlatform.ClearUnknownCordonsReleasedByHand(ctx)
}

// recordRefusalController is a controller over p with a recording notifier
// (failing its first failNotices notices) and its log in a buffer.
func recordRefusalController(t *testing.T, p platform.Platform, failNotices int) (*Controller, *failingNotifier, *bytes.Buffer) {
	t.Helper()
	c, _ := stackTestController(t, p)
	notifier := &failingNotifier{fail: failNotices}
	c.notifier = notifier
	var logs bytes.Buffer
	c.log = slog.New(slog.NewTextHandler(&logs, nil))
	return c, notifier, &logs
}

// requireLoggedOnce fails unless msg is in the log exactly once, with the API
// server's answer beside it.
func requireLoggedOnce(t *testing.T, logs *bytes.Buffer, msg string) {
	t.Helper()
	if n := strings.Count(logs.String(), msg); n != 1 {
		t.Fatalf("%q logged %d times, want once:\n%s", msg, n, logs)
	}
	if !strings.Contains(logs.String(), "keep-cordon-7") {
		t.Fatalf("the controller log lacks the API server's answer:\n%s", logs)
	}
}

// A held mark the API server refuses is logged once per node and hold, with
// its answer; an error that is not a refusal is logged on every pass, as
// before.
func TestARefusedHeldMarkIsLoggedOnce(t *testing.T) {
	const msg = "recording a held cordon failed, will retry"
	node := platform.CordonedNode{Name: "node-a", Owners: []string{"inc-1", "inc-2"}}
	for name, tc := range map[string]struct {
		err      error
		wantLogs int
	}{
		"refused":     {err: errRefusedRecord, wantLogs: 1},
		"not refused": {err: errUnansweredRecord, wantLogs: 3},
	} {
		t.Run(name, func(t *testing.T) {
			p := &refusingRecordsPlatform{markHeld: tc.err}
			c, notifier, logs := recordRefusalController(t, p, 0)
			for range 3 {
				c.markCordonHeld(context.Background(), p, node, "inc-1")
			}
			if n := strings.Count(logs.String(), msg); n != tc.wantLogs {
				t.Fatalf("%q logged %d times, want %d:\n%s", msg, n, tc.wantLogs, logs)
			}
			c.markCordonHeld(context.Background(), p, node, "inc-2")
			if n := strings.Count(logs.String(), msg); n != tc.wantLogs+1 {
				t.Fatalf("a refusal for another hold was not logged:\n%s", logs)
			}
			if len(notifier.events) != 0 {
				t.Fatalf("notices = %v, want none for a held mark", notifier.kinds())
			}
		})
	}
}

const unrecordedUnknownCordonNotice = "Node node-a carries a KubeNeuron cordon for incident inc-old, but this " +
	"controller's store has no record of that incident (for example after a reinstall or after restoring an older " +
	"backup). KubeNeuron keeps the cordon and will not remove it. Check the node; when it can return to service, " +
	"run kubectl uncordon node-a. KubeNeuron could not write its mark for this on the node (the controller log " +
	"has the answer of the API server), so it sends this notice again after a controller restart or a change of " +
	"leader."

// A cordon kept for an unknown incident whose record the API server refuses
// is still reported: once per controller start, not on every pass, and again
// after a restart. The node stays cordoned.
func TestAKeptCordonWhoseRecordIsRefusedIsStillReportedOncePerStart(t *testing.T) {
	ctx := context.Background()
	p := &refusingRecordsPlatform{markUnknown: errRefusedRecord}
	c, notifier, logs := recordRefusalController(t, p, 0)
	p.cordon(ctx, t, sharedCordonIncident("inc-old", types.ClassECCDBE))

	for range 3 {
		c.reconcileCordonedNodes(ctx)
	}
	if !p.cordoned("node-a") || len(p.uncordoned) != 0 {
		t.Fatalf("uncordoned = %v; a node whose incident the store never knew went back into service", p.uncordoned)
	}
	if len(notifier.events) != 1 {
		t.Fatalf("notices = %v, want exactly one across passes", notifier.kinds())
	}
	ev := notifier.events[0]
	if ev.Kind != notify.EventNodeKept || ev.Incident != nil || ev.Node != "node-a" || ev.IncidentID != "inc-old" {
		t.Fatalf("notice = %+v, want a node_kept notice naming the node and the incident", ev)
	}
	if ev.Message != unrecordedUnknownCordonNotice {
		t.Errorf("message = %q, want %q", ev.Message, unrecordedUnknownCordonNotice)
	}
	if strings.Contains(ev.Message, "keep-cordon-7") {
		t.Error("the API server's answer reached the notice")
	}
	requireLoggedOnce(t, logs, "recording a cordon kept for an unknown incident failed")

	restarted, again, _ := recordRefusalController(t, p, 0)
	restarted.reconcileCordonedNodes(ctx)
	restarted.reconcileCordonedNodes(ctx)
	if len(again.events) != 1 {
		t.Fatalf("notices after a restart = %v, want one", again.kinds())
	}
}

// A notice that could not be sent is sent on the next pass.
func TestANoticeOfAnUnrecordedKeptCordonIsRetried(t *testing.T) {
	ctx := context.Background()
	p := &refusingRecordsPlatform{markUnknown: errRefusedRecord}
	c, notifier, _ := recordRefusalController(t, p, 1)
	p.cordon(ctx, t, sharedCordonIncident("inc-old", types.ClassECCDBE))

	for range 3 {
		c.reconcileCordonedNodes(ctx)
	}
	if len(notifier.events) != 1 {
		t.Fatalf("notices = %v, want one on the pass after the failed one", notifier.kinds())
	}
}

// A failed read or a timeout says nothing about the record: no notice, and
// the error is logged on every pass.
func TestAKeptCordonRecordThatFailedWithoutARefusalSendsNoNotice(t *testing.T) {
	ctx := context.Background()
	p := &refusingRecordsPlatform{markUnknown: errUnansweredRecord}
	c, notifier, logs := recordRefusalController(t, p, 0)
	p.cordon(ctx, t, sharedCordonIncident("inc-old", types.ClassECCDBE))

	for range 3 {
		c.reconcileCordonedNodes(ctx)
	}
	if len(notifier.events) != 0 {
		t.Fatalf("notices = %v, want none", notifier.kinds())
	}
	if n := strings.Count(logs.String(), "recording a cordon kept for an unknown incident failed"); n != 3 {
		t.Fatalf("logged %d times, want on every pass:\n%s", n, logs)
	}
}

// A notice that could not be sent, about a kept cordon whose record could not
// be cleared either, is not sent again, and the log says so once, with both
// answers.
func TestAnUnsentKeptCordonNoticeWhoseRecordStaysIsLoggedOnce(t *testing.T) {
	ctx := context.Background()
	p := &refusingRecordsPlatform{forget: errRefusedRecord}
	c, notifier, logs := recordRefusalController(t, p, 2)
	p.cordon(ctx, t, sharedCordonIncident("inc-old", types.ClassECCDBE))

	for range 3 {
		c.reconcileCordonedNodes(ctx)
	}
	if len(notifier.events) != 0 || notifier.fail != 1 {
		t.Fatalf("notices = %v, %d failures left; want one failed notice and no other", notifier.kinds(), notifier.fail)
	}
	out := logs.String()
	const msg = "its record could not be cleared, so the notice is not sent again"
	if n := strings.Count(out, msg); n != 1 {
		t.Fatalf("%q logged %d times, want once:\n%s", msg, n, out)
	}
	if line := logLine(out, msg); !strings.Contains(line, "keep-cordon-7") || !strings.Contains(line, "slack is down") {
		t.Fatalf("%q does not carry both answers: %s", msg, line)
	}
	if strings.Contains(out, "will retry") {
		t.Fatalf("the log promises a retry:\n%s", out)
	}
}

// logLine returns the first line of out that contains msg.
func logLine(out, msg string) string {
	for line := range strings.Lines(out) {
		if strings.Contains(line, msg) {
			return line
		}
	}
	return ""
}

// A node whose bookkeeping the API server refuses to clear after a hand
// uncordon is logged once, with its answer; the nodes cleared beside it are
// still logged.
func TestARefusedClearingAfterAHandUncordonIsLoggedOnce(t *testing.T) {
	ctx := context.Background()
	p := &refusingRecordsPlatform{clear: func() ([]string, error) {
		return []string{"node-b"}, errors.Join(
			platform.NodeChangeRefused{Node: "node-a", Err: errRefusedRecord},
			platform.NodeChangeRefused{Node: "node-c", Err: errRefusedRecord})
	}}
	c, _, logs := recordRefusalController(t, p, 0)
	for range 3 {
		c.clearUnknownCordonsReleasedByHand(ctx)
	}
	const msg = "clearing the cordon bookkeeping of a node a human uncordoned failed"
	if n := strings.Count(logs.String(), msg); n != 2 {
		t.Fatalf("%q logged %d times, want once for each refused node:\n%s", msg, n, logs)
	}
	for _, node := range []string{"node=node-a", "node=node-c"} {
		if !strings.Contains(logs.String(), node) {
			t.Fatalf("no refusal names %s:\n%s", node, logs)
		}
	}
	if !strings.Contains(logs.String(), "keep-cordon-7") {
		t.Fatalf("the controller log lacks the API server's answer:\n%s", logs)
	}
	if n := strings.Count(logs.String(), "removed the cordon bookkeeping from a node a human uncordoned"); n != 3 {
		t.Fatalf("the cleared node was logged %d times, want on every pass:\n%s", n, logs)
	}

	p.clear = func() ([]string, error) { return nil, errUnansweredRecord }
	c.clearUnknownCordonsReleasedByHand(ctx)
	c.clearUnknownCordonsReleasedByHand(ctx)
	if n := strings.Count(logs.String(), "clearing the cordon bookkeeping of uncordoned nodes failed"); n != 2 {
		t.Fatalf("an error that is not a refusal was logged %d times, want on every pass:\n%s", n, logs)
	}
}

const handUncordonKeptNotice = "Node node-a was uncordoned by hand, but KubeNeuron could not remove from it the " +
	"annotations of incidents that have ended. While they are on the node, the `karpenter.sh/do-not-disrupt` " +
	"annotation may stay too, and the next incident that cordons the node can leave it cordoned after its own " +
	"release. KubeNeuron tries again on every pass. Find out why KubeNeuron's change to the Node does not go " +
	"through (the controller log has the last answer of the API server) and remove the cause. Do not edit the " +
	"annotations by hand."

// handUncordonedFixture is a node a human uncordoned that keeps the hold of an
// incident the store has no record of.
func handUncordonedFixture(t *testing.T, p *refusingRecordsPlatform) {
	t.Helper()
	if err := p.CordonForOwner(context.Background(), "node-a", "inc-gone", "kubeneuron: ecc-dbe (inc-gone)"); err != nil {
		t.Fatal(err)
	}
	p.unschedulable = map[string]bool{"node-a": false}
}

// Ended holds the API server refuses to remove from a node a human
// uncordoned are reported once after three refused passes in a row, and again
// after a restart; the refusal is logged once.
func TestRefusedHoldsOfANodeUncordonedByHandAreReportedAfterThreePasses(t *testing.T) {
	ctx := context.Background()
	p := &refusingRecordsPlatform{drop: errRefusedRecord}
	handUncordonedFixture(t, p)
	c, notifier, logs := recordRefusalController(t, p, 0)

	for range abandonedReleaseNoticeAfter - 1 {
		c.releaseHoldsUncordonedByHand(ctx)
	}
	if len(notifier.events) != 0 {
		t.Fatalf("notices = %v after %d passes, want none yet", notifier.kinds(), abandonedReleaseNoticeAfter-1)
	}
	for range 5 {
		c.releaseHoldsUncordonedByHand(ctx)
	}
	if len(notifier.events) != 1 {
		t.Fatalf("notices = %v, want exactly one across passes", notifier.kinds())
	}
	ev := notifier.events[0]
	if ev.Kind != notify.EventNodeKept || ev.Incident != nil || ev.Node != "node-a" || ev.IncidentID != "" {
		t.Fatalf("notice = %+v, want a node_kept notice naming the node and no incident", ev)
	}
	if ev.Message != handUncordonKeptNotice {
		t.Errorf("message = %q, want %q", ev.Message, handUncordonKeptNotice)
	}
	requireLoggedOnce(t, logs, "removing ended holds from a node a human uncordoned failed")

	// Another ended hold is another refusal, and is logged.
	p.owners["node-a"] = append(p.owners["node-a"], "inc-also-gone")
	c.releaseHoldsUncordonedByHand(ctx)
	if n := strings.Count(logs.String(), "removing ended holds from a node a human uncordoned failed"); n != 2 {
		t.Fatalf("the refusal for a new set of ended holds was logged %d times in all, want 2:\n%s", n, logs)
	}

	restarted, again, _ := recordRefusalController(t, p, 0)
	for range abandonedReleaseNoticeAfter {
		restarted.releaseHoldsUncordonedByHand(ctx)
	}
	if len(again.events) != 1 {
		t.Fatalf("notices after a restart = %v, want one", again.kinds())
	}
}

// A notice that could not be sent is sent on the next refused pass.
func TestANoticeOfHoldsLeftOnANodeUncordonedByHandIsRetried(t *testing.T) {
	ctx := context.Background()
	p := &refusingRecordsPlatform{drop: errRefusedRecord}
	handUncordonedFixture(t, p)
	c, notifier, _ := recordRefusalController(t, p, 1)

	for range abandonedReleaseNoticeAfter + 2 {
		c.releaseHoldsUncordonedByHand(ctx)
	}
	if len(notifier.events) != 1 {
		t.Fatalf("notices = %v, want one on the pass after the failed one", notifier.kinds())
	}
}

// Only refusals in a row count: an error that is not a refusal neither counts
// nor starts the count again, and a pass that removes the holds does.
func TestOnlyRefusedPassesInARowReportHoldsOfANodeUncordonedByHand(t *testing.T) {
	ctx := context.Background()
	p := &refusingRecordsPlatform{}
	handUncordonedFixture(t, p)
	c, notifier, _ := recordRefusalController(t, p, 0)
	pass := func(err error) {
		p.drop = err
		c.releaseHoldsUncordonedByHand(ctx)
	}

	pass(errRefusedRecord)
	pass(errRefusedRecord)
	pass(errUnansweredRecord)
	pass(errUnansweredRecord)
	if len(notifier.events) != 0 {
		t.Fatalf("notices = %v after two refusals, want none", notifier.kinds())
	}
	pass(errRefusedRecord)
	if len(notifier.events) != 1 {
		t.Fatalf("notices = %v; the errors that are not refusals started the count again", notifier.kinds())
	}

	// A pass that removes the holds starts the count again, and a node that
	// keeps refusing after it is reported again.
	pass(nil)
	if _, kept := p.owners["node-a"]; kept {
		t.Fatalf("holds = %v after a pass that went through", p.owners["node-a"])
	}
	p.owners["node-a"] = []string{"inc-gone"}
	pass(errRefusedRecord)
	pass(errRefusedRecord)
	if len(notifier.events) != 1 {
		t.Fatalf("notices = %v; a pass that went through did not start the count again", notifier.kinds())
	}
	pass(errRefusedRecord)
	if len(notifier.events) != 2 {
		t.Fatalf("notices = %v; the node was not reported again after a pass that went through", notifier.kinds())
	}
}
