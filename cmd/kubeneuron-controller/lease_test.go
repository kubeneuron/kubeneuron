// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/controller"
	"github.com/kubeneuron/kubeneuron/internal/httpapi"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store/postgres"
	storesqlite "github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// Without leader election a process always holds the Lease. With it, the
// process holds it from take until the context of that leadership ends, and
// a take that comes after the end does not make it hold it again.
func TestLeaseHoldEndsWithItsLeadership(t *testing.T) {
	if !newLeaseHold(false).holds() {
		t.Fatal("without leader election the process does not hold the Lease")
	}
	lease := newLeaseHold(true)
	if lease.holds() {
		t.Fatal("a standby holds the Lease before it takes it")
	}
	leadCtx, cancel := context.WithCancel(context.Background())
	lease.take(leadCtx)
	if !lease.holds() {
		t.Fatal("the process does not hold the Lease it took")
	}
	cancel()
	if lease.holds() {
		t.Fatal("the process holds the Lease after its leadership ended")
	}
	// OnStartedLeading runs in its own goroutine and can run late.
	lease.take(leadCtx)
	if lease.holds() {
		t.Fatal("a late take of a leadership that ended holds the Lease again")
	}
	live, stop := context.WithCancel(context.Background())
	defer stop()
	lease.take(live)
	lease.drop()
	if lease.holds() {
		t.Fatal("the process holds the Lease after it dropped it")
	}
}

// leaseStore is a store of each backend with a view of all its rows. The
// store itself is passed on, not this wrapper, so the gate finds its audit.
type leaseStore struct {
	st        runtimeStore
	listAudit func(ctx context.Context, kind types.OperationalResourceKind, resourceID string, limit int) ([]*types.OperationalAuditEvent, error)
	// rows reads every row of every table of the store.
	rows func(t *testing.T) string
}

// leaseStores opens an empty store of each backend: SQLite in a file, and
// PostgreSQL on a schema of its own when the test DSN is set.
func leaseStores() map[string]func(t *testing.T) leaseStore {
	return map[string]func(t *testing.T) leaseStore{
		"sqlite": func(t *testing.T) leaseStore {
			path := filepath.Join(t.TempDir(), "kubeneuron.db")
			st, err := storesqlite.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			return leaseStore{st, st.ListOperationalAudit, func(t *testing.T) string {
				return storeRows(t, db, `SELECT name FROM sqlite_master WHERE type = 'table'`)
			}}
		},
		"postgres": func(t *testing.T) leaseStore {
			dsn := os.Getenv("KUBENEURON_TEST_POSTGRES_DSN")
			if dsn == "" {
				t.Skip("PostgreSQL test DSN not set")
			}
			ctx := context.Background()
			admin, err := sql.Open("pgx", dsn)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = admin.Close() })
			schema := fmt.Sprintf("lease_%d", time.Now().UnixNano())
			if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if _, err := admin.ExecContext(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
					t.Error(err)
				}
			})
			u, err := url.Parse(dsn)
			if err != nil {
				t.Fatal("invalid PostgreSQL test URL")
			}
			q := u.Query()
			q.Set("search_path", schema)
			u.RawQuery = q.Encode()
			st, err := postgres.Open(ctx, u.String())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			db, err := sql.Open("pgx", u.String())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			return leaseStore{st, st.ListOperationalAudit, func(t *testing.T) string {
				return storeRows(t, db, `SELECT table_name FROM information_schema.tables
					WHERE table_schema = current_schema() AND table_type = 'BASE TABLE'`)
			}}
		},
	}
}

