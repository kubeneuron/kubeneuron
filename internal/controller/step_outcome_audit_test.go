// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// outcomeFailingStore fails, once for each named step, the transaction that
// writes the step's outcome: the step's action is done, and neither its
// outcome nor the state after it is recorded.
type outcomeFailingStore struct {
	*sqlite.Store
	mu   sync.Mutex
	fail map[string]int
}

func (s *outcomeFailingStore) WithTx(ctx context.Context, fn func(store.Tx) error) error {
	return s.Store.WithTx(ctx, func(tx store.Tx) error { return fn(outcomeFailingTx{tx, s}) })
}

type outcomeFailingTx struct {
	store.Tx
	s *outcomeFailingStore
}

func (tx outcomeFailingTx) AppendAudit(ctx context.Context, e *types.AuditEntry) error {
	if strings.HasPrefix(e.Result, auditStepOutcomePrefix) {
		tx.s.mu.Lock()
		failing := tx.s.fail[e.Action] > 0
		if failing {
			tx.s.fail[e.Action]--
		}
		tx.s.mu.Unlock()
		if failing {
			return errors.New("store unavailable")
		}
	}
	return tx.Tx.AppendAudit(ctx, e)
}

// onePodPlatform has one pod on its node. It records the owners of its
// cordon and every pod it takes off the node.
type onePodPlatform struct {
	basePlatform
	owners  map[string]bool
	evicted []string
}

func (p *onePodPlatform) CordonForOwner(_ context.Context, _ string, owner, _ string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.owners[owner] = true
	return nil
}

func (p *onePodPlatform) Drain(context.Context, string, platform.DrainOptions) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, w := range p.workloads {
		p.evicted = append(p.evicted, w.Namespace+"/"+w.Name)
	}
	p.workloads = nil
	return nil
}

func (p *onePodPlatform) EvictWorkload(_ context.Context, w platform.Workload) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	kept := p.workloads[:0]
	for _, have := range p.workloads {
		if have.Namespace == w.Namespace && have.Name == w.Name {
			p.evicted = append(p.evicted, w.Namespace+"/"+w.Name)
			continue
		}
		kept = append(kept, have)
	}
	removed := len(kept) < len(p.workloads)
	p.workloads = kept
	return removed, nil
}

