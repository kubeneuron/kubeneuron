// SPDX-License-Identifier: Apache-2.0

package sqlite

import (
	"context"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func openLeaseTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func enqueueLeaseTestAction(t *testing.T, s *Store, id string) {
	t.Helper()
	if err := s.EnqueueAction(context.Background(), "node-a", types.Action{IncidentID: "incident-a",
		ID: id, Type: types.ActionGPUReset,
	}); err != nil {
		t.Fatalf("EnqueueAction(%q): %v", id, err)
	}
}

func TestActionLeaseConformance(t *testing.T) {
	open := func(t *testing.T) *sqlcore.Core { return openLeaseTestStore(t).Core }
	storetest.ActionLeases(t, open)
	storetest.AcceleratorReports(t, open)
	storetest.EventOutbox(t, open)
}
