// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// refusingTaintPlatform is ownedTaintPlatform whose writes answer with the
// errors set here, and otherwise as ownedTaintPlatform does.
type refusingTaintPlatform struct {
	*ownedTaintPlatform
	applyErr, removeErr, ownersErr, markErr error
	clear                                   func() ([]string, error)
}

func (p *refusingTaintPlatform) ApplyDegradedTaint(ctx context.Context, node, value, effect string) error {
	if p.applyErr != nil {
		return p.applyErr
	}
	return p.ownedTaintPlatform.ApplyDegradedTaint(ctx, node, value, effect)
}

func (p *refusingTaintPlatform) RemoveDegradedTaint(ctx context.Context, node string) error {
	if p.removeErr != nil {
		return p.removeErr
	}
	return p.ownedTaintPlatform.RemoveDegradedTaint(ctx, node)
}

func (p *refusingTaintPlatform) UpdateDegradedTaintOwners(ctx context.Context, node string, add, drop []string) error {
	if p.ownersErr != nil {
		return p.ownersErr
	}
	return p.ownedTaintPlatform.UpdateDegradedTaintOwners(ctx, node, add, drop)
}

func (p *refusingTaintPlatform) MarkDegradedTaintUnknown(ctx context.Context, node, token string) (bool, error) {
	if p.markErr != nil {
		return false, p.markErr
	}
	return p.ownedTaintPlatform.MarkDegradedTaintUnknown(ctx, node, token)
}

func (p *refusingTaintPlatform) ClearDegradedTaintRecords(ctx context.Context) ([]string, error) {
	if p.clear != nil {
		return p.clear()
	}
	return p.ownedTaintPlatform.ClearDegradedTaintRecords(ctx)
}

// refusingTaintFixture is ownedTaintFixture over a refusingTaintPlatform, with
// a notifier failing its first failNotices notices and the log in a buffer.
func refusingTaintFixture(t *testing.T, failNotices int) (*Controller, *sqlite.Store, *refusingTaintPlatform, *failingNotifier, *bytes.Buffer) {
	t.Helper()
	c, st, owned, _ := ownedTaintFixture(t, enabledTaint())
	p := &refusingTaintPlatform{ownedTaintPlatform: owned}
	c.platform = p
	notifier := &failingNotifier{fail: failNotices}
	c.notifier = notifier
	var logs bytes.Buffer
	c.log = slog.New(slog.NewTextHandler(&logs, nil))
	return c, st, p, notifier, &logs
}

// degradedTaintLine is one of the WARN lines of a change for the degraded
// taint: how to bring the controller to it with err as the answer, and one
// more attempt. otherMsg, when set, is the line of an error that is not a
// refusal.
type degradedTaintLine struct {
	msg, otherMsg string
	setup         func(t *testing.T, st *sqlite.Store, p *refusingTaintPlatform, err error)
	try           func(c *Controller)
}

