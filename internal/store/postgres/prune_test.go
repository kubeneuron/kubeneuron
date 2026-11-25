// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
)

func TestPruneConformance(t *testing.T) {
	storetest.Prune(t, storetest.PruneCase{
		Open: func(t *testing.T) *sqlcore.Core { return openTestStore(t).Core },
		RefuseAuditDelete: func(t *testing.T, c *sqlcore.Core, incident string) func() {
			exec := func(query string) {
				if _, err := c.SQL.Exec(query); err != nil {
					t.Fatalf("%s: %v", query, err)
				}
			}
			allow := func() {
				exec(`DROP TRIGGER IF EXISTS refuse_audit_delete ON audit_log`)
				exec(`DROP FUNCTION IF EXISTS refuse_audit_delete()`)
			}
			t.Cleanup(allow)
			exec(`CREATE FUNCTION refuse_audit_delete() RETURNS trigger LANGUAGE plpgsql
				AS $$ BEGIN RAISE EXCEPTION 'audit delete refused'; END $$`)
			exec(`CREATE TRIGGER refuse_audit_delete BEFORE DELETE ON audit_log FOR EACH ROW
				WHEN (OLD.incident_id = '` + incident + `') EXECUTE FUNCTION refuse_audit_delete()`)
			return allow
		},
	})
}

// Every statement of a retention pass finds its rows by an index, in the
// order it takes them. With a scan and a sort priced out, a plan that still
// has one has no index to use instead, whatever the statistics say.
func TestPruneStatementsReadByIndex(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	tx, err := s.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, set := range []string{"enable_seqscan", "enable_sort", "enable_incremental_sort"} {
		if _, err := tx.ExecContext(ctx, "SET LOCAL "+set+" = off"); err != nil {
			t.Fatal(err)
		}
	}
	for _, st := range s.PruneStatements() {
		rows, err := tx.QueryContext(ctx, "EXPLAIN "+st.Query, st.Args...)
		if err != nil {
			t.Fatalf("%s: %v", st.Name, err)
		}
		var plan []string
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatalf("%s: %v", st.Name, err)
			}
			plan = append(plan, line)
		}
		if err := rows.Close(); err != nil {
			t.Fatalf("%s: %v", st.Name, err)
		}
		all := strings.Join(plan, "\n")
		if strings.Contains(all, "Seq Scan") || strings.Contains(all, "Sort") {
			t.Errorf("%s scans a table or sorts:\n%s", st.Name, all)
		}
		if index := storetest.PruneIndexes[st.Name]; index != "" && !strings.Contains(all, index) {
			t.Errorf("%s does not read by %s:\n%s", st.Name, index, all)
		}
	}
}

// A pass passes over the rows another transaction holds rather than wait for
// it, and the next pass deletes them.
func TestPrunePassesOverRowsAWriterHolds(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	old := "'" + sqlcore.TS(time.Now().Add(-48*time.Hour)) + "'"
	for _, query := range []string{
		`INSERT INTO incidents (id, node, gpu_uuid, class, state, opened_at, updated_at)
			VALUES ('inc-held', 'node-a', 'GPU-1', 'ecc-dbe', 'RESOLVED', ` + old + `, ` + old + `)`,
		`INSERT INTO events (event_id, node, xid, timestamp) VALUES ('ev-held', 'node-a', 48, ` + old + `)`,
		`INSERT INTO event_outbox (event_row_id, state, created_at, updated_at)
			SELECT id, 'done', ` + old + `, ` + old + ` FROM events WHERE event_id = 'ev-held'`,
	} {
		if _, err := s.SQL.ExecContext(ctx, query); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	holder, err := s.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	for _, query := range []string{`SELECT id FROM incidents FOR UPDATE`, `SELECT id FROM event_outbox FOR UPDATE`} {
		if _, err := holder.ExecContext(ctx, query); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	pass, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	day := 24 * time.Hour
	if stats, err := s.Prune(pass, day, day); err != nil || stats != (sqlcore.PruneStats{}) {
		t.Fatalf("Prune while a writer holds the rows = %+v, %v; want nothing deleted", stats, err)
	}
	if err := holder.Rollback(); err != nil {
		t.Fatal(err)
	}
	want := sqlcore.PruneStats{Events: 1, Outbox: 1, Incidents: 1}
	if stats, err := s.Prune(ctx, day, day); err != nil || stats != want {
		t.Fatalf("Prune once the writer is done = %+v, %v; want %+v", stats, err, want)
	}
}
