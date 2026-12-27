// SPDX-License-Identifier: Apache-2.0

package sqlite

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
)

// Each row describes one index built on an existing table. Count the
// entries before migrating, on the schema the caller still has. A column
// added later with an empty default contributes no bytes. For flags filled
// by a later migration count every possible match. All SQL is fixed here.
type indexBuild struct {
	version, since         int
	table, keys, predicate string
}

func pendingBuilds(current int) []indexBuild {
	ended := "coalesce(nullif(resolved_at,''),updated_at)"
	if current >= 2 {
		ended = "coalesce(nullif(resolved_at,''),nullif(state_changed_at,''),updated_at)"
	}
	unsettled := "remove_first<>'null'"
	if current >= 46 {
		unsettled = "remove_first_unsettled=1"
	}
	const provider = "coalesce(json_extract(cloud_identity,'$.provider_id'),'')"
	const successor = "octet_length(coalesce(json_extract(successor,'$.pool'),'')) + octet_length(" + provider + ")"
	const removal = "octet_length(coalesce(json_extract(remove_first,'$.pool'),'')) + octet_length(" + provider + ")"
	return []indexBuild{
		{39, 1, "nodes", "0", ""},
		{40, 35, "incidents", "octet_length(id)", "remove_first_open=1"},
		{42, 1, "events", "octet_length(timestamp)", ""},
		{42, 6, "event_outbox", "octet_length(state)+octet_length(updated_at)", "state IN ('done','dead')"},
		{42, 4, "actions", "octet_length(state)+octet_length(updated_at)", "state IN ('done','dead','cancelled')"},
		{42, 4, "actions", "octet_length(incident_id)", ""},
		{42, 1, "incidents", "octet_length(state)+octet_length(updated_at)", "state IN ('RESOLVED','EXPIRED','SUPERSEDED')"},
		{42, 1, "approvals", "octet_length(incident_id)", ""},

		{48, 43, "incidents", successor, "successor_notice_pending=1"},
		{48, 30, "incidents", successor, "successor_open=1"},
		{48, 35, "incidents", removal, "remove_first_open=1"},
		{48, 35, "incidents", removal, unsettled},
		{48, 26, "incidents", "octet_length(node)+octet_length(coalesce(json_extract(cloud_identity,'$.node_uid'),''))", "dry_run=0 AND cloud_identity<>'null'"},
		{48, 35, "incidents", "octet_length(node)+octet_length(coalesce(json_extract(remove_first,'$.delete_target.node_uid'),''))", "dry_run=0 AND remove_first<>'null'"},
		{48, 1, "incidents", "octet_length(node)+octet_length(state)+octet_length(class)", "state NOT IN ('RESOLVED','EXPIRED','SUPERSEDED')"},
		{48, 1, "incidents", "octet_length(class)+octet_length(opened_at)+octet_length(id)", "class='cloud-interruption'"},
		{48, 1, "incidents", "octet_length(node)+octet_length(" + ended + ")", "state IN ('RESOLVED','EXPIRED','SUPERSEDED')"},
		{48, 21, "operational_resources", "octet_length(created_at)+octet_length(id)", "kind='gpu-autonomy-plan' AND state NOT IN ('RolledBack','Expired')"},
		{48, 21, "operational_resources", "octet_length(created_at)+octet_length(id)", "kind='health-check-run' AND state='queued'"},
		{48, 4, "actions", "octet_length(id)", "state IN ('pending','leased')"},
		{48, 1, "audit_log", "octet_length(incident_id)+octet_length(substr(action,1,64))", ""},
		{48, 1, "audit_log", "octet_length(incident_id)+octet_length(to_state)", "from_state<>to_state"},
		{48, 1, "audit_log", "octet_length(incident_id)+octet_length(substr(actor,1,128))+octet_length(time)", "to_state='EXECUTING' AND from_state<>'EXECUTING'"},
		{48, 1, "audit_log", "octet_length(incident_id)", "dry_run=0 AND result IN ('step-start: platform.replace_node','executing platform.replace_node','step-outcome: executing platform.replace_node','step-outcome: unknown platform.replace_node')"},
		{48, 33, "training_checkpoint_facts", "octet_length(incident_id)+octet_length(job_uid)+29", "kind='checkpoint'"},
	}
}

// Measure the key widths in bytes on the actual rows. In particular the
// actor prefix is 128 characters, which can take 512 bytes, and a node UID
// has no SQL width limit. Reserve 40 bytes per cell for the record header,
// integer keys, rowid, offsets and child pointer. Allow half-full pages,
// plus a whole overflow page for a cell near SQLite's quarter-page limit.
func (s *Store) indexBytes(b indexBuild, page uint64) (uint64, error) {
	q := "SELECT 40+" + b.keys + " AS width FROM " + b.table
	if b.predicate != "" {
		q += " WHERE " + b.predicate
	}
	var size uint64
	err := s.sqlDB.QueryRow("SELECT coalesce(sum(2*width + CASE WHEN width>=? THEN ? ELSE 0 END),0) FROM ("+q+")", page/5, page).Scan(&size)
	if err != nil {
		return 0, fmt.Errorf("counting entries for migration %04d on %s: %w", b.version, b.table, err)
	}
	return size, nil
}

func (s *Store) migrationSpace(current int) (uint64, error) {
	var pages, page uint64
	if err := s.sqlDB.QueryRow("PRAGMA freelist_count").Scan(&pages); err != nil {
		return 0, fmt.Errorf("reading reusable pages: %w", err)
	}
	if err := s.sqlDB.QueryRow("PRAGMA page_size").Scan(&page); err != nil {
		return 0, fmt.Errorf("reading page size: %w", err)
	}
	var size uint64
	for _, name := range []string{s.path, s.path + "-wal"} {
		info, err := os.Stat(name)
		if errors.Is(err, fs.ErrNotExist) && name != s.path {
			continue
		}
		if err != nil {
			return 0, err
		}
		size += uint64(info.Size())
	}
	// Keep the earlier minimum, excluding reusable pages. Count the
	// indexes in addition when older migrations still update rows.
	minimum := (size - min(size, pages*page)) / 2
	// Root pages, schema changes, short last pages and WAL frame headers.
	build := 128 * page
	for _, b := range pendingBuilds(current) {
		if b.version <= current || current < b.since {
			continue
		}
		n, err := s.indexBytes(b, page)
		if err != nil {
			return 0, err
		}
		if n > (math.MaxUint64-minimum)/3-build {
			return 0, errors.New("migration space exceeds the byte counter")
		}
		build += n
	}
	// Allow for the file, its WAL and temporary sort files together.
	if current < 47 {
		return minimum + 3*build, nil
	}
	return max(minimum, 3*build), nil
}

func (s *Store) checkFreeSpace(current int, free func(string) (uint64, error)) error {
	need, err := s.migrationSpace(current)
	if err != nil {
		return fmt.Errorf("checking migration space: %w", err)
	}
	available, err := free(filepath.Dir(s.path))
	if err != nil {
		return fmt.Errorf("reading free space on the store volume: %w", err)
	}
	if available < need {
		return &NotEnoughSpaceError{Schema: current, Need: need, Free: available}
	}
	return nil
}
