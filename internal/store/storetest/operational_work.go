// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// OperationalWork exercises the same cursors on both backends. The first
// page ends on a legacy timestamp, followed by an exact multiple of a page.
func OperationalWork(t *testing.T, c *sqlcore.Core) {
	ctx := t.Context()
	prefix := strings.Repeat("a", 128)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	id := func(i int) string { return fmt.Sprintf("%s%04d", prefix, i) }
	if err := c.WithOperationalTx(ctx, func(tx store.OperationalTx) error {
		add := func(kind types.OperationalResourceKind, key, state string, at time.Time) error {
			return tx.CreateOperationalResource(ctx, &types.OperationalResource{Kind: kind, ID: key, State: state, CreatedAt: at, Payload: []byte("{}")})
		}
		for i := 0; i < 1002; i++ {
			state := "Paused"
			if i == 0 {
				state = "Expired"
			} else if i == 1001 {
				state = "RolledBack"
			} else if i > 500 {
				state = "Draft"
			}
			if err := add(types.ResourceAutonomyPlan, id(i), state, now.Add(time.Duration(i/501)*time.Second)); err != nil {
				return err
			}
			if i >= 1 && i <= 501 {
				if err := add(types.ResourceHealthCheckRun, id(i), "queued", now); err != nil {
					return err
				}
			}
		}
		for _, key := range []string{"missing", "settled", "pending", "older"} {
			if err := add(types.ResourceHealthCheckRun, key, "timed_out", now); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SQL.ExecContext(ctx, "UPDATE operational_resources SET created_at='2026-01-01T00:00:00Z' WHERE kind='gpu-autonomy-plan' AND id LIKE '%0500'"); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"settled", "pending", "healthcheck/older"} {
		if err := c.EnqueueAction(ctx, key, types.Action{ID: key}); err != nil {
			t.Fatal(err)
		}
	}
	if ok, err := c.CancelUnheldAction(ctx, "settled"); err != nil || !ok {
		t.Fatalf("settle %v %v", ok, err)
	}
	// The lease precedes the timeout. A timed-out run cannot be claimed.
	if _, err := c.SQL.ExecContext(ctx, "UPDATE actions SET state='leased' WHERE id='healthcheck/older'"); err != nil {
		t.Fatal(err)
	}
	pages := func(kind types.OperationalResourceKind, state string, reconcile bool, want ...int) []string {
		t.Helper()
		filter := types.OperationalResourceFilter{Kind: kind, State: state, Limit: 500, IncludeExpired: true, ReconcileWork: reconcile}
		var keys []string
		for i, n := range want {
			rows, err := c.ListOperationalResources(ctx, filter)
			if err != nil || len(rows) != n {
				t.Fatalf("%s %s page %d: %d, %v, want %d", kind, state, i, len(rows), err, n)
			}
			for _, r := range rows {
				keys = append(keys, r.ID)
				filter.AfterCreatedAt, filter.AfterID = r.CreatedAt, r.ID
			}
		}
		return keys
	}
	for i, key := range pages(types.ResourceAutonomyPlan, "", true, 500, 500, 0) {
		if key != id(i+1) {
			t.Fatalf("plan %d = %s", i, key)
		}
	}
	pages(types.ResourceAutonomyPlan, "", false, 500, 500, 2)
	for i, key := range pages(types.ResourceHealthCheckRun, "queued", true, 500, 1) {
		if key != id(i+1) {
			t.Fatalf("queued %d = %s", i, key)
		}
	}
	if got := pages(types.ResourceHealthCheckRun, "timed_out", true, 2); strings.Join(got, " ") != "older pending" {
		t.Fatalf("outstanding %v", got)
	}
	pages(types.ResourceHealthCheckRun, "timed_out", false, 4)
}
