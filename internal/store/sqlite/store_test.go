// SPDX-License-Identifier: Apache-2.0

package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"io/fs"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func testIncident(id string, opened time.Time) *types.Incident {
	return &types.Incident{
		ID:             id,
		Target:         types.Target{Node: "node-a", GPUUUID: "GPU-1"},
		Class:          types.ClassECCDBE,
		State:          types.StateOpen,
		SignalSeen:     1,
		OpenedAt:       opened,
		UpdatedAt:      opened,
		StateChangedAt: opened,
	}
}

func TestWithTxCommitsAtomically(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	now := time.Now()

	inc := testIncident("inc-1", now)
	err = s.WithTx(ctx, func(tx store.Tx) error {
		if err := tx.CreateIncident(ctx, inc); err != nil {
			return err
		}
		return tx.AppendAudit(ctx, &types.AuditEntry{
			IncidentID: inc.ID, Time: now,
			FromState: inc.State, ToState: inc.State,
			Actor: "system", Action: "open",
		})
	})
	if err != nil {
		t.Fatalf("WithTx: %v", err)
	}
	if _, err := s.GetIncident(ctx, "inc-1"); err != nil {
		t.Fatalf("incident not visible after commit: %v", err)
	}
	trail, err := s.AuditTrail(ctx, "inc-1")
	if err != nil || len(trail) != 1 {
		t.Fatalf("audit trail after commit: %v entries, err %v", len(trail), err)
	}
}

func TestWithTxRollsBackEverything(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()

	boom := errors.New("boom")
	err = s.WithTx(ctx, func(tx store.Tx) error {
		if err := tx.CreateIncident(ctx, testIncident("inc-rb", time.Now())); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("WithTx error = %v, want %v", err, boom)
	}
	if _, err := s.GetIncident(ctx, "inc-rb"); err != store.ErrNotFound {
		t.Fatalf("incident visible after rollback: err = %v, want ErrNotFound", err)
	}
}

func TestUpdateIncidentOptimisticConcurrency(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()

	inc := testIncident("inc-oc", time.Now())
	if err := s.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}

	// Two writers snapshot the same version.
	a, err := s.GetIncident(ctx, "inc-oc")
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.GetIncident(ctx, "inc-oc")
	if err != nil {
		t.Fatal(err)
	}
	if a.Version != 0 {
		t.Fatalf("fresh incident version = %d, want 0", a.Version)
	}

	// The first writer wins and its in-memory version advances.
	a.SignalSeen = 7
	if err := s.UpdateIncident(ctx, a); err != nil {
		t.Fatalf("first update = %v", err)
	}
	if a.Version != 1 {
		t.Fatalf("version after successful update = %d, want 1", a.Version)
	}

	// The second writer holds the stale version 0 and must be told it conflicts
	// rather than silently clobbering the winner's write.
	b.SignalSeen = 99
	if err := s.UpdateIncident(ctx, b); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("stale update = %v, want ErrConflict", err)
	}
	got, err := s.GetIncident(ctx, "inc-oc")
	if err != nil {
		t.Fatal(err)
	}
	if got.SignalSeen != 7 {
		t.Fatalf("SignalSeen = %d, want 7 (the winning write must survive)", got.SignalSeen)
	}

	// A genuinely absent incident is ErrNotFound, never ErrConflict.
	ghost := testIncident("inc-ghost", time.Now())
	if err := s.UpdateIncident(ctx, ghost); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("update of absent incident = %v, want ErrNotFound", err)
	}
}

func TestStateChangedAtSurvivesSignalBumps(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	opened := time.Now().Add(-time.Hour).Truncate(time.Millisecond)

	inc := testIncident("inc-sc", opened)
	if err := s.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	// A duplicate signal bumps UpdatedAt but not StateChangedAt.
	inc.SignalSeen++
	inc.UpdatedAt = time.Now()
	if err := s.UpdateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetIncident(ctx, "inc-sc")
	if err != nil {
		t.Fatal(err)
	}
	if !got.StateChangedAt.Equal(opened) {
		t.Fatalf("StateChangedAt = %v, want opened time %v", got.StateChangedAt, opened)
	}
	if !got.UpdatedAt.After(opened) {
		t.Fatalf("UpdatedAt not bumped: %v", got.UpdatedAt)
	}
}

func TestCreateIncidentDefaultsStateChangedAt(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	opened := time.Now().Truncate(time.Millisecond)

	inc := testIncident("inc-def", opened)
	inc.StateChangedAt = time.Time{}
	if err := s.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetIncident(ctx, "inc-def")
	if err != nil {
		t.Fatal(err)
	}
	if !got.StateChangedAt.Equal(opened) {
		t.Fatalf("StateChangedAt = %v, want fallback to OpenedAt %v", got.StateChangedAt, opened)
	}
}

