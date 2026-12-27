// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/action"
	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// observeOnlyProfile selects node-a as the fixture's profile does, with no
// action allowed: observation and DCGM diagnostics only.
func observeOnlyProfile() config.AcceleratorRuntimeProfile {
	profile := testNVIDIAResetProfile()
	profile.Name = "nvidia-h100-observe"
	profile.AllowedActions = nil
	return profile
}

// profiles replaces the controller's runtime profiles.
func (f *resetlessFixture) profiles(t *testing.T, profiles ...config.AcceleratorRuntimeProfile) {
	t.Helper()
	if err := f.c.SetAcceleratorRuntimeProfiles(profiles); err != nil {
		t.Fatal(err)
	}
}

// readyReport stores a fresh report of node-a that offers the reset of GPU-a.
func (f *resetlessFixture) readyReport(t *testing.T) {
	t.Helper()
	report := readyNVIDIAResetReport(time.Now().UTC(), f.profile.ProfileDigest)
	if err := f.st.UpsertAcceleratorReport(context.Background(), &report); err != nil {
		t.Fatal(err)
	}
}

// assertUntouched checks that no step of the incident started and that the
// node was neither cordoned nor drained.
func (f *resetlessFixture) assertUntouched(t *testing.T, entries []*types.AuditEntry) {
	t.Helper()
	for _, step := range []string{"cordon", "drain", "reset"} {
		if stepStarted(entries, step) {
			t.Fatalf("step %s started for a reset the profile does not allow: %s", step, dump(entries))
		}
	}
	if cordons, drains := f.platform.count("cordon "), f.platform.count("drain "); cordons != 0 || drains != 0 {
		t.Fatalf("%d cordons and %d drains, want none", cordons, drains)
	}
}

// assertHandedOver checks that the incident went to a person with the
// handover want and the audit cause, told once in the channels, and that the
// ladder did not move on.
func (f *resetlessFixture) assertHandedOver(t *testing.T, entries []*types.AuditEntry, want, cause string) {
	t.Helper()
	last := entries[len(entries)-1]
	if last.Action != "quarantine" || last.Result != want {
		t.Fatalf("last audit = %s %q, want quarantine %q", last.Action, last.Result, want)
	}
	if last.Params["cause"] != cause {
		t.Fatalf("cause = %q, want %q", last.Params["cause"], cause)
	}
	if got := f.messages(); len(got) != 1 || got[0] != "needs_human: "+want {
		t.Fatalf("notifications = %q, want the handover once", got)
	}
	for _, e := range entries {
		if e.Action == "escalate" {
			t.Fatalf("escalated for a reset the profile does not allow: %s", dump(entries))
		}
	}
}

// forgetMessages drops what the channels got so far, as the messages of the
// steps that ran before.
func (f *resetlessFixture) forgetMessages() {
	f.notifier.mu.Lock()
	defer f.notifier.mu.Unlock()
	f.notifier.events = nil
}

const (
	allowActionsSee = `see "Allow actions on a GPU node" in docs/accelerator-runtime-profiles.md.`
	bindAnother     = "If you do not want a GPU reset here, bind this fault class to a playbook without a GPU reset step."
	observeCause    = "playbook drain-and-reset has a GPU reset step, and runtime profile nvidia-h100-observe does not allow a GPU reset on node node-a"
	noProfileCause  = "playbook drain-and-reset has a GPU reset step, and no AcceleratorRuntimeProfile selects node node-a"
)

// On a node whose runtime profile does not allow a GPU reset, a playbook with
// a reset goes to a person before its first step, whatever the agent reports
// and also where a next playbook is configured: the reset gate would refuse
// the step after the cordon and drain before it, and whether to allow the
// reset is the person's decision. The handover names the profile, says that
// the node was not cordoned or drained, and gives both ways on.
func TestProfileWithoutResetGoesToAPersonBeforeTheFirstStep(t *testing.T) {
	for _, tc := range []struct {
		name   string
		next   string
		report func(*resetlessFixture, *testing.T)
	}{
		{"no report, a next playbook", "reboot", func(*resetlessFixture, *testing.T) {}},
		{"a fresh report that offers the reset, a next playbook", "reboot", (*resetlessFixture).readyReport},
		{"no next playbook", "", (*resetlessFixture).readyReport},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newResetlessFixture(t, map[string]*playbook.Playbook{"drain-and-reset": resetPlaybook(tc.next), "reboot": rebootPlaybook()})
			f.profiles(t, observeOnlyProfile())
			tc.report(f, t)
			f.open(t, "inc-observe", "drain-and-reset", false)

			got := f.advance(t, "inc-observe")
			if got.State != types.StateNeedsHuman || got.Playbook != "drain-and-reset" || got.StepIndex != 0 || got.Attempt != 0 {
				t.Fatalf("%s on %s at step %d, attempt %d; want NEEDS_HUMAN on drain-and-reset at step 0, attempt 0", got.State, got.Playbook, got.StepIndex, got.Attempt)
			}
			want := "KubeNeuron did not start playbook drain-and-reset on node node-a: runtime profile nvidia-h100-observe does not allow a GPU reset " +
				"(reset-device is not in its spec.allowedActions). KubeNeuron ran no step of this playbook: the node was not cordoned or drained by this incident. " +
				"To let KubeNeuron reset GPUs on this node, add an entry with action reset-device to spec.allowedActions of runtime profile nvidia-h100-observe; " + allowActionsSee + " " +
				"If you do not want a GPU reset here, bind this fault class to a playbook without a GPU reset step. " +
				"To keep new pods off the node meanwhile, run kubectl cordon node-a. After you handle the node, run kubeneuronctl resolve inc-observe"
			entries := trail(t, f.st, "inc-observe")
			f.assertHandedOver(t, entries, want, observeCause)
			f.assertUntouched(t, entries)
		})
	}
}

