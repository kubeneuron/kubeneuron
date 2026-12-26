// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// agentPods stands in for the node's agent Pods: the test sets what a read
// returns and counts the reads.
type agentPods struct {
	mu    sync.Mutex
	pods  []corev1.Pod
	err   error
	reads int
}

func (a *agentPods) set(err error, pods ...*corev1.Pod) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.err, a.pods = err, nil
	for _, pod := range pods {
		a.pods = append(a.pods, *pod)
	}
}

func (a *agentPods) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.reads
}

// read answers for node-a only.
func (a *agentPods) read(_ context.Context, node string) ([]corev1.Pod, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reads++
	if node != "" && node != "node-a" {
		return nil, nil
	}
	return a.pods, a.err
}

// withAgentPods gives the fixture's controller the stand-in reader.
func (f *resetlessFixture) withAgentPods() *agentPods {
	pods := &agentPods{}
	f.c.nodeAgentPods = pods.read
	return pods
}

// agentRefusing is node-a's agent Pod refusing to start with code since
// since, after restarts restarts.
func agentRefusing(code, restarts int32, since time.Time) *corev1.Pod {
	return notReadySince(refusalPod("kubeneuron-agent-x", "node-a", "kubeneuron-agent", "uid-ds", restartingAfter(restarts, code)), since, time.Time{})
}

func agentReady() *corev1.Pod {
	status := running(time.Now().Add(-time.Hour), 4, 78)
	status.Ready = true
	return refusalPod("kubeneuron-agent-x", "node-a", "kubeneuron-agent", "uid-ds", status)
}

func entriesOf(entries []*types.AuditEntry, action string) []*types.AuditEntry {
	var out []*types.AuditEntry
	for _, e := range entries {
		if e.Action == action {
			out = append(out, e)
		}
	}
	return out
}

func rfc3339(at time.Time) string { return at.UTC().Format(time.RFC3339) }

const hostToolingCheck = "Check that nvidia-smi is at that place on this node. If this node's image differs from the others, " +
	"keep the agent off it with spec.agent.nodeSelector; otherwise correct spec.agent.hostTooling. " +
	"To see the agent, run kubectl -n kube-neuron describe pod kubeneuron-agent-x."

// A playbook with an agent step on a node whose agent has refused to start
// for missing nvidia-smi for the hold goes to a person before its first
// step, also where a next playbook is configured: the agent could not run
// the step, and a replacement node from the same image would not start it
// either. Nothing is cordoned or drained.
func TestAgentWithoutHostToolingGoesToAPersonBeforeTheFirstStep(t *testing.T) {
	const incidentID = "inc tool's"
	for _, next := range []string{"reboot", ""} {
		t.Run("next "+next, func(t *testing.T) {
			f := newResetlessFixture(t, map[string]*playbook.Playbook{"drain-and-reset": resetPlaybook(next), "reboot": rebootPlaybook()})
			f.readyReport(t)
			since := time.Now().Add(-hostToolingRefusalHold - time.Minute)
			f.withAgentPods().set(nil, agentRefusing(78, 6, since))
			f.open(t, incidentID, "drain-and-reset", false)

			got := f.advance(t, incidentID)
			if got.State != types.StateNeedsHuman || got.Playbook != "drain-and-reset" || got.StepIndex != 0 || got.Attempt != 0 {
				t.Fatalf("%s on %s at step %d, attempt %d; want NEEDS_HUMAN on drain-and-reset at step 0, attempt 0", got.State, got.Playbook, got.StepIndex, got.Attempt)
			}
			want := "KubeNeuron did not start playbook drain-and-reset on node node-a: the agent there does not start, because it could not find " +
				"nvidia-smi in the host tooling set in spec.agent.hostTooling, and it has not started since " + rfc3339(since) + ". " +
				"A replacement node from the same image would have the same host tooling, so KubeNeuron did not move on to the next playbook. " +
				"KubeNeuron ran no step of this playbook: the node was not cordoned or drained by this incident. " +
				"The fault that opened this incident (ecc-dbe) was not repaired, and this incident did not cordon the node, so workloads may still be scheduled on it. " +
				hostToolingCheck + " To keep new pods off the node meanwhile, run kubectl cordon node-a. " +
				`Then run kubeneuronctl resolve 'inc tool'\''s'`
			entries := trail(t, f.st, incidentID)
			f.assertHandedOver(t, entries, want, "SMIMissing since "+rfc3339(since)+", 6 restarts")
			f.assertUntouched(t, entries)
			last := entries[len(entries)-1]
			if last.Params["agent_start_refusal"] != "SMIMissing" || last.Params["restarts"] != "6" || last.Params["since"] != rfc3339(since) {
				t.Fatalf("params = %v", last.Params)
			}
		})
	}
}

