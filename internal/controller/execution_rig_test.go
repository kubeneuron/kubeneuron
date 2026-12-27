// SPDX-License-Identifier: Apache-2.0

package controller

// Round-7 item 7.3: the assembled execution/recovery rig. The ingestion half
// of the pipeline got its system-level tests in round 6; this is the other
// half, through the REAL wiring end to end: the controller's own backend
// methods (NextAction/CompleteAction with boot identity and lease tokens),
// the real durable queue in a real sqlite store, and the real agentrpc
// actuator — no fakes between the walk and the store. An execution-side
// analogue of the round-5 outbox bug (something dropped between the
// EXECUTING transition and the enqueue, or between claim and completion
// accounting) fails loudly here.

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/action"
	"github.com/kubeneuron/kubeneuron/internal/actuator/agentrpc"
	"github.com/kubeneuron/kubeneuron/internal/inventory"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// rigAgent drives the controller's REAL httpapi.Backend methods the way a
// node agent does: poll NextAction with a boot header, execute, post the
// result with the lease token and the same boot identity.
type rigAgent struct {
	c      *Controller
	node   string
	bootID string
	// answer, when set, is what the agent reports for an action; without
	// it every action succeeds.
	answer func(types.Action) types.ActionResult
	// silent takes actions and answers none, like an agent whose node went
	// down under it.
	silent bool
	// took, when set, runs once the agent took an action.
	took func(types.Action)

	mu       sync.Mutex
	executed []types.Action
}

func (a *rigAgent) pollOnce(t *testing.T) bool {
	t.Helper()
	claimed, err := a.poll()
	if err != nil {
		t.Fatalf("rig agent poll: %v", err)
	}
	return claimed
}

// poll performs one claim/complete cycle; a nil error with claimed=false
// means the queue was empty.
func (a *rigAgent) poll() (bool, error) {
	req := httptest.NewRequest("GET", "/api/v1/agents/actions", nil)
	req.Header.Set(types.AgentBootIDHeader, a.bootID)
	queued, err := a.c.NextAction(req, a.node)
	if err != nil {
		return false, err
	}
	if queued == nil {
		return false, nil
	}
	a.mu.Lock()
	a.executed = append(a.executed, queued.Action)
	a.mu.Unlock()
	if a.took != nil {
		a.took(queued.Action)
	}
	if a.silent {
		return true, nil
	}
	result := types.ActionResult{OK: true, Output: "rig: " + string(queued.Action.Type)}
	if a.answer != nil {
		result = a.answer(queued.Action)
	}
	result.ActionID = queued.Action.ID
	post := httptest.NewRequest("POST", "/api/v1/agents/actions/result", nil)
	post.Header.Set(types.AgentBootIDHeader, a.bootID)
	return true, a.c.CompleteAction(post, a.node, queued.Action.ID, queued.LeaseToken, result)
}

// serve polls until the test cleans up, like the real agent's action loop.
// Shutdown is SYNCHRONOUS (cleanup waits for the goroutine), so a straggling
// poll can never hit the store after the test closed it; poll errors during
// the run surface as test errors, never as post-test Fatals from a goroutine.
func (a *rigAgent) serve(t *testing.T) {
	t.Helper()
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := a.poll(); err != nil {
				select {
				case <-stop: // shutting down; the store may already be closed
				default:
					t.Errorf("rig agent poll: %v", err)
				}
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	t.Cleanup(func() {
		close(stop)
		<-done
	})
}

func executionRig(t *testing.T, steps []playbook.Step) (*Controller, *sqlite.Store, *recordingNotifier) {
	t.Helper()
	return executionRigBooks(t, &playbook.Playbook{Name: "rig", Target: "node", Steps: steps})
}

// executionRigBooks is executionRig with whole playbooks, so the rig playbook
// can escalate to another.
func executionRigBooks(t *testing.T, books ...*playbook.Playbook) (*Controller, *sqlite.Store, *recordingNotifier) {
	t.Helper()
	byName := make(map[string]*playbook.Playbook, len(books))
	for _, book := range books {
		byName[book.Name] = book
	}
	engine, err := playbook.NewEngine(byName, nil)
	if err != nil {
		t.Fatal(err)
	}
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	notifier := &recordingNotifier{}
	c := New(st, st, engine, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 4, MaxConcurrentReboots: 1}),
		nil, nil, agentrpc.New(st, 0), notifier, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := st.UpsertNode(context.Background(), &types.Node{Name: "n1", AgentLastSeen: time.Now()}); err != nil {
		t.Fatal(err)
	}
	return c, st, notifier
}

