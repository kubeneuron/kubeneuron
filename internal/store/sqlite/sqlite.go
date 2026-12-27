// SPDX-License-Identifier: Apache-2.0

// Package sqlite is the default Store implementation, backed by SQLite in
// WAL mode via the pure-Go modernc.org/sqlite driver (no cgo, single static
// binary). All query, lease, and outbox logic lives in the shared sqlcore
// engine; this package owns opening, pragmas, migrations, and backup.
package sqlite

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
)

// Store implements store.Store on SQLite via the shared sqlcore engine.
type Store struct {
	*sqlcore.Core
	sqlDB *sql.DB
	path  string
	// snapshotMu orders the backups in progress, counted in snapshots,
	// against the checkpoint after a prune.
	snapshotMu sync.Mutex
	snapshots  int
	// head is the newest migration applied when the store opened.
	head int
	// appliedFull is set when the store opened with no recorded schema
	// version and applied every migration.
	appliedFull bool
}

// PruneStats re-exports the shared retention statistics type.
type PruneStats = sqlcore.PruneStats

var _ store.Store = (*Store)(nil)
var _ store.RestorativeActionClaimer = (*Store)(nil)
var _ store.ActiveActionLeaseInspector = (*Store)(nil)
var _ store.ActiveActionLeaseLister = (*Store)(nil)
var _ store.PendingActionCanceller = (*Store)(nil)
var _ store.UnheldActionCanceller = (*Store)(nil)
var _ store.EventSink = (*Store)(nil)
var _ store.EventOutbox = (*Store)(nil)
var _ store.AcceleratorReportStore = (*Store)(nil)
var _ store.OperationalStore = (*Store)(nil)
var _ store.OperationalTransactionalStore = (*Store)(nil)
var _ store.ImpactPreviewStore = (*Store)(nil)
var _ store.ApprovalNotificationStore = (*Store)(nil)
var _ store.SchemaChecker = (*Store)(nil)

// ts keeps package-internal tests readable; the canonical helper lives in
// sqlcore.
func ts(t time.Time) string { return sqlcore.TS(t) }

// checkpoint runs after a prune. A TRUNCATE checkpoint waits for every
// reader, and a backup reads the database for as long as its snapshot takes,
// while the checkpoint holds the store's only connection. So while a backup
// is in progress the checkpoint is PASSIVE: it copies back what it can
// without waiting, and the next prune truncates the WAL.
func (s *Store) checkpoint(ctx context.Context, db *sql.DB) error {
	s.snapshotMu.Lock()
	defer s.snapshotMu.Unlock()
	mode := "TRUNCATE"
	if s.snapshots > 0 {
		mode = "PASSIVE"
	}
	if _, err := db.ExecContext(ctx, `PRAGMA wal_checkpoint(`+mode+`)`); err != nil {
		return fmt.Errorf("checkpoint WAL after prune: %w", err)
	}
	return nil
}

// sqliteURI is the file: URI that opens the database at path with query.
// SQLite decodes %XX escapes in a URI's path and ends the path at the first
// '?' or '#', so the path is escaped: a store whose path holds one of them,
// or a space, opens at that path. An absolute path gets an empty authority,
// file:///path; a relative path and ":memory:" stay as they are.
func sqliteURI(path, query string) string {
	escaped := (&url.URL{Path: path}).EscapedPath()
	if strings.HasPrefix(escaped, "/") {
		escaped = "//" + escaped
	}
	return "file:" + escaped + "?" + query
}

//go:embed migrations
var migrationsFS embed.FS

// Open opens (creating if needed) the SQLite database at path and applies
// pending migrations. Use ":memory:" for tests. When a pending migration
// needs more free space than the volume has, Open returns a
// *NotEnoughSpaceError and applies none.
func Open(path string) (*Store, error) { return open(path, volumeFreeSpace) }

// NotEnoughSpaceError says that the volume of the database has less free
// space than a pending migration needs. Nothing has been migrated.
type NotEnoughSpaceError struct {
	// Schema is the version recorded before checking space.
	Schema int
	// Need and Free are in bytes.
	Need, Free uint64
}

func (e *NotEnoughSpaceError) Error() string {
	return fmt.Sprintf("not enough free space to migrate the store: the migration needs about %d bytes, the volume has %d free", e.Need, e.Free)
}

