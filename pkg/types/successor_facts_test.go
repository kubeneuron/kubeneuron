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
