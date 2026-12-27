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
	"time"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// errRefusedRelease is what the platform returns when the API server refused the
// release on every attempt: its answer can be an admission policy's own
// message.
var errRefusedRelease = fmt.Errorf("the cordon owners of node node-a changed under every attempt to leave them: %w (%w)",
	errors.New(`nodes "node-a" is invalid: ValidatingAdmissionPolicy 'keep-cordon-7' denied request: owner-team-x`),
	platform.ErrNodeChangeRefused)

// errUnansweredRelease is a release that failed before the API server answered
// the write.
var errUnansweredRelease = errors.New("changing node-a to release its cordon: no response")

// refusingJanitorPlatform answers each release with release(pass), pass
// counting from 1.
type refusingJanitorPlatform struct {
	janitorPlatform
	passes  int
	release func(pass int) (bool, int, error)
}

func (p *refusingJanitorPlatform) ReleaseCordonOwners(context.Context, string, []string) (bool, int, error) {
	p.passes++
	return p.release(p.passes)
}

func refusedEveryTime(int) (bool, int, error) { return false, 0, errRefusedRelease }

// resolvedCordonFixture is a resolved incident whose cordon is still on
// node-a, with a recording notifier and the controller log in a buffer.
func resolvedCordonFixture(t *testing.T, release func(int) (bool, int, error)) (*Controller, store.Store, *types.Incident, *recordingNotifier, *bytes.Buffer) {
	t.Helper()
	inc := resetIncident()
	inc.State = types.StateResolved
	p := &refusingJanitorPlatform{
		janitorPlatform: janitorPlatform{cordoned: []platform.CordonedNode{{Name: "node-a", Reason: cordonReason(inc)}}},
		release:         release,
	}
	c, st := stackTestController(t, p)
	ctx := context.Background()
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	notifier := &recordingNotifier{}
	c.notifier = notifier
	var logs bytes.Buffer
	c.log = slog.New(slog.NewTextHandler(&logs, nil))
	return c, st, inc, notifier, &logs
}

func uncordonFailedEntries(t *testing.T, st store.Store, incidentID string) []*types.AuditEntry {
	t.Helper()
	trail, err := st.AuditTrail(context.Background(), incidentID)
	if err != nil {
		t.Fatal(err)
	}
	var out []*types.AuditEntry
	for _, entry := range trail {
		if entry.Action == uncordonFailedAction {
			out = append(out, entry)
		}
	}
	return out
}