func degradedTaintLines() []degradedTaintLine {
	ctx := context.Background()
	reconcile := func(c *Controller) { c.reconcileDegradedTaints(ctx) }
	transition := func(from, to types.IncidentState) func(c *Controller) {
		return func(c *Controller) {
			inc, err := c.store.GetIncident(ctx, "inc-1")
			if err != nil {
				panic(err)
			}
			c.syncDegradedTaint(ctx, inc, from, to)
		}
	}
	closedOwner := func(t *testing.T, st *sqlite.Store, p *refusingTaintPlatform) {
		p.mark("n1", "PreferNoSchedule")
		p.owners["n1"], p.recorded["n1"] = []string{"inc-1"}, true
		openIncident(t, st, "inc-1", "n1", types.StateResolved)
	}
	return []degradedTaintLine{
		{
			msg: "removing the degraded taint failed; the janitor will retry",
			setup: func(t *testing.T, st *sqlite.Store, p *refusingTaintPlatform, err error) {
				closedOwner(t, st, p)
				p.removeErr = err
			},
			try: transition(types.StateEvaluating, types.StateResolved),
		},
		{
			msg: "marking a node degraded failed; the janitor will retry",
			setup: func(t *testing.T, st *sqlite.Store, p *refusingTaintPlatform, err error) {
				openIncident(t, st, "inc-1", "n1", types.StateEvaluating)
				p.applyErr = err
			},
			try: transition(types.StateOpen, types.StateEvaluating),
		},
		{
			msg: "marking a node degraded failed, will retry",
			setup: func(t *testing.T, st *sqlite.Store, p *refusingTaintPlatform, err error) {
				openIncident(t, st, "inc-1", "n1", types.StateEvaluating)
				p.applyErr = err
			},
			try: reconcile,
		},
		{
			msg: "removing a degraded taint failed, will retry",
			setup: func(t *testing.T, st *sqlite.Store, p *refusingTaintPlatform, err error) {
				closedOwner(t, st, p)
				p.removeErr = err
			},
			try: reconcile,
		},
		{
			msg: "recording a degraded taint kept for an unknown incident failed, will retry",
			setup: func(_ *testing.T, _ *sqlite.Store, p *refusingTaintPlatform, err error) {
				p.mark("n1", "PreferNoSchedule")
				p.owners["n1"], p.recorded["n1"] = []string{"inc-old"}, true
				p.markErr = err
			},
			try: reconcile,
		},
		{
			msg: "recording the incident behind a degraded taint failed, will retry",
			setup: func(t *testing.T, st *sqlite.Store, p *refusingTaintPlatform, err error) {
				openIncident(t, st, "inc-1", "n1", types.StateEvaluating)
				p.ownersErr = err
			},
			try: transition(types.StateOpen, types.StateEvaluating),
		},
		{
			msg: "recording the incidents behind a degraded taint failed, will retry",
			setup: func(t *testing.T, st *sqlite.Store, p *refusingTaintPlatform, err error) {
				p.mark("n1", "PreferNoSchedule")
				openIncident(t, st, "inc-1", "n1", types.StateEvaluating)
				p.ownersErr = err
			},
			try: reconcile,
		},
		{
			msg:      "clearing the records of a degraded taint removed by hand failed, will retry",
			otherMsg: "clearing the records of degraded taints removed by hand failed, will retry",
			setup: func(_ *testing.T, _ *sqlite.Store, p *refusingTaintPlatform, err error) {
				p.clear = func() ([]string, error) {
					if errors.Is(err, platform.ErrNodeChangeRefused) {
						err = platform.NodeChangeRefused{Node: "n1", Err: errRefusedRecord}
					}
					return nil, errors.Join(err)
				}
			},
			try: reconcile,
		},
	}
}

// Each WARN line of a change for the degraded taint is written once per node
// when the API server refuses the change, with its answer, and each time for
// an error that is not a refusal, as before.
func TestRefusedDegradedTaintChangesAreLoggedOnce(t *testing.T) {
	for _, line := range degradedTaintLines() {
		for name, tc := range map[string]struct {
			err      error
			wantLogs int
		}{
			"refused":     {err: errRefusedRecord, wantLogs: 1},
			"not refused": {err: errUnansweredRecord, wantLogs: 3},
		} {
			t.Run(line.msg+"/"+name, func(t *testing.T) {
				c, st, p, _, logs := refusingTaintFixture(t, 0)
				line.setup(t, st, p, tc.err)
				for range 3 {
					line.try(c)
				}
				msg := line.msg
				if tc.err == errUnansweredRecord && line.otherMsg != "" {
					msg = line.otherMsg
				}
				if n := strings.Count(logs.String(), `msg="`+msg+`"`); n != tc.wantLogs {
					t.Fatalf("%q logged %d times, want %d:\n%s", msg, n, tc.wantLogs, logs)
				}
				answer := "keep-cordon-7"
				if tc.err == errUnansweredRecord {
					answer = "etcd is not ready"
				}
				if !strings.Contains(logs.String(), answer) {
					t.Fatalf("the log lacks the API server's answer:\n%s", logs)
				}
			})
		}
	}
}