// Inside the hold the playbook waits before its first step and says so once
// in the incident's trail, with the time it goes to a person; an agent that
// then starts lets the ladder go on as before.
func TestAgentWithoutHostToolingHoldsThePlaybookUntilItStarts(t *testing.T) {
	f := newResetlessFixture(t, map[string]*playbook.Playbook{"drain-and-reset": resetPlaybook("reboot"), "reboot": rebootPlaybook()})
	f.readyReport(t)
	since := time.Now().Add(-5 * time.Minute)
	pods := f.withAgentPods()
	pods.set(nil, agentRefusing(78, 4, since))
	f.open(t, "inc-wait", "drain-and-reset", false)

	before := snapshotDeferrals()
	for range 2 {
		if got := f.advance(t, "inc-wait"); got.State != types.StateEvaluating || got.StepIndex != 0 {
			t.Fatalf("%s at step %d, want EVALUATING at step 0", got.State, got.StepIndex)
		}
	}
	assertDeferred(t, before, metrics.DeferAgentNotStarted)
	entries := trail(t, f.st, "inc-wait")
	f.assertUntouched(t, entries)
	held := entriesOf(entries, agentStartHeldAction)
	want := "KubeNeuron waits for the agent on node node-a to start before it runs playbook drain-and-reset: the agent could not find nvidia-smi " +
		"in the host tooling set in spec.agent.hostTooling. If the agent has not started by " + rfc3339(since.Add(hostToolingRefusalHold)) +
		", KubeNeuron hands this incident to a person."
	if len(held) != 1 || held[0].Result != want || held[0].Params["agent_start_refusal"] != "SMIMissing" {
		t.Fatalf("hold rows = %s, want one %q", dump(held), want)
	}
	if got := f.messages(); len(got) != 0 {
		t.Fatalf("notifications = %q, want none while the playbook waits", got)
	}

	pods.set(nil, agentReady())
	if got := f.advance(t, "inc-wait"); got.State != types.StateEvaluating || got.StepIndex != 1 {
		t.Fatalf("%s at step %d, want the cordon done once the agent starts", got.State, got.StepIndex)
	}
}

// A hold that lasts past its end hands the incident to a person.
func TestAgentWithoutHostToolingHandsOverWhenTheHoldEnds(t *testing.T) {
	f := newResetlessFixture(t, map[string]*playbook.Playbook{"drain-and-reset": resetPlaybook("reboot"), "reboot": rebootPlaybook()})
	since := time.Now().Add(-5 * time.Minute)
	pods := f.withAgentPods()
	pods.set(nil, agentRefusing(78, 4, since))
	f.open(t, "inc-wait", "drain-and-reset", false)
	if got := f.advance(t, "inc-wait"); got.State != types.StateEvaluating {
		t.Fatalf("%s, want EVALUATING", got.State)
	}
	restore := hostToolingRefusalHold
	hostToolingRefusalHold = time.Minute
	t.Cleanup(func() { hostToolingRefusalHold = restore })
	if got := f.advance(t, "inc-wait"); got.State != types.StateNeedsHuman || got.Playbook != "drain-and-reset" || got.Attempt != 0 {
		t.Fatalf("%s on %s, attempt %d; want NEEDS_HUMAN on drain-and-reset", got.State, got.Playbook, got.Attempt)
	}
	f.assertUntouched(t, trail(t, f.st, "inc-wait"))
}