// A resolved incident whose cordon the API server refuses to release leaves a
// node out of service that nobody asked for. After three failed passes the
// trail records it once and an operator is told once, again after a restart.
// What the API server answered stays in the controller log, which says it
// once.
func TestARefusedReleaseOfAResolvedIncidentsCordonIsRecordedAndReportedOnce(t *testing.T) {
	c, st, inc, notifier, logs := resolvedCordonFixture(t, refusedEveryTime)
	ctx := context.Background()

	for range abandonedReleaseNoticeAfter - 1 {
		c.reconcileCordonedNodes(ctx)
	}
	if len(notifier.events) != 0 || len(uncordonFailedEntries(t, st, inc.ID)) != 0 {
		t.Fatalf("notices = %v, audit = %v after %d passes, want neither yet",
			notifier.kinds(), uncordonFailedEntries(t, st, inc.ID), abandonedReleaseNoticeAfter-1)
	}
	for range 5 {
		c.reconcileCordonedNodes(ctx)
	}
	if len(notifier.events) != 1 {
		t.Fatalf("notices = %v, want exactly one across passes", notifier.kinds())
	}
	ev := notifier.events[0]
	if ev.Kind != notify.EventNodeKept || ev.Incident != nil || ev.Node != "node-a" || ev.IncidentID != inc.ID {
		t.Fatalf("notice = %+v, want a node_kept notice naming the node and the incident", ev)
	}
	if want := "Incident inc-reset is closed, but KubeNeuron could not uncordon node node-a, and it stays cordoned. " +
		"KubeNeuron tries again. Find out why KubeNeuron's change to the Node does not go through " +
		"(the controller log has the last answer of the API server) and remove the cause; KubeNeuron then " +
		"releases this incident's hold and removes its annotations from the node, and the node returns to " +
		"service unless another incident still holds it. If the incident's records are deleted by retention " +
		"before that, KubeNeuron keeps the node cordoned and no longer tries to uncordon it; then run " +
		"`kubectl uncordon node-a` when the node can return to service. " +
		"Do not edit the annotations by hand."; ev.Message != want {
		t.Errorf("message = %q, want %q", ev.Message, want)
	}
	entries := uncordonFailedEntries(t, st, inc.ID)
	if len(entries) != 1 {
		t.Fatalf("uncordon-failed entries = %d, want one", len(entries))
	}
	entry := entries[0]
	if entry.Params["node"] != "node-a" || entry.Actor != "system" ||
		entry.FromState != types.StateResolved || entry.ToState != types.StateResolved ||
		entry.Result != "node node-a could not be uncordoned after the incident closed and stays cordoned; "+
			"KubeNeuron tries again" {
		t.Fatalf("entry = %+v", entry)
	}

	if n := strings.Count(logs.String(), "releasing an abandoned remediation's hold on a node failed"); n != 1 {
		t.Fatalf("the failed release was logged %d times, want once:\n%s", n, logs)
	}
	if !strings.Contains(logs.String(), "keep-cordon-7") {
		t.Fatalf("the controller log lacks the API server's answer:\n%s", logs)
	}
	trail, err := st.AuditTrail(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range trail {
		if strings.Contains(fmt.Sprint(e.Result, e.Params), "keep-cordon-7") {
			t.Fatalf("audit entry %q carries the API server's answer: %+v", e.Action, e)
		}
	}
	if notifier.hasMessage("keep-cordon-7") {
		t.Fatal("a notice carries the API server's answer")
	}

	// A restart forgets what was said: the notice comes again, the trail
	// keeps its one entry.
	c.cordonReported = cordonReportedKeys{}
	c.failedReleases = failedReleases{}
	c.logOnce = newLogOnce(4096)
	for range abandonedReleaseNoticeAfter {
		c.reconcileCordonedNodes(ctx)
	}
	if len(notifier.events) != 2 {
		t.Fatalf("notices = %v after a restart, want the second one", notifier.kinds())
	}
	if n := len(uncordonFailedEntries(t, st, inc.ID)); n != 1 {
		t.Fatalf("uncordon-failed entries = %d after a restart, want still one", n)
	}
}

// Failed passes count only in a row: a pass whose release went through, here
// one that left the node to another holder, starts the count again.
func TestOnlyFailedReleasesInARowAreReported(t *testing.T) {
	c, st, inc, notifier, _ := resolvedCordonFixture(t, func(pass int) (bool, int, error) {
		if pass == abandonedReleaseNoticeAfter {
			return false, 1, nil
		}
		return false, 0, errRefusedRelease
	})
	ctx := context.Background()

	for range 2*abandonedReleaseNoticeAfter - 1 {
		c.reconcileCordonedNodes(ctx)
	}
	if len(notifier.events) != 0 || len(uncordonFailedEntries(t, st, inc.ID)) != 0 {
		t.Fatalf("notices = %v, want none before %d failed passes in a row", notifier.kinds(), abandonedReleaseNoticeAfter)
	}
	c.reconcileCordonedNodes(ctx)
	if len(notifier.events) != 1 || len(uncordonFailedEntries(t, st, inc.ID)) != 1 {
		t.Fatalf("notices = %v, want one after %d failed passes in a row", notifier.kinds(), abandonedReleaseNoticeAfter)
	}
}

// failingAuditStore refuses the first fails audit writes.
type failingAuditStore struct {
	store.Store
	fails int
}

func (s *failingAuditStore) AppendAudit(ctx context.Context, e *types.AuditEntry) error {
	if s.fails > 0 {
		s.fails--
		return errors.New("database unavailable")
	}
	return s.Store.AppendAudit(ctx, e)
}

// A notice that could not be sent, or an entry that could not be written, is
// tried again on a later pass, and the trail still gets one entry.
func TestAnUnsentUncordonFailedNoticeIsSentOnALaterPass(t *testing.T) {
	t.Run("notice", func(t *testing.T) {
		c, st, inc, _, _ := resolvedCordonFixture(t, refusedEveryTime)
		notifier := &failingNotifier{fail: 1}
		c.notifier = notifier
		checkAlertRetry(t, c, notifier, abandonedReleaseNoticeAfter, func() { c.reconcileCordonedNodes(context.Background()) })
		if len(notifier.events) != 1 {
			t.Fatalf("notices = %v, want the refused one sent once on a later pass", notifier.kinds())
		}
		if n := len(uncordonFailedEntries(t, st, inc.ID)); n != 1 {
			t.Fatalf("uncordon-failed entries = %d, want one", n)
		}
	})
	t.Run("audit", func(t *testing.T) {
		c, st, inc, notifier, _ := resolvedCordonFixture(t, refusedEveryTime)
		c.store = &failingAuditStore{Store: c.store, fails: 1}
		for range abandonedReleaseNoticeAfter {
			c.reconcileCordonedNodes(context.Background())
		}
		if len(notifier.events) != 0 {
			t.Fatalf("notices = %v, want none while the trail does not record it", notifier.kinds())
		}
		for range 3 {
			c.reconcileCordonedNodes(context.Background())
		}
		if len(notifier.events) != 1 || len(uncordonFailedEntries(t, st, inc.ID)) != 1 {
			t.Fatalf("notices = %v, entries = %d, want one of each once the write goes through",
				notifier.kinds(), len(uncordonFailedEntries(t, st, inc.ID)))
		}
	})
}

// The hold on a replacement that stays in the pool is released whatever state
// its incident is in. The notice says the incident is closed, so an incident
// that is not resolved gets none: its own notices tell about it.
func TestARefusedReleaseOfAnOpenIncidentsHoldIsNotReportedAsClosed(t *testing.T) {
	c, st, inc, notifier, _ := resolvedCordonFixture(t, refusedEveryTime)
	inc.State = types.StateNeedsHuman
	for range abandonedReleaseNoticeAfter + 2 {
		c.abandonedReleaseFailed(context.Background(), "node-a", inc.ID, inc, errRefusedRelease)
	}
	if len(notifier.events) != 0 || len(uncordonFailedEntries(t, st, inc.ID)) != 0 {
		t.Fatalf("notices = %v, want none for an incident that is not resolved", notifier.kinds())
	}
}

// Unanswered changes count too. They can have landed, so the notice and
// the audit must leave the current state of the node open.
func TestUnansweredReleasesCount(t *testing.T) {
	t.Run("never answered", func(t *testing.T) {
		c, st, inc, notifier, logs := resolvedCordonFixture(t, func(int) (bool, int, error) {
			return false, 0, errUnansweredRelease
		})
		for range 3 * abandonedReleaseNoticeAfter {
			c.reconcileCordonedNodes(context.Background())
		}
		trail := uncordonFailedEntries(t, st, inc.ID)
		if len(notifier.events) != 1 || len(trail) != 1 {
			t.Fatalf("want one notice and one audit entry, got %v and %d", notifier.kinds(), len(trail))
		}
		for _, text := range []string{notifier.events[0].Message, trail[0].Result} {
			if !strings.Contains(text, "could not confirm the release") || !strings.Contains(text, "can still be cordoned") || strings.Contains(text, errUnansweredRelease.Error()) {
				t.Fatalf("unexpected report of an unanswered change %q", text)
			}
		}
		if n := strings.Count(logs.String(), "releasing an abandoned remediation's hold on a node failed"); n != 1 {
			t.Fatalf("the failed release was logged %d times, want once:\n%s", n, logs)
		}
	})
	t.Run("between refusals", func(t *testing.T) {
		c, st, inc, notifier, _ := resolvedCordonFixture(t, func(pass int) (bool, int, error) {
			if pass%2 == 0 {
				return false, 0, errUnansweredRelease
			}
			return false, 0, errRefusedRelease
		})
		for range abandonedReleaseNoticeAfter - 1 {
			c.reconcileCordonedNodes(context.Background())
		}
		if len(notifier.events) != 0 {
			t.Fatalf("notices = %v after %d failures, want none yet", notifier.kinds(), abandonedReleaseNoticeAfter-1)
		}
		c.reconcileCordonedNodes(context.Background())
		if len(notifier.events) != 1 || len(uncordonFailedEntries(t, st, inc.ID)) != 1 {
			t.Fatalf("notices = %v, want one after %d failures",
				notifier.kinds(), abandonedReleaseNoticeAfter)
		}
	})
}

// The line written with the notice has the answer of the refusal that sent it,
// though the first failed pass, logged once, was an unanswered change.
func TestTheNoticeLogLineHasTheRefusalsAnswer(t *testing.T) {
	c, _, _, notifier, logs := resolvedCordonFixture(t, func(pass int) (bool, int, error) {
		if pass == 1 {
			return false, 0, errUnansweredRelease
		}
		return false, 0, errRefusedRelease
	})
	for range abandonedReleaseNoticeAfter + 1 {
		c.reconcileCordonedNodes(context.Background())
	}
	if len(notifier.events) != 1 {
		t.Fatalf("notices = %v, want one", notifier.kinds())
	}
	var notice string
	for line := range strings.Lines(logs.String()) {
		if strings.Contains(line, "node left cordoned by a resolved incident") {
			notice = line
		}
	}
	if !strings.Contains(notice, "keep-cordon-7") {
		t.Fatalf("the notice's log line lacks the refusal's answer: %q\n%s", notice, logs)
	}
}

// The janitor keeps trying after the notice, and stops once a person has
// uncordoned the node: the pass over cordoned nodes no longer sees it.
func TestTheJanitorStopsReleasingANodeAPersonUncordoned(t *testing.T) {
	c, _, _, notifier, _ := resolvedCordonFixture(t, refusedEveryTime)
	p := c.platform.(*refusingJanitorPlatform)
	for range abandonedReleaseNoticeAfter + 2 {
		c.reconcileCordonedNodes(context.Background())
	}
	if p.passes != abandonedReleaseNoticeAfter+2 || len(notifier.events) != 1 {
		t.Fatalf("passes = %d, notices = %v, want a release on every pass and one notice",
			p.passes, notifier.kinds())
	}
	p.cordoned = nil // kubectl uncordon
	for range abandonedReleaseNoticeAfter + 2 {
		c.reconcileCordonedNodes(context.Background())
	}
	if p.passes != abandonedReleaseNoticeAfter+2 || len(notifier.events) != 1 {
		t.Fatalf("passes = %d, notices = %v after the node was uncordoned, want no release and no notice",
			p.passes, notifier.kinds())
	}
}

// More than one table's worth of abandoned holds used to clear all
// counts before even one of them could reach three failures.
func TestFailedReleasesAcrossALargeFleet(t *testing.T) {
	c, _, inc, rn, _ := resolvedCordonFixture(t, refusedEveryTime)
	c.log = slog.New(slog.DiscardHandler)
	inc.State = types.StateNeedsHuman
	inc.Successor = &types.SuccessorRecord{Outcome: types.SuccessorHandedOver}
	const holds = 4097
	for pass := 1; pass <= 4; pass++ {
		for i := range holds {
			inc.ID = fmt.Sprintf("incident-%d", i)
			node := fmt.Sprintf("node-%d", i)
			c.abandonedReleaseFailed(t.Context(), node, successorReleaseOwner(inc.ID), inc, errUnansweredRelease)
		}
		want := 0
		if pass >= 3 {
			want = holds
		}
		if len(rn.events) != want {
			t.Fatalf("pass %d sent %d notices in total, want %d", pass, len(rn.events), want)
		}
	}
}

type failedHoldList struct{ *refusingJanitorPlatform }

func (*failedHoldList) CordonedNodes(context.Context) ([]platform.CordonedNode, error) {
	return nil, errors.New("could not list nodes")
}

func TestReleaseCountsFollowListedHolds(t *testing.T) {
	c, _, _, rn, _ := resolvedCordonFixture(t, refusedEveryTime)
	fixture := c.platform.(*refusingJanitorPlatform)
	ctx := t.Context()
	c.reconcileCordonedNodes(ctx)
	c.reconcileCordonedNodes(ctx)
	// Losing one listing or exhausting an unrelated counter must not
	// reset the two failures the janitor already saw.
	c.platform = &failedHoldList{fixture}
	if c.reconcileCordonedNodes(ctx) {
		t.Fatal("failed listing reported success")
	}
	for i := range 4097 {
		c.failedReleases.add(fmt.Sprint(i), droppedHoldsKey)
	}
	c.platform = fixture
	c.reconcileCordonedNodes(ctx)
	if len(rn.events) != 1 {
		t.Fatalf("got %d notices after three failures, want one", len(rn.events))
	}
	fixture.cordoned = nil
	if !c.reconcileCordonedNodes(ctx) || len(c.failedReleases.pendingHolds()) != 0 {
		t.Fatal("successful empty listing retained the old hold")
	}
}

type releaseDuringSnapshot struct {
	*refusingJanitorPlatform
	during func()
}

func (p *releaseDuringSnapshot) WithJanitorNodeSnapshot(ctx context.Context) (context.Context, error) {
	p.during()
	return ctx, nil
}

func TestReleaseFailureDuringListingSurvivesThatListing(t *testing.T) {
	c, _, _, _, _ := resolvedCordonFixture(t, refusedEveryTime)
	f := &c.failedReleases
	f.failedHold("node-a", "resolved")
	f.failedHold("node-a", "successor")
	fixture := c.platform.(*refusingJanitorPlatform)
	fixture.cordoned = nil
	c.platform = &releaseDuringSnapshot{fixture, func() {
		f.released("node-a", "successor")
		f.failedHold("node-a", "successor")
	}}
	if ok, _ := c.reconcileNodeHolds(t.Context()); !ok {
		t.Fatal("listing failed")
	}
	if n := f.failedHold("node-a", "resolved"); n != 1 {
		t.Fatalf("count for missing hold = %d, want 1", n)
	}
	if n := f.failedHold("node-a", "successor"); n != 2 {
		t.Fatalf("count for new hold = %d, want 2", n)
	}
}

// Settlement changes the state used to record a failed release. It does
// not give the same replacement hold a second notice in the same run.
func TestSuccessorReleaseNoticeAcrossSettlement(t *testing.T) {
	for _, state := range types.IncidentStates() {
		t.Run(string(state), func(t *testing.T) {
			// An earlier operation leaves the current attempt alone.
			want := state
			if state == types.StateNeedsHuman {
				want = types.StateResolved
			}
			testReleaseAcrossSettlement(t, state, "earlier-attempt", want)
		})
	}
	t.Run("current operation", func(t *testing.T) {
		testReleaseAcrossSettlement(t, types.StateExecuting, "", types.StateResolved)
	})
}

func testReleaseAcrossSettlement(t *testing.T, state types.IncidentState, operation string, want types.IncidentState) {
	t.Helper()
	for _, tt := range []struct {
		name                    string
		before, prior, failSend int
	}{
		{"reported before settlement", 3, 1, 0},
		{"threshold after settlement", 2, 0, 0},
		{"retry after settlement", 2, 0, 1},
		{"send failed before settlement", 3, 0, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, st, inc, _, _ := resolvedCordonFixture(t, refusedEveryTime)
			rn := &failingNotifier{fail: tt.failSend}
			c.notifier = rn
			clock := &passClock{t: time.Now()}
			c.janitorTurns.now = clock.now
			ctx := t.Context()
			inc.State = state
			inc.Successor = &types.SuccessorRecord{Outcome: types.SuccessorHandedOver}
			inc.Successor.Operation = operation
			inc.Successor.Pool = "pool-b"
			if err := st.UpdateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			fixture := c.platform.(*refusingJanitorPlatform)
			fixture.cordoned = []platform.CordonedNode{{Name: "node-b", Owners: []string{successorReleaseOwner(inc.ID)}}}
			for range tt.before {
				c.reconcileCordonedNodes(ctx)
			}
			if len(rn.events) != tt.prior || len(uncordonFailedEntries(t, st, inc.ID)) != 0 {
				t.Fatalf("before settlement: notices %v, audit %v", rn.kinds(), uncordonFailedEntries(t, st, inc.ID))
			}
			saved, _, err := c.ResolveSettledCloudOperation(ctx, inc.ID, "operator", "checked the pool", 0, "settle")
			if err != nil {
				t.Fatal(err)
			}
			if saved.State != want || saved.Successor.Outcome != settledByOperator {
				t.Fatalf("got %s and %s after settlement", saved.State, saved.Successor.Outcome)
			}
			for i := range 4 {
				clock.add(time.Minute)
				c.reconcileCordonedNodes(ctx)
				if tt.before+i+1 >= 3+tt.failSend && len(rn.events) != 1 {
					t.Fatalf("after %d failures: notices %v", fixture.passes, rn.kinds())
				}
			}
			entries := uncordonFailedEntries(t, st, inc.ID)
			if fixture.passes != tt.before+4 || len(rn.events) != 1 || rn.events[0].Kind != notify.EventNodeKept ||
				rn.events[0].Node != "node-b" || rn.events[0].IncidentID != inc.ID {
				t.Fatalf("after settlement: attempts %d, notices %v, audit %v", fixture.passes, rn.kinds(), entries)
			}
			if want == types.StateResolved {
				if len(entries) != 1 || entries[0].Params["node"] != "node-b" {
					t.Fatalf("resolved incident audit: %v", entries)
				}
			} else if len(entries) != 0 {
				t.Fatalf("unexpected audit on %s: %v", want, entries)
			}
			message := unconfirmedReleaseMessage("node-b", inc.ID)
			if tt.prior != 0 {
				message = successorReleaseKeptMessage("node-b", "pool-b", inc.ID)
			} else if want == types.StateResolved {
				message = uncordonFailedMessage("node-b", inc.ID)
			}
			if rn.events[0].Message != message {
				t.Errorf("notice: %q, want %q", rn.events[0].Message, message)
			}
		})
	}
}