func rigIncident() *types.Incident {
	now := time.Now()
	return &types.Incident{
		ID: "inc-rig", Target: types.Target{Node: "n1"},
		Class: types.ClassFellOffBus, State: types.StateEvaluating,
		Playbook: "rig", DryRun: false,
		OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
	}
}

func waitForIncident(t *testing.T, st *sqlite.Store, id string, ok func(*types.Incident) bool) *types.Incident {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		inc, err := st.GetIncident(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if ok(inc) {
			return inc
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for incident condition; state=%s step=%d", inc.State, inc.StepIndex)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func approveRigStep(t *testing.T, ctx context.Context, c *Controller, id string) {
	t.Helper()
	if err := c.DecideApproval(ctx, id, "alice", "cli", types.ApprovalApproved, 0, "", ""); err != nil {
		t.Fatal(err)
	}
	c.reconcile(ctx)
}

// Dispatch → real durable claim → real completion → post-step advance: the
// whole chain through one process, no fakes.
func TestRigDispatchClaimCompleteAdvance(t *testing.T) {
	c, st, _ := executionRig(t, []playbook.Step{
		{Name: "diag", Action: "agent.run_diag"},
	})
	ctx := context.Background()
	inc := rigIncident()
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	agent := &rigAgent{c: c, node: "n1", bootID: "boot-1"}
	agent.serve(t)

	c.reconcile(ctx)
	approveRigStep(t, ctx, c, inc.ID)

	got := waitForIncident(t, st, inc.ID, func(i *types.Incident) bool {
		return i.State == types.StateVerifying
	})
	if got.StepIndex != 1 {
		t.Fatalf("step index = %d, want 1", got.StepIndex)
	}
	agent.mu.Lock()
	defer agent.mu.Unlock()
	if len(agent.executed) != 1 || agent.executed[0].Type != types.ActionRunDiag {
		t.Fatalf("agent executed %+v, want exactly one run_diag", agent.executed)
	}
	// The remediation slot's durable bit survives into VERIFYING.
	if !got.RemediationSlotHeld {
		t.Fatal("the durable slot bit must be held through VERIFYING")
	}
}

// refusalRig wires a rig playbook with the given steps that escalates to a
// reboot, and an agent that answers every action with answer. It approves the
// first step if that waits for approval, and returns once the incident went to
// a person or escalated.
func refusalRig(t *testing.T, steps []playbook.Step, answer types.ActionResult) (*sqlite.Store, *types.Incident) {
	t.Helper()
	c, st, _ := executionRigBooks(t,
		&playbook.Playbook{Name: "rig", Target: "node", Steps: steps, OnFailure: playbook.OnFailure{EscalateTo: "hammer"}},
		&playbook.Playbook{Name: "hammer", Target: "node", Steps: []playbook.Step{{Name: "reboot", Action: "agent.reboot"}}})
	ctx := context.Background()
	inc := rigIncident()
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	agent := &rigAgent{c: c, node: "n1", bootID: "boot-1",
		answer: func(types.Action) types.ActionResult { return answer }}
	agent.serve(t)

	c.reconcile(ctx)
	parked, err := st.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if parked.State == types.StateAwaitingApproval {
		approveRigStep(t, ctx, c, inc.ID)
	}
	return st, waitForIncident(t, st, inc.ID, func(i *types.Incident) bool {
		return i.State == types.StateNeedsHuman || i.Playbook != "rig"
	})
}

// The real actuator returns what the agent reported together with the error
// of a step the agent failed. An agent without a DCGM client refuses a RunDiag
// step with its own code in that result, and the incident goes to a person
// instead of moving on to the next playbook. A diagnostic that ran and failed
// still escalates.
func TestRigRunDiagRefusalHandsOverAndAFailureEscalates(t *testing.T) {
	for _, tc := range []struct {
		name         string
		answer       types.ActionResult
		handedOver   bool
		wantPlaybook string
	}{
		{"agent has no DCGM client",
			types.ActionResult{Error: types.NoDCGMClientMessage, Refusal: types.RefusalNoDCGMClient}, true, "rig"},
		{"diagnostic ran and failed",
			types.ActionResult{Error: "dcgmi diag -r 1: exit status 226", Output: "Memory: Fail"}, false, "hammer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, got := refusalRig(t, []playbook.Step{{Name: "diag", Action: "agent.run_diag"}}, tc.answer)
			if (got.State == types.StateNeedsHuman) != tc.handedOver || got.Playbook != tc.wantPlaybook {
				t.Fatalf("incident = %s in %s, want handed over %v in %s", got.State, got.Playbook, tc.handedOver, tc.wantPlaybook)
			}
			if !tc.handedOver {
				return
			}
			trail, err := st.AuditTrail(context.Background(), got.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range trail {
				if e.ToState == types.StateNeedsHuman && e.Params["cause"] == "the agent refused run_diag: "+types.RefusalNoDCGMClient {
					return
				}
			}
			t.Fatalf("no hand-over for the refusal in the audit trail: %+v", trail)
		})
	}
}

// An idle guard the agent refused through the real actuator is counted as
// protection: its code arrives in the result returned with the step's error.
// The rig incident names no device, so the rung behind the guard is a reboot.
func TestRigIdleRefusalIsCountedAsProtection(t *testing.T) {
	before := snapshotDeferrals()
	_, got := refusalRig(t, []playbook.Step{
		{Name: "idle", Action: "agent.idle_check"},
		{Name: "reboot", Action: "agent.reboot"},
	}, types.ActionResult{Error: "GPU 0 is still held by trainer(11621)", Refusal: types.RefusalNotIdle})
	if got.State != types.StateNeedsHuman || got.Playbook != "rig" {
		t.Fatalf("incident = %s in %s, want %s in rig", got.State, got.Playbook, types.StateNeedsHuman)
	}
	assertDeferred(t, before, metrics.DeferNotIdle)
}

// Controller dies after the step queued its action, before any result: the
// next controller resumes the step from that SAME queued action under the
// approval already given — the agent executes exactly once.
func TestRigControllerDeathMidStepReattachesNotDuplicates(t *testing.T) {
	c, st, _ := executionRig(t, []playbook.Step{
		{Name: "diag", Action: "agent.run_diag"},
	})
	ctx := context.Background()
	inc := rigIncident()
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}

	// First controller: start the step with NO agent serving, then "die"
	// (cancel its step context so the goroutine exits without a result).
	stepCtx, kill := context.WithCancel(ctx)
	c.reconcile(stepCtx)
	approveRigStep(t, stepCtx, c, inc.ID)
	waitForIncident(t, st, inc.ID, func(i *types.Incident) bool {
		return i.State == types.StateExecuting
	})
	queuedInc, err := st.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	enqueueDeadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := st.GetAction(ctx, actionID(queuedInc)); err == nil {
			break
		}
		if time.Now().After(enqueueDeadline) {
			t.Fatal("the step goroutine never enqueued its action")
		}
		time.Sleep(10 * time.Millisecond)
	}
	kill()
	// Wait until the dead controller's step goroutine has exited.
	deadline := time.Now().Add(5 * time.Second)
	for c.isInFlight(inc.ID) {
		if time.Now().After(deadline) {
			t.Fatal("killed step goroutine never exited")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Second controller over the same store: rebuild occupancy from the
	// durable bit, recover the orphaned EXECUTING incident, re-drive.
	book := &playbook.Playbook{Name: "rig", Target: "node", Steps: []playbook.Step{{Name: "diag", Action: "agent.run_diag"}}}
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{"rig": book}, nil)
	if err != nil {
		t.Fatal(err)
	}
	c2 := New(st, st, engine, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 4, MaxConcurrentReboots: 1}),
		nil, nil, agentrpc.New(st, 0), &recordingNotifier{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := c2.RebuildGateOccupancy(ctx); err != nil {
		t.Fatal(err)
	}
	agent := &rigAgent{c: c2, node: "n1", bootID: "boot-1"}
	agent.serve(t)

	// The recovery pass resumes the step from its queued action; no second
	// approval round is opened.
	c2.reconcile(ctx)
	waitForIncident(t, st, inc.ID, func(i *types.Incident) bool {
		return i.State == types.StateVerifying
	})

	agent.mu.Lock()
	executions := len(agent.executed)
	agent.mu.Unlock()
	if executions != 1 {
		t.Fatalf("agent executed %d times across the failover, want exactly once (idempotent re-attach)", executions)
	}
}

// Escalation cancels the pending action before the agent claims it: the
// in-flight Execute observes the cancellation and the agent's next poll finds
// an empty queue — the escalated-away step never runs.
func TestRigEscalationCancelsPendingActionBeforeClaim(t *testing.T) {
	c, st, _ := executionRig(t, []playbook.Step{
		{Name: "diag", Action: "agent.run_diag"},
	})
	ctx := context.Background()
	inc := rigIncident()
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}

	// Dispatch with no agent serving: the action sits pending.
	c.reconcile(ctx)
	approveRigStep(t, ctx, c, inc.ID)
	waitForIncident(t, st, inc.ID, func(i *types.Incident) bool {
		return i.State == types.StateExecuting
	})

	// The incident escalates (no ladder -> quarantine) while the step's
	// Execute is still polling; its pending action must be tombstoned. The
	// enqueue happens inside the step goroutine after the EXECUTING commit,
	// so wait for the action row before cancelling.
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
	storetest.CancelIncidentActions(t, st, fresh.ID)

	agent := &rigAgent{c: c, node: "n1", bootID: "boot-1"}
	if agent.pollOnce(t) {
		t.Fatal("a cancelled pending action must never be handed to the agent")
	}
	// The blocked Execute observes the cancellation and fails the step.
	waitForIncident(t, st, inc.ID, func(i *types.Incident) bool {
		return i.State.Halted() || i.State == types.StateEvaluating
	})
}