// Only a signal moves LastSignalAt: it survives writes that move UpdatedAt,
// defaults to the opening time, and a row from before it existed reads its
// UpdatedAt.
func TestLastSignalAtIsOnlyWhatTheWriterSets(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	opened := time.Now().Add(-time.Hour).Truncate(time.Millisecond)
	inc := testIncident("inc-ls", opened)
	if err := s.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetIncident(ctx, inc.ID)
	if err != nil || !got.LastSignalAt.Equal(opened) {
		t.Fatalf("LastSignalAt = %v (%v), want the opening time %v", got.LastSignalAt, err, opened)
	}
	got.UpdatedAt = time.Now()
	if err := s.UpdateIncident(ctx, got); err != nil {
		t.Fatal(err)
	}
	if got, _ = s.GetIncident(ctx, inc.ID); !got.LastSignalAt.Equal(opened) {
		t.Fatalf("a write that is not a signal moved LastSignalAt to %v", got.LastSignalAt)
	}
	signal := opened.Add(30 * time.Minute)
	got.LastSignalAt = signal
	if err := s.UpdateIncident(ctx, got); err != nil {
		t.Fatal(err)
	}
	if got, _ = s.GetIncident(ctx, inc.ID); !got.LastSignalAt.Equal(signal) {
		t.Fatalf("LastSignalAt = %v, want %v", got.LastSignalAt, signal)
	}
	// A writer that does not know the last signal leaves it as it is.
	got.LastSignalAt = time.Time{}
	got.UpdatedAt = time.Now()
	if err := s.UpdateIncident(ctx, got); err != nil {
		t.Fatal(err)
	}
	if got, _ = s.GetIncident(ctx, inc.ID); !got.LastSignalAt.Equal(signal) {
		t.Fatalf("a zero LastSignalAt overwrote the column: %v, want %v", got.LastSignalAt, signal)
	}
	if _, err := s.sqlDB.Exec(`UPDATE incidents SET last_signal_at='' WHERE id=?`, inc.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ = s.GetIncident(ctx, inc.ID); !got.LastSignalAt.Equal(opened) {
		t.Fatalf("an empty LastSignalAt reads %v, want the opening time %v", got.LastSignalAt, opened)
	}
}

func TestMigrationsRunOncePerVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	var maxVersion int
	if err := s.sqlDB.QueryRow(`SELECT MAX(version) FROM schema_version`).Scan(&maxVersion); err != nil {
		t.Fatal(err)
	}
	if maxVersion < 2 {
		t.Fatalf("schema version = %d, want >= 2", maxVersion)
	}
	_ = s.Close()

	// Reopening must not re-run migrations (an ALTER TABLE would fail).
	s2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = s2.Close() }()
	var count int
	if err := s2.sqlDB.QueryRow(`SELECT COUNT(*) FROM schema_version WHERE version=?`, maxVersion).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("version %d recorded %d times, want 1", maxVersion, count)
	}
}

func TestMigrateBaselinesLegacyDatabase(t *testing.T) {
	// A database created before schema_version existed has the 0001 schema
	// but no version bookkeeping. Opening it must baseline version 1 and then
	// apply every later migration, including ALTER TABLE profile-revision
	// fields added after the accelerator report table was introduced.
	path := filepath.Join(t.TempDir(), "legacy.db")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	initSQL, err := fs.ReadFile(migrationsFS, "migrations/0001_init.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(string(initSQL)); err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()

	s, err := Open(path)
	if err != nil {
		t.Fatalf("opening legacy database: %v", err)
	}
	defer func() { _ = s.Close() }()
	var hasColumn int
	err = s.sqlDB.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('incidents') WHERE name='state_changed_at'`).Scan(&hasColumn)
	if err != nil {
		t.Fatal(err)
	}
	if hasColumn != 1 {
		t.Fatal("state_changed_at column missing after legacy upgrade")
	}
	for _, column := range []string{"profile_uid", "profile_generation", "node_uid"} {
		var present int
		if err := s.sqlDB.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('accelerator_reports') WHERE name=?`, column).Scan(&present); err != nil {
			t.Fatal(err)
		}
		if present != 1 {
			t.Fatalf("%s column missing after legacy upgrade", column)
		}
	}
	// Legacy rows scan with a fallback instead of a zero StateChangedAt.
	ctx := context.Background()
	if err := s.CreateIncident(ctx, testIncident("inc-legacy", time.Now())); err != nil {
		t.Fatal(err)
	}
	if _, err := s.sqlDB.Exec(`UPDATE incidents SET state_changed_at='' WHERE id='inc-legacy'`); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetIncident(ctx, "inc-legacy")
	if err != nil {
		t.Fatal(err)
	}
	if got.StateChangedAt.IsZero() {
		t.Fatal("StateChangedAt zero for legacy row, want UpdatedAt fallback")
	}
	if !got.StateChangedAt.Equal(got.UpdatedAt) {
		t.Fatalf("StateChangedAt = %v, want UpdatedAt %v", got.StateChangedAt, got.UpdatedAt)
	}
}

func TestMigrateExistingAcceleratorReportDatabaseAddsIdentityColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accelerator-v7.db")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, migration := range []string{
		"migrations/0001_init.sql",
		"migrations/0002_incident_state_changed_at.sql",
		"migrations/0003_event_dedup.sql",
		"migrations/0004_action_queue.sql",
		"migrations/0005_action_leases.sql",
		"migrations/0006_event_outbox.sql",
		"migrations/0007_accelerator_reports.sql",
	} {
		data, err := fs.ReadFile(migrationsFS, migration)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.Exec(string(data)); err != nil {
			t.Fatalf("apply %s: %v", migration, err)
		}
	}
	if _, err := raw.Exec(`CREATE TABLE schema_version (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO schema_version (version, applied_at) VALUES (7, '2026-07-24T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO accelerator_reports(node, vendor, observed_at_ns, readiness, topology_safety) VALUES ('legacy-node', 'nvidia', 1, 'ready', 'unknown')`); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := Open(path)
	if err != nil {
		t.Fatalf("opening v7 accelerator database: %v", err)
	}
	defer func() { _ = s.Close() }()
	for _, column := range []string{"profile_uid", "profile_generation", "node_uid"} {
		var present int
		if err := s.sqlDB.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('accelerator_reports') WHERE name=?`, column).Scan(&present); err != nil {
			t.Fatal(err)
		}
		if present != 1 {
			t.Fatalf("%s column missing after v7 upgrade", column)
		}
	}
	var bootID string
	if err := s.sqlDB.QueryRow(`SELECT boot_id FROM accelerator_reports WHERE node='legacy-node'`).Scan(&bootID); err != nil || bootID != "" {
		t.Fatalf("legacy report boot after upgrade = %q, %v", bootID, err)
	}
	var nodeUIDColumn int
	if err := s.sqlDB.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('nodes') WHERE name='node_uid'`).Scan(&nodeUIDColumn); err != nil {
		t.Fatal(err)
	}
	if nodeUIDColumn != 1 {
		t.Fatal("node_uid column missing from nodes after v7 upgrade")
	}
}

