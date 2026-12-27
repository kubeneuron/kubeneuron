// SPDX-License-Identifier: Apache-2.0

package sqlcore

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// PruneStats counts what a retention pass deleted.
type PruneStats struct {
	Events                 int64
	Outbox                 int64
	Actions                int64
	Incidents              int64
	Audit                  int64
	Approvals              int64
	ImpactPreviews         int64
	PendingNotices         int64
	OperationalResources   int64
	OperationalIdempotency int64
	OperationalAudit       int64
	OperationalAuditHeads  int64
}

// PruneBatches sizes the batches of a retention pass. The zero value takes
// the defaults, which keep a batch on a large SQLite store well under a
// second while a pass takes no longer than one transaction would.
type PruneBatches struct {
	// Rows is how many rows a batch of the operational-data pass takes; 0
	// means 5000.
	Rows int
	// Incidents is how many incidents, with everything that refers to them,
	// or how many operational audit chains one transaction of the audit pass
	// takes; 0 means 500.
	Incidents int
	// Between, when set, runs after each batch that deleted something,
	// outside any transaction.
	Between func(context.Context)
}

func (b PruneBatches) rows() int {
	if b.Rows > 0 {
		return b.Rows
	}
	return 5000
}

func (b PruneBatches) incidents() int {
	if b.Incidents > 0 {
		return b.Incidents
	}
	return 500
}

func (b PruneBatches) between(ctx context.Context) {
	if b.Between != nil {
		b.Between(ctx)
	}
}

// The operational-data pass deletes in statements of a bounded number of rows,
// each committed on its own. A statement picks the oldest rows by an index
// on the column that ages them; on PostgreSQL it locks them as it picks them,
// so a row another writer holds or changes is left for later.
const (
	// BOTH terminal states, for the same reason the actions prune takes
	// all three of its own — and this queue got the dead-letter
	// mechanism in the same round as that one and not the prune.
	//
	// The cost here is worse than accumulation. The events delete below
	// spares any row still referenced by the outbox, so every dead
	// outbox row pins its raw event past the configured retention
	// FOREVER: kernel fault text that was promised to age out does not.
	pickOutbox = `SELECT id FROM event_outbox WHERE state IN ` + terminalEventStates + ` AND updated_at < ?
		ORDER BY state, updated_at LIMIT ?`
	// Terminal actions are prunable: 'done' completed, 'dead' exhausted its
	// attempt budget, 'cancelled' was tombstoned when its incident
	// terminalized. Leaving 'dead'/'cancelled' rows unpruned let them
	// accumulate forever.
	pickActions = `SELECT id FROM actions WHERE state IN ` + terminalActionStates + ` AND updated_at < ?
		ORDER BY state, updated_at LIMIT ?`
	// Idempotency keys are a retry boundary, not permanent user data.
	// Once their explicit expiry passes they no longer protect a client
	// retry, so retaining them would grow the write-key table forever.
	pickIdempotency = `SELECT kind, actor, idempotency_key FROM operational_idempotency WHERE expires_at < ?
		ORDER BY expires_at LIMIT ?`
	// Expired terminal summaries can be pruned without deleting their
	// audit chain. Active plans/runs are deliberately excluded even if a
	// buggy worker left an expiry in the past: reconcile must first make
	// their terminal outcome visible to an operator. 'Invalidated' and
	// 'Expired' are the terminal states of a runtime contract
	// qualification; its 'Observing' and 'ReadyForApproval' rows stay
	// until an Observe records their expiry.
	pickResources = `SELECT kind, id FROM operational_resources WHERE expires_at IS NOT NULL AND expires_at < ?
		AND state IN ('captured','uploaded','revoked','complete','completed','blocked','cancelled','failed','timed_out','permitted','incident-created','accepted','simulation-only','RolledBack','Expired','Invalidated')
		ORDER BY expires_at LIMIT ?`
)

