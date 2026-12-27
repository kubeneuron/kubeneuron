// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func checkRefusals(t *testing.T, c *Controller, group string, want map[releaseHold]int) {
	t.Helper()
	got := c.failedReleases.pendingRefusals(group)
	if len(got) != len(want) {
		t.Fatalf("%s: got %d counts, want %v", group, len(got), want)
	}
	for k, n := range want {
		if got[k] == nil || got[k].count != n {
			t.Fatalf("%s: count for %v is %v, want %d", group, k, got[k], n)
		}
	}
}

type failedManualUncordonList struct{ *refusingRecordsPlatform }

func (*failedManualUncordonList) UncordonedByHand(context.Context) ([]platform.CordonedNode, error) {
	return nil, errUnansweredRecord
}

func TestManualUncordonRefusalsFollowUncordonedNodes(t *testing.T) {
	ctx := t.Context()
	p := &refusingRecordsPlatform{drop: errRefusedRecord}
	handUncordonedFixture(t, p)
	c, _, _ := recordRefusalController(t, p, 0)
	c.releaseHoldsUncordonedByHand(ctx)
	const key = droppedHoldsKey
	c.failedReleases.add("gone", key)
	c.platform = &failedManualUncordonList{p}
	c.releaseHoldsUncordonedByHand(ctx)
	checkRefusals(t, c, key, map[releaseHold]int{{"node-a", key}: 1, {"gone", key}: 1})
	c.platform = p
	c.releaseHoldsUncordonedByHand(ctx)
	checkRefusals(t, c, key, map[releaseHold]int{{"node-a", key}: 2})
}

func TestTaintRemovalRefusalsFollowTaintedNodes(t *testing.T) {
	ctx := t.Context()
	c, p, _, _ := removableTaintFixture(t, 0)
	p.removeErr = errRefusedRecord
	c.reconcileDegradedTaints(ctx)
	const key = degradedTaintRemovalKey
	c.failedReleases.add("gone", key)
	p.listErr = errUnansweredRecord
	c.reconcileDegradedTaints(ctx)
	checkRefusals(t, c, key, map[releaseHold]int{{"n1", key}: 1, {"gone", key}: 1})
	p.listErr = nil
	c.reconcileDegradedTaints(ctx)
	checkRefusals(t, c, key, map[releaseHold]int{{"n1", key}: 2})
}

func TestTaintRecordRefusalsNeedACompletePassToForgetAbsentNodes(t *testing.T) {
	ctx := t.Context()
	c, _, p, _, _ := refusingTaintFixture(t, 0)
	const key = degradedRecordsKey
	c.failedReleases.add("gone", key)
	c.failedReleases.add("cleared", key)
	refused := platform.NodeChangeRefused{Node: "n1", Err: errRefusedRecord}
	p.clear = func() ([]string, error) {
		return []string{"cleared"}, errors.Join(refused, errUnansweredRecord)
	}
	c.clearDegradedTaintRecords(ctx)
	checkRefusals(t, c, key, map[releaseHold]int{{"n1", key}: 1, {"gone", key}: 1})

	p.clear = func() ([]string, error) { return nil, errors.Join(refused) }
	c.clearDegradedTaintRecords(ctx)
	checkRefusals(t, c, key, map[releaseHold]int{{"n1", key}: 2})
	p.clear = func() ([]string, error) { return nil, nil }
	c.clearDegradedTaintRecords(ctx)
	checkRefusals(t, c, key, nil)
}

// A refusal that names no node does not say that the call came to every node,
// so the count of a node it left out stays.
func TestARefusalWithoutItsNodeForgetsNoCount(t *testing.T) {
	c, _, p, _, _ := refusingTaintFixture(t, 0)
	const key = degradedRecordsKey
	c.failedReleases.add("not-reached", key)
	p.clear = func() ([]string, error) {
		return nil, errors.Join(platform.NodeChangeRefused{Err: errRefusedRecord})
	}
	c.clearDegradedTaintRecords(t.Context())
	checkRefusals(t, c, key, map[releaseHold]int{{"", key}: 1, {"not-reached", key}: 1})
}