func TestMigrateOperationalAuditScopeBackfillsExistingRows(t *testing.T) {
	// Model a database produced by the first binary with durable operational records. The new scope
	// columns must be added exactly once and inherit the durable envelope's
	// tenant/cluster rather than making historic audit rows appear unscoped.
	path := filepath.Join(t.TempDir(), "operational-v22.db")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	names, err := fs.Glob(migrationsFS, "migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(names)
	for _, name := range names {
		if name >= "migrations/0023_operational_audit_scope.sql" {
			break
		}
		data, readErr := fs.ReadFile(migrationsFS, name)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if _, execErr := raw.Exec(string(data)); execErr != nil {
			t.Fatalf("apply %s: %v", name, execErr)
		}
	}
	if _, err := raw.Exec(`CREATE TABLE schema_version (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO schema_version (version, applied_at) VALUES (22, '2026-09-06T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`
		INSERT INTO operational_resources
			(kind, id, state, tenant, cluster, actor, config_digest, payload, created_at, updated_at, version)
		VALUES ('candidate-configuration', 'candidate-v22', 'uploaded', 'tenant-a', 'cluster-a', 'alice', '', '{}', '2026-09-06T00:00:00Z', '2026-09-06T00:00:00Z', 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`
		INSERT INTO operational_audit
			(kind, resource_id, time, actor, action, params, hash)
		VALUES ('candidate-configuration', 'candidate-v22', '2026-09-06T00:00:00Z', 'alice', 'upload', '{}', 'sha256:legacy')`); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := Open(path)
	if err != nil {
		t.Fatalf("opening v22 operational database: %v", err)
	}
	defer func() { _ = s.Close() }()
	var version int
	var tenant, cluster string
	if err := s.sqlDB.QueryRow(`SELECT MAX(version) FROM schema_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if head := latestMigrationVersion(t); version != head {
		t.Fatalf("schema version = %d, want the current head %d", version, head)
	}
	if err := s.sqlDB.QueryRow(`SELECT tenant, cluster FROM operational_audit WHERE resource_id='candidate-v22'`).Scan(&tenant, &cluster); err != nil {
		t.Fatal(err)
	}
	if tenant != "tenant-a" || cluster != "cluster-a" {
		t.Fatalf("backfilled audit scope = %q/%q, want tenant-a/cluster-a", tenant, cluster)
	}
}

func TestMigrationVersionParsing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		want    int
		wantErr bool
	}{
		{"migrations/0001_init.sql", 1, false},
		{"migrations/0002_incident_state_changed_at.sql", 2, false},
		{"migrations/12_x.sql", 12, false},
		{"migrations/noversion.sql", 0, true},
		{"migrations/abc_x.sql", 0, true},
	} {
		got, err := migrationVersion(tc.name)
		if tc.wantErr != (err != nil) {
			t.Errorf("%s: err = %v, wantErr = %v", tc.name, err, tc.wantErr)
		}
		if got != tc.want {
			t.Errorf("%s: version = %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestWriteEventDeduplicatesByEventID(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()

	ev := &types.AgentEvent{EventID: "abc123", Node: "n1", XID: 79, Timestamp: time.Now()}
	fresh, err := s.WriteEvent(ctx, ev)
	if err != nil || !fresh {
		t.Fatalf("first WriteEvent = %v, %v; want fresh insert", fresh, err)
	}
	fresh, err = s.WriteEvent(ctx, ev)
	if err != nil {
		t.Fatal(err)
	}
	if fresh {
		t.Fatal("replayed event with same EventID must report fresh=false")
	}

	// Events without an ID (legacy agents) are never deduplicated.
	for i := 0; i < 2; i++ {
		fresh, err = s.WriteEvent(ctx, &types.AgentEvent{Node: "n1", XID: 63, Timestamp: time.Now()})
		if err != nil || !fresh {
			t.Fatalf("legacy event write %d = %v, %v; want fresh insert", i, fresh, err)
		}
	}
}

func TestApplyNodeConfigPauses(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()

	// Existing registered node plus one not yet registered.
	if err := s.UpsertAgentRegistration(ctx, &types.Node{Name: "n1", AgentLastSeen: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := s.ApplyNodeConfigPauses(ctx, []string{"n1", "n-future"}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"n1", "n-future"} {
		n, err := s.GetNode(ctx, name)
		if err != nil || !n.Paused {
			t.Fatalf("node %s paused = %v, err %v", name, n, err)
		}
	}

	// Removing a node from the set unpauses it; the other stays paused.
	if err := s.ApplyNodeConfigPauses(ctx, []string{"n-future"}); err != nil {
		t.Fatal(err)
	}
	n1, _ := s.GetNode(ctx, "n1")
	nf, _ := s.GetNode(ctx, "n-future")
	if n1.Paused || !nf.Paused {
		t.Fatalf("pause set = n1:%v n-future:%v, want false/true", n1.Paused, nf.Paused)
	}

	// Registration heartbeats must not clobber config-owned pause state.
	if err := s.UpsertAgentRegistration(ctx, &types.Node{Name: "n-future", AgentLastSeen: time.Now()}); err != nil {
		t.Fatal(err)
	}
	nf, _ = s.GetNode(ctx, "n-future")
	if !nf.Paused {
		t.Fatal("registration must preserve config-owned pause")
	}
}

func TestPruneEnforcesRetentionBoundaries(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	old := time.Now().Add(-48 * time.Hour)
	fresh := time.Now()

	// Old archived event whose outbox item is done; fresh event still pending.
	if _, err := s.ArchiveAndEnqueueEvent(ctx, &types.AgentEvent{EventID: "ev-old", Node: "n1", XID: 79, Timestamp: old}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ArchiveAndEnqueueEvent(ctx, &types.AgentEvent{EventID: "ev-new", Node: "n1", XID: 63, Timestamp: fresh}); err != nil {
		t.Fatal(err)
	}
	// Mark the old outbox item done and age both rows' bookkeeping.
	for _, q := range []string{
		`UPDATE event_outbox SET state='done', updated_at=? WHERE event_row_id IN (SELECT id FROM events WHERE event_id='ev-old')`,
		`UPDATE events SET timestamp=? WHERE event_id='ev-old'`,
	} {
		if _, err := s.sqlDB.Exec(q, old.UTC().Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
	}

	// One completed old action, one pending old action.
	if err := s.EnqueueAction(ctx, "n1", types.Action{IncidentID: "inc-a", ID: "act-done", Type: types.ActionRunDiag}); err != nil {
		t.Fatal(err)
	}
	if err := s.CompleteAction(ctx, "act-done", types.ActionResult{ActionID: "act-done", OK: true}); err != nil {
		t.Fatal(err)
	}
	if err := s.EnqueueAction(ctx, "n1", types.Action{IncidentID: "inc-a", ID: "act-live", Type: types.ActionRunDiag}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.sqlDB.Exec(`UPDATE actions SET updated_at=?`, old.UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}

	// Terminal old incident with audit, live incident untouched.
	oldInc := testIncident("inc-old", old)
	oldInc.State = types.StateResolved
	liveInc := testIncident("inc-live", fresh)
	for _, inc := range []*types.Incident{oldInc, liveInc} {
		if err := s.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
		if err := s.AppendAudit(ctx, &types.AuditEntry{IncidentID: inc.ID, Time: inc.OpenedAt, FromState: inc.State, ToState: inc.State, Actor: "system", Action: "open"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.sqlDB.Exec(`UPDATE incidents SET updated_at=? WHERE id='inc-old'`, old.UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}

	// Data-retention only: audit history stays.
	stats, err := s.Prune(ctx, 24*time.Hour, 0)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if stats.Outbox != 1 || stats.Events != 1 || stats.Actions != 1 {
		t.Fatalf("data prune stats = %+v, want 1 outbox, 1 event, 1 action", stats)
	}
	if stats.Incidents != 0 || stats.Audit != 0 {
		t.Fatalf("audit must survive without opt-in: %+v", stats)
	}
	var count int
	if err := s.sqlDB.QueryRow(`SELECT COUNT(*) FROM events`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("events remaining = %d (err %v), want only the fresh one", count, err)
	}
	if err := s.sqlDB.QueryRow(`SELECT COUNT(*) FROM actions WHERE id='act-live'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("pending action must survive: %d (err %v)", count, err)
	}

	// Opt-in audit retention: terminal old incident and its history go.
	stats, err = s.Prune(ctx, 0, 24*time.Hour)
	if err != nil {
		t.Fatalf("audit Prune: %v", err)
	}
	if stats.Incidents != 1 || stats.Audit != 1 {
		t.Fatalf("audit prune stats = %+v, want 1 incident and 1 audit row", stats)
	}
	if _, err := s.GetIncident(ctx, "inc-live"); err != nil {
		t.Fatalf("live incident must survive: %v", err)
	}
	if _, err := s.GetIncident(ctx, "inc-old"); err == nil {
		t.Fatal("old terminal incident must be pruned")
	}
}

// A terminal incident whose replacement is still open is not history yet: the
// successor and remove-first sweeps find the operation only through this row.
// Pruning it would leave a new instance or a pool size nobody settles. Its
// audit stays with it, and once the record ends it ages out like any other.
func TestPruneKeepsTerminalIncidentWithOpenReplacement(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, tc := range []struct {
		name      string
		open, end func(*types.Incident)
	}{
		{"successor", func(inc *types.Incident) {
			inc.Successor = &types.SuccessorRecord{Successor: cloud.Successor{Operation: "op", Instance: "i-old", Pool: "gpu",
				Phase: cloud.SuccessorCreated, RequestedAt: now, ProviderID: "aws:///z/i-new"}}
		}, func(inc *types.Incident) {
			inc.Successor.Outcome, inc.Successor.EndedAt = types.SuccessorReplaced, &now
		}},
		{"remove-first", func(inc *types.Incident) {
			inc.RemoveFirst = &types.RemoveFirstRecord{RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: "op", Instance: "p/z/i-old", Pool: "gpu",
				Phase: cloud.RemoveFirstDeleting, PlannedAt: now, Restore: "resize", State: map[string]string{"size": "3"}}}
		}, func(inc *types.Incident) {
			inc.RemoveFirst.Outcome, inc.RemoveFirst.EndedAt = types.RemoveFirstRestored, &now
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			ctx := context.Background()

			inc := testIncident("inc-replacing", now)
			inc.State = types.StateResolved
			tc.open(inc)
			if err := s.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			if err := s.AppendAudit(ctx, &types.AuditEntry{IncidentID: inc.ID, Time: now, FromState: types.StateOpen, ToState: inc.State, Actor: "system", Action: "resolve"}); err != nil {
				t.Fatal(err)
			}
			old := now.Add(-48 * time.Hour).Format(time.RFC3339Nano)
			if _, err := s.sqlDB.Exec(`UPDATE incidents SET updated_at=?`, old); err != nil {
				t.Fatal(err)
			}

			stats, err := s.Prune(ctx, 0, 24*time.Hour)
			if err != nil {
				t.Fatalf("Prune: %v", err)
			}
			if stats.Incidents != 0 || stats.Audit != 0 {
				t.Fatalf("prune stats = %+v, want the incident with an open %s record and its audit kept", stats, tc.name)
			}
			got, err := s.GetIncident(ctx, inc.ID)
			if err != nil {
				t.Fatalf("incident with an open %s record was pruned: %v", tc.name, err)
			}
			if !got.Successor.Open() && !got.RemoveFirst.Open() {
				t.Fatalf("kept incident lost its open record: %+v", got)
			}

			tc.end(got)
			if err := s.UpdateIncident(ctx, got); err != nil {
				t.Fatal(err)
			}
			if _, err := s.sqlDB.Exec(`UPDATE incidents SET updated_at=?`, old); err != nil {
				t.Fatal(err)
			}
			if stats, err = s.Prune(ctx, 0, 24*time.Hour); err != nil {
				t.Fatalf("Prune: %v", err)
			}
			if stats.Incidents != 1 || stats.Audit != 1 {
				t.Fatalf("prune stats = %+v, want the incident and its audit row gone once the %s record ended", stats, tc.name)
			}
		})
	}
}

func TestOpenEnforcesFullSynchronousMode(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	var mode int
	if err := s.sqlDB.QueryRow(`PRAGMA synchronous`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != 2 {
		t.Fatalf("synchronous = %d, want FULL (2)", mode)
	}
}

// An older binary must refuse a database written by a newer one instead of
// silently writing through an outdated schema understanding.
func TestOpenRefusesNewerSchemaVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "future.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.sqlDB.Exec(`INSERT INTO schema_version (version, applied_at) VALUES (9999, ?)`, ts(time.Now())); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil || !strings.Contains(err.Error(), "newer than this binary") {
		t.Fatalf("Open must refuse a future schema, got %v", err)
	}
}