// The events go a batch at a time in (timestamp, id) order: a batch is the
// next limit events older than the cutoff, and of those the ones no outbox
// row refers to go. An event its outbox row still refers to stays; the walk
// passes it once, and a batch stays bounded however many the outbox pins.
// The walk starts after an empty key: every event has a timestamp.
const pickEvents = `SELECT timestamp, id FROM events WHERE (timestamp, id) > (?, ?) AND timestamp < ?
	ORDER BY timestamp, id LIMIT ?`

// pruneEventIDs deletes those of n events no outbox row refers to.
func pruneEventIDs(n int) string {
	return `DELETE FROM events WHERE id IN ` + inList(n) + `
		AND NOT EXISTS (SELECT 1 FROM event_outbox WHERE event_outbox.event_row_id=events.id)`
}

// inList is a parenthesized list of n placeholders.
func inList(n int) string { return "(" + strings.TrimSuffix(strings.Repeat("?,", n), ",") + ")" }

// batchDelete deletes the rows pick selects by their key.
func (c *Core) batchDelete(table, key, pick string) string {
	return `DELETE FROM ` + table + ` WHERE ` + key + ` IN (` + pick + c.SkipLocked + `)`
}

func (c *Core) pruneOutbox() string  { return c.batchDelete("event_outbox", "id", pickOutbox) }
func (c *Core) pruneActions() string { return c.batchDelete("actions", "id", pickActions) }
func (c *Core) pruneIdempotency() string {
	return c.batchDelete("operational_idempotency", "(kind, actor, idempotency_key)", pickIdempotency)
}
func (c *Core) pruneResources() string {
	return c.batchDelete("operational_resources", "(kind, id)", pickResources)
}

// A terminal incident whose replacement is still open, or whose notice
// of a kept successor no channel has accepted yet, is not history yet:
// the successor and remove-first sweeps find the operation only through
// this row, and without it a new instance or a pool size is
// left that nobody settles. Nor is the owner of a node repair that a
// follower still waits on: the follower checks the owner's outcome,
// and the delete would drop its link, so the follower would claim
// the node as its own repair. Either ages out once the record or the
// follower ends.
const terminalOldWhere = `state IN ('RESOLVED','EXPIRED','SUPERSEDED') AND updated_at < ?
	AND successor_open=0 AND successor_notice_pending=0 AND successor_kept=0 AND remove_first_open=0
	AND remove_first_unsettled=0
	AND NOT EXISTS (
		SELECT 1 FROM node_remediation_followers AS follower
		JOIN incidents AS waiting ON waiting.id=follower.incident_id
		WHERE follower.owner_id=incidents.id
		  AND waiting.state NOT IN ('RESOLVED','EXPIRED','SUPERSEDED'))`

// pruneIncidentBatch picks the oldest incidents the audit pass may delete. The
// dialect's lock clause follows it, so on PostgreSQL the picked rows cannot
// change before the batch commits.
const pruneIncidentBatch = `SELECT id FROM incidents WHERE ` + terminalOldWhere + ` ORDER BY state, updated_at LIMIT ?`

// pruneIncidentRows deletes what refers to n incidents and then the incidents,
// in the order the foreign keys require.
//
// Delete any actions still stamped with an incident being pruned, in
// the SAME transaction, BEFORE the incident row disappears. The
// terminal-incident claim guard in ClaimNextAction (NOT EXISTS ...
// incidents ... terminal) only keeps a spared expired-lease action out
// of the pool WHILE its incident row exists; once Prune removes the
// incident the join is vacuously satisfied and a stale gpu_reset/reboot
// becomes claimable again. Actions with no matching pruned incident
// (an empty incident_id or a janitor stamp) are not in the batch and
// stay untouched.
func pruneIncidentRows(n int) []string {
	in := inList(n)
	return []string{
		`DELETE FROM approvals WHERE incident_id IN ` + in,
		`DELETE FROM impact_previews WHERE incident_id IN ` + in,
		`DELETE FROM audit_log WHERE incident_id IN ` + in,
		`DELETE FROM actions WHERE incident_id IN ` + in,
		`DELETE FROM pending_notices WHERE incident_id IN ` + in,
		`DELETE FROM incidents WHERE id IN ` + in,
	}
}

