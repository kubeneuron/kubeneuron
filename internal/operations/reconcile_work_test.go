// SPDX-License-Identifier: Apache-2.0

package operations

import (
	"context"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

type workPages struct {
	store.OperationalStore
	filters []types.OperationalResourceFilter
}

func (s *workPages) ListOperationalResources(ctx context.Context, f types.OperationalResourceFilter) ([]*types.OperationalResource, error) {
	s.filters = append(s.filters, f)
	return s.OperationalStore.ListOperationalResources(ctx, f)
}

func TestReconcileWorkFilters(t *testing.T) {
	m, st, _ := newOperationManager(t)
	defer func() { _ = st.Close() }()
	s := &workPages{OperationalStore: st}
	m.resources = s
	ctx := t.Context()
	if err := m.ReconcileHealthChecks(ctx); err != nil {
		t.Fatal(err)
	}
	if err := m.ReconcileAutonomy(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ListAutonomyPlans(ctx, 500); err != nil {
		t.Fatal(err)
	}
	if len(s.filters) != 4 {
		t.Fatalf("filters: %+v", s.filters)
	}
	for i, state := range []string{"queued", "timed_out", "", ""} {
		f := s.filters[i]
		if f.State != state || f.ReconcileWork != (i < 3) || f.Limit != 500 || !f.IncludeExpired {
			t.Fatalf("list %d: %+v", i, f)
		}
	}
}

func TestWorkCursorMixedSeconds(t *testing.T) {
	var c workCursor
	at := time.Unix(100, 0)
	if !c.advance(at.Add(time.Millisecond), "z") || !c.advance(at, "a") || c.advance(at.Add(time.Millisecond), "z") || c.advance(at.Add(-time.Second), "b") || !c.advance(at.Add(time.Second), "c") {
		t.Fatal("a fraction can precede a whole second, but a page cannot repeat or go back a second")
	}
}
