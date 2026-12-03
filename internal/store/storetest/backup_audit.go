// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// BackupAudit checks the audit of backup downloads: each download is kept as
// a chain of its own, and retention deletes it by age like other
// operational audit. open returns an empty store.
func BackupAudit(t *testing.T, open func(t *testing.T) *sqlcore.Core) {
	ctx := context.Background()
	c := open(t)
	download := func(id string, at time.Time) {
		t.Helper()
		if err := c.AppendOperationalAudit(ctx, &types.OperationalAuditEvent{
			Kind: types.ResourceWorkflowStoreBackup, ResourceID: id, Time: at,
			Actor: "operator-api-token", Action: "download", Params: map[string]string{"method": "static-token"},
		}); err != nil {
			t.Fatal(err)
		}
	}
	kept := func(id string) bool {
		t.Helper()
		events, err := c.ListOperationalAudit(ctx, types.ResourceWorkflowStoreBackup, id, 10)
		if err != nil {
			t.Fatal(err)
		}
		return len(events) == 1 && events[0].Actor == "operator-api-token" && events[0].Action == "download"
	}
	now := time.Now().UTC()
	download("backup-old", now.Add(-48*time.Hour))
	download("backup-new", now)
	if !kept("backup-old") || !kept("backup-new") {
		t.Fatal("a download was not recorded")
	}
	if _, err := c.Prune(ctx, 24*time.Hour, 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	if kept("backup-old") {
		t.Fatal("retention kept a download older than its period")
	}
	if !kept("backup-new") {
		t.Fatal("retention deleted a download within its period")
	}
}
