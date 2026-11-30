// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/httpapi"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/postgres"
	storesqlite "github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// pauseQueueStore is a store that keeps the pause, and that the pause tests
// can read the queue and the pause's audit rows back from.
type pauseQueueStore interface {
	store.Store
	safety.StateStore
	ListOperationalAudit(ctx context.Context, kind types.OperationalResourceKind, resourceID string, limit int) ([]*types.OperationalAuditEvent, error)
}

// pauseQueueStores opens an empty store of each backend: SQLite, and
// PostgreSQL on a schema of its own when the test DSN is set.
func pauseQueueStores() map[string]func(t *testing.T) pauseQueueStore {
	return map[string]func(t *testing.T) pauseQueueStore{
		"sqlite": func(t *testing.T) pauseQueueStore {
			st, err := storesqlite.Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			return st
		},
		"postgres": func(t *testing.T) pauseQueueStore {
			dsn := os.Getenv("KUBENEURON_TEST_POSTGRES_DSN")
			if dsn == "" {
				t.Skip("PostgreSQL test DSN not set")
			}
			// Store conformance tests truncate their own tables in parallel
			// packages; keep this queue on a schema of its own.
			db, err := sql.Open("pgx", dsn)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			schema := fmt.Sprintf("pause_queue_%d", time.Now().UnixNano())
			if _, err := db.Exec("CREATE SCHEMA " + schema); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if _, err := db.Exec("DROP SCHEMA " + schema + " CASCADE"); err != nil {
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
			st, err := postgres.Open(context.Background(), u.String())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			return st
		},
	}
}

// pauseQueueRig is a controller on st with its operator API, and the log the
// controller writes.
type pauseQueueRig struct {
	c       *Controller
	st      pauseQueueStore
	handler http.Handler
	log     *bytes.Buffer
}

func newPauseQueueRig(t *testing.T, st pauseQueueStore) *pauseQueueRig {
	t.Helper()
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	gate := safety.NewGate(safety.Limits{MaxConcurrentRemediations: 1})
	if err := gate.RestoreAndPersist(context.Background(), st, log); err != nil {
		t.Fatal(err)
	}
	c := New(st, nil, nil, gate, nil, nil, nil, nil, log)
	api := httpapi.New(c)
	api.EnableOperatorAPI(c, "test-token")
	api.SetReadyCheck(func() bool { return true })
	return &pauseQueueRig{c: c, st: st, handler: api.Routes(), log: &buf}
}

// set sends the pause request the CLI and the panel send: POST pauses with
// the actor in the body, DELETE resumes with the actor in the query.
func (r *pauseQueueRig) set(t *testing.T, paused bool, actor string) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/pause?actor="+url.QueryEscape(actor), nil)
	if paused {
		req = httptest.NewRequest(http.MethodPost, "/api/v1/pause", strings.NewReader(`{"actor":"`+actor+`"}`))
	}
	req.Header.Set("Authorization", "Bearer test-token")
	rec := httptest.NewRecorder()
	r.handler.ServeHTTP(rec, req)
	return rec.Code
}

func (r *pauseQueueRig) enqueue(t *testing.T, id string) {
	t.Helper()
	if err := r.st.EnqueueAction(context.Background(), "node-a", types.Action{ID: id, Type: types.ActionGPUReset}); err != nil {
		t.Fatal(err)
	}
}