func TestNewRefusalSurvivesAnOlderListing(t *testing.T) {
	c, _, p, _, _ := refusingTaintFixture(t, 0)
	const key = degradedRecordsKey
	c.failedReleases.add("n1", key)
	p.clear = func() ([]string, error) {
		// A new series with the same count must survive the old snapshot.
		c.failedReleases.reset("n1", key)
		c.failedReleases.add("n1", key)
		return nil, nil
	}
	c.clearDegradedTaintRecords(t.Context())
	checkRefusals(t, c, key, map[releaseHold]int{{"n1", key}: 1})
}

// refuseDuringListing returns a hook for a listing during which two refusals
// arrive: one restarts the count of a key that already had one, the other
// counts a new key. The listing names neither, and check wants both counts.
func refuseDuringListing(t *testing.T, c *Controller, group string, counted, added releaseHold) (listing, check func()) {
	t.Helper()
	c.failedReleases.add(counted.node, counted.owner)
	c.failedReleases.add("gone", group)
	listed := false
	listing = func() {
		listed = true
		c.failedReleases.reset(counted.node, counted.owner)
		c.failedReleases.add(counted.node, counted.owner)
		c.failedReleases.add(added.node, added.owner)
	}
	check = func() {
		t.Helper()
		if !listed {
			t.Fatal("the pass did not list anything")
		}
		checkRefusals(t, c, group, map[releaseHold]int{counted: 1, added: 1})
	}
	return listing, check
}

type listingHoldsPlatform struct {
	*refusingRecordsPlatform
	listing func()
}

func (p *listingHoldsPlatform) UncordonedByHand(context.Context) ([]platform.CordonedNode, error) {
	p.listing()
	return nil, nil
}

func TestNewManualUncordonRefusalSurvivesAnOlderListing(t *testing.T) {
	p := &listingHoldsPlatform{refusingRecordsPlatform: &refusingRecordsPlatform{}}
	c, _, _ := recordRefusalController(t, p, 0)
	const key = droppedHoldsKey
	var check func()
	p.listing, check = refuseDuringListing(t, c, key, releaseHold{"node-a", key}, releaseHold{"node-b", key})
	c.releaseHoldsUncordonedByHand(t.Context())
	check()
}

type listingTaintPlatform struct {
	*refusingTaintPlatform
	listing func()
}

func (p *listingTaintPlatform) DegradedTaintedNodes(context.Context) ([]string, error) {
	p.listing()
	return nil, nil
}

func TestNewTaintRemovalRefusalSurvivesAnOlderListing(t *testing.T) {
	c, _, taints, _, _ := refusingTaintFixture(t, 0)
	p := &listingTaintPlatform{refusingTaintPlatform: taints}
	c.platform = p
	const key = degradedTaintRemovalKey
	var check func()
	p.listing, check = refuseDuringListing(t, c, key, releaseHold{"n1", key}, releaseHold{"n2", key})
	c.reconcileTaintSnapshot(t.Context(), nil)
	check()
}

type listingIncidentStore struct {
	store.Store
	listing func()
}

func (s *listingIncidentStore) ListIncidents(context.Context, store.IncidentFilter) ([]*types.Incident, error) {
	s.listing()
	return nil, nil
}

func TestNewSuccessorRefusalSurvivesAnOlderListing(t *testing.T) {
	st := &listingIncidentStore{}
	c := New(st, nil, nil, nil, nil, newSuccessorPlatform(), nil, nil, slog.New(slog.DiscardHandler))
	const key = successorSweepRefusals
	var check func()
	st.listing, check = refuseDuringListing(t, c, key, releaseHold{"inc-a", key}, releaseHold{"inc-b", key})
	c.sweepSuccessors(t.Context())
	check()
}