// The recovery report's window filter must keep the incidents that cost
// capacity inside the window, which is NOT the same set as "opened inside the
// window": a long incident opened before the cutoff is exactly the expensive
// one, and dropping it would flatter every number computed from the result.
func TestListIncidentsActiveSinceKeepsWhatStillCostCapacity(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	now := time.Now()
	cutoff := now.Add(-24 * time.Hour)

	// One incident per GPU: at most one non-terminal incident may exist per
	// (target, class).
	windowIncident := func(id string, opened time.Time) *types.Incident {
		inc := testIncident(id, opened)
		inc.Target.GPUUUID = "GPU-" + id
		return inc
	}
	terminate := func(inc *types.Incident, state types.IncidentState, at time.Time) {
		inc.State = state
		inc.UpdatedAt, inc.StateChangedAt = at, at
		if state == types.StateResolved {
			resolved := at
			inc.ResolvedAt = &resolved
		}
		if err := s.UpdateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
	}

	// Resolved before the cutoff: out.
	old := windowIncident("resolved-before", now.Add(-72*time.Hour))
	// Opened before the cutoff, resolved inside it: in — it cost capacity in
	// the window.
	straddling := windowIncident("resolved-inside", now.Add(-48*time.Hour))
	// Expired before the cutoff: out. EXPIRED sets no resolved_at, so this
	// only holds if the filter falls back to state_changed_at.
	expired := windowIncident("expired-before", now.Add(-72*time.Hour))
	// Opened before the cutoff and still running: always in.
	stillOpen := windowIncident("still-open", now.Add(-96*time.Hour))
	for _, inc := range []*types.Incident{old, straddling, expired, stillOpen} {
		if err := s.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
	}
	terminate(old, types.StateResolved, now.Add(-48*time.Hour))
	terminate(straddling, types.StateResolved, now.Add(-2*time.Hour))
	terminate(expired, types.StateExpired, now.Add(-36*time.Hour))

	got, err := s.ListIncidents(ctx, store.IncidentFilter{ActiveSince: cutoff})
	if err != nil {
		t.Fatal(err)
	}
	kept := map[string]bool{}
	for _, inc := range got {
		kept[inc.ID] = true
	}
	if !kept["resolved-inside"] || !kept["still-open"] {
		t.Fatalf("window dropped incidents that cost capacity in it: %v", kept)
	}
	if kept["resolved-before"] || kept["expired-before"] {
		t.Fatalf("window kept incidents that ended before it: %v", kept)
	}
}

