// SPDX-License-Identifier: Apache-2.0

// Package sqlcore is the dialect-shared implementation of the KubeNeuron
// store: every query, lease, and outbox rule lives here exactly once, and
// the SQLite and PostgreSQL packages supply only open/migrate/dialect glue.
// SQL stays in the portable subset both engines execute identically
// (ON CONFLICT, RETURNING, TEXT timestamps).
package sqlcore

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/auditrows"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// DBTX is the subset of *sql.DB and *sql.Tx the Queries need, so every
// statement can run either standalone or inside a transaction.
type DBTX interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Queries holds every statement implementation over a DBTX.
type Queries struct {
	// Postgres selects the expression indexes of PostgreSQL migration 0039.
	Postgres bool
	db       DBTX
}

// rebindDB rewrites placeholders for the dialect before delegating; the
// identity function serves engines that accept '?' natively.
type rebindDB struct {
	inner  DBTX
	rebind func(string) string
}

func (r rebindDB) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	return r.inner.ExecContext(ctx, r.rebind(q), args...)
}
func (r rebindDB) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	return r.inner.QueryContext(ctx, r.rebind(q), args...)
}
func (r rebindDB) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	return r.inner.QueryRowContext(ctx, r.rebind(q), args...)
}

// Core is the engine-shared store implementation. Checkpoint is the
// dialect's post-prune maintenance hook (WAL checkpoint on SQLite; a no-op
// on PostgreSQL).
type Core struct {
	Queries
	SQL        *sql.DB
	rebind     func(string) string
	Checkpoint func(ctx context.Context, db *sql.DB) error
	// SkipLocked is the dialect's row-locking clause appended to the
	// event-outbox candidate select and to the picks of a retention pass:
	// " FOR UPDATE SKIP LOCKED" on PostgreSQL, empty on SQLite (whose single
	// writer connection already serializes claimers). It lets concurrent
	// outbox workers lock and claim distinct rows in parallel instead of all
	// contending on the single oldest row, and a retention pass leave a row a
	// writer holds for later instead of waiting for it. It is
	// deliberately NOT used for the action queue, whose "at most one unexpired
	// lease per node" invariant requires every claimer to converge on the same
	// row rather than fan out to sibling actions of the same node.
	SkipLocked string
	// NodeLock is the dialect's per-node lock taken, inside one transaction,
	// before an action claim: "SELECT pg_advisory_xact_lock(hashtext(?))" on
	// PostgreSQL, empty on SQLite (whose single writer connection already
	// serializes claimers). Under READ COMMITTED the claim's "no lease is held
	// on this node" check reads the statement's snapshot, so two claimers that
	// pick different rows of one node (the restorative claim and the plain
	// claim) both saw no lease and both won. Serializing claims per node makes
	// the second one see the first one's committed lease.
	NodeLock string
	// RowLock is the dialect's clause that locks a selected row for the
	// transaction: " FOR UPDATE" on PostgreSQL, empty on SQLite (whose single
	// writer connection already serializes writers). A decision locks its
	// incident's row, so a state change either commits before the decision
	// reads the state or waits for the decision to commit.
	RowLock string
	// CloudNodeUID extracts the optional node UID from cloud_identity, stored as JSON text.
	CloudNodeUID string
	// PruneBatches sizes the batches of a retention pass.
	PruneBatches PruneBatches
}

// MaxActionAttempts caps how many leases one action may be issued before it is
// dead-lettered. A poison action — repeatedly claimed, never completed (a
// crash loop, or an incident a human already took over) — must stop re-entering
// the claimable pool on every lease expiry instead of retrying unboundedly.
const MaxActionAttempts = 8

// MaxEventAttempts caps how many leases one outbox event may be issued before
// it is dead-lettered, mirroring MaxActionAttempts for the action queue. A
// deterministically-failing ("poison") event must stop re-leasing forever and
// aborting each drain batch; past the budget it leaves the claimable pool.
const MaxEventAttempts = 8

// executingIncidentState is the only incident state in which an action of an
// incident is handed to an agent. Such an action is queued by the step that
// the incident runs in EXECUTING, and only that step waits for its result.
// Once the incident has left EXECUTING, whether the step was rejected,
// expired, escalated, quarantined or resolved by hand, an action of it that no
// agent holds is not handed out: an agent that asks for work later would
// otherwise run a step that nothing waits for. The transition out of
// EXECUTING cancels such actions; this guard also covers an action whose lease
// ends after that transition. The join is on incident_id, so an action with no
// matching incident row (unstamped) stays claimable.
const executingIncidentState = `'EXECUTING'`

// healthCheckRunOfCandidate is the ID of the health-check run whose
// diagnostic the action row aliased candidate would be. A health check queues
// its diagnostic under the run's own ID; before that ID was made one path
// segment it queued it under "healthcheck/<run ID>", and a store written by an
// earlier controller can still hold such rows. A run ID never contains a slash.
const healthCheckRunOfCandidate = `CASE WHEN substr(candidate.id, 1, 12)='healthcheck/' THEN substr(candidate.id, 13) ELSE candidate.id END`

// NewCore wires a Core over db. rebind may be nil for engines that accept
// '?' placeholders natively; checkpoint may be nil for engines that need no
// post-prune maintenance.
func NewCore(db *sql.DB, rebind func(string) string, checkpoint func(ctx context.Context, db *sql.DB) error) *Core {
	if rebind == nil {
		rebind = func(q string) string { return q }
	}
	if checkpoint == nil {
		checkpoint = func(context.Context, *sql.DB) error { return nil }
	}
	return &Core{
		Queries:      Queries{db: rebindDB{inner: db, rebind: rebind}},
		SQL:          db,
		rebind:       rebind,
		Checkpoint:   checkpoint,
		CloudNodeUID: "json_extract(cloud_identity, '$.node_uid')",
	}
}

// transaction adds operations that require a single transaction to Queries.
type transaction struct {
	Queries
	nodeLock, rowLock string
}

func (c *Core) txQueries(tx *sql.Tx) *transaction {
	return &transaction{Queries: Queries{db: c.wrap(tx), Postgres: c.Postgres}, nodeLock: c.NodeLock, rowLock: c.RowLock}
}

// wrap applies the dialect rebind to direct transaction statements.
func (c *Core) wrap(tx *sql.Tx) DBTX { return rebindDB{inner: tx, rebind: c.rebind} }

// TS formats a timestamp the way every table stores it.
func TS(t time.Time) string { return ts(t) }

// RebindQuestion converts '?' placeholders to PostgreSQL's $1..$N. The
// shared queries contain no literal question marks inside SQL strings.
func RebindQuestion(q string) string {
	var b strings.Builder
	n := 0
	for i := 0; i < len(q); i++ {
		if q[i] == '?' {
			n++
			fmt.Fprintf(&b, "$%d", n)
			continue
		}
		b.WriteByte(q[i])
	}
	return b.String()
}

func (c *Core) WithTx(ctx context.Context, fn func(store.Tx) error) error {
	tx, err := c.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(c.txQueries(tx)); err != nil {
		if rbErr := tx.Rollback(); rbErr != nil && rbErr != sql.ErrTxDone {
			return fmt.Errorf("%w (rollback failed: %w)", err, rbErr)
		}
		return err
	}
	return tx.Commit()
}

// WithOperationalTx runs fn over the shared Queries scoped to one
// transaction, so an idempotency claim, a resource insert or version-guarded
// update, and the hash-chained audit appends either all commit or all roll
// back. The transaction-scoped Queries carry the dialect placeholder rebind
// exactly like the standalone ones, and the audit head fence inside
// Queries.AppendOperationalAudit keeps its meaning: a second append in the
// same transaction chains onto the first (it reads the head row this
// transaction advanced), and a rollback restores the head to the last
// committed event so the chain never points at a discarded child. On
// PostgreSQL a concurrent writer of the same head or resource row blocks on
// the row lock and, once this transaction commits, sees the advanced version
// and fails closed with ErrOperationalConflict instead of forking the chain.
//
// A single-connection engine (SQLite) serializes on the transaction, so fn
// must issue every statement through the Tx it is given and never through the
// store itself.
func (c *Core) WithOperationalTx(ctx context.Context, fn func(store.OperationalTx) error) error {
	if fn == nil {
		return fmt.Errorf("operational transaction: callback is required")
	}
	tx, err := c.SQL.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin operational transaction: %w", err)
	}
	if err := fn(c.txQueries(tx)); err != nil {
		if rbErr := tx.Rollback(); rbErr != nil && rbErr != sql.ErrTxDone {
			return fmt.Errorf("%w (rollback failed: %w)", err, rbErr)
		}
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit operational transaction: %w", err)
	}
	return nil
}

// AppendOperationalAudit serializes one per-resource hash-chain append in a
// transaction.  Operational resources are allowed on PostgreSQL HA stores;
// a plain read-last-hash/insert sequence would let two writers fork the same
// chain, so the Query implementation advances a conditional head row before
// inserting the event.  Keeping the whole operation in one transaction also
// means a failed audit INSERT cannot leave a head that points at a nonexistent
// event.
func (c *Core) AppendOperationalAudit(ctx context.Context, event *types.OperationalAuditEvent) error {
	tx, err := c.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := c.txQueries(tx).AppendOperationalAudit(ctx, event); err != nil {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && rollbackErr != sql.ErrTxDone {
			return fmt.Errorf("%w (rollback failed: %w)", err, rollbackErr)
		}
		return err
	}
	return tx.Commit()
}

func (c *Core) SaveSafetyState(ctx context.Context, kind string, payload []byte) error {
	_, err := c.db.ExecContext(ctx,
		`INSERT INTO safety_state (kind, payload, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT(kind) DO UPDATE SET payload=excluded.payload, updated_at=excluded.updated_at`,
		kind, string(payload), ts(time.Now()))
	return err
}

// SaveSafetyStateWithAudit saves the safety state and appends its audit event
// in one transaction: neither is kept without the other.
func (c *Core) SaveSafetyStateWithAudit(ctx context.Context, kind string, payload []byte, event *types.OperationalAuditEvent) error {
	tx, err := c.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	_, err = c.wrap(tx).ExecContext(ctx,
		`INSERT INTO safety_state (kind, payload, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT(kind) DO UPDATE SET payload=excluded.payload, updated_at=excluded.updated_at`,
		kind, string(payload), ts(time.Now()))
	if err == nil {
		err = c.txQueries(tx).AppendOperationalAudit(ctx, event)
	}
	if err != nil {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && rollbackErr != sql.ErrTxDone {
			return fmt.Errorf("%w (rollback failed: %w)", err, rollbackErr)
		}
		return err
	}
	return tx.Commit()
}

// CreateSafetyState stores payload under kind unless a row of that kind
// exists, and returns the row's payload: payload when this call created it,
// the existing one otherwise. Concurrent callers all get the one that won.
func (c *Core) CreateSafetyState(ctx context.Context, kind string, payload []byte) ([]byte, error) {
	if _, err := c.db.ExecContext(ctx,
		`INSERT INTO safety_state (kind, payload, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT(kind) DO NOTHING`,
		kind, string(payload), ts(time.Now())); err != nil {
		return nil, err
	}
	stored, err := c.LoadSafetyState(ctx, kind)
	if err == nil && stored == nil {
		err = fmt.Errorf("safety state %q is missing after it was created", kind)
	}
	return stored, err
}

