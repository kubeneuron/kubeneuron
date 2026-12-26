// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// presenceCounter answers NodeExists from a script and counts the reads of
// each node. A node the script does not name exists.
type presenceCounter struct {
	janitorPlatform
	reads  map[string]int
	answer func(node string, read int) (bool, error)
}

func (p *presenceCounter) NodeExists(_ context.Context, node string) (bool, error) {
	p.reads[node]++
	if p.answer == nil {
		return true, nil
	}
	return p.answer(node, p.reads[node])
}

// presenceSweep opens n incidents on each of nodes, half of them waiting for
// a person, and returns the sweep, which reports the reads of each node, and
// the states of the incidents.
func presenceSweep(t *testing.T, answer func(string, int) (bool, error), n int, nodes ...string) (sweep func() map[string]int, states func() map[types.IncidentState]int) {
	t.Helper()
	p := &presenceCounter{answer: answer}
	c, st := stackTestController(t, p)
	var ids []string
	for _, node := range nodes {
		for i := range n {
			inc := &types.Incident{
				ID: fmt.Sprintf("inc-%s-%d", node, i), Class: types.ClassFellOffBus, RepairNodeUID: "uid-" + node,
				Target: types.Target{Node: node, GPUUUID: fmt.Sprintf("GPU-%d", i)}, State: types.StateEvaluating,
			}
			if i%2 == 1 {
				inc.State = types.StateNeedsHuman
			}
			if err := st.CreateIncident(t.Context(), inc); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, inc.ID)
		}
	}
	sweep = func() map[string]int {
		p.reads = map[string]int{}
		c.resolveIncidentsOnVanishedNodes(t.Context())
		return p.reads
	}
	states = func() map[types.IncidentState]int {
		out := map[types.IncidentState]int{}
		for _, id := range ids {
			out[mustIncident(t, st, id).State]++
		}
		return out
	}
	return sweep, states
}

// Each present node is read once in a sweep, however many incidents it has, and
// the next sweep reads again.
func TestVanishedNodeSweepReadsEachPresentNodeOnce(t *testing.T) {
	sweep, states := presenceSweep(t, nil, 4, "node-a", "node-b")
	before := states()
	for range 3 {
		if got, want := sweep(), map[string]int{"node-a": 1, "node-b": 1}; !maps.Equal(got, want) {
			t.Fatalf("reads = %v, want %v", got, want)
		}
	}
	if got := states(); !maps.Equal(got, before) {
		t.Fatalf("states = %v, want them unchanged: %v", got, before)
	}
}

// The incidents after the one that read get the same error, not an answer.
func TestNodePresenceReadsReturnAFailureAgain(t *testing.T) {
	down := errors.New("the API is unavailable")
	p := &presenceCounter{reads: map[string]int{}, answer: func(string, int) (bool, error) { return true, down }}
	nodes := newNodePresenceReads(p)
	for range 3 {
		if exists, err := nodes.exists(t.Context(), "node-a"); exists || !errors.Is(err, down) {
			t.Fatalf("exists = %t, %v, want false and the error of the read", exists, err)
		}
	}
	if p.reads["node-a"] != 1 {
		t.Fatalf("%d reads, want 1", p.reads["node-a"])
	}
}

// A failed read says nothing about the node: no incident of it ends in this
// sweep, and the next sweep asks again. It says nothing about another node.
func TestVanishedNodeSweepKeepsAFailedReadAsAFailure(t *testing.T) {
	down := true
	sweep, states := presenceSweep(t, func(node string, _ int) (bool, error) {
		if node == "node-a" && down {
			return false, errors.New("the API is unavailable")
		}
		return false, nil
	}, 4, "node-a", "node-b")

	if got, want := sweep(), map[string]int{"node-a": 1, "node-b": 5}; !maps.Equal(got, want) {
		t.Fatalf("reads = %v, want %v", got, want)
	}
	want := map[types.IncidentState]int{types.StateEvaluating: 2, types.StateNeedsHuman: 2, types.StateResolved: 4}
	if got := states(); !maps.Equal(got, want) {
		t.Fatalf("states = %v, want only the incidents of node-b closed: %v", got, want)
	}
	down = false
	if got, want := sweep(), map[string]int{"node-a": 5}; !maps.Equal(got, want) {
		t.Fatalf("reads once the API answers = %v, want %v", got, want)
	}
	if got := states()[types.StateResolved]; got != 8 {
		t.Fatalf("%d incidents closed once the API answers, want 8", got)
	}
}

