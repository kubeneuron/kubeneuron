// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// countingRecycler counts the recycles the cloud was asked for.
type countingRecycler struct {
	*recyclePlatform
	mu       sync.Mutex
	recycles int
}

func (p *countingRecycler) RecyclePinnedNodeVerified(ctx context.Context, pin cloud.NodeIdentity) (cloud.RecycleResult, error) {
	p.mu.Lock()
	p.recycles++
	n := p.recycles
	p.mu.Unlock()
	res, err := p.recyclePlatform.RecyclePinnedNodeVerified(ctx, pin)
	res.After.BootID = res.After.BootID + "-" + string(rune('0'+n))
	return res, err
}

// stepEndFailingStore fails, once, the transaction that moves the incident
// out of EXECUTING after the named step.
type stepEndFailingStore struct {
	*sqlite.Store
	step string
	mu   sync.Mutex
	left int
}

func (s *stepEndFailingStore) WithTx(ctx context.Context, fn func(store.Tx) error) error {
	return s.Store.WithTx(ctx, func(tx store.Tx) error { return fn(stepEndFailingTx{tx, s}) })
}

type stepEndFailingTx struct {
	store.Tx
	s *stepEndFailingStore
}

func (tx stepEndFailingTx) AppendAudit(ctx context.Context, e *types.AuditEntry) error {
	if e.Action == tx.s.step && e.FromState == types.StateExecuting && e.ToState != types.StateExecuting {
		tx.s.mu.Lock()
		failing := tx.s.left > 0
		if failing {
			tx.s.left--
		}
		tx.s.mu.Unlock()
		if failing {
			return errors.New("store unavailable")
		}
	}
	return tx.Tx.AppendAudit(ctx, e)
}