// A node no runtime profile selects cannot have a GPU reset either: the
// incident goes to a person before the first step with its own reason, which
// says what to create.
func TestNoRuntimeProfileGoesToAPersonBeforeTheFirstStep(t *testing.T) {
	for _, tc := range []struct {
		name     string
		next     string
		profiles []config.AcceleratorRuntimeProfile
	}{
		{"no profile, a next playbook", "reboot", nil},
		{"no profile, no next playbook", "", nil},
		{"a profile for other nodes", "reboot", []config.AcceleratorRuntimeProfile{func() config.AcceleratorRuntimeProfile {
			profile := testNVIDIAResetProfile()
			profile.NodeSelector = map[string]string{"accelerator": "nvidia-a100"}
			return profile
		}()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newResetlessFixture(t, map[string]*playbook.Playbook{"drain-and-reset": resetPlaybook(tc.next), "reboot": rebootPlaybook()})
			f.profiles(t, tc.profiles...)
			f.readyReport(t)
			f.open(t, "inc-none", "drain-and-reset", false)

			got := f.advance(t, "inc-none")
			if got.State != types.StateNeedsHuman || got.Playbook != "drain-and-reset" || got.StepIndex != 0 || got.Attempt != 0 {
				t.Fatalf("%s on %s at step %d, attempt %d; want NEEDS_HUMAN on drain-and-reset at step 0, attempt 0", got.State, got.Playbook, got.StepIndex, got.Attempt)
			}
			want := "KubeNeuron did not start playbook drain-and-reset on node node-a: no AcceleratorRuntimeProfile selects this node, " +
				"and a GPU reset needs one that allows it. KubeNeuron ran no step of this playbook: the node was not cordoned or drained by this incident. " +
				"To let KubeNeuron reset GPUs on this node, create an AcceleratorRuntimeProfile that selects the node and has an entry with action reset-device " +
				"in spec.allowedActions; " + allowActionsSee + " " + bindAnother + " " +
				"To keep new pods off the node meanwhile, run kubectl cordon node-a. After you handle the node, run kubeneuronctl resolve inc-none"
			entries := trail(t, f.st, "inc-none")
			f.assertHandedOver(t, entries, want, noProfileCause)
			f.assertUntouched(t, entries)
		})
	}
}

// A profile that allows the reset leaves the ladder as it was: the cordon and
// drain run, and the reset step waits for its approval and then for the
// agent's evidence.
func TestProfileThatAllowsTheResetLeavesTheLadderAsItWas(t *testing.T) {
	f := newResetlessFixture(t, map[string]*playbook.Playbook{"drain-and-reset": resetPlaybook("reboot"), "reboot": rebootPlaybook()})
	f.open(t, "inc-allowed", "drain-and-reset", false)
	for i, step := range []string{"cordon", "drain"} {
		if got := f.advance(t, "inc-allowed"); got.State != types.StateEvaluating || got.Playbook != "drain-and-reset" || got.StepIndex != i+1 {
			t.Fatalf("after %s: %s on %s at step %d, want EVALUATING on drain-and-reset at step %d", step, got.State, got.Playbook, got.StepIndex, i+1)
		}
	}
	if got := f.advance(t, "inc-allowed"); got.State != types.StateAwaitingApproval || got.StepIndex != 2 {
		t.Fatalf("%s at step %d, want the reset step waiting for approval", got.State, got.StepIndex)
	}
	if err := f.c.DecideApproval(context.Background(), "inc-allowed", "test-approver", "cli", types.ApprovalApproved, 0, "", ""); err != nil {
		t.Fatal(err)
	}
	before := snapshotDeferrals()
	got := f.advance(t, "inc-allowed")
	assertDeferred(t, before, metrics.DeferAcceleratorEvidence)
	entries := trail(t, f.st, "inc-allowed")
	if got.Playbook != "drain-and-reset" || got.StepIndex != 2 || got.State.Halted() || stepStarted(entries, "reset") {
		t.Fatalf("%s on %s at step %d, want the reset step held: %s", got.State, got.Playbook, got.StepIndex, dump(entries))
	}
	for _, e := range entries {
		if e.Action == "escalate" || e.Action == "quarantine" {
			t.Fatalf("%s while the evidence can still come: %s", e.Action, dump(entries))
		}
	}
}