// An incident ends only on its own read. A node registered again in the
// middle of a sweep, or one that can no longer be read, keeps the incidents
// the sweep has not ended, and they share that newer answer.
func TestVanishedNodeSweepEndsAnIncidentOnItsOwnRead(t *testing.T) {
	for _, tc := range []struct {
		name          string
		absent        int
		then          error
		reads, closed int
	}{
		{"back before the first close", 1, nil, 2, 0},
		{"back after the first close", 2, nil, 3, 1},
		{"unreadable after the first close", 2, errors.New("the API is unavailable"), 3, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sweep, states := presenceSweep(t, func(_ string, read int) (bool, error) {
				if read <= tc.absent {
					return false, nil
				}
				return tc.then == nil, tc.then
			}, 4, "node-a")
			if got, want := sweep(), map[string]int{"node-a": tc.reads}; !maps.Equal(got, want) {
				t.Fatalf("reads = %v, want %v", got, want)
			}
			if got := states()[types.StateResolved]; got != tc.closed {
				t.Fatalf("%d incidents closed, want %d", got, tc.closed)
			}
		})
	}
}

// scriptedPresence is a platform whose node reads are answered from a script.
type scriptedPresence struct {
	platform.Platform
	reads  int
	answer func(read int) (bool, error)
}

func (p *scriptedPresence) NodeExists(context.Context, string) (bool, error) {
	p.reads++
	return p.answer(p.reads)
}

// sweepAnswering runs one sweep of c with answer in place of its platform's
// node reads, and returns the number of reads.
func sweepAnswering(t *testing.T, c *Controller, answer func(read int) (bool, error)) int {
	t.Helper()
	was := c.platform
	p := &scriptedPresence{Platform: was, answer: answer}
	c.platform = p
	defer func() { c.platform = was }()
	c.resolveIncidentsOnVanishedNodes(t.Context())
	return p.reads
}

func nodeAbsent(int) (bool, error) { return false, nil }

// absentNodeController runs on a platform of its own and has the playbook
// cloud-replace.
func absentNodeController(t *testing.T) (*Controller, *sqlite.Store) {
	t.Helper()
	c, st := stackTestController(t, &janitorPlatform{})
	c.SetEngine(ladderEngine(t, recoverymode.Approval, recoverymode.RemoveFirst, false, cordonDrainThen("cloud-replace", "platform.replace_node", "")))
	return c, st
}

func absentNodeIncident(t *testing.T, st *sqlite.Store, id string, state types.IncidentState, playbook string) *types.Incident {
	t.Helper()
	inc := &types.Incident{
		ID: id, Class: types.ClassFellOffBus, RepairNodeUID: "uid-gone", Playbook: playbook,
		Target: types.Target{Node: "gone", GPUUUID: "GPU-" + id}, State: state, OpenedAt: time.Now(),
	}
	if err := st.CreateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
	return inc
}

// lateFollower opens an incident without a cloud step on the machine that
// follower's owner replaced.
func lateFollower(t *testing.T, st *sqlite.Store, follower *types.Incident) string {
	t.Helper()
	pinned := mustIncident(t, st, follower.ID)
	late := &types.Incident{
		ID: "inc-late", Class: types.ClassGPULost, Target: types.Target{Node: "n1"}, State: types.StateEvaluating,
		CloudIdentity: pinned.CloudIdentity, RepairNodeUID: pinned.RepairNodeUID, OpenedAt: time.Now(),
	}
	if err := st.CreateIncident(t.Context(), late); err != nil {
		t.Fatal(err)
	}
	return late.ID
}