// driveRig approves each step the rig asks about and runs reconcile passes
// until the incident verifies.
func driveRig(t *testing.T, c *Controller, st *sqlite.Store, id string) {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(10 * time.Second)
	for {
		inc, err := st.GetIncident(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case inc.State == types.StateVerifying:
			return
		case inc.State.Halted():
			t.Fatalf("state=%s%s", inc.State, dump(trail(t, st, id)))
		case inc.State == types.StateAwaitingApproval:
			if err := c.DecideApproval(ctx, id, "alice", "cli", types.ApprovalApproved, 0, "", ""); err != nil {
				t.Fatal(err)
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("state=%s step=%d, want VERIFYING%s", inc.State, inc.StepIndex, dump(trail(t, st, id)))
		}
		if !c.isInFlight(id) {
			c.reconcile(ctx)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// outcomeRows counts the outcome entries of each step.
func outcomeRows(t *testing.T, st *sqlite.Store, id string) map[string]int {
	t.Helper()
	rows := map[string]int{}
	for _, e := range trail(t, st, id) {
		if strings.HasPrefix(e.Result, auditStepOutcomePrefix) {
			rows[e.Action]++
		}
	}
	return rows
}

// A cordon and a drain whose outcome transaction fails run again, and the
// second run does nothing more on the node: one cordon owner, one pod taken
// off, and one outcome entry for each step.
func TestCordonAndDrainRunAgainOnceWithOneOutcome(t *testing.T) {
	c, st, _ := executionRig(t, []playbook.Step{
		{Name: "cordon", Action: "platform.cordon"},
		{Name: "drain", Action: "platform.drain"},
	})
	p := &onePodPlatform{owners: map[string]bool{}}
	p.workloads = []platform.Workload{{Namespace: "train", Name: "job-0"}}
	c.platform = p
	failing := &outcomeFailingStore{Store: st, fail: map[string]int{"cordon": 1, "drain": 1}}
	c.store = failing
	ctx := context.Background()
	inc := rigIncident()
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}

	driveRig(t, c, st, inc.ID)

	if left := failing.fail["cordon"] + failing.fail["drain"]; left != 0 {
		t.Fatalf("%d outcome transactions were not failed: the test did not run again", left)
	}
	if rows := outcomeRows(t, st, inc.ID); rows["cordon"] != 1 || rows["drain"] != 1 {
		t.Fatalf("outcome rows = %v, want one for each step%s", rows, dump(trail(t, st, inc.ID)))
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.owners) != 1 {
		t.Fatalf("cordon owners = %v, want one", p.owners)
	}
	if len(p.evicted) != 1 {
		t.Fatalf("pods taken off = %v, want the one pod once", p.evicted)
	}
}

// A reboot whose outcome transaction fails runs again on the same action ID:
// the agent reboots once, and the step has one outcome entry.
func TestRebootRunsAgainOnceWithOneOutcome(t *testing.T) {
	c, st, _ := executionRig(t, []playbook.Step{
		{Name: "reboot", Action: "agent.reboot"},
	})
	failing := &outcomeFailingStore{Store: st, fail: map[string]int{"reboot": 1}}
	c.store = failing
	ctx := context.Background()
	inc := rigIncident()
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	agent := &rigAgent{c: c, node: "n1", bootID: "boot-1"}
	agent.serve(t)

	driveRig(t, c, st, inc.ID)

	if failing.fail["reboot"] != 0 {
		t.Fatal("the outcome transaction was not failed: the test did not run again")
	}
	if rows := outcomeRows(t, st, inc.ID); rows["reboot"] != 1 {
		t.Fatalf("outcome rows = %v, want one%s", rows, dump(trail(t, st, inc.ID)))
	}
	agent.mu.Lock()
	defer agent.mu.Unlock()
	if len(agent.executed) != 1 || agent.executed[0].Type != types.ActionReboot {
		t.Fatalf("agent executed %+v, want one reboot", agent.executed)
	}
}

// outcomeRefusingStore refuses every outcome entry written on its own.
type outcomeRefusingStore struct{ *sqlite.Store }

func (s outcomeRefusingStore) AppendAudit(ctx context.Context, e *types.AuditEntry) error {
	if strings.HasPrefix(e.Result, auditStepOutcomePrefix) {
		return errors.New("store unavailable api_key=PRIVATE")
	}
	return s.Store.AppendAudit(ctx, e)
}

// A recycle must not run again, so its outcome is written on its own; when it
// cannot be, the incident goes to a person, who is told the step ran.
func TestRecycleWithoutItsOutcomeGoesToAPerson(t *testing.T) {
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	p := &recyclePlatform{configured: true, nodeReady: true}
	c := New(outcomeRefusingStore{st}, st, nil, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 2}),
		nil, p, nil, &recordingNotifier{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx := context.Background()
	now := time.Now()
	inc := &types.Incident{ID: "inc-recycle", Target: types.Target{Node: "node-a"}, Class: types.ClassFellOffBus,
		CloudIdentity: recycleTestPin(), State: types.StateExecuting, Playbook: "rig",
		OpenedAt: now, UpdatedAt: now, StateChangedAt: now}
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}

	logs := &jsonLog{}
	c.log = logs.logger()
	c.runStep(ctx, nil, inc, &playbook.Step{Name: "recycle", Action: "platform.recycle_node"})
	logs.requireStepCause(t, inc.ID, "recycle", "store unavailable [redacted]")

	if p.recycled != "i-old" {
		t.Fatalf("recycled %q, want the pinned instance", p.recycled)
	}
	got, err := st.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != types.StateNeedsHuman {
		t.Fatalf("state=%s, want NEEDS_HUMAN%s", got.State, dump(trail(t, st, inc.ID)))
	}
	if !auditHas(trail(t, st, inc.ID), "quarantine", "KubeNeuron ran step recycle (platform.recycle_node) on node node-a but could not write its outcome") {
		t.Fatalf("no handover naming the step that ran%s", dump(trail(t, st, inc.ID)))
	}
}

func TestUncommittedStepAuditFiltersStoreError(t *testing.T) {
	logs := &jsonLog{}
	c := &Controller{store: outcomeRefusingStore{}, log: logs.logger()}
	inc := rigIncident()
	pending := &pendingStepAudit{entries: []*types.AuditEntry{{Result: auditStepOutcomePrefix + "ok"}}}
	c.flushPendingStepAudit(t.Context(), inc, &playbook.Step{Name: "release"}, pending)
	logs.requireStepCause(t, inc.ID, "release", "store unavailable [redacted]")
}

func TestSimulatedRecycleWithoutItsOutcome(t *testing.T) {
	step := playbook.Step{Name: "recycle", Action: "platform.recycle_node"}
	c, st, notifier := executionRig(t, []playbook.Step{step})
	c.store = outcomeRefusingStore{st}
	inc := rigIncident()
	inc.State = types.StateExecuting
	if err := st.CreateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
	// The step is simulated after the incident opened live.
	ctx := context.WithValue(t.Context(), pinnedSimulateKey{}, true)
	c.runStep(ctx, nil, inc, &step)
	rows := trail(t, st, inc.ID)
	want := "KubeNeuron handled step recycle (platform.recycle_node) on node n1 as a dry run but could not write its outcome to the incident history. KubeNeuron does not go on to the next step. Read the incident history and check the node before you return it to service. After you handle it, run " + resolveCommand(inc.ID)
	if mustIncident(t, st, inc.ID).State != types.StateNeedsHuman || !auditHas(rows, "quarantine", want) || !notifier.hasMessage(want) {
		t.Fatalf("want simulated hand-over in both history and notice: %+v%s", notifier.events, dump(rows))
	}
}

func TestUnconfirmedRecycleWithoutItsOutcome(t *testing.T) {
	step := playbook.Step{Name: "recycle", Action: "platform.recycle_node"}
	c, st, notifier := executionRig(t, []playbook.Step{step})
	c.store = outcomeRefusingStore{st}
	inc := rigIncident()
	inc.State = types.StateExecuting
	if err := st.CreateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
	// No provider can confirm eligibility. The step cannot be dispatched.
	c.runStep(t.Context(), nil, inc, &step)
	rows := trail(t, st, inc.ID)
	want := "KubeNeuron could not write the outcome of step recycle (platform.recycle_node) on node n1 to the incident history. KubeNeuron does not go on to the next step. Check in the cloud provider whether the node's machine was replaced or recreated, and whether the node is Ready. After you handle it, run " + resolveCommand(inc.ID)
	if mustIncident(t, st, inc.ID).State != types.StateNeedsHuman || !auditHas(rows, "quarantine", want) || !notifier.hasMessage(want) {
		t.Fatalf("want unconfirmed hand-over in both history and notice: %+v%s", notifier.events, dump(rows))
	}
}
