// SPDX-License-Identifier: Apache-2.0

package sqlite

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"regexp"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
)

// Count builds on tables that already existed before each migration.
// The indexes on pending_notices in 0045 start with an empty new table.
func TestPendingBuildsMatchMigrations(t *testing.T) {
	names, err := fs.Glob(migrationsFS, "migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	_, db := migrationCopy(t, 38)
	comment := regexp.MustCompile(`(?s)--[^\n]*|/\*.*?\*/`)
	create := regexp.MustCompile(`(?i)\bCREATE\s+(?:UNIQUE\s+)?INDEX\s+`)
	target := regexp.MustCompile(`(?i)^(?:IF\s+NOT\s+EXISTS\s+)?\w+\s+ON\s+(\w+)\s*\(`)
	newest := 0
	for _, name := range names {
		version, err := migrationVersion(name)
		if err != nil {
			t.Fatal(err)
		}
		if version < 39 {
			continue
		}
		sql, err := migrationsFS.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]int{}
		for _, stmt := range create.Split(comment.ReplaceAllString(string(sql), " "), -1)[1:] {
			match := target.FindStringSubmatch(stmt)
			if match == nil {
				t.Fatalf("%s: unrecognised CREATE INDEX %s", name, stmt)
			}
			var exists bool
			if err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name=? COLLATE NOCASE)", match[1]).Scan(&exists); err != nil {
				t.Fatal(err)
			}
			if exists {
				want[strings.ToLower(match[1])]++
				newest = version
			}
		}
		got := map[string]int{}
		for _, b := range pendingBuilds(version - 1) {
			if b.version == version {
				got[b.table]++
			}
		}
		if !maps.Equal(got, want) {
			t.Errorf("%s: pending builds %v, want %v", name, got, want)
		}
		if _, err := db.Exec(string(sql)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// A later unrelated migration must not hide a stale gate. Start just
	// before the last build, even if the model already includes its rows.
	checkSpaceBeforeMigration(t, newest)
}

func TestSpaceAtSchema47(t *testing.T) {
	path, db := migrationCopy(t, 47)
	// Leave only the leased action with ID "run" in the indexed sets.
	if _, err := db.Exec("DELETE FROM audit_log; DELETE FROM training_checkpoint_facts; DELETE FROM incidents"); err != nil {
		t.Fatal(err)
	}
	var page uint64
	if err := db.QueryRow("PRAGMA page_size").Scan(&page); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	build := 128*page + 2*(40+3)
	minimum := (fileSize(t, path) - reusable(t, path)) / 2
	if minimum >= 2*build {
		t.Fatalf("fixture minimum %d masks the build allowance", minimum)
	}
	s, err := open(path, func(string) (uint64, error) { return 2 * build, nil })
	if s != nil {
		_ = s.Close()
	}
	var short *NotEnoughSpaceError
	if !errors.As(err, &short) || short.Need != 3*build {
		t.Fatalf("with two copies available: got %v, want refusal requiring %d", err, 3*build)
	}
	// An unrelated payload raises the minimum without adding index keys.
	execRaw(t, path, fmt.Sprintf("UPDATE operational_resources SET payload=zeroblob(%d)", 8*build))
	minimum = (fileSize(t, path) - reusable(t, path)) / 2
	if need := requiredSpace(t, path); minimum <= 3*build || need != minimum {
		t.Fatalf("need %d, want minimum %d above three builds (%d)", need, minimum, 3*build)
	}
}

func TestReconcileIndexPredicates(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	want := map[string]string{
		"idx_successor_notice_pending_pool": "successor_notice_pending=1",
		"idx_successor_open_pool":           "successor_open=1",
		"idx_remove_first_open_pool":        "remove_first_open=1",
		"idx_remove_first_unsettled_pool":   "remove_first_unsettled=1",
		"idx_live_machine":                  "dry_run=0 AND cloud_identity<>'null'",
		"idx_live_delete_target":            "dry_run=0 AND remove_first<>'null'",
		"idx_node_open":                     "state NOT IN ('RESOLVED','EXPIRED','SUPERSEDED')",
		"idx_open_interruptions":            "class='cloud-interruption'\n      AND state IN ('OPEN','OBSERVING','EVALUATING','AWAITING_APPROVAL','EXECUTING','VERIFYING','NEEDS_HUMAN')",
		"idx_node_ended":                    "state IN ('RESOLVED','EXPIRED','SUPERSEDED')",
		"idx_autonomy_live":                 "kind='gpu-autonomy-plan' AND state NOT IN ('RolledBack','Expired')",
		"idx_health_queued":                 "kind='health-check-run' AND state='queued'",
		"idx_actions_outstanding":           "state IN ('pending','leased')",
		"idx_audit_action":                  "",
		"idx_audit_entered":                 "from_state<>to_state",
		"idx_audit_authorised":              "to_state='EXECUTING' AND from_state<>'EXECUTING'",
		"idx_audit_replacement":             "dry_run=0 AND result IN (\n        'step-start: platform.replace_node', 'executing platform.replace_node',\n        'step-outcome: executing platform.replace_node', 'step-outcome: unknown platform.replace_node'\n    )",
		"idx_job_checkpoint":                "kind='checkpoint'",
	}
	where := regexp.MustCompile(`(?i)\bWHERE\b`)
	names := storetest.ReconcileIndexes()
	if len(names) != len(want) {
		t.Fatalf("got %d index names, want %d", len(names), len(want))
	}
	for _, name := range names {
		var definition string
		if err := s.sqlDB.QueryRow("SELECT sql FROM sqlite_master WHERE type='index' AND name=?", name).Scan(&definition); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var got string
		if loc := where.FindStringIndex(definition); loc != nil {
			got = strings.TrimSpace(definition[loc[1]:])
		}
		if predicate, ok := want[name]; !ok || got != predicate {
			t.Errorf("%s: WHERE %q, want %q", name, got, predicate)
		}
	}
}