// absentNodeWrites are the places where a sweep writes because it found no
// Node. Each returns an incident the next sweep takes to that place.
var absentNodeWrites = []struct {
	name    string
	fixture func(t *testing.T) (*Controller, *sqlite.Store, string)
	action  string
	state   types.IncidentState
}{
	{"first record", func(t *testing.T) (*Controller, *sqlite.Store, string) {
		c, st, _, _, id := awaitingDrain(t)
		return c, st, id
	}, nodeNotFoundAction, types.StateAwaitingApproval},
	{"removed outside", func(t *testing.T) (*Controller, *sqlite.Store, string) {
		c, st, _, _, id := awaitingDrain(t)
		confirmNodeGoneAfter(t, 0)
		sweepAnswering(t, c, nodeAbsent)
		if !auditHas(trail(t, st, id), nodeNotFoundAction, "") {
			t.Fatal("the first read is not recorded")
		}
		return c, st, id
	}, nodeRemovedOutsideAction, types.StateSuperseded},
	{"machine replaced and verified", func(t *testing.T) (*Controller, *sqlite.Store, string) {
		c, st, _, _, owner, follower := replaceUnderFollower(t, recoverymode.RemoveFirst, "", false, false)
		id := lateFollower(t, st, follower)
		verifyOwnerReplacement(t, c, st, owner, poolNodeName)
		return c, st, id
	}, machineReplacedAction, types.StateSuperseded},
	{"machine replaced, not verified", func(t *testing.T) (*Controller, *sqlite.Store, string) {
		c, st, _, _, owner, follower := replaceUnderFollower(t, recoverymode.RemoveFirst, "", false, false)
		id := lateFollower(t, st, follower)
		if err := c.ResolveIncident(t.Context(), owner, "alice", "closed manually"); err != nil {
			t.Fatal(err)
		}
		return c, st, id
	}, "quarantine", types.StateNeedsHuman},
	{"repair owner deleted", func(t *testing.T) (*Controller, *sqlite.Store, string) {
		c, st := absentNodeController(t)
		inc := absentNodeIncident(t, st, "inc-gone", types.StateEvaluating, "")
		wait := controlNote("wait-for-node-repair", "node repair is owned by incident deleted")
		wait.Params = map[string]string{"owner_id": "deleted"}
		appendRows(t, c, inc, wait)
		return c, st, inc.ID
	}, "quarantine", types.StateNeedsHuman},
	{"close", func(t *testing.T) (*Controller, *sqlite.Store, string) {
		c, st := absentNodeController(t)
		return c, st, absentNodeIncident(t, st, "inc-gone", types.StateEvaluating, "").ID
	}, "node-replaced", types.StateResolved},
	{"close of an orphaned step", func(t *testing.T) (*Controller, *sqlite.Store, string) {
		c, st := absentNodeController(t)
		return c, st, absentNodeIncident(t, st, "inc-gone", types.StateExecuting, "").ID
	}, "node-replaced", types.StateResolved},
}

// Whatever a sweep writes because a node is gone rests on a read of its own,
// made after the sweep's shared one. When that read finds the node or fails,
// nothing is written; a sweep that finds no node both times writes. The one
// exception, a node found right before its incident ends as removed outside,
// is TestVanishedNodeSweepStartsOverWhenTheSecondReadFindsTheNode.
func TestVanishedNodeSweepReadsAgainBeforeItWrites(t *testing.T) {
	for _, place := range absentNodeWrites {
		for _, second := range []struct {
			name   string
			exists bool
			err    error
		}{
			{"node back", true, nil},
			{"read failed", false, errors.New("the API is unavailable")},
		} {
			if place.action == nodeRemovedOutsideAction && second.exists {
				continue
			}
			t.Run(place.name+"/"+second.name, func(t *testing.T) {
				c, st, id := place.fixture(t)
				before, rows := mustIncident(t, st, id), len(trail(t, st, id))
				sweepAnswering(t, c, func(read int) (bool, error) {
					if read == 1 {
						return false, nil
					}
					return second.exists, second.err
				})
				if inc, entries := mustIncident(t, st, id), trail(t, st, id); inc.State != before.State || inc.Version != before.Version || len(entries) != rows {
					t.Fatalf("state = %s, %d rows; want %s and %d%s", inc.State, len(entries), before.State, rows, dump(entries))
				}
				sweepAnswering(t, c, nodeAbsent)
				inc, entries := mustIncident(t, st, id), trail(t, st, id)
				if inc.State != place.state || countActions(entries[rows:], place.action) == 0 {
					t.Fatalf("state = %s; want %s by %s once no read finds the node%s", inc.State, place.state, place.action, dump(entries))
				}
			})
		}
	}
}

// returningPresence finds no Node until the lookup for the audit entry has
// run, and finds it from then on; once gone, it finds none at all.
type returningPresence struct {
	platform.Platform
	audits int
	gone   bool
}

func (p *returningPresence) NodeExists(context.Context, string) (bool, error) {
	return !p.gone && p.audits > 0, nil
}

func (p *returningPresence) NodeConditions(context.Context, string) (*types.NodeConditionSnapshot, error) {
	p.audits++
	return &types.NodeConditionSnapshot{NodeUID: "uid-back"}, nil
}

