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

	"github.com/kubeneuron/kubeneuron/internal/approval"
	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// resetlessPlatform is node-a with one whole GPU. It records the cordons the
// controller asks for beside the drains basePlatform records.
type resetlessPlatform struct {
	*topoObservingPlatform
}

func (p *resetlessPlatform) CordonForOwner(ctx context.Context, node, owner, _ string) error {
	p.record(ctx, "cordon "+node+" for "+owner)
	return nil
}

func (p *resetlessPlatform) count(prefix string) int {
	n := 0
	for _, call := range p.Calls() {
		if strings.HasPrefix(call, prefix) {
			n++
		}
	}
	return n
}

type resetlessFixture struct {
	c        *Controller
	st       *sqlite.Store
	notifier *recordingNotifier
	platform *resetlessPlatform
	profile  config.AcceleratorRuntimeProfile
}

// newResetlessFixture is a controller for node-a, whose profile allows a
// reset of GPU-a and whose agent is heard from now. Each test stores the
// node's report itself.
func newResetlessFixture(t *testing.T, books map[string]*playbook.Playbook) *resetlessFixture {
	t.Helper()
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	engine, err := playbook.NewEngine(books, nil)
	if err != nil {
		t.Fatal(err)
	}
	f := &resetlessFixture{
		st: st, notifier: &recordingNotifier{}, profile: testNVIDIAResetProfile(),
		platform: &resetlessPlatform{topoObservingPlatform: wholeDeviceTopologyPlatform()},
	}
	f.c = New(st, st, engine, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 4, MaxConcurrentReboots: 1}),
		nil, f.platform, nil, f.notifier, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := f.c.SetAcceleratorRuntimeProfiles([]config.AcceleratorRuntimeProfile{f.profile}); err != nil {
		t.Fatal(err)
	}
	f.node(t, func(*types.Node) {})
	return f
}

func (f *resetlessFixture) node(t *testing.T, change func(*types.Node)) {
	t.Helper()
	node := &types.Node{
		Name: "node-a", UID: "node-uid-a", AgentLastSeen: time.Now(),
		Labels: map[string]string{"accelerator": "nvidia-h100"},
	}
	change(node)
	if err := f.st.UpsertNode(context.Background(), node); err != nil {
		t.Fatal(err)
	}
}

// report stores the node's report, observed at observedAt, that its GPU
// cannot be reset.
func (f *resetlessFixture) report(t *testing.T, observedAt time.Time, change func(*types.AgentAcceleratorReport)) {
	t.Helper()
	report := resetlessReport(observedAt.UTC(), observedAt)
	report.ProfileDigest = f.profile.ProfileDigest
	change(report)
	if err := f.st.UpsertAcceleratorReport(context.Background(), report); err != nil {
		t.Fatal(err)
	}
}

func (f *resetlessFixture) open(t *testing.T, id, book string, dryRun bool) *types.Incident {
	t.Helper()
	now := time.Now()
	inc := &types.Incident{
		ID: id, Target: types.Target{Node: "node-a", GPUUUID: "GPU-a"}, Class: types.ClassECCDBE,
		Vendor: types.AcceleratorVendorNVIDIA, State: types.StateEvaluating, Playbook: book, DryRun: dryRun,
		OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
	}
	if err := f.st.CreateIncident(context.Background(), inc); err != nil {
		t.Fatal(err)
	}
	return inc
}

// advance runs one pass for the incident and waits for a step it started.
func (f *resetlessFixture) advance(t *testing.T, id string) *types.Incident {
	t.Helper()
	if err := f.c.advance(context.Background(), mustIncident(t, f.st, id)); err != nil {
		t.Fatal(err)
	}
	waitStepDone(t, f.c, id)
	return mustIncident(t, f.st, id)
}

func (f *resetlessFixture) messages() []string {
	f.notifier.mu.Lock()
	defer f.notifier.mu.Unlock()
	out := make([]string, 0, len(f.notifier.events))
	for _, ev := range f.notifier.events {
		out = append(out, string(ev.Kind)+": "+ev.Message)
	}
	return out
}

func noReset(_ *types.AgentAcceleratorReport) {}

// stepStarted reports whether a step of that name started for the incident.
func stepStarted(entries []*types.AuditEntry, step string) bool {
	for _, e := range entries {
		if e.Action == step && e.ToState == types.StateExecuting {
			return true
		}
	}
	return false
}

func resetPlaybook(next string) *playbook.Playbook {
	return &playbook.Playbook{Name: "drain-and-reset", Target: "gpu", Steps: []playbook.Step{
		{Name: "cordon", Action: "platform.cordon"},
		{Name: "drain", Action: "platform.drain"},
		{Name: "reset", Action: "agent.gpu_reset"},
		{Name: "verify", Action: "verify.gpu_health"},
		{Name: "uncordon", Action: "platform.uncordon"},
	}, OnFailure: playbook.OnFailure{EscalateTo: next}}
}

func rebootPlaybook() *playbook.Playbook {
	return &playbook.Playbook{Name: "reboot", Target: "node", Steps: []playbook.Step{
		{Name: "cordon", Action: "platform.cordon"},
		{Name: "reboot", Action: "agent.reboot", Approval: "required"},
	}}
}