// A fresh report that no reset can succeed is named first: it is what the
// node can do, whatever its profile allows, and the ladder moves on from it.
func TestResetUnavailableIsNamedBeforeTheProfile(t *testing.T) {
	f := newResetlessFixture(t, map[string]*playbook.Playbook{"drain-and-reset": resetPlaybook("reboot"), "reboot": rebootPlaybook()})
	f.profiles(t, observeOnlyProfile())
	f.report(t, time.Now(), noReset)
	f.open(t, "inc-both", "drain-and-reset", false)
	if got := f.advance(t, "inc-both"); got.Playbook != "reboot" || got.Attempt != 1 {
		t.Fatalf("%s on %s, attempt %d; want reboot, attempt 1", got.State, got.Playbook, got.Attempt)
	}
	entries := trail(t, f.st, "inc-both")
	audit := "playbook drain-and-reset resets a GPU, which cannot succeed on node node-a: " + noPCIResetReason
	if !auditHas(entries, "escalate", audit) {
		t.Fatalf("no escalate entry %q in %s", audit, dump(entries))
	}
}

// Past the first steps too, a reset the node's fresh report says cannot
// succeed is named before the profile: the ladder moves on from the reset step
// as it does for any reset the node cannot perform.
func TestResetUnavailableIsNamedBeforeTheProfileAfterTheDrain(t *testing.T) {
	f := lateResetlessFixture(t, "reboot")
	f.profiles(t, observeOnlyProfile())
	f.report(t, time.Now(), noReset)
	if got := f.advance(t, "inc-late"); got.State != types.StateEvaluating || got.Playbook != "reboot" || got.Attempt != 1 {
		t.Fatalf("%s on %s, attempt %d; want EVALUATING on reboot, attempt 1", got.State, got.Playbook, got.Attempt)
	}
}

// A dry-run incident is judged as before: the reset gate is waived for it, so
// the profile does not stop its ladder.
func TestDryRunIsNotStoppedByTheProfile(t *testing.T) {
	f := newResetlessFixture(t, map[string]*playbook.Playbook{"drain-and-reset": resetPlaybook("reboot"), "reboot": rebootPlaybook()})
	f.profiles(t, observeOnlyProfile())
	f.open(t, "inc-dry", "drain-and-reset", true)
	if got := f.advance(t, "inc-dry"); got.Playbook != "drain-and-reset" || got.Attempt != 0 || got.StepIndex != 1 {
		t.Fatalf("%s on %s, attempt %d, step %d; want drain-and-reset past its first step", got.State, got.Playbook, got.Attempt, got.StepIndex)
	}
}

// The profile can change after the ladder cordoned and drained the node. The
// incident then goes to a person when the reset step comes up, also where a
// next playbook is configured: it does not ask for the step's approval, hold
// it until the evidence deadline, start it, or cordon and drain again. The
// handover says that the node stays cordoned.
func TestProfileChangedAfterTheDrainGoesToAPerson(t *testing.T) {
	for _, tc := range []struct {
		name string
		next string
	}{{"a next playbook", "reboot"}, {"no next playbook", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			f := lateResetlessFixture(t, tc.next)
			f.profiles(t, observeOnlyProfile())
			f.forgetMessages()
			got := f.advance(t, "inc-late")
			if got.State != types.StateNeedsHuman || got.Playbook != "drain-and-reset" || got.StepIndex != 2 || got.Attempt != 0 {
				t.Fatalf("%s on %s at step %d, attempt %d; want NEEDS_HUMAN on drain-and-reset at the reset step", got.State, got.Playbook, got.StepIndex, got.Attempt)
			}
			want := "KubeNeuron did not run step reset of playbook drain-and-reset on node node-a: runtime profile nvidia-h100-observe " +
				"does not allow a GPU reset (reset-device is not in its spec.allowedActions). Earlier steps of this incident cordoned and drained " +
				"the node. It stays cordoned while this incident is open: when you resolve the incident, KubeNeuron uncordons it unless another remediation still holds it. " +
				"To let KubeNeuron reset GPUs on this node, add an entry with action reset-device to spec.allowedActions of runtime profile nvidia-h100-observe; " + allowActionsSee + " " +
				bindAnother + " After you handle the node, run kubeneuronctl resolve inc-late"
			entries := trail(t, f.st, "inc-late")
			f.assertHandedOver(t, entries, want, observeCause)
			f.notifier.mu.Lock()
			approvals := f.notifier.approvals
			f.notifier.mu.Unlock()
			if len(approvals) != 0 {
				t.Fatalf("approval asked for %v, want none", approvals)
			}
			f.assertNoSecondDisruption(t, entries)
		})
	}
}

