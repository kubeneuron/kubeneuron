// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// OperationalExpiry checks how a list of operational resources judges expiry:
// without IncludeExpired it leaves out a resource from its expiry on, by the
// filter's Now when it is set and by the wall clock when it is not; with
// IncludeExpired it lists the resource at every instant. A resource without
// an expiry is always listed. open returns an empty store.
func OperationalExpiry(t *testing.T, open func(t *testing.T) *sqlcore.Core) {
	ctx := context.Background()
	kind := types.ResourceCandidateConfiguration
	create := func(t *testing.T, c *sqlcore.Core, id string, expires *time.Time) {
		t.Helper()
		if err := c.CreateOperationalResource(ctx, &types.OperationalResource{
			Kind: kind, ID: id, State: "uploaded", Actor: "alice", Payload: []byte(`{}`), ExpiresAt: expires,
		}); err != nil {
			t.Fatal(err)
		}
	}
	list := func(t *testing.T, c *sqlcore.Core, filter types.OperationalResourceFilter) []string {
		t.Helper()
		filter.Kind = kind
		resources, err := c.ListOperationalResources(ctx, filter)
		if err != nil {
			t.Fatal(err)
		}
		ids := make([]string, 0, len(resources))
		for _, resource := range resources {
			ids = append(ids, resource.ID)
		}
		return ids
	}
	both := []string{"expiring", "lasting"}

	// The expiry is years from the wall clock either way, so that only Now
	// can decide.
	for _, expiry := range []time.Time{
		time.Date(2021, time.March, 1, 12, 0, 0, 0, time.UTC),
		time.Date(2061, time.March, 1, 12, 0, 0, 0, time.UTC),
	} {
		t.Run("by Now, an expiry in "+expiry.Format("2006"), func(t *testing.T) {
			c := open(t)
			create(t, c, "expiring", &expiry)
			create(t, c, "lasting", nil)
			for _, step := range []struct {
				name string
				now  time.Time
				want []string
			}{
				{"just before its expiry", expiry.Add(-time.Nanosecond), both},
				{"at its expiry", expiry, []string{"lasting"}},
				{"after its expiry", expiry.Add(time.Nanosecond), []string{"lasting"}},
			} {
				if got := list(t, c, types.OperationalResourceFilter{Now: step.now}); !slices.Equal(got, step.want) {
					t.Errorf("%s: listed %v, want %v", step.name, got, step.want)
				}
				if got := list(t, c, types.OperationalResourceFilter{Now: step.now, IncludeExpired: true}); !slices.Equal(got, both) {
					t.Errorf("%s, with IncludeExpired: listed %v, want %v", step.name, got, both)
				}
			}
		})
	}

	t.Run("by the wall clock without Now", func(t *testing.T) {
		c := open(t)
		past, future := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
		create(t, c, "expired", &past)
		create(t, c, "unexpired", &future)
		if got := list(t, c, types.OperationalResourceFilter{}); !slices.Equal(got, []string{"unexpired"}) {
			t.Errorf("listed %v, want [unexpired]", got)
		}
		if got := list(t, c, types.OperationalResourceFilter{IncludeExpired: true}); !slices.Equal(got, []string{"expired", "unexpired"}) {
			t.Errorf("with IncludeExpired: listed %v, want [expired unexpired]", got)
		}
	})
}