// ReplaceSafetyState stores payload under kind if the row still holds old,
// or, for a nil old, if there is no row of that kind, and reports whether it
// did: a caller that read the row before another one wrote it does not
// overwrite the newer payload.
func (c *Core) ReplaceSafetyState(ctx context.Context, kind string, old, payload []byte) (bool, error) {
	var res sql.Result
	var err error
	if old == nil {
		res, err = c.db.ExecContext(ctx,
			`INSERT INTO safety_state (kind, payload, updated_at) VALUES (?, ?, ?)
			 ON CONFLICT(kind) DO NOTHING`,
			kind, string(payload), ts(time.Now()))
	} else {
		res, err = c.db.ExecContext(ctx,
			`UPDATE safety_state SET payload=?, updated_at=? WHERE kind=? AND payload=?`,
			string(payload), ts(time.Now()), kind, string(old))
	}
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (c *Core) LoadSafetyState(ctx context.Context, kind string) ([]byte, error) {
	var payload string
	err := c.db.QueryRowContext(ctx,
		`SELECT payload FROM safety_state WHERE kind=?`, kind).Scan(&payload)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return []byte(payload), nil
}

func (q *Queries) execCount(ctx context.Context, query string, args ...any) (int64, error) {
	res, err := q.db.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// --- incidents ---

func (q *Queries) CreateIncident(ctx context.Context, inc *types.Incident) error {
	identity, err := json.Marshal(inc.CloudIdentity)
	if err != nil {
		return err
	}
	successor, err := json.Marshal(inc.Successor)
	if err != nil {
		return err
	}
	removeFirst, err := json.Marshal(inc.RemoveFirst)
	if err != nil {
		return err
	}
	accelerators, err := json.Marshal(inc.Accelerators)
	if err != nil {
		return err
	}
	stateChanged := inc.StateChangedAt
	if stateChanged.IsZero() {
		stateChanged = inc.OpenedAt
	}
	lastSignal := inc.LastSignalAt
	if lastSignal.IsZero() {
		lastSignal = inc.OpenedAt
	}
	_, err = q.db.ExecContext(ctx, `
		INSERT INTO incidents (id, node, gpu_uuid, gpu_index, pci_addr, class, state, playbook,
		                       step_index, attempt, dry_run, signals_seen, remediation_slot_held, approval_epoch,
		                       vendor, opened_at, updated_at, state_changed_at, version, cloud_identity,
		                       successor, successor_open, successor_notice_pending, successor_kept, remove_first, remove_first_open, remove_first_unsettled, accelerators, repair_node_uid, last_signal_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		inc.ID, inc.Target.Node, inc.Target.GPUUUID, inc.Target.GPUIndex,
		types.NormalizePCIAddress(inc.Target.PCIAddr),
		string(inc.Class), string(inc.State), inc.Playbook,
		inc.StepIndex, inc.Attempt, b2i(inc.DryRun), inc.SignalSeen, b2i(inc.RemediationSlotHeld), inc.ApprovalEpoch,
		string(inc.Vendor), ts(inc.OpenedAt), ts(inc.UpdatedAt), ts(stateChanged), inc.Version, string(identity),
		string(successor), b2i(inc.Successor.Open()), b2i(inc.Successor.FollowUp()), b2i(inc.Successor.Kept()), string(removeFirst), b2i(inc.RemoveFirst.Open()), b2i(inc.RemoveFirst.HoldsPool()), string(accelerators), inc.RepairNodeUID, ts(lastSignal))
	return err
}

// UpdateIncident persists inc under an optimistic-concurrency guard: it matches
// the row by id AND version and bumps the stored version, so a writer holding a
// stale snapshot cannot silently overwrite a row a concurrent writer advanced.
// A 0-row update is disambiguated: ErrNotFound when the row is gone, ErrConflict
// when it exists with a newer version. On success inc.Version is advanced to the
// value just persisted so the caller can keep writing without re-reading.
func (q *Queries) UpdateIncident(ctx context.Context, inc *types.Incident) error {
	identity, err := json.Marshal(inc.CloudIdentity)
	if err != nil {
		return err
	}
	successor, err := json.Marshal(inc.Successor)
	if err != nil {
		return err
	}
	removeFirst, err := json.Marshal(inc.RemoveFirst)
	if err != nil {
		return err
	}
	var resolved any
	if inc.ResolvedAt != nil {
		resolved = ts(*inc.ResolvedAt)
	}
	// A writer that does not know the last signal (a zero time) leaves the
	// column as it is; writing the zero time would anchor the quiet window on
	// nothing and bring back the recurrence a later write used to fake.
	lastSignal := ""
	if !inc.LastSignalAt.IsZero() {
		lastSignal = ts(inc.LastSignalAt)
	}
	res, err := q.db.ExecContext(ctx, `
		UPDATE incidents SET state=?, playbook=?, step_index=?, attempt=?, dry_run=?,
		                     signals_seen=?, remediation_slot_held=?, approval_epoch=?, vendor=?, updated_at=?, state_changed_at=?, resolved_at=?,
		                     version=version+1, cloud_identity=?, successor=?, successor_open=?, successor_notice_pending=?, successor_kept=?,
		                     remove_first=?, remove_first_open=?, remove_first_unsettled=?,
		                     last_signal_at=CASE WHEN ? = '' THEN last_signal_at ELSE ? END
		WHERE id=? AND version=?`,
		string(inc.State), inc.Playbook, inc.StepIndex, inc.Attempt, b2i(inc.DryRun),
		inc.SignalSeen, b2i(inc.RemediationSlotHeld), inc.ApprovalEpoch, string(inc.Vendor),
		ts(inc.UpdatedAt), ts(inc.StateChangedAt), resolved, string(identity),
		string(successor), b2i(inc.Successor.Open()), b2i(inc.Successor.FollowUp()), b2i(inc.Successor.Kept()), string(removeFirst), b2i(inc.RemoveFirst.Open()), b2i(inc.RemoveFirst.HoldsPool()), lastSignal, lastSignal, inc.ID, inc.Version)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// No row matched (id, version). Either the incident is gone or a
		// concurrent writer moved its version on; distinguish the two so the
		// caller can retry a conflict but surface a genuine disappearance.
		var current int
		switch err := q.db.QueryRowContext(ctx,
			`SELECT version FROM incidents WHERE id=?`, inc.ID).Scan(&current); {
		case err == sql.ErrNoRows:
			return store.ErrNotFound
		case err != nil:
			return err
		default:
			return store.ErrConflict
		}
	}
	inc.Version++
	return nil
}

// MarkApprovalNotified records that channel accepted the request of
// approval round epoch. It applies only while that round is still the
// incident's current one and adds the channel once. It neither checks nor
// bumps the version, because UpdateIncident never writes this column; two
// channels reporting at once are ordered by comparing the stored value.
func (q *Queries) MarkApprovalNotified(ctx context.Context, id string, epoch int, channel string) error {
	for range 5 {
		var current int
		var raw string
		err := q.db.QueryRowContext(ctx, `SELECT approval_epoch, approval_notified FROM incidents WHERE id=?`, id).Scan(&current, &raw)
		if err == sql.ErrNoRows {
			return store.ErrNotFound
		}
		if err != nil {
			return err
		}
		if current != epoch {
			return nil
		}
		var n types.ApprovalNotification
		if raw != "" {
			if err := json.Unmarshal([]byte(raw), &n); err != nil {
				return fmt.Errorf("decode incident approval notification: %w", err)
			}
		}
		if n.Epoch != epoch {
			n = types.ApprovalNotification{Epoch: epoch}
		}
		if slices.Contains(n.Channels, channel) {
			return nil
		}
		n.Channels = append(n.Channels, channel)
		encoded, err := json.Marshal(n)
		if err != nil {
			return err
		}
		res, err := q.db.ExecContext(ctx,
			`UPDATE incidents SET approval_notified=? WHERE id=? AND approval_epoch=? AND approval_notified=?`,
			string(encoded), id, epoch, raw)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			return nil
		}
	}
	return store.ErrConflict
}

func (q *Queries) GetIncident(ctx context.Context, id string) (*types.Incident, error) {
	row := q.db.QueryRowContext(ctx, incidentSelect+` WHERE id=?`, id)
	return scanIncident(row)
}

// openIncidentTail orders and clips every open-incident lookup. More than one
// row can match the coarsest of them (a node-scoped signal against several
// unattributed device incidents), and QueryRow would then pick an arbitrary
// one — so which incident a signal joined could differ between two identical
// calls. Oldest-first makes it the incident that has been waiting longest.
const openIncidentTail = ` AND state NOT IN ('RESOLVED','EXPIRED','SUPERSEDED') ORDER BY opened_at, id LIMIT 1`

// GetOpenIncident finds the non-terminal incident a signal belongs to, or
// ErrNotFound.
//
// The lookup is layered because a device has two possible identities and they
// do not always arrive together. A signal that carries a GPU UUID is matched
// on the UUID exactly as it always was; only if that finds nothing does the
// PCI address get a say. So the attributed path — the common one — is
// unchanged, and the PCI address can never redirect a signal that already
// names its device.
//
// The second layer is the one that was missing. A kernel fault that knocks a
// GPU off the bus names it only by PCI address, so its incident is opened
// unattributed; when the vendor tool resolves that same address to a real UUID
// seconds later, this returns that unattributed incident as a PROMOTION
// candidate (see PromoteIncidentTarget) instead of ErrNotFound. Without it the
// precise signal either opened a second incident or was thrown away, and the
// original incident stayed unattributed until the ladder had cordoned and
// drained the node and then refused its reset for want of a UUID.
//
// The candidate is restricted to rows with an EMPTY gpu_uuid. A row that
// already carries a different UUID for this PCI address is a device that was
// replaced, not the same device seen more precisely, and attaching a new GPU's
// fault to the old GPU's incident would point every later decision — reset
// target, holder check, evidence gate — at a device that is no longer there.
func (q *Queries) GetOpenIncident(ctx context.Context, target types.Target, class types.ProblemClass) (*types.Incident, error) {
	pci := types.NormalizePCIAddress(target.PCIAddr)
	if target.GPUUUID != "" {
		inc, err := scanIncident(q.db.QueryRowContext(ctx, incidentSelect+`
			WHERE node=? AND gpu_uuid=? AND class=?`+openIncidentTail,
			target.Node, target.GPUUUID, string(class)))
		if err != store.ErrNotFound || pci == "" {
			return inc, err
		}
		// No incident for this device's UUID, but this signal names a bus
		// address: an incident opened for that address before anything could
		// resolve it is this same physical device, and it is promotable.
		return scanIncident(q.db.QueryRowContext(ctx, incidentSelect+`
			WHERE node=? AND gpu_uuid='' AND pci_addr=? AND class=?`+openIncidentTail,
			target.Node, pci, string(class)))
	}
	if pci != "" {
		// An unattributed signal that names a bus address is matched on that
		// address, whether or not the incident has since been promoted off it.
		// Matching it on gpu_uuid='' instead is what merged two distinct
		// unattributed GPUs of one node into a single incident, and what would
		// now open a SECOND incident for a device whose incident had just been
		// promoted.
		inc, err := scanIncident(q.db.QueryRowContext(ctx, incidentSelect+`
			WHERE node=? AND pci_addr=? AND class=?`+openIncidentTail,
			target.Node, pci, string(class)))
		if err != store.ErrNotFound {
			return inc, err
		}
		// Nothing carries this address. Fall back to an incident that names no
		// device at all, which is what every row opened before this column
		// existed looks like: during an upgrade the recurrence of a fault whose
		// incident is already open must join it rather than open a duplicate
		// that cordons the same node twice. This is the pre-existing rule, and
		// it is reached only after the exact address has been ruled out, so it
		// can never win over a device-addressed incident.
		return scanIncident(q.db.QueryRowContext(ctx, incidentSelect+`
			WHERE node=? AND gpu_uuid='' AND pci_addr='' AND class=?`+openIncidentTail,
			target.Node, string(class)))
	}
	// A signal that names neither a UUID nor a bus address is node-scoped
	// (an alert, a manual trigger), and it must find a node-scoped incident —
	// one that names no device either.
	//
	// Constraining gpu_uuid alone was not that. Every PCI-only incident also
	// has an empty gpu_uuid, so a node alert joined the oldest same-class
	// DEVICE incident instead of opening its own: the node's fault then
	// advanced a ladder aimed at one card and could reset it, while the
	// node-scoped problem never got an incident at all. Rows written before
	// the column have pci_addr '', so the upgrade case still matches here.
	return scanIncident(q.db.QueryRowContext(ctx, incidentSelect+`
		WHERE node=? AND gpu_uuid='' AND pci_addr='' AND class=?`+openIncidentTail,
		target.Node, string(class)))
}

// PromoteIncidentTarget replaces an unattributed incident's device identity
// with the precise one a later signal carried, in the caller's transaction.
//
// This is the write the identity defect needed. An incident opened from a
// kernel fault can only be addressed by PCI address, and an empty GPU UUID is
// treated downstream as PERMANENTLY unfixable — the reset preflight refuses it
// outright, which is the right reading of a UUID that can never arrive, and
// the wrong outcome entirely when the UUID did arrive two seconds later. By
// then the playbook has usually cordoned and drained the node, so the cost of
// dropping the precise signal is a drained machine parked for a human.
//
// It is deliberately NOT part of UpdateIncident. Everything else about a
// target is immutable for the life of an incident, and keeping it that way
// means the only statement in this store that can move an incident from one
// device to another is this one, with the guards below attached to it.
//
// The guards are the whole point, so they are in the WHERE clause rather than
// in a preceding read:
//
//   - version=? is the same optimistic fence UpdateIncident uses, so a caller
//     holding a stale snapshot cannot overwrite a row somebody else advanced.
//   - an empty gpu_uuid makes promotion strictly once. If two precise signals for
//     one device are ingested concurrently, exactly one UPDATE matches; the
//     loser sees ErrConflict and retries, finds the now-attributed incident by
//     UUID on the ordinary path, and simply attaches. Neither can overwrite
//     the other's identity, and no signal is lost.
//   - pci_addr=? pins the promotion to the address the caller matched on, so a
//     concurrent promotion of a DIFFERENT device cannot be silently accepted.
//   - the terminal-state exclusion keeps a resolved or expired incident from
//     being re-identified after automation has finished with it.
//
// The unique index on (node, gpu_uuid, class) for attributed rows is the last
// guard, and it is the database's rather than this function's: if an open
// incident already exists for this UUID and class, the UPDATE fails with a
// constraint error and the transaction aborts. That is loud and retryable,
// which is the correct outcome — two open incidents for one device would let
// two ladders drive the same GPU.
func (q *Queries) PromoteIncidentTarget(ctx context.Context, inc *types.Incident, to types.Target) error {
	if to.GPUUUID == "" {
		return fmt.Errorf("promoting incident %s needs a GPU UUID: an empty one is the state being promoted out of", inc.ID)
	}
	if to.Node != inc.Target.Node {
		return fmt.Errorf("promoting incident %s cannot move it from node %q to node %q", inc.ID, inc.Target.Node, to.Node)
	}
	matchedPCI := types.NormalizePCIAddress(inc.Target.PCIAddr)
	if matchedPCI == "" {
		return fmt.Errorf("promoting incident %s needs the PCI address it was opened with: without it nothing proves the precise signal names the same device", inc.ID)
	}
	now := time.Now()
	res, err := q.db.ExecContext(ctx, `
		UPDATE incidents SET gpu_uuid=?, gpu_index=?, updated_at=?, version=version+1
		WHERE id=? AND version=? AND gpu_uuid='' AND pci_addr=?
		  AND state NOT IN ('RESOLVED','EXPIRED','SUPERSEDED')`,
		to.GPUUUID, to.GPUIndex, ts(now), inc.ID, inc.Version, matchedPCI)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// A row that is still there is no longer promotable: another writer
		// advanced its version, filled in the UUID, or terminalized it. All
		// three are retry-and-re-read, never overwrite.
		return q.missedIncident(ctx, inc.ID)
	}
	inc.Target.GPUUUID = to.GPUUUID
	inc.Target.GPUIndex = to.GPUIndex
	inc.UpdatedAt = now
	inc.Version++
	return nil
}

// missedIncident says why a fenced update of an incident changed no row:
// ErrNotFound when the row is gone, ErrConflict when it no longer matches.
func (q *Queries) missedIncident(ctx context.Context, id string) error {
	var current int
	switch err := q.db.QueryRowContext(ctx,
		`SELECT version FROM incidents WHERE id=?`, id).Scan(&current); {
	case err == sql.ErrNoRows:
		return store.ErrNotFound
	case err != nil:
		return err
	default:
		return store.ErrConflict
	}
}

// SetIncidentGPUIndex stores the index that the node reports for the GPU of
// inc. The UUID says which GPU it is and does not change.
func (q *Queries) SetIncidentGPUIndex(ctx context.Context, inc *types.Incident, index int) error {
	if inc.Target.GPUUUID == "" || index < 0 {
		return fmt.Errorf("setting the GPU index of incident %s needs its GPU UUID and an index, not %d", inc.ID, index)
	}
	now := time.Now()
	res, err := q.db.ExecContext(ctx, `
		UPDATE incidents SET gpu_index=?, updated_at=?, version=version+1
		WHERE id=? AND version=? AND gpu_uuid=?
		  AND state NOT IN ('RESOLVED','EXPIRED','SUPERSEDED')`,
		index, ts(now), inc.ID, inc.Version, inc.Target.GPUUUID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return q.missedIncident(ctx, inc.ID)
	}
	inc.Target.GPUIndex = index
	inc.UpdatedAt = now
	inc.Version++
	return nil
}

func (q *Queries) ListIncidents(ctx context.Context, f store.IncidentFilter) ([]*types.Incident, error) {
	qs := incidentSelect + ` WHERE 1=1`
	var args []any
	if f.IDs != nil {
		if len(f.IDs) == 0 {
			return nil, nil
		}
		qs += " AND id IN (?" + repeat(",?", len(f.IDs)-1) + ")"
		for _, id := range f.IDs {
			args = append(args, id)
		}
	}
	qs += q.incidentScope(f, &args)
	if f.PlanPool != nil {
		qs += q.planPool(f, &args)
	}
	if f.MachineUID != "" {
		qs += q.machineCandidates(f.Node, f.MachineUID, &args)
	}
	if f.OpenSuccessor {
		qs += ` AND successor_open=1`
	}
	if f.SuccessorNotice {
		qs += ` AND successor_notice_pending=1`
	}
	if f.KeptSuccessor {
		qs += ` AND successor_kept=1`
	}
	if f.OpenRemoveFirst {
		qs += ` AND remove_first_open=1`
	}
	if f.UnsettledRemoveFirst {
		qs += ` AND remove_first_unsettled=1`
	}
	if !f.ActiveSince.IsZero() {
		// A terminal incident ends at resolved_at (RESOLVED) or at the
		// transition that terminated it (EXPIRED, which sets no resolved_at);
		// everything else is still running and always qualifies.
		//
		// The cutoff is padded by a second because timestamps are stored as
		// RFC3339Nano text, whose trailing-zero trimming makes lexical order
		// disagree with chronological order within a single second
		// ("…:00Z" sorts after "…:00.5Z"). Keeping one extra second of rows
		// cannot produce a wrong answer: the caller clips to the exact window
		// in Go. Losing a row silently would.
		// NULLIF covers pre-0002 rows whose state_changed_at is the empty
		// string: an unknown end time falls back to updated_at rather than
		// sorting before every cutoff and dropping the row.
		// The two disjoint sets have separate partial indexes. Repeat
		// every other filter on both sides and sort only after the union.
		args = append(args, args...)
		qs += " AND " + notEnded + " UNION ALL " + qs + " AND state IN " + endedStates + " AND " + q.keySince(endTime, ts(f.ActiveSince.Add(-time.Second)), &args)
	}
	qs += ` ORDER BY opened_at DESC, id`
	if f.Limit > 0 {
		qs += ` LIMIT ?`
		args = append(args, f.Limit)
	}
	rows, err := q.db.QueryContext(ctx, qs, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*types.Incident
	for rows.Next() {
		inc, err := scanIncident(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, inc)
	}
	return out, rows.Err()
}

// IncidentVersions implements store.Store.
func (q *Queries) IncidentVersions(ctx context.Context, states []types.IncidentState) ([]store.IncidentVersion, error) {
	if len(states) == 0 {
		return nil, nil
	}
	args := make([]any, len(states))
	for i, st := range states {
		args[i] = string(st)
	}
	rows, err := q.db.QueryContext(ctx, `SELECT id, version FROM incidents WHERE state IN (?`+
		repeat(",?", len(states)-1)+`) ORDER BY opened_at DESC, id`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []store.IncidentVersion
	for rows.Next() {
		var v store.IncidentVersion
		if err := rows.Scan(&v.ID, &v.Version); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (q *Queries) CountPendingActions(ctx context.Context) (int, error) {
	var n int
	err := q.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM actions WHERE state='pending'`).Scan(&n)
	return n, err
}

func (q *Queries) CountIncidentsByState(ctx context.Context) (map[types.IncidentState]int, error) {
	rows, err := q.db.QueryContext(ctx, `SELECT state, COUNT(*) FROM incidents GROUP BY state`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[types.IncidentState]int{}
	for rows.Next() {
		var state string
		var n int
		if err := rows.Scan(&state, &n); err != nil {
			return nil, err
		}
		out[types.IncidentState(state)] = n
	}
	return out, rows.Err()
}

const incidentSelect = `
	SELECT id, node, gpu_uuid, gpu_index, pci_addr, class, state, playbook,
	       step_index, attempt, dry_run, signals_seen, remediation_slot_held, approval_epoch,
	       vendor, opened_at, updated_at, state_changed_at, resolved_at, version, cloud_identity, successor,
	       remove_first, accelerators, repair_node_uid, last_signal_at, approval_notified, deleted_node_gpus
	FROM incidents`

type rowScanner interface{ Scan(dest ...any) error }

func scanIncident(r rowScanner) (*types.Incident, error) {
	var inc types.Incident
	var class, state, vendor, opened, updated, stateChanged, identity, successor, removeFirst, accelerators, lastSignal, notified string
	var dryRun, slotHeld int
	var resolved sql.NullString
	err := r.Scan(&inc.ID, &inc.Target.Node, &inc.Target.GPUUUID, &inc.Target.GPUIndex,
		&inc.Target.PCIAddr, &class, &state, &inc.Playbook, &inc.StepIndex, &inc.Attempt, &dryRun,
		&inc.SignalSeen, &slotHeld, &inc.ApprovalEpoch, &vendor, &opened, &updated, &stateChanged, &resolved, &inc.Version, &identity, &successor, &removeFirst, &accelerators, &inc.RepairNodeUID, &lastSignal, &notified, &inc.DeletedNodeGPUs)
	if err == sql.ErrNoRows {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(identity), &inc.CloudIdentity); err != nil {
		return nil, fmt.Errorf("decode incident cloud identity: %w", err)
	}
	if err := json.Unmarshal([]byte(successor), &inc.Successor); err != nil {
		return nil, fmt.Errorf("decode incident successor: %w", err)
	}
	if err := json.Unmarshal([]byte(removeFirst), &inc.RemoveFirst); err != nil {
		return nil, fmt.Errorf("decode incident remove-first plan: %w", err)
	}
	if err := json.Unmarshal([]byte(accelerators), &inc.Accelerators); err != nil {
		return nil, fmt.Errorf("decode incident accelerators: %w", err)
	}
	if notified != "" {
		if err := json.Unmarshal([]byte(notified), &inc.ApprovalNotified); err != nil {
			return nil, fmt.Errorf("decode incident approval notification: %w", err)
		}
	}
	inc.Class = types.ProblemClass(class)
	inc.State = types.IncidentState(state)
	inc.Vendor = types.AcceleratorVendor(vendor)
	inc.DryRun = dryRun != 0
	inc.RemediationSlotHeld = slotHeld != 0
	inc.OpenedAt = parseTS(opened)
	inc.UpdatedAt = parseTS(updated)
	inc.StateChangedAt = parseTS(stateChanged)
	if inc.StateChangedAt.IsZero() {
		// Rows written before migration 0002 have no state-change timestamp;
		// fall back to the last update rather than the zero time.
		inc.StateChangedAt = inc.UpdatedAt
	}
	inc.LastSignalAt = parseTS(lastSignal)
	if inc.LastSignalAt.IsZero() {
		// Migration 0038 (postgres 0029) fills the column, so this is a row a
		// writer left empty. The opening time is the one anchor that cannot
		// make a later write look like a recurrence.
		inc.LastSignalAt = inc.OpenedAt
	}
	if resolved.Valid {
		t := parseTS(resolved.String)
		inc.ResolvedAt = &t
	}
	return &inc, nil
}

// --- audit ---

func (q *Queries) AppendAudit(ctx context.Context, e *types.AuditEntry) error {
	_, err := q.db.ExecContext(ctx, insertAudit, auditArgs(e)...)
	return err
}

const insertAudit = `INSERT INTO audit_log (incident_id, time, from_state, to_state, actor, action, params, result, dry_run)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`

func auditArgs(e *types.AuditEntry) []any {
	params, _ := json.Marshal(e.Params)
	return []any{e.IncidentID, e.Time.UTC().Format(time.RFC3339Nano), string(e.FromState), string(e.ToState),
		e.Actor, e.Action, string(params), e.Result, b2i(e.DryRun)}
}

func (q *Queries) AppendAuditWithID(ctx context.Context, e *types.AuditEntry) (int64, error) {
	var id int64
	err := q.db.QueryRowContext(ctx, insertAudit+" RETURNING id", auditArgs(e)...).Scan(&id)
	return id, err
}

func (q *Queries) AuditTrail(ctx context.Context, incidentID string) ([]*types.AuditEntry, error) {
	return q.auditRows(ctx, "incident_id=?", incidentID)
}

// AuditEntries implements store.Tx.
func (q *Queries) AuditEntries(ctx context.Context, incidentID string, actions ...string) ([]*types.AuditEntry, error) {
	return q.AuditMatches(ctx, incidentID, store.AuditFilter{Actions: actions})
}

func auditRow(e *types.AuditEntry) auditrows.Row {
	return auditrows.Row{From: string(e.FromState), To: string(e.ToState), Actor: e.Actor, Action: e.Action, Result: e.Result, Params: e.Params}
}

// LastNodeAuditIncident checks just the rows for the action, without loading
// every past incident on a node or relying on a backend-specific JSON query.
func (q *Queries) LastNodeAuditIncident(ctx context.Context, node, action, key, value string) (string, error) {
	rows, err := q.db.QueryContext(ctx, `
		SELECT a.incident_id, a.from_state, a.to_state, a.actor, a.action, a.result, a.params FROM audit_log a JOIN incidents i ON i.id=a.incident_id
		WHERE i.node=? AND a.action=? ORDER BY a.id DESC`, node, action)
	if err != nil {
		return "", err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, raw string
		var row auditrows.Row
		if err := rows.Scan(&id, &row.From, &row.To, &row.Actor, &row.Action, &row.Result, &raw); err != nil {
			return "", err
		}
		if err := json.Unmarshal([]byte(raw), &row.Params); err != nil {
			return "", err
		}
		if stored, ok := row.Params[key]; ok && stored == value && row.Control(action) {
			return id, nil
		}
	}
	return "", rows.Err()
}

// regroupingRow matches the audit row the controller appends to an open
// incident when a later one joins its fault location. A row of a playbook step
// named like it changes the state or has a result, and no writer puts another
// parameter next to the location.
const regroupingRow = `action='evidence' AND actor='system' AND result='' AND from_state=to_state
	AND substr(params, 1, 18)='{"fault_location":'`

// DecisionTrail implements store.Store.
func (q *Queries) DecisionTrail(ctx context.Context, incidentID string) ([]*types.AuditEntry, error) {
	return q.auditRows(ctx, `incident_id=? AND NOT (id < COALESCE((
			SELECT id FROM audit_log WHERE incident_id=? AND `+regroupingRow+` ORDER BY id DESC LIMIT 1), 0)
		AND `+regroupingRow+`)`, incidentID, incidentID)
}

func (q *Queries) auditRows(ctx context.Context, where string, args ...any) ([]*types.AuditEntry, error) {
	rows, err := q.db.QueryContext(ctx, `
		SELECT id, incident_id, time, from_state, to_state, actor, action, params, result, dry_run
		FROM audit_log WHERE `+where+` ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*types.AuditEntry
	for rows.Next() {
		var e types.AuditEntry
		var t, from, to, params string
		var dryRun int
		if err := rows.Scan(&e.ID, &e.IncidentID, &t, &from, &to, &e.Actor, &e.Action, &params, &e.Result, &dryRun); err != nil {
			return nil, err
		}
		e.Time = parseTS(t)
		e.FromState = types.IncidentState(from)
		e.ToState = types.IncidentState(to)
		e.DryRun = dryRun != 0
		_ = json.Unmarshal([]byte(params), &e.Params)
		out = append(out, &e)
	}
	return out, rows.Err()
}

// executedStepResultsChunk bounds how many incident IDs go into one IN clause.
// SQLite's compiled-in host-parameter limit is 999 on builds that predate
// 3.32, and a report over a busy year can ask about far more incidents than
// that; a query that fails on a large fleet and works on a small one is the
// kind of limit nobody finds until the report matters.
const executedStepResultsChunk = 500

// ExecutedStepResults implements store.Store.
func (q *Queries) ExecutedStepResults(ctx context.Context, incidentIDs []string) (map[string][]string, error) {
	return q.executedStepResults(ctx, incidentIDs, "", nil)
}

// DisplayStepResults implements store.Store.
func (q *Queries) DisplayStepResults(ctx context.Context, ids []string) (map[string][]string, map[string]bool, error) {
	unchecked := make(map[string]bool)
	results, err := q.executedStepResults(ctx, ids, "", unchecked)
	if err != nil {
		return nil, nil, err
	}
	return results, unchecked, nil
}

// VerifiedStepResults restricts action evidence to incidents whose latest
// resolution was the controller's verification transition.
func (q *Queries) VerifiedStepResults(ctx context.Context, incidentIDs []string) (map[string][]string, error) {
	return q.resolvedStepResults(ctx, incidentIDs, false)
}

// ReportStepResults also admits unchecked closes for the projection of
// incidents opened in dry run. Live recovery counters use VerifiedStepResults.
func (q *Queries) ReportStepResults(ctx context.Context, incidentIDs []string) (map[string][]string, error) {
	return q.resolvedStepResults(ctx, incidentIDs, true)
}

func (q *Queries) resolvedStepResults(ctx context.Context, incidentIDs []string, includeSimulation bool) (map[string][]string, error) {
	action := "terminal.action = '" + auditrows.ResolveAction + "'"
	if includeSimulation {
		action += ` OR (terminal.action = '` + auditrows.ResolveUncheckedAction + `'
			AND EXISTS (SELECT 1 FROM incidents i WHERE i.id = terminal.incident_id AND i.dry_run = 1))`
	}
	return q.executedStepResults(ctx, incidentIDs, ` AND (
		SELECT CASE WHEN terminal.actor = 'system' AND terminal.from_state = 'VERIFYING'
		                AND (`+action+`) THEN 1 ELSE 0 END
		FROM audit_log terminal
		WHERE terminal.incident_id = audit_log.incident_id
		  AND terminal.to_state = 'RESOLVED' AND terminal.from_state <> 'RESOLVED'
		ORDER BY terminal.id DESC LIMIT 1
	) = 1`, nil)
}

func (q *Queries) executedStepResults(ctx context.Context, incidentIDs []string, resolutionFilter string, unchecked map[string]bool) (map[string][]string, error) {
	result, terminal := "result", ""
	if unchecked != nil {
		// Step results are NOT NULL. Return NULL only for an explicit skip
		// on the last resolution, never a step named like the closing action.
		result = "CASE WHEN to_state = 'RESOLVED' THEN NULL ELSE result END"
		terminal = ` OR (actor = 'system' AND from_state = 'VERIFYING' AND to_state = 'RESOLVED'
			AND action = '` + auditrows.ResolveUncheckedAction + `'
			AND id = (SELECT MAX(t.id) FROM audit_log t WHERE t.incident_id = audit_log.incident_id
				AND t.to_state = 'RESOLVED' AND t.from_state <> 'RESOLVED'))`
	}
	out := make(map[string][]string, len(incidentIDs))
	for start := 0; start < len(incidentIDs); start += executedStepResultsChunk {
		end := min(start+executedStepResultsChunk, len(incidentIDs))
		chunk := incidentIDs[start:end]
		args := make([]any, 0, len(chunk))
		for _, id := range chunk {
			args = append(args, id)
		}
		// New records carry an explicit post-dispatch outcome. A new step-start
		// row is deliberately excluded: a DryRun reload can occur after that
		// transition but before executeStep's last-mile check, so admission is
		// not proof that a side effect occurred.
		//
		// Keep historical transition-into-EXECUTING records alongside new
		// outcomes. An incident can span an upgrade, with a real legacy action
		// followed by a newly simulated one; discarding the former merely because
		// the latter exists would erase evidence that the fleet was changed.
		//
		// A person's reason can start like an outcome, so the text alone is not
		// enough: this is auditrows.Row.StepRecord in SQL, and a store test
		// compares the two.
		rows, err := q.db.QueryContext(ctx, `
			SELECT DISTINCT incident_id, `+result+` FROM audit_log
			WHERE incident_id IN (?`+repeat(",?", len(chunk)-1)+`)
			  AND (
				(result LIKE 'step-outcome: %'
					AND from_state = to_state AND to_state IN ('EXECUTING','EVALUATING')
					AND NOT (action = 'earlier-successor-settled'
						AND params LIKE '%"operation":"%' AND params NOT LIKE '%"operation":""%'))
				OR (to_state='EXECUTING' AND from_state <> 'EXECUTING'
					AND result NOT LIKE 'step-start: %')
			  `+terminal+` )`+resolutionFilter, args...)
		if err != nil {
			return nil, err
		}
		err = func() error {
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var id string
				var result sql.NullString
				if err := rows.Scan(&id, &result); err != nil {
					return err
				}
				if !result.Valid {
					unchecked[id] = true
					continue
				}
				out[id] = append(out[id], result.String)
			}
			return rows.Err()
		}()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// --- approvals ---

func (q *Queries) RecordApproval(ctx context.Context, a *types.Approval) error {
	_, err := q.db.ExecContext(ctx, `
		INSERT INTO approvals (incident_id, step_name, decision, actor, channel, at, playbook_name, step_action, step_hash, park_epoch, impact_digest)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.IncidentID, a.StepName, string(a.Decision), a.Actor, a.Channel, ts(a.At),
		a.PlaybookName, a.StepAction, a.StepHash, a.ParkEpoch, a.ImpactDigest)
	return err
}

func (q *Queries) LatestApproval(ctx context.Context, incidentID string) (*types.Approval, error) {
	row := q.db.QueryRowContext(ctx, `
		SELECT incident_id, step_name, decision, actor, channel, at, playbook_name, step_action, step_hash, park_epoch, impact_digest
		FROM approvals WHERE incident_id=? ORDER BY id DESC LIMIT 1`, incidentID)
	var a types.Approval
	var decision, at string
	err := row.Scan(&a.IncidentID, &a.StepName, &decision, &a.Actor, &a.Channel, &at,
		&a.PlaybookName, &a.StepAction, &a.StepHash, &a.ParkEpoch, &a.ImpactDigest)
	if err == sql.ErrNoRows {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	a.Decision = types.ApprovalDecision(decision)
	a.At = parseTS(at)
	return &a, nil
}

// approvalRoundSelect is shared by the two per-epoch approval reads.
const approvalRoundSelect = `
	SELECT incident_id, step_name, decision, actor, channel, at, playbook_name, step_action, step_hash, park_epoch, impact_digest
	FROM approvals WHERE incident_id=? AND park_epoch=?`

// GetApprovalRequest returns the "requested" record of one approval round —
// the durable statement of exactly what the human was asked to approve when
// the incident parked at this epoch. ErrNotFound means the round has no
// request record (a pre-epoch park); a decision must not be honored for it.
func (q *Queries) GetApprovalRequest(ctx context.Context, incidentID string, epoch int) (*types.Approval, error) {
	row := q.db.QueryRowContext(ctx,
		approvalRoundSelect+` AND decision=? ORDER BY id DESC LIMIT 1`,
		incidentID, epoch, string(types.ApprovalRequested))
	return scanApproval(row)
}

// FirstApprovalDecision returns the first human decision belonging to one
// approval round, or ErrNotFound while the round is undecided. The first
// decision of a round is final: a later row (two clicks racing past the
// Decide check) never overrides it, so a reject cannot be turned into an
// approve. A decision recorded for an earlier epoch is invisible here by
// construction — a re-park mints a new epoch and orphans stale decisions.
func (q *Queries) FirstApprovalDecision(ctx context.Context, incidentID string, epoch int) (*types.Approval, error) {
	row := q.db.QueryRowContext(ctx,
		approvalRoundSelect+` AND decision<>? ORDER BY id ASC LIMIT 1`,
		incidentID, epoch, string(types.ApprovalRequested))
	return scanApproval(row)
}

// DecideApprovalRound: see store.Store. On PostgreSQL the round is locked
// for the transaction, so a second decision waits and then reads the first;
// SQLite's single writer connection serializes the transaction already.
func (c *Core) DecideApprovalRound(ctx context.Context, a *types.Approval, audit *types.AuditEntry) (*types.Approval, bool, error) {
	tx, err := c.SQL.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, fmt.Errorf("decide approval round: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	first, recorded, err := c.txQueries(tx).DecideApprovalRound(ctx, a, audit)
	if err != nil || !recorded {
		return first, recorded, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, fmt.Errorf("decide approval round: commit: %w", err)
	}
	return a, true, nil
}

func (q *transaction) LockApprovalRound(ctx context.Context, incident string, round int) error {
	if q.nodeLock == "" {
		return nil
	}
	_, err := q.db.ExecContext(ctx, q.nodeLock, fmt.Sprintf("approval-round/%s/%d", incident, round))
	return err
}

// DecideApprovalRound implements store.Tx. Call it before taking
// other locks in the transaction, as in Core.DecideApprovalRound.
func (q *transaction) DecideApprovalRound(ctx context.Context, a *types.Approval, audit *types.AuditEntry) (*types.Approval, bool, error) {
	if a.Decision == types.ApprovalRequested {
		return nil, false, fmt.Errorf("decide approval round: %q is not a decision", a.Decision)
	}
	if err := q.LockApprovalRound(ctx, a.IncidentID, a.ParkEpoch); err != nil {
		return nil, false, fmt.Errorf("decide approval round: lock: %w", err)
	}
	first, err := q.FirstApprovalDecision(ctx, a.IncidentID, a.ParkEpoch)
	switch {
	case err == nil:
		return first, false, nil
	case !errors.Is(err, store.ErrNotFound):
		return nil, false, err
	}
	var state string
	var epoch int
	if err := q.db.QueryRowContext(ctx, `SELECT state, approval_epoch FROM incidents WHERE id=?`+q.rowLock, a.IncidentID).Scan(&state, &epoch); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, store.ErrNotFound
		}
		return nil, false, fmt.Errorf("decide approval round: incident: %w", err)
	}
	if types.IncidentState(state) != types.StateAwaitingApproval || epoch != a.ParkEpoch {
		return nil, false, store.RoundEnded{State: types.IncidentState(state), Epoch: epoch}
	}
	if err := q.RecordApproval(ctx, a); err != nil {
		return nil, false, err
	}
	if audit != nil {
		if err := q.AppendAudit(ctx, audit); err != nil {
			return nil, false, fmt.Errorf("decide approval round: audit: %w", err)
		}
	}
	return a, true, nil
}

func scanApproval(row *sql.Row) (*types.Approval, error) {
	var a types.Approval
	var decision, at string
	err := row.Scan(&a.IncidentID, &a.StepName, &decision, &a.Actor, &a.Channel, &at,
		&a.PlaybookName, &a.StepAction, &a.StepHash, &a.ParkEpoch, &a.ImpactDigest)
	if err == sql.ErrNoRows {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	a.Decision = types.ApprovalDecision(decision)
	a.At = parseTS(at)
	return &a, nil
}

// --- impact previews ---

// PutImpactPreviewWithAudit: see store.ImpactPreviewStore.
func (c *Core) PutImpactPreviewWithAudit(ctx context.Context, p *types.ImpactPreview, audit *types.AuditEntry) error {
	tx, err := c.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := c.txQueries(tx)
	if err := q.PutImpactPreview(ctx, p); err != nil {
		return err
	}
	if err := q.AppendAudit(ctx, audit); err != nil {
		return err
	}
	return tx.Commit()
}

func (q *Queries) PutImpactPreview(ctx context.Context, p *types.ImpactPreview) error {
	var payload any
	if len(p.Payload) > 0 {
		payload = string(p.Payload)
	}
	var unavailable any
	if p.UnavailableReason != "" {
		unavailable = p.UnavailableReason
	}
	_, err := q.db.ExecContext(ctx, `
		INSERT INTO impact_previews (incident_id, epoch, computed_at, version, digest, payload, unavailable_reason)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		p.IncidentID, p.Epoch, ts(p.ComputedAt), p.Version, p.Digest, payload, unavailable)
	if err != nil && isUniqueViolation(err) {
		return store.ErrConflict
	}
	return err
}

// computed_at is TEXT holding RFC 3339 at nanosecond precision with the
// trailing zeros trimmed, so its lexical order is NOT its time order
// ("12:00:00Z" sorts after "12:00:00.5Z"). The rows of one round are few
// (one per park plus one per recompute), so "newest" is decided here, on the
// parsed time, with the insertion id as the tie-break — never by the engine
// on the text.
const impactPreviewSelect = `
	SELECT id, incident_id, epoch, computed_at, version, digest, payload, unavailable_reason
	FROM impact_previews WHERE incident_id=? AND epoch=?`

func (q *Queries) LatestImpactPreview(ctx context.Context, incidentID string, epoch int) (*types.ImpactPreview, error) {
	previews, err := q.ListImpactPreviews(ctx, incidentID, epoch)
	if err != nil {
		return nil, err
	}
	if len(previews) == 0 {
		return nil, store.ErrNotFound
	}
	return previews[0], nil
}

func (q *Queries) ListImpactPreviews(ctx context.Context, incidentID string, epoch int) ([]*types.ImpactPreview, error) {
	rows, err := q.db.QueryContext(ctx, impactPreviewSelect, incidentID, epoch)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanImpactPreviews(rows)
}

type impactPreviewRow struct {
	id      int64
	preview *types.ImpactPreview
}

func scanImpactPreviews(rows *sql.Rows) ([]*types.ImpactPreview, error) {
	var scanned []impactPreviewRow
	for rows.Next() {
		var p types.ImpactPreview
		var id int64
		var computedAt string
		var payload, unavailable sql.NullString
		if err := rows.Scan(&id, &p.IncidentID, &p.Epoch, &computedAt, &p.Version, &p.Digest, &payload, &unavailable); err != nil {
			return nil, err
		}
		p.ComputedAt = parseTS(computedAt)
		if payload.Valid && payload.String != "" {
			p.Payload = json.RawMessage(payload.String)
		}
		p.UnavailableReason = unavailable.String
		scanned = append(scanned, impactPreviewRow{id: id, preview: &p})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(scanned, func(i, j int) bool {
		a, b := scanned[i], scanned[j]
		if !a.preview.ComputedAt.Equal(b.preview.ComputedAt) {
			return a.preview.ComputedAt.After(b.preview.ComputedAt)
		}
		return a.id > b.id
	})
	out := make([]*types.ImpactPreview, 0, len(scanned))
	for _, r := range scanned {
		out = append(out, r.preview)
	}
	return out, nil
}

// --- nodes ---

func (q *Queries) UpsertNode(ctx context.Context, n *types.Node) error {
	labels, _ := json.Marshal(n.Labels)
	gpus, _ := json.Marshal(n.GPUs)
	var lastSeen any
	if !n.AgentLastSeen.IsZero() {
		lastSeen = ts(n.AgentLastSeen)
	}
	_, err := q.db.ExecContext(ctx, `
		INSERT INTO nodes (name, node_uid, platform, labels, ssh_addr, bmc_addr, gpus, boot_id, paused, agent_last_seen)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET
			node_uid=CASE WHEN excluded.node_uid<>'' THEN excluded.node_uid ELSE nodes.node_uid END,
			platform=excluded.platform, labels=excluded.labels,
			ssh_addr=excluded.ssh_addr, bmc_addr=excluded.bmc_addr,
			gpus=excluded.gpus, boot_id=excluded.boot_id,
			paused=excluded.paused, agent_last_seen=excluded.agent_last_seen`,
		n.Name, n.UID, n.Platform, string(labels), n.SSHAddr, n.BMCAddr, string(gpus),
		n.BootID, b2i(n.Paused), lastSeen)
	return err
}

func (q *Queries) UpsertAgentRegistration(ctx context.Context, n *types.Node) error {
	return q.registerAgent(ctx, n, "")
}

func (q *Queries) registerAgent(ctx context.Context, n *types.Node, oldUID string) error {
	gpus, _ := json.Marshal(n.GPUs)
	var lastSeen any
	if !n.AgentLastSeen.IsZero() {
		lastSeen = ts(n.AgentLastSeen)
	}
	// agent_arming is written through UNCONDITIONALLY, like gpus/boot_id:
	// registration is the agent's authoritative self-snapshot, and preserving
	// a stale 'armed' across an agent downgrade or pod replacement would be a
	// stale-authority bug. '' (unknown) overwrites too, by design.
	// The agent takes over a node first read from Kubernetes: its devices
	// were the Node object's view and are dropped.
	res, err := q.db.ExecContext(ctx, `
		INSERT INTO nodes (name, node_uid, platform, gpus, boot_id, agent_last_seen, agent_arming, inventory_source)
		VALUES (?, ?, 'agent', ?, ?, ?, ?, 'agent')
		ON CONFLICT(name) DO UPDATE SET
			node_uid=CASE WHEN excluded.node_uid<>'' THEN excluded.node_uid ELSE nodes.node_uid END,
			deleted_at=CASE WHEN excluded.node_uid<>'' AND excluded.node_uid<>nodes.node_uid
				THEN NULL ELSE nodes.deleted_at END,
			gpus=excluded.gpus, boot_id=excluded.boot_id,
			agent_last_seen=excluded.agent_last_seen,
			agent_arming=excluded.agent_arming,
			inventory_source='agent', devices='[]'
		WHERE nodes.agent_last_seen IS NULL OR nodes.deleted_at IS NOT NULL
		   OR excluded.node_uid='' OR nodes.node_uid=excluded.node_uid OR nodes.node_uid=?`,
		n.Name, n.UID, string(gpus), n.BootID, lastSeen, string(n.AgentArming), oldUID)
	if err != nil {
		return err
	}
	if rows, err := res.RowsAffected(); err != nil {
		return err
	} else if rows == 0 {
		return store.ErrRegistrationChanged
	}
	return nil
}

// ReplaceAgentRegistration is for a new Node that registers before the
// inventory sweep marks the previous one. A concurrent registration must
// neither donate its GPU count nor be overwritten by a stale confirmation.
func (c *Core) ReplaceAgentRegistration(ctx context.Context, oldUID string, n *types.Node) error {
	if oldUID == "" || n.UID == "" || oldUID == n.UID {
		return store.ErrRegistrationChanged
	}
	tx, err := c.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	db := c.wrap(tx)
	var raw string
	err = db.QueryRowContext(ctx, `SELECT gpus FROM nodes
		WHERE name=? AND node_uid=? AND agent_last_seen IS NOT NULL`+c.RowLock, n.Name, oldUID).Scan(&raw)
	if err == sql.ErrNoRows {
		return store.ErrRegistrationChanged
	}
	if err != nil {
		return err
	}
	if err := c.saveNodeGPUs(ctx, db, n.Name, oldUID, raw); err != nil {
		return err
	}
	if err := c.txQueries(tx).registerAgent(ctx, n, oldUID); err != nil {
		return err
	}
	return tx.Commit()
}

func (q *Queries) UpsertKubernetesInventory(ctx context.Context, n *types.Node) error {
	devices, _ := json.Marshal(n.Devices)
	if n.Devices == nil {
		devices = []byte("[]")
	}
	labels, _ := json.Marshal(n.Labels)
	if n.Labels == nil {
		labels = []byte("{}")
	}
	_, err := q.db.ExecContext(ctx, `
		INSERT INTO nodes (name, node_uid, platform, labels, devices, inventory_source)
		VALUES (?, ?, 'kubernetes', ?, ?, 'kubernetes')
		ON CONFLICT(name) DO UPDATE SET
			node_uid=CASE WHEN excluded.node_uid<>'' THEN excluded.node_uid ELSE nodes.node_uid END,
			labels=excluded.labels, devices=excluded.devices, inventory_source='kubernetes'
		WHERE nodes.agent_last_seen IS NULL`,
		n.Name, n.UID, string(labels), string(devices))
	return err
}

func (q *Queries) UpdateNodeLabels(ctx context.Context, name, uid string, labels map[string]string) error {
	data, _ := json.Marshal(labels)
	if labels == nil {
		data = []byte("{}")
	}
	_, err := q.db.ExecContext(ctx, `
		UPDATE nodes SET labels=?
		WHERE name=? AND agent_last_seen IS NOT NULL AND (node_uid=? OR node_uid='')`,
		string(data), name, uid)
	return err
}

func (q *Queries) DeleteKubernetesInventory(ctx context.Context, name string) error {
	_, err := q.db.ExecContext(ctx, `
		DELETE FROM nodes
		WHERE name=? AND inventory_source='kubernetes' AND agent_last_seen IS NULL AND paused=0`, name)
	return err
}

func (c *Core) ApplyNodeConfigPauses(ctx context.Context, pausedNodes []string) error {
	tx, err := c.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := c.wrap(tx).ExecContext(ctx, `UPDATE nodes SET paused=0 WHERE paused=1`); err != nil {
		return err
	}
	for _, name := range pausedNodes {
		if _, err := c.wrap(tx).ExecContext(ctx, `
			INSERT INTO nodes (name, platform, paused) VALUES (?, 'config', 1)
			ON CONFLICT(name) DO UPDATE SET paused=1`, name); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// MarkAgentNodeDeleted records the first observed disappearance. Comparing the
// UID prevents a delayed sweep from marking a replacement under the same name.
func (c *Core) MarkAgentNodeDeleted(ctx context.Context, name, uid string, observed time.Time) error {
	_, err := c.changeGoneNode(ctx, name, uid, `UPDATE nodes SET deleted_at=?
		WHERE name=? AND node_uid=? AND agent_last_seen IS NOT NULL
		AND paused=0 AND deleted_at IS NULL RETURNING gpus`, ts(observed), name, uid)
	return err
}

// goneNodeKept holds the row of a gone node while an incident on it still
// reads it: one not over; one a replacement, a repair or a waiting follower
// depends on, the conditions the incident prune keeps it for.
const goneNodeKept = `EXISTS (
	SELECT 1 FROM incidents AS inc WHERE inc.node=nodes.name AND (
		inc.state NOT IN ('RESOLVED','EXPIRED','SUPERSEDED')
		OR inc.successor_open<>0 OR inc.successor_notice_pending<>0
		OR inc.successor_kept<>0 OR inc.remove_first_open<>0
		OR inc.remove_first_unsettled<>0
		OR EXISTS (
			SELECT 1 FROM node_remediation_followers AS follower
			JOIN incidents AS waiting ON waiting.id=follower.incident_id
			WHERE follower.owner_id=inc.id
			  AND waiting.state NOT IN ('RESOLVED','EXPIRED','SUPERSEDED'))))`

const goneNodeWhere = `deleted_at IS NOT NULL AND deleted_at<=? AND paused=0 AND NOT ` + goneNodeKept

// ListGoneNodes lists the rows of registered nodes marked deleted at or
// before goneBefore that no incident still reads.
func (q *Queries) ListGoneNodes(ctx context.Context, goneBefore time.Time) ([]*types.Node, error) {
	return q.listNodes(ctx, nodeSelect+` WHERE `+goneNodeWhere+` ORDER BY name`, ts(goneBefore))
}

// DeleteGoneNode deletes the row of a gone node only while it is the one
// read: the same UID, still marked deleted at or before goneBefore, not
// paused, and no incident still reads it. It reports whether a row was
// deleted.
func (c *Core) DeleteGoneNode(ctx context.Context, name, uid string, goneBefore time.Time) (bool, error) {
	return c.changeGoneNode(ctx, name, uid, `DELETE FROM nodes WHERE name=? AND node_uid=? AND `+goneNodeWhere+` RETURNING gpus`,
		name, uid, ts(goneBefore))
}

// changeGoneNode saves the report's fallback count atomically with the
// deletion mark. At final removal it catches incidents recorded since the
// mark. The guarded write returns the inventory of exactly that registration.
// A reused node name is not enough when the incident pins a UID. Both
// pins, when present, must agree with the registration.
// Keep the opening inventory, incident version and retention clock intact.
func (c *Core) changeGoneNode(ctx context.Context, name, uid, statement string, args ...any) (bool, error) {
	tx, err := c.SQL.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	db := c.wrap(tx)
	var raw string
	if err := db.QueryRowContext(ctx, statement, args...).Scan(&raw); err == sql.ErrNoRows {
		return false, nil
	} else if err != nil {
		return false, err
	}
	if err := c.saveNodeGPUs(ctx, db, name, uid, raw); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func (c *Core) saveNodeGPUs(ctx context.Context, db DBTX, name, uid, raw string) error {
	var gpus []types.GPUInfo
	if err := json.Unmarshal([]byte(raw), &gpus); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `UPDATE incidents SET deleted_node_gpus=?
		WHERE node=? AND repair_node_uid IN ('',?)
		  AND COALESCE(`+c.CloudNodeUID+`,'') IN ('',?)
		  AND deleted_node_gpus IS NULL AND accelerators IN ('null','[]','')
		  AND gpu_uuid='' AND pci_addr=''`, len(gpus), name, uid, uid); err != nil {
		return err
	}
	return nil
}

func (q *Queries) GetNode(ctx context.Context, name string) (*types.Node, error) {
	row := q.db.QueryRowContext(ctx, nodeSelect+` WHERE name=?`, name)
	return scanNode(row)
}

func (q *Queries) ListNodes(ctx context.Context) ([]*types.Node, error) {
	return q.listNodes(ctx, nodeSelect+` WHERE deleted_at IS NULL ORDER BY name`)
}

// ListRetainedNodes includes deleted nodes for historical reports.
func (q *Queries) ListRetainedNodes(ctx context.Context) ([]*types.Node, error) {
	return q.listNodes(ctx, nodeSelect+` ORDER BY name`)
}

func (q *Queries) listNodes(ctx context.Context, query string, args ...any) ([]*types.Node, error) {
	rows, err := q.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*types.Node
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

const nodeSelect = `
	SELECT name, node_uid, platform, labels, ssh_addr, bmc_addr, gpus, boot_id, paused, agent_last_seen, agent_arming,
		inventory_source, devices, deleted_at
	FROM nodes`

func scanNode(r rowScanner) (*types.Node, error) {
	var n types.Node
	var labels, gpus, arming, devices string
	var paused int
	var lastSeen, deletedAt sql.NullString
	err := r.Scan(&n.Name, &n.UID, &n.Platform, &labels, &n.SSHAddr, &n.BMCAddr, &gpus, &n.BootID, &paused, &lastSeen, &arming,
		&n.InventorySource, &devices, &deletedAt)
	if err == sql.ErrNoRows {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if deletedAt.Valid {
		at := parseTS(deletedAt.String)
		n.DeletedAt = &at
	}
	n.Paused = paused != 0
	n.AgentArming = types.AgentArming(arming)
	_ = json.Unmarshal([]byte(labels), &n.Labels)
	_ = json.Unmarshal([]byte(gpus), &n.GPUs)
	_ = json.Unmarshal([]byte(devices), &n.Devices)
	if lastSeen.Valid {
		n.AgentLastSeen = parseTS(lastSeen.String)
	}
	return &n, nil
}

// --- accelerator runtime reports ---

func (c *Core) UpsertAcceleratorReport(ctx context.Context, report *types.AgentAcceleratorReport) error {
	// Two first reports for one node can both read "no row" and both insert;
	// the loser's insert is a unique violation, not a failure of the report
	// (A28). Running the upsert again reads the winner's row and applies the
	// ordinary newer-wins rule to it.
	for attempt := 1; ; attempt++ {
		err := c.upsertAcceleratorReportOnce(ctx, report)
		if attempt < 3 && isUniqueViolation(err) {
			continue
		}
		return err
	}
}

func (c *Core) upsertAcceleratorReportOnce(ctx context.Context, report *types.AgentAcceleratorReport) error {
	if report == nil {
		return fmt.Errorf("upsert accelerator report: report is required")
	}
	if err := report.Validate(); err != nil {
		return fmt.Errorf("upsert accelerator report: %w", err)
	}
	payload, err := marshalAcceleratorReport(report)
	if err != nil {
		return fmt.Errorf("upsert accelerator report: %w", err)
	}

	tx, err := c.SQL.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin accelerator report upsert: %w", err)
	}
	rollback := func(cause error) error {
		if rbErr := tx.Rollback(); rbErr != nil && rbErr != sql.ErrTxDone {
			return fmt.Errorf("%w (rollback failed: %w)", cause, rbErr)
		}
		return cause
	}

	var current acceleratorReportPayload
	err = c.wrap(tx).QueryRowContext(ctx, acceleratorReportPayloadSelect+` WHERE node=? AND vendor=?`, report.Node, string(report.Vendor)).Scan(
		&current.ObservedAtNS, &current.NodeUID, &current.BootID, &current.ProfileDigest, &current.ProfileUID, &current.ProfileGeneration, &current.Readiness,
		&current.ReasonsJSON, &current.DevicesJSON, &current.DriverVersion,
		&current.RuntimeVersion, &current.TopologySafety, &current.CapabilitiesJSON, &current.HoldersJSON)
	switch {
	case err == sql.ErrNoRows:
		if _, err := c.wrap(tx).ExecContext(ctx, `
			INSERT INTO accelerator_reports (
				node, vendor, node_uid, boot_id, observed_at_ns, profile_digest, profile_uid, profile_generation, readiness, reasons_json,
				devices_json, driver_version, runtime_version, topology_safety, capabilities_json, holders_json
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			report.Node, string(report.Vendor), payload.NodeUID, payload.BootID, payload.ObservedAtNS, payload.ProfileDigest, payload.ProfileUID, payload.ProfileGeneration,
			payload.Readiness, payload.ReasonsJSON, payload.DevicesJSON,
			payload.DriverVersion, payload.RuntimeVersion, payload.TopologySafety,
			payload.CapabilitiesJSON, payload.HoldersJSON); err != nil {
			return rollback(fmt.Errorf("insert accelerator report: %w", err))
		}
	case err != nil:
		return rollback(fmt.Errorf("read current accelerator report: %w", err))
	case payload.ObservedAtNS < current.ObservedAtNS:
		return rollback(store.ErrStaleAcceleratorReport)
	case payload.ObservedAtNS == current.ObservedAtNS:
		if payload.equal(current) {
			return tx.Commit()
		}
		return rollback(store.ErrStaleAcceleratorReport)
	default:
		// The timestamp predicate is repeated in SQL. It makes a concurrent
		// newer writer win even if this transaction read an earlier snapshot.
		res, err := c.wrap(tx).ExecContext(ctx, `
			UPDATE accelerator_reports SET
				node_uid=?, boot_id=?, observed_at_ns=?, profile_digest=?, profile_uid=?, profile_generation=?, readiness=?, reasons_json=?,
				devices_json=?, driver_version=?, runtime_version=?, topology_safety=?,
				capabilities_json=?, holders_json=?
			WHERE node=? AND vendor=? AND observed_at_ns < ?`,
			payload.NodeUID, payload.BootID, payload.ObservedAtNS, payload.ProfileDigest, payload.ProfileUID, payload.ProfileGeneration, payload.Readiness,
			payload.ReasonsJSON, payload.DevicesJSON, payload.DriverVersion,
			payload.RuntimeVersion, payload.TopologySafety, payload.CapabilitiesJSON, payload.HoldersJSON,
			report.Node, string(report.Vendor), payload.ObservedAtNS)
		if err != nil {
			return rollback(fmt.Errorf("update accelerator report: %w", err))
		}
		if n, err := res.RowsAffected(); err != nil {
			return rollback(fmt.Errorf("check accelerator report update: %w", err))
		} else if n != 1 {
			return rollback(store.ErrStaleAcceleratorReport)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit accelerator report upsert: %w", err)
	}
	return nil
}

func (q *Queries) GetAcceleratorReport(ctx context.Context, node string, vendor types.AcceleratorVendor) (*types.AgentAcceleratorReport, error) {
	row := q.db.QueryRowContext(ctx, acceleratorReportSelect+` WHERE node=? AND vendor=?`, node, string(vendor))
	return scanAcceleratorReport(row)
}

func (q *Queries) ListAcceleratorReports(ctx context.Context, node string) ([]*types.AgentAcceleratorReport, error) {
	query := acceleratorReportSelect
	var args []any
	if node != "" {
		query += ` WHERE node=?`
		args = append(args, node)
	}
	query += ` ORDER BY node, vendor`
	rows, err := q.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var reports []*types.AgentAcceleratorReport
	for rows.Next() {
		report, err := scanAcceleratorReport(rows)
		if err != nil {
			return nil, err
		}
		reports = append(reports, report)
	}
	return reports, rows.Err()
}

func (q *Queries) DeleteAcceleratorReport(ctx context.Context, report *types.AgentAcceleratorReport) (bool, error) {
	res, err := q.db.ExecContext(ctx, `DELETE FROM accelerator_reports
		WHERE node=? AND vendor=? AND node_uid=? AND observed_at_ns=?`,
		report.Node, string(report.Vendor), report.NodeUID, report.ObservedAt.UnixNano())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

const acceleratorReportSelect = `
	SELECT node, vendor, node_uid, boot_id, observed_at_ns, profile_digest, profile_uid, profile_generation, readiness, reasons_json,
	       devices_json, driver_version, runtime_version, topology_safety, capabilities_json, holders_json
	FROM accelerator_reports`

const acceleratorReportPayloadSelect = `
	SELECT observed_at_ns, node_uid, boot_id, profile_digest, profile_uid, profile_generation, readiness, reasons_json, devices_json,
	       driver_version, runtime_version, topology_safety, capabilities_json, holders_json
	FROM accelerator_reports`

type acceleratorReportPayload struct {
	ObservedAtNS      int64
	NodeUID           string
	BootID            string
	ProfileDigest     string
	ProfileUID        string
	ProfileGeneration int64
	Readiness         string
	ReasonsJSON       string
	DevicesJSON       string
	DriverVersion     string
	RuntimeVersion    string
	TopologySafety    string
	CapabilitiesJSON  string
	// HoldersJSON is the marshalled DeviceHolders slice. It preserves the
	// nil-vs-empty distinction the reset gate depends on: json 'null' means the
	// agent did not look, '[]' means it looked and found nothing holding a
	// device. Legacy rows default to 'null' so an old report stays "not
	// observed" rather than being misread as "observed, none present".
	HoldersJSON string
}

func (p acceleratorReportPayload) equal(other acceleratorReportPayload) bool {
	return p == other
}

func marshalAcceleratorReport(report *types.AgentAcceleratorReport) (acceleratorReportPayload, error) {
	reasons, err := json.Marshal(report.ReadinessReasons)
	if err != nil {
		return acceleratorReportPayload{}, fmt.Errorf("marshal readiness reasons: %w", err)
	}
	devices, err := json.Marshal(report.Devices)
	if err != nil {
		return acceleratorReportPayload{}, fmt.Errorf("marshal devices: %w", err)
	}
	capabilities, err := json.Marshal(report.Capabilities)
	if err != nil {
		return acceleratorReportPayload{}, fmt.Errorf("marshal capabilities: %w", err)
	}
	// json.Marshal renders a nil slice as 'null' and an empty non-nil slice as
	// '[]', so the nil-vs-empty holders distinction survives the round trip.
	holders, err := json.Marshal(report.DeviceHolders)
	if err != nil {
		return acceleratorReportPayload{}, fmt.Errorf("marshal device holders: %w", err)
	}
	return acceleratorReportPayload{
		ObservedAtNS:      report.ObservedAt.UnixNano(),
		NodeUID:           report.NodeUID,
		BootID:            report.BootID,
		ProfileDigest:     report.ProfileDigest,
		ProfileUID:        report.ProfileUID,
		ProfileGeneration: report.ProfileGeneration,
		Readiness:         string(report.Readiness),
		ReasonsJSON:       string(reasons),
		DevicesJSON:       string(devices),
		DriverVersion:     report.DriverVersion,
		RuntimeVersion:    report.RuntimeVersion,
		TopologySafety:    string(report.TopologySafety),
		CapabilitiesJSON:  string(capabilities),
		HoldersJSON:       string(holders),
	}, nil
}

func scanAcceleratorReport(r rowScanner) (*types.AgentAcceleratorReport, error) {
	var report types.AgentAcceleratorReport
	var vendor string
	var observedAtNS int64
	var reasons, devices, capabilities, holders string
	var readiness, topologySafety string
	err := r.Scan(&report.Node, &vendor, &report.NodeUID, &report.BootID, &observedAtNS, &report.ProfileDigest, &report.ProfileUID, &report.ProfileGeneration,
		&readiness, &reasons, &devices, &report.DriverVersion,
		&report.RuntimeVersion, &topologySafety, &capabilities, &holders)
	if err == sql.ErrNoRows {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	report.Vendor = types.AcceleratorVendor(vendor)
	report.ObservedAt = time.Unix(0, observedAtNS).UTC()
	report.Readiness = types.AcceleratorReadiness(readiness)
	report.TopologySafety = types.AcceleratorTopologySafety(topologySafety)
	if err := json.Unmarshal([]byte(reasons), &report.ReadinessReasons); err != nil {
		return nil, fmt.Errorf("accelerator report %s/%s: corrupt readiness reasons: %w", report.Node, report.Vendor, err)
	}
	// A report an older agent sent can carry a probe's or an adapter's text
	// in its reasons; every reader gets the reasons current agents write.
	types.NormalizeReadinessReasons(report.ReadinessReasons)
	if err := json.Unmarshal([]byte(devices), &report.Devices); err != nil {
		return nil, fmt.Errorf("accelerator report %s/%s: corrupt devices: %w", report.Node, report.Vendor, err)
	}
	if err := json.Unmarshal([]byte(capabilities), &report.Capabilities); err != nil {
		return nil, fmt.Errorf("accelerator report %s/%s: corrupt capabilities: %w", report.Node, report.Vendor, err)
	}
	// report.DeviceHolders starts nil; a stored 'null' leaves it nil ("agent
	// did not look"), '[]' makes it non-nil empty ("looked, none present").
	// Keeping the two apart is load-bearing for the controller's reset gate.
	if err := json.Unmarshal([]byte(holders), &report.DeviceHolders); err != nil {
		return nil, fmt.Errorf("accelerator report %s/%s: corrupt device holders: %w", report.Node, report.Vendor, err)
	}
	if err := report.Validate(); err != nil {
		return nil, fmt.Errorf("accelerator report %s/%s: corrupt persisted report: %w", report.Node, report.Vendor, err)
	}
	return &report, nil
}

// --- action queue ---

// EnqueueAction queues a; an action with its ID that is already queued,
// taken or done stays as it is. An action with its ID that was withdrawn
// before any agent took it is queued again as a: a step walked back to
// EVALUATING runs again with the same action ID, and no agent has run it.
func (q *Queries) EnqueueAction(ctx context.Context, node string, a types.Action) error {
	params, err := json.Marshal(a.Params)
	if err != nil {
		return err
	}
	now := ts(time.Now())
	_, err = q.db.ExecContext(ctx, `
		INSERT INTO actions (id, node, incident_id, type, params, timeout_ns, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			state='pending', node=excluded.node, incident_id=excluded.incident_id,
			type=excluded.type, params=excluded.params, timeout_ns=excluded.timeout_ns,
			result='', lease_token='', lease_expires_at_ns=0, executor_boot_id='',
			created_at=excluded.created_at, updated_at=excluded.updated_at
		WHERE actions.state='cancelled' AND actions.attempts=0`,
		a.ID, node, a.IncidentID, string(a.Type), string(params), int64(a.Timeout), now, now)
	return err
}

// ClaimNextAction atomically claims the oldest action eligible for normal
// dispatch on node.
func (c *Core) ClaimNextAction(ctx context.Context, node, bootID string, leaseDuration time.Duration) (*types.QueuedAction, error) {
	return c.claimNextAction(ctx, node, bootID, leaseDuration, "")
}

// ClaimNextRestorativeAction atomically claims only restore_accelerator_host.
// It is deliberately separate from ClaimNextAction because an emergency stop
// must never inspect and lease an arbitrary action merely to learn its type.
// Host restore only reverses a quiesce KubeNeuron recorded itself, so it is
// safe to keep monitoring recovery available while new remediation is stopped.
func (c *Core) ClaimNextRestorativeAction(ctx context.Context, node, bootID string, leaseDuration time.Duration) (*types.QueuedAction, error) {
	return c.claimNextAction(ctx, node, bootID, leaseDuration, types.ActionRestoreAcceleratorHost)
}

func (c *Core) claimNextAction(ctx context.Context, node, bootID string, leaseDuration time.Duration, onlyType types.ActionType) (*types.QueuedAction, error) {
	if leaseDuration <= 0 {
		return nil, fmt.Errorf("claim action: lease duration must be positive")
	}
	if c.NodeLock == "" && onlyType != "" {
		// The restorative claim gives only an action no incident owns, so
		// there is no action of an earlier step to withdraw first.
		return c.claimNextActionOn(ctx, c.db, node, bootID, leaseDuration, onlyType, time.Now())
	}
	tx, err := c.SQL.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("claim action: begin: %w", err)
	}
	w := c.wrap(tx)
	if c.NodeLock != "" {
		if _, err := w.ExecContext(ctx, c.NodeLock, node); err != nil {
			_ = tx.Rollback()
			return nil, fmt.Errorf("claim action: lock node %s: %w", node, err)
		}
	}
	// One instant for the withdrawal and the claim: a lease that ends between
	// two readings of the clock would be left by the first and claimed by the
	// second.
	now := time.Now()
	if onlyType == "" {
		if err := withdrawEarlierStepActions(ctx, w, node, now); err != nil {
			_ = tx.Rollback()
			return nil, err
		}
	}
	claimed, err := c.claimNextActionOn(ctx, w, node, bootID, leaseDuration, onlyType, now)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		_ = tx.Rollback()
		return nil, err
	}
	// Nothing to claim still commits: the dead-lettering above is work done.
	if cerr := tx.Commit(); cerr != nil {
		return nil, fmt.Errorf("claim action: commit: %w", cerr)
	}
	return claimed, err
}

// withdrawEarlierStepActions cancels, before a claim on node, each action of
// an executing incident that is not the incident's current action and that no
// agent holds: never taken, or taken by an agent whose lease ended without an
// answer. Each one gets the incident's withdraw-action audit entry.
//
// A step can end while its agent still holds the action: the controller stops
// waiting at the step's timeout, the lease runs for at least an hour, and the
// transition that leaves the step withdraws only what no agent holds. Once
// the incident ran a later step, the claim, which gives the oldest action of
// an executing incident, gave the ended step's action again when its lease
// ended, ahead of the action of the step the incident runs. The current
// action's ID is derived from the incident's step and attempt, so it is told
// apart here, in the claim's transaction, and not by a pass that runs later.
func withdrawEarlierStepActions(ctx context.Context, db DBTX, node string, now time.Time) error {
	rows, err := db.QueryContext(ctx, `
		SELECT a.id, a.type, a.attempts, a.incident_id, inc.step_index, inc.attempt, inc.dry_run
		FROM actions AS a
		JOIN incidents AS inc ON inc.id=a.incident_id
		WHERE a.node=? AND a.incident_id<>''
		  AND inc.state=`+executingIncidentState+`
		  AND (a.state='pending' OR (a.state='leased' AND a.lease_expires_at_ns <= ?))
		ORDER BY a.id`,
		node, now.UnixNano())
	if err != nil {
		return fmt.Errorf("claim action: read actions of earlier steps: %w", err)
	}
	type earlier struct {
		id, typ, incidentID string
		taken, dryRun       bool
	}
	var stale []earlier
	for rows.Next() {
		var e earlier
		var attempts, step, attempt, dryRun int
		if err := rows.Scan(&e.id, &e.typ, &attempts, &e.incidentID, &step, &attempt, &dryRun); err != nil {
			_ = rows.Close()
			return fmt.Errorf("claim action: read actions of earlier steps: %w", err)
		}
		if e.id != store.IncidentActionID(e.incidentID, step, attempt) {
			e.taken, e.dryRun = attempts > 0, dryRun != 0
			stale = append(stale, e)
		}
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("claim action: read actions of earlier steps: %w", err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("claim action: read actions of earlier steps: %w", err)
	}
	q := Queries{db: db}
	for _, e := range stale {
		res, err := db.ExecContext(ctx, `
			UPDATE actions
			SET state='cancelled', lease_token='', lease_expires_at_ns=0, updated_at=?
			WHERE id=?
			  AND (state='pending' OR (state='leased' AND lease_expires_at_ns <= ?))`,
			ts(now), e.id, now.UnixNano())
		if err != nil {
			return fmt.Errorf("claim action: withdraw action %s: %w", e.id, err)
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			continue
		}
		if err := q.AppendAudit(ctx, &types.AuditEntry{
			IncidentID: e.incidentID, Time: now,
			FromState: types.StateExecuting, ToState: types.StateExecuting,
			Actor: "system", Action: "withdraw-action",
			Params: map[string]string{"action_id": e.id, "action": e.typ},
			Result: store.WithdrawnActionResult(e.id, types.ActionType(e.typ), "of an earlier step", e.taken),
			DryRun: e.dryRun,
		}); err != nil {
			return fmt.Errorf("claim action: record withdrawn action %s: %w", e.id, err)
		}
	}
	return nil
}

func (c *Core) claimNextActionOn(ctx context.Context, db DBTX, node, bootID string, leaseDuration time.Duration, onlyType types.ActionType, now time.Time) (*types.QueuedAction, error) {
	token, err := newLeaseToken()
	if err != nil {
		return nil, fmt.Errorf("claim action: generate lease token: %w", err)
	}
	nowNS := now.UnixNano()
	minimumLeaseNS := int64(leaseDuration)
	// The lease outlives the action's own deadline by the reporting grace.
	//
	// Sized exactly at the deadline, it made a timing-out action's result
	// unreportable BY CONSTRUCTION: the executor cancels the work at T and
	// POSTs the reason a moment later, and CompleteClaimedAction requires
	// lease_expires_at_ns > now. So the only result worth having — why it timed
	// out, which processes still held the device — was the one guaranteed to be
	// refused, and the controller saw a generic timeout with no cause. The row
	// also read as reclaimable, so the action could be dispatched again: for
	// the shipped 12h WaitIdle rung, another twelve hours of a GPU held out of
	// service before anything changes.
	//
	// The grace is types.AgentResultGrace, the same value the controller waits
	// beyond the agent's budget, because a controller listening for an answer
	// the store will reject is worse than one that does not wait at all.
	resultGraceNS := int64(types.AgentResultGrace)

	// Dead-letter poison actions before claiming. An action that has exhausted
	// its attempt budget and is provably not executing — pending, or leased with
	// an expired lease — must leave the claimable pool for good rather than be
	// re-leased on every expiry forever. A genuinely in-flight action (unexpired
	// lease) is left untouched so the boot-ID/lease completion contract holds
	// for work that may still be running.
	deadLetterTypeFilter := ""
	if onlyType != "" {
		deadLetterTypeFilter = " AND type=?"
	}
	deadLetterArgs := []any{ts(now), node}
	if onlyType != "" {
		deadLetterArgs = append(deadLetterArgs, string(onlyType))
	}
	deadLetterArgs = append(deadLetterArgs, MaxActionAttempts, nowNS)
	if res, err := db.ExecContext(ctx, `
		UPDATE actions
		SET state='dead', lease_token='', lease_expires_at_ns=0, updated_at=?
		WHERE node=?`+deadLetterTypeFilter+` AND attempts>=?
		  AND (state='pending' OR (state='leased' AND lease_expires_at_ns <= ?))`,
		deadLetterArgs...); err != nil {
		return nil, fmt.Errorf("claim action: dead-letter exhausted actions: %w", err)
	} else if n, _ := res.RowsAffected(); n > 0 {
		// Counted, because this is the moment work stops being retried.
		metrics.DeadLettered.WithLabelValues("actions").Add(float64(n))
	}

	// The claim is atomic under concurrency without FOR UPDATE SKIP LOCKED.
	// Every concurrent claimer's inner SELECT deterministically resolves to the
	// same oldest candidate, so they serialize on that one row's write lock; the
	// OUTER claimable-state predicate is then re-checked against the row each
	// waiter finally sees. Once the winner has leased it the row is no longer
	// pending-or-expired, so every loser updates zero rows and reports no work.
	// This both prevents the double-lease (two claimers overwriting one row's
	// token and double-counting attempts) and preserves "at most one unexpired
	// lease per node": SKIP LOCKED is intentionally absent here because it would
	// let a loser lease a different action for the same node and break that
	// invariant.
	//
	// The action of a health check that has ended is not a candidate. The run
	// leaves 'queued' when it completes, fails, is cancelled or times out, and
	// from then on nothing waits for the action's result. A check can time out
	// while its agent still holds the lease, and the deadline leaves such an
	// action leased. Once that lease expired, the action was claimed again:
	// another hour in which no other action of the node could start, up to
	// MaxActionAttempts times. The health-check reconciliation cancels the
	// action after its lease has expired; it is passed over here as well, in
	// the claim itself, because an agent can poll before that pass runs. An
	// action with no health-check run of its ID, such as an incident's or a
	// janitor's, is not affected.
	//
	// On a node a GPUNodeConfig pauses, the claim gives only
	// restore_accelerator_host, as under the global pause, and so nothing else
	// that was queued before the pause reaches the node. The pause is read in
	// this statement, not by a query of its own.
	candidateTypeFilter := ""
	if onlyType != "" {
		candidateTypeFilter = " AND candidate.type=?"
	}
	claimArgs := []any{token, nowNS, minimumLeaseNS, minimumLeaseNS, resultGraceNS, bootID, ts(now), node}
	if onlyType != "" {
		claimArgs = append(claimArgs, string(onlyType))
	}
	claimArgs = append(claimArgs, nowNS, MaxActionAttempts, nowNS, string(types.ResourceHealthCheckRun),
		string(types.ActionRestoreAcceleratorHost), nowNS)
	row := db.QueryRowContext(ctx, `
		UPDATE actions
		SET state='leased', lease_token=?,
		    lease_expires_at_ns=? + (CASE WHEN timeout_ns > ? THEN timeout_ns ELSE ? END) + ?,
		    attempts=attempts+1, executor_boot_id=?,
		    updated_at=?
		WHERE id = (
			SELECT candidate.id
			FROM actions AS candidate
			WHERE candidate.node=?`+candidateTypeFilter+`
			  AND (candidate.state='pending'
			       OR (candidate.state='leased' AND candidate.lease_expires_at_ns <= ?))
			  AND candidate.attempts < ?
			  AND NOT EXISTS (
				SELECT 1 FROM actions AS held
				WHERE held.node=candidate.node
				  AND held.state='leased'
				  AND held.lease_expires_at_ns > ?
			  )
			  AND NOT EXISTS (
				SELECT 1 FROM incidents AS inc
				WHERE inc.id=candidate.incident_id
				  AND inc.state<>`+executingIncidentState+`
			  )
			  AND NOT EXISTS (
				SELECT 1 FROM operational_resources AS run
				WHERE run.kind=?
				  AND run.id=`+healthCheckRunOfCandidate+`
				  AND run.state<>'queued'
			  )
			  AND (candidate.type=?
			       OR NOT EXISTS (
				SELECT 1 FROM nodes AS paused
				WHERE paused.name=candidate.node
				  AND paused.paused<>0
			  ))
			ORDER BY candidate.created_at, candidate.id
			LIMIT 1
		)
		  AND (state='pending' OR (state='leased' AND lease_expires_at_ns <= ?))
		RETURNING id, node, incident_id, type, params, timeout_ns, state, result,
		          lease_token, lease_expires_at_ns, attempts, executor_boot_id`,
		claimArgs...)
	return scanAction(row)
}

// CancelUnclaimedActionsForIncident cancels the incident's actions that no
// agent holds and returns each one it cancelled, ordered by ID, so that the
// caller can record them in the same transaction. A 'pending' action was never
// delivered, and a 'leased' action whose lease has expired is not executing
// (the lease is the node's promise to be running it), so both are cancelled.
// An action under an unexpired lease is left alone: it may still be executing
// on the node, and its result is still accepted.
func (q *Queries) CancelUnclaimedActionsForIncident(ctx context.Context, incidentID string) ([]store.CancelledAction, error) {
	if incidentID == "" {
		return nil, fmt.Errorf("cancel actions: incident ID is required")
	}
	now := time.Now()
	rows, err := q.db.QueryContext(ctx, `
		UPDATE actions SET state='cancelled', lease_token='', updated_at=?
		WHERE incident_id=?
		  AND (state='pending'
		       OR (state='leased' AND lease_expires_at_ns <= ?))
		RETURNING id, type, attempts`,
		ts(now), incidentID, now.UnixNano())
	if err != nil {
		return nil, fmt.Errorf("cancel actions of incident %s: %w", incidentID, err)
	}
	defer func() { _ = rows.Close() }()
	var out []store.CancelledAction
	for rows.Next() {
		var a store.CancelledAction
		var typ string
		var attempts int
		if err := rows.Scan(&a.ID, &typ, &attempts); err != nil {
			return nil, fmt.Errorf("cancel actions of incident %s: %w", incidentID, err)
		}
		a.Type, a.Taken = types.ActionType(typ), attempts > 0
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cancel actions of incident %s: %w", incidentID, err)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// CancelPendingActionsForSafetyStop revokes every queued action after a
// fleet-wide emergency stop. The restore action is the sole exception: it
// only undoes a prior host quiesce, and blocking it can strand GPU monitoring
// off. Non-destructive work is also cancelled because a resume is a new
// authorization boundary, not permission to execute arbitrary stale work.
// A leased action with a live lease may already be running on the node, so it
// remains truthful and is never relabelled as cancelled.
func (q *Queries) CancelPendingActionsForSafetyStop(ctx context.Context) (int64, error) {
	now := time.Now()
	out, err := q.db.ExecContext(ctx, `
		UPDATE actions SET state='cancelled', lease_token='', lease_expires_at_ns=0, updated_at=?
		WHERE type<>?
		  AND (state='pending'
		       OR (state='leased' AND lease_expires_at_ns <= ?))`,
		ts(now), string(types.ActionRestoreAcceleratorHost), now.UnixNano())
	if err != nil {
		return 0, err
	}
	return out.RowsAffected()
}

func (q *Queries) NextPendingAction(ctx context.Context, node string) (*types.QueuedAction, error) {
	row := q.db.QueryRowContext(ctx, actionSelect+`
		WHERE node=? AND state='pending' ORDER BY created_at, id LIMIT 1`, node)
	return scanAction(row)
}

// storedActionResult is how a result is written to the actions table.
//
// It exists for one field. types.ActionResult.Refusal is `json:"-"` on
// purpose: the refusal code travels in AgentActionRefusalHeader because the
// result ROUTE strict-decodes, and an unknown body field would 400 every
// result posted by a newer agent to an older controller. That reasoning is
// about the WIRE and is right.
//
// The store is not the wire. Marshalling types.ActionResult straight into the
// result column applied the wire's rule to a private blob, so the code the
// header carefully preserved was dropped on the way to disk — and the
// controller never sees the HTTP response anyway: agentrpc.Execute polls the
// store. So Refusal was set by the agent, accepted by the API, persisted as
// nothing, and read back empty. idleGuardRefused could never be true and
// kubeneuron_destructive_steps_deferred_total{reason="not_idle"} — the series
// docs/reference-metrics.md offers as evidence that workloads are protected —
// was structurally pinned at zero.
//
// Embedding keeps the on-disk shape identical apart from one added key, so
// blobs written by earlier builds decode unchanged with an empty refusal.
//
// Diag, the agent's reading of a DCGM diagnostic, is kept the same way.
type storedActionResult struct {
	types.ActionResult
	Refusal string `json:"refusal,omitempty"`
	Diag    string `json:"diag,omitempty"`
}

func marshalActionResult(res types.ActionResult) ([]byte, error) {
	return json.Marshal(storedActionResult{ActionResult: res, Refusal: res.Refusal, Diag: res.Diag})
}

func unmarshalActionResult(blob string, out *types.ActionResult) error {
	var stored storedActionResult
	if err := json.Unmarshal([]byte(blob), &stored); err != nil {
		return err
	}
	*out = stored.ActionResult
	out.Refusal = stored.Refusal
	out.Diag = stored.Diag
	return nil
}

func (q *Queries) CompleteClaimedAction(ctx context.Context, actionID, leaseToken, bootID string, res types.ActionResult) error {
	if leaseToken == "" {
		return store.ErrLeaseLost
	}
	blob, err := marshalActionResult(res)
	if err != nil {
		return err
	}
	now := time.Now()
	// The boot guard binds the result to the node boot that claimed the
	// action: a result posted after an unnoticed reboot is not evidence
	// that the side effect completed on the boot that started it. An action
	// claimed with a boot ID (executor_boot_id != '') must be completed with a
	// matching one; an absent/empty completion boot ID no longer bypasses the
	// guard (it fails closed with ErrExecutorBootMismatch below). Actions
	// claimed without a boot ID (executor_boot_id='') carry no boot to check.
	out, err := q.db.ExecContext(ctx, `
		UPDATE actions
		SET state='done', result=?, lease_token='', lease_expires_at_ns=0, updated_at=?
		WHERE id=? AND state='leased' AND lease_token=? AND lease_expires_at_ns > ?
		  AND (executor_boot_id='' OR executor_boot_id=?)`,
		string(blob), ts(now), actionID, leaseToken, now.UnixNano(), bootID)
	if err != nil {
		return err
	}
	if n, _ := out.RowsAffected(); n > 0 {
		return nil
	}
	// Preserve ErrNotFound for an unknown ID; distinguish a boot mismatch
	// from a wrong/expired lease so operators see the reboot. A boot mismatch
	// is only diagnosable while the lease is otherwise current — token still
	// matching AND unexpired — but the completing boot differs from the one
	// that claimed it. An expired lease is ErrLeaseLost regardless of boot: the
	// action was reclaimable, so reporting a boot mismatch would misdiagnose it.
	current, err := q.GetAction(ctx, actionID)
	if err != nil {
		return err
	}
	if current.LeaseToken == leaseToken && current.LeaseExpiresAt.After(now) &&
		current.ExecutorBootID != "" && current.ExecutorBootID != bootID {
		return store.ErrExecutorBootMismatch
	}
	return store.ErrLeaseLost
}

func (q *Queries) CompleteAction(ctx context.Context, actionID string, res types.ActionResult) error {
	blob, err := marshalActionResult(res)
	if err != nil {
		return err
	}
	out, err := q.db.ExecContext(ctx, `
		UPDATE actions SET state='done', result=?, lease_token='', lease_expires_at_ns=0, updated_at=?
		WHERE id=? AND state='pending'`,
		string(blob), ts(time.Now()), actionID)
	if err != nil {
		return err
	}
	if n, _ := out.RowsAffected(); n > 0 {
		return nil
	}
	if _, err := q.GetAction(ctx, actionID); err != nil {
		return err
	}
	return store.ErrLeaseLost
}

// CancelPendingAction tombstones exactly one not-yet-leased queue entry.  A
// zero-row update is deliberately not success: callers must distinguish an
// action safely cancelled before dispatch from an action an agent may already
// be executing under a lease.
func (q *Queries) CancelPendingAction(ctx context.Context, actionID string) (bool, error) {
	if actionID == "" {
		return false, fmt.Errorf("cancel pending action: action ID is required")
	}
	result, err := q.db.ExecContext(ctx, `
		UPDATE actions
		SET state='cancelled', lease_token='', lease_expires_at_ns=0, updated_at=?
		WHERE id=? AND state='pending'`, ts(time.Now()), actionID)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

// CancelUnissuedAction races the first lease claim in a single SQL statement.
func (q *Queries) CancelUnissuedAction(ctx context.Context, id string) (bool, error) {
	result, err := q.db.ExecContext(ctx, `UPDATE actions SET state='cancelled', updated_at=?
		WHERE id=? AND state='pending' AND attempts=0`, ts(time.Now()), id)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

// CancelUnheldAction tombstones exactly one action that no live lease holds:
// one still pending, or one whose lease has expired. The lease is the node's
// promise to be running the action, so an expired one is provably not
// executing, as CancelUnclaimedActionsForIncident has it. An action under a live
// lease may still be running on its node and is left exactly as it is, token
// and expiry included, so its agent can still post the result. The predicate
// is re-checked against the row the update finally writes, so a claim that
// leases the action first makes this a zero-row update, and a claim after it
// finds nothing to lease. False means nothing was cancelled: the action is
// held, already terminal, or unknown.
func (q *Queries) CancelUnheldAction(ctx context.Context, actionID string) (bool, error) {
	if actionID == "" {
		return false, fmt.Errorf("cancel unheld action: action ID is required")
	}
	now := time.Now()
	result, err := q.db.ExecContext(ctx, `
		UPDATE actions
		SET state='cancelled', lease_token='', lease_expires_at_ns=0, updated_at=?
		WHERE id=?
		  AND (state='pending' OR (state='leased' AND lease_expires_at_ns <= ?))`,
		ts(now), actionID, now.UnixNano())
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

// terminalActionStates is the SQL half of types.QueuedAction.Terminal(): the
// three states from which an action can never make further progress. Written
// once so the prune, the enqueue of a restore and the Go predicate cannot
// disagree about how many there are — which they have, repeatedly, one
// omission per round.
const terminalActionStates = `('done','dead','cancelled')`

// terminalEventStates is the same idea for the event outbox, which
// terminalises two ways: 'done' delivered, 'dead' exhausted MaxEventAttempts.
// Written beside its sibling so the next person adding a queue sees that this
// is how the question is asked here.
const terminalEventStates = `('done','dead')`

// EnqueueUnlessUnfinished queues a, an action that no incident owns, unless
// node already has an unfinished one of its type that no incident owns. It
// returns the ID of the action that counts: a's own, or that of the unfinished
// one, the oldest of several, which is also the one the agent gets first.
//
// The check and the insert are one transaction under the node's lock, the one
// a claim takes, so of several callers one queues its action and the others
// get the ID of that one.
//
// Finished ones go in the same transaction, in all three terminal states: a
// node that needs many attempts does not keep a row for each until retention,
// and none of them, whose stored result no agent would replace, is taken for
// the attempt in flight. a's ID must be new: an agent refuses an ID it has
// reported, whether or not the queue still has its row.
func (c *Core) EnqueueUnlessUnfinished(ctx context.Context, node string, a types.Action) (string, error) {
	if a.IncidentID != "" {
		return "", fmt.Errorf("enqueue unless unfinished: action %s belongs to incident %s", a.ID, a.IncidentID)
	}
	tx, err := c.SQL.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("enqueue unless unfinished: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	w := c.wrap(tx)
	if c.NodeLock != "" {
		if _, err := w.ExecContext(ctx, c.NodeLock, node); err != nil {
			return "", fmt.Errorf("enqueue unless unfinished: lock node %s: %w", node, err)
		}
	}
	if _, err := w.ExecContext(ctx,
		`DELETE FROM actions WHERE node=? AND type=? AND incident_id='' AND state IN `+terminalActionStates,
		node, string(a.Type)); err != nil {
		return "", fmt.Errorf("enqueue unless unfinished: drop finished actions: %w", err)
	}
	id := a.ID
	err = w.QueryRowContext(ctx,
		`SELECT id FROM actions WHERE node=? AND type=? AND incident_id='' AND state NOT IN `+terminalActionStates+`
		ORDER BY created_at, id LIMIT 1`, node, string(a.Type)).Scan(&id)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if err := (&Queries{db: w}).EnqueueAction(ctx, node, a); err != nil {
			return "", fmt.Errorf("enqueue unless unfinished: %w", err)
		}
	case err != nil:
		return "", fmt.Errorf("enqueue unless unfinished: read unfinished actions: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("enqueue unless unfinished: commit: %w", err)
	}
	return id, nil
}

func (q *Queries) GetAction(ctx context.Context, actionID string) (*types.QueuedAction, error) {
	row := q.db.QueryRowContext(ctx, actionSelect+` WHERE id=?`, actionID)
	return scanAction(row)
}

const actionSelect = `
	SELECT id, node, incident_id, type, params, timeout_ns, state, result,
	       lease_token, lease_expires_at_ns, attempts, executor_boot_id
	FROM actions`

func scanAction(r rowScanner) (*types.QueuedAction, error) {
	var qa types.QueuedAction
	var actionType, params, state, result string
	var timeoutNS, leaseExpiresAtNS int64
	err := r.Scan(&qa.Action.ID, &qa.Node, &qa.IncidentID, &actionType, &params, &timeoutNS, &state, &result,
		&qa.LeaseToken, &leaseExpiresAtNS, &qa.Attempts, &qa.ExecutorBootID)
	if err == sql.ErrNoRows {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	qa.Action.Type = types.ActionType(actionType)
	qa.Action.Timeout = time.Duration(timeoutNS)
	if err := json.Unmarshal([]byte(params), &qa.Action.Params); err != nil {
		return nil, fmt.Errorf("action %s: corrupt params: %w", qa.Action.ID, err)
	}
	qa.Done = state == "done"
	qa.Cancelled = state == "cancelled"
	// The third terminal state, set here so QueuedAction.Terminal() can be the
	// only place anyone has to know there are three.
	qa.Dead = state == "dead"
	if state == "leased" && leaseExpiresAtNS > 0 {
		qa.LeaseExpiresAt = time.Unix(0, leaseExpiresAtNS).UTC()
	} else {
		qa.LeaseToken = ""
	}
	if qa.Done && result != "" {
		qa.Result = &types.ActionResult{}
		if err := unmarshalActionResult(result, qa.Result); err != nil {
			return nil, fmt.Errorf("action %s: corrupt result: %w", qa.Action.ID, err)
		}
	}
	return &qa, nil
}

func newLeaseToken() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw[:]), nil
}

// --- events / workflow outbox ---

func (c *Core) WriteEvent(ctx context.Context, ev *types.AgentEvent) (bool, error) {
	return c.ArchiveAndEnqueueEvent(ctx, ev)
}

func (c *Core) ArchiveAndEnqueueEvent(ctx context.Context, ev *types.AgentEvent) (bool, error) {
	tx, err := c.SQL.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin event archive transaction: %w", err)
	}
	rollback := func(cause error) (bool, error) {
		if rbErr := tx.Rollback(); rbErr != nil && rbErr != sql.ErrTxDone {
			return false, fmt.Errorf("%w (rollback failed: %w)", cause, rbErr)
		}
		return false, cause
	}

	// The neutral fault envelope and PCI address must survive the archive round
	// trip: the controller classifies the event AFTER reading it back from the
	// outbox, so a fallback event carrying XID=0 + Fault{nvidia, ecc-dbe} whose
	// Fault was dropped here would classify as non-actionable and open no
	// incident. A nil Fault marshals to the empty string so legacy rows (which
	// only ever carried an XID) and genuine no-fault events both scan back to a
	// nil Fault rather than a fabricated one.
	faultJSON := ""
	if ev.Fault != nil {
		blob, err := json.Marshal(ev.Fault)
		if err != nil {
			return rollback(fmt.Errorf("marshal event fault: %w", err))
		}
		faultJSON = string(blob)
	}

	// RETURNING keeps this portable: PostgreSQL has no LastInsertId, and a
	// conflicting (duplicate) insert returns no row on both engines.
	var eventRowID int64
	err = c.wrap(tx).QueryRowContext(ctx, `
		INSERT INTO events (event_id, node, gpu_index, gpu_uuid, xid, raw, timestamp, fault_json, pci_addr)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT DO NOTHING
		RETURNING id`,
		ev.EventID, ev.Node, ev.GPUIndex, ev.GPUUUID, ev.XID, ev.Raw, ts(ev.Timestamp),
		faultJSON, ev.PCIAddr).Scan(&eventRowID)
	if errors.Is(err, sql.ErrNoRows) {
		if err := tx.Commit(); err != nil {
			return false, fmt.Errorf("commit duplicate event archive: %w", err)
		}
		return false, nil
	}
	if err != nil {
		return rollback(fmt.Errorf("archive agent event: %w", err))
	}
	now := ts(time.Now())
	if _, err := c.wrap(tx).ExecContext(ctx, `
		INSERT INTO event_outbox (event_row_id, created_at, updated_at)
		VALUES (?, ?, ?)`, eventRowID, now, now); err != nil {
		return rollback(fmt.Errorf("enqueue archived event: %w", err))
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit event archive and enqueue: %w", err)
	}
	return true, nil
}

func (c *Core) ClaimNextEvent(ctx context.Context, workerID string, leaseDuration time.Duration) (*store.ClaimedEvent, error) {
	if workerID == "" {
		return nil, fmt.Errorf("claim event: worker ID is required")
	}
	if leaseDuration <= 0 {
		return nil, fmt.Errorf("claim event: lease duration must be positive")
	}
	token, err := newLeaseToken()
	if err != nil {
		return nil, fmt.Errorf("claim event: generate lease token: %w", err)
	}
	now := time.Now()
	nowNS := now.UnixNano()
	expiresAtNS := now.Add(leaseDuration).UnixNano()

	// Dead-letter poison events before claiming, mirroring the action queue. An
	// event that has exhausted its attempt budget and is provably not being
	// processed — pending, or leased with an expired lease — leaves the
	// claimable pool for good rather than re-leasing on every expiry and
	// aborting each drain batch forever. An event under an unexpired lease is
	// left untouched so a worker still holding a valid claim can complete it.
	if res, err := c.db.ExecContext(ctx, `
		UPDATE event_outbox
		SET state='dead', lease_owner='', lease_token='', lease_expires_at_ns=0, updated_at=?
		WHERE attempts>=?
		  AND (state='pending' OR (state='leased' AND lease_expires_at_ns <= ?))`,
		ts(now), MaxEventAttempts, nowNS); err != nil {
		return nil, fmt.Errorf("claim event: dead-letter exhausted events: %w", err)
	} else if n, _ := res.RowsAffected(); n > 0 {
		metrics.DeadLettered.WithLabelValues("events").Add(float64(n))
	}

	var outboxID int64
	// The outbox is a parallel work queue with no per-worker exclusivity, so
	// FOR UPDATE SKIP LOCKED (PostgreSQL) lets each concurrent worker lock and
	// claim a distinct row instead of two claimers picking the same one under
	// READ COMMITTED. The OUTER state predicate re-checks the row at UPDATE time
	// so that, even where the dialect has no skip-locked clause (SQLite), a
	// stale candidate that was leased out from under this claimer updates zero
	// rows rather than being re-leased. SQLite serializes writers on one
	// connection, so its empty clause is already safe.
	err = c.db.QueryRowContext(ctx, `
		UPDATE event_outbox
		SET state='leased', attempts=attempts+1, lease_owner=?, lease_token=?,
		    lease_expires_at_ns=?, updated_at=?
		WHERE id = (
			SELECT candidate.id
			FROM event_outbox AS candidate
			WHERE candidate.attempts < ?
			  AND (candidate.state='pending'
			       OR (candidate.state='leased' AND candidate.lease_expires_at_ns <= ?))
			ORDER BY candidate.created_at, candidate.id
			LIMIT 1`+c.SkipLocked+`
		)
		  AND (state='pending' OR (state='leased' AND lease_expires_at_ns <= ?))
		RETURNING id`,
		workerID, token, expiresAtNS, ts(now), MaxEventAttempts, nowNS, nowNS).Scan(&outboxID)
	if err == sql.ErrNoRows {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("claim event: %w", err)
	}

	// Re-read filtered on the lease token this claim just issued: if the row was
	// leased out from under us (a stall past the lease before this read), the
	// token no longer matches and scanClaimedEvent reports no work rather than
	// this worker adopting another worker's claim.
	row := c.db.QueryRowContext(ctx, eventOutboxSelect+` WHERE o.id=? AND o.lease_token=?`, outboxID, token)
	claimed, err := scanClaimedEvent(row)
	if err != nil {
		return nil, err
	}
	return claimed, nil
}

func (c *Core) ProcessClaimedEvent(ctx context.Context, outboxID int64, leaseToken string, fn func(store.Tx) error) error {
	if fn == nil {
		return fmt.Errorf("process claimed event: callback is required")
	}
	tx, err := c.SQL.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin claimed-event transaction: %w", err)
	}
	rollback := func(cause error) error {
		if rbErr := tx.Rollback(); rbErr != nil && rbErr != sql.ErrTxDone {
			return fmt.Errorf("%w (rollback failed: %w)", cause, rbErr)
		}
		return cause
	}

	q := c.txQueries(tx)
	if err := q.requireCurrentEventLease(ctx, outboxID, leaseToken, time.Now()); err != nil {
		return rollback(err)
	}
	if err := fn(q); err != nil {
		return rollback(err)
	}
	// CompleteClaimedEvent repeats the predicate at the point of commit: the
	// callback may have run long enough for the lease to expire. Returning
	// ErrEventLeaseLost rolls every callback mutation back in that case.
	if err := q.CompleteClaimedEvent(ctx, outboxID, leaseToken); err != nil {
		return rollback(err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit claimed-event transaction: %w", err)
	}
	return nil
}

func (q *Queries) CompleteClaimedEvent(ctx context.Context, outboxID int64, leaseToken string) error {
	if outboxID <= 0 || leaseToken == "" {
		return store.ErrEventLeaseLost
	}
	now := time.Now()
	res, err := q.db.ExecContext(ctx, `
		UPDATE event_outbox
		SET state='done', lease_owner='', lease_token='', lease_expires_at_ns=0,
		    completed_at=?, updated_at=?
		WHERE id=? AND state='leased' AND lease_token=? AND lease_expires_at_ns > ?`,
		ts(now), ts(now), outboxID, leaseToken, now.UnixNano())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	var exists int
	err = q.db.QueryRowContext(ctx, `SELECT 1 FROM event_outbox WHERE id=?`, outboxID).Scan(&exists)
	if err == sql.ErrNoRows {
		return store.ErrNotFound
	}
	if err != nil {
		return err
	}
	return store.ErrEventLeaseLost
}

func (q *Queries) requireCurrentEventLease(ctx context.Context, outboxID int64, leaseToken string, now time.Time) error {
	if outboxID <= 0 || leaseToken == "" {
		return store.ErrEventLeaseLost
	}
	var id int64
	err := q.db.QueryRowContext(ctx, `
		SELECT id FROM event_outbox
		WHERE id=? AND state='leased' AND lease_token=? AND lease_expires_at_ns > ?`,
		outboxID, leaseToken, now.UnixNano()).Scan(&id)
	if err == nil {
		return nil
	}
	if err != sql.ErrNoRows {
		return err
	}
	var exists int
	err = q.db.QueryRowContext(ctx, `SELECT 1 FROM event_outbox WHERE id=?`, outboxID).Scan(&exists)
	if err == sql.ErrNoRows {
		return store.ErrNotFound
	}
	if err != nil {
		return err
	}
	return store.ErrEventLeaseLost
}

const eventOutboxSelect = `
	SELECT o.id, e.event_id, e.node, e.gpu_index, e.gpu_uuid, e.xid, e.raw, e.timestamp,
	       e.fault_json, e.pci_addr,
	       o.attempts, o.lease_token, o.lease_expires_at_ns
	FROM event_outbox AS o
	JOIN events AS e ON e.id=o.event_row_id`

func scanClaimedEvent(r rowScanner) (*store.ClaimedEvent, error) {
	var claimed store.ClaimedEvent
	var timestamp, faultJSON string
	var leaseExpiresAtNS int64
	err := r.Scan(&claimed.OutboxID, &claimed.Event.EventID, &claimed.Event.Node,
		&claimed.Event.GPUIndex, &claimed.Event.GPUUUID, &claimed.Event.XID,
		&claimed.Event.Raw, &timestamp, &faultJSON, &claimed.Event.PCIAddr,
		&claimed.Attempt, &claimed.LeaseToken, &leaseExpiresAtNS)
	if err == sql.ErrNoRows {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	// An empty fault_json ("no fault", including every legacy row) leaves Fault
	// nil, keeping the XID-vs-Fault authority distinction the classifier depends
	// on; a stored envelope is rehydrated so the fallback detection source
	// survives the durable round trip.
	if faultJSON != "" {
		var fault types.FaultSignal
		if err := json.Unmarshal([]byte(faultJSON), &fault); err != nil {
			return nil, fmt.Errorf("event outbox %d: corrupt fault envelope: %w", claimed.OutboxID, err)
		}
		claimed.Event.Fault = &fault
	}
	claimed.Event.Timestamp = parseTS(timestamp)
	if claimed.LeaseToken == "" || leaseExpiresAtNS <= 0 {
		return nil, fmt.Errorf("event outbox %d: claimed row has no active lease", claimed.OutboxID)
	}
	claimed.LeaseExpiresAt = time.Unix(0, leaseExpiresAtNS).UTC()
	return &claimed, nil
}

// --- helpers ---

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ts uses fixed-width UTC so text comparisons preserve chronological order.
// RFC3339Nano trims trailing zeros and can reverse records within one second.
func ts(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000000000Z") }

func parseTS(s string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}

func repeat(s string, n int) string {
	out := ""
	for i := 0; i < n; i++ {
		out += s
	}
	return out
}

// isUniqueViolation reports whether err is the engine's unique-constraint
// failure: SQLite says "UNIQUE constraint failed", PostgreSQL raises SQLSTATE
// 23505 ("duplicate key value violates unique constraint"). Matching the text
// keeps sqlcore free of either driver's error type.
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") ||
		strings.Contains(msg, "duplicate key value") ||
		strings.Contains(msg, "23505")
}