// TestExecutedStepResultsReadsRemediationEvidence pins the bulk audit read the
// recovery report leans on to tell a repair from an incident that merely aged
// out quietly. It has to hold three lines at once: a new explicit outcome
// coexists with legacy evidence during an upgrade, an incident nobody ever
// acted on must be absent from the map rather than present and empty, and
// "nothing ran" and "not asked about" are different answers.
func TestExecutedStepResultsReadsRemediationEvidence(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	now := time.Now()

	for _, id := range []string{"acted", "outcome", "observed", "unasked"} {
		inc := testIncident(id, now)
		inc.Target.GPUUUID = "GPU-" + id // one open incident per (target, class)
		if err := s.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
	}
	audit := func(id string, from, to types.IncidentState, action, result string) {
		t.Helper()
		if err := s.AppendAudit(ctx, &types.AuditEntry{
			IncidentID: id, Time: now, FromState: from, ToState: to,
			Actor: "system", Action: action, Result: result,
		}); err != nil {
			t.Fatal(err)
		}
	}
	audit("acted", types.StateEvaluating, types.StateExecuting, "cordon", "executing platform.cordon")
	audit("acted", types.StateExecuting, types.StateExecuting, "cordon", "FAILED: node unreachable")
	audit("acted", types.StateExecuting, types.StateVerifying, "cordon", "done")
	// A real old action and a newly simulated step can coexist during an
	// upgrade. Keep both: the current start record has its own prefix and is
	// excluded, but deleting historical evidence would rewrite fleet history.
	audit("outcome", types.StateEvaluating, types.StateExecuting, "cordon", "executing platform.cordon")
	audit("outcome", types.StateExecuting, types.StateExecuting, "cordon", "step-outcome: simulating platform.cordon")
	audit("observed", types.StateOpen, types.StateObserving, "observe", "")
	audit("observed", types.StateObserving, types.StateResolved, "observe-quiet", "no recurrence within 24h")

	got, err := s.ExecutedStepResults(ctx, []string{"acted", "outcome", "observed", "unasked", "no-such-incident"})
	if err != nil {
		t.Fatalf("ExecutedStepResults: %v", err)
	}
	if len(got["acted"]) != 1 || got["acted"][0] != "executing platform.cordon" {
		t.Fatalf("acted = %q, want exactly the one transition into EXECUTING; the FAILED row "+
			"that follows it is the same step, not a second one", got["acted"])
	}
	hasResult := func(results []string, want string) bool {
		for _, result := range results {
			if result == want {
				return true
			}
		}
		return false
	}
	if len(got["outcome"]) != 2 || !hasResult(got["outcome"], "executing platform.cordon") || !hasResult(got["outcome"], "step-outcome: simulating platform.cordon") {
		t.Fatalf("outcome = %q, want both the legacy action and explicit simulated outcome", got["outcome"])
	}
	for _, id := range []string{"observed", "unasked", "no-such-incident"} {
		if _, present := got[id]; present {
			t.Errorf("%s appears in the map with %q, but nothing ever moved it into EXECUTING",
				id, got[id])
		}
	}

	audit("acted", types.StateVerifying, types.StateResolved, "resolve", "healthy")
	audit("outcome", types.StateNeedsHuman, types.StateResolved, "manual-resolve", "closed by operator")
	verified, err := s.VerifiedStepResults(ctx, []string{"acted", "outcome", "observed"})
	if err != nil || len(verified) != 1 || !hasResult(verified["acted"], "executing platform.cordon") {
		t.Fatalf("verified results = %v, %v; want only the verified incident", verified, err)
	}

	// An empty request is a legitimate report over a quiet window, not a query
	// with a dangling IN clause.
	empty, err := s.ExecutedStepResults(ctx, nil)
	if err != nil || len(empty) != 0 {
		t.Fatalf("ExecutedStepResults(nil) = %v, %v; want an empty map and no error", empty, err)
	}
}