// An Observe step without a note sends no message of its own: the channels
// get "step observe done", not the step's wire name. With a note, they get
// the note and then the step's end.
func TestRigObserveStepMessages(t *testing.T) {
	for _, tc := range []struct {
		name   string
		dryRun bool
		params map[string]string
		want   []string
	}{
		{"without a note", false, nil, []string{"step observe done"}},
		{"simulated", true, map[string]string{"note": "watching the GPU"}, []string{"step observe: dry run"}},
		{"with a note", false, map[string]string{"note": "watching the GPU"}, []string{"watching the GPU", "step observe done. Details: kubeneuronctl incidents show inc-rig --details"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, st, notifier := executionRig(t, []playbook.Step{
				{Name: "observe", Action: "notify.observe", Params: tc.params},
			})
			ctx := context.Background()
			inc := rigIncident()
			inc.DryRun = tc.dryRun
			if err := st.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			c.reconcile(ctx)
			waitForIncident(t, st, inc.ID, func(i *types.Incident) bool {
				return i.State == types.StateVerifying
			})
			// The step's end is sent after VERIFYING is written: wait for it.
			waitFor(t, func() bool { return len(stepMessages(notifier)) >= len(tc.want) })
			if got := stepMessages(notifier); !slices.Equal(got, tc.want) {
				t.Fatalf("action_taken messages = %q, want %q", got, tc.want)
			}
		})
	}
}

