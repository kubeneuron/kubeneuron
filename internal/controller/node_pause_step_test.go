// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/actuator"
	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/internal/operations"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// startStep runs the incident's step on c until its action is queued; the
// step goes on until ctx ends.
func (f *resumeFixture) startStep(ctx context.Context, c *Controller) string {
	f.t.Helper()
	c.reconcile(ctx)
	f.wait(func(i *types.Incident) bool { return i.State == types.StateAwaitingApproval })
	if err := c.DecideApproval(ctx, "inc-rig", "alice", "cli", types.ApprovalApproved, 0, "", ""); err != nil {
		f.t.Fatal(err)
	}
	c.reconcile(ctx)
	inc := f.wait(func(i *types.Incident) bool { return i.State == types.StateExecuting })
	f.queued(inc)
	return actionID(inc)
}

func (f *resumeFixture) setNodePause(c *Controller, paused bool) {
	f.t.Helper()
	var configs []config.NodeConfig
	if paused {
		configs = []config.NodeConfig{{NodeName: "n1", Paused: true}}
	}
	if err := c.ApplyNodeConfigs(context.Background(), configs); err != nil {
		f.t.Fatal(err)
	}
}

// A node paused while its step's action waits in the queue ends the step
// before any agent takes the action: the action is withdrawn, the incident
// waits in EVALUATING, and once the pause is lifted the step asks for its
// approval again and the agent is given the action then.
func TestANodePausedMidStepWithdrawsTheActionNoAgentTook(t *testing.T) {
	onEachStore(t, diagBook, recoverymode.Approval, func(t *testing.T, f *resumeFixture) {
		c, _ := f.controller()
		ctx, stop := context.WithCancel(context.Background())
		defer func() { stop(); f.dead(c) }()
		logs := &jsonLog{}
		c.log = logs.logger()
		id := f.startStep(ctx, c)

		f.setNodePause(c, true)
		f.wait(func(i *types.Incident) bool { return i.State == types.StateEvaluating })
		f.dead(c)
		if a := f.action(id); !a.Cancelled || a.Attempts != 0 {
			t.Fatalf("action = %+v, want withdrawn untaken", a)
		}
		logs.requireStepCause(t, "inc-rig", "diag", errNodePaused.Error())
		held := f.entries("diag")
		if last := held[len(held)-1]; last.ToState != types.StateEvaluating || last.Result != errNodePaused.Error() {
			t.Fatalf("last step entry = %+v, want the pause hold", last)
		}
		for _, e := range held {
			if strings.HasPrefix(e.Result, "step-outcome:") {
				t.Fatalf("the step no agent took recorded an outcome: %+v", e)
			}
		}
		if w := f.entries("withdraw-action"); len(w) != 1 || !strings.Contains(w[0].Result, "withdrawn before any agent took it") {
			t.Fatalf("withdraw entries = %+v", w)
		}
		if len(f.entries("quarantine")) != 0 || len(f.entries("escalate")) != 0 {
			t.Fatal("a step the pause held was counted as failed")
		}
		if q := claim(t, c, "boot-1"); q != nil {
			t.Fatalf("an agent was given %s on the paused node", q.Action.ID)
		}
		c.reconcile(ctx)
		if s := f.get().State; s != types.StateEvaluating {
			t.Fatalf("state under the pause = %s, want EVALUATING", s)
		}

		f.setNodePause(c, false)
		c.reconcile(ctx)
		f.wait(func(i *types.Incident) bool { return i.State == types.StateAwaitingApproval })
		if err := c.DecideApproval(ctx, "inc-rig", "alice", "cli", types.ApprovalApproved, 0, "", ""); err != nil {
			t.Fatal(err)
		}
		c.reconcile(ctx)
		// The withdrawn row is there from the first run: wait until the step
		// queues it again.
		f.wait(func(i *types.Incident) bool { return i.State == types.StateExecuting && !f.action(id).Cancelled })
		q := claim(t, c, "boot-1")
		if q == nil || q.Action.ID != id {
			t.Fatalf("claim after the pause was lifted = %+v, want %s", q, id)
		}
		answer(t, c, "boot-1", q, true)
		f.wait(func(i *types.Incident) bool { return i.State == types.StateVerifying })
		if len(f.entries("approval-approved")) != 2 {
			t.Fatalf("approval entries = %d, want a second round after the pause", len(f.entries("approval-approved")))
		}
	})
}