// lateHostToolingFixture is an incident whose ladder cordoned and drained
// node-a while its agent ran.
func lateHostToolingFixture(t *testing.T) (*resetlessFixture, *agentPods) {
	t.Helper()
	f := newResetlessFixture(t, map[string]*playbook.Playbook{"drain-and-reset": resetPlaybook("reboot"), "reboot": rebootPlaybook()})
	f.readyReport(t)
	pods := f.withAgentPods()
	pods.set(nil, agentReady())
	f.open(t, "inc-late", "drain-and-reset", false)
	for i, step := range []string{"cordon", "drain"} {
		if got := f.advance(t, "inc-late"); got.State != types.StateEvaluating || got.StepIndex != i+1 {
			t.Fatalf("after %s: %s at step %d, want EVALUATING at step %d: %s", step, got.State, got.StepIndex, i+1, dump(trail(t, f.st, "inc-late")))
		}
	}
	return f, pods
}

const lateNodeState = "Earlier steps of this incident cordoned and drained the node. It stays cordoned while this incident is open: " +
	"when you resolve the incident, KubeNeuron uncordons it unless another remediation still holds it."

// An agent that stops starting after the ladder drained the node holds the
// agent step, and after the hold the incident goes to a person, saying the
// node stays cordoned. No approval is asked for a step the agent cannot run.
func TestAgentThatStopsStartingAfterTheDrainGoesToAPerson(t *testing.T) {
	f, pods := lateHostToolingFixture(t)
	since := time.Now().Add(-2 * time.Minute)
	pods.set(nil, agentRefusing(78, 3, since))
	if got := f.advance(t, "inc-late"); got.State != types.StateEvaluating || got.StepIndex != 2 {
		t.Fatalf("%s at step %d, want the reset step held", got.State, got.StepIndex)
	}
	held := entriesOf(trail(t, f.st, "inc-late"), agentStartHeldAction)
	if len(held) != 1 || !strings.Contains(held[0].Result, "before it runs step reset of playbook drain-and-reset:") {
		t.Fatalf("hold rows = %s", dump(held))
	}

	since = time.Now().Add(-hostToolingRefusalHold)
	pods.set(nil, agentRefusing(78, 6, since))
	f.forgetMessages()
	got := f.advance(t, "inc-late")
	if got.State != types.StateNeedsHuman || got.StepIndex != 2 || got.Attempt != 0 {
		t.Fatalf("%s at step %d, attempt %d; want NEEDS_HUMAN at the reset step", got.State, got.StepIndex, got.Attempt)
	}
	want := "KubeNeuron did not run step reset of playbook drain-and-reset on node node-a: the agent there does not start, because it could not find " +
		"nvidia-smi in the host tooling set in spec.agent.hostTooling, and it has not started since " + rfc3339(since) + ". " +
		"A replacement node from the same image would have the same host tooling, so KubeNeuron did not move on to the next playbook. " +
		lateNodeState + " " + hostToolingCheck + " Then run kubeneuronctl resolve inc-late"
	entries := trail(t, f.st, "inc-late")
	f.assertHandedOver(t, entries, want, "SMIMissing since "+rfc3339(since)+", 6 restarts")
	f.assertNoSecondDisruption(t, entries)
	f.notifier.mu.Lock()
	approvals := f.notifier.approvals
	f.notifier.mu.Unlock()
	if len(approvals) != 0 {
		t.Fatalf("approval asked for %v, want none", approvals)
	}
}

