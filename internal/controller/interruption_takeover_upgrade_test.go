// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/postgres"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func TestQueuedInterruptionTakeoverAfterRC2Upgrade(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "takeover.db")
		seedRC2Deletion(t, "sqlite", path, "sqlite", 41)
		checkUpgradedTakeover(t, func() (store.Store, error) { return sqlite.Open(path) })
	})
	t.Run("postgres", func(t *testing.T) {
		dsn := os.Getenv("KUBENEURON_TEST_POSTGRES_DSN")
		if dsn == "" {
			t.Skip("KUBENEURON_TEST_POSTGRES_DSN is unset")
		}
		dsn = storetest.PostgresSchema(t, dsn)
		seedRC2Deletion(t, "pgx", dsn, "postgres", 32)
		checkUpgradedTakeover(t, func() (store.Store, error) { return postgres.Open(t.Context(), dsn) })
	})
}

// Write a deletion in progress using the last rc.2 schema and wire format.
// The current store first sees the incident when it upgrades the database.
func seedRC2Deletion(t *testing.T, driver, dsn, backend string, last int) {
	t.Helper()
	db, err := sql.Open(driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	}()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	stamp := time.Now().UTC().Add(-4 * time.Hour).Format(time.RFC3339Nano)
	exec("CREATE TABLE schema_version (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)")
	for v := 1; v <= last; v++ {
		names, err := filepath.Glob(fmt.Sprintf("../store/%s/migrations/%04d_*.sql", backend, v))
		if err != nil || len(names) != 1 {
			t.Fatalf("migration %d: %v, %v", v, names, err)
		}
		body, err := os.ReadFile(names[0])
		if err != nil {
			t.Fatal(err)
		}
		exec(string(body))
		exec("INSERT INTO schema_version VALUES ($1, $2)", v, stamp)
	}
	const pin = `{"node":"n1","node_uid":"n1","provider_id":"aws:///az/i-n1","instance_id":"i-n1","boot_id":"boot-n1"}`
	plan := `{"operation":"op-1","instance":"i-n1","phase":"deleting","pool":"gpu","planned_at":"` + stamp + `","version":1,"delete_action_id":"act","delete_target":` + pin + `}`
	exec("INSERT INTO nodes(name,platform,node_uid,boot_id) VALUES ('n1','kubernetes','n1','boot-n1')")
	exec(`INSERT INTO incidents (id,node,class,state,playbook,opened_at,updated_at,state_changed_at,last_signal_at,
			repair_node_uid,cloud_identity,remove_first,remove_first_open)
		VALUES ('legacy','n1','fell-off-bus','EXECUTING','cloud-replace',$1,$2,$3,$4,'n1',$5,$6,1)`,
		stamp, stamp, stamp, stamp, pin, plan)
}

func checkUpgradedTakeover(t *testing.T, open func() (store.Store, error)) {
	t.Helper()
	q := &takeoverQueue{
		queuePlatform: &queuePlatform{interruptionPlatform: &interruptionPlatform{}},
		machines:      &machines{uids: map[string]string{"n1": "n1"}},
		ackErr:        errors.New("ack failed"),
	}
	n := queuedSpot("n1")
	q.deliver(n)
	var receiptID int64
	var responseID string
	poll := func(restart bool) {
		t.Helper()
		st, err := open()
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := st.Close(); err != nil {
				t.Error(err)
			}
		}()
		rec := &recordingNotifier{}
		engine := interruptionEngine(t, recoverymode.Automatic, autoSettings())
		c := New(st, nil, engine, safety.NewGate(liveLimits()), safety.NewFlapDetector(100, time.Hour),
			q, nil, rec, slog.New(slog.DiscardHandler))
		c.pollInterruptions(t.Context())
		all := incidentsOn(t, st)
		if len(all) != 2 || len(replacedNodeSignals(t, st, "legacy")) != 1 {
			t.Fatalf("restart=%v: want the original replacement with one signal, got %d incidents", restart, len(all))
		}
		inc, err := st.GetIncident(t.Context(), "legacy")
		if err != nil {
			t.Fatal(err)
		}
		if restart {
			child, err := st.GetIncident(t.Context(), responseID)
			if err != nil || child.State.Terminal() {
				t.Fatal("the warning must remain open after handover on a live machine")
			}
		} else {
			child, err := st.GetOpenIncident(t.Context(), inc.Target, types.ClassCloudInterruption)
			if err != nil {
				t.Fatal(err)
			}
			responseID = child.ID
		}
		trail, err := st.AuditTrail(t.Context(), "legacy")
		if err != nil {
			t.Fatal(err)
		}
		var id int64
		for _, row := range trail {
			if row.Action == "interruption-taken-over" {
				if id != 0 || row.Params["receipt"] == "" {
					t.Fatal("duplicate or empty takeover receipt")
				}
				id = row.ID
			}
		}
		if id == 0 || (restart && id != receiptID) {
			t.Fatalf("restart=%v: takeover receipt missing or replaced", restart)
		}
		if restart {
			if q.attempts != 2 || q.pending(n.Key) || !q.wasAcked(n.Key) || len(rec.events) != 0 {
				t.Fatal("restart must finish only the acknowledgement")
			}
			return
		}
		if q.attempts != 1 || !q.pending(n.Key) || len(rec.events) != 1 {
			t.Fatal("want one notification and an unacknowledged delivery after upgrade")
		}
		receiptID = id
		// Hand the replacement to a person. Redelivery now needs the
		// persisted receipt to avoid opening an interruption incident.
		inc.State = types.StateNeedsHuman
		inc.UpdatedAt = time.Now().UTC().Add(-3 * time.Hour)
		inc.StateChangedAt = inc.UpdatedAt
		if err := st.UpdateIncident(t.Context(), inc); err != nil {
			t.Fatal(err)
		}
	}
	poll(false)
	q.ackErr = nil
	poll(true)
}