// An action an agent holds under an unexpired lease is waited for though the
// node was paused: withdrawing it would not stop the agent, and its result
// ends the step.
func TestANodePausedMidStepWaitsForATakenAction(t *testing.T) {
	onEachStore(t, diagBook, recoverymode.Approval, func(t *testing.T, f *resumeFixture) {
		c, _ := f.controller()
		ctx, stop := context.WithCancel(context.Background())
		defer func() { stop(); f.dead(c) }()
		f.startStep(ctx, c)
		taken := claim(t, c, "boot-1")
		if taken == nil {
			t.Fatal("the agent was not given the action")
		}

		f.setNodePause(c, true)
		// Three polls of the step's wait.
		time.Sleep(1600 * time.Millisecond)
		if s := f.get().State; s != types.StateExecuting {
			t.Fatalf("state = %s, want the step still waiting", s)
		}
		answer(t, c, "boot-1", taken, true)
		f.wait(func(i *types.Incident) bool { return i.State == types.StateVerifying })
		if len(f.entries("withdraw-action")) != 0 || len(f.entries("late-result")) != 0 {
			t.Fatal("the taken action was withdrawn or its result recorded as late")
		}
	})
}

// approvalsAsked is how many approvals n was asked for.
func approvalsAsked(n *recordingNotifier) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.approvals)
}

// failedAtThePause checks that the step failed once, with the sentence of a
// lease that ended on a paused node, after the unknown outcome of its action,
// and was not walked back.
func (f *resumeFixture) failedAtThePause(step, wire string) {
	f.t.Helper()
	f.failedOnce(step, wire, errNodePausedLeaseEnded)
}

// failedOnce checks that the step failed once, with why's sentence, after
// the unknown outcome of its action, and was not walked back; and that its
// action was withdrawn as one whose lease ended.
func (f *resumeFixture) failedOnce(step, wire string, why error) {
	f.t.Helper()
	var failed []*types.AuditEntry
	unknown := false
	for _, e := range f.entries(step) {
		if e.ToState == types.StateEvaluating && e.FromState == types.StateExecuting {
			f.t.Fatalf("the step was walked back: %+v", e)
		}
		if strings.HasPrefix(e.Result, types.FailedStepPrefix) {
			failed = append(failed, e)
		}
		unknown = unknown || e.Result == auditStepOutcomeResult(wire, false, false)
	}
	if len(failed) != 1 || failed[0].Result != types.FailedStepPrefix+why.Error() || !unknown {
		f.t.Fatalf("failed entries = %+v, unknown outcome %v; want one failure with the lease sentence", failed, unknown)
	}
	if w := f.entries("withdraw-action"); len(w) != 1 || !strings.Contains(w[0].Result, "the agent that took it did not answer before its lease ended") {
		f.t.Fatalf("withdraw entries = %+v", w)
	}
}

// An action whose agent did not answer before its lease ended on a paused
// node may have run: the step fails there, once, and its action is not given
// out again. With no playbook to escalate to, the incident goes to a person,
// and lifting the pause asks for no approval.
func TestANodePausedMidStepFailsATakenStepWhoseLeaseEnded(t *testing.T) {
	onEachStore(t, diagBook, recoverymode.Approval, func(t *testing.T, f *resumeFixture) {
		c, n := f.controller()
		ctx, stop := context.WithCancel(context.Background())
		defer func() { stop(); f.dead(c) }()
		id := f.startStep(ctx, c)
		if claim(t, c, "boot-1") == nil {
			t.Fatal("the agent was not given the action")
		}
		asked := approvalsAsked(n)

		f.setNodePause(c, true)
		f.endLease(id)
		f.wait(func(i *types.Incident) bool { return i.State == types.StateNeedsHuman })
		f.dead(c)
		if a := f.action(id); !a.Cancelled || a.Attempts != 1 {
			t.Fatalf("action = %+v, want withdrawn after one hand-out", a)
		}
		f.failedAtThePause("diag", "agent.run_diag")
		if len(f.entries("quarantine")) != 1 {
			t.Fatalf("quarantine entries = %d, want 1", len(f.entries("quarantine")))
		}
		if q := claim(t, c, "boot-2"); q != nil {
			t.Fatalf("boot-2 was given %s on the paused node", q.Action.ID)
		}

		f.setNodePause(c, false)
		c.reconcile(ctx)
		c.reconcile(ctx)
		f.dead(c)
		if s := f.get().State; s != types.StateNeedsHuman {
			t.Fatalf("state after the pause was lifted = %s, want NEEDS_HUMAN", s)
		}
		if got := approvalsAsked(n); got != asked {
			t.Fatalf("approvals asked = %d, want %d", got, asked)
		}
		if q := claim(t, c, "boot-2"); q != nil {
			t.Fatalf("the agent was given %s after the pause was lifted", q.Action.ID)
		}
	})
}