// Never cut the middle out of a hash chain. A whole operational
// chain becomes eligible only after its resource summary was pruned
// and its newest event predates the audit-retention boundary. That
// leaves every retained chain independently verifiable.
//
// A recovery policy's chain is kept whatever its age. It records
// circuit-breaker trips, and a trip holds the policy out of
// automatic until a person changes the policy; nothing is appended
// meanwhile, so an age rule would return the policy to automatic
// by itself.
//
// The automation pause's chain is kept while its newest event is a pause:
// the pause lasts until someone resumes, and the state names the actor that
// event records. Once resumed, the chain goes by age like any other.
//
// Every chain has a head row, written with its first event, so the pass
// walks the heads in key order, a window at a time, and says of each whether
// its chain goes. A head left without events goes too. Every head has a
// kind, so the walk starts after an empty key.
const (
	pruneChainWindow = `SELECT head.kind, head.resource_id, CASE WHEN
		NOT EXISTS (
			SELECT 1 FROM operational_audit AS newer
			WHERE newer.kind=head.kind AND newer.resource_id=head.resource_id AND replace(newer.time, 'Z', '') >= ?)
		AND (NOT EXISTS (
			SELECT 1 FROM operational_audit AS event
			WHERE event.kind=head.kind AND event.resource_id=head.resource_id)
		OR (head.kind <> ? AND NOT EXISTS (
			SELECT 1 FROM operational_resources AS resource
			WHERE resource.kind=head.kind AND resource.id=head.resource_id)
			AND (head.kind <> ? OR (
				SELECT last.action FROM operational_audit AS last
				WHERE last.kind=head.kind AND last.resource_id=head.resource_id
				ORDER BY last.id DESC LIMIT 1) <> 'pause')))
		THEN 1 ELSE 0 END
		FROM operational_audit_heads AS head
		WHERE (head.kind, head.resource_id) > (?, ?)
		ORDER BY head.kind, head.resource_id LIMIT ?`
)

// pruneChainRows deletes n whole chains: their events and their heads.
func pruneChainRows(n int) []string {
	in := "(VALUES " + strings.TrimSuffix(strings.Repeat("(?, ?),", n), ",") + ")"
	return []string{
		`DELETE FROM operational_audit WHERE (kind, resource_id) IN ` + in,
		`DELETE FROM operational_audit_heads WHERE (kind, resource_id) IN ` + in,
	}
}

// Prune deletes what the retention windows no longer keep. It deletes in
// batches, each a statement or a transaction of its own, and the store
// serves other writers between them, so a first pass over a long backlog
// does not hold the store for its whole length. An incident goes in one
// batch with its approvals, impact previews, audit and actions, and an
// operational audit chain goes whole. When ctx ends, Prune returns what it
// deleted until then and the error; the next pass picks up what is left.
func (c *Core) Prune(ctx context.Context, dataRetention, auditRetention time.Duration) (PruneStats, error) {
	var stats PruneStats
	now := time.Now()
	if dataRetention > 0 {
		if err := c.pruneData(ctx, ts(now.Add(-dataRetention)), &stats); err != nil {
			return stats, fmt.Errorf("prune operational data: %w", err)
		}
	}
	if auditRetention > 0 {
		boundary := now.Add(-auditRetention)
		if err := c.pruneIncidents(ctx, ts(boundary), &stats); err != nil {
			return stats, fmt.Errorf("prune audit history: %w", err)
		}
		if err := c.pruneChains(ctx, auditTimeBound(boundary), &stats); err != nil {
			return stats, fmt.Errorf("prune audit history: %w", err)
		}
	}
	if err := c.Checkpoint(ctx, c.SQL); err != nil {
		return stats, err
	}
	return stats, nil
}

