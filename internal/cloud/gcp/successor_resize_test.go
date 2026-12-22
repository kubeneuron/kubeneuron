// SPDX-License-Identifier: Apache-2.0

package gcp

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// The member list and the size may still be unchanged when another resize
// has started. A new provider with the same saved plan must check again.
func TestAddFirstResizeBeforeOldDelete(t *testing.T) {
	pool := poolLink(testPool)
	other := strings.Replace(pool, "/clusters/"+testCluster+"/", "/clusters/other/", 1)
	for name, tc := range map[string]struct {
		status, target string
		send           bool
	}{
		"same pool":       {"RUNNING", pool, false},
		"pending":         {"PENDING", pool, false},
		"aborting":        {"ABORTING", pool, false},
		"unknown status":  {"", pool, false},
		"unknown target":  {"RUNNING", "", false},
		"cluster only":    {"RUNNING", strings.Split(pool, "/nodePools/")[0], false},
		"missing cluster": {"RUNNING", strings.Split(pool, "/clusters/")[0] + "/clusters/", false},
		"missing pool":    {"RUNNING", strings.Split(pool, "/nodePools/")[0] + "/nodePools/", false},
		"other pool":      {"RUNNING", poolLink(testPool + "-other"), true},
		"other cluster":   {"RUNNING", other, true},
		"finished":        {"DONE", pool, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeGKE(3)
			p := testProvider(f)
			s := created(t, p)
			f.calls = nil
			f.addOp(opSetSize, tc.status, tc.target)
			for _, provider := range []*Provider{p, testProvider(f)} {
				err := provider.ReplaceWithSuccessor(t.Context(), s)
				if tc.send {
					if err != nil || !slices.Equal(f.calls, []string{"delete " + testZone + " " + testName(testZone, 1)}) || f.groups[0].target != 3 {
						t.Fatalf("delete = %v, calls %q, target %d", err, f.calls, f.groups[0].target)
					}
					continue
				}
				checkResizeRefusal(t, f, err)
			}
		})
	}
}

func checkResizeRefusal(t *testing.T, f *fakeGKE, err error) {
	t.Helper()
	if !errors.Is(err, cloud.ErrNeedsOperator) || !errors.Is(err, addfirst.ErrDeleteUnsent) || len(f.calls) != 0 || f.groups[0].target != 4 {
		t.Fatalf("replace = %v, calls %q, target %d, want no delete and handover", err, f.calls, f.groups[0].target)
	}
}

func TestAddFirstResizeListUnavailableBeforeOldDelete(t *testing.T) {
	f := newFakeGKE(3)
	s := created(t, testProvider(f))
	f.calls = nil
	f.opsErr = errors.New("simulated upstream detail")
	for range 2 {
		err := testProvider(f).ReplaceWithSuccessor(t.Context(), s)
		checkResizeRefusal(t, f, err)
		if !errors.Is(err, f.opsErr) || strings.Contains(err.Error(), f.opsErr.Error()) {
			t.Fatalf("list failure = %v", err)
		}
	}
	// An observation of an earlier removal needs no new delete.
	f.leave(testName(testZone, 1))
	var got addfirst.Finding
	err := testProvider(f).ReplaceWithSuccessorIntents(t.Context(), s, addfirst.Intents{Found: func(f addfirst.Finding) { got = f }})
	if err != nil || got != addfirst.InstanceGroupUnlisted || len(f.calls) != 0 {
		t.Fatalf("found %v, err %v, calls %q", got, err, f.calls)
	}
}
