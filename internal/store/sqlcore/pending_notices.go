// SPDX-License-Identifier: Apache-2.0

package sqlcore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// AddPendingNotice stores n in the transaction or statement of q. The dedup
// key is unique among the waiting notices, so a writer that repeats a write
// it already made does not queue the notice twice.
func (q *Queries) AddPendingNotice(ctx context.Context, n *store.PendingNotice) (bool, error) {
	if n.IncidentID == "" || n.Kind == "" || n.DedupKey == "" {
		return false, fmt.Errorf("pending notice: incident, kind and dedup key are required")
	}
	if n.CreatedAt.IsZero() {
		n.CreatedAt = time.Now()
	}
	var id int64
	err := q.db.QueryRowContext(ctx, `
		INSERT INTO pending_notices (kind, incident_id, node, state, dedup_key, message, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (dedup_key) DO NOTHING
		RETURNING id`,
		n.Kind, n.IncidentID, n.Node, string(n.State), n.DedupKey, n.Message, ts(n.CreatedAt)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		n.ID, err = q.PendingNoticeID(ctx, n.DedupKey)
		return false, err
	}
	if err != nil {
		return false, fmt.Errorf("store pending notice: %w", err)
	}
	n.ID = id
	return true, nil
}

func (q *Queries) PendingNoticeID(ctx context.Context, key string) (int64, error) {
	var id int64
	err := q.db.QueryRowContext(ctx, "SELECT id FROM pending_notices WHERE dedup_key=?", key).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

func (q *Queries) ListPendingNotices(ctx context.Context) ([]*store.PendingNotice, error) {
	rows, err := q.db.QueryContext(ctx, `
		SELECT id, kind, incident_id, node, state, dedup_key, message, created_at
		FROM pending_notices ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*store.PendingNotice
	for rows.Next() {
		n, err := scanNotice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// OldestPendingNotice follows the (incident_id, id) index after delivery.
func (q *Queries) OldestPendingNotice(ctx context.Context, incidentID string) (*store.PendingNotice, error) {
	n, err := scanNotice(q.db.QueryRowContext(ctx, `
		SELECT id, kind, incident_id, node, state, dedup_key, message, created_at
		FROM pending_notices WHERE incident_id=? ORDER BY id LIMIT 1`, incidentID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return n, err
}

func scanNotice(row interface{ Scan(...any) error }) (*store.PendingNotice, error) {
	var n store.PendingNotice
	var state, created string
	if err := row.Scan(&n.ID, &n.Kind, &n.IncidentID, &n.Node, &state, &n.DedupKey, &n.Message, &created); err != nil {
		return nil, err
	}
	n.State, n.CreatedAt = types.IncidentState(state), parseTS(created)
	return &n, nil
}

func (q *Queries) OlderPendingNotice(ctx context.Context, incidentID string, id int64) (bool, error) {
	var one int
	err := q.db.QueryRowContext(ctx, `
		SELECT 1 FROM pending_notices WHERE incident_id=? AND id<? LIMIT 1`, incidentID, id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (q *Queries) PendingNoticeWaits(ctx context.Context, id int64) (bool, error) {
	var one int
	err := q.db.QueryRowContext(ctx, `SELECT 1 FROM pending_notices WHERE id=?`, id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (q *Queries) DeletePendingNotice(ctx context.Context, id int64) error {
	_, err := q.db.ExecContext(ctx, `DELETE FROM pending_notices WHERE id=?`, id)
	return err
}

func (q *Queries) SetPendingNoticeMessage(ctx context.Context, id int64, message string) error {
	_, err := q.db.ExecContext(ctx, `UPDATE pending_notices SET message=? WHERE id=?`, message, id)
	return err
}
