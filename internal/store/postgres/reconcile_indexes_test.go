// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/stdlib"

	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
)

func seedReconcileSchema(t *testing.T, last int) (string, *sql.DB) {
	t.Helper()
	dsn := storetest.PostgresSchema(t, postgresDSN(t))
	config, schema, err := pinnedConfig(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	db := stdlib.OpenDB(*config, stdlib.OptionAfterConnect(setSearchPath(schema)))
	t.Cleanup(func() { _ = db.Close() })
	storetest.SeedReconcileUpgrade(t, db, migrationsFS, last)
	return dsn, db
}

func TestReconcileIndexesUpgrade(t *testing.T) {
	for tag, last := range map[string]int{"rc.1": 28, "rc.2": 32} {
		t.Run(tag, func(t *testing.T) {
			dsn, _ := seedReconcileSchema(t, last)
			s, err := Open(t.Context(), dsn)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			storetest.CheckReconcileUpgrade(t, s.sqlDB)
		})
	}
}

// Seed all the keys together. Even time columns are unbounded text.
// Where an earlier index already limits the combined size, split its
// budget between the fields or put the long values on different rows.
func TestLongReconcileKeys(t *testing.T) {
	for tag, last := range map[string]int{"rc.1": 28, "rc.2": 32} {
		t.Run(tag, func(t *testing.T) {
			dsn, db := seedReconcileSchema(t, last)
			const wide = `WITH wide AS (
				SELECT string_agg(md5(i::text), '' ORDER BY i) AS key FROM generate_series(1,128) i
			) `
			for _, q := range []string{
				`UPDATE incidents SET
					node=left(key,1300), class=right(key,1300), state=left(key,2681),
					successor=json_build_object('pool',key,'operation','op')::text,
					cloud_identity=json_build_object('provider_id',key||'://p/z/n','node_uid',key)::text,
					remove_first=json_build_object('pool',key,'outcome','needs-operator',
						'delete_target',json_build_object('node_uid',key))::text,
					remove_first_open=1
				 FROM wide WHERE id='a'`,
				`INSERT INTO incidents(id,node,class,state,opened_at,updated_at,resolved_at)
				 SELECT id,node,class,state,key,'',resolved FROM wide CROSS JOIN LATERAL (VALUES
				 (left(key,2692),'audit','test','EXECUTING',''),
				 (left(key,2670),'job','test','OPEN',''),
				 ('ended',left(key,2681),'test','RESOLVED',key),
				 ('waiting','n',left(key,2681),'AWAITING_APPROVAL',''),
				 (left(key,2691),left(key,2663),'cloud-interruption','OPEN','')
				 ) AS rows(id,node,class,state,resolved)`,
				`INSERT INTO audit_log(incident_id,time,from_state,to_state,actor,action,result)
				 SELECT left(key,2692),key,'OPEN',key,key,key,'' FROM wide
				 UNION ALL SELECT left(key,2692),key,'EVALUATING','EXECUTING',key,key,
					'step-start: platform.replace_node' FROM wide`,
				`INSERT INTO training_checkpoint_facts(incident_id,job_uid,pod_uid,kind,checkpoint_id,received_at)
				 SELECT left(key,2670),'j','p','checkpoint','c',key FROM wide
				 UNION ALL SELECT 'a',left(key,2666),'p','checkpoint','c',key FROM wide`,
				`INSERT INTO operational_resources(kind,id,state,payload,created_at,updated_at)
				 SELECT kind,left(key,1300),state,'{}',right(key,1300),'' FROM wide
				 CROSS JOIN (VALUES ('gpu-autonomy-plan','Draft'),('health-check-run','queued')) AS rows(kind,state)`,
				`INSERT INTO actions(id,node,type,state,created_at,updated_at)
				 SELECT left(key,2600),'n','health-check','pending','','' FROM wide`,
			} {
				if _, err := db.Exec(wide + q); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}
			s, err := Open(t.Context(), dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			var incident, receipt, node, class int
			if err := db.QueryRow(`SELECT (SELECT max(length(incident_id)) FROM audit_log),
				(SELECT max(length(incident_id)) FROM training_checkpoint_facts),
				max(length(node)), max(length(class)) FROM incidents`).Scan(&incident, &receipt, &node, &class); err != nil ||
				incident != 2692 || receipt != 2670 || node != 2681 || class != 2681 {
				t.Fatalf("after upgrade: incident %d, receipt %d, node %d, class %d, error %v", incident, receipt, node, class, err)
			}
			// Neither release had the pending flag. Migration 0034 sets
			// it to zero. Exercise this build again with the flag set.
			if _, err := db.Exec("UPDATE incidents SET successor_notice_pending=1 WHERE id='a'"); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("REINDEX INDEX idx_successor_notice_pending_pool"); err != nil {
				t.Fatal(err)
			}
			for _, name := range storetest.ReconcileIndexes() {
				var populated bool
				if err := db.QueryRow("SELECT reltuples > 0 FROM pg_class WHERE oid=$1::regclass", name).Scan(&populated); err != nil || !populated {
					t.Errorf("%s populated = %t, error %v", name, populated, err)
				}
			}
		})
	}
}

// PostgreSQL renders IN lists as array comparisons in pg_indexes.
func TestReconcileIndexPredicates(t *testing.T) {
	s, err := Open(t.Context(), storetest.PostgresSchema(t, postgresDSN(t)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	want := map[string]string{
		"idx_successor_notice_pending_pool": "(successor_notice_pending = 1)",
		"idx_successor_open_pool":           "(successor_open = 1)",
		"idx_remove_first_open_pool":        "(remove_first_open = 1)",
		"idx_remove_first_unsettled_pool":   "(remove_first_unsettled = 1)",
		"idx_live_machine":                  "((dry_run = 0) AND (cloud_identity <> 'null'::text))",
		"idx_live_delete_target":            "((dry_run = 0) AND (remove_first <> 'null'::text))",
		"idx_node_open":                     "(state <> ALL (ARRAY['RESOLVED'::text, 'EXPIRED'::text, 'SUPERSEDED'::text]))",
		"idx_open_interruptions":            "((class = 'cloud-interruption'::text) AND (state = ANY (ARRAY['OPEN'::text, 'OBSERVING'::text, 'EVALUATING'::text, 'AWAITING_APPROVAL'::text, 'EXECUTING'::text, 'VERIFYING'::text, 'NEEDS_HUMAN'::text])))",
		"idx_node_ended":                    "(state = ANY (ARRAY['RESOLVED'::text, 'EXPIRED'::text, 'SUPERSEDED'::text]))",
		"idx_autonomy_live":                 "((kind = 'gpu-autonomy-plan'::text) AND (state <> ALL (ARRAY['RolledBack'::text, 'Expired'::text])))",
		"idx_health_queued":                 "((kind = 'health-check-run'::text) AND (state = 'queued'::text))",
		"idx_actions_outstanding":           "(state = ANY (ARRAY['pending'::text, 'leased'::text]))",
		"idx_audit_action":                  "",
		"idx_audit_entered":                 "(from_state <> to_state)",
		"idx_audit_authorised":              "((to_state = 'EXECUTING'::text) AND (from_state <> 'EXECUTING'::text))",
		"idx_audit_replacement":             "((dry_run = 0) AND (result = ANY (ARRAY['step-start: platform.replace_node'::text, 'executing platform.replace_node'::text, 'step-outcome: executing platform.replace_node'::text, 'step-outcome: unknown platform.replace_node'::text])))",
		"idx_job_checkpoint":                "(kind = 'checkpoint'::text)",
	}
	names := storetest.ReconcileIndexes()
	if len(names) != len(want) {
		t.Fatalf("got %d index names, want %d", len(names), len(want))
	}
	for _, name := range names {
		var definition string
		if err := s.sqlDB.QueryRow("SELECT indexdef FROM pg_indexes WHERE schemaname=current_schema() AND indexname=$1", name).Scan(&definition); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		_, got, _ := strings.Cut(definition, " WHERE ")
		if predicate, ok := want[name]; !ok || got != predicate {
			t.Errorf("%s: WHERE %q, want %q", name, got, predicate)
		}
	}
}