// On a node whose fresh report says its GPU cannot be reset, the shipped
// ladder moves past both playbooks with a GPU reset before their first step:
// nothing cordons, drains or idle-checks the node for a reset that cannot
// succeed, and the channels get the short reason.
func TestResetlessNodeMovesTheLadderOnBeforeTheFirstStep(t *testing.T) {
	books, err := playbook.LoadDir("../../configs/playbooks")
	if err != nil {
		t.Fatal(err)
	}
	f := newResetlessFixture(t, books)
	f.report(t, time.Now(), noReset)
	f.open(t, "inc-chain", "gpu-reset", false)

	for _, want := range []struct {
		from, to string
		attempt  int
	}{{"gpu-reset", "drain-and-reset", 1}, {"drain-and-reset", "reboot", 2}} {
		got := f.advance(t, "inc-chain")
		if got.State != types.StateEvaluating || got.Playbook != want.to || got.Attempt != want.attempt || got.StepIndex != 0 {
			t.Fatalf("after %s: %s on %s, attempt %d, step %d; want EVALUATING on %s, attempt %d, step 0",
				want.from, got.State, got.Playbook, got.Attempt, got.StepIndex, want.to, want.attempt)
		}
		entries := trail(t, f.st, "inc-chain")
		audit := "playbook " + want.from + " resets a GPU, which cannot succeed on node node-a; escalating " + want.from + " -> " + want.to
		if !auditHas(entries, "escalate", audit) || !auditHasParam(entries, "escalate", types.AuditDetailParam,
			"playbook "+want.from+" resets a GPU, which cannot succeed on node node-a: "+noPCIResetReason) {
			t.Fatalf("no escalate entry %q in %s", audit, dump(entries))
		}
	}
	entries := trail(t, f.st, "inc-chain")
	for _, step := range []string{"idle-check", "reset", "cordon", "drain"} {
		if stepStarted(entries, step) {
			t.Fatalf("step %s started on a node whose GPU cannot be reset: %s", step, dump(entries))
		}
	}
	if n := f.platform.count("cordon "); n != 0 {
		t.Fatalf("%d cordons, want none", n)
	}
	want := []string{
		"action_taken: escalated to playbook drain-and-reset: playbook gpu-reset resets a GPU, which cannot succeed on node node-a. Details: kubeneuronctl incidents show inc-chain --details",
		"action_taken: escalated to playbook reboot: playbook drain-and-reset resets a GPU, which cannot succeed on node node-a. Details: kubeneuronctl incidents show inc-chain --details",
	}
	if got := f.messages(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("notifications:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// The reset decision accepts any nonempty detail after the GPU index. Only
// the known PCI probe messages may be quoted in the audit or handover.
func TestResetlessReportKeepsOnlyProbeGuidance(t *testing.T) {
	const full = noPCIResetReason + "; without it the agent cannot reset this GPU and does not declare the reset capability"
	const methods = types.ReasonPrefixResetUnavailable + "GPU 12 cannot be reset: the kernel lists no usable reset method for PCI device 0000:ab:02.0"

	for _, tc := range []struct{ name, reason, want string }{
		{"no reset", full, full},
		{"no usable method", methods, methods},
		{"foreign suffix", full + " private-driver-text", types.ReasonPrefixResetUnavailable + "GPU 0 cannot be reset"},
		{"foreign address", strings.ReplaceAll(methods, "0000:ab:02.0", "private-driver-text"), types.ReasonPrefixResetUnavailable + "GPU 12 cannot be reset"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newResetlessFixture(t, map[string]*playbook.Playbook{"drain-and-reset": resetPlaybook("")})
			logs := &jsonLog{}
			f.c.log = logs.logger()
			f.report(t, time.Now(), func(r *types.AgentAcceleratorReport) {
				r.ReadinessReasons = []string{tc.reason}
			})
			f.open(t, "inc-probe", "drain-and-reset", false)
			if got := f.advance(t, "inc-probe"); got.State != types.StateNeedsHuman {
				t.Fatalf("state %s, want NEEDS_HUMAN", got.State)
			}
			if tc.reason != tc.want {
				logs.requireStepCause(t, "inc-probe", "reset", "private-driver-text")
			}
			entries := trail(t, f.st, "inc-probe")
			last := entries[len(entries)-1]
			if !strings.Contains(last.Result, "The agent reports: "+tc.want+".") ||
				last.Params["cause"] != "playbook drain-and-reset resets a GPU, which cannot succeed on node node-a: "+tc.want {
				t.Fatalf("unexpected handover %q, cause %q", last.Result, last.Params["cause"])
			}
			if strings.Contains(dump(entries)+strings.Join(f.messages(), ""), "private-driver-text") {
				t.Fatal("agent detail in audit or notification")
			}
		})
	}
}

// With no next playbook the incident goes to a person before the first step,
// with the node not cordoned, and the handover says so and how to cordon it.
func TestResetlessNodeWithNoNextPlaybookGoesToAPersonUncordoned(t *testing.T) {
	f := newResetlessFixture(t, map[string]*playbook.Playbook{"drain-and-reset": resetPlaybook("")})
	f.report(t, time.Now(), noReset)
	f.open(t, "inc-alone", "drain-and-reset", false)

	got := f.advance(t, "inc-alone")
	if got.State != types.StateNeedsHuman || got.StepIndex != 0 || got.Attempt != 0 {
		t.Fatalf("%s at step %d, attempt %d; want NEEDS_HUMAN at step 0, attempt 0", got.State, got.StepIndex, got.Attempt)
	}
	want := "KubeNeuron did not start playbook drain-and-reset on node node-a: a GPU reset is not possible on this node. " +
		"The agent reports: " + noPCIResetReason + ". No next playbook is configured after drain-and-reset. " +
		"No step of this incident changed the node, and it did not cordon the node: new pods may still start on it. " +
		"Bind a playbook with a reboot or a replacement as the next playbook after drain-and-reset, or repair the node by hand. " +
		"To keep new pods off the node meanwhile, run kubectl cordon node-a. After you handle the node, run kubeneuronctl resolve inc-alone"
	entries := trail(t, f.st, "inc-alone")
	last := entries[len(entries)-1]
	if last.Action != "quarantine" || last.Result != want {
		t.Fatalf("last audit = %s %q, want quarantine %q", last.Action, last.Result, want)
	}
	if cause := "playbook drain-and-reset resets a GPU, which cannot succeed on node node-a: " + noPCIResetReason; last.Params["cause"] != cause {
		t.Fatalf("cause = %q, want %q", last.Params["cause"], cause)
	}
	if got := f.messages(); len(got) != 1 || got[0] != "needs_human: "+want {
		t.Fatalf("notifications = %q, want the handover once", got)
	}
	if n := f.platform.count("cordon "); n != 0 || stepStarted(entries, "cordon") {
		t.Fatalf("%d cordons, want none: %s", n, dump(entries))
	}
}

// lateResetlessFixture runs drain-and-reset on a node whose report is stale
// until the ladder has cordoned and drained it: the reset step comes up on
// the next pass.
func lateResetlessFixture(t *testing.T, next string) *resetlessFixture {
	t.Helper()
	f := newResetlessFixture(t, map[string]*playbook.Playbook{"drain-and-reset": resetPlaybook(next), "reboot": rebootPlaybook()})
	f.report(t, time.Now().Add(-time.Hour), noReset)
	f.open(t, "inc-late", "drain-and-reset", false)
	for i, step := range []string{"cordon", "drain"} {
		if got := f.advance(t, "inc-late"); got.State != types.StateEvaluating || got.StepIndex != i+1 {
			t.Fatalf("after %s: %s at step %d, want EVALUATING at step %d: %s", step, got.State, got.StepIndex, i+1, dump(trail(t, f.st, "inc-late")))
		}
	}
	return f
}

// assertNoSecondDisruption checks that the reset step did not start and that
// the node was cordoned and drained once, by the ladder's own steps.
func (f *resetlessFixture) assertNoSecondDisruption(t *testing.T, entries []*types.AuditEntry) {
	t.Helper()
	if stepStarted(entries, "reset") {
		t.Fatalf("the reset step started: %s", dump(entries))
	}
	if cordons, drains := f.platform.count("cordon "), f.platform.count("drain "); cordons != 1 || drains != 1 {
		t.Fatalf("%d cordons and %d drains, want the ladder's one each", cordons, drains)
	}
}

// The report can say that the GPU cannot be reset only after the ladder has
// cordoned and drained the node, for one that was stale when it started. The
// ladder then moves on from the reset step when it comes up: it does not ask
// for its approval, hold it until the evidence deadline, start it, or cordon
// and drain again.
func TestResetlessReportAfterTheDrainMovesTheLadderOnFromTheResetStep(t *testing.T) {
	for _, tc := range []struct {
		name string
		next string
	}{{"to the next playbook", "reboot"}, {"to a person", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			f := lateResetlessFixture(t, tc.next)
			f.report(t, time.Now(), noReset)
			got := f.advance(t, "inc-late")
			entries := trail(t, f.st, "inc-late")
			if tc.next != "" {
				if got.State != types.StateEvaluating || got.Playbook != "reboot" || got.Attempt != 1 || got.StepIndex != 0 {
					t.Fatalf("%s on %s, attempt %d, step %d; want EVALUATING on reboot, attempt 1, step 0", got.State, got.Playbook, got.Attempt, got.StepIndex)
				}
				audit := "playbook drain-and-reset resets a GPU, which cannot succeed on node node-a; escalating drain-and-reset -> reboot (attempt 1)"
				if !auditHas(entries, "escalate", audit) || !auditHasParam(entries, "escalate", types.AuditDetailParam,
					"playbook drain-and-reset resets a GPU, which cannot succeed on node node-a: "+noPCIResetReason) {
					t.Fatalf("no escalate entry %q in %s", audit, dump(entries))
				}
			} else {
				if got.State != types.StateNeedsHuman || got.StepIndex != 2 {
					t.Fatalf("%s at step %d, want NEEDS_HUMAN at the reset step", got.State, got.StepIndex)
				}
				want := "KubeNeuron did not run step reset of playbook drain-and-reset on node node-a: a GPU reset is not possible on this node. " +
					"The agent reports: " + noPCIResetReason + ". No next playbook is configured after drain-and-reset. " +
					"Check whether earlier steps of this incident left the node cordoned or drained. " +
					"Bind a playbook with a reboot or a replacement as the next playbook after drain-and-reset, or repair the node by hand. " +
					"After you handle the node, run kubeneuronctl resolve inc-late"
				if last := entries[len(entries)-1]; last.Action != "quarantine" || last.Result != want {
					t.Fatalf("last audit = %s %q, want quarantine %q", last.Action, last.Result, want)
				}
			}
			f.notifier.mu.Lock()
			approvals := f.notifier.approvals
			f.notifier.mu.Unlock()
			if len(approvals) != 0 {
				t.Fatalf("approval asked for %v, want none", approvals)
			}
			f.assertNoSecondDisruption(t, entries)
			if tc.next == "" {
				return
			}
			// The next playbook runs as on any node: it takes the incident's
			// cordon again, which is already held, and its reboot waits
			// for approval.
			f.advance(t, "inc-late")
			if got := f.advance(t, "inc-late"); got.State != types.StateAwaitingApproval || got.Playbook != "reboot" || got.StepIndex != 1 {
				t.Fatalf("%s on %s at step %d, want the reboot step waiting for approval", got.State, got.Playbook, got.StepIndex)
			}
			if n := f.platform.count("cordon node-a for inc-late"); n != 2 {
				t.Fatalf("%d cordons for the incident, want the reset playbook's and the reboot playbook's", n)
			}
		})
	}
}

// A reset step that came up on the stale report waits for its approval. When
// the report says by then that the GPU cannot be reset, the approved step
// does not start and is not held until the evidence deadline: the incident
// goes to a person at once, as an approved step has no way back to the
// ladder.
func TestResetlessReportWhileTheResetStepWaitsForApprovalGoesToAPerson(t *testing.T) {
	f := lateResetlessFixture(t, "reboot")
	if got := f.advance(t, "inc-late"); got.State != types.StateAwaitingApproval || got.StepIndex != 2 {
		t.Fatalf("stale report: %s at step %d, want the reset step waiting for approval", got.State, got.StepIndex)
	}
	f.report(t, time.Now(), noReset)
	if err := f.c.DecideApproval(context.Background(), "inc-late", "test-approver", "cli", types.ApprovalApproved, 0, "", ""); err != nil {
		t.Fatal(err)
	}
	got := f.advance(t, "inc-late")
	entries := trail(t, f.st, "inc-late")
	if got.State != types.StateNeedsHuman || got.Playbook != "drain-and-reset" || got.StepIndex != 2 {
		t.Fatalf("%s on %s at step %d, want NEEDS_HUMAN at the reset step: %s", got.State, got.Playbook, got.StepIndex, dump(entries))
	}
	want := "KubeNeuron did not run step reset of playbook drain-and-reset on node node-a: a GPU reset is not possible on this node. " +
		"The agent reports: " + noPCIResetReason + ". The step waited for approval, and KubeNeuron does not go on to the next playbook from such a step. " +
		"Check whether earlier steps of this incident left the node cordoned or drained. " +
		"Repair the node by hand, for example with a reboot or a replacement. " +
		"After you handle the node, run kubeneuronctl resolve inc-late"
	if last := entries[len(entries)-1]; last.Action != "quarantine" || last.Result != want {
		t.Fatalf("last audit = %s %q, want quarantine %q", last.Action, last.Result, want)
	}
	f.assertNoSecondDisruption(t, entries)
}

// A dry-run incident is moved on too: the simulation must not count a reset
// the node provably cannot perform.
func TestDryRunMovesOnFromAResetTheNodeCannotPerform(t *testing.T) {
	f := newResetlessFixture(t, map[string]*playbook.Playbook{"drain-and-reset": resetPlaybook("reboot"), "reboot": rebootPlaybook()})
	f.report(t, time.Now(), noReset)
	f.open(t, "inc-dry", "drain-and-reset", true)
	if got := f.advance(t, "inc-dry"); got.State != types.StateEvaluating || got.Playbook != "reboot" || got.Attempt != 1 || got.StepIndex != 0 {
		t.Fatalf("%s on %s, attempt %d, step %d; want EVALUATING on reboot, attempt 1, step 0", got.State, got.Playbook, got.Attempt, got.StepIndex)
	}
}

// Only a fresh answer of the node's own agent that the GPU cannot be reset
// moves the ladder on. Everything else leaves the reset gate to hold the
// step on evidence still to come, as before.
func TestResetUnavailableNeedsTheAgentsFreshAnswerForTheLiveNode(t *testing.T) {
	for _, tc := range []struct {
		name    string
		report  func(*types.AgentAcceleratorReport)
		node    func(*types.Node)
		inc     func(*types.Incident)
		profile func(*config.AcceleratorRuntimeProfile)
		want    bool
	}{
		{name: "the probe says no", want: true},
		{name: "and the agent has no DCGM client", report: withoutDCGMClient, want: true},
		{name: "a stale report", report: func(r *types.AgentAcceleratorReport) {
			r.ObservedAt = r.ObservedAt.Add(-time.Hour)
		}},
		{name: "the probe could not answer", report: func(r *types.AgentAcceleratorReport) {
			r.ReadinessReasons = []string{types.ReasonPrefixResetUnavailable + "PCI reset probe failed for GPU 0: permission denied"}
		}},
		{name: "a capability the adapter did not declare", report: func(r *types.AgentAcceleratorReport) {
			r.ReadinessReasons = []string{types.ReasonPrefixResetUnavailable + "adapter did not declare reset capability"}
		}},
		{name: "another reason too", report: func(r *types.AgentAcceleratorReport) {
			r.ReadinessReasons = append(r.ReadinessReasons, "DCGM discovery found 1 GPUs, nvidia-smi inventory found 2")
		}},
		{name: "a partitioned GPU", report: func(r *types.AgentAcceleratorReport) {
			r.TopologySafety = types.AcceleratorTopologyPartitioned
			r.ReadinessReasons = []string{types.ReasonPrefixResetUnavailable + `partition topology "mig" is not explicitly unpartitioned`}
		}},
		{name: "a report of another profile", report: func(r *types.AgentAcceleratorReport) { r.ProfileGeneration = 2 }},
		{name: "a report of an earlier node of that name", report: func(r *types.AgentAcceleratorReport) { r.NodeUID = "node-uid-before" }},
		{name: "a silent agent", node: func(n *types.Node) { n.AgentLastSeen = time.Now().Add(-time.Hour) }},
		{name: "no profile selects the node", node: func(n *types.Node) { n.Labels = map[string]string{"accelerator": "nvidia-a100"} }},
		{name: "an incident without a device", inc: func(i *types.Incident) { i.Target.GPUUUID = "" }},
		{name: "another vendor's report", report: func(r *types.AgentAcceleratorReport) { r.Vendor = types.AcceleratorVendorAMD },
			profile: func(p *config.AcceleratorRuntimeProfile) { p.Vendor = types.AcceleratorVendorAMD }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newResetlessFixture(t, map[string]*playbook.Playbook{})
			if tc.profile != nil {
				tc.profile(&f.profile)
				if err := f.c.SetAcceleratorRuntimeProfiles([]config.AcceleratorRuntimeProfile{f.profile}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.node != nil {
				f.node(t, tc.node)
			}
			f.report(t, time.Now(), func(r *types.AgentAcceleratorReport) {
				if tc.report != nil {
					tc.report(r)
				}
			})
			inc := &types.Incident{ID: "inc", Target: types.Target{Node: "node-a", GPUUUID: "GPU-a"}, Vendor: types.AcceleratorVendorNVIDIA}
			if tc.inc != nil {
				tc.inc(inc)
			}
			reason, got := f.c.resetUnavailable(context.Background(), inc)
			if got != tc.want || (got && reason != noPCIResetReason) {
				t.Fatalf("resetUnavailable = %q, %v; want %v", reason, got, tc.want)
			}
		})
	}
	t.Run("no report", func(t *testing.T) {
		f := newResetlessFixture(t, map[string]*playbook.Playbook{})
		inc := &types.Incident{ID: "inc", Target: types.Target{Node: "node-a", GPUUUID: "GPU-a"}}
		if reason, got := f.c.resetUnavailable(context.Background(), inc); got {
			t.Fatalf("resetUnavailable = %q, true on a node with no report", reason)
		}
	})
}

// The handover names what was not done, why the ladder does not go on, what
// the incident did to the node, and the cordon command only where the
// incident did not change the node.
func TestUnavailableResetHandover(t *testing.T) {
	inc := &types.Incident{ID: "inc-1", Playbook: "drain-and-reset", Target: types.Target{Node: "node-a"}}
	refusal := resetUnavailableError{playbook: "drain-and-reset", node: "node-a", reason: noPCIResetReason + "."}
	reset := &playbook.Step{Name: "reset", Action: "agent.gpu_reset"}
	const (
		reports   = " The agent reports: " + noPCIResetReason + "."
		next      = " No next playbook is configured after drain-and-reset."
		waited    = " The step waited for approval, and KubeNeuron does not go on to the next playbook from such a step."
		ran       = " Check whether earlier steps of this incident left the node cordoned or drained."
		untouched = " No step of this incident changed the node, and it did not cordon the node: new pods may still start on it."
		bind      = " Bind a playbook with a reboot or a replacement as the next playbook after drain-and-reset, or repair the node by hand."
		byHand    = " Repair the node by hand, for example with a reboot or a replacement."
		cordon    = " To keep new pods off the node meanwhile, run kubectl cordon node-a."
		resolve   = " After you handle the node, run kubeneuronctl resolve inc-1"
	)
	for _, tc := range []struct {
		step     *playbook.Step
		history  resetRepairHistory
		approved bool
		want     string
	}{
		{nil, resetUntouched, false, "KubeNeuron did not start playbook drain-and-reset on node node-a: a GPU reset is not possible on this node." + reports + next +
			untouched + bind + cordon + resolve},
		{nil, resetRepairPossible, false, "KubeNeuron did not start playbook drain-and-reset on node node-a: a GPU reset is not possible on this node." + reports + next + ran + bind + resolve},
		{reset, resetRepairPossible, false, "KubeNeuron did not run step reset of playbook drain-and-reset on node node-a: a GPU reset is not possible on this node." + reports + next + ran + bind + resolve},
		{reset, resetRepairPossible, true, "KubeNeuron did not run step reset of playbook drain-and-reset on node node-a: a GPU reset is not possible on this node." + reports + waited + ran + byHand + resolve},
		{reset, resetUntouched, true, "KubeNeuron did not run step reset of playbook drain-and-reset on node node-a: a GPU reset is not possible on this node." + reports + waited +
			untouched + byHand + cordon + resolve},
	} {
		parked := resetNotParked
		if tc.approved {
			parked = resetApproved
		}
		h := unavailableResetHandover(inc, refusal, tc.step, tc.history, parked)
		if err := h.validate(inc.ID); err != nil {
			t.Fatal(err)
		}
		if got := h.message(); got != tc.want {
			t.Errorf("handover:\n%s\nwant:\n%s", got, tc.want)
		}
		if h.auditParams["cause"] != refusal.Error() {
			t.Errorf("cause = %q, want %q", h.auditParams["cause"], refusal.Error())
		}
	}
	const withdrew = "KubeNeuron withdrew the approval request for step reset of playbook drain-and-reset on node node-a: the step cannot succeed, because a GPU reset is not possible on this node."
	const fromWaited = " KubeNeuron does not go on to the next playbook from a step that waited for approval."
	for _, tc := range []struct {
		reason  string
		history resetRepairHistory
		want    string
	}{
		{refusal.reason, resetRepairPossible, withdrew + reports + fromWaited + ran + byHand + resolve},
		{refusal.reason, resetUntouched, withdrew + reports + fromWaited + untouched + byHand + cordon + resolve},
		// A report no longer fresh is not quoted.
		{"", resetRepairPossible, withdrew + fromWaited + ran + byHand + resolve},
	} {
		h := unavailableResetHandover(inc, resetUnavailableError{playbook: "drain-and-reset", node: "node-a", reason: tc.reason}, reset, tc.history, resetWithdrawn)
		if err := h.validate(inc.ID); err != nil {
			t.Fatal(err)
		}
		if got := h.message(); got != tc.want {
			t.Errorf("withdrawn handover:\n%s\nwant:\n%s", got, tc.want)
		}
	}
}

// A reset step that waits for approval when the report comes to say that the
// GPU cannot be reset is not left for someone to approve: the controller
// withdraws the round and hands the incident to a person in the channels the
// request went to. An approval that comes after is not recorded and says why.
func TestResetlessReportWithdrawsTheResetStepsApprovalRequest(t *testing.T) {
	ctx := context.Background()
	f := lateResetlessFixture(t, "reboot")
	waiting := f.advance(t, "inc-late")
	if waiting.State != types.StateAwaitingApproval || waiting.StepIndex != 2 {
		t.Fatalf("stale report: %s at step %d, want the reset step waiting for approval", waiting.State, waiting.StepIndex)
	}
	f.report(t, time.Now(), noReset)
	got := f.advance(t, "inc-late")
	entries := trail(t, f.st, "inc-late")
	if got.State != types.StateNeedsHuman || got.Playbook != "drain-and-reset" || got.StepIndex != 2 {
		t.Fatalf("%s on %s at step %d, want NEEDS_HUMAN at the reset step: %s", got.State, got.Playbook, got.StepIndex, dump(entries))
	}
	want := "KubeNeuron withdrew the approval request for step reset of playbook drain-and-reset on node node-a: the step cannot succeed, because a GPU reset is not possible on this node. " +
		"The agent reports: " + noPCIResetReason + ". KubeNeuron does not go on to the next playbook from a step that waited for approval. " +
		"Check whether earlier steps of this incident left the node cordoned or drained. " +
		"Repair the node by hand, for example with a reboot or a replacement. " +
		"After you handle the node, run kubeneuronctl resolve inc-late"
	if last := entries[len(entries)-1]; last.Action != "quarantine" || last.Result != want {
		t.Fatalf("last audit = %s %q, want quarantine %q", last.Action, last.Result, want)
	}
	if msgs := f.messages(); len(msgs) == 0 || msgs[len(msgs)-1] != "needs_human: "+want {
		t.Fatalf("notifications = %q, want the handover last", msgs)
	}
	withdrawal, err := f.st.FirstApprovalDecision(ctx, "inc-late", waiting.ApprovalEpoch)
	if err != nil || withdrawal.Decision != types.ApprovalWithdrawn || withdrawal.Channel != types.ApprovalChannelResetUnavailable || withdrawal.Actor != "system" {
		t.Fatalf("round decision = %+v (err %v), want the controller's withdrawal", withdrawal, err)
	}
	f.assertNoSecondDisruption(t, entries)

	err = f.c.DecideApproval(ctx, "inc-late", "test-approver", "cli", types.ApprovalApproved, waiting.ApprovalEpoch, "", "")
	var decided approval.AlreadyDecided
	if !errors.As(err, &decided) || !strings.Contains(err.Error(), "was withdrawn: the step cannot succeed, because a GPU reset is not possible on the node, and the incident went to a person. Your decision was not recorded.") {
		t.Fatalf("late approval: %v, want the withdrawal named", err)
	}
	if again := f.advance(t, "inc-late"); again.State != types.StateNeedsHuman || stepStarted(trail(t, f.st, "inc-late"), "reset") {
		t.Fatalf("after a late approval: %s", again.State)
	}
}

// A withdrawal recorded before a restart is handed over after it as a
// withdrawal, also when a later report no longer says that the GPU cannot be
// reset: the round is closed, and it is not taken for one withdrawn because
// the fault was confirmed.
func TestWithdrawnResetRoundIsHandedOverAfterARestart(t *testing.T) {
	ctx := context.Background()
	f := lateResetlessFixture(t, "reboot")
	if got := f.advance(t, "inc-late"); got.State != types.StateAwaitingApproval {
		t.Fatalf("%s, want the reset step waiting for approval", got.State)
	}
	f.report(t, time.Now(), noReset)
	if w, err := f.c.withdrawUnavailableReset(ctx, mustIncident(t, f.st, "inc-late")); err != nil || w == nil || w.Channel != types.ApprovalChannelResetUnavailable {
		t.Fatalf("withdrawal = %+v (err %v)", w, err)
	}
	// A later report that no longer names the reset probe's answer.
	f.report(t, time.Now().Add(time.Second), func(r *types.AgentAcceleratorReport) { r.ReadinessReasons = []string{"another reason"} })
	got := f.advance(t, "inc-late")
	entries := trail(t, f.st, "inc-late")
	last := entries[len(entries)-1]
	if got.State != types.StateNeedsHuman || last.Action != "quarantine" ||
		!strings.HasPrefix(last.Result, "KubeNeuron withdrew the approval request for step reset") || strings.Contains(last.Result, "The agent reports") {
		t.Fatalf("%s, last audit %s %q", got.State, last.Action, last.Result)
	}
	if auditHas(entries, "approval-withdrawn", "Automatic policy") || stepStarted(entries, "reset") {
		t.Fatalf("taken for another withdrawal or started: %s", dump(entries))
	}
	if !auditHasParam(entries, "approval-withdrawn", "channel", types.ApprovalChannelResetUnavailable) {
		t.Fatalf("the withdrawal has no audit entry: %s", dump(entries))
	}
}

// unreadWindowPlatform is a resetlessPlatform that reads the node's labels.
// The lookup number failAt fails: a decision snapshot reads the node's labels
// first and then those the maintenance window is checked with.
type unreadWindowPlatform struct {
	*resetlessPlatform
	failAt  int
	lookups int
}

func (p *unreadWindowPlatform) NodeLabels(context.Context, string) (map[string]string, bool, error) {
	if p.lookups++; p.lookups == p.failAt {
		return nil, false, errors.New("node cache unavailable")
	}
	return map[string]string{"accelerator": "nvidia-h100"}, true, nil
}

// The agent's report alone says that a reset cannot succeed. A maintenance
// window that could not be checked against the node leaves that answer as it
// is: the ladder moves on, the approval request is withdrawn, and the handover
// quotes the report.
func TestUnreadMaintenanceWindowKeepsTheResetlessAnswer(t *testing.T) {
	unread := func(t *testing.T, f *resetlessFixture) *unreadWindowPlatform {
		t.Helper()
		now := time.Now()
		p := &unreadWindowPlatform{resetlessPlatform: f.platform}
		f.c.platform = p
		f.c.SetMaintenanceWindows([]config.MaintenanceWindow{{Name: "service", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour),
			MatchLabels: map[string]string{"pool": "h100"}}})
		return p
	}
	t.Run("before the first step", func(t *testing.T) {
		f := newResetlessFixture(t, map[string]*playbook.Playbook{"drain-and-reset": resetPlaybook("reboot"), "reboot": rebootPlaybook()})
		f.report(t, time.Now(), noReset)
		f.open(t, "inc-early", "drain-and-reset", false)
		p := unread(t, f)
		p.failAt = 3 // the pass checks the window itself first
		if got := f.advance(t, "inc-early"); got.Playbook != "reboot" || p.lookups < p.failAt {
			t.Fatalf("%s on %s after %d lookups, want the next playbook: %s", got.State, got.Playbook, p.lookups, dump(trail(t, f.st, "inc-early")))
		}
	})
	t.Run("the request is withdrawn", func(t *testing.T) {
		f := lateResetlessFixture(t, "reboot")
		p := unread(t, f)
		if got := f.advance(t, "inc-late"); got.State != types.StateAwaitingApproval {
			t.Fatalf("%s, want the reset step waiting for approval", got.State)
		}
		f.report(t, time.Now(), noReset)
		p.failAt, p.lookups = 2, 0
		w, err := f.c.withdrawUnavailableReset(t.Context(), mustIncident(t, f.st, "inc-late"))
		if err != nil || w == nil || w.Channel != types.ApprovalChannelResetUnavailable || p.lookups != 2 {
			t.Fatalf("withdrawal = %+v (err %v) after %d lookups", w, err, p.lookups)
		}
	})
	t.Run("the handover quotes the report", func(t *testing.T) {
		f := lateResetlessFixture(t, "reboot")
		p := unread(t, f)
		if got := f.advance(t, "inc-late"); got.State != types.StateAwaitingApproval {
			t.Fatalf("%s, want the reset step waiting for approval", got.State)
		}
		f.report(t, time.Now(), noReset)
		if w, err := f.c.withdrawUnavailableReset(t.Context(), mustIncident(t, f.st, "inc-late")); err != nil || w == nil {
			t.Fatalf("withdrawal = %+v (err %v)", w, err)
		}
		p.failAt, p.lookups = 2, 0
		got := f.advance(t, "inc-late")
		entries := trail(t, f.st, "inc-late")
		last := entries[len(entries)-1]
		if got.State != types.StateNeedsHuman || last.Action != "quarantine" || p.lookups != 2 ||
			!strings.Contains(last.Result, "The agent reports: "+noPCIResetReason) {
			t.Fatalf("%s after %d lookups, last audit %s %q; want the handover with the report's reason", got.State, p.lookups, last.Action, last.Result)
		}
	})
}

// Only a reset step's round is withdrawn: the reboot step the ladder moves
// on to waits for its approval on the same report.
func TestResetlessReportLeavesOtherApprovalRequestsWaiting(t *testing.T) {
	f := lateResetlessFixture(t, "reboot")
	f.report(t, time.Now(), noReset)
	f.advance(t, "inc-late")
	f.advance(t, "inc-late")
	for range 3 {
		if got := f.advance(t, "inc-late"); got.State != types.StateAwaitingApproval || got.Playbook != "reboot" {
			t.Fatalf("%s on %s, want the reboot step waiting for approval", got.State, got.Playbook)
		}
	}
	if d, err := f.st.FirstApprovalDecision(context.Background(), "inc-late", mustIncident(t, f.st, "inc-late").ApprovalEpoch); err == nil {
		t.Fatalf("the reboot round has decision %+v, want none", d)
	}
}

// An approval racing the withdrawal in the same pass: the round's first
// decision stands, so the incident gets the approved step's handover or the
// withdrawal's, never both, and the reset never starts. Either may be first:
// each order is forced, and both run at once too.
func TestApprovalRacingTheResetWithdrawalEndsOneWay(t *testing.T) {
	ctx := context.Background()
	const approvedText = "The step waited for approval, and KubeNeuron does not go on"
	const withdrawnText = "KubeNeuron withdrew the approval request"
	seen := map[types.ApprovalDecision]bool{}
	for i := range 12 {
		f := lateResetlessFixture(t, "reboot")
		waiting := f.advance(t, "inc-late")
		f.report(t, time.Now(), noReset)
		approve := func() error {
			return f.c.DecideApproval(ctx, "inc-late", "test-approver", "cli", types.ApprovalApproved, waiting.ApprovalEpoch, "", "")
		}
		var approveErr error
		switch i % 3 {
		case 0: // the approval is recorded first
			approveErr = approve()
		case 1: // the pass withdraws first, as for a pass that read the round undecided
			if _, err := f.c.withdrawUnavailableReset(ctx, mustIncident(t, f.st, "inc-late")); err != nil {
				t.Fatal(err)
			}
			approveErr = approve()
		default: // both at once
			decided := make(chan error, 1)
			go func() { decided <- approve() }()
			if err := f.c.advance(ctx, mustIncident(t, f.st, "inc-late")); err != nil {
				t.Fatal(err)
			}
			approveErr = <-decided
		}
		got := f.advance(t, "inc-late")
		entries := trail(t, f.st, "inc-late")
		var handovers []string
		for _, e := range entries {
			if e.Action == "quarantine" {
				handovers = append(handovers, e.Result)
			}
		}
		first, err := f.st.FirstApprovalDecision(ctx, "inc-late", waiting.ApprovalEpoch)
		if err != nil {
			t.Fatal(err)
		}
		if got.State != types.StateNeedsHuman || len(handovers) != 1 || stepStarted(entries, "reset") {
			t.Fatalf("run %d: %s, handovers %q: %s", i, got.State, handovers, dump(entries))
		}
		seen[first.Decision] = true
		switch first.Decision {
		case types.ApprovalApproved:
			if approveErr != nil || !strings.Contains(handovers[0], approvedText) || strings.Contains(handovers[0], withdrawnText) {
				t.Fatalf("run %d: approved first, approve err %v, handover %q", i, approveErr, handovers[0])
			}
		case types.ApprovalWithdrawn:
			var already approval.AlreadyDecided
			if !errors.As(approveErr, &already) || !strings.HasPrefix(handovers[0], withdrawnText) {
				t.Fatalf("run %d: withdrawn first, approve err %v, handover %q", i, approveErr, handovers[0])
			}
		default:
			t.Fatalf("run %d: first decision %+v", i, first)
		}
	}
	if !seen[types.ApprovalApproved] || !seen[types.ApprovalWithdrawn] {
		t.Fatalf("first decisions seen: %v, want both", seen)
	}
}

// A reject after the withdrawal is not recorded and says why, as an approval
// is; the incident stays with the person and no approval expires on it.
func TestRejectAfterTheResetWithdrawalIsNotRecorded(t *testing.T) {
	ctx := context.Background()
	f := lateResetlessFixture(t, "reboot")
	waiting := f.advance(t, "inc-late")
	f.report(t, time.Now(), noReset)
	f.advance(t, "inc-late")
	err := f.c.DecideApproval(ctx, "inc-late", "test-approver", "cli", types.ApprovalRejected, waiting.ApprovalEpoch, "", "")
	var already approval.AlreadyDecided
	if !errors.As(err, &already) || !strings.Contains(err.Error(), "Your decision was not recorded.") {
		t.Fatalf("reject: %v", err)
	}
	for range 2 {
		if got := f.advance(t, "inc-late"); got.State != types.StateNeedsHuman {
			t.Fatalf("%s, want NEEDS_HUMAN", got.State)
		}
	}
	entries := trail(t, f.st, "inc-late")
	if auditHas(entries, "approval-expired", "") || auditHas(entries, "approval-rejected", "") {
		t.Fatalf("a decision or expiry recorded after the withdrawal: %s", dump(entries))
	}
}

// The withdrawal's handover reaches every channel the approval request
// reached: both go through the controller's one notifier, which sends each
// to all of its channels.
func TestResetWithdrawalReachesTheChannelsOfTheRequest(t *testing.T) {
	f := newResetlessFixture(t, map[string]*playbook.Playbook{"drain-and-reset": resetPlaybook("reboot"), "reboot": rebootPlaybook()})
	channels := []*recordingNotifier{{}, {}}
	f.c = New(f.st, f.st, f.c.runtimeConfig(context.Background()).Engine, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 4, MaxConcurrentReboots: 1}),
		nil, f.platform, nil, notify.Multi{channels[0], channels[1]}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := f.c.SetAcceleratorRuntimeProfiles([]config.AcceleratorRuntimeProfile{f.profile}); err != nil {
		t.Fatal(err)
	}
	f.report(t, time.Now().Add(-time.Hour), noReset)
	f.open(t, "inc-late", "drain-and-reset", false)
	for range 3 { // cordon, drain, and the reset step's park
		f.advance(t, "inc-late")
	}
	f.report(t, time.Now(), noReset)
	if got := f.advance(t, "inc-late"); got.State != types.StateNeedsHuman {
		t.Fatalf("%s, want NEEDS_HUMAN", got.State)
	}
	for i, ch := range channels {
		ch.mu.Lock()
		approvals, events := ch.approvals, ch.events
		ch.mu.Unlock()
		if len(approvals) != 1 || approvals[0] != "inc-late/reset" {
			t.Fatalf("channel %d: approval requests %v, want the reset step's", i, approvals)
		}
		last := events[len(events)-1]
		if last.Kind != notify.EventNeedsHuman || !strings.HasPrefix(last.Message, "KubeNeuron withdrew the approval request for step reset") {
			t.Fatalf("channel %d: last notification %s %q, want the withdrawal's handover", i, last.Kind, last.Message)
		}
	}
}

