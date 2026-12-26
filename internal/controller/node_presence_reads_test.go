// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"testing"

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

	if got, want := sweep(), map[string]int{"node-a": 1, "node-b": 4}; !maps.Equal(got, want) {
		t.Fatalf("reads = %v, want %v", got, want)
	}
	want := map[types.IncidentState]int{types.StateEvaluating: 2, types.StateNeedsHuman: 2, types.StateResolved: 4}
	if got := states(); !maps.Equal(got, want) {
		t.Fatalf("states = %v, want only the incidents of node-b closed: %v", got, want)
	}
	down = false
	if got, want := sweep(), map[string]int{"node-a": 4}; !maps.Equal(got, want) {
		t.Fatalf("reads once the API answers = %v, want %v", got, want)
	}
	if got := states()[types.StateResolved]; got != 8 {
		t.Fatalf("%d incidents closed once the API answers, want 8", got)
	}
}

// An incident ends only on its own read: a node registered again in the middle
// of a sweep keeps the incidents the sweep has not reached.
func TestVanishedNodeSweepReadsAnAbsentNodeForEachIncident(t *testing.T) {
	sweep, states := presenceSweep(t, func(_ string, read int) (bool, error) { return read > 1, nil }, 4, "node-a")
	if got, want := sweep(), map[string]int{"node-a": 2}; !maps.Equal(got, want) {
		t.Fatalf("reads = %v, want %v", got, want)
	}
	if got := states()[types.StateResolved]; got != 1 {
		t.Fatalf("%d incidents closed, want 1", got)
	}
}
