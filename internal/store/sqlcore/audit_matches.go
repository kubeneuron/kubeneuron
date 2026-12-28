// SPDX-License-Identifier: Apache-2.0

package sqlcore

import (
	"context"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kubeneuron/kubeneuron/internal/auditrows"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// AuthorisedSince reads only entries into EXECUTING by this actor. Earlier
// writers trimmed fractional zeros, so admit one extra second to the scan
// and check each candidate. The first row need not be the one we want.
func (q *Queries) AuthorisedSince(ctx context.Context, id, actor string, since time.Time) (bool, error) {
	var args []any
	where := q.keyEqual("incident_id", id, &args) + " AND substr(actor,1,128)=substr(?,1,128) AND actor=? AND to_state='EXECUTING' AND from_state<>'EXECUTING'"
	args = append(args, actor, actor)
	if !since.IsZero() {
		where += " AND " + q.keySince("time", ts(since.Add(-time.Second)), &args)
	}
	rows, err := q.db.QueryContext(ctx, "SELECT time FROM audit_log WHERE "+where, args...)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return false, err
		}
		at, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return false, err
		}
		if !at.Before(since) {
			return true, nil
		}
	}
	return false, rows.Err()
}

// AuditMatches reads the union in one snapshot. Match IDs first so that
// overlapping predicates cannot duplicate entries or change audit order.
// Only the existence of a same-state execution witness matters.
func (q *Queries) AuditMatches(ctx context.Context, id string, f store.AuditFilter) ([]*types.AuditEntry, error) {
	var parts []string
	var args []any
	branch := func(column string) string {
		return "SELECT " + column + " FROM audit_log WHERE " + q.keyEqual("incident_id", id, &args) + " AND "
	}
	in := func(values []string, placeholder string) string {
		for _, v := range values {
			args = append(args, v)
		}
		return "(" + placeholder + strings.Repeat(","+placeholder, len(values)-1) + ")"
	}
	if len(f.Actions) > 0 {
		width := "64"
		if q.Postgres {
			width = "128"
		}
		prefix := "substr(action,1," + width + ")"
		parts = append(parts, branch("id")+prefix+" IN "+in(f.Actions, "substr(?,1,"+width+")")+" AND action IN "+in(f.Actions, "?"))
	}
	if len(f.Results) > 0 {
		parts = append(parts, branch("id")+"result IN "+in(f.Results, "?"))
	}
	if f.StepOutcomes {
		// Select candidates only. The reader checks provenance with StepRecord
		// and pairs a start with the first outcome before the next boundary.
		parts = append(parts, branch("id")+"from_state=to_state AND to_state IN ('EXECUTING','EVALUATING') AND substr(result,1,?)=?")
		args = append(args, utf8.RuneCountInString(auditrows.StepOutcomePrefix), auditrows.StepOutcomePrefix)
	}
	if f.Transitions {
		parts = append(parts, branch("id")+"from_state<>to_state")
	} else if f.Entered != "" {
		parts = append(parts, branch("id")+"from_state<>to_state AND "+q.keyEqual("to_state", string(f.Entered), &args))
	}
	if f.Terminal {
		parts = append(parts, branch("id")+"to_state IN "+endedStates)
	}
	if f.RepeatedRequests {
		request := branch("id") + "from_state='AWAITING_APPROVAL' AND to_state='AWAITING_APPROVAL' AND result<>'' AND "
		var matches []string
		for _, prefix := range auditrows.ApprovalRequestPrefixes() {
			matches = append(matches, "substr(result,1,?)=?")
			args = append(args, utf8.RuneCountInString(prefix), prefix)
		}
		parts = append(parts, request+"("+strings.Join(matches, " OR ")+")")
	}
	if f.ExecutionWitness {
		parts = append(parts, branch("MAX(id)")+"from_state='EXECUTING' AND to_state='EXECUTING'")
	}
	if len(parts) == 0 {
		return nil, nil
	}
	return q.auditRows(ctx, "id IN ("+strings.Join(parts, " UNION ALL ")+")", args...)
}