func open(path string, free func(dir string) (uint64, error)) (*Store, error) {
	// synchronous(FULL) is explicit, not left to driver defaults: this store
	// is the durable authority for incidents, audit, and action leases, and
	// its crash-safety claims assume fsync-on-commit.
	dsn := sqliteURI(path, "_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// SQLite allows a single writer; serialize access at the pool level.
	db.SetMaxOpenConns(1)
	var syncMode int
	if err := db.QueryRow(`PRAGMA synchronous`).Scan(&syncMode); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("verify synchronous pragma: %w", err)
	}
	if syncMode < 2 { // 2 = FULL
		_ = db.Close()
		return nil, fmt.Errorf("synchronous pragma is %d, want FULL (2)", syncMode)
	}
	s := &Store{sqlDB: db, path: path}
	s.Core = sqlcore.NewCore(db, nil, s.checkpoint)
	if err := s.migrate(free); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// migrate applies embedded migrations that are newer than the recorded
// schema version. Each migration runs in its own transaction and is recorded
// in schema_version, so statements are executed exactly once per database —
// future ALTER TABLE migrations must not be re-run against an up-to-date
// schema. When one of them builds indexes, the free space on the volume is
// checked before any is applied, so a refusal leaves the recorded version
// alone. A previous attempt may already have committed some migrations.
func (s *Store) migrate(free func(dir string) (uint64, error)) error {
	if _, err := s.sqlDB.Exec(`CREATE TABLE IF NOT EXISTS schema_version (
		version    INTEGER PRIMARY KEY,
		applied_at TEXT NOT NULL
	)`); err != nil {
		return fmt.Errorf("creating schema_version: %w", err)
	}
	var current int
	if err := s.sqlDB.QueryRow(`SELECT COALESCE(MAX(version), 0) FROM schema_version`).Scan(&current); err != nil {
		return err
	}
	if current == 0 {
		// Databases created before schema_version existed already contain the
		// 0001 schema (every statement there is IF NOT EXISTS); baseline them
		// instead of assuming an empty database.
		var n int
		if err := s.sqlDB.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='incidents'`).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			if _, err := s.sqlDB.Exec(`INSERT INTO schema_version (version, applied_at) VALUES (1, ?)`, ts(time.Now())); err != nil {
				return err
			}
			current = 1
		}
	}
	start := current
	names, err := fs.Glob(migrationsFS, "migrations/*.sql")
	if err != nil {
		return err
	}
	sort.Strings(names)
	// Refuse databases from a newer binary: this build cannot know what a
	// future migration changed, and writing through an older schema
	// understanding could corrupt data the newer binary depends on.
	if len(names) > 0 {
		newest, err := migrationVersion(names[len(names)-1])
		if err != nil {
			return err
		}
		if current > newest {
			return fmt.Errorf("database schema version %d is newer than this binary's %d; upgrade the binary instead of downgrading the store", current, newest)
		}
	}
	// Refuse before the first pending migration, even when several build
	// indexes. A new database has no rows to index.
	if current > 0 && current < 48 && s.path != ":memory:" {
		if err := s.checkFreeSpace(current, free); err != nil {
			return err
		}
	}
	for _, name := range names {
		version, err := migrationVersion(name)
		if err != nil {
			return err
		}
		if version <= current {
			continue
		}
		sqlText, err := fs.ReadFile(migrationsFS, name)
		if err != nil {
			return err
		}
		tx, err := s.sqlDB.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(string(sqlText)); err != nil {
			_ = tx.Rollback()
			return s.migrationFailure(current, version, fmt.Errorf("migration %s: %w", name, err))
		}
		if _, err := tx.Exec(`INSERT INTO schema_version (version, applied_at) VALUES (?, ?)`, version, ts(time.Now())); err != nil {
			_ = tx.Rollback()
			return s.migrationFailure(current, version, fmt.Errorf("recording migration %s: %w", name, err))
		}
		if err := tx.Commit(); err != nil {
			return s.migrationFailure(current, version, fmt.Errorf("committing migration %s: %w", name, err))
		}
		current = version
	}
	s.head = current
	s.appliedFull = start == 0 && current > 0
	return nil
}

// RollbackError reports the version still recorded after a failed migration.
// Earlier migrations in the same start may already have committed.
type RollbackError struct {
	Schema, Migration int
	Err               error
}

func (e *RollbackError) Error() string { return e.Err.Error() }
func (e *RollbackError) Unwrap() error { return e.Err }

// SQLite can roll back on its own when a write fails. Check the committed
// version from another connection even if Rollback or Commit returned an
// error. The migration and its version row share a single transaction.
func (s *Store) migrationFailure(before, migration int, cause error) error {
	var driverErr *sqlite.Error
	if errors.As(cause, &driverErr) && driverErr.Code()&0xff == sqlite3.SQLITE_FULL {
		cause = fmt.Errorf("SQLITE_FULL: %w", cause)
	}
	if s.path == ":memory:" || s.path == "" {
		return cause
	}
	db, err := sql.Open("sqlite", sqliteURI(s.path, "mode=ro"))
	if err != nil {
		return fmt.Errorf("%w; checking schema after failure: %w", cause, err)
	}
	defer func() { _ = db.Close() }()
	var recorded int
	if err := db.QueryRow("SELECT COALESCE(MAX(version), 0) FROM schema_version").Scan(&recorded); err != nil {
		return fmt.Errorf("%w; checking schema after failure: %w", cause, err)
	}
	if recorded != before {
		return fmt.Errorf("%w; found schema %04d after failure", cause, recorded)
	}
	return &RollbackError{Schema: recorded, Migration: migration, Err: cause}
}

// AppliedFullSchema reports whether Open found no recorded schema version
// and applied the full schema, as on a database without the workflow tables.
func (s *Store) AppliedFullSchema() bool { return s.appliedFull }

// CheckSchema reads the newest applied migration. It creates nothing: a
// database emptied under the running store answers ErrNoTables.
func (s *Store) CheckSchema(ctx context.Context) error {
	var found sql.NullInt64
	if err := s.sqlDB.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_version`).Scan(&found); err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return store.ErrNoTables
		}
		return err
	}
	if int(found.Int64) != s.head {
		return &store.SchemaHeadError{Found: int(found.Int64), Opened: s.head}
	}
	return nil
}