func TestUnavailableResetWithIncompleteHistory(t *testing.T) {
	const (
		check  = "Check whether earlier steps of this incident left the node cordoned or drained."
		unread = "KubeNeuron could not read the incident history. Check whether the node is cordoned or drained."
	)
	for _, tc := range []struct {
		name, outcome, want string
	}{
		{"start alone", "", check},
		{"unknown outcome", auditStepOutcomeResult("platform.drain", false, false), check},
		{"unreadable", "", unread},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			step := playbook.Step{Name: "reset", Action: "agent.gpu_reset"}
			c, st, _ := executionRig(t, []playbook.Step{step})
			inc := rigIncident()
			if err := st.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			for _, result := range []string{auditStepStartResult("platform.drain"), tc.outcome} {
				if result == "" {
					continue
				}
				row := stepRow(&types.AuditEntry{IncidentID: inc.ID, Actor: "system", Action: "drain", Result: result, Time: time.Now()})
				if err := st.AppendAudit(ctx, row); err != nil {
					t.Fatal(err)
				}
			}
			if tc.want == unread {
				c.store = successorLogAuditFailure{st}
			}
			h := unavailableResetHandover(inc, resetUnavailableError{}, &step, c.resetHistory(ctx, inc), resetApproved)
			if msg := h.message(); !strings.Contains(msg, tc.want) || strings.Contains(msg, "incident ran") || strings.Contains(msg, "kubectl cordon") {
				t.Fatalf("unsafe hand-over: %s", msg)
			}
		})
	}
}