func TestNewInterruptionRefusalSurvivesAnOlderListing(t *testing.T) {
	c, real, id, _, _ := endedInterruptionFixture(t, func(int) error { return nil })
	st := &listingIncidentStore{Store: real}
	c.store = st
	const key = endedInterruptionRefusals
	var check func()
	st.listing, check = refuseDuringListing(t, c, key, releaseHold{"n1", key + id}, releaseHold{"n2", key + "inc-b"})
	c.pollInterruptions(t.Context())
	check()
}

type failedRefusalList struct{ store.Store }

func (*failedRefusalList) ListIncidents(context.Context, store.IncidentFilter) ([]*types.Incident, error) {
	return nil, errUnansweredRecord
}

func TestSuccessorRefusalsKeepTheInFlightIncident(t *testing.T) {
	ctx := t.Context()
	st := &refusedSweepStore{open: []*types.Incident{{ID: "busy"}}}
	c := New(&failedRefusalList{st}, nil, nil, nil, nil, newSuccessorPlatform(), nil, nil, slog.New(slog.DiscardHandler))
	const key = successorSweepRefusals
	c.failedReleases.add("busy", key)
	c.failedReleases.add("gone", key)
	c.setInFlight("busy", true)
	c.sweepSuccessors(ctx)
	checkRefusals(t, c, key, map[releaseHold]int{{"busy", key}: 1, {"gone", key}: 1})
	c.store = st
	c.sweepSuccessors(ctx)
	checkRefusals(t, c, key, map[releaseHold]int{{"busy", key}: 1})
	st.open = nil
	c.sweepSuccessors(ctx)
	checkRefusals(t, c, key, nil)
}

func TestInterruptionRefusalsFollowTheIncidentAndNode(t *testing.T) {
	ctx := t.Context()
	c, st, id, _, _ := endedInterruptionFixture(t, func(int) error { return errRefusedNodeChange })
	c.pollInterruptions(ctx)
	const key = endedInterruptionRefusals
	c.failedReleases.add("n1", key+"gone")
	c.failedReleases.add("other-node", key+id)
	c.store = &failedRefusalList{st}
	c.pollInterruptions(ctx)
	checkRefusals(t, c, key, map[releaseHold]int{
		{"n1", key + id}: 1, {"n1", key + "gone"}: 1, {"other-node", key + id}: 1,
	})
	c.store = st
	c.pollInterruptions(ctx)
	checkRefusals(t, c, key, map[releaseHold]int{{"n1", key + id}: 2})
}

type staleRecordSnapshot struct {
	*refusingTaintPlatform
	stale  []string
	pinned bool
}

func (p *staleRecordSnapshot) SnapshotStaleDegradedRecords(context.Context) ([]string, bool) {
	return p.stale, p.pinned
}

func TestPartialTaintRecordSweepPrunesOnlyWithCompleteSnapshot(t *testing.T) {
	c, _, p, _, _ := refusingTaintFixture(t, 0)
	const key = degradedRecordsKey
	s := &staleRecordSnapshot{refusingTaintPlatform: p, stale: []string{"n1", "not-yet-reached"}}
	c.platform = s
	c.failedReleases.add("gone", key)
	c.failedReleases.add("not-yet-reached", key)
	p.clear = func() ([]string, error) {
		return nil, errors.Join(platform.NodeChangeRefused{Node: "n1", Err: errRefusedRecord}, errUnansweredRecord)
	}
	c.clearDegradedTaintRecords(t.Context())
	checkRefusals(t, c, key, map[releaseHold]int{{"gone", key}: 1, {"not-yet-reached", key}: 1, {"n1", key}: 1})
	s.pinned = true
	c.clearDegradedTaintRecords(t.Context())
	checkRefusals(t, c, key, map[releaseHold]int{{"not-yet-reached", key}: 1, {"n1", key}: 2})
}