// An approved agent step whose agent stopped starting after the approval
// does not start: it waits, then goes to a person.
func TestApprovedAgentStepWhoseAgentDoesNotStartGoesToAPerson(t *testing.T) {
	f, pods := lateHostToolingFixture(t)
	if got := f.advance(t, "inc-late"); got.State != types.StateAwaitingApproval || got.StepIndex != 2 {
		t.Fatalf("%s at step %d, want the reset step waiting for approval", got.State, got.StepIndex)
	}
	if err := f.c.DecideApproval(context.Background(), "inc-late", "test-approver", "cli", types.ApprovalApproved, 0, "", ""); err != nil {
		t.Fatal(err)
	}
	pods.set(nil, agentRefusing(78, 2, time.Now().Add(-time.Minute)))
	if got := f.advance(t, "inc-late"); got.State != types.StateAwaitingApproval || got.StepIndex != 2 {
		t.Fatalf("%s at step %d, want the approved step held", got.State, got.StepIndex)
	}
	since := time.Now().Add(-time.Hour)
	pods.set(nil, agentRefusing(78, 9, since))
	f.forgetMessages()
	got := f.advance(t, "inc-late")
	entries := trail(t, f.st, "inc-late")
	if got.State != types.StateNeedsHuman || got.StepIndex != 2 {
		t.Fatalf("%s at step %d, want NEEDS_HUMAN at the reset step: %s", got.State, got.StepIndex, dump(entries))
	}
	want := "KubeNeuron did not run approved step reset of playbook drain-and-reset on node node-a: the agent there does not start, because it could not find " +
		"nvidia-smi in the host tooling set in spec.agent.hostTooling, and it has not started since " + rfc3339(since) + ". " +
		"A replacement node from the same image would have the same host tooling, so KubeNeuron did not move on to the next playbook. " +
		lateNodeState + " " + hostToolingCheck + " Then run kubeneuronctl resolve inc-late"
	f.assertHandedOver(t, entries, want, "SMIMissing since "+rfc3339(since)+", 9 restarts")
	f.assertNoSecondDisruption(t, entries)
}

// Where nothing says the agent refuses for missing nvidia-smi, the ladder
// runs as before: Pods that cannot be read, none or two on the node, the
// driver (79), a dry run. The fleet-wide pause, the node's pause and a
// maintenance window hold the incident first, by their own rules.
func TestAgentStartHoldLeavesTheLadderAsItWas(t *testing.T) {
	long := time.Now().Add(-time.Hour)
	for _, tc := range []struct {
		name    string
		err     error
		pods    []*corev1.Pod
		dryRun  bool
		pause   bool
		hold    func(f *resetlessFixture)
		wantIdx int
	}{
		{name: "Pods unreadable", err: errors.New("forbidden"), pods: []*corev1.Pod{agentRefusing(78, 9, long)}, wantIdx: 1},
		{name: "no Pod", wantIdx: 1},
		{name: "two Pods", pods: []*corev1.Pod{agentRefusing(78, 9, long), agentRefusing(78, 9, long)}, wantIdx: 1},
		{name: "the driver", pods: []*corev1.Pod{agentRefusing(79, 9, long)}, wantIdx: 1},
		{name: "a dry run", pods: []*corev1.Pod{agentRefusing(78, 9, long)}, dryRun: true, wantIdx: 1},
		{name: "the fleet-wide pause", pods: []*corev1.Pod{agentRefusing(78, 9, long)}, pause: true, wantIdx: 0},
		{name: "the node's pause", pods: []*corev1.Pod{agentRefusing(78, 9, long)}, wantIdx: 0, hold: func(f *resetlessFixture) {
			f.node(t, func(n *types.Node) { n.Paused = true })
		}},
		{name: "a maintenance window", pods: []*corev1.Pod{agentRefusing(78, 9, long)}, wantIdx: 0, hold: func(f *resetlessFixture) {
			f.c.SetMaintenanceWindows([]config.MaintenanceWindow{{Name: "service", StartsAt: time.Now().Add(-time.Hour), EndsAt: time.Now().Add(time.Hour)}})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newResetlessFixture(t, map[string]*playbook.Playbook{"drain-and-reset": resetPlaybook("reboot"), "reboot": rebootPlaybook()})
			f.readyReport(t)
			f.withAgentPods().set(tc.err, tc.pods...)
			if tc.pause {
				f.c.gate.Pause()
			}
			if tc.hold != nil {
				tc.hold(f)
			}
			f.open(t, "inc-x", "drain-and-reset", tc.dryRun)
			got := f.advance(t, "inc-x")
			if got.State == types.StateNeedsHuman || got.Playbook != "drain-and-reset" || got.StepIndex != tc.wantIdx {
				t.Fatalf("%s on %s at step %d, want drain-and-reset at step %d", got.State, got.Playbook, got.StepIndex, tc.wantIdx)
			}
			if held := entriesOf(trail(t, f.st, "inc-x"), agentStartHeldAction); len(held) != 0 {
				t.Fatalf("hold rows = %s, want none", dump(held))
			}
		})
	}
}