// The lookup of what an audit entry says about the node can take seconds, and
// the node can be registered again meanwhile. The last read of the node comes
// after it, so the incident does not end. An incident that does end makes the
// lookup once. The first record makes none.
func TestVanishedNodeSweepReadsTheNodeAfterTheAuditLookup(t *testing.T) {
	for _, place := range absentNodeWrites {
		if place.action == nodeNotFoundAction {
			continue
		}
		t.Run(place.name, func(t *testing.T) {
			c, st, id := place.fixture(t)
			before, rows := mustIncident(t, st, id), len(trail(t, st, id))
			p := &returningPresence{Platform: c.platform}
			c.platform = p
			c.resolveIncidentsOnVanishedNodes(t.Context())
			if p.audits != 1 {
				t.Fatalf("%d audit lookups, want 1", p.audits)
			}
			inc, entries := mustIncident(t, st, id), trail(t, st, id)
			want := 0
			if place.action == nodeRemovedOutsideAction {
				want = 1
			}
			if inc.State != before.State || inc.Version != before.Version || len(entries) != rows+want || countActions(entries[rows:], nodeFoundAction) != want {
				t.Fatalf("state = %s, %d rows; want %s and %d%s", inc.State, len(entries), before.State, rows+want, dump(entries))
			}
			if place.action == nodeRemovedOutsideAction {
				return // the minute has started over
			}
			p.audits, p.gone = 0, true
			c.resolveIncidentsOnVanishedNodes(t.Context())
			if inc := mustIncident(t, st, id); inc.State != place.state || p.audits != 1 {
				t.Fatalf("state = %s after %d audit lookups, want %s after 1", inc.State, p.audits, place.state)
			}
		})
	}
}

// trailsBeforeWrites counts, at each transaction, the trails read since the
// node was last read.
type trailsBeforeWrites struct {
	trailCounter
	since []int
}

func (s *trailsBeforeWrites) WithTx(ctx context.Context, fn func(store.Tx) error) error {
	s.since = append(s.since, s.reads)
	return s.trailCounter.WithTx(ctx, fn)
}

// A hand-over that names the signals recorded during an unconfirmed removal
// reads them before the last read of the node, and still names them.
func TestVanishedNodeSweepReadsTheSignalNoteBeforeTheNode(t *testing.T) {
	for _, place := range absentNodeWrites {
		if place.action != "quarantine" {
			continue
		}
		t.Run(place.name, func(t *testing.T) {
			c, st, id := place.fixture(t)
			inc := mustIncident(t, st, id)
			inc.RemoveFirst = &types.RemoveFirstRecord{RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: "op-1", Phase: cloud.RemoveFirstDeleting}, Version: 1}
			if err := st.UpdateIncident(t.Context(), inc); err != nil {
				t.Fatal(err)
			}
			signal := controlNote(replacedNodeSignalAction, "signal")
			signal.Params = map[string]string{removalParam: removalUnconfirmed, "signal_class": string(types.ClassAgentDown)}
			appendRows(t, c, inc, signal)
			counter := &trailsBeforeWrites{trailCounter: trailCounter{Store: st}}
			c.store = counter
			sweepAnswering(t, c, func(int) (bool, error) {
				counter.reads = 0
				return false, nil
			})
			ends := entriesOf(trail(t, st, id), "quarantine")
			if len(ends) != 1 || strings.Count(ends[0].Result, string(types.ClassAgentDown)) != 1 {
				t.Fatalf("want one hand-over that names the signal once%s", dump(trail(t, st, id)))
			}
			if !slices.Equal(counter.since, []int{0}) {
				t.Fatalf("trail reads between the last read of the node and each transaction = %v, want one transaction with none", counter.since)
			}
		})
	}
}

// The read right before an incident ends as removed outside finds the node:
// that is recorded and the minute starts over. A node gone again at the next
// sweep does not end the incident on the earlier record.
func TestVanishedNodeSweepStartsOverWhenTheSecondReadFindsTheNode(t *testing.T) {
	c, st, _, _, id := awaitingDrain(t)
	sweepAnswering(t, c, nodeAbsent)
	confirmNodeGoneAfter(t, 0)
	before := mustIncident(t, st, id)
	if got := sweepAnswering(t, c, func(read int) (bool, error) { return read > 1, nil }); got != 2 {
		t.Fatalf("%d reads, want 2", got)
	}
	inc, entries := mustIncident(t, st, id), trail(t, st, id)
	if inc.State != before.State || inc.Version != before.Version || countActions(entries, nodeFoundAction) != 1 || countActions(entries, nodeNotFoundAction) != 1 {
		t.Fatalf("state = %s, want %s with the node recorded as found%s", inc.State, before.State, dump(entries))
	}

	sweepAnswering(t, c, nodeAbsent)
	inc, entries = mustIncident(t, st, id), trail(t, st, id)
	if inc.State != before.State || countActions(entries, nodeNotFoundAction) != 2 {
		t.Fatalf("state = %s, want %s with a new first read%s", inc.State, before.State, dump(entries))
	}
	confirmNodeGoneAfter(t, time.Hour)
	if got := sweepAnswering(t, c, nodeAbsent); got != 1 {
		t.Fatalf("%d reads within the minute, want 1", got)
	}
	if inc := mustIncident(t, st, id); inc.State != before.State {
		t.Fatalf("state = %s within the minute, want %s", inc.State, before.State)
	}
	confirmNodeGoneAfter(t, 0)
	sweepAnswering(t, c, nodeAbsent)
	if inc := mustIncident(t, st, id); inc.State != types.StateSuperseded {
		t.Fatalf("state = %s once the minute is over, want %s", inc.State, types.StateSuperseded)
	}
}

