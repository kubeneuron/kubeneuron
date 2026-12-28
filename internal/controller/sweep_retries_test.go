// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

var errNoAnswer = errors.New("the API server did not answer")

// sweepAt gives the janitors of c a clock of their own and returns a janitor
// pass of sweep alone at a time after its start.
func sweepAt(t *testing.T, c *Controller, sweep func(context.Context)) (passAt func(time.Duration)) {
	t.Helper()
	start := time.Now().Add(2 * checkTurnAge)
	clock := &passClock{t: start}
	c.janitorTurns.now = clock.now
	return func(at time.Duration) {
		t.Helper()
		clock.add(start.Add(at).Sub(clock.now()))
		c.janitorTurns.begin()
		defer c.janitorTurns.end()
		sweep(withPassTurns(t.Context(), &c.janitorTurns))
		c.janitorTurns.walkedAll()
	}
}

// pacedCall is a call of a janitor sweep that fails until fix. unread makes
// the sweep fail to read what it would call for, until its result is called.
type pacedCall struct {
	name   string
	place  retryPlace
	setup  func(t *testing.T) (c *Controller, sweep func(context.Context), calls *int, fix func())
	unread func(c *Controller) (read func())
}

type refusedJournal struct {
	*journalPlatform
	calls int
	err   error
}

func (p *refusedJournal) SetJournalDir(ctx context.Context, node, dir string) error {
	p.calls++
	if p.err != nil {
		return p.err
	}
	return p.journalPlatform.SetJournalDir(ctx, node, dir)
}

// countedNodeUID counts the live reads of which object a node is.
type countedNodeUID struct {
	liveRepairInventory
	calls int
}

func (p *countedNodeUID) LiveNodeUID(ctx context.Context, node string) (string, bool, error) {
	p.calls++
	return p.liveRepairInventory.LiveNodeUID(ctx, node)
}

// unreadNodes is a store that cannot list its nodes.
type unreadNodes struct{ store.Store }

func (unreadNodes) ListNodes(context.Context) ([]*types.Node, error) {
	return nil, errors.New("the database is locked")
}

func withUnreadNodes(c *Controller) func() {
	was := c.store
	c.store = unreadNodes{was}
	return func() { c.store = was }
}

// refusingStore fails the calls that it names.
type refusingStore struct {
	store.Store
	refuse map[string]bool
}

func (s *refusingStore) answer(call string) error {
	if s.refuse[call] {
		return errNoAnswer
	}
	return nil
}

func (s *refusingStore) ListIncidents(ctx context.Context, f store.IncidentFilter) ([]*types.Incident, error) {
	if err := s.answer("ListIncidents"); err != nil {
		return nil, err
	}
	if f.Node != "" {
		if err := s.answer("ListIncidents of a node"); err != nil {
			return nil, err
		}
	}
	return s.Store.ListIncidents(ctx, f)
}

func (s *refusingStore) GetIncident(ctx context.Context, id string) (*types.Incident, error) {
	if err := s.answer("GetIncident"); err != nil {
		return nil, err
	}
	return s.Store.GetIncident(ctx, id)
}

func (s *refusingStore) AuditMatches(ctx context.Context, id string, f store.AuditFilter) ([]*types.AuditEntry, error) {
	if err := s.answer("AuditMatches"); err != nil {
		return nil, err
	}
	return s.Store.AuditMatches(ctx, id, f)
}

func (s *refusingStore) DecisionTrail(ctx context.Context, id string) ([]*types.AuditEntry, error) {
	if err := s.answer("DecisionTrail"); err != nil {
		return nil, err
	}
	return s.Store.DecisionTrail(ctx, id)
}

func (s *refusingStore) ListRepairNodeIdentities(ctx context.Context) ([]types.Node, error) {
	if err := s.answer("ListRepairNodeIdentities"); err != nil {
		return nil, err
	}
	return s.Store.ListRepairNodeIdentities(ctx)
}