// An incident whose playbook only observes records the note of its step on
// the "observe" entry of its audit trail and says it once in a notification:
// the operator puts such a step, with the reason, in place of a playbook
// whose node-level actions are not allowed. Without a note it says nothing.
func TestRigObservePlaybookSaysItsNote(t *testing.T) {
	for _, note := range []string{
		"Node-level actions are not allowed for this installation, so this step did not run; the incident is only observed. " +
			inventory.DiagnosticMessage("OperatorPermissionRequired"),
		"Node-level actions are not allowed for this installation, so this step did not run; the incident is only observed. " +
			inventory.DiagnosticMessage("InstallationOptInRequired"),
		"",
	} {
		var params map[string]string
		if note != "" {
			params = map[string]string{"note": note}
		}
		c, st, notifier := executionRig(t, []playbook.Step{{Name: "operator-permission-required", Action: "notify.observe", Params: params}})
		ctx := context.Background()
		inc := rigIncident()
		inc.State = types.StateOpen
		if err := st.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
		c.reconcile(ctx)
		waitForIncident(t, st, inc.ID, func(i *types.Incident) bool { return i.State == types.StateObserving })
		c.reconcile(ctx)
		trail, err := st.AuditTrail(ctx, inc.ID)
		if err != nil {
			t.Fatal(err)
		}
		var results []string
		for _, entry := range trail {
			if entry.Action == "observe" {
				results = append(results, entry.Result)
			}
		}
		if !slices.Equal(results, []string{note}) {
			t.Fatalf("observe entries %q, want one with %q", results, note)
		}
		notifier.mu.Lock()
		var got []string
		for _, ev := range notifier.events {
			if ev.Kind == notify.EventActionTaken {
				got = append(got, ev.Message)
			}
		}
		notifier.mu.Unlock()
		want := []string{note}
		if note == "" {
			want = nil
		}
		if !slices.Equal(got, want) {
			t.Fatalf("action_taken messages = %q, want %q", got, want)
		}
	}
}

