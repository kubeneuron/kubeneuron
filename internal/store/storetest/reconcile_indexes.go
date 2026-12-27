// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"database/sql"
	"io/fs"
	"testing"
)

// ReconcileIndexes lists the indexes the two migrations have in common.
func ReconcileIndexes() []string {
	return []string{
		"idx_successor_notice_pending_pool",
		"idx_successor_open_pool",
		"idx_remove_first_open_pool",
		"idx_remove_first_unsettled_pool",
		"idx_live_machine",
		"idx_live_delete_target",
		"idx_node_open",
		"idx_open_interruptions",
		"idx_node_ended",
		"idx_autonomy_live",
		"idx_health_queued",
		"idx_actions_outstanding",
		"idx_audit_action",
		"idx_audit_entered",
		"idx_audit_authorised",
		"idx_audit_replacement",
		"idx_job_checkpoint",
	}
}

// DropReconcileIndexes checks that both stores built the same indexes and
// removes them before a migration test takes the schema back in time.
func DropReconcileIndexes(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, name := range ReconcileIndexes() {
		if _, err := db.Exec("DROP INDEX " + name); err != nil {
			t.Fatalf("dropping %s: %v", name, err)
		}
	}
}

// SeedReconcileUpgrade creates a store with the migration files shipped
// through a release. Include the older, variable-width UTC fractions.
func SeedReconcileUpgrade(t *testing.T, db *sql.DB, migrations fs.FS, last int) {
	t.Helper()
	execute := installSchema(t, db, migrations, last, "2026-01-01T00:00:00Z")
	for _, stmt := range []string{
		`INSERT INTO incidents(id,node,class,state,opened_at,updated_at,successor,successor_open,cloud_identity)
			VALUES ('a','n','driver-hang','EXECUTING','2026-01-01T00:00:00Z','2026-01-01T00:00:01Z',
				'{"pool":"p","operation":"op"}',1,'{"node_uid":"u","provider_id":"gce://project/zone/n"}')`,
		`INSERT INTO audit_log(incident_id,time,from_state,to_state,actor,action,result)
			VALUES ('a','2026-01-01T00:00:01Z','EVALUATING','EXECUTING','automatic','replace','step-start: platform.replace_node')`,
		`INSERT INTO actions(id,node,type,state,created_at,updated_at)
			VALUES ('run','n','health-check','leased','2026-01-01T00:00:00Z','2026-01-01T00:00:01Z')`,
		`INSERT INTO operational_resources(kind,id,state,payload,created_at,updated_at)
			VALUES ('health-check-run','run','timed_out','{}','2026-01-01T00:00:00Z','2026-01-01T00:00:01Z')`,
		`INSERT INTO training_checkpoint_facts(incident_id,job_uid,pod_uid,kind,checkpoint_id,received_at) VALUES
			('a','j','p','checkpoint','whole','2026-01-01T00:00:01Z'),
			('a','j','p','checkpoint','first','2026-01-01T00:00:01.1Z'),
			('a','j','p','checkpoint','next','2026-01-01T00:00:01.100000001Z')`,
	} {
		execute(stmt)
	}
}

// CheckReconcileUpgrade checks the existing work and a cutoff that excludes
// the very next nanosecond, then verifies every index was built on this store.
func CheckReconcileUpgrade(t *testing.T, db *sql.DB) {
	t.Helper()
	for want, q := range map[string]string{
		"a": `SELECT i.id FROM incidents i JOIN audit_log a ON a.incident_id=i.id
			WHERE i.successor_open=1 AND a.result='step-start: platform.replace_node'`,
		"run": `SELECT a.id FROM actions a JOIN operational_resources r ON r.id=a.id
			WHERE a.state IN ('pending','leased') AND r.kind='health-check-run' AND r.state='timed_out'`,
		"first": `SELECT checkpoint_id FROM training_checkpoint_facts
			WHERE incident_id='a' AND job_uid='j' AND kind='checkpoint'
			AND (substr(received_at,1,19) || '.' || substr(rtrim(substr(received_at,21),'Z') || '000000000',1,9))
			    <= '2026-01-01T00:00:01.100000000'
			ORDER BY (substr(received_at,1,19) || '.' || substr(rtrim(substr(received_at,21),'Z') || '000000000',1,9)) DESC LIMIT 1`,
	} {
		var got string
		if err := db.QueryRowContext(t.Context(), q).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("got %q, want %q for %s", got, want, q)
		}
	}
	DropReconcileIndexes(t, db)
}