// A reset step that waits for approval when the profile comes not to allow
// the reset keeps waiting. Once approved, it does not start and is not held
// until the evidence deadline: the incident goes to a person at once.
func TestProfileChangedWhileTheResetStepWaitsForApprovalGoesToAPerson(t *testing.T) {
	f := lateResetlessFixture(t, "reboot")
	if got := f.advance(t, "inc-late"); got.State != types.StateAwaitingApproval || got.StepIndex != 2 {
		t.Fatalf("%s at step %d, want the reset step waiting for approval", got.State, got.StepIndex)
	}
	f.profiles(t, observeOnlyProfile())
	if got := f.advance(t, "inc-late"); got.State != types.StateAwaitingApproval || got.StepIndex != 2 {
		t.Fatalf("after the profile changed: %s at step %d, want the reset step still waiting for approval: %s",
			got.State, got.StepIndex, dump(trail(t, f.st, "inc-late")))
	}
	if err := f.c.DecideApproval(context.Background(), "inc-late", "test-approver", "cli", types.ApprovalApproved, 0, "", ""); err != nil {
		t.Fatal(err)
	}
	f.forgetMessages()
	got := f.advance(t, "inc-late")
	entries := trail(t, f.st, "inc-late")
	if got.State != types.StateNeedsHuman || got.Playbook != "drain-and-reset" || got.StepIndex != 2 {
		t.Fatalf("%s on %s at step %d, want NEEDS_HUMAN at the reset step: %s", got.State, got.Playbook, got.StepIndex, dump(entries))
	}
	want := "KubeNeuron did not run step reset of playbook drain-and-reset on node node-a: runtime profile nvidia-h100-observe " +
		"does not allow a GPU reset (reset-device is not in its spec.allowedActions). Earlier steps of this incident cordoned and drained " +
		"the node. It stays cordoned while this incident is open: when you resolve the incident, KubeNeuron uncordons it unless another remediation still holds it. " +
		"To let KubeNeuron reset GPUs on this node, add an entry with action reset-device to spec.allowedActions of runtime profile nvidia-h100-observe; " + allowActionsSee + " " +
		bindAnother + " After you handle the node, run kubeneuronctl resolve inc-late"
	f.assertHandedOver(t, entries, want, observeCause)
	f.assertNoSecondDisruption(t, entries)
}

// The reset gate's own refusal is not held either when the profile is what
// refuses: a step that reaches it, as one the profile changed under after the
// ladder's check, goes to a person.
func TestResetGateRefusalByTheProfileGoesToAPerson(t *testing.T) {
	book := resetPlaybook("reboot")
	f := newResetlessFixture(t, map[string]*playbook.Playbook{"drain-and-reset": book, "reboot": rebootPlaybook()})
	inc := f.open(t, "inc-gate", "drain-and-reset", false)
	f.profiles(t)
	before := snapshotDeferrals()
	if err := f.c.startStep(context.Background(), inc, &book.Steps[2], "test-approver"); err != nil {
		t.Fatal(err)
	}
	assertNoDeferrals(t, before)
	got := mustIncident(t, f.st, "inc-gate")
	if got.State != types.StateNeedsHuman || got.Playbook != "drain-and-reset" || got.Attempt != 0 {
		t.Fatalf("%s on %s, attempt %d; want NEEDS_HUMAN on drain-and-reset, attempt 0", got.State, got.Playbook, got.Attempt)
	}
	want := "KubeNeuron did not run step reset of playbook drain-and-reset on node node-a: no AcceleratorRuntimeProfile selects this node, " +
		"and a GPU reset needs one that allows it. The node was not cordoned or drained by this incident. " +
		"To let KubeNeuron reset GPUs on this node, create an AcceleratorRuntimeProfile that selects the node and has an entry with action reset-device " +
		"in spec.allowedActions; " + allowActionsSee + " " + bindAnother + " " +
		"To keep new pods off the node meanwhile, run kubectl cordon node-a. After you handle the node, run kubeneuronctl resolve inc-gate"
	entries := trail(t, f.st, "inc-gate")
	f.assertHandedOver(t, entries, want, noProfileCause)
	if stepStarted(entries, "reset") {
		t.Fatalf("the reset step started: %s", dump(entries))
	}
}

// The handover says a node the incident cordoned stays cordoned until it is
// uncordoned or the incident is resolved. The janitor keeps the hold of an
// incident that needs a person, and marks it held; once the incident is
// resolved it releases that hold, held mark and all.
func TestAHandedOverIncidentsCordonIsReleasedWhenItIsResolved(t *testing.T) {
	inc := resetIncident()
	inc.State = types.StateNeedsHuman
	p := &janitorPlatform{cordoned: []platform.CordonedNode{{Name: "node-a", Reason: cordonReason(inc), Owners: []string{inc.ID}}}}
	c, st := stackTestController(t, p)
	ctx := context.Background()
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}

	c.reconcileCordonedNodes(ctx)
	if len(p.uncordoned) != 0 || !p.held["node-a"] {
		t.Fatalf("while the incident needs a person: uncordoned %v, held %v; want the node kept cordoned and held", p.uncordoned, p.held)
	}
	p.cordoned[0].HeldOwners = []string{inc.ID}
	if err := c.ResolveIncident(ctx, inc.ID, "alice", "GPU replaced"); err != nil {
		t.Fatal(err)
	}
	c.reconcileCordonedNodes(ctx)
	if len(p.uncordoned) != 1 || p.uncordoned[0] != "node-a" {
		t.Fatalf("after the incident is resolved: uncordoned %v, want node-a back in service", p.uncordoned)
	}
}