// A recycle that ran is not run again when the state change after it fails
// and the step is recovered: the cloud is asked once.
func TestRecycleThatRanIsNotRunAgain(t *testing.T) {
	book := &playbook.Playbook{Name: "recycle", Target: "node",
		Steps: []playbook.Step{{Name: "recycle", Action: "platform.recycle_node", Approval: "required"}}}
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{"recycle": book}, []playbook.Policy{
		{Class: types.ClassFellOffBus, Playbook: "recycle", RecycleEnabled: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	p := &countingRecycler{recyclePlatform: &recyclePlatform{configured: true, nodeReady: true}}
	notifier := &recordingNotifier{}
	failing := &stepEndFailingStore{Store: st, step: "recycle", left: 1}
	c := New(failing, st, engine, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 4, MaxConcurrentReboots: 1}),
		nil, p, nil, notifier, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx := context.Background()
	now := time.Now()
	inc := &types.Incident{ID: "inc-recycle", Target: types.Target{Node: "node-a"}, CloudIdentity: recycleTestPin(),
		Class: types.ClassFellOffBus, State: types.StateEvaluating, Playbook: "recycle",
		OpenedAt: now, UpdatedAt: now, StateChangedAt: now}
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}

	approvals := 0
	deadline := time.Now().Add(10 * time.Second)
	for {
		got, err := st.GetIncident(ctx, inc.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.State == types.StateVerifying || got.State.Halted() {
			break
		}
		if got.State == types.StateAwaitingApproval {
			approvals++
			if err := c.DecideApproval(ctx, inc.ID, "alice", "cli", types.ApprovalApproved, 0, "", ""); err != nil {
				t.Fatal(err)
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("state=%s%s", got.State, dump(trail(t, st, inc.ID)))
		}
		if !c.isInFlight(inc.ID) {
			c.reconcile(ctx)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if failing.left != 0 {
		t.Fatal("the state change after the recycle was not failed")
	}
	if approvals != 1 {
		t.Fatalf("approvals asked = %d, want 1: the recovered recycle is not asked about again%s", approvals, dump(trail(t, st, inc.ID)))
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.recycles != 1 {
		t.Fatalf("recycles = %d, want 1%s", p.recycles, dump(trail(t, st, inc.ID)))
	}
}

// A controller that stopped after the recycle's pin update and before its
// outcome is written recovers the step as done, with its outcome, and does
// not ask the cloud again.
func TestRecycleRecoveredBeforeItsOutcomeIsNotRunAgain(t *testing.T) {
	c, st, p, inc := recoveringRecycle(t)
	ctx := context.Background()
	before := recycleTestPin()
	after := *before
	after.BootID = "boot-after-recycle"
	if err := c.repinAfterRecycle(ctx, inc, cloud.RecycleResult{Before: *before, After: after, CompletedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}

	// The restarted controller: EXECUTING with no step running.
	for i := 0; i < 3; i++ {
		c.reconcile(ctx)
	}
	got, err := st.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	entries := trail(t, st, inc.ID)
	if got.State != types.StateVerifying {
		t.Fatalf("state=%s, want VERIFYING%s", got.State, dump(entries))
	}
	if p.recycles != 0 {
		t.Fatalf("recycles = %d, want none after the restart%s", p.recycles, dump(entries))
	}
	if rows := outcomeRows(t, st, inc.ID); rows["recycle"] != 1 {
		t.Fatalf("outcome rows = %v, want the recycle's one%s", rows, dump(entries))
	}
}

// recoveringRecycle is a controller over a recycle step that a stopped
// controller left in EXECUTING.
func recoveringRecycle(t *testing.T) (*Controller, *sqlite.Store, *countingRecycler, *types.Incident) {
	t.Helper()
	book := &playbook.Playbook{Name: "recycle", Target: "node",
		Steps: []playbook.Step{{Name: "recycle", Action: "platform.recycle_node", Approval: "required"}}}
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{"recycle": book}, []playbook.Policy{
		{Class: types.ClassFellOffBus, Playbook: "recycle", RecycleEnabled: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	p := &countingRecycler{recyclePlatform: &recyclePlatform{configured: true, nodeReady: true}}
	c := New(st, st, engine, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 4, MaxConcurrentReboots: 1}),
		nil, p, nil, &recordingNotifier{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	now := time.Now()
	inc := &types.Incident{ID: "inc-recycle", Target: types.Target{Node: "node-a"}, CloudIdentity: recycleTestPin(),
		Class: types.ClassFellOffBus, State: types.StateExecuting, Playbook: "recycle",
		OpenedAt: now, UpdatedAt: now, StateChangedAt: now}
	if err := st.CreateIncident(context.Background(), inc); err != nil {
		t.Fatal(err)
	}
	return c, st, p, inc
}

// A controller that stopped after it asked the cloud for a recycle and
// before the pin update does not know whether the machine was recycled: the
// step goes to a person, without a new approval round and without asking the
// cloud again.
func TestRecycleRequestedWithoutResultGoesToAPerson(t *testing.T) {
	c, st, p, inc := recoveringRecycle(t)
	ctx := context.Background()
	if err := st.AppendAudit(ctx, &types.AuditEntry{IncidentID: inc.ID, Time: time.Now(), FromState: inc.State, ToState: inc.State,
		Actor: "system", Action: recycleRequest.requested, Result: "asking the cloud to recycle instance i-old",
		Params: map[string]string{"action_id": actionID(inc), "instance_id": "i-old"}}); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 3; i++ {
		c.reconcile(ctx)
	}
	got, err := st.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	entries := trail(t, st, inc.ID)
	if got.State != types.StateNeedsHuman {
		t.Fatalf("state=%s, want NEEDS_HUMAN%s", got.State, dump(entries))
	}
	if p.recycles != 0 {
		t.Fatalf("recycles = %d, want none%s", p.recycles, dump(entries))
	}
	if !auditHas(entries, "quarantine", "KubeNeuron was about to ask the cloud to recycle instance i-old behind node node-a in step recycle, and it has no record of a result. The recycle may have run") {
		t.Fatalf("no handover saying the recycle may have run%s", dump(entries))
	}
	if auditHas(entries, "recycle", "step requires human approval") {
		t.Fatalf("a new approval round was opened%s", dump(entries))
	}
}

// intentRefusingStore refuses the row written before a recycle or a
// replacement asks the cloud.
type intentRefusingStore struct{ *sqlite.Store }

func (s intentRefusingStore) AppendAudit(ctx context.Context, e *types.AuditEntry) error {
	if e.Action == recycleRequest.requested || e.Action == replaceRequest.requested {
		return errors.New("store unavailable")
	}
	return s.Store.AppendAudit(ctx, e)
}

// A recycle whose request cannot be recorded does not ask the cloud.
func TestRecycleWithoutItsRequestRecordedDoesNotAskTheCloud(t *testing.T) {
	c, st, p, inc := recoveringRecycle(t)
	c.store = intentRefusingStore{st}
	if _, err := c.recycleNodeStep(context.Background(), inc, false); err == nil {
		t.Fatal("the recycle went on without its request recorded")
	}
	if p.recycles != 0 {
		t.Fatalf("recycles = %d, want none", p.recycles)
	}
}

// poolRecycler is countingRecycler whose node is in the policy's pool.
type poolRecycler struct{ *countingRecycler }

func (p poolRecycler) ListNodes(context.Context) ([]types.Node, error) {
	return []types.Node{{Name: "node-a", UID: "uid-a", Labels: map[string]string{"pool": "train"}}}, nil
}

// Under an Automatic policy the recovered recycle is not authorised again
// by the policy: the cloud is asked once, and no person is asked.
func TestAutomaticRecycleThatRanIsNotRunAgain(t *testing.T) {
	settings := autoSettings()
	book := &playbook.Playbook{Name: "recycle", Target: "node",
		Steps: []playbook.Step{{Name: "recycle", Action: "platform.recycle_node", Approval: "required"}}}
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{"recycle": book}, []playbook.Policy{{
		Name: autoPolicy, Class: types.ClassFellOffBus, Playbook: "recycle", Mode: recoverymode.Automatic, Automatic: settings,
		RecycleEnabled: true,
	}})
	if err != nil {
		t.Fatal(err)
	}
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	for _, n := range []string{"node-a", "n2", "n3", "n4"} {
		if err := st.UpsertNode(ctx, &types.Node{Name: n, Labels: map[string]string{"pool": "train"}}); err != nil {
			t.Fatal(err)
		}
	}
	p := &countingRecycler{recyclePlatform: &recyclePlatform{configured: true, nodeReady: true}}
	notifier := &recordingNotifier{}
	failing := &stepEndFailingStore{Store: st, step: "recycle", left: 1}
	c := New(failing, st, engine, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 8, MaxConcurrentReboots: 8}),
		safety.NewFlapDetector(100, time.Hour), poolRecycler{p}, nil, notifier, slog.New(slog.NewTextHandler(io.Discard, nil)))
	c.SetTimings(time.Millisecond, 0)
	qualifyAutoProfile(t, c)
	id := openOn(t, c, "node-a")

	deadline := time.Now().Add(10 * time.Second)
	for {
		got, err := st.GetIncident(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.State == types.StateAwaitingApproval || got.State.Halted() || got.State == types.StateVerifying || got.State == types.StateResolved {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("state=%s%s", got.State, dump(trail(t, st, id)))
		}
		if !c.isInFlight(id) {
			c.reconcile(ctx)
		}
		time.Sleep(5 * time.Millisecond)
	}
	entries := trail(t, st, id)
	if failing.left != 0 {
		t.Fatalf("the recycle did not run under the policy%s", dump(entries))
	}
	if len(notifier.approvals) != 0 {
		t.Fatalf("a person was asked: %v%s", notifier.approvals, dump(entries))
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.recycles != 1 {
		t.Fatalf("recycles = %d, want 1%s", p.recycles, dump(entries))
	}
}

// refusingRecycler fails every recycle with err, without recycling.
type refusingRecycler struct {
	*countingRecycler
	err error
}

func (p refusingRecycler) RecyclePinnedNodeVerified(context.Context, cloud.NodeIdentity) (cloud.RecycleResult, error) {
	return cloud.RecycleResult{}, p.err
}

// A recycle the guard refused before it called the cloud closes its request:
// the recovered step takes the ladder's ordinary path. A failure that may
// have come after the cloud was called still goes to a person.
func TestRecycleRefusedBeforeTheCloudIsNotHandedOver(t *testing.T) {
	for name, tc := range map[string]struct {
		err       error
		handedOff bool
	}{
		"refused before the call": {err: platform.CloudNotAsked(errors.New("cloud recycle unavailable: not viable")), handedOff: false},
		"failed after the call":   {err: context.DeadlineExceeded, handedOff: true},
	} {
		t.Run(name, func(t *testing.T) {
			c, st, p, inc := recoveringRecycle(t)
			c.platform = refusingRecycler{p, tc.err}
			ctx := context.Background()
			if _, err := c.recycleNodeStep(ctx, inc, false); err == nil {
				t.Fatal("the refused recycle reported success")
			}

			// The restarted controller: EXECUTING with no step running.
			for i := 0; i < 3; i++ {
				c.reconcile(ctx)
			}
			got, err := st.GetIncident(ctx, inc.ID)
			if err != nil {
				t.Fatal(err)
			}
			entries := trail(t, st, inc.ID)
			handedOff := auditHas(entries, "quarantine", "The recycle may have run")
			if handedOff != tc.handedOff || (got.State == types.StateNeedsHuman) != tc.handedOff {
				t.Fatalf("state=%s, handed to a person=%v, want %v%s", got.State, handedOff, tc.handedOff, dump(entries))
			}
		})
	}
}
