// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/actuator/agentrpc"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/postgres"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A step that timed out while its agent held the action, and an incident that
// went on to its next step: once the agent's lease ends, the ended step's
// action is withdrawn, with an entry in the trail, and the agent is given the
// action of the step the incident runs.
func TestActionOfAnEndedStepIsNotGivenAgain(t *testing.T) {
	t.Parallel()
	t.Run("sqlite", func(t *testing.T) {
		t.Parallel()
		st, err := sqlite.Open(filepath.Join(t.TempDir(), "ended-step.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		runEndedStepAction(t, st, st.Core)
	})
	t.Run("postgres", func(t *testing.T) {
		t.Parallel()
		dsn := os.Getenv("KUBENEURON_TEST_POSTGRES_DSN")
		if dsn == "" {
			t.Skip("PostgreSQL test DSN not set")
		}
		st, err := postgres.Open(context.Background(), storetest.PostgresSchema(t, dsn))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		runEndedStepAction(t, st, st.Core)
	})
}

func runEndedStepAction(t *testing.T, st failoverStore, core *sqlcore.Core) {
	ctx := t.Context()
	if err := st.UpsertNode(ctx, &types.Node{Name: "n1", AgentLastSeen: time.Now()}); err != nil {
		t.Fatal(err)
	}
	// The bundle's own time is short; the controller waits for it with the
	// result grace, and the agent's lease runs for the claim's hour.
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{
		"rig": {Name: "rig", Target: "node", OnFailure: playbook.OnFailure{EscalateTo: "next"},
			Steps: []playbook.Step{{Name: "bundle", Action: "agent.collect_bundle", Timeout: playbook.Duration(time.Millisecond)}}},
		"next": {Name: "next", Target: "node", Steps: []playbook.Step{{Name: "diag", Action: "agent.run_diag"}}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	c := New(st, st, engine, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 4, MaxConcurrentReboots: 1}),
		nil, nil, agentrpc.New(st, 0), &recordingNotifier{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	inc := rigIncident()
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}

	c.reconcile(ctx)
	approveRigStep(t, ctx, c, inc.ID)
	awaitIncident(t, st, inc.ID, func(i *types.Incident) bool { return i.State == types.StateExecuting })
	bundle := actionID(mustGet(t, st, inc.ID))
	// The agent takes the bundle and does not answer.
	silent := &rigAgent{c: c, node: "n1", bootID: "boot-1", silent: true}
	for deadline := time.Now().Add(10 * time.Second); !silent.pollOnce(t); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the bundle step never queued its action")
		}
	}

	// The step times out, and the incident escalates to the next playbook
	// and runs its step. The step's goroutine writes the escalation before it
	// ends, and a reconcile pass skips the incident until then: the passes go
	// on until one parked the next playbook's step for its approval.
	awaitWithin(t, st, inc.ID, 30*time.Second, func(i *types.Incident) bool {
		if i.Attempt == 1 && i.State == types.StateAwaitingApproval {
			return true
		}
		if i.Attempt == 1 {
			c.reconcile(ctx)
		}
		return false
	})
	approveRigStep(t, ctx, c, inc.ID)
	awaitIncident(t, st, inc.ID, func(i *types.Incident) bool { return i.State == types.StateExecuting && i.Attempt == 1 })
	diag := actionID(mustGet(t, st, inc.ID))
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := st.GetAction(ctx, diag); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the diag step never queued its action")
		}
	}
	if silent.pollOnce(t) {
		t.Fatal("an action was given while the bundle's lease was held")
	}

	// The bundle's lease ends.
	query := fmt.Sprintf(`UPDATE actions SET lease_expires_at_ns=%d WHERE id='%s'`, time.Now().Add(-time.Second).UnixNano(), bundle)
	if _, err := core.SQL.ExecContext(ctx, query); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	agent := &rigAgent{c: c, node: "n1", bootID: "boot-1"}
	agent.serve(t)
	awaitIncident(t, st, inc.ID, func(i *types.Incident) bool { return i.State == types.StateVerifying })

	agent.mu.Lock()
	executed := slices.Clone(agent.executed)
	agent.mu.Unlock()
	if len(executed) != 1 || executed[0].ID != diag {
		t.Fatalf("agent was given %+v, want only the diag step's action %s", executed, diag)
	}
	old, err := st.GetAction(ctx, bundle)
	if err != nil {
		t.Fatal(err)
	}
	if !old.Cancelled || old.Attempts != 1 {
		t.Fatalf("bundle action = cancelled %t, attempts %d; want withdrawn after its one claim", old.Cancelled, old.Attempts)
	}
	trail, err := st.AuditTrail(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	var withdrawn []*types.AuditEntry
	for _, e := range trail {
		if e.Action == "withdraw-action" {
			withdrawn = append(withdrawn, e)
		}
	}
	want := store.WithdrawnActionResult(bundle, types.ActionCollectBundle, "of an earlier step", true)
	if len(withdrawn) != 1 || withdrawn[0].Params["action_id"] != bundle || withdrawn[0].Result != want {
		t.Fatalf("withdraw entries = %s, want one for %s: %q", dump(withdrawn), bundle, want)
	}
}

func mustGet(t *testing.T, st failoverStore, id string) *types.Incident {
	t.Helper()
	inc, err := st.GetIncident(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return inc
}

// awaitWithin is awaitIncident with a deadline of the caller's.
func awaitWithin(t *testing.T, st failoverStore, id string, within time.Duration, ok func(*types.Incident) bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		inc := mustGet(t, st, id)
		if ok(inc) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for incident condition; state=%s step=%d attempt=%d", inc.State, inc.StepIndex, inc.Attempt)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