// A kept taint whose mark the API server refuses is reported once per
// controller start with the notice that says so; when the mark is written
// later, the notice for the kept taint follows, once.
func TestKeptTaintWhoseMarkIsRefusedIsReportedOnce(t *testing.T) {
	c, _, p, notifier, logs := refusingTaintFixture(t, 0)
	ctx := context.Background()
	p.mark("n1", "PreferNoSchedule")
	p.owners["n1"], p.recorded["n1"] = []string{"inc-old"}, true
	p.markErr = errRefusedRecord
	for range 3 {
		c.reconcileDegradedTaints(ctx)
	}
	if len(notifier.events) != 1 {
		t.Fatalf("notices = %d, want one:\n%s", len(notifier.events), logs)
	}
	ev := notifier.events[0]
	want := "Node n1 carries the KubeNeuron taint kubeneuron.io/degraded, but this controller's store has no record " +
		"of an incident for it (for example after a reinstall or after restoring an older backup). KubeNeuron keeps " +
		"the taint and will not remove it. KubeNeuron could not write its mark for this on the node (the controller " +
		"log has the answer of the API server), so it sends this notice again after a controller restart or a " +
		"change of leader. Check the node; when it can return to service, run kubectl taint nodes n1 " +
		"kubeneuron.io/degraded-"
	if ev.Kind != notify.EventNodeKept || ev.Node != "n1" || ev.IncidentID != "inc-old" || ev.Message != want {
		t.Fatalf("notice = %+v", ev)
	}
	if strings.Contains(ev.Message, "keep-cordon-7") {
		t.Fatal("the API server's answer went into the notice")
	}

	p.markErr = nil
	c.reconcileDegradedTaints(ctx)
	c.reconcileDegradedTaints(ctx)
	if len(notifier.events) != 2 || notifier.events[1].Message != unknownTaintMessage("n1") {
		t.Fatalf("notices = %+v; want the kept-taint notice once the mark is written", notifier.events)
	}
}

// A refused mark whose notice could not be sent is reported on a later pass;
// an error that is not a refusal sends nothing.
func TestKeptTaintWhoseMarkIsRefusedIsReportedAgainAfterAFailedNotice(t *testing.T) {
	c, _, p, notifier, _ := refusingTaintFixture(t, 1)
	ctx := context.Background()
	p.mark("n1", "PreferNoSchedule")
	p.owners["n1"], p.recorded["n1"] = []string{"inc-old"}, true
	p.markErr = errRefusedRecord
	checkAlertRetry(t, c, notifier, 1, func() { c.reconcileDegradedTaints(ctx) })
	if len(notifier.events) != 1 {
		t.Fatalf("notices = %d, want one after the failed one", len(notifier.events))
	}

	c, _, p, notifier, _ = refusingTaintFixture(t, 0)
	p.mark("n1", "PreferNoSchedule")
	p.owners["n1"], p.recorded["n1"] = []string{"inc-old"}, true
	p.markErr = errUnansweredRecord
	c.reconcileDegradedTaints(ctx)
	if len(notifier.events) != 0 {
		t.Fatalf("notices = %+v for an error that is not a refusal", notifier.events)
	}
}

// The mark of a taint kept along with a cordon that the API server refuses is
// logged once per start; the cordon notice goes without the taint.
func TestRefusedTaintMarkWithACordonIsLoggedOnce(t *testing.T) {
	const msg = "recording a degraded taint kept for an unknown incident failed, will retry"
	c, _, p, _, logs := refusingTaintFixture(t, 0)
	p.mark("n1", "PreferNoSchedule")
	p.owners["n1"], p.recorded["n1"] = []string{"inc-old"}, true
	p.markErr = errRefusedRecord
	for range 3 {
		if c.keepTaintWithCordon(context.Background(), "n1", "inc-old", "token") {
			t.Fatal("a refused mark was reported as written")
		}
	}
	if n := strings.Count(logs.String(), msg); n != 1 {
		t.Fatalf("%q logged %d times, want once:\n%s", msg, n, logs)
	}
}

