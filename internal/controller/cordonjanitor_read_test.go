// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

func failedReleaseGET(node string) error {
	return fmt.Errorf("releasing a hold: %w", &platform.CordonReadError{
		Node: node, Release: true, Err: errors.New("private read diagnostic"),
	})
}

func TestJanitorReadsAfterSuccessorHandover(t *testing.T) {
	get := failedReleaseGET("n9")
	for _, tc := range []struct {
		name       string
		attempts   []error
		otherOwner bool
		noticeAt   int
	}{
		{"three reads and more", []error{get, get, get, get, errRefusedNodeChange}, false, 3},
		{"interleaved refusal and unanswered write", []error{get, errRefusedNodeChange, errUnansweredRelease, get}, false, 3},
		{"release succeeds", []error{get, get, nil}, false, 0},
		{"another owner remains", []error{get, get, nil}, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			c, p, n, _ := refusedSuccessorFixture(t, successorRefusal{releaseErr: cloud.ErrNeedsOperator}, func(i int) error {
				return tc.attempts[i-1]
			})
			c.sweepSuccessors(ctx)
			owner := successorReleaseOwner("inc-7")
			if p.releases != 1 || !slices.Contains(p.cordoned["n9"], owner) {
				t.Fatalf("release attempts %d, holds %v", p.releases, p.cordoned)
			}
			if tc.otherOwner {
				if err := p.CordonForOwner(ctx, "n9", "other", "another incident"); err != nil {
					t.Fatal(err)
				}
			}
			// The attempt at hand-over already counts. The janitor retries it.
			for i := 1; i < len(tc.attempts); i++ {
				c.reconcileSuccessorRelease(ctx, nil, platform.CordonedNode{Name: "n9"}, owner, "inc-7")
				got := nodeKept(n)
				if tc.noticeAt == 0 || i+1 < tc.noticeAt {
					if len(got) != 0 {
						t.Fatalf("pass %d, unexpected notices %+v", i+1, got)
					}
				} else if len(got) != 1 || got[0].Node != "n9" || got[0].IncidentID != "inc-7" ||
					!strings.Contains(got[0].Message, "could not confirm the release of its hold on node n9") || strings.Contains(got[0].Message, "private read diagnostic") {
					t.Fatalf("pass %d, want one release notice, got %+v", i+1, got)
				}
			}
			if holds := p.cordoned["n9"]; p.releases != len(tc.attempts) ||
				slices.Contains(holds, owner) != (tc.noticeAt != 0) || slices.Contains(holds, "other") != tc.otherOwner {
				t.Fatalf("release attempts %d, remaining holds %v", p.releases, holds)
			}
		})
	}
}

func TestJanitorReadOfResolvedNode(t *testing.T) {
	c, st, inc, n, logs := resolvedCordonFixture(t, func(i int) (bool, int, error) {
		switch i {
		case 3:
			return false, 1, nil // Our hold was removed. A different owner remains.
		case 5:
			return refusedEveryTime(i)
		default:
			return false, 0, failedReleaseGET("node-a")
		}
	})
	for i := 1; i <= 9; i++ {
		c.reconcileCordonedNodes(t.Context())
		notices, trail := nodeKept(n), uncordonFailedEntries(t, st, inc.ID)
		if i < 6 {
			if len(notices) != 0 || len(trail) != 0 {
				t.Fatalf("pass %d, notices %+v, trail %+v", i, notices, trail)
			}
			continue
		}
		if len(notices) != 1 || len(trail) != 1 {
			t.Fatalf("pass %d, want one notice and one audit entry, got %d and %d", i, len(notices), len(trail))
		}
		for _, text := range []string{notices[0].Message, trail[0].Result} {
			if !strings.Contains(text, "could not confirm the release of its hold on node node-a") || !strings.Contains(text, "can still be cordoned") || strings.Contains(text, "private read diagnostic") {
				t.Fatalf("unexpected read report %q", text)
			}
		}
	}
	if !strings.Contains(logs.String(), "private read diagnostic") {
		t.Fatal("read failure missing from controller log")
	}
}