// storeRows is every row of every table that tables names, as text: equal
// texts mean nothing wrote to the store in between. A rewrite of the same
// safety state changes its updated_at.
func storeRows(t *testing.T, db *sql.DB, tables string) string {
	t.Helper()
	names, err := db.Query(tables)
	if err != nil {
		t.Fatal(err)
	}
	var list []string
	for names.Next() {
		var name string
		if err := names.Scan(&name); err != nil {
			t.Fatal(err)
		}
		list = append(list, name)
	}
	if err := names.Close(); err != nil {
		t.Fatal(err)
	}
	sort.Strings(list)
	var out strings.Builder
	for _, table := range list {
		rows, err := db.Query("SELECT * FROM " + table)
		if err != nil {
			t.Fatal(err)
		}
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		var lines []string
		for rows.Next() {
			values := make([]any, len(columns))
			pointers := make([]any, len(columns))
			for i := range values {
				pointers[i] = &values[i]
			}
			if err := rows.Scan(pointers...); err != nil {
				t.Fatal(err)
			}
			lines = append(lines, fmt.Sprint(values...))
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		sort.Strings(lines)
		fmt.Fprintf(&out, "%s:\n%s\n", table, strings.Join(lines, "\n"))
	}
	return out.String()
}

// A standby under leader election writes nothing to the store until it takes
// the Lease: not the safety state it would restore, not the pause of
// --start-paused, and no cancellation of the leader's queue when its
// configuration enters or leaves dry-run. When it takes the Lease it does
// what a single replica does at start: it restores the state, stores the
// pause with its audit row, and the configuration it installs again cancels
// the queue under that pause.
func TestAStandbyWritesNothingUntilItTakesTheLease(t *testing.T) {
	for name, open := range leaseStores() {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			discard := slog.New(slog.NewTextHandler(io.Discard, nil))
			opened := open(t)
			st := opened.st

			// The leader's state: a cooldown, flap history, a pause it
			// resumed, and an action queued for its agent.
			leaderGate := safety.NewGate(safety.Limits{MaxConcurrentRemediations: 1})
			if err := leaderGate.RestoreAndPersist(ctx, st, discard); err != nil {
				t.Fatal(err)
			}
			leaderFlap := safety.NewFlapDetector(3, time.Hour)
			if err := leaderFlap.RestoreAndPersist(ctx, st, discard); err != nil {
				t.Fatal(err)
			}
			leaderGate.RecordCooldown(types.Target{Node: "node-a"}, types.ActionGPUReset, time.Hour)
			leaderFlap.RecordResolved(types.Target{Node: "node-a"}, "xid-79")
			leader := controller.New(st, st, nil, leaderGate, leaderFlap, nil, nil, nil, discard)
			if err := leader.SetPaused(ctx, true, "alice"); err != nil {
				t.Fatal(err)
			}
			if err := leader.SetPaused(ctx, false, "bob"); err != nil {
				t.Fatal(err)
			}
			if err := st.EnqueueAction(ctx, "node-a", types.Action{ID: "leader-step", Type: types.ActionGPUReset}); err != nil {
				t.Fatal(err)
			}
			before := opened.rows(t)

			// The standby, started as run starts it under leader election,
			// with executionMode Paused: dry-run and --start-paused.
			dir := t.TempDir()
			paths := leaseConfig(t, dir, true)
			lease := newLeaseHold(true)
			gate := safety.NewGate(safety.Limits{MaxConcurrentRemediations: 1, DryRun: true})
			flap := safety.NewFlapDetector(3, time.Hour)
			if err := restoreSafetyState(ctx, lease, gate, flap, st, true, discard); err != nil {
				t.Fatal(err)
			}
			ctrl := controller.New(st, st, nil, gate, flap, nil, nil, nil, discard)
			ctrl.ConfigureLease(lease.holds)
			api := httpapi.New(ctrl)
			if err := applyRuntimeConfigWithNodePauses(ctx, ctrl, api, paths, discard, false); err != nil {
				t.Fatal(err)
			}
			// The configuration changes: execution enabled, then dry-run
			// again. Each change reaches the standby too.
			for _, dryRun := range []bool{false, true} {
				leaseConfig(t, dir, dryRun)
				if err := applyRuntimeConfigWithNodePauses(ctx, ctrl, api, paths, discard, false); err != nil {
					t.Fatal(err)
				}
			}
			if after := opened.rows(t); after != before {
				t.Fatalf("the standby wrote to the store before it took the Lease:\nbefore:\n%s\nafter:\n%s", before, after)
			}

			leadCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			if err := takeLead(leadCtx, lease, st, gate, flap, true, ctrl, api, paths, discard); err != nil {
				t.Fatal(err)
			}
			if actor, at := ctrl.PauseChange(); !ctrl.Paused() || actor != "startup" || at.IsZero() {
				t.Fatalf("after taking the Lease: paused %v by %q at %v, want paused by startup", ctrl.Paused(), actor, at)
			}
			stored, err := st.LoadSafetyState(ctx, "pause")
			if err != nil || !strings.Contains(string(stored), `"paused":true`) || !strings.Contains(string(stored), `"actor":"startup"`) {
				t.Fatalf("stored pause = %s, %v; want paused by startup", stored, err)
			}
			events, err := opened.listAudit(ctx, types.ResourceAutomationPause, types.AutomationPauseResource, 100)
			if err != nil {
				t.Fatal(err)
			}
			var rows []string
			for _, e := range events {
				rows = append(rows, e.Actor+" "+e.Action+" "+e.Params["reason"])
			}
			if got := strings.Join(rows, ", "); got != "alice pause operator, bob resume operator, startup pause start-paused" {
				t.Fatalf("pause audit rows = %s, want the leader's two and startup pause start-paused", got)
			}
			queued, err := st.GetAction(ctx, "leader-step")
			if err != nil || !queued.Cancelled {
				t.Fatalf("queued action after taking the Lease paused = %+v, %v; want it cancelled", queued, err)
			}
			cooldowns, err := st.LoadSafetyState(ctx, "cooldowns")
			if err != nil || !strings.Contains(string(cooldowns), "node-a") {
				t.Fatalf("stored cooldowns = %s, %v; want the leader's", cooldowns, err)
			}
		})
	}
}

// leaseConfig writes a configuration with one observe-only playbook into dir.
func leaseConfig(t *testing.T, dir string, dryRun bool) runtimeConfigPaths {
	t.Helper()
	playbooks := filepath.Join(dir, "playbooks")
	if err := os.MkdirAll(playbooks, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(playbooks, "observe.yaml"),
		[]byte("name: observe\ntarget: gpu\nsteps:\n  - name: observe\n    action: notify.observe\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	policies := filepath.Join(dir, "policies.yaml")
	if err := os.WriteFile(policies, []byte(fmt.Sprintf("policies:\n  - match: {class: gsp-error}\n    playbook: observe\nsafety: {dry_run: %v, destructive_execution_all_nodes: true}\n", dryRun)), 0o644); err != nil {
		t.Fatal(err)
	}
	return runtimeConfigPaths{policies: policies, playbooks: playbooks}
}