// A failed step escalates on a paused node as anywhere, and the next
// playbook's step waits for the pause to be lifted before it asks for
// approval; then it runs with an action of its own.
func TestALeaseEndedStepOnAPausedNodeEscalatesAndTheNextStepWaits(t *testing.T) {
	book := &playbook.Playbook{Name: "rig", Target: "node", Steps: diagBook.Steps, OnFailure: playbook.OnFailure{EscalateTo: "rig-next"}}
	onEachStore(t, book, recoverymode.Approval, func(t *testing.T, f *resumeFixture) {
		f.next = []*playbook.Playbook{{Name: "rig-next", Target: "node", Steps: []playbook.Step{
			{Name: "diag-next", Action: "agent.run_diag"},
		}}}
		c, n := f.controller()
		ctx, stop := context.WithCancel(context.Background())
		defer func() { stop(); f.dead(c) }()
		id := f.startStep(ctx, c)
		if claim(t, c, "boot-1") == nil {
			t.Fatal("the agent was not given the action")
		}
		asked := approvalsAsked(n)

		f.setNodePause(c, true)
		f.endLease(id)
		f.wait(func(i *types.Incident) bool { return i.Playbook == "rig-next" && i.State == types.StateEvaluating })
		f.dead(c)
		f.failedAtThePause("diag", "agent.run_diag")
		c.reconcile(ctx)
		c.reconcile(ctx)
		f.dead(c)
		if s := f.get().State; s != types.StateEvaluating {
			t.Fatalf("state under the pause = %s, want EVALUATING", s)
		}
		if got := approvalsAsked(n); got != asked {
			t.Fatalf("approvals asked under the pause = %d, want %d", got, asked)
		}
		if q := claim(t, c, "boot-2"); q != nil {
			t.Fatalf("boot-2 was given %s on the paused node", q.Action.ID)
		}

		f.setNodePause(c, false)
		c.reconcile(ctx)
		f.wait(func(i *types.Incident) bool { return i.State == types.StateAwaitingApproval })
		if err := c.DecideApproval(ctx, "inc-rig", "alice", "cli", types.ApprovalApproved, 0, "", ""); err != nil {
			t.Fatal(err)
		}
		c.reconcile(ctx)
		f.queued(f.wait(func(i *types.Incident) bool { return i.State == types.StateExecuting }))
		q := claim(t, c, "boot-2")
		if q == nil || q.Action.ID == id {
			t.Fatalf("claim after the pause was lifted = %+v, want the next step's action", q)
		}
		answer(t, c, "boot-2", q, true)
		f.wait(func(i *types.Incident) bool { return i.State == types.StateVerifying })
		if again := claim(t, c, "boot-2"); again != nil {
			t.Fatalf("the agent was given %s again", again.Action.ID)
		}
		if got := approvalsAsked(n); got != asked+1 {
			t.Fatalf("approvals asked = %d, want one for the next step", got-asked)
		}
	})
}

