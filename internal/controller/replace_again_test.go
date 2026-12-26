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
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// countingReplacer is a platform whose provider records no intent of its
// own: it counts the replacements the cloud was asked for, fails them with
// err, and reports the node gone once gone is set.
type countingReplacer struct {
	*recyclePlatform
	mu       sync.Mutex
	replaces int
	err      error
	gone     bool
}

func (p *countingReplacer) ReplacePinnedNode(ctx context.Context, pin cloud.NodeIdentity) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return p.err
	}
	p.replaces++
	return p.recyclePlatform.ReplacePinnedNode(ctx, pin)
}

func (p *countingReplacer) CloudNode(ctx context.Context, node string) (cloud.NodeRef, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.gone {
		return cloud.NodeRef{}, platform.ErrNodeNotFound
	}
	return p.recyclePlatform.CloudNode(ctx, node)
}

func (p *countingReplacer) NodeExists(ctx context.Context, node string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.gone {
		return false, nil
	}
	return p.recyclePlatform.NodeExists(ctx, node)
}

func (p *countingReplacer) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.replaces
}

// replaceRig is a controller over a remove-first replace step, its incident
// stored in state.
func replaceRig(t *testing.T, state types.IncidentState, failEnd int) (*Controller, *sqlite.Store, *countingReplacer, *stepEndFailingStore, *types.Incident) {
	t.Helper()
	book := &playbook.Playbook{Name: "replace", Target: "node",
		Steps: []playbook.Step{{Name: "replace", Action: "platform.replace_node", Approval: "required"}}}
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{"replace": book}, []playbook.Policy{
		{Class: types.ClassFellOffBus, Playbook: "replace", ReplacementStrategy: recoverymode.RemoveFirst},
	})
	if err != nil {
		t.Fatal(err)
	}
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	p := &countingReplacer{recyclePlatform: &recyclePlatform{configured: true, nodeReady: true}}
	failing := &stepEndFailingStore{Store: st, step: "replace", left: failEnd}
	c := New(failing, st, engine, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 4, MaxConcurrentReboots: 1}),
		nil, p, nil, &recordingNotifier{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	now := time.Now()
	inc := &types.Incident{ID: "inc-replace", Target: types.Target{Node: "node-a"}, CloudIdentity: recycleTestPin(),
		Class: types.ClassFellOffBus, State: state, Playbook: "replace", OpenedAt: now, UpdatedAt: now, StateChangedAt: now}
	if err := st.CreateIncident(context.Background(), inc); err != nil {
		t.Fatal(err)
	}
	return c, st, p, failing, inc
}

// recordReplaceRequest writes the request a stopped controller left behind.
func recordReplaceRequest(t *testing.T, c *Controller, inc *types.Incident) {
	t.Helper()
	if err := c.recordCloudRequest(context.Background(), inc, replaceRequest, *recycleTestPin()); err != nil {
		t.Fatal(err)
	}
}

// A replacement that ran is not run again when the state change after it
// fails and the step is recovered: the cloud is asked once, and the person
// once.
func TestReplaceThatRanIsNotRunAgain(t *testing.T) {
	c, st, p, failing, inc := replaceRig(t, types.StateEvaluating, 1)
	ctx := context.Background()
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
	entries := trail(t, st, inc.ID)
	if failing.left != 0 {
		t.Fatalf("the state change after the replacement was not failed%s", dump(entries))
	}
	if approvals != 1 || p.count() != 1 {
		t.Fatalf("approvals = %d, replacements = %d, want 1 and 1%s", approvals, p.count(), dump(entries))
	}
	if !auditHas(entries, "recover-confirmed-replace", "it is not run again") {
		t.Fatalf("no record that the replacement was recovered%s", dump(entries))
	}
}

