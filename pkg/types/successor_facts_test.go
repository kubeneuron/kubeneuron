// SPDX-License-Identifier: Apache-2.0

package types

import (
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

func TestSuccessorLineSaysWhenNoNodeCame(t *testing.T) {
	requested := cloud.Successor{Operation: "op-1", Pool: "gpu", Phase: cloud.SuccessorRequested}
	created := cloud.Successor{Operation: "op-1", Pool: "gpu", Phase: cloud.SuccessorCreated}
	for name, tc := range map[string]struct {
		rec  SuccessorRecord
		want string
	}{
		"refused by the cloud": {SuccessorRecord{Successor: requested, Outcome: SuccessorCapacityDenied},
			"none, the cloud refused a new node in pool gpu (capacity-denied, operation op-1)"},
		"withdrawn": {SuccessorRecord{Successor: requested, Outcome: SuccessorNotCreated},
			"none, the request was withdrawn before a node existed (not-created, operation op-1)"},
		"still requested": {SuccessorRecord{Successor: requested},
			"(not registered yet) in pool gpu, phase requested, open (operation op-1)"},
		"handed over before a node registered": {SuccessorRecord{Successor: requested, Outcome: SuccessorHandedOver},
			"(not registered yet) in pool gpu, phase requested, needs-operator (operation op-1)"},
		"registered": {SuccessorRecord{Successor: created, Node: "gpu-new", Outcome: SuccessorReleased},
			"gpu-new in pool gpu, phase created, released (operation op-1)"},
	} {
		facts := tc.rec.Facts(time.Now(), nil)
		if len(facts) == 0 || facts[0].Label != "successor" || facts[0].Text != tc.want {
			t.Errorf("%s: got %+v, want successor %q", name, facts, tc.want)
		}
	}
}

func TestSuccessorCloneKeepsItsOwnDeleteTimes(t *testing.T) {
	first := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	intent, sent := first, first
	rec := &SuccessorRecord{DeleteIntentAt: &intent, DeleteSentAt: &sent}
	c := rec.Clone()
	intent, sent = intent.Add(time.Hour), sent.Add(time.Hour)
	if c.DeleteIntentAt == nil || !c.DeleteIntentAt.Equal(first) || c.DeleteSentAt == nil || !c.DeleteSentAt.Equal(first) {
		t.Fatalf("clone's delete times = %v, %v after a change to the original, want %v", c.DeleteIntentAt, c.DeleteSentAt, first)
	}
}

func TestSuccessorCloneKeepsItsOwnCleanupClock(t *testing.T) {
	first := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	since := first
	rec := &SuccessorRecord{CleanupFailedAt: &since}
	c := rec.Clone()
	since = since.Add(time.Hour)
	if c.CleanupFailedAt == nil || !c.CleanupFailedAt.Equal(first) {
		t.Fatalf("clone's cleanup clock = %v after a change to the original, want %v", c.CleanupFailedAt, first)
	}
}

// Where the write of the pool's size stands is a line of its own, and an
// operation with nothing to write has none.
func TestSuccessorPoolSizeLine(t *testing.T) {
	for name, tc := range map[string]struct {
		size *PoolSizeRecord
		want string
	}{
		"nothing to write": {nil, ""},
		"to check":         {&PoolSizeRecord{State: PoolSizePending}, "to be checked with GKE, and recorded there if needed"},
		"refused once":     {&PoolSizeRecord{State: PoolSizePending, Refusals: 1}, "being recorded with GKE"},
		"sent":             {&PoolSizeRecord{State: PoolSizeSending, Size: "4 nodes per zone"}, "being recorded with GKE"},
		"recorded":         {&PoolSizeRecord{State: PoolSizeSet, Size: "4 nodes per zone"}, "recorded with GKE: 4 nodes per zone"},
		"it was":           {&PoolSizeRecord{State: PoolSizeUnchanged, Size: "4 nodes per zone"}, ""},
		"autoscaled":       {&PoolSizeRecord{State: PoolSizeAutoscaled}, "not recorded: the pool is under the cluster autoscaler, which owns its size"},
		"not recorded":     {&PoolSizeRecord{State: PoolSizeNotSet, Reason: "the zones changed"}, "not recorded with GKE: the zones changed"},
		"not confirmed":    {&PoolSizeRecord{State: PoolSizeNotSet, Unconfirmed: true, Reason: "KubeNeuron sent it"}, "could not be confirmed with GKE: KubeNeuron sent it"},
	} {
		rec := SuccessorRecord{Successor: cloud.Successor{Operation: "op-1", Pool: "gpu"}, Outcome: SuccessorReplaced, PoolSize: tc.size}
		got := ""
		for _, fact := range rec.Facts(time.Now(), nil) {
			if fact.Label == "pool size" {
				got = fact.Text
			}
		}
		if got != tc.want {
			t.Errorf("%s: pool size %q, want %q", name, got, tc.want)
		}
	}
}

// A clone shares nothing with the record it came from.
func TestPoolSizeRecordClone(t *testing.T) {
	at := time.Now()
	rec := SuccessorRecord{PoolSize: &PoolSizeRecord{State: PoolSizeSending, SentAt: &at, EndedAt: &at}}
	clone := rec.Clone()
	clone.PoolSize.State = PoolSizeSet
	*clone.PoolSize.SentAt, *clone.PoolSize.EndedAt = time.Time{}, time.Time{}
	if rec.PoolSize.State != PoolSizeSending || at.IsZero() {
		t.Fatalf("the clone changed the record: %+v", rec.PoolSize)
	}
}

// Notices of earlier operations are work left, and a clone shares none of them.
func TestEarlierNoticesFollowUpAndClone(t *testing.T) {
	rec := SuccessorRecord{Outcome: SuccessorReplaced, EarlierNotices: []EarlierNotice{{Operation: "op-0", Pool: "gpu", Notice: "text"}}}
	if !rec.FollowUp() {
		t.Fatal("a waiting earlier notice is no work left")
	}
	clone := rec.Clone()
	clone.EarlierNotices[0].Notice = "changed"
	if rec.EarlierNotices[0].Notice != "text" {
		t.Fatalf("the clone changed the record: %+v", rec.EarlierNotices)
	}
	if rec.EarlierNotices = nil; rec.FollowUp() {
		t.Fatal("work left without a notice or a pool size")
	}
}
