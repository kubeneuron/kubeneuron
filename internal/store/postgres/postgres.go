// SPDX-License-Identifier: Apache-2.0

// Package postgres is the production Store implementation for HA
// controllers. All query, lease, and outbox logic lives in the shared
// sqlcore engine; this package owns connection setup and migrations.
// Backups use pg_dump/PITR (documented in operations), not the SQLite
// snapshot endpoint.
package postgres

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
)

// migrationsFS holds the migrations, which every replica applies in Open,
// before the leader election: in a rolling upgrade the new controller
// migrates the store while the previous one still leads and writes to it.
// So a migration keeps the store usable by the release before it. It only
// adds tables, indexes, and columns that are nullable or have a default; it
// does not drop or rename a table or a column, change a column's type, or
// change what existing values mean. TestMigrationsOnlyAdd checks the forms
// it can see.
//
//go:embed migrations
var migrationsFS embed.FS

// Store implements store.Store on PostgreSQL via the shared sqlcore engine.
type Store struct {
	*sqlcore.Core
	sqlDB *sql.DB
	// head is the newest migration applied when the store opened.
	head int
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

// Open connects to PostgreSQL at dsn and applies pending migrations. The
// caller owns DSN secrecy (pass it via file/secret, never argv).
func Open(ctx context.Context, dsn string) (*Store, error) {
	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	config, err := pinnedConfig(pingCtx, dsn)
	if err != nil {
		return nil, err
	}
	db := stdlib.OpenDB(*config)
	db.SetMaxOpenConns(16)
	db.SetMaxIdleConns(4)
	db.SetConnMaxLifetime(time.Hour)
	if err := db.PingContext(pingCtx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("postgres ping: %w", err)
	}
	s := &Store{Core: sqlcore.NewCore(db, sqlcore.RebindQuestion, nil), sqlDB: db}
	// PostgreSQL allows concurrent claimers; skip rows another worker has
	// locked so outbox workers claim distinct events in parallel. SQLite leaves
	// this empty and relies on its single writer connection.
	s.SkipLocked = " FOR UPDATE SKIP LOCKED"
	// One action claim per node at a time (A8): see sqlcore.Core.NodeLock.
	s.NodeLock = "SELECT pg_advisory_xact_lock(hashtext(?))"
	// A decision locks its incident's row: see sqlcore.Core.RowLock.
	s.RowLock = " FOR UPDATE"
	if err := s.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// ErrNoSchema is Open's answer when the connection resolves new tables to no
// schema: none on its search_path exists or can be used by its role.
var ErrNoSchema = errors.New("postgres: no schema on the connection's search_path exists or can be used by its role")

// pinnedConfig connects once and returns that connection's configuration
// with search_path set to the one schema the connection resolves tables to.
// Every connection of the pool then uses that schema: a search_path given to
// the role or the database later, or a schema named like the role created
// later, takes effect only at the next Open, not on connections the pool
// opens meanwhile.
func pinnedConfig(ctx context.Context, dsn string) (*pgx.ConnConfig, error) {
	probe, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, err
	}
	defer func() { _ = probe.Close() }()
	conn, err := probe.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("postgres ping: %w", err)
	}
	defer func() { _ = conn.Close() }()
	var config *pgx.ConnConfig
	var schema sql.NullString
	if err := conn.Raw(func(driverConn any) error {
		c, ok := driverConn.(*stdlib.Conn)
		if !ok {
			return fmt.Errorf("unexpected driver connection %T", driverConn)
		}
		config = c.Conn().Config()
		return c.Conn().QueryRow(ctx, `SELECT current_schema()`).Scan(&schema)
	}); err != nil {
		return nil, fmt.Errorf("reading the connection's schema: %w", err)
	}
	if !schema.Valid {
		return nil, ErrNoSchema
	}
	if config.RuntimeParams == nil {
		config.RuntimeParams = map[string]string{}
	}
	config.RuntimeParams["search_path"] = pgx.Identifier{schema.String}.Sanitize()
	return config, nil
}

// Close closes the connection pool.
func (s *Store) Close() error { return s.sqlDB.Close() }

// Ping checks that the database answers.
func (s *Store) Ping(ctx context.Context) error { return s.sqlDB.PingContext(ctx) }

// undefinedTable is PostgreSQL's SQLSTATE for a missing relation.
const undefinedTable = "42P01"

// CheckSchema reads the newest applied migration. It creates nothing: a
// database emptied under the running store answers ErrNoTables.
func (s *Store) CheckSchema(ctx context.Context) error {
	var found sql.NullInt64
	if err := s.sqlDB.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_version`).Scan(&found); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == undefinedTable {
			return store.ErrNoTables
		}
		return err
	}
	if int(found.Int64) != s.head {
		return &store.SchemaHeadError{Found: int(found.Int64), Opened: s.head}
	}
	return nil
}

// migrate applies embedded migrations newer than the recorded schema
// version, one transaction each, and refuses databases written by a newer
// binary — the same contract as the SQLite store.
func (s *Store) migrate(ctx context.Context) error {
	// A session advisory lock serializes concurrent starts (two controller
	// replicas racing on first boot).
	const migrationLock = 762_804_291
	lockConn, err := s.sqlDB.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = lockConn.Close() }()
	if _, err := lockConn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, migrationLock); err != nil {
		return fmt.Errorf("acquire migration lock: %w", err)
	}
	defer func() {
		_, _ = lockConn.ExecContext(ctx, `SELECT pg_advisory_unlock($1)`, migrationLock)
	}()

	if _, err := s.sqlDB.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_version (
		version    INTEGER PRIMARY KEY,
		applied_at TEXT NOT NULL
	)`); err != nil {
		return fmt.Errorf("creating schema_version: %w", err)
	}
	var current int
	if err := s.sqlDB.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(version), 0) FROM schema_version`).Scan(&current); err != nil {
		return err
	}
	names, err := fs.Glob(migrationsFS, "migrations/*.sql")
	if err != nil {
		return err
	}
	sort.Strings(names)
	if len(names) > 0 {
		newest, err := migrationVersion(names[len(names)-1])
		if err != nil {
			return err
		}
		if current > newest {
			return fmt.Errorf("database schema version %d is newer than this binary's %d; upgrade the binary instead of downgrading the store", current, newest)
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
		tx, err := s.sqlDB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, string(sqlText)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("migration %s: %w", name, err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO schema_version (version, applied_at) VALUES ($1, $2)`,
			version, sqlcore.TS(time.Now())); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("recording migration %s: %w", name, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("committing migration %s: %w", name, err)
		}
		current = version
	}
	s.head = current
	return nil
}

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