// The handover says what the incident's own steps did to the node, and gives
// the cordon command only for a node they did not touch.
func TestNotAllowedResetHandoverSaysWhatBecameOfTheNode(t *testing.T) {
	inc := &types.Incident{ID: "reset case 42", Playbook: "custom", Target: types.Target{Node: "node-a"}}
	reset := &playbook.Step{Name: "reset", Action: "agent.gpu_reset"}
	refusal := resetNotAllowedError{playbook: "custom", node: "node-a", profile: "p"}
	const (
		started = "KubeNeuron did not start playbook custom on node node-a: runtime profile p does not allow a GPU reset (reset-device is not in its spec.allowedActions)."
		stopped = "KubeNeuron did not run step reset of playbook custom on node node-a: runtime profile p does not allow a GPU reset (reset-device is not in its spec.allowedActions)."
		ways    = `To let KubeNeuron reset GPUs on this node, add an entry with action reset-device to spec.allowedActions of runtime profile p; see "Allow actions on a GPU node" in docs/accelerator-runtime-profiles.md. ` + bindAnother
		cordon  = " To keep new pods off the node meanwhile, run kubectl cordon node-a."
		after   = " After you handle the node, run"
	)
	for _, tc := range []struct {
		name        string
		step        *playbook.Step
		hold        nodeHold
		what, check string
	}{
		{"before the first step, untouched", nil, holdNone,
			started + " KubeNeuron ran no step of this playbook: the node was not cordoned or drained by this incident.", ways + cordon + after},
		{"at the reset step, untouched", reset, holdNone,
			stopped + " The node was not cordoned or drained by this incident.", ways + cordon + after},
		{"cordoned", reset, holdCordoned,
			stopped + " Earlier steps of this incident cordoned the node. It stays cordoned while this incident is open: when you resolve the incident, KubeNeuron uncordons it unless another remediation still holds it.", ways + after},
		{"cordoned and drained", reset, holdCordonedAndDrained,
			stopped + " Earlier steps of this incident cordoned and drained the node. It stays cordoned while this incident is open: when you resolve the incident, KubeNeuron uncordons it unless another remediation still holds it.", ways + after},
		{"before the first step, after an earlier playbook cordoned", nil, holdCordoned,
			started + " Earlier steps of this incident cordoned the node. It stays cordoned while this incident is open: when you resolve the incident, KubeNeuron uncordons it unless another remediation still holds it.", ways + after},
		{"not known", reset, holdUnknown,
			stopped, ways + " Check whether earlier steps of this incident left the node cordoned or drained." + after},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := notAllowedResetHandover(inc, refusal, tc.step, tc.hold)
			if got.What != tc.what || got.Check != tc.check || got.Command != "kubeneuronctl resolve 'reset case 42'" {
				t.Fatalf("handover\n what  %q\n check %q\n cmd   %q\nwant\n what  %q\n check %q", got.What, got.Check, got.Command, tc.what, tc.check)
			}
		})
	}
}