// A device action whose agent did not answer before its lease ended on a
// paused node goes to a person as any device action whose outcome is
// unknown, and the incident does not escalate to a bigger step.
func TestALeaseEndedDeviceStepOnAPausedNodeGoesToAPerson(t *testing.T) {
	book := &playbook.Playbook{Name: "rig", Target: "node", Steps: []playbook.Step{
		{Name: "reboot", Action: "agent.reboot"},
	}, OnFailure: playbook.OnFailure{EscalateTo: "rig-next"}}
	onEachStore(t, book, recoverymode.Approval, func(t *testing.T, f *resumeFixture) {
		f.next = []*playbook.Playbook{{Name: "rig-next", Target: "node", Steps: diagBook.Steps}}
		c, _ := f.controller()
		ctx, stop := context.WithCancel(context.Background())
		defer func() { stop(); f.dead(c) }()
		id := f.startStep(ctx, c)
		if claim(t, c, "boot-1") == nil {
			t.Fatal("the agent was not given the action")
		}

		f.setNodePause(c, true)
		f.endLease(id)
		inc := f.wait(func(i *types.Incident) bool { return i.State == types.StateNeedsHuman })
		f.dead(c)
		if inc.Playbook != "rig" || len(f.entries("escalate")) != 0 {
			t.Fatalf("playbook %s, escalate entries %d; want no escalation", inc.Playbook, len(f.entries("escalate")))
		}
		f.failedAtThePause("reboot", "agent.reboot")
		q := f.entries("quarantine")
		if len(q) != 1 || !strings.Contains(q[0].Result, "cannot confirm whether the reboot ran") {
			t.Fatalf("quarantine entries = %+v, want the unknown-outcome hand-over", q)
		}
	})
}

// As any reboot whose outcome is unknown, one whose lease ended on a paused
// node escalates where the next playbook has no step the node's agent runs;
// that playbook's step waits for the pause.
func TestALeaseEndedRebootOnAPausedNodeEscalatesToAPlaybookItsAgentDoesNotRun(t *testing.T) {
	book := &playbook.Playbook{Name: "rig", Target: "node", Steps: []playbook.Step{
		{Name: "reboot", Action: "agent.reboot"},
	}, OnFailure: playbook.OnFailure{EscalateTo: "rig-next"}}
	onEachStore(t, book, recoverymode.Approval, func(t *testing.T, f *resumeFixture) {
		f.next = []*playbook.Playbook{{Name: "rig-next", Target: "node", Steps: []playbook.Step{
			{Name: "cordon", Action: "platform.cordon"},
		}}}
		c, n := f.controller()
		ctx, stop := context.WithCancel(context.Background())
		defer func() { stop(); f.dead(c) }()
		id := f.startStep(ctx, c)
		if claim(t, c, "boot-1") == nil {
			t.Fatal("the agent was not given the action")
		}
		asked := approvalsAsked(n)

		f.setNodePause(c, true)
		f.endLease(id)
		f.wait(func(i *types.Incident) bool { return i.Playbook == "rig-next" && i.State == types.StateEvaluating })
		f.dead(c)
		f.failedAtThePause("reboot", "agent.reboot")
		if len(f.entries("escalate")) != 1 || len(f.entries("quarantine")) != 0 {
			t.Fatalf("escalate entries %d, quarantine entries %d; want one escalation", len(f.entries("escalate")), len(f.entries("quarantine")))
		}
		c.reconcile(ctx)
		f.dead(c)
		if s := f.get().State; s != types.StateEvaluating || approvalsAsked(n) != asked {
			t.Fatalf("state under the pause = %s, approvals asked %d; want EVALUATING and none", s, approvalsAsked(n)-asked)
		}
	})
}

// At the attempt limit, such a reboot goes to a person, as the outcome of the
// reboot is unknown, and not on the escalation cap.
func TestALeaseEndedRebootOnAPausedNodeAtTheAttemptLimitGoesToAPerson(t *testing.T) {
	book := &playbook.Playbook{Name: "rig", Target: "node", Steps: []playbook.Step{
		{Name: "reboot", Action: "agent.reboot"},
	}, OnFailure: playbook.OnFailure{EscalateTo: "rig-next"}}
	onEachStore(t, book, recoverymode.Approval, func(t *testing.T, f *resumeFixture) {
		f.next = []*playbook.Playbook{{Name: "rig-next", Target: "node", Steps: []playbook.Step{
			{Name: "cordon", Action: "platform.cordon"},
		}}}
		inc := f.get()
		inc.Attempt = maxEscalationAttempts
		if err := f.st.UpdateIncident(context.Background(), inc); err != nil {
			t.Fatal(err)
		}
		c, _ := f.controller()
		ctx, stop := context.WithCancel(context.Background())
		defer func() { stop(); f.dead(c) }()
		id := f.startStep(ctx, c)
		if claim(t, c, "boot-1") == nil {
			t.Fatal("the agent was not given the action")
		}

		f.setNodePause(c, true)
		f.endLease(id)
		inc = f.wait(func(i *types.Incident) bool { return i.State == types.StateNeedsHuman })
		f.dead(c)
		if inc.Playbook != "rig" || len(f.entries("escalate")) != 0 {
			t.Fatalf("playbook %s, escalate entries %d; want no escalation", inc.Playbook, len(f.entries("escalate")))
		}
		f.failedAtThePause("reboot", "agent.reboot")
		q := f.entries("quarantine")
		if len(q) != 1 || !strings.Contains(q[0].Result, "cannot confirm whether the reboot ran") {
			t.Fatalf("quarantine entries = %+v, want the unknown-outcome hand-over", q)
		}
	})
}

