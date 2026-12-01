// SPDX-License-Identifier: Apache-2.0

package operations

import (
	"context"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
)

// A list leaves out a candidate from its expiry on by the manager's clock,
// which also refuses an expired candidate as the input of a preview, and not
// by the wall clock: the manager's clock here is years from the wall clock
// either way. With IncludeExpired the candidate is listed at every instant.
func TestACandidateListsUntilItsExpiryByTheManagersClock(t *testing.T) {
	ctx := context.Background()
	for _, start := range []time.Time{
		time.Date(2021, time.March, 1, 12, 0, 0, 0, time.UTC),
		time.Date(2061, time.March, 1, 12, 0, 0, 0, time.UTC),
	} {
		t.Run(start.Format(time.DateOnly), func(t *testing.T) {
			st, err := sqlite.Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			now := start
			mgr := New(Options{Resources: st, Workflow: st, Now: func() time.Time { return now }})
			candidate := uploadPreviewCandidate(t, mgr, "expiring",
				previewProfileHeader+previewProfileYAML("nvidia-a100", "a100", liveProfileDigest, "550.54.15", "profile-uid", 1))
			for _, step := range []struct {
				name string
				at   time.Time
				want int
			}{
				{"just before its expiry", candidate.ExpiresAt.Add(-time.Nanosecond), 1},
				{"at its expiry", candidate.ExpiresAt, 0},
				{"after its expiry", candidate.ExpiresAt.Add(time.Nanosecond), 0},
			} {
				now = step.at
				listed, err := mgr.ListCandidates(ctx, OperationalListOptions{})
				if err != nil {
					t.Fatal(err)
				}
				if len(listed) != step.want {
					t.Errorf("%s: listed %d candidates, want %d", step.name, len(listed), step.want)
				}
				all, err := mgr.ListCandidates(ctx, OperationalListOptions{IncludeExpired: true})
				if err != nil {
					t.Fatal(err)
				}
				if len(all) != 1 || all[0].ID != candidate.ID {
					t.Errorf("%s, with IncludeExpired: listed %d candidates, want the one uploaded", step.name, len(all))
				}
			}
		})
	}
}