// The chunking exists because SQLite builds older than 3.32 cap host
// parameters at 999, and a report over a busy year asks about far more
// incidents than that. A query that works on a small fleet and fails on a
// large one is the kind of limit nobody finds until the report matters.
func TestExecutedStepResultsSpansMoreIncidentsThanOneINClause(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	now := time.Now()

	const count = 1200 // more than two chunks, and more than the 999 limit
	ids := make([]string, 0, count)
	for i := range count {
		id := "inc-" + strconv.Itoa(i)
		ids = append(ids, id)
		inc := testIncident(id, now)
		inc.Target.GPUUUID = "GPU-" + id // one open incident per (target, class)
		if err := s.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
		if err := s.AppendAudit(ctx, &types.AuditEntry{
			IncidentID: id, Time: now,
			FromState: types.StateEvaluating, ToState: types.StateExecuting,
			Actor: "system", Action: "reset", Result: "executing agent.gpu_reset",
		}); err != nil {
			t.Fatal(err)
		}
		if i%2 == 0 {
			if err := s.AppendAudit(ctx, &types.AuditEntry{
				IncidentID: id, Time: now,
				FromState: types.StateVerifying, ToState: types.StateResolved,
				Actor: "system", Action: "resolve-unchecked",
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	got, err := s.ExecutedStepResults(ctx, ids)
	if err != nil {
		t.Fatalf("ExecutedStepResults over %d incidents: %v", count, err)
	}
	if len(got) != count {
		t.Fatalf("got evidence for %d of %d incidents; the report would under-count recovery "+
			"on exactly the fleets big enough to care", len(got), count)
	}
	results, unchecked, err := s.DisplayStepResults(ctx, ids)
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range ids {
		if len(results[id]) != 1 || results[id][0] != "executing agent.gpu_reset" || unchecked[id] != (i%2 == 0) {
			t.Fatalf("display evidence for %s: results=%v unchecked=%t", id, results[id], unchecked[id])
		}
	}
}

// latestMigrationVersion is the highest embedded migration number: the head
// a freshly opened database must reach whatever the baseline it started at.
func latestMigrationVersion(t *testing.T) int {
	t.Helper()
	names, err := fs.Glob(migrationsFS, "migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	head := 0
	for _, name := range names {
		v, err := migrationVersion(filepath.Base(name))
		if err != nil {
			t.Fatal(err)
		}
		if v > head {
			head = v
		}
	}
	return head
}

func TestRecentFaultEvents(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	write := func(id, vendor string, at time.Time) {
		t.Helper()
		ev := &types.AgentEvent{EventID: id, Node: "trn-1", Timestamp: at}
		if vendor != "" {
			ev.Fault = &types.FaultSignal{Vendor: vendor, Source: "src", Code: "c", Attributes: map[string]string{"device": "neuron1"}}
		}
		if _, err := s.WriteEvent(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	write("old", "aws", now.Add(-48*time.Hour))
	write("aws-1", "aws", now.Add(-time.Hour))
	write("aws-2", "aws", now.Add(-time.Minute))
	write("amd", "amd", now)
	write("aws-like", "aws-trainium", now)
	write("xid", "", now)

	got, err := s.RecentFaultEvents(ctx, "aws", now.Add(-24*time.Hour), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].EventID != "aws-2" || got[1].EventID != "aws-1" {
		t.Fatalf("events %+v, want aws-2 then aws-1", got)
	}
	if got[0].Fault == nil || got[0].Fault.Attributes["device"] != "neuron1" || !got[0].Timestamp.Equal(now.Add(-time.Minute)) {
		t.Fatalf("event %+v did not survive the archive", got[0])
	}
	if got, _ := s.RecentFaultEvents(ctx, "aws", now.Add(-24*time.Hour), 1); len(got) != 1 || got[0].EventID != "aws-2" {
		t.Fatalf("limit 1: %+v", got)
	}
	if got, _ := s.RecentFaultEvents(ctx, `a%`, now.Add(-24*time.Hour), 10); len(got) != 0 {
		t.Fatalf("a pattern in the vendor matched %+v", got)
	}
}
func TestConcurrentNodeRemediationClaims(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "claims.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	claimedAt := time.Unix(1700000000, 0).UTC()
	ids := []string{"incident-a", "incident-b"}
	for _, id := range ids {
		if err := s.WithTx(ctx, func(tx store.Tx) error {
			inc := testIncident(id, time.Now())
			if id == ids[1] {
				inc.Class = types.ClassFellOffBus
			}
			return tx.CreateIncident(ctx, inc)
		}); err != nil {
			t.Fatal(err)
		}
	}
	type result struct {
		owner string
		err   error
	}
	results := make(chan result, len(ids))
	start := make(chan struct{})
	for _, id := range ids {
		go func(id string) {
			<-start
			var owner string
			err := s.WithTx(ctx, func(tx store.Tx) error {
				var err error
				owner, err = tx.ClaimNodeRemediation(ctx, "node-a", "uid-a", id, claimedAt)
				return err
			})
			results <- result{owner, err}
		}(id)
	}
	close(start)
	first, second := <-results, <-results
	if first.err != nil || second.err != nil {
		t.Fatalf("claim errors: %v, %v", first.err, second.err)
	}
	if first.owner != second.owner || (first.owner != ids[0] && first.owner != ids[1]) {
		t.Fatalf("unexpected owners: %q and %q", first.owner, second.owner)
	}
	for _, id := range ids {
		if id == first.owner {
			continue
		}
		entries, err := s.AuditTrail(ctx, id)
		if err != nil || len(entries) != 1 || !entries[0].Time.Equal(claimedAt) {
			t.Fatalf("wait audit=%+v err=%v, want time %s", entries, err, claimedAt)
		}
	}
}

func TestFollowerRemembersReleasedOwnerAfterRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workflow.db")
	open := func() *Store {
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	s := open()
	ctx := t.Context()
	claim := func(id string) string {
		var owner string
		if err := s.WithTx(ctx, func(tx store.Tx) error {
			var err error
			owner, err = tx.ClaimNodeRemediation(ctx, "node-a", "uid-a", id, time.Now())
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return owner
	}
	for _, id := range []string{"owner", "follower"} {
		inc := testIncident(id, time.Now())
		if id == "owner" {
			inc.Target.GPUUUID = ""
		}
		if err := s.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
		if got := claim(id); got != "owner" {
			t.Fatalf("initial owner for %s = %q", id, got)
		}
	}
	rollback := errors.New("roll back completion")
	if err := s.WithTx(ctx, func(tx store.Tx) error {
		if err := tx.ReleaseNodeRemediation(ctx, "owner"); err != nil {
			return err
		}
		return rollback
	}); !errors.Is(err, rollback) {
		t.Fatalf("rollback: %v", err)
	}
	var retained string
	if err := s.sqlDB.QueryRowContext(ctx, "SELECT incident_id FROM node_remediation_owners").Scan(&retained); err != nil || retained != "owner" {
		t.Fatalf("owner after rollback = %q, err = %v", retained, err)
	}
	if err := s.WithTx(ctx, func(tx store.Tx) error { return tx.ReleaseNodeRemediation(ctx, "owner") }); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	if got := claim("follower"); got != "owner" {
		t.Fatalf("owner after restart = %q", got)
	}
	var count int
	if err := s.sqlDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM node_remediation_owners").Scan(&count); err != nil || count != 0 {
		t.Fatalf("active claims = %d, error = %v", count, err)
	}
}

// A follower of a node repair checks the owner's outcome, in the owner's
// record and audit, after the owner ended. Audit retention keeps a terminal
// owner while a follower that has not ended links to it: pruning the owner
// drops the link with it, and the follower then claims the node as its own
// repair. Once the follower ends, the owner ages out like any other incident.
func TestPruneKeepsRepairOwnerWhileFollowerWaits(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx := t.Context()
	claim := func(id string) string {
		t.Helper()
		var owner string
		if err := s.WithTx(ctx, func(tx store.Tx) error {
			var err error
			owner, err = tx.ClaimNodeRemediation(ctx, "node-a", "uid-a", id, time.Now())
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return owner
	}
	for _, id := range []string{"owner", "follower"} {
		inc := testIncident(id, time.Now())
		if id == "owner" {
			inc.Target.GPUUUID = ""
		}
		if err := s.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
		if got := claim(id); got != "owner" {
			t.Fatalf("initial owner for %s = %q", id, got)
		}
	}
	// The owner ended its repair two days ago; the follower still waits.
	if err := s.WithTx(ctx, func(tx store.Tx) error { return tx.ReleaseNodeRemediation(ctx, "owner") }); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendAudit(ctx, &types.AuditEntry{IncidentID: "owner", Time: time.Now(), FromState: types.StateVerifying, ToState: types.StateResolved, Actor: "system", Action: "resolve"}); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339Nano)
	if _, err := s.sqlDB.Exec(`UPDATE incidents SET state='RESOLVED', updated_at=? WHERE id='owner'`, old); err != nil {
		t.Fatal(err)
	}

	stats, err := s.Prune(ctx, 0, 24*time.Hour)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if stats.Incidents != 0 || stats.Audit != 0 {
		t.Fatalf("prune stats = %+v, want the owner and its audit kept while the follower waits", stats)
	}
	if got := claim("follower"); got != "owner" {
		t.Fatalf("owner after prune = %q, want the follower still linked to the owner", got)
	}

	if _, err := s.sqlDB.Exec(`UPDATE incidents SET state='RESOLVED' WHERE id='follower'`); err != nil {
		t.Fatal(err)
	}
	if stats, err = s.Prune(ctx, 0, 24*time.Hour); err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if stats.Incidents != 1 || stats.Audit != 1 {
		t.Fatalf("prune stats = %+v, want the owner and its audit row gone once the follower ended", stats)
	}
	if _, err := s.GetIncident(ctx, "owner"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("owner after the follower ended: %v, want ErrNotFound", err)
	}
}

func TestRepairStepExclusion(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	ctx := t.Context()
	if err := s.WithTx(ctx, func(tx store.Tx) error {
		for _, id := range []string{"gpu-a", "gpu-b", "node"} {
			inc := testIncident(id, time.Now())
			inc.Target = types.Target{Node: "n"}
			if id != "node" {
				inc.Target.GPUUUID = id
			}
			if err := tx.CreateIncident(ctx, inc); err != nil {
				return err
			}
		}
		for _, check := range []struct {
			id           string
			device, want bool
		}{{"gpu-a", true, true}, {"gpu-b", true, true}, {"node", false, false}} {
			got, err := tx.ClaimRepairStep(ctx, "n", "uid", check.id, "", check.device, time.Now())
			if err != nil {
				return err
			}
			if got != check.want {
				t.Errorf("%s admitted=%v", check.id, got)
			}
		}
		for _, id := range []string{"gpu-a", "gpu-b"} {
			if err := tx.ReleaseRepairStep(ctx, id); err != nil {
				return err
			}
		}
		got, err := tx.ClaimRepairStep(ctx, "n", "uid", "node", "", false, time.Now())
		if err != nil {
			return err
		}
		if !got {
			t.Error("node still blocked")
		}
		got, err = tx.ClaimRepairStep(ctx, "n", "uid", "gpu-a", "", true, time.Now())
		if got {
			t.Error("device admitted during node step")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestReleaseVanishedRepairNodeKeepsReplacementUID(t *testing.T) {
	s, openErr := Open(":memory:")
	if openErr != nil {
		t.Fatal(openErr)
	}
	t.Cleanup(func() { _ = s.Close() })
	ctx := t.Context()
	for _, id := range []string{"old", "current"} {
		inc := testIncident(id, time.Now())
		inc.Target.GPUUUID = id
		if err := s.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
	}
	err := s.WithTx(ctx, func(tx store.Tx) error {
		for _, uid := range []string{"old", "current"} {
			if _, err := tx.ClaimNodeRemediation(ctx, "n", uid, uid, time.Now()); err != nil {
				return err
			}
			if _, err := tx.ClaimRepairStep(ctx, "n", uid, uid, "", false, time.Now()); err != nil {
				return err
			}
		}
		return tx.ReleaseVanishedRepairNode(ctx, "n", "old")
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"repair_step_claims", "repair_step_guards", "node_remediation_owners"} {
		var uid string
		var count int
		if err := s.SQL.QueryRow("SELECT COUNT(*),MIN(node_uid) FROM "+table).Scan(&count, &uid); err != nil || count != 1 || uid != "current" {
			t.Fatalf("%s: count=%d UID=%q error=%v", table, count, uid, err)
		}
	}
}

// The janitors find the node repairs that closed incidents still hold by
// the owners' states, so the listing gives each owner with its state, and
// neither an incident waiting for an owner nor a node's step guard. An owner
// whose claim went with its vanished node, while another incident still
// waits for it, comes without a node.
func TestListRepairClaimsGivesEachOwnerWithItsState(t *testing.T) {
	s, openErr := Open(":memory:")
	if openErr != nil {
		t.Fatal(openErr)
	}
	t.Cleanup(func() { _ = s.Close() })
	ctx := t.Context()
	for id, state := range map[string]types.IncidentState{"closed": types.StateResolved, "open": types.StateEvaluating, "waiting": types.StateEvaluating,
		"vanished": types.StateResolved, "waiting-vanished": types.StateEvaluating} {
		inc := testIncident(id, time.Now())
		inc.Target.GPUUUID = id
		inc.State = state
		if err := s.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
	}
	err := s.WithTx(ctx, func(tx store.Tx) error {
		for _, claim := range []struct{ node, uid, id string }{{"n1", "u1", "closed"}, {"n2", "u2", "open"}, {"n1", "u1", "waiting"}, {"n4", "u4", "vanished"}, {"n4", "u4", "waiting-vanished"}} {
			if _, err := tx.ClaimNodeRemediation(ctx, claim.node, claim.uid, claim.id, time.Now()); err != nil {
				return err
			}
		}
		if err := tx.ReleaseVanishedRepairNode(ctx, "n4", "u4"); err != nil {
			return err
		}
		_, err := tx.ClaimRepairStep(ctx, "n3", "u3", "open", "", false, time.Now())
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	claims, err := s.ListRepairClaims(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []store.RepairClaim{
		{Node: "n1", NodeUID: "u1", IncidentID: "closed", State: types.StateResolved},
		{Node: "n2", NodeUID: "u2", IncidentID: "open", State: types.StateEvaluating},
		{IncidentID: "vanished", State: types.StateResolved},
	}
	if !slices.Equal(claims, want) {
		t.Fatalf("claims = %+v, want %+v", claims, want)
	}
}

// ListHeldRepairSteps gives each claim on a node-wide repair step whose
// incident holds no claim on the node, closed or not, and leaves out a step
// whose incident still holds the node and a claim on a device step.
func TestListHeldRepairStepsGivesNodeStepsWithoutANodeClaim(t *testing.T) {
	s, openErr := Open(":memory:")
	if openErr != nil {
		t.Fatal(openErr)
	}
	t.Cleanup(func() { _ = s.Close() })
	ctx := t.Context()
	for id, state := range map[string]types.IncidentState{"step-only": types.StateResolved, "both": types.StateResolved,
		"device": types.StateResolved, "open": types.StateEvaluating} {
		inc := testIncident(id, time.Now())
		inc.Target.GPUUUID = id
		inc.State = state
		if err := s.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
	}
	err := s.WithTx(ctx, func(tx store.Tx) error {
		if _, err := tx.ClaimNodeRemediation(ctx, "n2", "u2", "both", time.Now()); err != nil {
			return err
		}
		for _, claim := range []struct {
			node, uid, id string
			device        bool
		}{{"n1", "u1", "step-only", false}, {"n2", "u2", "both", false}, {"n3", "u3", "device", true}, {"n4", "u4", "open", false}} {
			if ok, err := tx.ClaimRepairStep(ctx, claim.node, claim.uid, claim.id, "", claim.device, time.Now()); err != nil || !ok {
				return fmt.Errorf("claim of %s admitted %v: %v", claim.id, ok, err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	claims, err := s.ListHeldRepairSteps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []store.RepairClaim{
		{Node: "n4", NodeUID: "u4", IncidentID: "open", State: types.StateEvaluating},
		{Node: "n1", NodeUID: "u1", IncidentID: "step-only", State: types.StateResolved},
	}
	if !slices.Equal(claims, want) {
		t.Fatalf("claims = %+v, want %+v", claims, want)
	}
}

func TestListIncidentsByOwnerIDs(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	for _, id := range []string{"active", "closed", "unrelated"} {
		inc := testIncident(id, time.Now())
		inc.Target.Node = id
		if id == "closed" {
			inc.State = types.StateResolved
		}
		if err := s.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := s.ListIncidents(ctx, store.IncidentFilter{IDs: []string{"active", "closed", "missing"}})
	if err != nil {
		t.Fatal(err)
	}
	states := map[string]types.IncidentState{}
	for _, inc := range rows {
		states[inc.ID] = inc.State
	}
	if len(states) != 2 || states["active"] != types.StateOpen || states["closed"] != types.StateResolved {
		t.Fatalf("owner states: %v", states)
	}
	rows, err = s.ListIncidents(ctx, store.IncidentFilter{IDs: []string{}})
	if err != nil || len(rows) != 0 {
		t.Fatalf("empty owner set: %d rows, %v", len(rows), err)
	}
}