// Approval park → decision → resume → execution, over the same real wiring.
func TestRigApprovalParkDecideResumeExecute(t *testing.T) {
	c, st, notifier := executionRig(t, []playbook.Step{
		{Name: "reboot", Action: "agent.reboot", Approval: "required"},
	})
	ctx := context.Background()
	inc := rigIncident()
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	agent := &rigAgent{c: c, node: "n1", bootID: "boot-1"}
	agent.serve(t)

	c.reconcile(ctx)
	waitForIncident(t, st, inc.ID, func(i *types.Incident) bool {
		return i.State == types.StateAwaitingApproval
	})
	if len(notifier.approvals) != 1 {
		t.Fatalf("approval requests = %d, want 1", len(notifier.approvals))
	}
	// The park recorded the request-time step identity.
	requested, err := st.LatestApproval(ctx, inc.ID)
	if err != nil || requested.Decision != types.ApprovalRequested {
		t.Fatalf("park request row = %+v, %v", requested, err)
	}

	if err := c.DecideApproval(ctx, inc.ID, "alice", "cli", types.ApprovalApproved, 0, "", ""); err != nil {
		t.Fatal(err)
	}
	c.reconcile(ctx)
	waitForIncident(t, st, inc.ID, func(i *types.Incident) bool {
		return i.State == types.StateVerifying
	})
	agent.mu.Lock()
	defer agent.mu.Unlock()
	if len(agent.executed) != 1 || agent.executed[0].Type != types.ActionReboot {
		t.Fatalf("agent executed %+v, want exactly the approved reboot", agent.executed)
	}
}

