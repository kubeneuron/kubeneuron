// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

type refusedSweepStore struct {
	store.Store
	open []*types.Incident
}

func (s *refusedSweepStore) ListIncidents(_ context.Context, f store.IncidentFilter) ([]*types.Incident, error) {
	if !f.OpenSuccessor {
		return nil, fmt.Errorf("unexpected incident filter %+v", f)
	}
	return s.open, nil
}

// Each abandoned successor has its own node and a workload that prevents removal.
type refusedSweepFleet struct{ *refusingSuccessorPlatform }

func (p *refusedSweepFleet) SuccessorNode(_ context.Context, providerID string) (platform.SuccessorNode, error) {
	return platform.SuccessorNode{Found: true, Name: strings.TrimPrefix(providerID, "aws:///zone/i-")}, nil
}

func (p *refusedSweepFleet) NodeWorkloads(context.Context, string) ([]platform.Workload, error) {
	return []platform.Workload{{Namespace: "ml", Name: "trainer"}}, nil
}

// Visit the same keys in the same order on every pass. Clearing the counters
// on insertion of the 4097th key used to prevent any key reaching three.
func TestNodeKeptAcrossALargeFleet(t *testing.T) {
	paths := []string{manualUncordon, removeTaint, clearTaintRecords, endedInterruption}
	for _, size := range []int{4096, 4097} {
		for _, path := range paths {
			t.Run(fmt.Sprintf("%s/%d", path, size), func(t *testing.T) {
				testRefusalFleet(t, size, []string{path}, 0, false)
			})
		}
		for _, tc := range successorRefusals() {
			t.Run(fmt.Sprintf("successor %s/%d", tc.name, size), func(t *testing.T) {
				testRefusalFleet(t, size, nil, size, !tc.cordon)
			})
			t.Run(fmt.Sprintf("mixed %s/%d", tc.name, size), func(t *testing.T) {
				// End each rotation of the other four paths with one open successor.
				testRefusalFleet(t, size, paths, 1, !tc.cordon)
			})
		}
	}
}

const (
	manualUncordon    = "manual uncordon"
	removeTaint       = "degraded taint removal"
	clearTaintRecords = "manual taint removal records"
	endedInterruption = "ended interruption"
)

func testRefusalFleet(t *testing.T, size int, paths []string, successors int, release bool) {
	ctx := t.Context()
	st := &refusedSweepStore{}
	p := &refusedSweepFleet{&refusingSuccessorPlatform{successorPlatform: newSuccessorPlatform()}}
	if release {
		p.release = refusedAlways
	} else {
		p.cordon = refusedAlways
	}
	n := &recordingNotifier{}
	c := New(st, nil, nil, nil, nil, p, nil, n, slog.New(slog.DiscardHandler))
	want := make(map[string]string, size)
	var refuse []func()
	for i := range size - successors {
		node := fmt.Sprintf("node-%d", i)
		id := "inc-" + node
		want[node] = ""
		switch paths[i%len(paths)] {
		case manualUncordon:
			refuse = append(refuse, func() { c.droppingHoldsFailed(ctx, node, []string{id}, errRefusedRecord) })
		case removeTaint:
			refuse = append(refuse, func() { c.degradedTaintRemovalRefused(ctx, node, errRefusedRecord) })
		case clearTaintRecords:
			refuse = append(refuse, func() { c.clearingDegradedRecordsRefused(ctx, node, errRefusedRecord) })
		case endedInterruption:
			inc := &types.Incident{ID: id}
			refuse = append(refuse, func() { c.endedInterruptionReleaseFailed(ctx, node, inc, errRefusedRelease) })
			want[node] = id
		}
	}
	for i := range successors {
		node := fmt.Sprintf("replacement-%d", i)
		inc := keptIncident(types.StateNeedsHuman, cloud.SuccessorCreated, "aws:///zone/i-"+node, node)
		inc.ID = "inc-" + node
		st.open = append(st.open, inc)
		want[node] = inc.ID
	}

	pass := 0
	runPass := func(expected map[string]string) {
		t.Helper()
		pass++
		for _, fail := range refuse {
			fail()
		}
		c.sweepSuccessors(ctx)
		attempts := pass * successors
		if p.cordons != attempts || (release && p.releases != attempts) {
			t.Fatalf("pass %d: %d cordons, %d releases for %d sweeps", pass, p.cordons, p.releases, attempts)
		}
		checkFleetNotices(t, n, pass, expected)
	}
	for _, expected := range []map[string]string{nil, nil, want, nil, nil} {
		runPass(expected)
	}
	if len(paths) == 1 && paths[0] == removeTaint {
		// Only the node whose taint came off can be reported again.
		c.degradedTaintRemoved("node-0")
		runPass(nil)
		runPass(nil)
		runPass(map[string]string{"node-0": ""})
	}
}

// Consume this pass's notices and the expected incident ID for each node.
func checkFleetNotices(t *testing.T, n *recordingNotifier, pass int, want map[string]string) {
	t.Helper()
	if len(n.events) != len(want) {
		t.Fatalf("pass %d: got %d new notices, want %d", pass, len(n.events), len(want))
	}
	for _, ev := range n.events {
		id, ok := want[ev.Node]
		if !ok || ev.Kind != notify.EventNodeKept || ev.IncidentID != id {
			t.Fatalf("pass %d: duplicate or unexpected notice %+v", pass, ev)
		}
		delete(want, ev.Node)
	}
	n.events = nil
}