// What the incident did to the node is read from its own steps as repairRan
// counts them: a simulated or not-started step changed nothing, a step without
// an outcome counts as one that ran, and anything the handover cannot put in
// one sentence is left to the person to check.
func TestTrailHold(t *testing.T) {
	start := func(wire string) *types.AuditEntry {
		return stepRow(&types.AuditEntry{Result: auditStepStartResult(wire)})
	}
	ran := func(wire string) []*types.AuditEntry {
		return []*types.AuditEntry{start(wire), stepRow(&types.AuditEntry{Result: auditStepOutcomeResult(wire, false, true)})}
	}
	simulated := func(wire string) []*types.AuditEntry {
		return []*types.AuditEntry{start(wire), stepRow(&types.AuditEntry{Result: auditStepOutcomeResult(wire, true, true)})}
	}
	steps := func(parts ...[]*types.AuditEntry) []*types.AuditEntry {
		var out []*types.AuditEntry
		for _, part := range parts {
			out = append(out, part...)
		}
		return out
	}
	for _, tc := range []struct {
		name  string
		trail []*types.AuditEntry
		want  nodeHold
	}{
		{"nothing", nil, holdNone},
		{"an idle check, a notification and a verify", steps(ran("agent.idle_check"), ran("notify.ticket"), ran("verify.gpu_health")), holdNone},
		{"a simulated cordon and drain", steps(simulated(cordonWire), simulated(drainWire)), holdNone},
		{"a cordon that did not start", []*types.AuditEntry{start(cordonWire), stepRow(&types.AuditEntry{Result: auditStepNotStartedResult(cordonWire)})}, holdNone},
		{"a cordon", ran(cordonWire), holdCordoned},
		{"a cordon without an outcome", []*types.AuditEntry{start(cordonWire)}, holdCordoned},
		{"a cordon and a drain without their start rows", []*types.AuditEntry{stepRow(&types.AuditEntry{Result: auditStepOutcomeResult(cordonWire, false, true)}), stepRow(&types.AuditEntry{Result: auditStepOutcomeResult(drainWire, false, true)})}, holdCordonedAndDrained},
		{"a drain that did not start, then one without an outcome", steps(ran(cordonWire), []*types.AuditEntry{stepRow(&types.AuditEntry{Result: auditStepNotStartedResult(drainWire)}), start(drainWire)}), holdCordonedAndDrained},
		{"a cordon and a reset of an earlier playbook", steps(ran(cordonWire), ran("agent.gpu_reset")), holdCordoned},
		{"a cordon and a drain", steps(ran(cordonWire), ran(drainWire)), holdCordonedAndDrained},
		{"a cordon and a simulated drain", steps(ran(cordonWire), simulated(drainWire)), holdCordoned},
		{"a cordon, a drain and an uncordon", steps(ran(cordonWire), ran(drainWire), ran(uncordonWire)), holdUnknown},
		{"a drain alone", ran(drainWire), holdUnknown},
		{"a reset of an earlier playbook", ran("agent.gpu_reset"), holdUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := trailHold(tc.trail); got != tc.want {
				t.Fatalf("trailHold = %d, want %d", got, tc.want)
			}
		})
	}
}