// Lease and boot-identity discipline through the real backend: an expired
// lease is reclaimable by a new boot, the old boot's completion is refused as
// lease-lost, and the new boot's completion lands.
func TestRigLeaseExpiryRebindsToTheNewBoot(t *testing.T) {
	c, st, _ := executionRig(t, []playbook.Step{
		{Name: "diag", Action: "agent.run_diag"},
	})
	ctx := context.Background()
	inc := rigIncident()
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	c.reconcile(ctx)
	approveRigStep(t, ctx, c, inc.ID)
	waitForIncident(t, st, inc.ID, func(i *types.Incident) bool {
		return i.State == types.StateExecuting
	})

	// Boot-1 claims through the real backend, then the node reboots (lease
	// expires while the result was never posted). The EXECUTING transition
	// commits BEFORE the step goroutine enqueues, so poll for the claim.
	req := httptest.NewRequest("GET", "/api/v1/agents/actions", nil)
	req.Header.Set(types.AgentBootIDHeader, "boot-1")
	var first *types.QueuedAction
	deadline := time.Now().Add(10 * time.Second)
	for first == nil {
		var err error
		if first, err = c.NextAction(req, "n1"); err != nil {
			t.Fatal(err)
		}
		if first == nil && time.Now().After(deadline) {
			t.Fatal("boot-1 never saw the dispatched action")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := st.SQL.ExecContext(ctx,
		`UPDATE actions SET lease_expires_at_ns=? WHERE id=?`,
		time.Now().Add(-time.Second).UnixNano(), first.Action.ID); err != nil {
		t.Fatal(err)
	}

	req2 := httptest.NewRequest("GET", "/api/v1/agents/actions", nil)
	req2.Header.Set(types.AgentBootIDHeader, "boot-2")
	second, err := c.NextAction(req2, "n1")
	if err != nil || second == nil || second.Action.ID != first.Action.ID {
		t.Fatalf("boot-2 reclaim = %+v, %v; want the same action", second, err)
	}

	// The pre-reboot boot's completion must be refused.
	stale := httptest.NewRequest("POST", "/api/v1/agents/actions/result", nil)
	stale.Header.Set(types.AgentBootIDHeader, "boot-1")
	if err := c.CompleteAction(stale, "n1", first.Action.ID, first.LeaseToken,
		types.ActionResult{ActionID: first.Action.ID, OK: true}); !errors.Is(err, store.ErrLeaseLost) {
		t.Fatalf("stale boot completion = %v, want ErrLeaseLost", err)
	}
	// The current boot's completion lands and the step advances.
	current := httptest.NewRequest("POST", "/api/v1/agents/actions/result", nil)
	current.Header.Set(types.AgentBootIDHeader, "boot-2")
	if err := c.CompleteAction(current, "n1", second.Action.ID, second.LeaseToken,
		types.ActionResult{ActionID: second.Action.ID, OK: true, Output: "done"}); err != nil {
		t.Fatal(err)
	}
	waitForIncident(t, st, inc.ID, func(i *types.Incident) bool {
		return i.State == types.StateVerifying
	})
}

func TestNotifyStepDetail(t *testing.T) {
	for _, tc := range []struct {
		name, action, want string
		stored, refuse     bool
	}{
		{"stored and refused", "notify.observe", "notice recorded", true, true},
		{"stored and accepted", "notify.ticket", "notice recorded", true, false},
		{"store failed", "notify.observe", "send requested", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			step := playbook.Step{Name: "record", Action: tc.action, Params: map[string]string{"note": "check this node"}}
			c, st, _ := executionRig(t, []playbook.Step{step})
			n := &noticeChannel{refusing: tc.refuse}
			c.notifier = n
			if !tc.stored {
				c.store = noticeInsertResult{st, errors.New("cannot save")}
			}
			inc := rigIncident()
			inc.State = types.StateExecuting
			if err := st.CreateIncident(t.Context(), inc); err != nil {
				t.Fatal(err)
			}
			c.runStep(t.Context(), c.runtimeConfig(t.Context()).Engine, inc, &step)
			waiting := waitingNotices(t, st)
			if tc.refuse && (len(n.got()) != 0 || len(waiting) == 0 || waiting[0].Message != step.Params["note"]) {
				t.Fatalf("want note waiting without acceptance, got %v, waiting %v", n.got(), waiting)
			}
			if !tc.refuse && len(n.got()) != 2 {
				t.Fatalf("want note and step notice, got %v", n.got())
			}
			rows := trail(t, st, inc.ID)
			for _, row := range rows {
				if row.Action == step.Name && row.ToState == types.StateVerifying {
					if got, want := row.Params[types.AuditDetailParam], tc.action+" "+tc.want; got != want {
						t.Fatalf("detail = %q, want %q", got, want)
					}
					return
				}
			}
			t.Fatalf("missing step transition%s", dump(rows))
		})
	}
}

func TestStepNoteLostBeforeTheQueue(t *testing.T) {
	for _, tc := range []struct {
		name, escalation, book string
		state                  types.IncidentState
	}{
		{"hand over", "", "rig", types.StateNeedsHuman},
		{"escalate", "next", "next", types.StateEvaluating},
	} {
		t.Run(tc.name, func(t *testing.T) {
			step := playbook.Step{Name: "observe", Action: "notify.observe", Params: map[string]string{"note": "check this node"}}
			c, st, _ := executionRigBooks(t,
				&playbook.Playbook{Name: "rig", Target: "node", Steps: []playbook.Step{step}, OnFailure: playbook.OnFailure{EscalateTo: tc.escalation}},
				&playbook.Playbook{Name: "next", Target: "node", Steps: []playbook.Step{{Name: "cordon", Action: "platform.cordon"}}},
			)
			c.store = noticeInsertResult{st, errors.New("cannot save")}
			a := queueTo(&noticeChannel{}, "slack", notify.NewDrops())
			for range 192 {
				_ = a.Notify(t.Context(), notify.NotifyEvent{Kind: notify.EventActionTaken})
			}
			c.notifier = notify.Multi{a}
			inc := rigIncident()
			inc.State = types.StateExecuting
			if err := st.CreateIncident(t.Context(), inc); err != nil {
				t.Fatal(err)
			}
			c.runStep(t.Context(), c.runtimeConfig(t.Context()).Engine, inc, &step)
			got := mustIncident(t, st, inc.ID)
			if got.State != tc.state || got.Playbook != tc.book {
				t.Errorf("incident in %s in %s, want %s in %s", got.State, got.Playbook, tc.state, tc.book)
			}
			rows := trail(t, st, inc.ID)
			for _, row := range rows {
				if row.Action == step.Name && strings.HasPrefix(row.Result, types.FailedStepPrefix) {
					if detail := row.Params[types.AuditDetailParam]; detail != "the note was not stored, and no notification channel took it" {
						t.Errorf("failure detail = %q", detail)
					}
					return
				}
			}
			t.Fatalf("missing failed step%s", dump(rows))
		})
	}
}

func stepMessages(notifier *recordingNotifier) []string {
	notifier.mu.Lock()
	defer notifier.mu.Unlock()
	var got []string
	for _, ev := range notifier.events {
		if ev.Kind == notify.EventActionTaken {
			got = append(got, ev.Message)
		}
	}
	return got
}

func TestDryRunStepNoticeForEveryAction(t *testing.T) {
	for _, def := range action.Definitions() {
		t.Run(def.Wire, func(t *testing.T) {
			step := playbook.Step{Name: "preview", Action: def.Wire}
			if def.Kind == action.KindNotify {
				step.Params = map[string]string{"note": "check this node"}
			}
			c, st, notifier := executionRig(t, []playbook.Step{step})
			inc := rigIncident()
			inc.State, inc.DryRun = types.StateExecuting, true
			if err := st.CreateIncident(t.Context(), inc); err != nil {
				t.Fatal(err)
			}
			c.runStep(t.Context(), c.runtimeConfig(t.Context()).Engine, inc, &step)
			rows := trail(t, st, inc.ID)
			if !auditHas(rows, step.Name, auditStepOutcomeResult(step.Action, true, true)) || !auditHas(rows, step.Name, types.DryRunPrefix) {
				t.Fatalf("missing dry-run outcome or result%s", dump(rows))
			}
			if got := stepMessages(notifier); !slices.Equal(got, []string{"step preview: dry run"}) {
				t.Errorf("action_taken messages = %q, want only the dry-run notice", got)
			}
		})
	}
}