type pauseWriteStore struct {
	store.Store
	applyErr   error
	getNodeErr error
}

func (s *pauseWriteStore) ApplyNodeConfigPauses(ctx context.Context, nodes []string) error {
	if s.applyErr != nil {
		return s.applyErr
	}
	return s.Store.ApplyNodeConfigPauses(ctx, nodes)
}

func (s *pauseWriteStore) GetNode(ctx context.Context, name string) (*types.Node, error) {
	if s.getNodeErr != nil {
		return nil, s.getNodeErr
	}
	return s.Store.GetNode(ctx, name)
}

// The wait of a step reads the pause set the controller last wrote; before
// the first write it reads the store, and a pause it cannot read holds. A
// pause set the store did not take holds its new pauses at once and keeps
// the old ones.
func TestNodePauseHoldsReadsTheWrittenPauseSet(t *testing.T) {
	onEachStore(t, diagBook, recoverymode.Approval, func(t *testing.T, f *resumeFixture) {
		ctx := context.Background()
		st := &pauseWriteStore{Store: f.st}
		c := &Controller{store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
		if c.nodePauseHolds(ctx, "n1") || c.nodePauseHolds(ctx, "unknown") {
			t.Fatal("an unpaused or unknown node holds before the first write")
		}
		st.getNodeErr = errors.New("store down")
		if !c.nodePauseHolds(ctx, "n1") {
			t.Fatal("an unreadable pause did not hold before the first write")
		}

		st.getNodeErr = nil
		if err := c.ApplyNodeConfigs(ctx, []config.NodeConfig{{NodeName: "n1", Paused: true}}); err != nil {
			t.Fatal(err)
		}
		st.getNodeErr = errors.New("store down")
		if !c.nodePauseHolds(ctx, "n1") || c.nodePauseHolds(ctx, "n2") {
			t.Fatal("the written pause set was not read")
		}

		st.applyErr = errors.New("store down")
		if err := c.ApplyNodeConfigs(ctx, []config.NodeConfig{{NodeName: "n2", Paused: true}}); err == nil {
			t.Fatal("a failed write was not reported")
		}
		if !c.nodePauseHolds(ctx, "n1") || !c.nodePauseHolds(ctx, "n2") {
			t.Fatal("a failed write lifted a pause or did not hold a new one")
		}
	})
}

// heldActuator ends an action as agentrpc does when the hold it was given
// holds the node.
type heldActuator struct{ ran []types.ActionType }

func (a *heldActuator) Name() string { return "held-test" }

func (a *heldActuator) Capabilities() []types.ActionType {
	return []types.ActionType{types.ActionRunDiag, types.ActionQuiesceAcceleratorHost, types.ActionRestoreAcceleratorHost}
}

func (a *heldActuator) Healthy(context.Context, types.Node) error { return nil }

func (a *heldActuator) Execute(ctx context.Context, node types.Node, act types.Action) (*types.ActionResult, error) {
	if hold := actuator.HoldFrom(ctx); hold != nil && hold(node.Name) {
		return nil, actuator.ErrHeld
	}
	a.ran = append(a.ran, act.Type)
	return &types.ActionResult{OK: true}, nil
}

// A step's agent action on a paused node is held and ends the step as held,
// except restore_accelerator_host, which brings back the vendor stack a
// quiesce stopped.
func TestAPausedNodeHoldsEveryAgentActionButTheRestore(t *testing.T) {
	act := &heldActuator{}
	c, _ := stackTestControllerWithActuator(t, &stackPlatform{}, act)
	ctx := context.Background()
	if err := c.ApplyNodeConfigs(ctx, []config.NodeConfig{{NodeName: "node-a", Paused: true}}); err != nil {
		t.Fatal(err)
	}
	inc := resetIncident()
	inc.Target.GPUUUID = ""
	for _, op := range []types.ActionType{types.ActionRunDiag, types.ActionQuiesceAcceleratorHost} {
		if _, err := c.executeAgentStep(ctx, inc, string(op), &playbook.Step{Name: "step"}); !errors.Is(err, errNodePaused) {
			t.Fatalf("%s on the paused node = %v, want the pause hold", op, err)
		}
	}
	if _, err := c.executeAgentStep(ctx, inc, string(types.ActionRestoreAcceleratorHost), &playbook.Step{Name: "restore"}); err != nil {
		t.Fatalf("restore on the paused node = %v", err)
	}
	if len(act.ran) != 1 || act.ran[0] != types.ActionRestoreAcceleratorHost {
		t.Fatalf("ran = %v, want only the restore", act.ran)
	}
}

// A Quick or Extended health check on a paused node is blocked with
// HealthCheckNodePaused and an explanation that names the node; a Passive
// check still runs, another node is not held, and a pause of all automation
// is named first.
func TestAHealthCheckOnAPausedNodeIsBlocked(t *testing.T) {
	c, st := newIngestTestController(t)
	ctx := t.Context()
	limits := safety.Limits{MaxConcurrentRemediations: 2, MaxConcurrentReboots: 1}
	if err := c.InstallRuntimeConfig(RuntimeConfig{SafetyLimits: &limits}); err != nil {
		t.Fatal(err)
	}
	for _, node := range []string{"node-a", "node-b"} {
		if err := st.UpsertNode(ctx, &types.Node{Name: node, UID: node + "-uid", AgentLastSeen: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.ApplyNodeConfigs(ctx, []config.NodeConfig{{NodeName: "node-a", Paused: true}}); err != nil {
		t.Fatal(err)
	}
	stop := func(node string) (decision.ReasonCode, decision.Result) {
		t.Helper()
		s, err := c.BuildDecisionSnapshot(ctx, node, decision.Request{Class: decision.ActionDiagnostic})
		if err != nil {
			t.Fatal(err)
		}
		return s.HealthCheckStopReason, decision.Evaluate(s)
	}
	reason, d := stop("node-a")
	if reason != decision.HealthCheckNodePaused || d.State != decision.StateBlocked || d.ReasonCodes[0] != decision.HealthCheckNodePaused ||
		!strings.Contains(d.Explanation, "on node node-a while a GPUNodeConfig pauses it") {
		t.Fatalf("paused node: stop %q, decision %+v", reason, d)
	}
	if reason, _ := stop("node-b"); reason != "" {
		t.Fatalf("unpaused node: stop %q", reason)
	}

	for _, profile := range []operations.HealthCheckProfile{operations.HealthCheckPassive, operations.HealthCheckQuick, operations.HealthCheckExtended} {
		run, _, err := c.Operations().CreateHealthCheck(ctx, "alice", operations.HealthCheckRequest{
			Node: "node-a", Profile: profile, Reason: "check", IdempotencyKey: "node-a/" + string(profile),
		})
		if err != nil {
			t.Fatal(err)
		}
		if profile == operations.HealthCheckPassive {
			if run.State != "completed" {
				t.Fatalf("passive check on the paused node = %s, want completed", run.State)
			}
			continue
		}
		if run.State != "blocked" || run.ActionID != "" || run.Decision.ReasonCodes[0] != decision.HealthCheckNodePaused {
			t.Fatalf("%s check on the paused node = %s action %q %v, want blocked by the node pause", profile, run.State, run.ActionID, run.Decision.ReasonCodes)
		}
	}

	c.gate.Pause()
	if reason, _ := stop("node-a"); reason != decision.HealthCheckPaused {
		t.Fatalf("paused automation on a paused node: stop %q, want %s", reason, decision.HealthCheckPaused)
	}
}
