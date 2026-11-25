// SPDX-License-Identifier: Apache-2.0

package sqlite

import (
	"context"
	"strings"
	"testing"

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
			exec(`CREATE TRIGGER refuse_audit_delete BEFORE DELETE ON audit_log WHEN OLD.incident_id = '` + incident + `'
				BEGIN SELECT RAISE(ABORT, 'audit delete refused'); END`)
			return func() { exec(`DROP TRIGGER refuse_audit_delete`) }
		},
	})
}

// Every statement of a retention pass finds its rows by an index, in the
// order it takes them: none scans a table or sorts.
func TestPruneStatementsReadByIndex(t *testing.T) {
	s := openTestStore(t)
	for _, st := range s.PruneStatements() {
		rows, err := s.sqlDB.QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+st.Query, st.Args...)
		if err != nil {
			t.Fatalf("%s: %v", st.Name, err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, notUsed int
			var detail string
			if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
				t.Fatalf("%s: %v", st.Name, err)
			}
			plan = append(plan, detail)
		}
		if err := rows.Close(); err != nil {
			t.Fatalf("%s: %v", st.Name, err)
		}
		for _, step := range plan {
			// The incident and chain deletes read their list of keys.
			if strings.HasPrefix(step, "SCAN ") && !strings.HasSuffix(step, "VALUES CLAUSE") || strings.Contains(step, "TEMP B-TREE") {
				t.Errorf("%s: %s\n%s", st.Name, step, strings.Join(plan, "\n"))
			}
		}
		if index := storetest.PruneIndexes[st.Name]; index != "" && !strings.Contains(strings.Join(plan, "\n"), index) {
			t.Errorf("%s does not read by %s:\n%s", st.Name, index, strings.Join(plan, "\n"))
		}
	}
}