func (s *refusingStore) MarkAgentNodeDeleted(ctx context.Context, name, uid string, observed time.Time) error {
	if err := s.answer("MarkAgentNodeDeleted"); err != nil {
		return err
	}
	return s.Store.MarkAgentNodeDeleted(ctx, name, uid, observed)
}

func (s *refusingStore) WithTx(ctx context.Context, fn func(store.Tx) error) error {
	if err := s.answer("WithTx"); err != nil {
		return err
	}
	return s.Store.WithTx(ctx, fn)
}

// without makes the store of a controller refuse a call until the returned
// function is run.
func without(call string) func(*Controller) func() {
	return func(c *Controller) func() {
		was := c.store
		c.store = &refusingStore{Store: was, refuse: map[string]bool{call: true}}
		return func() { c.store = was }
	}
}

// unsaved is a paced call whose read goes well while the store refuses the
// write that follows it.
func unsaved(write string, setup func(*testing.T) (*Controller, func(context.Context), *int, func())) func(*testing.T) (*Controller, func(context.Context), *int, func()) {
	return func(t *testing.T) (*Controller, func(context.Context), *int, func()) {
		c, sweep, calls, _ := setup(t)
		return c, sweep, calls, without(write)(c)
	}
}

func pacedCalls() []pacedCall {
	stampClear := func(class types.ProblemClass, state types.IncidentState) func(*testing.T) (*Controller, func(context.Context), *int, func()) {
		return func(t *testing.T) (*Controller, func(context.Context), *int, func()) {
			plat := &checkpointPlatform{}
			calls, err := 0, errNoAnswer
			plat.clear = func(platform.StampedWorkload, int) error { calls++; return err }
			c, _, _ := checkpointFixture(t, plat, enabledPolicy())
			// An update does not store the class, so the incident is created with it.
			storeIncident(t.Context(), t, c.store, sharedCordonIncident("inc-stamp", class), state)
			plat.stamp(stampOf("train", "inc-stamp"))
			return c, func(ctx context.Context) { c.clearCheckpointStamps(ctx) }, &calls, func() { err = nil }
		}
	}
	recreated := func(uid string, readErr error) func(*testing.T) (*Controller, func(context.Context), *int, func()) {
		return func(t *testing.T) (*Controller, func(context.Context), *int, func()) {
			c, st, p := inventoryFixture(t)
			live := &countedNodeUID{liveRepairInventory: liveRepairInventory{inventoryPlatform: p, uid: uid, readErr: readErr}}
			c.platform = live
			if err := st.UpsertAgentRegistration(t.Context(), &types.Node{Name: "worker", UID: "old", AgentLastSeen: time.Now()}); err != nil {
				t.Fatal(err)
			}
			p.synced, p.nodes = true, []types.Node{{Name: "worker", UID: "new"}}
			return c, c.syncAcceleratorInventory, &live.calls, func() { live.uid, live.readErr = "new", nil }
		}
	}
	claimed := func(uid string, readErr error) func(*testing.T) (*Controller, func(context.Context), *int, func()) {
		return func(t *testing.T) (*Controller, func(context.Context), *int, func()) {
			c, st, p := inventoryFixture(t)
			live := &countedNodeUID{liveRepairInventory: liveRepairInventory{inventoryPlatform: p, uid: uid, readErr: readErr}}
			c.platform = live
			inc := &types.Incident{ID: "owner", Target: types.Target{Node: "worker"}, State: types.StateEvaluating}
			if err := st.CreateIncident(t.Context(), inc); err != nil {
				t.Fatal(err)
			}
			if err := st.WithTx(t.Context(), func(tx store.Tx) error {
				_, err := tx.ClaimNodeRemediation(t.Context(), "worker", "original", inc.ID, time.Now())
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return c, c.syncAcceleratorInventory, &live.calls, func() { live.uid, live.readErr = "", nil }
		}
	}
	unlisted := func(c *Controller) func() {
		p := c.platform.(*countedNodeUID).inventoryPlatform
		p.err = errNoAnswer
		return func() { p.err = nil }
	}
	return []pacedCall{
		{name: "mark of a node where the agent ran", place: retryAgentDataMark,
			setup: func(t *testing.T) (*Controller, func(context.Context), *int, func()) {
				c, _ := stackTestController(t, &janitorPlatform{})
				calls, err := 0, errNoAnswer
				// Two Pods on the node: one call marks it for both.
				c.agentData.pods = func(context.Context) (map[string]string, error) {
					return map[string]string{"pod-1": "n1", "pod-2": "n1"}, nil
				}
				c.agentData.mark = func(context.Context, string) error { calls++; return err }
				return c, c.markAgentDataNodes, &calls, func() { err = nil }
			},
			unread: func(c *Controller) func() {
				was := c.agentData.pods
				c.agentData.pods = func(context.Context) (map[string]string, error) { return nil, errNoAnswer }
				return func() { c.agentData.pods = was }
			}},
		{name: "journal label", place: retryJournalLabel,
			setup: func(t *testing.T) (*Controller, func(context.Context), *int, func()) {
				c, _, base := journalFixture(t, journalConfig(), platform.JournalNode{Name: "n1", OSImage: "Ubuntu 22.04.5 LTS", Accelerator: true})
				p := &refusedJournal{journalPlatform: base, err: errNoAnswer}
				c.platform = p
				return c, c.reconcileJournalLabels, &p.calls, func() { p.err = nil }
			},
			unread: withUnreadNodes},
		{name: "journal label, nodes unread", place: retryJournalLabel,
			setup: func(t *testing.T) (*Controller, func(context.Context), *int, func()) {
				c, _, base := journalFixture(t, journalConfig(), platform.JournalNode{Name: "n1", OSImage: "Ubuntu 22.04.5 LTS", Accelerator: true})
				p := &refusedJournal{journalPlatform: base, err: errNoAnswer}
				c.platform = p
				return c, c.reconcileJournalLabels, &p.calls, func() { p.err = nil }
			},
			unread: func(c *Controller) func() {
				p := c.platform.(*refusedJournal)
				p.readErr = errNoAnswer
				return func() { p.readErr = nil }
			}},
		{name: "removal of a checkpoint request", place: retryStampClear,
			setup: stampClear(types.ClassECCDBE, types.StateResolved),
			unread: func(c *Controller) func() {
				c.checkpointStamps.stamping.Lock()
				return c.checkpointStamps.stamping.Unlock
			}},
		{name: "removal of a checkpoint request, incident unread", place: retryStampClear,
			setup: stampClear(types.ClassECCDBE, types.StateResolved), unread: without("GetIncident")},
		{name: "removal of a checkpoint request, trail unread", place: retryStampClear,
			setup: stampClear(types.ClassCloudInterruption, types.StateNeedsHuman), unread: without("DecisionTrail")},
		{name: "recreated node of an agent, unread", place: retryRecreatedAgent, setup: recreated("", errNoAnswer), unread: unlisted},
		{name: "recreated node of an agent, not confirmed", place: retryRecreatedAgent, setup: recreated("old", nil), unread: withUnreadNodes},
		{name: "claimed node, unread", place: retryRepairIdentity, setup: claimed("", errNoAnswer), unread: unlisted},
		{name: "claimed node, still there", place: retryRepairIdentity, setup: claimed("original", nil), unread: unlisted},
		{name: "claimed node, claims unread", place: retryRepairIdentity, setup: claimed("", errNoAnswer), unread: without("ListRepairNodeIdentities")},
		{name: "recreated node of an agent, not saved", place: retryRecreatedAgent,
			setup: unsaved("MarkAgentNodeDeleted", recreated("new", nil)), unread: unlisted},
		{name: "claimed node, not saved", place: retryRepairIdentity,
			setup: unsaved("WithTx", claimed("", nil)), unread: unlisted},
	}
}

// A call of a sweep that failed, or did not confirm what the sweep saw, is
// made again a minute later, not in each of the passes between, and not
// earlier because a pass could not read what it would call for. After a
// restart it is made at once. Once it went through, the wait is gone and the
// call is not made again.
func TestAFailedSweepCallWaitsAMinute(t *testing.T) {
	for _, tc := range pacedCalls() {
		t.Run(tc.name, func(t *testing.T) {
			c, sweep, calls, fix := tc.setup(t)
			passAt := sweepAt(t, c, sweep)
			want := func(n, waits int, when string) {
				t.Helper()
				if *calls != n {
					t.Fatalf("%d calls %s, want %d", *calls, when, n)
				}
				if got := waitsAt(c, tc.place); got != waits {
					t.Fatalf("%d waits %s, want %d", got, when, waits)
				}
			}
			minuteOfPasses(passAt)
			want(2, 1, "in a minute")
			read := tc.unread(c)
			passAt(70 * time.Second)
			read()
			passAt(80 * time.Second)
			want(2, 1, "after a pass that could not read")
			c.janitorTurns.reset()
			passAt(90 * time.Second)
			want(3, 1, "after a restart")
			fix()
			passAt(100 * time.Second)
			want(3, 1, "before the minute is over")
			passAt(150 * time.Second)
			want(4, 0, "after the minute")
			passAt(160 * time.Second)
			want(4, 0, "after the one that went through")
		})
	}
}

// The janitor asks once more for a node it did not find before it writes. When
// that read fails, the incident stays as it is, and the read is made again a
// minute later with everything that goes before the write.
func TestAFailedSecondNodeReadWaitsAMinute(t *testing.T) {
	for _, place := range absentNodeWrites {
		t.Run(place.name, func(t *testing.T) {
			c, st, id := place.fixture(t)
			before := mustIncident(t, st, id)
			rows := len(trail(t, st, id))
			fail, second := true, 0
			passAt := sweepAt(t, c, func(ctx context.Context) {
				was := c.platform
				defer func() { c.platform = was }()
				c.platform = &scriptedPresence{Platform: was, answer: func(read int) (bool, error) {
					if read == 1 {
						return false, nil
					}
					second++
					if fail {
						return false, errNoAnswer
					}
					return false, nil
				}}
				c.resolveIncidentsOnVanishedNodes(ctx)
			})
			minuteOfPasses(passAt)
			if second != 2 || waitsAt(c, retryGoneNode) == 0 {
				t.Fatalf("%d second reads in a minute and %d waits, want 2 and a wait", second, waitsAt(c, retryGoneNode))
			}
			if inc := mustIncident(t, st, id); inc.State != before.State || len(trail(t, st, id)) != rows {
				t.Fatalf("%s after failed reads, want %s and no new row%s", inc.State, before.State, dump(trail(t, st, id)))
			}
			fail = false
			passAt(110 * time.Second)
			if second != 2 {
				t.Fatalf("%d second reads before the minute is over, want 2", second)
			}
			passAt(120 * time.Second)
			if inc := mustIncident(t, st, id); inc.State != place.state || !auditHas(trail(t, st, id), place.action, "") {
				t.Fatalf("%s after the read that found no node, want %s with %s%s", inc.State, place.state, place.action, dump(trail(t, st, id)))
			}
			if n := waitsAt(c, retryGoneNode); n != 0 {
				t.Fatalf("%d waits after the write", n)
			}
		})
	}
}

// A close the store refused is tried again a minute later, with its reads.
func TestAnUnsavedCloseOnAGoneNodeWaitsAMinute(t *testing.T) {
	c, st := absentNodeController(t)
	id := absentNodeIncident(t, st, "inc-gone", types.StateEvaluating, "").ID
	refusing := refuseUpdates(st)
	c.store = refusing
	p := &scriptedPresence{Platform: c.platform, answer: nodeAbsent}
	c.platform = p
	passAt := sweepAt(t, c, c.resolveIncidentsOnVanishedNodes)
	minuteOfPasses(passAt)
	// Seven passes read the node once, two of them again before the close.
	if p.reads != 9 {
		t.Fatalf("%d reads of the node in a minute, want 9", p.reads)
	}
	refusing.refuse.Store(false)
	passAt(110 * time.Second)
	if got := mustIncident(t, st, id).State; got != types.StateEvaluating {
		t.Fatalf("%s before the minute is over, want EVALUATING", got)
	}
	passAt(120 * time.Second)
	if got := mustIncident(t, st, id).State; got != types.StateResolved {
		t.Fatalf("%s after the minute, want RESOLVED", got)
	}
}

// conditionReads counts the reads of a node's conditions for an audit entry.
type conditionReads struct {
	*labelledNodes
	calls int
}

func (p *conditionReads) NodeConditions(context.Context, string) (*types.NodeConditionSnapshot, error) {
	p.calls++
	return &types.NodeConditionSnapshot{}, nil
}

// The two sweeps that close an agent-down incident read the node for its audit
// entry. A close the store refused is made again a minute later, with the read.
func TestAnUnsavedCloseOfAnAgentDownIncidentWaitsAMinute(t *testing.T) {
	gpu, cpu := map[string]string{"pool": "gpu"}, map[string]string{"pool": "cpu"}
	for name, end := range map[string]struct {
		selector map[string]string
		reports  bool
		sweep    func(*Controller, context.Context)
	}{
		"not scheduled": {gpu, false, (*Controller).resolveAgentDownOffAgentNodes},
		"reports again": {nil, true, (*Controller).resolveAgentDownOnReportingNodes},
	} {
		t.Run(name, func(t *testing.T) {
			c, st, labelled, _, _ := agentSelectorFixture(t, nil, map[string]map[string]string{"gpu-1": gpu})
			heartbeat(t, st, "gpu-1", time.Now().Add(-time.Hour))
			if err := c.ingest(t.Context(), agentDown("gpu-1")); err != nil {
				t.Fatal(err)
			}
			setAgentSelector(c, end.selector)
			labelled.set("gpu-1", cpu)
			if end.reports {
				heartbeat(t, st, "gpu-1", time.Now())
			}
			p := &conditionReads{labelledNodes: labelled}
			c.platform = p
			refusing := refuseUpdates(st)
			c.store = refusing
			state := func() types.IncidentState {
				t.Helper()
				return classIncidents(t, st, "gpu-1", types.ClassAgentDown)[0].State
			}
			passAt := sweepAt(t, c, func(ctx context.Context) { end.sweep(c, ctx) })
			minuteOfPasses(passAt)
			if p.calls != 2 || state() != types.StateOpen {
				t.Fatalf("%d reads in a minute and %s, want 2 and OPEN", p.calls, state())
			}
			// A pass that cannot list the incidents does not end the wait.
			listed := without("ListIncidents")(c)
			passAt(70 * time.Second)
			listed()
			// Nor does one that cannot read whether the incident ran a step.
			readable := without("AuditMatches")(c)
			passAt(80 * time.Second)
			readable()
			refusing.refuse.Store(false)
			passAt(110 * time.Second)
			if p.calls != 2 || state() != types.StateOpen {
				t.Fatalf("%d reads before the minute is over and %s, want 2 and OPEN", p.calls, state())
			}
			passAt(120 * time.Second)
			if p.calls != 3 || state() != types.StateResolved {
				t.Fatalf("%d reads after the minute and %s, want 3 and RESOLVED", p.calls, state())
			}
			if n := waitsAt(c, retryAgentDownEnd); n != 0 {
				t.Fatalf("%d waits after the close", n)
			}
		})
	}
}

// auditReadPlaces are the other places where a janitor reads the node for an
// audit entry right before a change of an incident. Each returns the count of
// these reads, and the sweep that takes the incident to its end.
func auditReadPlaces() []auditReadPlace {
	var places []auditReadPlace
	add := func(name string, end types.IncidentState, setup func(t *testing.T) (*Controller, *sqlite.Store, string, func(context.Context), *int)) {
		places = append(places, auditReadPlace{name, end, setup})
	}
	for _, place := range absentNodeWrites {
		if place.action == nodeNotFoundAction {
			continue // Its row says nothing about the conditions of the node.
		}
		add("gone node, "+place.name, place.state, func(t *testing.T) (*Controller, *sqlite.Store, string, func(context.Context), *int) {
			c, st, id := place.fixture(t)
			p := &returningPresence{Platform: c.platform, gone: true}
			c.platform = p
			return c, st, id, c.resolveIncidentsOnVanishedNodes, &p.audits
		})
	}
	add("parked, node registered again", types.StateSuperseded, func(t *testing.T) (*Controller, *sqlite.Store, string, func(context.Context), *int) {
		c, st, base, _, id := awaitingDrain(t)
		inc := mustIncident(t, st, id)
		if err := c.DecideApproval(t.Context(), id, "bob", "test", types.ApprovalRejected, inc.ApprovalEpoch, "not now", ""); err != nil {
			t.Fatal(err)
		}
		waitSettled(t, c, st, id, func(inc *types.Incident) bool { return inc.State == types.StateNeedsHuman })
		base.registerAgain("n1")
		c.sweepSuccessors(t.Context())
		p := &successorConditions{successorPlatform: base}
		c.platform = p
		return c, st, id, c.resolveIncidentsOnVanishedNodes, &p.calls
	})
	for name, state := range map[string]types.IncidentState{"interruption ended": "", "interruption ended, orphaned step": types.StateExecuting} {
		add(name, types.StateResolved, func(t *testing.T) (*Controller, *sqlite.Store, string, func(context.Context), *int) {
			c, st, id, _, _ := endedInterruptionFixture(t, func(int) error { return nil })
			if state != "" {
				setIncidentState(t, c, id, state)
			}
			p := &interruptedConditions{refusingInterruptionPlatform: c.platform.(*refusingInterruptionPlatform)}
			c.platform = p
			return c, st, id, func(ctx context.Context) { c.pollInterruptions(ctx) }, &p.calls
		})
	}
	add("linked interruption ended", types.StateResolved, func(t *testing.T) (*Controller, *sqlite.Store, string, func(context.Context), *int) {
		c, st, q, id, _ := linkedInterruption(t)
		q.mmu.Lock()
		delete(q.uids, "n1")
		q.mmu.Unlock()
		p := &takeoverConditions{takeoverQueue: q}
		c.platform = p
		return c, st, id, func(ctx context.Context) { c.pollInterruptions(ctx) }, &p.calls
	})
	return places
}

type auditReadPlace struct {
	name  string
	end   types.IncidentState
	setup func(t *testing.T) (c *Controller, st *sqlite.Store, id string, sweep func(context.Context), reads *int)
}

type successorConditions struct {
	*successorPlatform
	calls int
}

func (p *successorConditions) NodeConditions(context.Context, string) (*types.NodeConditionSnapshot, error) {
	p.calls++
	return &types.NodeConditionSnapshot{}, nil
}

type interruptedConditions struct {
	*refusingInterruptionPlatform
	calls int
}

func (p *interruptedConditions) NodeConditions(context.Context, string) (*types.NodeConditionSnapshot, error) {
	p.calls++
	return &types.NodeConditionSnapshot{}, nil
}

type takeoverConditions struct {
	*takeoverQueue
	calls int
}

func (p *takeoverConditions) NodeConditions(context.Context, string) (*types.NodeConditionSnapshot, error) {
	p.calls++
	return &types.NodeConditionSnapshot{}, nil
}

// While the store refuses a change, the node is read for its audit entry once
// a minute at every place, and not by the passes in between.
func TestAnUnsavedChangeReadsTheConditionsOnceAMinute(t *testing.T) {
	for _, place := range auditReadPlaces() {
		t.Run(place.name, func(t *testing.T) {
			c, st, id, sweep, reads := place.setup(t)
			before := mustIncident(t, st, id).State
			refusing := refuseUpdates(st)
			c.store = refusing
			passAt := sweepAt(t, c, sweep)
			want := func(n int, state types.IncidentState, when string) {
				t.Helper()
				if got := mustIncident(t, st, id).State; *reads != n || got != state {
					t.Fatalf("%d reads and %s %s, want %d and %s%s", *reads, got, when, n, state, dump(trail(t, st, id)))
				}
			}
			for at := time.Duration(0); at < time.Minute; at += 10 * time.Second {
				passAt(at)
				want(1, before, "at "+at.String())
			}
			passAt(time.Minute)
			want(2, before, "a minute after the first")
			refusing.refuse.Store(false)
			passAt(110 * time.Second)
			want(2, before, "before the second minute is over")
			passAt(120 * time.Second)
			if got := mustIncident(t, st, id).State; *reads < 3 || got != place.end {
				t.Fatalf("%d reads and %s after the second minute, want a third and %s%s", *reads, got, place.end, dump(trail(t, st, id)))
			}
		})
	}
}

// unreadTaintOwners fails to read the incidents behind a degraded taint.
type unreadTaintOwners struct{ *refusingTaintPlatform }

func (unreadTaintOwners) DegradedTaintOwners(context.Context, string) ([]string, bool, bool, string, error) {
	return nil, false, false, "", errNoAnswer
}

// withPlatform puts another platform in the place of the controller's until
// the returned function is run.
func withPlatform(other func(platform.Platform) platform.Platform) func(*Controller) func() {
	return func(c *Controller) func() {
		was := c.platform
		c.platform = other(was)
		return func() { c.platform = was }
	}
}

// A sweep that could not read what its calls are for says so, so that the end
// of the pass keeps the waits of the calls it did not come to. Once the read
// goes well, it does not.
func TestASweepSaysWhenItCouldNotRead(t *testing.T) {
	taint := func(open bool, owner string) func(*testing.T) (*Controller, func(context.Context)) {
		return func(t *testing.T) (*Controller, func(context.Context)) {
			c, st, p, _, _ := refusingTaintFixture(t, 0)
			p.mark("n1", "PreferNoSchedule")
			if owner != "" {
				p.owners["n1"], p.recorded["n1"] = []string{owner}, true
			}
			if open {
				openIncident(t, st, "inc-open", "n1", types.StateExecuting)
			}
			return c, func(ctx context.Context) { c.reconcileDegradedTaints(ctx) }
		}
	}
	vanished := func(t *testing.T) (*Controller, func(context.Context)) {
		c, st := absentNodeController(t)
		absentNodeIncident(t, st, "inc-gone", types.StateNeedsHuman, "")
		c.platform = &scriptedPresence{Platform: c.platform, answer: func(int) (bool, error) { return true, nil }}
		return c, c.resolveIncidentsOnVanishedNodes
	}
	interruptions := func(t *testing.T) (*Controller, func(context.Context)) {
		c, _, _, _, _ := endedInterruptionFixture(t, func(int) error { return nil })
		return c, c.pollInterruptions
	}
	// openOnes hands a part of the interruption janitor the open incidents, as
	// the janitor does.
	openOnes := func(t *testing.T, c *Controller, part func(context.Context, []*types.Incident)) func(context.Context) {
		incidents, err := c.openInterruptionIncidents(t.Context())
		if err != nil || len(incidents) != 1 {
			t.Fatalf("%d open interruptions, err %v; want 1", len(incidents), err)
		}
		return func(ctx context.Context) { part(ctx, incidents) }
	}
	for _, tc := range []struct {
		name   string
		setup  func(*testing.T) (*Controller, func(context.Context))
		unread func(*Controller) (read func())
	}{
		{"holds of nodes uncordoned by hand", func(t *testing.T) (*Controller, func(context.Context)) {
			p := &refusingRecordsPlatform{}
			handUncordonedFixture(t, p)
			c, _, _ := recordRefusalController(t, p, 0)
			return c, c.releaseHoldsUncordonedByHand
		}, withPlatform(func(p platform.Platform) platform.Platform {
			return &failedManualUncordonList{p.(*refusingRecordsPlatform)}
		})},
		{"incidents on vanished nodes", vanished, without("ListIncidents")},
		{"whether a node is there", vanished, withPlatform(func(p platform.Platform) platform.Platform {
			return &scriptedPresence{Platform: p, answer: func(int) (bool, error) { return false, errNoAnswer }}
		})},
		{"open incidents of a tainted node", taint(false, "inc-old"), without("ListIncidents of a node")},
		{"incident behind the taint of a node without an open one", taint(false, "inc-old"), without("GetIncident")},
		{"owners of the taint of a node under an incident", taint(true, "inc-old"),
			withPlatform(func(p platform.Platform) platform.Platform {
				return unreadTaintOwners{p.(*refusingTaintPlatform)}
			})},
		{"incidents of a tainted node under an incident", taint(true, "inc-old"), without("ListIncidents of a node")},
		{"recorded owner of the taint of a node under an incident", taint(true, "inc-old"), without("GetIncident")},
		{"announced interruptions", interruptions, func(c *Controller) func() {
			p := c.platform.(*refusingInterruptionPlatform).interruptionPlatform
			p.readErr = errNoAnswer
			return func() { p.readErr = nil }
		}},
		{"open interruptions", interruptions, without("ListIncidents")},
		{"trail of an ended interruption", func(t *testing.T) (*Controller, func(context.Context)) {
			c, _ := interruptions(t)
			return c, openOnes(t, c, func(ctx context.Context, incidents []*types.Incident) {
				c.endInterruptions(ctx, incidents, nil, nil, nil)
			})
		}, without("AuditMatches")},
		{"trail of a warned interruption", func(t *testing.T) (*Controller, func(context.Context)) {
			c, _, _, _, _ := warnedInterruption(t)
			return c, openOnes(t, c, c.observeInterruptionWarnings)
		}, without("AuditMatches")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, sweep := tc.setup(t)
			missed := func() bool {
				c.janitorTurns.begin()
				defer c.janitorTurns.end()
				sweep(withPassTurns(t.Context(), &c.janitorTurns))
				return c.janitorTurns.retries.missed
			}
			read := tc.unread(c)
			if !missed() {
				t.Fatal("the sweep that could not read says nothing")
			}
			read()
			if missed() {
				t.Fatal("the sweep that read everything says it missed something")
			}
		})
	}
}

// A stamp whose first try has to wait, because other failed calls used up the
// time of the pass, was not tried: nothing is logged about it. The first
// failure of its own is.
func TestAStampThatWaitsForItsFirstTryIsNoFailure(t *testing.T) {
	plat := &checkpointPlatform{}
	calls := 0
	plat.clear = func(platform.StampedWorkload, int) error { calls++; return errNoAnswer }
	c, _, _ := checkpointFixture(t, plat, enabledPolicy())
	storeIncident(t.Context(), t, c.store, sharedCordonIncident("inc-stamp", types.ClassECCDBE), types.StateResolved)
	plat.stamp(stampOf("train", "inc-stamp"))
	var logs bytes.Buffer
	c.log = slog.New(slog.NewTextHandler(&logs, nil))
	c.janitorTurns.begin()
	defer c.janitorTurns.end()
	ctx := withPassTurns(t.Context(), &c.janitorTurns)
	const line = "could not remove a request that nobody follows up any more"
	for _, want := range []struct {
		used         time.Duration
		calls, lines int
	}{{passRetryBudget, 0, 0}, {0, 1, 1}} {
		c.janitorTurns.retries.failed = want.used
		c.clearCheckpointStamps(ctx)
		if got := strings.Count(logs.String(), line); calls != want.calls || got != want.lines {
			t.Fatalf("with %s used: %d calls and %d lines, want %d and %d:\n%s", want.used, calls, got, want.calls, want.lines, logs.String())
		}
	}
}