// A controller that stopped after it asked the cloud for a replacement and
// before its outcome does not know whether the instance was removed: the
// step goes to a person, without a new approval round and without asking the
// cloud again.
func TestReplaceRequestedWithoutResultGoesToAPerson(t *testing.T) {
	c, st, p, _, inc := replaceRig(t, types.StateExecuting, 0)
	ctx := context.Background()
	recordReplaceRequest(t, c, inc)
	for i := 0; i < 3; i++ {
		c.reconcile(ctx)
	}
	got, err := st.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	entries := trail(t, st, inc.ID)
	if got.State != types.StateNeedsHuman || p.count() != 0 {
		t.Fatalf("state=%s, replacements=%d, want NEEDS_HUMAN and none%s", got.State, p.count(), dump(entries))
	}
	if !auditHas(entries, "quarantine", "KubeNeuron was about to ask the cloud to replace instance i-old behind node node-a in step replace, and it has no record of a result. The replacement may have run") {
		t.Fatalf("no handover saying the replacement may have run%s", dump(entries))
	}
	if auditHas(entries, "replace", "step requires human approval") {
		t.Fatalf("a new approval round was opened%s", dump(entries))
	}
}

// A replacement the guard refused before it called the cloud closes its
// request: the recovered step takes the ladder's ordinary path. A failure
// that may have come after the cloud was called still goes to a person.
func TestReplaceRefusedBeforeTheCloudIsNotHandedOver(t *testing.T) {
	for name, tc := range map[string]struct {
		err       error
		handedOff bool
	}{
		"refused before the call": {err: platform.CloudNotAsked(errors.New("cloud replacement unavailable: repair active")), handedOff: false},
		"failed after the call":   {err: context.DeadlineExceeded, handedOff: true},
	} {
		t.Run(name, func(t *testing.T) {
			c, st, p, _, inc := replaceRig(t, types.StateExecuting, 0)
			p.err = tc.err
			ctx := context.Background()
			if _, err := c.recycleNodeStep(ctx, inc, true); err == nil {
				t.Fatal("the refused replacement reported success")
			}
			for i := 0; i < 3; i++ {
				c.reconcile(ctx)
			}
			got, err := st.GetIncident(ctx, inc.ID)
			if err != nil {
				t.Fatal(err)
			}
			entries := trail(t, st, inc.ID)
			handedOff := auditHas(entries, "quarantine", "The replacement may have run")
			if handedOff != tc.handedOff || (got.State == types.StateNeedsHuman) != tc.handedOff {
				t.Fatalf("state=%s, handed to a person=%v, want %v%s", got.State, handedOff, tc.handedOff, dump(entries))
			}
		})
	}
}

// A replacement whose request cannot be recorded does not ask the cloud.
func TestReplaceWithoutItsRequestRecordedDoesNotAskTheCloud(t *testing.T) {
	c, st, p, _, inc := replaceRig(t, types.StateExecuting, 0)
	c.store = intentRefusingStore{st}
	if _, err := c.recycleNodeStep(context.Background(), inc, true); err == nil {
		t.Fatal("the replacement went on without its request recorded")
	}
	if p.count() != 0 {
		t.Fatalf("replacements = %d, want none", p.count())
	}
}

