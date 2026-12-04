// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/actuator/agentrpc"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/postgres"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A leader dies while its step is EXECUTING and a new leader over the same
// store resumes the step under the approval already given and finishes it. The incident's audit trail keeps
// the old leader's entries unchanged, the new leader's entries follow them
// with rising IDs and no state gap, and the step's outcome is recorded once
// for its one execution.
func TestFailoverAuditTrailContinues(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		st, err := sqlite.Open(filepath.Join(t.TempDir(), "failover.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		runFailoverAuditTrail(t, st)
	})
	t.Run("postgres", func(t *testing.T) {
		dsn := os.Getenv("KUBENEURON_TEST_POSTGRES_DSN")
		if dsn == "" {
			t.Skip("PostgreSQL test DSN not set")
		}
		st, err := postgres.Open(context.Background(), storetest.PostgresSchema(t, dsn))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		runFailoverAuditTrail(t, st)
	})
}

// failoverStore is a store a controller runs on: the record and its event sink.
type failoverStore interface {
	store.Store
	store.EventSink
}

func failoverLeader(t *testing.T, st failoverStore) *Controller {
	t.Helper()
	book := &playbook.Playbook{Name: "rig", Target: "node", Steps: []playbook.Step{{Name: "diag", Action: "agent.run_diag"}}}
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{"rig": book}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return New(st, st, engine, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 4, MaxConcurrentReboots: 1}),
		nil, nil, agentrpc.New(st, 0), &recordingNotifier{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func awaitIncident(t *testing.T, st store.Store, id string, ok func(*types.Incident) bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		inc, err := st.GetIncident(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if ok(inc) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for incident condition; state=%s step=%d", inc.State, inc.StepIndex)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func runFailoverAuditTrail(t *testing.T, st failoverStore) {
	ctx := context.Background()
	if err := st.UpsertNode(ctx, &types.Node{Name: "n1", AgentLastSeen: time.Now()}); err != nil {
		t.Fatal(err)
	}
	inc := rigIncident()
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}

	a := failoverLeader(t, st)
	stepCtx, kill := context.WithCancel(ctx)
	a.reconcile(stepCtx)
	approveRigStep(t, stepCtx, a, inc.ID)
	awaitIncident(t, st, inc.ID, func(i *types.Incident) bool { return i.State == types.StateExecuting })
	// The old leader dies after its step queued the action, which the new
	// leader then resumes.
	running, err := st.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	queuedBy := time.Now().Add(10 * time.Second)
	for {
		if _, err := st.GetAction(ctx, actionID(running)); err == nil {
			break
		}
		if time.Now().After(queuedBy) {
			t.Fatal("the old leader's step never queued its action")
		}
		time.Sleep(10 * time.Millisecond)
	}
	kill()
	deadline := time.Now().Add(5 * time.Second)
	for a.isInFlight(inc.ID) {
		if time.Now().After(deadline) {
			t.Fatal("killed step goroutine never exited")
		}
		time.Sleep(5 * time.Millisecond)
	}
	before, err := st.AuditTrail(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}

	b := failoverLeader(t, st)
	if err := b.RebuildGateOccupancy(ctx); err != nil {
		t.Fatal(err)
	}
	agent := &rigAgent{c: b, node: "n1", bootID: "boot-1"}
	agent.serve(t)
	b.reconcile(ctx)
	awaitIncident(t, st, inc.ID, func(i *types.Incident) bool { return i.State == types.StateVerifying })

	after, err := st.AuditTrail(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(before) == 0 || len(after) <= len(before) {
		t.Fatalf("trail before the failover has %d entries, after it %d; want the new leader to add entries", len(before), len(after))
	}
	for i, e := range before {
		if !reflect.DeepEqual(after[i], e) {
			t.Fatalf("old leader's entry %d after the failover = %+v, want it unchanged: %+v", i, after[i], e)
		}
	}
	for i := 1; i < len(after); i++ {
		if after[i].ID <= after[i-1].ID {
			t.Fatalf("entry %d has ID %d after ID %d; want IDs that only rise", i, after[i].ID, after[i-1].ID)
		}
		if after[i].FromState != after[i-1].ToState {
			t.Fatalf("entry %d starts from %s but the entry before it ended in %s; want no gap in the trail", i, after[i].FromState, after[i-1].ToState)
		}
	}
	if first := after[len(before)]; first.Action != "resume" || first.FromState != types.StateExecuting {
		t.Fatalf("new leader's first entry = %+v, want its resumption of the step the old leader left", first)
	}
	count := func(match func(*types.AuditEntry) bool) int {
		n := 0
		for _, e := range after {
			if match(e) {
				n++
			}
		}
		return n
	}
	if n := count(func(e *types.AuditEntry) bool { return e.Action == "resume" }); n != 1 {
		t.Fatalf("resume entries = %d, want 1", n)
	}
	if n := count(func(e *types.AuditEntry) bool { return e.Action == "recover" }); n != 0 {
		t.Fatalf("recovery entries = %d, want none: the step was not walked back", n)
	}
	if n := count(func(e *types.AuditEntry) bool { return e.Action == "approval-approved" }); n != 1 ||
		count(func(e *types.AuditEntry) bool { return strings.HasPrefix(e.Result, "round 1 approved") }) != 1 {
		t.Fatalf("approval entries = %d, want the one of round 1", n)
	}
	if n := count(func(e *types.AuditEntry) bool { return strings.HasPrefix(e.Result, "step-outcome:") }); n != 1 {
		t.Fatalf("step outcome entries = %d, want 1", n)
	}
	agent.mu.Lock()
	executed := slices.Clone(agent.executed)
	agent.mu.Unlock()
	if len(executed) != 1 {
		t.Fatalf("agent executed %d actions across the failover, want 1", len(executed))
	}
	action, err := st.GetAction(ctx, executed[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if action.Attempts != 1 || !action.Done {
		t.Fatalf("action after the failover = attempts %d, done %t; want one finished attempt", action.Attempts, action.Done)
	}
}