// Incidents that wait on an absent node share one read in each sweep, however
// many they are.
func TestVanishedNodeSweepReadsAnAbsentNodeOnceForWaitingIncidents(t *testing.T) {
	for _, tc := range []struct {
		name string
		open func(t *testing.T, c *Controller, st *sqlite.Store, n int)
		// first is the reads of the first sweep, for n incidents.
		first func(n int) int
	}{
		{"cloud work of their own", func(t *testing.T, c *Controller, st *sqlite.Store, n int) {
			for i := range n {
				inc := absentNodeIncident(t, st, fmt.Sprintf("inc-%d", i), types.StateVerifying, "cloud-replace")
				appendRows(t, c, inc, stepRow(&types.AuditEntry{Time: time.Now(), Actor: "system", Action: "replace", Result: auditStepStartResult("platform.replace_node")}))
			}
		}, func(int) int { return 1 }},
		{"replacement still verified", func(t *testing.T, c *Controller, st *sqlite.Store, n int) {
			owner := absentNodeIncident(t, st, "inc-owner", types.StateVerifying, "cloud-replace")
			owner.CloudIdentity = fleetPin("gone")
			if err := st.UpdateIncident(t.Context(), owner); err != nil {
				t.Fatal(err)
			}
			appendRows(t, c, owner, stepRow(&types.AuditEntry{Time: time.Now(), Actor: "system", Action: "replace", Result: auditStepStartResult("platform.replace_node")}))
			for i := range n {
				inc := absentNodeIncident(t, st, fmt.Sprintf("inc-%d", i), types.StateEvaluating, "")
				inc.CloudIdentity = owner.CloudIdentity
				if err := st.UpdateIncident(t.Context(), inc); err != nil {
					t.Fatal(err)
				}
			}
		}, func(int) int { return 1 }},
		// The first sweep records the first read of each.
		{"within the minute", func(t *testing.T, _ *Controller, st *sqlite.Store, n int) {
			for i := range n {
				absentNodeIncident(t, st, fmt.Sprintf("inc-%d", i), types.StateEvaluating, "cloud-replace")
			}
		}, func(n int) int { return 1 + n }},
	} {
		for _, n := range []int{3, 50} {
			t.Run(fmt.Sprintf("%s/%d", tc.name, n), func(t *testing.T) {
				c, st := absentNodeController(t)
				confirmNodeGoneAfter(t, time.Hour)
				tc.open(t, c, st, n)
				if got, want := sweepAnswering(t, c, nodeAbsent), tc.first(n); got != want {
					t.Fatalf("%d reads in the first sweep, want %d", got, want)
				}
				for range 2 {
					if got := sweepAnswering(t, c, nodeAbsent); got != 1 {
						t.Fatalf("%d reads, want 1", got)
					}
				}
				for i := range n {
					if inc := mustIncident(t, st, fmt.Sprintf("inc-%d", i)); inc.State.Halted() || inc.State == types.StateNeedsHuman {
						t.Fatalf("%s is %s, want it waiting", inc.ID, inc.State)
					}
				}
			})
		}
	}
}

// An incident that waits with a kept successor is ended by the reconcile
// pass: past the minute, the sweep still only shares the one read.
func TestVanishedNodeSweepReadsOnceForAKeptSuccessor(t *testing.T) {
	c, st, _, _, id := successorReadyAtReplace(t)
	confirmNodeGoneAfter(t, 0)
	for sweep, want := range []int{2, 1, 1} {
		if got := sweepAnswering(t, c, nodeAbsent); got != want {
			t.Fatalf("%d reads in sweep %d, want %d", got, sweep, want)
		}
	}
	if inc := mustIncident(t, st, id); inc.State != types.StateAwaitingApproval {
		t.Fatalf("state = %s, want the incident waiting%s", inc.State, dump(trail(t, st, id)))
	}
}