// A playbook without an agent step is not held and reads no Pod: a node
// that is down may need its replacement whatever its agent does. One with
// an agent step reads the Pods once a pass.
func TestAgentStartHoldReadsPodsOnlyForAgentSteps(t *testing.T) {
	cordonOnly := &playbook.Playbook{Name: "cordon-only", Target: "node", Steps: []playbook.Step{
		{Name: "cordon", Action: "platform.cordon"},
		{Name: "uncordon", Action: "platform.uncordon"},
	}}
	books := map[string]*playbook.Playbook{"cordon-only": cordonOnly, "drain-and-reset": resetPlaybook(""), "reboot": rebootPlaybook()}
	f := newResetlessFixture(t, books)
	f.readyReport(t)
	pods := f.withAgentPods()
	pods.set(nil, agentRefusing(78, 9, time.Now().Add(-time.Hour)))
	f.open(t, "inc-plain", "cordon-only", false)
	if got := f.advance(t, "inc-plain"); got.State != types.StateEvaluating || got.StepIndex != 1 {
		t.Fatalf("%s at step %d, want the cordon done", got.State, got.StepIndex)
	}
	if n := pods.count(); n != 0 {
		t.Fatalf("%d Pod reads for a playbook without agent steps, want none", n)
	}

	f = newResetlessFixture(t, books)
	f.readyReport(t)
	pods = f.withAgentPods()
	pods.set(nil, agentReady())
	f.open(t, "inc-agent", "drain-and-reset", false)
	f.advance(t, "inc-agent")
	if n := pods.count(); n != 1 {
		t.Fatalf("%d Pod reads for one pass, want one", n)
	}
}

func TestPlaybookHasAgentStep(t *testing.T) {
	if !playbookHasAgentStep(resetPlaybook("")) || !playbookHasAgentStep(rebootPlaybook()) {
		t.Fatal("playbooks with agent.gpu_reset and agent.reboot have agent steps")
	}
	if playbookHasAgentStep(&playbook.Playbook{Steps: []playbook.Step{{Name: "c", Action: "platform.cordon"}, {Name: "n", Action: "notify.slack"}}}) {
		t.Fatal("cordon and notify are not agent steps")
	}
}

// A read of the agent Pods that does not finish within hostToolingRead gives
// no verdict, so a slow API server neither stalls the walk nor holds it.
func TestNodeHostToolingRefusalGivesUpOnASlowRead(t *testing.T) {
	restore := hostToolingRead
	hostToolingRead = 50 * time.Millisecond
	t.Cleanup(func() { hostToolingRead = restore })
	c := &Controller{nodeAgentPods: func(ctx context.Context, _ string) ([]corev1.Pod, error) {
		<-ctx.Done()
		return []corev1.Pod{*agentRefusing(78, 9, time.Now().Add(-time.Hour))}, ctx.Err()
	}}
	start := time.Now()
	if _, verdict := c.nodeHostToolingRefusal(context.Background(), "node-a", time.Now()); verdict != hostToolingNone {
		t.Fatalf("verdict %d after a read that timed out, want none", verdict)
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("the read took %v, want it bounded by %v", took, hostToolingRead)
	}
}