// migrationVersion extracts the numeric prefix of a migration filename,
// e.g. "migrations/0002_foo.sql" -> 2.
func migrationVersion(name string) (int, error) {
	base := path.Base(name)
	prefix, _, ok := strings.Cut(base, "_")
	if !ok {
		return 0, fmt.Errorf("migration %s: name must be <version>_<description>.sql", name)
	}
	v, err := strconv.Atoi(prefix)
	if err != nil || v <= 0 {
		return 0, fmt.Errorf("migration %s: invalid version prefix %q", name, prefix)
	}
	return v, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.sqlDB.Close() }

// BackupTo writes a transactionally consistent snapshot of the database to
// destPath via VACUUM INTO: the database as it was when the snapshot began.
// The snapshot reads on a connection of its own, so the store's only
// connection stays free for the writes that arrive meanwhile; in WAL mode a
// reader does not hold them up. destPath must not exist; the caller owns
// cleanup of the produced file. Ending ctx interrupts the snapshot.
func (s *Store) BackupTo(ctx context.Context, destPath string) error {
	if s.path == ":memory:" {
		// Another connection would open a database of its own.
		return vacuumInto(ctx, s.sqlDB, destPath)
	}
	s.snapshotMu.Lock()
	s.snapshots++
	s.snapshotMu.Unlock()
	defer func() {
		s.snapshotMu.Lock()
		s.snapshots--
		s.snapshotMu.Unlock()
	}()
	return snapshotInto(ctx, s.path, destPath)
}

// snapshotInto runs VACUUM INTO on a read-only connection to the database
// at path, opened for this snapshot alone.
func snapshotInto(ctx context.Context, path, destPath string) error {
	db, err := sql.Open("sqlite", sqliteURI(path, "mode=ro&_pragma=busy_timeout(5000)"))
	if err != nil {
		return fmt.Errorf("open the snapshot connection: %w", err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	return vacuumInto(ctx, db, destPath)
}

func vacuumInto(ctx context.Context, db *sql.DB, destPath string) error {
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, destPath); err != nil {
		return fmt.Errorf("vacuum into backup: %w", err)
	}
	return nil
}