// A replacement asked for before the controller stopped, on a node that is
// gone by the restart, still goes to a person: a missing Node does not show
// which machine took its place. Another incident on the same machine finds
// that replacement, waits while a person handles it, and is then handed over
// with it, not left to recover alone.
func TestReplaceRequestedOnAGoneNodeGoesToAPersonWithItsFollowers(t *testing.T) {
	c, st, p, _, inc := replaceRig(t, types.StateExecuting, 0)
	ctx := context.Background()
	recordReplaceRequest(t, c, inc)
	if err := st.AppendAudit(ctx, &types.AuditEntry{IncidentID: inc.ID, Time: time.Now(), FromState: types.StateAwaitingApproval, ToState: types.StateExecuting,
		Actor: "alice", Action: "replace", Result: auditStepStartResult("platform.replace_node")}); err != nil {
		t.Fatal(err)
	}
	p.gone = true
	for i := 0; i < 3; i++ {
		c.reconcile(ctx)
	}
	got, err := st.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != types.StateNeedsHuman || p.count() != 0 {
		t.Fatalf("state=%s, replacements=%d, want NEEDS_HUMAN and none%s", got.State, p.count(), dump(trail(t, st, inc.ID)))
	}

	now := time.Now()
	follower := &types.Incident{ID: "inc-follower", Target: types.Target{Node: "node-a"}, CloudIdentity: recycleTestPin(),
		Class: types.ClassECCDBE, State: types.StateEvaluating, Playbook: "replace", OpenedAt: now, UpdatedAt: now, StateChangedAt: now}
	if err := st.CreateIncident(ctx, follower); err != nil {
		t.Fatal(err)
	}
	owner, _, err := c.machineReplacer(ctx, follower)
	if err != nil {
		t.Fatal(err)
	}
	if owner == nil || owner.ID != inc.ID {
		t.Fatalf("the follower does not find the replacement of %s: %+v", inc.ID, owner)
	}
	// The follower waits while a person handles the owner, then is handed
	// over with it.
	if ended, err := c.endWithRemovedMachine(ctx, follower); err != nil || ended {
		t.Fatalf("ended=%v err=%v, want the follower waiting for %s", ended, err, inc.ID)
	}
	if err := c.ResolveIncident(ctx, inc.ID, "alice", "checked in the provider"); err != nil {
		t.Fatal(err)
	}
	if ended, err := c.endWithRemovedMachine(ctx, follower); err != nil || !ended {
		t.Fatalf("ended=%v err=%v, want the follower handed over with the owner", ended, err)
	}
	entries := trail(t, st, follower.ID)
	if !auditHasParam(entries, "quarantine", "owner_id", inc.ID) {
		t.Fatalf("the follower's handover does not name %s%s", inc.ID, dump(entries))
	}
}

// poolReplacer is countingReplacer whose node is in the policy's pool.
type poolReplacer struct{ *countingReplacer }

func (p poolReplacer) ListNodes(context.Context) ([]types.Node, error) {
	return []types.Node{{Name: "node-a", UID: "uid-a", Labels: map[string]string{"pool": "train"}}}, nil
}

// Under an Automatic policy the recovered replacement is not authorised
// again by the policy: the cloud is asked once, and no person is asked.
func TestAutomaticReplaceThatRanIsNotRunAgain(t *testing.T) {
	book := &playbook.Playbook{Name: "replace", Target: "node",
		Steps: []playbook.Step{{Name: "replace", Action: "platform.replace_node", Approval: "required"}}}
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{"replace": book}, []playbook.Policy{{
		Name: autoPolicy, Class: types.ClassFellOffBus, Playbook: "replace", Mode: recoverymode.Automatic, Automatic: autoSettings(),
		ReplacementStrategy: recoverymode.RemoveFirst,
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
	p := &countingReplacer{recyclePlatform: &recyclePlatform{configured: true, nodeReady: true}}
	notifier := &recordingNotifier{}
	failing := &stepEndFailingStore{Store: st, step: "replace", left: 1}
	c := New(failing, st, engine, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 8, MaxConcurrentReboots: 8}),
		safety.NewFlapDetector(100, time.Hour), poolReplacer{p}, nil, notifier, slog.New(slog.NewTextHandler(io.Discard, nil)))
	c.SetTimings(time.Millisecond, 0)
	qualifyAutoProfile(t, c)
	id := openOn(t, c, "node-a")

	deadline := time.Now().Add(10 * time.Second)
	for {
		got, err := st.GetIncident(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.State == types.StateAwaitingApproval || got.State.Halted() || got.State == types.StateVerifying {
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
		t.Fatalf("the replacement did not run under the policy%s", dump(entries))
	}
	if len(notifier.approvals) != 0 || p.count() != 1 {
		t.Fatalf("approval requests = %d, replacements = %d, want none and 1%s", len(notifier.approvals), p.count(), dump(entries))
	}
}