// Records of a degraded taint removed by hand that the API server refuses to
// remove: after three refused passes in a row an operator is told, with no
// incident, once per start; a removal that goes through starts the count
// again. A refusal of another node does not stop the clearing of this one.
func TestDegradedRecordsKeptAfterThreeRefusedPassesAreReportedOnce(t *testing.T) {
	const kept = "KubeNeuron's records stay on a node whose degraded taint was removed by hand"
	c, _, p, notifier, logs := refusingTaintFixture(t, 0)
	ctx := context.Background()
	answers := []error{errRefusedRecord, errRefusedRecord}
	p.clear = func() ([]string, error) {
		err := answers[0]
		if len(answers) > 1 {
			answers = answers[1:]
		}
		switch {
		case err == nil:
			return []string{"n1"}, nil
		case errors.Is(err, platform.ErrNodeChangeRefused):
			return []string{"n2"}, errors.Join(platform.NodeChangeRefused{Node: "n1", Err: err})
		default:
			return nil, err
		}
	}
	pass := func() { c.reconcileDegradedTaints(ctx) }

	pass()
	pass()
	answers = []error{errUnansweredRecord, errRefusedRecord}
	pass() // not a refusal: neither counts nor starts the count again
	if len(notifier.events) != 0 {
		t.Fatalf("notices = %+v before three refused passes", notifier.events)
	}
	pass()
	if len(notifier.events) != 1 {
		t.Fatalf("notices = %d after three refused passes, want one:\n%s", len(notifier.events), logs)
	}
	ev := notifier.events[0]
	want := "The taint kubeneuron.io/degraded was removed from node n1 outside KubeNeuron, but KubeNeuron could not " +
		"remove from the node its records of that taint. While they are on the node, KubeNeuron can keep a later " +
		"degraded taint on it and not remove it. KubeNeuron tries again. Find out why KubeNeuron's " +
		"change to the Node does not go through (the controller log has the last answer of the API server) and " +
		"remove the cause. Do not edit the annotations by hand."
	if ev.Kind != notify.EventNodeKept || ev.Node != "n1" || ev.IncidentID != "" || ev.Incident != nil || ev.Message != want {
		t.Fatalf("notice = %+v", ev)
	}
	if strings.Count(logs.String(), kept) != 1 || !strings.Contains(logs.String(), `msg="cleared the record of a degraded taint removed by hand" node=n2`) {
		t.Fatalf("log:\n%s", logs)
	}
	pass()
	pass()
	if len(notifier.events) != 1 {
		t.Fatalf("notices = %d, want no second one in the same start", len(notifier.events))
	}

	answers = []error{nil, errRefusedRecord}
	pass()
	pass()
	pass()
	if len(notifier.events) != 1 {
		t.Fatalf("notices = %d after two refused passes since a removal", len(notifier.events))
	}
	pass()
	if len(notifier.events) != 2 || !slices.Equal([]string{notifier.events[1].Node}, []string{"n1"}) {
		t.Fatalf("notices = %+v; want one more after three refused passes since a removal", notifier.events)
	}
}

// A notice that could not be sent is tried again on a later refused pass.
func TestDegradedRecordsKeptNoticeIsSentAgainAfterAFailure(t *testing.T) {
	c, _, p, notifier, _ := refusingTaintFixture(t, 1)
	p.clear = func() ([]string, error) {
		return nil, errors.Join(platform.NodeChangeRefused{Node: "n1", Err: errRefusedRecord})
	}
	checkAlertRetry(t, c, notifier, abandonedReleaseNoticeAfter, func() { c.reconcileDegradedTaints(context.Background()) })
	if len(notifier.events) != 1 || notifier.events[0].Node != "n1" {
		t.Fatalf("notices = %+v, want one after the failed one", notifier.events)
	}
}