// pruneData deletes the operational data older than cutoff. Each statement
// stands alone: the outbox goes before the events, so an event whose outbox
// row this pass deleted goes in the same pass, and stopping between two
// statements leaves nothing a reader would miss.
func (c *Core) pruneData(ctx context.Context, cutoff string, stats *PruneStats) error {
	limit := c.PruneBatches.rows()
	if err := c.pruneRows(ctx, &stats.Outbox, c.pruneOutbox(), cutoff, limit); err != nil {
		return err
	}
	if err := c.pruneEventRows(ctx, &stats.Events, cutoff, limit); err != nil {
		return err
	}
	if err := c.pruneRows(ctx, &stats.Actions, c.pruneActions(), cutoff, limit); err != nil {
		return err
	}
	if err := c.pruneRows(ctx, &stats.OperationalIdempotency, c.pruneIdempotency(), cutoff, limit); err != nil {
		return err
	}
	return c.pruneRows(ctx, &stats.OperationalResources, c.pruneResources(), cutoff, limit)
}

// pruneRows runs a bounded delete, whose arguments are cutoff and limit,
// until it deletes fewer rows than limit.
func (c *Core) pruneRows(ctx context.Context, count *int64, query, cutoff string, limit int) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := c.execCount(ctx, query, cutoff, limit)
		if err != nil {
			return err
		}
		*count += n
		if n > 0 {
			c.PruneBatches.between(ctx)
		}
		if n < int64(limit) {
			return nil
		}
	}
}

func (c *Core) pruneEventRows(ctx context.Context, count *int64, cutoff string, limit int) error {
	after := []any{"", int64(0)}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		rows, err := c.db.QueryContext(ctx, pickEvents, after[0], after[1], cutoff, limit)
		if err != nil {
			return err
		}
		var ids []any
		for rows.Next() {
			var stamp string
			var id int64
			if err := rows.Scan(&stamp, &id); err != nil {
				_ = rows.Close()
				return err
			}
			ids = append(ids, id)
			after = []any{stamp, id}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil || len(ids) == 0 {
			return err
		}
		n, err := c.execCount(ctx, pruneEventIDs(len(ids)), ids...)
		if err != nil {
			return err
		}
		*count += n
		if n > 0 {
			c.PruneBatches.between(ctx)
		}
		if len(ids) < limit {
			return nil
		}
	}
}