func (r *pauseQueueRig) cancelled(t *testing.T, id string) bool {
	t.Helper()
	queued, err := r.st.GetAction(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return queued.Cancelled
}

// audit is the pause's audit rows, oldest first, as "actor action".
func (r *pauseQueueRig) audit(t *testing.T) []string {
	t.Helper()
	events, err := r.st.ListOperationalAudit(context.Background(), types.ResourceAutomationPause, types.AutomationPauseResource, 100)
	if err != nil {
		t.Fatal(err)
	}
	var rows []string
	for _, e := range events {
		rows = append(rows, e.Actor+" "+e.Action)
	}
	return rows
}

// Resuming automation that runs is no change of the pause: the work that
// automation queued stays queued for its agent, the audit gets no row, and
// the log does not say the pause changed. A real resume still cancels what
// was queued during the pause.
func TestResumingWhatRunsKeepsTheQueue(t *testing.T) {
	for name, open := range pauseQueueStores() {
		t.Run(name, func(t *testing.T) {
			r := newPauseQueueRig(t, open(t))
			r.enqueue(t, "queued-while-running")
			if code := r.set(t, false, "alice"); code != http.StatusNoContent {
				t.Fatalf("resume while running = HTTP %d, want 204", code)
			}
			if r.cancelled(t, "queued-while-running") {
				t.Fatal("resuming what runs cancelled a queued action")
			}
			if rows := r.audit(t); len(rows) != 0 {
				t.Fatalf("resuming what runs wrote audit rows %v", rows)
			}
			if strings.Contains(r.log.String(), "automation pause changed") {
				t.Fatalf("resuming what runs logged a change:\n%s", r.log)
			}
			claimed, err := r.c.NextAction(httptest.NewRequest(http.MethodGet, types.AgentActionLeasePath, nil), "node-a")
			if err != nil || claimed == nil || claimed.Action.ID != "queued-while-running" {
				t.Fatalf("NextAction after the resume = %+v, %v; want the queued action", claimed, err)
			}

			if code := r.set(t, true, "bob"); code != http.StatusNoContent {
				t.Fatalf("pause = HTTP %d, want 204", code)
			}
			r.enqueue(t, "queued-while-paused")
			if code := r.set(t, false, "carol"); code != http.StatusNoContent {
				t.Fatalf("resume = HTTP %d, want 204", code)
			}
			if !r.cancelled(t, "queued-while-paused") {
				t.Fatal("the resume did not cancel an action queued during the pause")
			}
			if rows := r.audit(t); strings.Join(rows, ", ") != "token:bob pause, token:carol resume" {
				t.Fatalf("audit rows = %v, want token:bob pause, token:carol resume", rows)
			}
			if got := strings.Count(r.log.String(), "automation pause changed"); got != 2 {
				t.Fatalf("logged %d pause changes, want 2:\n%s", got, r.log)
			}
		})
	}
}

// failingSweepStore fails the first safety-stop cancellation. The gate keeps
// the pause in the store underneath, so the pause itself is stored.
type failingSweepStore struct {
	store.Store
	failed bool
}

func (s *failingSweepStore) CancelPendingActionsForSafetyStop(ctx context.Context) (int64, error) {
	if !s.failed {
		s.failed = true
		return 0, errors.New("store unavailable")
	}
	return s.Store.CancelPendingActionsForSafetyStop(ctx)
}

// Pausing what is paused keeps the first pause and writes no audit row, but
// cancels the queue again: a caller retries a pause whose cancellation failed
// by pausing again.
func TestPausingAgainRetriesAFailedCancellation(t *testing.T) {
	for name, open := range pauseQueueStores() {
		t.Run(name, func(t *testing.T) {
			r := newPauseQueueRig(t, open(t))
			r.c.store = &failingSweepStore{Store: r.c.store}
			r.enqueue(t, "queued-before-pause")
			if code := r.set(t, true, "alice"); code != http.StatusServiceUnavailable {
				t.Fatalf("pause with a failed cancellation = HTTP %d, want 503", code)
			}
			if !r.c.Paused() {
				t.Fatal("a failed cancellation undid the stored pause")
			}
			if r.cancelled(t, "queued-before-pause") {
				t.Fatal("the failed cancellation cancelled the action")
			}
			changes := strings.Count(r.log.String(), "automation pause changed")
			if code := r.set(t, true, "bob"); code != http.StatusNoContent {
				t.Fatalf("second pause = HTTP %d, want 204", code)
			}
			if !r.cancelled(t, "queued-before-pause") {
				t.Fatal("the second pause did not cancel what the first left queued")
			}
			if rows := r.audit(t); strings.Join(rows, ", ") != "token:alice pause" {
				t.Fatalf("audit rows = %v, want token:alice pause", rows)
			}
			if strings.Count(r.log.String(), "automation pause changed") != changes {
				t.Fatalf("the second pause logged a change:\n%s", r.log)
			}
		})
	}
}

// A resume while automation runs leaves the action of a running step to its
// agent: the agent takes it and the incident goes on.
func TestRigResumeWhileRunningLeavesTheStepToItsAgent(t *testing.T) {
	c, st, _ := executionRig(t, []playbook.Step{
		{Name: "reboot", Action: "agent.reboot"},
	})
	ctx := context.Background()
	if err := c.gate.RestoreAndPersist(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	inc := rigIncident()
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	c.reconcile(ctx)
	approveRigStep(t, ctx, c, inc.ID)
	waitForIncident(t, st, inc.ID, func(i *types.Incident) bool {
		return i.State == types.StateExecuting
	})
	fresh, err := st.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	enqueueDeadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := st.GetAction(ctx, actionID(fresh)); err == nil {
			break
		}
		if time.Now().After(enqueueDeadline) {
			t.Fatal("the step goroutine never enqueued its action")
		}
		time.Sleep(10 * time.Millisecond)
	}

	if err := c.SetPaused(ctx, false, "alice"); err != nil {
		t.Fatal(err)
	}
	agent := &rigAgent{c: c, node: "n1", bootID: "boot-1"}
	agent.serve(t)
	got := waitForIncident(t, st, inc.ID, func(i *types.Incident) bool {
		return i.State == types.StateVerifying || i.State.Halted()
	})
	if got.State != types.StateVerifying {
		t.Fatalf("incident after a resume while running = %s, want %s", got.State, types.StateVerifying)
	}
	agent.mu.Lock()
	defer agent.mu.Unlock()
	if len(agent.executed) != 1 || agent.executed[0].Type != types.ActionReboot {
		t.Fatalf("agent executed %+v, want the reboot once", agent.executed)
	}
}

// Two controllers on one store. The standby does not hold the Lease: its own
// pause, and its configuration entering and leaving dry-run, leave the
// leader's queued action to the leader's agent. After a failover the former
// standby holds the Lease and, paused, cancels what the old leader queued.
func TestAStandbyLeavesTheLeadersQueueAlone(t *testing.T) {
	for name, open := range pauseQueueStores() {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			st := open(t)
			leader := newPauseQueueRig(t, st)
			leader.enqueue(t, "leader-step")

			holds := false
			gate := safety.NewGate(safety.Limits{MaxConcurrentRemediations: 1})
			gate.Pause()
			standby := New(st, nil, nil, gate, nil, nil, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
			standby.ConfigureLease(func() bool { return holds })
			install := func(dryRun bool) {
				t.Helper()
				limits := safety.Limits{MaxConcurrentRemediations: 1, DryRun: dryRun}
				if err := standby.InstallRuntimeConfigContext(ctx, RuntimeConfig{SafetyLimits: &limits}); err != nil {
					t.Fatal(err)
				}
			}
			install(false) // paused
			install(true)  // enters dry-run
			install(false) // leaves it
			if leader.cancelled(t, "leader-step") {
				t.Fatal("the standby cancelled the leader's queued action")
			}
			claimed, err := leader.c.NextAction(httptest.NewRequest(http.MethodGet, types.AgentActionLeasePath, nil), "node-a")
			if err != nil || claimed == nil || claimed.Action.ID != "leader-step" {
				t.Fatalf("the leader's agent got %+v, %v; want the queued action", claimed, err)
			}

			leader.enqueue(t, "left-by-the-old-leader")
			holds = true
			install(false)
			if !leader.cancelled(t, "left-by-the-old-leader") {
				t.Fatal("the new leader, paused, did not cancel the queue")
			}
		})
	}
}