// A trail that cannot be read leaves what became of the node to the person.
func TestIncidentHoldOfAnUnreadableTrailIsUnknown(t *testing.T) {
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{"drain-and-reset": resetPlaybook("")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	c := New(&unreadable{Store: st, trail: "inc-u"}, st, engine, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 4, MaxConcurrentReboots: 1}),
		nil, &listedNodePlatform{}, nil, &recordingNotifier{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if got := c.incidentHold(context.Background(), &types.Incident{ID: "inc-u"}); got != holdUnknown {
		t.Fatalf("incidentHold = %d, want holdUnknown", got)
	}
	if got := c.incidentHold(context.Background(), &types.Incident{ID: "inc-read"}); got != holdNone {
		t.Fatalf("incidentHold of an empty trail = %d, want holdNone", got)
	}
}

// listedNodePlatform lists the nodes a test gives it.
type listedNodePlatform struct {
	basePlatform
	nodes []types.Node
	err   error
}

func (p *listedNodePlatform) ListNodes(context.Context) ([]types.Node, error) { return p.nodes, p.err }

// resetNotAllowed refuses only what the live configuration settles: the
// profile that selects the node by its live labels lacks reset-device, or no
// profile selects it. What cannot be told now is left to the gate, and that
// includes the profiles before main applies the configuration: it does so
// before the routes serve and before the first reconcile
// (applyRuntimeConfigWithNodePauses), and a reload swaps the whole snapshot.
func TestResetNotAllowedReadsTheLiveNodeAndProfiles(t *testing.T) {
	allowing := testNVIDIAResetProfile()
	observing := observeOnlyProfile()
	verifyOnly := observeOnlyProfile()
	verifyOnly.AllowedActions = []config.AcceleratorActionPolicy{{
		Action: types.AcceleratorActionVerifyHealth, Scopes: []types.AcceleratorTargetScope{types.AcceleratorScopePhysicalDevice},
	}}
	nodeLevel := observeOnlyProfile()
	nodeLevel.AllowedActions = []config.AcceleratorActionPolicy{
		{Action: types.AcceleratorActionRebootNode, Scopes: []types.AcceleratorTargetScope{types.AcceleratorScopeNode}},
		{Action: types.AcceleratorActionReplaceNode, Scopes: []types.AcceleratorTargetScope{types.AcceleratorScopeNode}},
	}
	elsewhere := observeOnlyProfile()
	elsewhere.NodeSelector = map[string]string{"accelerator": "nvidia-a100"}
	second := allowing
	second.Name = "nvidia-h100-second"
	nodeA := types.Node{Name: "node-a", UID: "node-uid-a", Labels: map[string]string{"accelerator": "nvidia-h100"}}
	for _, tc := range []struct {
		name     string
		profiles []config.AcceleratorRuntimeProfile
		nodes    []types.Node
		listErr  error
		dryRun   bool
		// install is how the profiles reach the controller: "" by
		// SetAcceleratorRuntimeProfiles, "reload" by InstallRuntimeConfig,
		// "none" not at all, as before main applies the configuration.
		install string
		profile string
		refused bool
		unread  bool
	}{
		{name: "the profile allows the reset", profiles: []config.AcceleratorRuntimeProfile{allowing}},
		{name: "a reload installs a profile without the reset", profiles: []config.AcceleratorRuntimeProfile{observing}, install: "reload", profile: observing.Name, refused: true},
		{name: "a reload installs no profile", install: "reload", refused: true},
		{name: "the configuration is not applied yet", install: "none"},
		{name: "the profile allows no action", profiles: []config.AcceleratorRuntimeProfile{observing}, profile: observing.Name, refused: true},
		{name: "the profile allows verify-health only", profiles: []config.AcceleratorRuntimeProfile{verifyOnly}, profile: verifyOnly.Name, refused: true},
		{name: "the profile allows node-level actions only", profiles: []config.AcceleratorRuntimeProfile{nodeLevel}, profile: nodeLevel.Name, refused: true},
		{name: "no profile", refused: true},
		{name: "a profile for other nodes only", profiles: []config.AcceleratorRuntimeProfile{elsewhere}, refused: true},
		{name: "two profiles select the node", profiles: []config.AcceleratorRuntimeProfile{observing, second}},
		{name: "the node is not listed", profiles: []config.AcceleratorRuntimeProfile{observing}, nodes: []types.Node{}},
		{name: "the nodes cannot be listed", profiles: []config.AcceleratorRuntimeProfile{observing}, listErr: errors.New("list failed"), unread: true},
		{name: "the node has no UID", profiles: []config.AcceleratorRuntimeProfile{observing},
			nodes: []types.Node{{Name: "node-a", Labels: nodeA.Labels}}},
		{name: "the node's labels are not read", profiles: []config.AcceleratorRuntimeProfile{observing},
			nodes: []types.Node{{Name: "node-a", UID: "node-uid-a"}}},
		{name: "a dry-run incident", profiles: []config.AcceleratorRuntimeProfile{observing}, dryRun: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := sqlite.Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			engine, err := playbook.NewEngine(map[string]*playbook.Playbook{"drain-and-reset": resetPlaybook("")}, nil)
			if err != nil {
				t.Fatal(err)
			}
			nodes := tc.nodes
			if nodes == nil {
				nodes = []types.Node{nodeA}
			}
			c := New(st, st, engine, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 4, MaxConcurrentReboots: 1}),
				nil, &listedNodePlatform{nodes: nodes, err: tc.listErr}, nil, &recordingNotifier{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
			switch tc.install {
			case "":
				if err := c.SetAcceleratorRuntimeProfiles(tc.profiles); err != nil {
					t.Fatal(err)
				}
			case "reload":
				if err := c.InstallRuntimeConfig(RuntimeConfig{Engine: engine, AcceleratorProfiles: tc.profiles}); err != nil {
					t.Fatal(err)
				}
			}
			inc := &types.Incident{ID: "inc-p", Target: types.Target{Node: "node-a", GPUUUID: "GPU-a"}, Vendor: types.AcceleratorVendorNVIDIA,
				Playbook: "drain-and-reset", DryRun: tc.dryRun}
			profile, refused, err := c.resetNotAllowed(context.Background(), inc)
			if profile != tc.profile || refused != tc.refused || (err != nil) != tc.unread {
				t.Fatalf("resetNotAllowed = (%q, %v, %v), want (%q, %v, unread %v)", profile, refused, err, tc.profile, tc.refused, tc.unread)
			}
		})
	}
}

// The trail is read by the wire spellings the registry gives the node steps.
// One the registry did not give would read as a step that never ran: an
// uncordon missed that way would have the handover say the node stays
// cordoned.
func TestNodeHoldWiresComeFromTheRegistry(t *testing.T) {
	for _, tc := range []struct{ wire, op string }{{cordonWire, "cordon"}, {drainWire, "drain"}, {uncordonWire, "uncordon"}} {
		if def, ok := action.ByWire(tc.wire); !ok || def.Op != tc.op {
			t.Fatalf("wire %q: registry op %q (known %v), want %q", tc.wire, def.Op, ok, tc.op)
		}
	}
}

// readCountingPlatform counts the live node listings of the resetless
// fixture's platform.
type readCountingPlatform struct {
	*resetlessPlatform
	reads atomic.Int32
}

func (p *readCountingPlatform) ListNodes(ctx context.Context) ([]types.Node, error) {
	p.reads.Add(1)
	return p.resetlessPlatform.ListNodes(ctx)
}

// countReads rebuilds the fixture's controller on a platform that counts the
// live node listings, with the observe-only profile selecting node-a.
func (f *resetlessFixture) countReads(t *testing.T, books map[string]*playbook.Playbook) *readCountingPlatform {
	t.Helper()
	engine, err := playbook.NewEngine(books, nil)
	if err != nil {
		t.Fatal(err)
	}
	counting := &readCountingPlatform{resetlessPlatform: f.platform}
	f.c = New(f.st, f.st, engine, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 4, MaxConcurrentReboots: 1}),
		nil, counting, nil, f.notifier, slog.New(slog.NewTextHandler(io.Discard, nil)))
	f.profiles(t, observeOnlyProfile())
	return counting
}