// pruneIncidents deletes the terminal incidents older than cutoff, a batch
// per transaction, each incident with what refers to it.
func (c *Core) pruneIncidents(ctx context.Context, cutoff string, stats *PruneStats) error {
	limit := c.PruneBatches.incidents()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var batch PruneStats
		var picked int
		err := c.WithTx(ctx, func(tx store.Tx) error {
			q := tx.(*transaction)
			ids, err := q.pickIDs(ctx, pruneIncidentBatch+c.SkipLocked, cutoff, limit)
			if err != nil || len(ids) == 0 {
				return err
			}
			picked = len(ids)
			counts := []*int64{&batch.Approvals, &batch.ImpactPreviews, &batch.Audit, &batch.Actions, &batch.PendingNotices, &batch.Incidents}
			for i, query := range pruneIncidentRows(len(ids)) {
				if *counts[i], err = q.execCount(ctx, query, ids...); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		stats.Approvals += batch.Approvals
		stats.ImpactPreviews += batch.ImpactPreviews
		stats.PendingNotices += batch.PendingNotices
		stats.Audit += batch.Audit
		stats.Actions += batch.Actions
		stats.Incidents += batch.Incidents
		if picked > 0 {
			c.PruneBatches.between(ctx)
		}
		if picked < limit {
			return nil
		}
	}
}

// PruneChains is the audit-chain step of Prune with the retention boundary
// given, for a test that needs the boundary to the nanosecond.
func (c *Core) PruneChains(ctx context.Context, boundary time.Time) (PruneStats, error) {
	var stats PruneStats
	err := c.pruneChains(ctx, auditTimeBound(boundary), &stats)
	return stats, err
}

// pruneChains deletes the operational audit chains whose newest event is
// older than boundary, a window of heads per transaction. The boundary is
// in auditTimeBound's encoding.
func (c *Core) pruneChains(ctx context.Context, boundary string, stats *PruneStats) error {
	limit := c.PruneBatches.incidents()
	after := []any{"", ""}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var events, heads int64
		var seen int
		err := c.WithTx(ctx, func(tx store.Tx) error {
			q := tx.(*transaction)
			rows, err := q.db.QueryContext(ctx, pruneChainWindow+c.SkipLocked,
				boundary, string(types.ResourceRecoveryPolicy), string(types.ResourceAutomationPause), after[0], after[1], limit)
			if err != nil {
				return err
			}
			var chains []any
			for rows.Next() {
				var kind, id string
				var goes int
				if err := rows.Scan(&kind, &id, &goes); err != nil {
					_ = rows.Close()
					return err
				}
				seen++
				after = []any{kind, id}
				if goes == 1 {
					chains = append(chains, kind, id)
				}
			}
			if err := rows.Close(); err != nil {
				return err
			}
			if err := rows.Err(); err != nil || len(chains) == 0 {
				return err
			}
			deletes := pruneChainRows(len(chains) / 2)
			if events, err = q.execCount(ctx, deletes[0], chains...); err != nil {
				return err
			}
			heads, err = q.execCount(ctx, deletes[1], chains...)
			return err
		})
		if err != nil {
			return err
		}
		stats.OperationalAudit += events
		stats.OperationalAuditHeads += heads
		if events+heads > 0 {
			c.PruneBatches.between(ctx)
		}
		if seen < limit {
			return nil
		}
	}
}

// pickIDs reads a column of IDs as statement arguments.
func (q *Queries) pickIDs(ctx context.Context, query string, args ...any) ([]any, error) {
	rows, err := q.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []any
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// PruneStatement is one statement of a retention pass with arguments it
// could run with.
type PruneStatement struct {
	Name  string
	Query string
	Args  []any
}

// PruneStatements lists every statement a retention pass runs, so a test can
// check each one's plan against the schema of an engine.
func (c *Core) PruneStatements() []PruneStatement {
	cutoff := ts(time.Now())
	boundary := auditTimeBound(time.Now())
	recovery := string(types.ResourceRecoveryPolicy)
	statements := []PruneStatement{
		{"outbox", c.pruneOutbox(), []any{cutoff, 5000}},
		{"events", pickEvents, []any{"", int64(0), cutoff, 5000}},
		{"event rows", pruneEventIDs(2), []any{int64(1), int64(2)}},
		{"actions", c.pruneActions(), []any{cutoff, 5000}},
		{"idempotency", c.pruneIdempotency(), []any{cutoff, 5000}},
		{"resources", c.pruneResources(), []any{cutoff, 5000}},
		{"incident batch", pruneIncidentBatch + c.SkipLocked, []any{cutoff, 500}},
		{"chain window", pruneChainWindow + c.SkipLocked, []any{boundary, recovery, string(types.ResourceAutomationPause), "", "", 500}},
	}
	for i, query := range pruneIncidentRows(2) {
		statements = append(statements, PruneStatement{fmt.Sprintf("incident rows %d", i), query, []any{"inc-1", "inc-2"}})
	}
	for i, query := range pruneChainRows(2) {
		statements = append(statements, PruneStatement{fmt.Sprintf("chain rows %d", i), query, []any{"kind", "id-1", "kind", "id-2"}})
	}
	for i := range statements {
		statements[i].Query = c.rebind(statements[i].Query)
	}
	return statements
}