// An earlier reading cannot start the cordon, ask for approval, run
// the approved reset or hand the incident over after the agent changes.
func TestHostToolingChangesDuringAPass(t *testing.T) {
	for _, tc := range []struct {
		name           string
		late, approved bool
		first          *corev1.Pod
	}{
		{name: "before cordon", first: agentReady()},
		{name: "before approval", late: true, first: agentReady()},
		{name: "after approval", late: true, approved: true, first: agentReady()},
		{name: "before handover", first: agentRefusing(78, 6, time.Now().Add(-time.Hour))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var f *resetlessFixture
			var pods *agentPods
			const id = "inc-late"
			if tc.late {
				f, pods = lateHostToolingFixture(t)
			} else {
				f = newResetlessFixture(t, map[string]*playbook.Playbook{"drain-and-reset": resetPlaybook("")})
				f.readyReport(t)
				f.open(t, id, "drain-and-reset", false)
				pods = f.withAgentPods()
			}
			if tc.approved {
				if got := f.advance(t, id); got.State != types.StateAwaitingApproval {
					t.Fatalf("before approval: %s", got.State)
				}
				if err := f.c.DecideApproval(t.Context(), id, "test-approver", "cli", types.ApprovalApproved, 0, "", ""); err != nil {
					t.Fatal(err)
				}
			}
			before := mustIncident(t, f.st, id)
			pods.set(nil, tc.first)
			f.c.facts.begin()
			defer f.c.facts.end()
			a, reused := f.c.checkHostTooling(t.Context(), "node-a", time.Now(), f.c.facts.current())
			if reused || a.verdict == hostToolingWait {
				t.Fatalf("initial reading: %+v, reused %t", a, reused)
			}
			reads := pods.count()
			pods.set(nil, agentRefusing(78, 2, time.Now().Add(-time.Minute)))
			got := f.advance(t, id)
			if got.State != before.State || got.StepIndex != before.StepIndex || got.ApprovalEpoch != before.ApprovalEpoch || got.RemediationSlotHeld != before.RemediationSlotHeld {
				t.Fatalf("incident moved: %s", dump(trail(t, f.st, id)))
			}
			if pods.count() != reads+1 || len(entriesOf(trail(t, f.st, id), agentStartHeldAction)) != 1 {
				t.Fatal("want one fresh Pod read and a hold")
			}
			if !tc.late {
				// A withheld cordon must give back its new reservation.
				for _, node := range []string{"b", "c", "d", "e"} {
					if err := f.c.gate.Allow(types.Target{Node: node}, gateAction(&resetPlaybook("").Steps[0])); err != nil {
						t.Fatalf("reservation leaked: %v", err)
					}
				}
			}
		})
	}
}

// A failed live read gives no verdict, just as it does outside a pass.
func TestHostToolingLiveFailureBeforeCordon(t *testing.T) {
	f := newResetlessFixture(t, map[string]*playbook.Playbook{"drain-and-reset": resetPlaybook("")})
	f.readyReport(t)
	f.open(t, "inc-live", "drain-and-reset", false)
	pods := f.withAgentPods()
	pods.set(errors.New("unavailable"))
	f.c.facts.begin()
	defer f.c.facts.end()
	f.c.checkHostTooling(t.Context(), "node-a", time.Now(), f.c.facts.current())
	got := f.advance(t, "inc-live")
	if got.State != types.StateEvaluating || got.StepIndex != 1 || pods.count() != 2 {
		t.Fatalf("%s at step %d with %d reads, want cordon done after two reads", got.State, got.StepIndex, pods.count())
	}
}

// A publication that changes during the live agent read must still
// prevent the start or the request for approval.
func TestPublicationChangesDuringHostToolingRecheck(t *testing.T) {
	for _, path := range []string{"start", "park"} {
		t.Run(path, func(t *testing.T) {
			const id = "inc-late"
			var f *resetlessFixture
			if path == "park" {
				f, _ = lateHostToolingFixture(t)
			} else {
				f = newResetlessFixture(t, map[string]*playbook.Playbook{"drain-and-reset": resetPlaybook("")})
				f.readyReport(t)
				f.open(t, id, "drain-and-reset", false)
			}
			kube := fake.NewClientset()
			f.c.ConfigurePublishedConfig(kube.CoreV1().ConfigMaps("kube-neuron"), "kn")
			loadDigest(t, f.c, "enabled")
			publishDigest(t, kube, "enabled")
			f.c.nodeAgentPods = func(_ context.Context, node string) ([]corev1.Pod, error) {
				if node != "" {
					publishDigest(t, kube, "dry-run")
				}
				return []corev1.Pod{*agentReady()}, nil
			}
			f.c.facts.begin()
			defer f.c.facts.end()
			f.c.checkHostTooling(t.Context(), "node-a", time.Now(), f.c.facts.current())
			before := mustIncident(t, f.st, id)
			got := f.advance(t, id)
			if got.State != before.State || got.StepIndex != before.StepIndex || got.ApprovalEpoch != before.ApprovalEpoch || got.RemediationSlotHeld != before.RemediationSlotHeld {
				t.Fatalf("incident moved: %s", dump(trail(t, f.st, id)))
			}
			if reason := parkReason(t, f.st, id); !strings.Contains(reason, "has not yet loaded the published configuration") {
				t.Fatalf("want publication hold, got %q", reason)
			}
		})
	}
}