// The check reads the node live only for a playbook with a GPU reset step:
// once a pass while such an incident is at its first step or at its reset
// step, and not while it is held before them (a paused node here, as in a
// maintenance window or a cooldown). For a playbook without a reset step the
// reset checks read nothing; its node-level steps are checked against the
// profile on their own.
func TestResetNotAllowedReadsTheNodeOnlyForAResetStep(t *testing.T) {
	ctx := context.Background()
	reset, reboot := resetPlaybook(""), rebootPlaybook()
	books := map[string]*playbook.Playbook{"drain-and-reset": reset, "reboot": reboot}

	t.Run("a playbook without a reset step", func(t *testing.T) {
		f := newResetlessFixture(t, books)
		counting := f.countReads(t, books)
		inc := f.open(t, "inc-reboot", "reboot", false)
		if err := f.c.refuseInfeasibleReset(ctx, inc, reboot); err != nil {
			t.Fatal(err)
		}
		for i := range reboot.Steps {
			if refused, err := f.c.refuseNotAllowedReset(ctx, inc, &reboot.Steps[i]); refused || err != nil {
				t.Fatalf("step %s refused: %v", reboot.Steps[i].Name, err)
			}
		}
		if n := counting.reads.Load(); n != 0 {
			t.Fatalf("%d node reads, want none", n)
		}
		// The reboot playbook's own steps need node actions, which the
		// observe-only profile does not allow (TestAllowListIsCheckedForEveryRepairStep).
		f.profiles(t, allowingProfile(types.AcceleratorActionQuarantineNode, types.AcceleratorActionRebootNode))
		if got := f.advance(t, "inc-reboot"); got.StepIndex != 1 {
			t.Fatalf("%s at step %d, want past the cordon", got.State, got.StepIndex)
		}
		if got := f.advance(t, "inc-reboot"); got.State != types.StateAwaitingApproval {
			t.Fatalf("%s, want the reboot waiting for approval", got.State)
		}
	})

	t.Run("a paused node", func(t *testing.T) {
		f := newResetlessFixture(t, books)
		counting := f.countReads(t, books)
		f.node(t, func(n *types.Node) { n.Paused = true })
		f.open(t, "inc-paused", "drain-and-reset", false)
		for range 3 {
			if got := f.advance(t, "inc-paused"); got.State != types.StateEvaluating || got.StepIndex != 0 {
				t.Fatalf("%s at step %d, want held at the first step", got.State, got.StepIndex)
			}
		}
		if n := counting.reads.Load(); n != 0 {
			t.Fatalf("%d node reads, want none", n)
		}
	})

	t.Run("a reset playbook at its first step", func(t *testing.T) {
		f := newResetlessFixture(t, books)
		counting := f.countReads(t, books)
		f.open(t, "inc-first", "drain-and-reset", false)
		if got := f.advance(t, "inc-first"); got.State != types.StateNeedsHuman {
			t.Fatalf("%s, want NEEDS_HUMAN", got.State)
		}
		if n := counting.reads.Load(); n != 1 {
			t.Fatalf("%d node reads, want one", n)
		}
	})

	t.Run("a reset step", func(t *testing.T) {
		f := newResetlessFixture(t, books)
		counting := f.countReads(t, books)
		inc := f.open(t, "inc-step", "drain-and-reset", false)
		for i := range reset.Steps {
			before := counting.reads.Load()
			_, _ = f.c.refuseNotAllowedReset(ctx, inc, &reset.Steps[i])
			want := int32(0)
			if resetGated(&reset.Steps[i]) {
				want = 1
			}
			if n := counting.reads.Load() - before; n != want {
				t.Fatalf("step %s: %d node reads, want %d", reset.Steps[i].Name, n, want)
			}
		}
	})
}

// The refusal's own sentence carries nothing but the configuration's names.
func TestResetNotAllowedSentence(t *testing.T) {
	for _, tc := range []struct {
		refusal resetNotAllowedError
		want    string
	}{
		{resetNotAllowedError{playbook: "drain-and-reset", node: "node-a", profile: "p"},
			"playbook drain-and-reset has a GPU reset step, and runtime profile p does not allow a GPU reset on node node-a"},
		{resetNotAllowedError{playbook: "drain-and-reset", node: "node-a"},
			"playbook drain-and-reset has a GPU reset step, and no AcceleratorRuntimeProfile selects node node-a"},
	} {
		if got := tc.refusal.sentence(); got != tc.want || tc.refusal.Error() != tc.want {
			t.Fatalf("sentence = %q, Error = %q, want %q", got, tc.refusal.Error(), tc.want)
		}
		if strings.Contains(tc.want, "\n") {
			t.Fatalf("a sentence spans lines: %q", tc.want)
		}
	}
}
