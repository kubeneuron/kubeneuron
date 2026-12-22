// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

// rc.2 ended at migration 41. A recovery-held row stored the result and
// digests, never the controller's in-memory key. A fresh controller rebuilds
// that key from the current round without replacing the old audit entry.
func TestRC2HoldSurvivesStoreUpgradeOnce(t *testing.T) {
	const held = "cordon held: the controller has not yet loaded the published configuration; the step is retried when it is loaded. To check, compare source_digest in /api/v1/runtime-config with config-digest in ConfigMap kn-runtime"
	path := filepath.Join(t.TempDir(), "workflow.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	at := time.Now().UTC().Add(-2 * holdRowInterval).Truncate(time.Second)
	stamp := at.Format(time.RFC3339Nano)
	exec("CREATE TABLE schema_version (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)")
	for v := 1; v <= 41; v++ {
		names, err := filepath.Glob(fmt.Sprintf("../store/sqlite/migrations/%04d_*.sql", v))
		if err != nil || len(names) != 1 {
			t.Fatalf("migration %d: %v, %v", v, names, err)
		}
		body, err := os.ReadFile(names[0])
		if err != nil {
			t.Fatal(err)
		}
		exec(string(body))
		exec("INSERT INTO schema_version VALUES (?, ?)", v, stamp)
	}
	exec(`INSERT INTO incidents (id, node, class, state, playbook, approval_epoch, opened_at, updated_at, state_changed_at, last_signal_at)
		VALUES ('legacy', 'n1', ?, 'AWAITING_APPROVAL', 'prot', 1, ?, ?, ?, ?)`, types.ClassFellOffBus, stamp, stamp, stamp, stamp)
	exec(`INSERT INTO approvals (incident_id, step_name, decision, actor, channel, at, park_epoch)
		VALUES ('legacy', 'cordon', 'requested', 'system', 'cli', ?, 1), ('legacy', 'cordon', 'approved', 'human', 'cli', ?, 1)`, stamp, stamp)
	exec(`INSERT INTO audit_log (incident_id, time, from_state, to_state, actor, action, result, params)
		VALUES ('legacy', ?, 'AWAITING_APPROVAL', 'AWAITING_APPROVAL', 'human', 'approval-approved', '', '{}'),
		('legacy', ?, 'AWAITING_APPROVAL', 'AWAITING_APPROVAL', 'system', 'recovery-held', ?, '{"loaded_config_digest":"old","published_config_digest":"new"}')`, stamp, stamp, held)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	st, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	book := disruptivePlaybook()
	book.Steps[0].Approval = "required"
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{book.Name: book}, nil)
	if err != nil {
		t.Fatal(err)
	}
	c := New(st, st, engine, safety.NewGate(liveLimits()), nil, nil, nil, &recordingNotifier{}, slog.New(slog.DiscardHandler))
	kube := fake.NewSimpleClientset()
	c.ConfigurePublishedConfig(kube.CoreV1().ConfigMaps("kube-neuron"), "kn")
	loadDigest(t, c, "old")
	publishDigest(t, kube, "new")
	for _, passes := range []int{0, 1, 5} {
		tickHolds(t, c, st, "legacy", passes)
		requireOneHoldRowIn(t, st, "legacy", types.StateAwaitingApproval, held)
		if row, ok := c.holds.last("legacy"); passes > 0 && (!ok || row.text != held || !row.at.Equal(at)) {
			t.Fatalf("controller did not recover the stored hold: %+v", row)
		}
		got := types.CurrentHold(mustTrail(t, st, "legacy"))
		if got == nil || got.ID != 2 || !got.Time.Equal(at) || got.Result != held || got.Params["published_config_digest"] != "new" {
			t.Fatalf("after %d passes: want the original current hold, got %+v", passes, got)
		}
	}
}
