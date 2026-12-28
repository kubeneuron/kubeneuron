// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/action"
	"github.com/kubeneuron/kubeneuron/internal/actuator"
	"github.com/kubeneuron/kubeneuron/internal/auditrows"
	"github.com/kubeneuron/kubeneuron/internal/detect"
	"github.com/kubeneuron/kubeneuron/internal/inventory"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

var errDeviceOutcomeUnknown = errors.New("device action outcome is unknown")

// errNodePaused ends an agent step whose node was paused by a GPUNodeConfig
// before any agent took its action: the step did not run.
var errNodePaused = errors.New("the node was paused by a GPUNodeConfig before any agent took the step's action")

// errRestartHeldLeaseEnded fails an agent step that a restarted controller
// found held, by a pause or a dry-run, and whose action the agent that took
// it did not answer before its lease ended: the action may have run, and it
// is not given out again.
var errRestartHeldLeaseEnded = errors.New("the controller restarted while this step was held, and the agent that took its action did not answer before its lease ended; the action may have run on the node")

// errNodePausedLeaseEnded fails an agent step whose node was paused by a
// GPUNodeConfig and whose action the agent that took it did not answer
// before its lease ended: the action may have run, and it is not given out
// again.
var errNodePausedLeaseEnded = errors.New("the node was paused by a GPUNodeConfig, and the agent that took the step's action did not answer before its lease ended; the action may have run on the node")

// This file is the execution seam: dispatching an admitted step to the
// platform, the agent, verification, or notification, and routing its outcome
// (advance, escalate, quarantine). Admission decisions are made before
// startStep in admission.go; the state walk that calls it lives in
// reconcile.go.

// startStep reserves a gate slot, moves the incident to EXECUTING, and runs
// the step in its own goroutine.
func (c *Controller) startStep(ctx context.Context, inc *types.Incident, step *playbook.Step, actor string) error {
	return c.startStepWithAudit(ctx, inc, step, actor, nil, nil)
}

// startStepWithAudit is startStep with also, an audit entry written in the
// transaction that moves the step into EXECUTING, after the transition's
// own: the step starts with the entry or not at all. After it returns, the
// step goroutine owns inc.
func (c *Controller) startStepWithAudit(ctx context.Context, inc *types.Incident, step *playbook.Step, actor string, also *types.AuditEntry, pool *readinessCheck) error {
	ctx = withEvaluatingStep(ctx, inc, step)
	// A reload is a writer; admission is a reader.  Holding the read lock until
	// the step has acquired its gate slot and durably entered EXECUTING gives the
	// reload a linearization point: when a DryRun reload returns, every later
	// admission observes its snapshot.  A pass that pinned an older generation
	// before waiting for this lock simply retries on the next tick instead of
	// starting work under a configuration the operator has replaced.
	//
	// This does not try to cancel an action already admitted before the reload;
	// that is the normal in-flight-action contract.  executeStep has a second,
	// last-mile dry-run check for a goroutine that was admitted but has not yet
	// reached its side effect.
	// The last stop for an observe-only class: the state walk never brings
	// one here, so reaching it means a path that walk does not know about.
	if reason, ok := detect.ObserveOnly(inc.Class); ok && !strings.HasPrefix(step.Action, "notify.") {
		return c.quarantine(ctx, inc, handover{
			What:        fmt.Sprintf("Class %s is set to observe only, but step %s asks for an action, so KubeNeuron did not run it.", inc.Class, step.Name),
			Check:       fmt.Sprintf("Check which playbook the remediation policy assigns to this class. If node %s needs repair, do it by hand. Then run", inc.Target.Node),
			Command:     resolveCommand(inc.ID),
			auditParams: map[string]string{"cause": "step " + step.Name + " refused: " + reason},
		})
	}
	c.runtimeMu.RLock()
	defer c.runtimeMu.RUnlock()
	if c.runtimeConfig(ctx) != c.runtime.Load() {
		c.log.Info("skipping step admission from a superseded runtime configuration",
			"incident", inc.ID, "step", step.Name)
		return nil
	}

	// A destructive controller-side platform step must stay inside the declared
	// blast radius. On an Enabled install the agent path is already confined to
	// spec.safety.destructiveExecution.nodeSelector; the controller path (cordon,
	// drain, evict, recycle/replace) was not, so a non-dry-run incident on a node
	// outside the selector could cordon and drain it and one approval from
	// terminating it. Fail closed to NEEDS_HUMAN with an audited reason instead.
	// Pinned HERE, before the confinement check, not later beside the audit.
	//
	// Confinement reads the execution MODE while the blast radius comes from
	// the pinned runtime config, and the reload writes those two in separate
	// statements — so on a DryRun -> Enabled reload there is a window where the
	// gate says Enabled and the selector is still the empty one DryRun
	// compiled, and an empty selector is read as "no confinement configured"
	// and allowed. Deciding the mode once, above both reads, closes the half of
	// that window this function owns: a step cannot be waved through as a
	// simulation and then executed for real by the same call.
	// The per-node pause holds before EVERY step, whatever path reached here:
	// the evaluating walk checks it too, but an approved step resumed from
	// AWAITING_APPROVAL did not. Holding keeps the approval recorded; the
	// step starts on the first tick after the pause is lifted.
	if held, unreadable := c.pauseHold(ctx, inc); held {
		c.deferStepFor(inc, step, metrics.DeferNodePaused, holdCause{pauseUnreadable: unreadable})
		return nil
	}
	// Nor does a step whose audit trail still cannot be read start again.
	ctx, unread := c.retryUnreadTrail(ctx, inc)
	if unread {
		if inc.State == types.StateAwaitingApproval {
			// The approval stays, and its round shows why the step waits.
			c.holds.note(inc.ID, heldNote{step: step.Name, action: step.Action, text: step.Name + " held: " + errStepStartUnread.Error()})
		}
		return nil
	}
	// So does an approved agent step whose agent does not start for missing
	// host tooling; the evaluating walk judged it before approval was asked.
	if inc.State == types.StateAwaitingApproval && agentStep(step) {
		next, handled, err := c.holdForHostTooling(ctx, inc, step)
		if handled || err != nil {
			return err
		}
		ctx = next
	}
	ctx, _ = c.pinSimulate(ctx, inc)
	// Every start of a step comes through here, whoever approved it.
	if handled, err := c.startAgainAfterSimulation(ctx, inc, step); handled || err != nil {
		return err
	}
	// The provider is asked again only for a step that the safety gate would
	// admit now. A step it would not admit is held below, so many incidents
	// that wait for one remediation slot ask nothing.
	denied := c.gateWouldDeny(ctx, inc, step)
	asks := c.asksProvider(ctx, inc, step)
	checkCtx := withCheckDeadline(ctx)
	var check *startCheck
	if denied != nil {
		c.turns.leaveStart(inc.ID)
	} else if asks {
		if !c.turns.mayRecheck(inc.ID) {
			c.holds.note(inc.ID, heldNote{step: step.Name, action: step.Action, text: step.Name + waitingForStartCheck})
			return nil
		}
		check = &startCheck{turns: &c.turns, id: inc.ID, began: c.turns.clock()}
		defer check.end()
	}
	if denied == nil && !c.simulating(ctx, inc) {
		err := c.requireCloudRecovery(checkCtx, inc, step)
		check.answered(nil)
		if err != nil {
			if errors.Is(err, cloud.ErrIdentityChanged) {
				return c.supersedeCloudTarget(ctx, inc, err)
			}
			var refusal *providerRefusal
			if errors.As(err, &refusal) {
				check.answered(&turnHold{})
			}

			var health *healthRefusal
			errors.As(err, &health)
			c.deferStepFor(inc, step, metrics.DeferRecoveryUnavailable, holdCause{health: health})
			key := fmt.Sprintf("cloud-admission-hold/%s/%s/%d/%s", inc.ID, step.Name, inc.StepIndex, err.Error())
			if c.logOnce.first(key) {
				c.log.Info("cloud recovery held before step admission", "incident", inc.ID, "step", step.Name, "reason", stepLogError(err))
			}
			return c.holdAtAdmission(ctx, inc, err)
		}
		if takesNodeOutOfService(step.Action) {
			if err := c.leaveHoldAtAdmission(ctx, inc); err != nil {
				return err
			}
		}
	}
	// A step that needs approval starts only under a person's decision or the
	// live automatic policy its actor names: defence in depth for
	// every path that reaches here. For a step the gate would admit, a changed
	// cloud target is decided first: the incident is superseded whatever the
	// policy would have said.
	// A step the policy would skip is not started either: skipping is the
	// boundary's move, here it holds.
	if denied == nil {
		if hold, skip, notice := c.policyRecoveryPreflight(checkCtx, inc, step, nil); hold != "" || skip != "" {
			check.answered(&turnHold{counted: true})
			c.deferStep(inc, step, metrics.DeferRecoveryUnavailable)
			if notice != "" && !c.simulating(ctx, inc) {
				return c.notifyAddFirstHold(ctx, inc, step.Name, hold, notice)
			}
			c.logOnceStepUnavailable(inc, step, firstNonBlank(hold, "recovery unavailable: "+skip))
			return nil
		}
		check.answered(nil)
	}
	if refusal := c.policyAuthorisationRefusal(ctx, inc, step, actor); refusal != "" {
		return c.parkForApproval(ctx, inc, step, "not starting the step: "+refusal)
	}
	def, known := action.ByWire(step.Action)
	switch reason, res := c.destructiveStepConfinement(ctx, inc, step); res {
	case confinementOutOfScope:
		// Confirmed outside the blast radius: fail closed to a human. Never execute.
		c.deferStep(inc, step, metrics.DeferConfinement)
		return c.quarantine(ctx, inc, handover{
			What:        fmt.Sprintf("KubeNeuron did not run step %s on node %s: the node is outside the nodes where this installation allows disruptive actions (spec.safety.destructiveExecution.nodeSelector).", step.Name, inc.Target.Node),
			Check:       "Check the node's labels against that selector, whether this node should be repaired automatically at all, and whether earlier steps of this incident left the node cordoned or drained. After you handle the node by hand, run",
			Command:     resolveCommand(inc.ID),
			auditParams: map[string]string{"cause": reason},
		})
	case confinementUnresolved:
		// The node's labels could not be resolved right now (a transient
		// platform/apiserver blip). This is missing evidence, not a confirmed
		// scope violation, so hold in EVALUATING and retry — matching the
		// accelerator evidence gate below — rather than turning a passing blip
		// into a terminal quarantine. Fail closed only if resolution stays
		// impossible past the bounded deadline.
		if time.Since(c.evidenceSince(inc)) < c.verifyEvidenceDeadline(ctx) {
			c.deferStepFor(inc, step, metrics.DeferConfinement, holdCause{undecided: true})
			c.log.Info("destructive-step confinement: node labels unavailable, holding",
				"incident", inc.ID, "node", inc.Target.Node, "step", step.Name, "reason", reason)
			return nil
		}
		c.deferStep(inc, step, metrics.DeferConfinement)
		return c.quarantine(ctx, inc, handover{
			What:        fmt.Sprintf("KubeNeuron did not run step %s on node %s: it could not read the node's labels before the deadline, so it cannot confirm that the node is among those where this installation allows disruptive actions (spec.safety.destructiveExecution.nodeSelector).", step.Name, inc.Target.Node),
			Check:       "Check that the node exists and that its labels match the selector, and whether earlier steps of this incident left the node cordoned or drained. After you handle the node by hand, run",
			Command:     resolveCommand(inc.ID),
			auditParams: map[string]string{"cause": reason + "; still unresolvable past the confinement deadline"},
		})
	}
	// The runtime profile that selects the node allows the step's action, or
	// the incident goes to a person: the profile can change after approval.
	// While that cannot be told the step is held, as for confinement above.
	switch profile, verdict, reason := c.stepNotAllowed(ctx, inc, step); verdict {
	case stepRefused:
		c.deferStep(inc, step, metrics.DeferProfileAction)
		want, _ := profileAction(step)
		return c.handOverNotAllowedStep(ctx, inc, stepNotAllowedError{playbook: inc.Playbook, node: inc.Target.Node, profile: profile, step: step.Name, action: want}, step)
	case stepUnresolved:
		if time.Since(c.evidenceSince(inc)) < c.verifyEvidenceDeadline(ctx) {
			c.deferStepFor(inc, step, metrics.DeferProfileAction, holdCause{undecided: true})
			c.log.Info("runtime profile check: cannot tell yet whether the profile allows the step, holding",
				"incident", inc.ID, "node", inc.Target.Node, "step", step.Name, "reason", reason)
			return nil
		}
		c.deferStep(inc, step, metrics.DeferProfileAction)
		return c.quarantine(ctx, inc, handover{
			What:        fmt.Sprintf("KubeNeuron did not run step %s on node %s: it could not tell before the deadline whether the runtime profiles that select the node allow the step's action.", step.Name, inc.Target.Node),
			Check:       "Check that the controller can list the cluster's nodes, that the node's labels select at most one AcceleratorRuntimeProfile of each vendor, and whether earlier steps of this incident left the node cordoned or drained. After you handle the node by hand, run",
			Command:     resolveCommand(inc.ID),
			auditParams: map[string]string{"cause": reason + "; still unresolved past the deadline"},
		})
	}
	// Capability evidence is a precondition, not an execution failure. If a
	// reset cannot be admitted because its runtime profile/report is absent,
	// stale, or unsafe, leave the incident in EVALUATING. Escalating from a
	// withheld reset into a reboot would turn missing evidence into a more
	// destructive action, which is the opposite of fail-closed remediation.
	if err := c.allowAcceleratorStep(ctx, inc, step); err != nil {
		if errors.Is(err, errResetTargetUnattributed) {
			c.log.Warn("reset target missing", "incident", inc.ID, "step", step.Name, "err", stepLogError(err))
			// Not evidence to wait for: only a signal that names the device can
			// fill in an empty GPU UUID, and it may never come. Fail closed to a
			// human with the reason rather than re-deny this reset on every tick
			// after the node was cordoned/drained. When such a signal came during
			// this pass, the hand-over is refused (decidedOnOlderSignals).
			return c.quarantine(ctx, inc, handover{
				What:        fmt.Sprintf("KubeNeuron did not start the reset in step %s: the incident does not identify the device on node %s.", step.Name, inc.Target.Node),
				Check:       "Identify the faulty device on the node, and check whether earlier steps of this incident left the node cordoned or drained. After you handle it by hand, run",
				Command:     resolveCommand(inc.ID),
				auditParams: map[string]string{"cause": errResetTargetUnattributed.Error()},
			})
		}
		// Nor is a fresh report that the node offers no GPU reset: that is an
		// answer, and holding the step would only wait for the deadline.
		if reason, unavailable := c.resetUnavailable(ctx, inc); unavailable {
			refusal := resetUnavailableError{playbook: inc.Playbook, node: inc.Target.Node, reason: reason}
			if inc.State == types.StateAwaitingApproval {
				return c.refuseApprovedUnavailableReset(ctx, inc, refusal, step)
			}
			return c.escalateUnavailableReset(ctx, inc, refusal, step)
		}
		// Nor is a runtime profile that does not allow the reset: the gate
		// refuses it whatever evidence comes.
		if profile, refused, _ := c.resetNotAllowed(ctx, inc); refused {
			return c.handOverNotAllowedReset(ctx, inc, resetNotAllowedError{playbook: inc.Playbook, node: inc.Target.Node, profile: profile}, step)
		}
		// Everything else here is missing/stale/mismatched evidence: the step is
		// HELD, so the device keeps running whatever it is running. That is a
		// deferral, not a failure, and it is the most common reason a reset does
		// not happen.
		metrics.GateDenials.Inc()
		// But the hold has to END somewhere, and it did not.
		//
		// Both siblings in this function bound their equivalent wait — the
		// confinement hold above, and the VERIFYING evidence hold in
		// reconcile.go — because evidence that is merely late becomes evidence
		// that is never coming, and the two are indistinguishable from here.
		// This one held forever, and the shipped drain-and-reset ladder reaches
		// the reset rung AFTER cordon and drain. So a node whose evidence can
		// never arrive — MIG enabled after the incident opened, a relabelled
		// profile, a dead agent — sat
		// cordoned and emptied of work indefinitely, in EVALUATING rather than
		// NEEDS_HUMAN, on no alert and in nobody's queue. A metric counter
		// climbed and nothing else said anything.
		//
		// Past the deadline this is not missing evidence any more, it is an
		// answer: this reset cannot be admitted here. Fail closed to a human,
		// who can then uncordon the node or fix the profile. Inside the
		// deadline the hold is unchanged — refusing to escalate to a bigger
		// hammer on absent evidence is right, and stays.
		if time.Since(inc.StateChangedAt) < c.verifyEvidenceDeadline(ctx) {
			c.deferStepFor(inc, step, metrics.DeferAcceleratorEvidence, holdCause{undecided: true})
			c.log.Info("accelerator capability gate denied step, will hold",
				"incident", inc.ID, "step", step.Name, "reason", stepLogError(err))
			return nil
		}
		c.log.Warn("reset evidence deadline expired", "incident", inc.ID, "step", step.Name, "err", stepLogError(err))
		c.deferStep(inc, step, metrics.DeferAcceleratorEvidence)
		return c.quarantine(ctx, inc, resetEvidenceHandover(inc, step, err, c.nodeAgentRefusal(ctx, inc.Target.Node)))
	}
	// Not sent at all: a diagnostic that cannot start would fail and count as
	// a failed repair. See dcgmDiagnosticUnavailable.
	if unavailable, clientNotStarted := c.dcgmDiagnosticUnavailable(ctx, inc, step); clientNotStarted {
		return c.quarantine(ctx, inc, dcgmClientHandover(inc,
			fmt.Sprintf("KubeNeuron did not run step %s on node %s: the agent there reports that its DCGM client did not start, so the DCGM diagnostic could not start.", step.Name, inc.Target.Node),
			"a fresh NVIDIA report from the node says the agent's DCGM client did not start"))
	} else if unavailable {
		return c.quarantine(ctx, inc, dcgmDiagnosticHandover(inc,
			fmt.Sprintf("KubeNeuron did not run step %s on node %s: the agent there reports that DCGM does not answer it, so the DCGM diagnostic could not start.", step.Name, inc.Target.Node),
			"a fresh NVIDIA report from the node says DCGM does not answer the agent"))
	}
	// Every step with a part that the agent runs, the two platform steps for
	// the vendor stack included.
	if playbook.IsNodeLevelAction(step.Action) {
		if err := c.refreshGPUIndex(ctx, inc); err != nil {
			return err
		}
	}
	action := gateAction(step)
	// A checkpoint warning only asks the node's jobs to save their state
	// before the cloud stops the instance: a mass interruption must reach every
	// node, so the breaker, the limits and the cooldowns do not apply. Only a
	// global pause holds it. It takes no remediation slot.
	warning := step.Action == playbook.CheckpointWarningAction
	if warning && c.gate.Paused() {
		c.deferStep(inc, step, metrics.DeferGlobalPause)
		return nil
	}
	// The first admitted step acquires the target's remediation slot, held from
	// here until the incident halts; later steps of the same remediation pass
	// only the per-step checks. Acquiring per step and releasing between steps
	// made MaxConcurrentRemediations a cap on concurrent steps: N incidents
	// could interleave, each holding a slot only while a step ran. Ownership is
	// the DURABLE bit on the incident row — persisted atomically with the
	// EXECUTING transition below — so a leader failover rebuilds occupancy from
	// truth instead of inferring it (the inference missed escalated incidents,
	// whose StepIndex resets to 0 mid-remediation).
	alreadyHeld := inc.RemediationSlotHeld
	var admit error
	if warning {
		alreadyHeld = true // nothing to acquire, nothing to release
	} else if denied != nil {
		admit = denied // the checks above were not made for this step
	} else if alreadyHeld {
		admit = c.gate.AllowHeld(inc.Target, action)
	} else {
		admit = c.gate.Allow(inc.Target, action)
	}
	if admit != nil {
		// A global pause stops new remediation, but this exact compensating
		// action only reverses KubeNeuron's own recorded GPU-stack quiesce. It
		// must be able to start even when it has not yet enqueued its agent-side
		// restore; otherwise pausing between quiesce and restore strands
		// monitoring off. A compensating action name alone is not enough: a
		// hand-authored restore-only playbook must not start the host-side restore
		// while paused when there is no durable quiesce for it to undo.
		if denied == nil && known && def.Compensating && isGlobalPauseDenial(admit) &&
			c.hasRecordedAcceleratorStackQuiesce(ctx, inc) {
			admit = nil
		}
	}
	if admit != nil {
		c.deferForGateDenial(inc, step, admit)
		metrics.GateDenials.Inc()
		c.log.Info("safety gate denied step, will retry",
			"incident", inc.ID, "step", step.Name, "reason", admit.Error())
		return nil // denial is not an error: hold position and retry
	}
	// Until the transition commits, undo a new reservation if either live
	// check holds the step or the write fails. An earlier step's slot stays.
	undoAdmission := func() {
		if !warning {
			c.gate.StepDone(inc.Target, action, 0)
			if !alreadyHeld {
				inc.RemediationSlotHeld = false
				c.gate.ReleaseRemediation(inc.Target)
			}
		}
	}
	// The audit lookup can itself outlast a change of agent or publication.
	startCtx := c.withDecisionNodeContext(c.changeNodeContext(ctx, inc, inc.State, "step-start"), inc.Target.Node)
	if handled, err := c.recheckHostTooling(startCtx, inc); handled || err != nil {
		undoAdmission()
		return err
	}
	if pool.holds(startCtx, c, inc, step) || c.holdForConfig(ctx, inc, step, nil) {
		undoAdmission()
		return nil
	}
	if !alreadyHeld {
		inc.RemediationSlotHeld = true // persisted by the transition below
	}
	// Entering EXECUTING is durable before the goroutine can run, but it is not
	// proof of a side effect: a DryRun reload may stop the action at its final
	// boundary. runStep records the actual outcome before, or with, the state
	// change that ends the step; the recovery report reads that outcome
	// rather than this start record.
	wire := step.Action
	if c.simulating(ctx, inc) && (!known || !def.Compensating || !c.hasRecordedAcceleratorStackQuiesce(ctx, inc)) {
		wire = ""
	}
	var alsoEntries []*types.AuditEntry
	if also != nil {
		alsoEntries = []*types.AuditEntry{also}
	}
	if err := c.transitionWithAudit(startCtx, inc, types.StateExecuting, actor, step.Name,
		auditStepStartResult(step.Action), stepStartParams(inc, step), wire, false, alsoEntries); err != nil {
		if warning {
			return err
		}
		undoAdmission()
		if errors.Is(err, errRepairStepBusy) {
			return nil
		}
		return err
	}
	pool.written()
	c.setInFlight(inc.ID, true)
	// The step goroutine pins the engine that ADMITTED the step: it may run
	// for many minutes, and re-reading the live engine after completion would
	// compute done/not-done against a generation that never admitted this
	// step. The next advance re-reads fresh.
	engine := c.runtimeConfig(ctx).Engine
	c.background.Go(func() {
		defer c.setInFlight(inc.ID, false)
		if !warning {
			defer c.gate.StepDone(inc.Target, action, 0)
		}
		c.runStep(ctx, engine, inc, step)
	})
	return nil
}

// runStep executes one step and applies the outcome: next step, verification,
// escalation, or quarantine. Runs outside the reconcile goroutine, against
// the engine snapshot that admitted the step.
func (c *Controller) runStep(ctx context.Context, engine *playbook.Engine, inc *types.Incident, step *playbook.Step) {
	began := c.checkpointNowFunc()()
	result, err := c.executeStep(ctx, inc, step)
	// Even if the outcome write below fails, retain the original cause.
	if err != nil {
		if errors.Is(err, errNodePaused) || errors.Is(err, errCloudRecoveryUnavailable) || errors.Is(err, errSuccessorDeletePending) || errors.Is(err, errHandoverUnsaved) || errors.Is(err, errStepStartUnread) {
			c.log.Info("step held", "incident", inc.ID, "step", step.Name, "err", stepLogError(err))
		} else if !errors.Is(err, cloud.ErrIdentityChanged) && !bundleScriptMissing(step, result) {
			c.log.Warn("step failed", "incident", inc.ID, "step", step.Name, "err", stepLogError(err))
		}
	}
	// A step held on a paused node before any agent took its action did not
	// run, so it records no outcome.
	if errors.Is(err, errNodePaused) {
		c.holdOnPausedNode(ctx, inc, step, err)
		return
	}
	outcome := &types.AuditEntry{
		IncidentID: inc.ID, FromState: inc.State, ToState: inc.State,
		Actor: "system", Action: step.Name, Result: c.stepOutcome(ctx, inc, step, result, err),
	}
	// Use the same outcome for the audit, the notice and a hand-over if
	// the write fails. A live incident can have a simulated step.
	simulated := auditRow(outcome).RunMode() == auditrows.RunSimulated
	outcome.DryRun = simulated
	var pending *pendingStepAudit
	if outcomeWrittenAlone(step.Action) {
		// A cloud step must not run again, and its outcome is the
		// proof the reconcile pass reads, so the outcome is written now, on
		// its own and naming the step attempt. Without it the step goes to a
		// person rather than on.
		outcome.Time = time.Now()
		outcome.Params = map[string]string{"action_id": actionID(inc)}
		if auditErr := c.store.AppendAudit(ctx, outcome); auditErr != nil {
			c.log.Error("step outcome audit append failed", "incident", inc.ID, "step", step.Name, "err", stepLogError(auditErr))
			if qErr := c.quarantine(ctx, inc, outcomeNotRecordedHandover(inc, step, outcome.Result, auditErr)); qErr != nil {
				c.log.Error("handing over a step without its outcome failed", "incident", inc.ID, "step", step.Name, "err", stepLogError(qErr))
			}
			return
		}
	} else {
		// The outcome is written by the transition that ends the step, in its
		// transaction. If that transaction fails, the step is run again from
		// EXECUTING with the same action ID, which these steps allow.
		pending = &pendingStepAudit{incidentID: inc.ID, entries: []*types.AuditEntry{outcome}}
		ctx = context.WithValue(ctx, pendingStepAuditKey{}, pending)
		defer c.flushPendingStepAudit(ctx, inc, step, pending)
	}

	output := ""
	if result != nil {
		output = result.Output
	}
	if errors.Is(err, cloud.ErrIdentityChanged) {
		if closeErr := c.supersedeCloudTarget(ctx, inc, err); closeErr != nil {
			c.log.Error("cloud target supersede failed", "incident", inc.ID, "step", step.Name, "err", stepLogError(closeErr))
		}
		return
	}
	// A recorded add-first delete is confirmed from the pool, by the
	// reconcile pass, and its step is not run again. Nor is a step whose
	// hand-over is not saved: the next pass saves it. A step that could not
	// read the audit trail before its checkpoint requests has done nothing yet
	// and starts again.
	if errors.Is(err, errCloudRecoveryUnavailable) || errors.Is(err, errSuccessorDeletePending) || errors.Is(err, errHandoverUnsaved) || errors.Is(err, errStepStartUnread) {
		held := errCloudRecoveryUnavailable.Error()
		switch {
		case errors.Is(err, errStepStartUnread):
			held = errStepStartUnread.Error()
		case errors.Is(err, errHandoverUnsaved):
			held = errHandoverUnsaved.Error()
		case errors.Is(err, errSuccessorDeletePending):
			held = errSuccessorDeletePending.Error()
		}
		if holdErr := c.transition(ctx, inc, types.StateEvaluating, "system", step.Name, held, withDetail(step.Params, stepFailureDetail(err))); holdErr != nil {
			c.log.Error("cloud recovery hold transition failed", "incident", inc.ID, "step", step.Name, "err", stepLogError(holdErr))
		} else if errors.Is(err, errStepStartUnread) {
			c.holdUnreadTrail(inc.ID, actionID(inc), step, began, err)
		}
		return
	}
	if err != nil && bundleScriptMissing(step, result) {
		// Not a failed repair: nothing ran on the node, and a node without
		// the script has no bundle to give. The step's end says so, in
		// KubeNeuron's own text, and the ladder goes on to its next step.
		metrics.StepsExecuted.WithLabelValues("failed").Inc()
		c.log.Warn("step refused; the ladder goes on without a bundle", "incident", inc.ID, "step", step.Name)
		inc.StepIndex++
		next := types.StateEvaluating
		if _, done, nextErr := engine.NextStep(inc); nextErr == nil && done {
			next = types.StateVerifying
		}
		if tErr := c.transitionWithRepairStep(ctx, inc, next, "system", step.Name, types.NoBundleScriptMessage, withDetail(step.Params, ""), "", true); tErr != nil {
			c.log.Error("transition after a refused bundle failed", "incident", inc.ID, "step", step.Name, "err", stepLogError(tErr))
		}
		return
	}
	if err != nil {
		metrics.StepsExecuted.WithLabelValues("failed").Inc()
		// An idle guard that refuses is the device saying "I am still working".
		// The rung it stands in front of does not run, which is protection, not
		// a malfunction — count it as such before the ladder moves on.
		// The control decision asks only "was this a guard?" — see
		// idleGuardStopped. The metric asks the narrower question.
		stopped := idleGuardStopped(step)
		c.recordIdleRefusal(inc, step, result)
		failed := &types.AuditEntry{
			IncidentID: inc.ID, FromState: inc.State, ToState: inc.State,
			Actor: "system", Action: step.Name, Result: types.FailedStepPrefix + failedStepResult(err), DryRun: inc.DryRun,
			Params: withDetail(nil, stepFailureDetail(err)),
		}
		if pending != nil {
			pending.entries = append(pending.entries, failed)
		} else {
			failed.Time = time.Now()
			if auditErr := c.store.AppendAudit(ctx, failed); auditErr != nil {
				c.log.Error("audit append failed", "incident", inc.ID, "step", step.Name, "err", stepLogError(auditErr))
			}
		}
		var kept keptSuccessorError
		if errors.As(err, &kept) {
			if qErr := c.quarantine(ctx, inc, kept.handover); qErr != nil {
				c.log.Error("handing over a kept successor failed", "incident", inc.ID, "step", step.Name, "err", stepLogError(qErr))
			}
			return
		}
		if inc.State.Halted() {
			// The step sent the incident to an operator itself, and the next
			// playbook would take it back from them.
			return
		}
		if h, ok := savedSuccessorHandover(inc); ok {
			// The step handed the replacement to an operator, so the next
			// playbook would act on a pool that nobody has checked yet.
			if qErr := c.quarantine(ctx, inc, h); qErr != nil {
				c.log.Error("handing over a replacement failed", "incident", inc.ID, "step", step.Name, "err", stepLogError(qErr))
			}
			return
		}
		if errors.Is(err, errDeviceOutcomeUnknown) {
			if step.Action == "agent.reboot" && c.nextPlaybookAvoidsTheAgent(ctx, inc) {
				// The node did not come back on a new boot within the step's
				// time, and nothing that follows acts through its agent: a
				// replacement does not care whether the node is rebooting.
				// The incident keeps the node's claim while it escalates.
				if escErr := c.escalateAfterStep(ctx, inc, errorFailure("step "+step.Name+" failed", err, cloudMachine(inc, step.Action)), false); escErr != nil {
					c.log.Error("escalation failed", "incident", inc.ID, "step", step.Name, "err", stepLogError(escErr))
				}
				return
			}
			if qErr := c.quarantine(ctx, inc, outcomeUnknownHandover(inc, step, err, c.nodeAgentRefusal(ctx, inc.Target.Node))); qErr != nil {
				c.log.Error("device action handoff failed", "incident", inc.ID, "step", step.Name, "err", stepLogError(qErr))
			}
			return
		}
		if h, ok := agentStepRefusal(inc, step, result); ok {
			// Not escalated, for the reason idleGuardStopped gives: the step
			// was refused by a guard or a precondition, and the next playbook
			// would answer that with a more disruptive step. The agent did
			// answer, so the node's repair step is released.
			if qErr := c.quarantineAfterStep(ctx, inc, h, true); qErr != nil {
				c.log.Error("quarantine after a refused device step failed", "incident", inc.ID, "step", step.Name, "err", stepLogError(qErr))
			}
			return
		}
		if diagnosticNeverStarted(step, result) {
			// Not a failed repair: no GPU was tested, and the next playbook
			// would answer a missing DCGM client with a more disruptive step.
			if qErr := c.quarantine(ctx, inc, dcgmDiagnosticHandover(inc,
				fmt.Sprintf("KubeNeuron stopped after step %s on node %s: the DCGM diagnostic did not start because the agent has no DCGM client, so the step is not counted as a failed repair.", step.Name, inc.Target.Node),
				"the agent refused run_diag: "+types.RefusalNoDCGMClient)); qErr != nil {
				c.log.Error("quarantine after a diagnostic that did not start failed", "incident", inc.ID, "step", step.Name, "err", stepLogError(qErr))
			}
			return
		}
		if stopped {
			// Do NOT escalate. Escalation switches to the failure playbook,
			// whose rungs are by construction bigger hammers than the one that
			// just got stopped — so a guard that refused BECAUSE live work is
			// on the device would be answered by reaching for something more
			// destructive. That inverts the guard into a trigger.
			//
			// The handover records the same safe detail as the failed step.
			// The agent's error can name processes running on the device.
			reason := fmt.Sprintf("%s did not clear the device (%s); automation stops here "+
				"rather than escalating to a more destructive step", step.Name, stepFailureDetail(err))
			if qErr := c.quarantine(ctx, inc, handover{
				What:        fmt.Sprintf("KubeNeuron stopped after step %s: its check did not confirm that the device is idle, so the next, more disruptive step was not run.", step.Name),
				Check:       fmt.Sprintf("Check what is running on the device of node %s, whether the idle check itself works, and whether earlier steps of this incident left the node cordoned or drained. After you handle the device by hand, run", inc.Target.Node),
				Command:     resolveCommand(inc.ID),
				auditParams: map[string]string{"cause": reason},
			}); qErr != nil {
				c.log.Error("quarantine after an idle refusal failed", "incident", inc.ID, "step", step.Name, "err", stepLogError(qErr))
			}
			return
		}
		// A returned device result confirms the agent finished this step.
		// Transport failures leave the reservation in place.
		device, guarded := repairStepScope(step.Action)
		completed := device && guarded && result != nil
		if escErr := c.escalateAfterStep(ctx, inc, errorFailure("step "+step.Name+" failed", err, cloudMachine(inc, step.Action)), completed); escErr != nil {
			c.log.Error("escalation failed", "incident", inc.ID, "step", step.Name, "err", stepLogError(escErr))
		}
		return
	}

	// The label must describe what this step DID — the decision pinned when it
	// was admitted, not the gate as it stands now. Re-reading here reported a
	// step that really ran as simulated whenever the operator flipped the mode
	// while the agent held the action.
	if simulated {
		metrics.StepsExecuted.WithLabelValues("dry_run").Inc()
	} else {
		metrics.StepsExecuted.WithLabelValues("ok").Inc()
	}
	inc.StepIndex++
	_, done, nextErr := engine.NextStep(inc)
	next := types.StateEvaluating
	note := types.StepCompleteNote
	if nextErr == nil && done {
		next = types.StateVerifying
		note = types.PlaybookCompleteNote
	}
	detail := output
	if strings.HasPrefix(output, types.DryRunPrefix) {
		// A simulated step's output is the controller's own sentence.
		note, detail = output, ""
	}
	// What the step reported comes from the node's agent or the cloud: it
	// stays in the audit's detail with the transition below.
	nctx, notice := withNotice(ctx, inc, next, notify.NotifyEvent{
		Kind: notify.EventActionTaken, Incident: inc,
		Message: stepDoneMessage(step.Name, simulated, detail != "", inc.ID),
	})
	if err := c.transitionWithRepairStep(nctx, inc, next, "system", step.Name, note, withDetail(step.Params, detail), "", true); err != nil {
		c.log.Error("post-step transition failed", "incident", inc.ID, "step", step.Name, "err", stepLogError(err))
		return
	}
	if notifyErr := c.sendNotice(ctx, notice); notifyErr != nil {
		c.log.Warn("notification failed", "incident", inc.ID, "err", notifyErr)
	}
}

// gateWouldDeny is why the safety gate would not admit inc's step now, or
// nil. It reserves nothing: only the gate itself admits a step.
func (c *Controller) gateWouldDeny(ctx context.Context, inc *types.Incident, step *playbook.Step) error {
	if step.Action == playbook.CheckpointWarningAction {
		return nil
	}
	would := c.gate.WouldAllow
	if inc.RemediationSlotHeld {
		would = c.gate.WouldAllowHeld
	}
	denied := would(inc.Target, gateAction(step))
	if def, known := action.ByWire(step.Action); known && def.Compensating && isGlobalPauseDenial(denied) &&
		c.hasRecordedAcceleratorStackQuiesce(ctx, inc) {
		return nil // the pause does not hold it, see startStepWithAudit
	}
	return denied
}

func isGlobalPauseDenial(err error) bool {
	kind, ok := safety.DenialKindOf(err)
	return ok && kind == safety.DenialGlobalPause
}

// hasRecordedAcceleratorStackQuiesce reports whether this exact incident still
// owns a KubeNeuron-recorded accelerator-stack quiesce. Both facts matter: the
// in-memory pin links the incident to its quiesce attempt, while the platform
// marker proves there is still a node-level change to undo. A marker for a
// different incident must not give a hand-authored restore-only playbook an
// exception to either a global pause or DryRun.
//
// Failure to read the marker is intentionally a denial. The normal janitor
// will retry recovery once the platform is reachable; letting a pause exception
// depend on unavailable evidence would turn an emergency stop into permission
// to act.
func (c *Controller) hasRecordedAcceleratorStackQuiesce(ctx context.Context, inc *types.Incident) bool {
	if inc == nil {
		return false
	}
	c.pinnedEvidenceMu.Lock()
	pin, owned := c.pinnedEvidence[inc.ID]
	c.pinnedEvidenceMu.Unlock()
	if !owned || pin.node != inc.Target.Node {
		return false
	}
	controller, ok := c.platform.(platform.AcceleratorStackController)
	if !ok {
		return false
	}
	nodes, err := controller.QuiescedNodes(ctx)
	if err != nil {
		c.log.Warn("cannot verify accelerator-stack quiesce for compensating restore", "node", inc.Target.Node, "err", stepLogError(err))
		return false
	}
	for _, quiesced := range nodes {
		if quiesced == inc.Target.Node {
			return true
		}
	}
	return false
}

// stepWasSimulated reports the outcome, rather than merely the decision at
// admission. executeStep repeats the live DryRun check immediately before its
// side effect, so a step admitted just before a stop can become a no-op. The
// synthetic result prefix is controller-owned and is the same durable wording
// users see in the audit trail.
func (c *Controller) stepWasSimulated(ctx context.Context, inc *types.Incident, step *playbook.Step, result *types.ActionResult) bool {
	if result != nil && strings.HasPrefix(result.Output, types.DryRunPrefix) {
		return true
	}
	def, ok := action.ByWire(step.Action)
	return c.simulating(ctx, inc) && (!ok || !def.Compensating)
}

func (c *Controller) stepOutcome(ctx context.Context, inc *types.Incident, step *playbook.Step, result *types.ActionResult, err error) string {
	var notStarted stepNotStarted
	if result == nil && errors.As(err, &notStarted) {
		return auditStepNotStartedResult(step.Action)
	}
	if bundleScriptMissing(step, result) {
		return auditStepNotStartedResult(step.Action)
	}
	if result == nil || !result.OK {
		return auditStepOutcomeResult(step.Action, false, false)
	}
	return auditStepOutcomeResult(step.Action, c.stepWasSimulated(ctx, inc, step, result), true)
}

// pinnedSimulateKey carries ONE step's simulate-or-execute decision.
//
// The gate reloads in place, so reading it three times per step — once for the
// audit row, once to decide, once to label the metric — reads three different
// answers across a window that is the whole step, minutes for a reboot. Both
// disagreements were observable: a step dispatched for real while the operator
// flipped to DryRun mid-flight was counted as simulated, so the very counter
// used to confirm the stop had taken effect reported a real fleet change as a
// no-op; and the reverse flip made the audit say "simulating" for a step that
// then really rebooted a node, which the recovery report reads as
// observed-only. The audit trail is the only evidence a repair happened, and
// this made it lie about a destructive act.
//
// It mirrors how the engine and the runtime config are already pinned for the
// life of a step: decide once, at admission, and carry the decision.
type pinnedSimulateKey struct{}

// pinSimulate evaluates the decision once and returns it with a context that
// carries it to the step goroutine.
func (c *Controller) pinSimulate(ctx context.Context, inc *types.Incident) (context.Context, bool) {
	if pinned, ok := ctx.Value(pinnedSimulateKey{}).(bool); ok {
		return ctx, pinned
	}
	simulate := c.effectiveDryRun(ctx, inc)
	return context.WithValue(ctx, pinnedSimulateKey{}, simulate), simulate
}

// simulating reports this step's pinned decision, falling back to the live
// gate for callers outside a step (the janitor's own actuator calls).
func (c *Controller) simulating(ctx context.Context, inc *types.Incident) bool {
	if pinned, ok := ctx.Value(pinnedSimulateKey{}).(bool); ok {
		return pinned
	}
	return c.effectiveDryRun(ctx, inc)
}

// effectiveDryRun answers whether this step must be simulated, from the
// incident AND the gate that is live right now.
//
// inc.DryRun alone is not that answer. It is stamped once, in openIncidentTx,
// and never revisited — which was the only correct reading while configuration
// arrived by rolling the Deployment, because a mode change restarted the
// process and no incident outlived it. Configuration now reloads in place, so
// an operator who sets executionMode: DryRun to STOP damage changes what the
// gate says while every already-open incident keeps executing for real.
//
// That is bad on its own and worse in combination: the operator compiles the
// destructive node selector only for an Enabled install, so the same flip
// empties the selector, and an empty selector is read as "no confinement
// configured" and allowed. The documented way to stop a runaway remediation
// therefore removed the blast radius from every ladder already in flight — a
// step refused a second earlier for being outside spec.safety.
// destructiveExecution.nodeSelector became allowed on any node in the cluster.
//
// Reading the live gate here is monotonic toward safety. An incident opened in
// DryRun stays dry-run for life whatever the gate later says, which is the
// existing stamped-at-open guarantee and the direction worth keeping; an
// incident opened Enabled becomes a no-op the moment the operator asks for
// one, and resumes if they change their mind.
//
// Pause is already enforced, separately and earlier, by gate.Allow.
func (c *Controller) effectiveDryRun(ctx context.Context, inc *types.Incident) bool {
	if inc == nil || inc.DryRun {
		return true
	}
	limits := c.runtimeConfig(ctx).SafetyLimits
	if limits == nil {
		return true
	}
	return limits.DryRun
}

// executeStep dispatches a step to the platform, the actuator, verification,
// or notification. Dry-run incidents normally touch nothing. The sole
// exception is the compensating accelerator-stack restore: it reverses only a
// KubeNeuron-recorded quiesce, and simulating it could strand GPU monitoring
// off after the operator stopped new remediation.
func (c *Controller) executeStep(ctx context.Context, inc *types.Incident, step *playbook.Step) (*types.ActionResult, error) {
	timeout := effectiveStepTimeout(step)
	prepares := c.successorStep(ctx, inc, step)
	if prepares {
		// The step first waits for its successor, for at most the policy's
		// successor timeout, then does its own work in its own timeout.
		timeout += recoverymode.EffectiveSuccessorTimeout(c.incidentPolicy(ctx, inc).SuccessorTimeout)
	}
	// The agent gets the step's timeout; the controller waits slightly
	// longer. Given the same deadline the controller always wins the race
	// and reports "context deadline exceeded", throwing away the agent's
	// own diagnosis — on real hardware that turned "GPU 0 is still held by
	// nvidia-device-plugin(11621)" into a timeout with no cause named.
	var cancel context.CancelFunc
	if resumed, ok := resumedFrom(ctx); ok {
		// A resumed step's timeout counts from its original start. Past it,
		// the step ends as one that timed out; a result already queued is
		// still read.
		deadline := resumed.start.Add(timeout + agentResultGrace)
		if floor := time.Now().Add(agentResultGrace); resumed.done && deadline.Before(floor) {
			deadline = floor
		}
		ctx, cancel = context.WithDeadline(ctx, deadline)
	} else {
		ctx, cancel = context.WithTimeout(ctx, timeout+agentResultGrace)
	}
	defer cancel()
	// The reconciliation pass pins its decision so all of its preconditions use
	// one coherent configuration.  At the final side-effect boundary, however,
	// a newly installed DryRun may only make that decision safer: do not let a
	// goroutine that was admitted immediately before an emergency reload call a
	// controller-side platform operation after the stop succeeded.  This is
	// deliberately one-way.  A newly Enabled snapshot never makes an older
	// simulated pass live, which would reopen the selector/mode split this
	// snapshot design prevents.
	def, ok := action.ByWire(step.Action)
	if !ok {
		return nil, fmt.Errorf("unknown step action %q", step.Action)
	}
	// A resumed step whose action an agent took waits for that action's
	// result: the action ran or may have run, so it is not simulated.
	resumed, isResumed := resumedFrom(ctx)
	resumedTaken := isResumed && resumed.taken
	if !resumedTaken && (c.simulating(ctx, inc) || c.currentRuntimeDryRun()) &&
		(!def.Compensating || !c.hasRecordedAcceleratorStackQuiesce(ctx, inc)) {
		now := time.Now()
		output := fmt.Sprintf("DRY-RUN: would execute %s on %s", step.Action, inc.Target.Node)
		switch step.Action {
		case playbook.CheckpointWarningAction:
			output = "DRY-RUN: would warn the workloads on " + inc.Target.Node + " to checkpoint before the deadline the cloud announced"
		case "platform.cordon":
			if inc.Class == types.ClassCloudInterruption {
				output = "DRY-RUN: would cordon " + inc.Target.Node + " before the interruption the cloud announced"
			}
		}
		if prepares {
			output += ". " + successorApprovalNote(inc)
		}
		if def.Kind == action.KindPlatform {
			// A simulated disruption step may add a read-only projection of what
			// checkpoint coordination would have asked. It patches nothing, waits
			// for nothing, and counts nothing; see checkpointDryRunProjection.
			output += c.checkpointDryRunProjection(ctx, inc, def.Op, step)
		}
		return &types.ActionResult{
			ActionID:   actionID(inc),
			OK:         true,
			Output:     output,
			StartedAt:  now,
			FinishedAt: now,
		}, nil
	}
	switch def.Kind {
	case action.KindPlatform:
		return c.executePlatformStep(ctx, inc, def.Op, step)
	case action.KindAgent:
		return c.executeAgentStep(ctx, inc, def.Op, step)
	case action.KindVerify:
		return c.verifyStep(ctx, inc, step)
	case action.KindNotify:
		// Without a note there is nothing to say beyond "step <name> done",
		// which follows at once: the step sends no message of its own.
		note := strings.TrimSpace(step.Params["note"])
		if note == "" {
			return okResult(inc, ""), nil
		}
		// A stored note is sent again until a channel accepts it.
		notice := c.addNoticeAlone(ctx, inc, "step-note/"+actionID(inc), notify.NotifyEvent{
			Kind: notify.EventActionTaken, Incident: inc,
			Message: note,
		})
		if notice.id != 0 {
			_ = c.sendNotice(ctx, notice) // a later pass sends it if this fails
			return okResult(inc, step.Action+" notice recorded"), nil
		}
		if err := c.sendOnlyOnce(ctx, notice); err != nil {
			return nil, err
		}
		return okResult(inc, step.Action+" send requested"), nil
	default:
		return nil, fmt.Errorf("unknown step action %q", step.Action)
	}
}

// stepNotStarted is the error of a step that failed before its own action
// ran: the add-first wait for a replacement, which comes first.
type stepNotStarted struct{ err error }

func (e stepNotStarted) Error() string { return e.err.Error() }
func (e stepNotStarted) Unwrap() error { return e.err }

// currentRuntimeDryRun reads the currently installed snapshot without a
// context pin.  It is used only as the one-way last-mile stop in executeStep;
// normal planning and admission use the coherent snapshot carried by ctx.
func (c *Controller) currentRuntimeDryRun() bool {
	rc := c.runtime.Load()
	return rc == nil || rc.SafetyLimits == nil || rc.SafetyLimits.DryRun
}

// effectiveStepTimeout is the single timeout contract for both halves of an
// agent action.  The controller waits for this budget plus result grace, and
// the agent receives this exact budget in its queued Action.  Keeping the
// derivation here avoids a controller timing out a zero-timeout action while
// the agent continues it without a deadline.
func effectiveStepTimeout(step *playbook.Step) time.Duration {
	if step != nil && step.Timeout.Std() > 0 {
		return step.Timeout.Std()
	}
	return defaultStepTimeout
}

func (c *Controller) executePlatformStep(ctx context.Context, inc *types.Incident, op string, step *playbook.Step) (*types.ActionResult, error) {
	if c.platform == nil {
		return nil, fmt.Errorf("platform.%s: no platform configured", op)
	}
	if op == "checkpoint_warning" {
		return c.warnCheckpoint(ctx, inc)
	}
	node := inc.Target.Node
	reason := cordonReason(inc)
	// The checkpoint coordination pre-phase of the two disruption steps. It
	// runs inside this step's own goroutine and budget and changes nothing
	// about the disruption that follows: a workload that opted in is told and
	// given a bounded deadline, then drained or evicted exactly as before. Its
	// one error holds the step before anything was asked or disrupted. With the
	// policy disabled (the default) nobody is asked, and only a request from
	// before the switch-off is still waited for.
	if c.successorStep(ctx, inc, step) {
		if err := c.awaitSuccessor(ctx, inc, step.Name); err != nil {
			return nil, stepNotStarted{err}
		}
	}
	// The evict step works out its GPU workloads once, here, before the
	// pre-phase: the pods asked to checkpoint and the pods evicted come from
	// the same set, and a claim that cannot be read fails the step before
	// any pod is asked or evicted.
	var evictSet []platform.Workload
	if op == "evict_gpu_workload" {
		var err error
		if evictSet, err = c.gpuWorkloads(ctx, inc, node, step.Name); err != nil {
			return nil, err
		}
	}
	if _, err := c.coordinateCheckpoint(ctx, inc, step, op, evictSet); err != nil {
		return nil, stepNotStarted{err}
	}
	// Checkpoint coordination can wait long enough for native repair or a node
	// replacement. Re-read evidence after that wait, before any disruption.
	if err := c.requireCloudRecovery(ctx, inc, step); err != nil {
		return nil, err
	}

	switch op {
	case "cordon":
		if err := c.cordonForIncident(ctx, inc, node, reason); err != nil {
			return nil, err
		}
		return okResult(inc, "cordoned "+node), nil
	case "uncordon":
		return c.uncordonForIncident(ctx, inc, node, reason, step.Name)
	case "drain":
		err := c.platform.Drain(ctx, node, platform.DrainOptions{
			// The POD's own grace period, not ours.
			//
			// DeleteOptions.GracePeriodSeconds overrides the pod spec in both
			// directions, so passing a constant 30s SIGKILLed a job that
			// declared terminationGracePeriodSeconds: 600 precisely so it could
			// checkpoint on SIGTERM — the workload most likely to be running on
			// the GPU we are about to reset, and the one with the most to lose.
			//
			// The zero value means "do not override", and evictPod clamps it
			// to the step's own remaining budget so a tenant-declared period
			// cannot outlast the window the ladder has.
			GracePeriod: platform.DrainUsePodGracePeriod,
			Timeout:     step.Timeout.Std(),
			// force: a playbook author's answer to "what should happen when a
			// pod has no controller".
			//
			// Drain refuses such a node by default, because nothing would
			// reschedule that pod and kubectl refuses for the same reason. But
			// kubectl is typed by a human who can add --force; a remediation
			// ladder has nobody at that moment, so without a way to say it a
			// node carrying one transient `kubectl run` pod could never be
			// remediated at all — and that pod is often a debug shell somebody
			// left open on the very node that is failing.
			//
			// Off by default, and stated per step, so evicting somebody's
			// unmanaged work is a decision written down in a playbook rather
			// than a default nobody chose.
			Force: drainForce(step),
		})
		if err != nil {
			return nil, err
		}
		return okResult(inc, "drained "+node), nil
	case "quiesce_accelerator_stack":
		return c.quiesceAcceleratorStack(ctx, inc, step)
	case "restore_accelerator_stack":
		return c.restoreAcceleratorStackStep(ctx, inc, step)
	case "recycle_node":
		return c.recycleNodeStep(ctx, inc, false)
	case "replace_node":
		return c.recycleNodeStep(ctx, inc, true)
	case "evict_gpu_workload":
		var holders []platform.Workload
		for _, w := range evictSet {
			if w.UsesGPU {
				holders = append(holders, w)
			}
		}
		if len(holders) == 0 {
			// "evicted 0" used to read as success and let the ladder proceed
			// to a reset believing the device was clear. Say plainly that
			// nothing matched: either the node genuinely runs no accelerator
			// pods, or their resource name is one the matcher does not know —
			// and the operator must be able to tell those apart from the
			// audit trail alone.
			c.log.Info("evict_gpu_workload matched no accelerator workloads",
				"incident", inc.ID, "node", node, "pods_considered", len(evictSet))
			return okResult(inc, fmt.Sprintf(
				"no accelerator workloads to evict from %s (%d pods considered)", node, len(evictSet))), nil
		}
		// Pods are evicted from the set worked out before the pre-phase, and
		// only while they are still on the node as the same object: a pod
		// that left during the checkpoint wait, or was replaced by one with
		// its name, is not evicted, and a pod that arrived meanwhile is not
		// either.
		present, err := c.platform.NodeWorkloads(ctx, node)
		if err != nil {
			return nil, err
		}
		var evicted []platform.Workload
		for _, w := range stillPresent(holders, present) {
			if err := c.platform.EvictWorkload(ctx, w); err != nil {
				return nil, fmt.Errorf("evicting %s/%s: %w", w.Namespace, w.Name, err)
			}
			evicted = append(evicted, w)
			// Counted per workload and only after the eviction was accepted, so
			// the series is what the fleet actually lost rather than what the
			// step intended. Dry-run never reaches here (executeStep returns
			// earlier), which is why no DryRun guard is needed.
			metrics.WorkloadsEvicted.WithLabelValues(string(inc.Class)).Inc()
		}
		if len(evicted) == 0 {
			return okResult(inc, fmt.Sprintf(
				"the %d GPU workloads on %s left the node before the eviction", len(holders), node)), nil
		}
		// An accepted eviction is not a released device: the pod still runs
		// through its grace period, and the next step (a verify or a reset)
		// must not start while it holds the GPU. So the step waits, within its
		// timeout, until the evicted pods are gone, as Drain does.
		if err := c.platform.WaitWorkloadsGone(ctx, node, evicted); err != nil {
			return nil, err
		}
		return okResult(inc, fmt.Sprintf("evicted %d GPU workloads from %s", len(evicted), node)), nil
	default:
		return nil, fmt.Errorf("unknown platform action %q", op)
	}
}

// gpuWorkloads lists the node's workloads for the evict step with each one's
// GPU use resolved by resolveGPUClaims, which fails the step on a claim it
// cannot read: "no accelerator workloads" must not be said of a pod that may
// hold the GPU.
func (c *Controller) gpuWorkloads(ctx context.Context, inc *types.Incident, node, step string) ([]platform.Workload, error) {
	workloads, err := c.platform.NodeWorkloads(ctx, node)
	if err != nil {
		return nil, err
	}
	if _, err := c.resolveGPUClaims(ctx, inc, node, step, workloads, true); err != nil {
		return nil, err
	}
	return workloads, nil
}

// resolveGPUClaims is the one decision of whether a listed pod holds a GPU,
// shared by the evict step, its checkpoint request and the impact preview.
// The listing already counts a GPU resource request and a device volume
// (Workload.UsesGPU); a pod that holds its GPU through a Dynamic Resource
// Allocation claim shows it only in the claim, so the claims of a pod not
// already counted are read, one at a time, each read bounded by the platform
// (5 s). It sets UsesGPU in place.
//
// A claim that cannot be read fails the call when failClosed is set (the
// step). Otherwise (the preview) the pod is counted as holding a GPU and the
// returned map names it ("namespace/name") with the reason word of the first
// claim that could not be read; the API's error goes to the log only.
func (c *Controller) resolveGPUClaims(ctx context.Context, inc *types.Incident, node, reader string, workloads []platform.Workload, failClosed bool) (map[string]string, error) {
	var unreadable map[string]string
	for i := range workloads {
		w := &workloads[i]
		if w.UsesGPU || len(w.ResourceClaims)+len(w.UnrecordedClaims) == 0 {
			continue
		}
		holds, err := c.platform.ClaimsHoldGPU(ctx, *w)
		if err == nil {
			w.UsesGPU = holds
			continue
		}
		claimErr := &platform.ClaimReadError{Reason: "read-failed", Err: err}
		typed := errors.As(err, &claimErr)
		log := c.log
		if failClosed {
			log = log.With("step", reader)
			reader = "evict_gpu_workload"
		}
		log.Warn(reader+" could not read a resource claim",
			"incident", inc.ID, "node", node, "pod", w.Namespace+"/"+w.Name, "claim", claimErr.Claim, "error", stepLogError(claimErr.Err))
		if failClosed && !typed {
			return nil, fmt.Errorf("cannot tell whether pod %s/%s holds a GPU: its resource claims could not be read (%s); nothing was evicted",
				w.Namespace, w.Name, claimErr.Reason)
		}
		if failClosed {
			return nil, fmt.Errorf("cannot tell whether pod %s/%s holds a GPU: its resource claim %q could not be read (%s); nothing was evicted",
				w.Namespace, w.Name, claimErr.Claim, claimErr.Reason)
		}
		w.UsesGPU = true
		if unreadable == nil {
			unreadable = map[string]string{}
		}
		unreadable[w.Namespace+"/"+w.Name] = claimErr.Reason
	}
	return unreadable, nil
}

// claimNote is the audit wording for the pods resolveGPUClaims counted as
// GPU holders because a claim of theirs could not be read: KubeNeuron's own
// text, the reason word only, in name order and bounded as the other audit
// lists are (checkpointJoin). Empty when there are none.
func claimNote(unreadable map[string]string) string {
	if len(unreadable) == 0 {
		return ""
	}
	pods := make([]string, 0, len(unreadable))
	for pod, reason := range unreadable {
		pods = append(pods, pod+" ("+reason+")")
	}
	return "; counted as using a GPU because a resource claim could not be read: " + checkpointJoin(pods)
}

// stillPresent keeps the workloads of set that present still lists as the
// same object: the same namespace and name, and the same UID where both carry
// one.
func stillPresent(set, present []platform.Workload) []platform.Workload {
	out := make([]platform.Workload, 0, len(set))
	for _, w := range set {
		for _, p := range present {
			if p.Namespace == w.Namespace && p.Name == w.Name && (w.UID == "" || p.UID == "" || p.UID == w.UID) {
				out = append(out, w)
				break
			}
		}
	}
	return out
}

// drainForce reads a drain step's params.force. It is the one reading of that
// key, shared by the drain itself and by the checkpoint pre-phase that
// predicts what the drain will evict, so the two can never disagree.
// Validate rejects an unparseable value at load, so the parse error here is
// only reachable for an absent key: that is the default, and the default is
// off.
func drainForce(step *playbook.Step) bool {
	if step == nil {
		return false
	}
	v, _ := strconv.ParseBool(step.Params["force"])
	return v
}

// cordonForIncident takes this incident's own hold on the node.
//
// A node has many GPUs and an incident is per (target, class), so two
// remediations can be working two GPUs of one machine at once. Platforms that
// can count holders take the incident ID and add it to the node's owner set;
// the rest keep the single-owner behaviour, which is all they ever had and is
// correct for one remediation at a time.
func (c *Controller) cordonForIncident(ctx context.Context, inc *types.Incident, node, reason string) error {
	// No capability check and no fallback. Counting holders is part of
	// platform.Platform now, so a platform that cannot do it does not compile;
	// the type assertion this used to make was a silent path back to the
	// single-owner behaviour whose P0 the counting exists to prevent.
	return c.platform.CordonForOwner(ctx, node, inc.ID, reason)
}

// uncordonForIncident drops this incident's hold and returns the node to service
// only if no other remediation still holds it.
//
// The unguarded release is what this replaces, and it was a P0: two incidents on
// two GPUs of one node both cordoned it, and whichever finished first uncordoned
// the machine outright. The scheduler then put tenant work onto a node whose
// other GPU was about to be reset, and the restore ran from whatever snapshot
// survived the second cordon — which could clear a human's own `kubectl cordon`
// and their karpenter.sh/do-not-disrupt pin.
//
// A step that hands its hold back while somebody else keeps the node cordoned
// has done its whole job, so this succeeds and says what happened rather than
// failing a playbook that has nothing left to do.
func (c *Controller) uncordonForIncident(ctx context.Context, inc *types.Incident, node, reason, step string) (*types.ActionResult, error) {
	// Both names this incident may be recorded under: its own ID, and — for a
	// cordon it placed before the upgrade that introduced owner sets — the reason
	// that build wrote instead of an owner.
	//
	// No fallback to the unguarded Uncordon: releasing a node without knowing
	// who else holds it is the P0 this replaced, and counting holders is now
	// part of platform.Platform rather than a capability a platform may lack.
	released, remaining, err := c.platform.ReleaseCordonOwners(ctx, node,
		[]string{inc.ID, platform.LegacyCordonOwner(reason)})
	if err != nil {
		// The API server's answer can be an admission policy's own message,
		// so it goes to the controller log only; the step fails in
		// KubeNeuron's words. Only a write the API answered and did not take
		// leaves the node cordoned for certain: one that got no answer may
		// have landed, so the log line claims neither.
		c.log.Warn("releasing this incident's cordon failed",
			"incident", inc.ID, "node", node, "step", step, "err", stepLogError(err))
		if errors.Is(err, platform.ErrNodeChangeRefused) {
			return nil, nodeStaysCordoned{node: node}
		}
		return nil, uncordonUnfinished{node: node}
	}
	if released {
		return okResult(inc, "uncordoned "+node), nil
	}
	if remaining == 0 {
		// Nothing of this incident's was on the node and nobody else holds it
		// either: a replayed step, or a cordon a human or the janitor has since
		// taken off. There is nothing to do and nothing to fail.
		return okResult(inc, "no cordon of this incident's left to release on "+node), nil
	}
	// Other remediations hold the node. The platform gives this answer both
	// when it took this incident's hold off and when the incident held none
	// (the janitor or a replayed step took it off), so the text says only
	// what is true in both cases.
	c.log.Info("this incident holds no cordon on a node other remediations still hold",
		"incident", inc.ID, "node", node, "remaining_holders", remaining)
	return okResult(inc, fmt.Sprintf(
		"this incident holds no cordon on %s now; %d other remediation(s) still hold it, so it stays cordoned",
		node, remaining)), nil
}

// errNodeStaysCordoned marks an uncordon step that could not release the
// cordon: the node is still out of service.
var errNodeStaysCordoned = errors.New("the node could not be uncordoned and stays cordoned")

// nodeStaysCordoned is the error of such a step. It names the node and
// nothing else: what the API server answered is in the controller log.
type nodeStaysCordoned struct{ node string }

func (e nodeStaysCordoned) Error() string {
	return "node " + e.node + " could not be uncordoned and stays cordoned"
}

func (e nodeStaysCordoned) Is(target error) bool { return target == errNodeStaysCordoned }

// errUncordonUnfinished marks an uncordon step whose release got no answer: a
// failed read, a timeout or a server error. The write may have landed, so it
// only says that the node may still be cordoned.
var errUncordonUnfinished = errors.New("the uncordon of the node was not confirmed; the node may still be cordoned")

// uncordonUnfinished is the error of such a step. Like nodeStaysCordoned, it
// names the node and nothing else.
type uncordonUnfinished struct{ node string }

func (e uncordonUnfinished) Error() string {
	return "the uncordon of node " + e.node + " was not confirmed; the node may still be cordoned"
}

func (e uncordonUnfinished) Is(target error) bool { return target == errUncordonUnfinished }

func (c *Controller) executeAgentStep(ctx context.Context, inc *types.Incident, op string, step *playbook.Step) (*types.ActionResult, error) {
	if c.actuator == nil {
		return nil, fmt.Errorf("agent.%s: no actuator configured", op)
	}
	// A capability-gated agent action (today only agent.gpu_reset, which the
	// NVIDIA adapter advertises as a physical-device capability) must clear its
	// runtime evidence gate before the action is assembled or dispatched: a
	// report is merely evidence, and a missing, stale, profile-mismatched,
	// partitioned, or wrong-device report must never reach the executor. The
	// gate is selected by the registry, not a hard-coded string. Dry-run returns
	// above, so normal planning stays observable without fabricating a
	// capability.
	// A resumed step's action was queued after the gate cleared it.
	r, resumed := resumedFrom(ctx)
	if resumed && r.leaseEnded {
		// Failed, as for a lease that ends on a paused node.
		if sideEffectOnTheAgent(step.Action) {
			return nil, fmt.Errorf("%w (%s): %w", errDeviceOutcomeUnknown, step.Action, errRestartHeldLeaseEnded)
		}
		return nil, errRestartHeldLeaseEnded
	}
	if def, ok := action.ByWire(step.Action); ok && !resumed && def.CapabilityGate == action.CapabilityNVIDIAReset {
		if err := c.allowNVIDIAReset(ctx, inc, inc.Target); err != nil {
			return nil, fmt.Errorf("%s: accelerator capability gate: %w", step.Action, err)
		}
	}
	node, err := c.nodeFor(ctx, inc.Target.Node)
	if err != nil {
		return nil, err
	}
	params := map[string]string{}
	for k, v := range step.Params {
		params[k] = v
	}
	if inc.Target.GPUUUID != "" {
		params["gpu_uuid"] = inc.Target.GPUUUID
		params["gpu_index"] = strconv.Itoa(inc.Target.GPUIndex)
	}
	if op == string(types.ActionQuiesceAcceleratorHost) || op == string(types.ActionRestoreAcceleratorHost) {
		// Host state is node-wide and has to survive a controller restart, so both
		// normal playbook restoration and janitor recovery use the same durable key.
		params["host_state_key"] = inc.Target.Node
	}
	if op == "reboot" && node.BootID != "" {
		// The executor's idempotency guard: a retry after the node already
		// rebooted (boot ID changed) succeeds without bouncing it again.
		params["boot_id"] = node.BootID
	}
	execCtx := ctx
	if op != string(types.ActionRestoreAcceleratorHost) {
		// A node paused while the step waits stops the wait for an action no
		// agent holds; the step is walked back and its action withdrawn.
		execCtx = actuator.WithHold(ctx, func(node string) bool { return c.nodePauseHolds(ctx, node) })
	}
	result, err := c.actuator.Execute(execCtx, node, types.Action{
		ID:         actionID(inc),
		IncidentID: inc.ID,
		Type:       types.ActionType(op),
		Params:     params,
		Timeout:    effectiveStepTimeout(step),
	})
	if errors.Is(err, actuator.ErrLeaseEnded) {
		// The step fails: asking for it again would ask a person to approve
		// a step whose action is not given out again.
		err = fmt.Errorf("%w: %w", errNodePausedLeaseEnded, err)
		if sideEffectOnTheAgent(step.Action) {
			// As for any device action whose agent did not answer.
			return nil, fmt.Errorf("%w (%s): %w", errDeviceOutcomeUnknown, step.Action, err)
		}
		return nil, err
	}
	if errors.Is(err, actuator.ErrHeld) {
		// No agent took the action.
		return nil, fmt.Errorf("%w: %w", errNodePaused, err)
	}
	if err != nil {
		// The agent's refusal code is its claim that the step did not start,
		// so the device or the node is as it was. Without one, a failure may
		// have come after the side effect, or from no answer of the agent at
		// all.
		// A queued action that is not this step's was not sent: the node is
		// as it was, and the ladder goes on.
		if errors.Is(err, actuator.ErrStoredActionDiffers) {
			return nil, err
		}
		if sideEffectOnTheAgent(step.Action) && !refusedBeforeStart(result) {
			return nil, fmt.Errorf("%w (%s): %w", errDeviceOutcomeUnknown, step.Action, err)
		}
		// The agent actuator returns the agent's own result with the error of
		// a step the agent failed. Its refusal code says why the step did not
		// run, so it is passed on with the error.
		return result, err
	}
	if !result.OK {
		return result, agentStepError{op: op, detail: firstNonBlank(result.Error, "no detail")}
	}
	return result, nil
}

// refusedBeforeStart reports whether the agent refused the action with a code
// this build knows: an answer that the action did not start.
func refusedBeforeStart(result *types.ActionResult) bool {
	return result != nil && types.KnownRefusal(result.Refusal)
}

// sideEffectOnTheAgent reports whether the step is a guarded side effect
// the agent performs, whose failure without a refusal code leaves its outcome
// unknown: a device step, or a reboot, which may be under way though its
// command failed.
func sideEffectOnTheAgent(wire string) bool {
	device, guarded := repairStepScope(wire)
	return guarded && (device || wire == "agent.reboot")
}

// nextPlaybookAvoidsTheAgent reports whether the incident may escalate, and
// to a playbook none of whose steps the node's agent executes.
func (c *Controller) nextPlaybookAvoidsTheAgent(ctx context.Context, inc *types.Incident) bool {
	if inc.Attempt >= maxEscalationAttempts {
		return false
	}
	next, ok := c.runtimeConfig(ctx).Engine.Escalation(inc.Playbook)
	if !ok || len(next.Steps) == 0 {
		return false
	}
	for _, step := range next.Steps {
		if def, ok := action.ByWire(step.Action); !ok || def.Kind == action.KindAgent {
			return false
		}
	}
	return true
}

// outcomeUnknownHandover is the handover for such a step whose outcome is
// unknown. Where the agent on the node does not start for refusal (see
// nodeAgentRefusal), it says so as why, and what to check first.
func outcomeUnknownHandover(inc *types.Incident, step *playbook.Step, err error, refusal string) handover {
	ran := "."
	cause := inventory.StartRefusalCause(refusal)
	if cause != "" {
		ran = ": the agent there does not start because " + cause + "."
	}
	h := handover{
		What:        fmt.Sprintf("KubeNeuron requested %s on a device of node %s but cannot confirm whether it ran%s", step.Action, inc.Target.Node, ran),
		Check:       "Before anything is repeated, compare the action in the incident history with the actual state of the device on that node. Then run",
		Command:     resolveCommand(inc.ID),
		auditParams: map[string]string{"cause": "step " + step.Name + " outcome unknown: " + failedStepResult(err)},
	}
	if step.Action == "agent.reboot" {
		h.What = fmt.Sprintf("KubeNeuron asked the agent to reboot node %s in step %s but cannot confirm whether the reboot ran%s The next step was not run, and KubeNeuron starts no other repair on this node until you resolve this incident or the node comes back with a new boot ID.", inc.Target.Node, step.Name, ran)
		h.Check = "Check whether the node rebooted and whether it is Ready. After you handle it, run"
	}
	if cause != "" {
		h.Check = inventory.StartRefusalIncidentAdvice(refusal) + ". " + h.Check
	}
	return h
}

// resetEvidenceHandover is the handover for a reset step held past the
// deadline because the device information it needs did not come from the
// node. Where the agent there does not start for refusal (see
// nodeAgentRefusal), it says that instead, and what to check.
func resetEvidenceHandover(inc *types.Incident, step *playbook.Step, err error, refusal string) handover {
	h := handover{
		What:        fmt.Sprintf("KubeNeuron did not start the reset in step %s: before the deadline it did not get the device information it needs from node %s.", step.Name, inc.Target.Node),
		Check:       "Check that the KubeNeuron agent on the node is running and reports the device, and whether earlier steps of this incident left the node cordoned or drained. After you handle the device by hand, run",
		Command:     resolveCommand(inc.ID),
		auditParams: map[string]string{"cause": "accelerator reset evidence still unavailable past the evidence deadline: " + failedStepResult(err)},
	}
	if cause := inventory.StartRefusalCause(refusal); cause != "" {
		h.What = fmt.Sprintf("KubeNeuron did not run step %s on node %s: the agent there does not start because %s.", step.Name, inc.Target.Node, cause)
		h.Check = inventory.StartRefusalIncidentAdvice(refusal) + ". Check whether earlier steps of this incident left the node cordoned or drained. After you handle the device by hand, run"
	}
	return h
}

// agentStepRefusal is the handover for such a step the agent refused before
// it started.
func agentStepRefusal(inc *types.Incident, step *playbook.Step, result *types.ActionResult) (handover, bool) {
	if !sideEffectOnTheAgent(step.Action) || !refusedBeforeStart(result) {
		return handover{}, false
	}
	why := "a check on the node did not pass; the step's entry in the incident history names it"
	if result.Refusal == types.RefusalNotIdle {
		why = "processes still use the GPU, and the step would have ended them"
	}
	if step.Action == "agent.reboot" {
		return handover{
			What: fmt.Sprintf("KubeNeuron stopped after step %s on node %s: the agent did not start the reboot because %s. This step did not reboot the node, and the next, more disruptive step was not run.",
				step.Name, inc.Target.Node, why),
			Check:   "Check the node and whether earlier steps of this incident left it cordoned or drained. After you handle it, run",
			Command: resolveCommand(inc.ID),
		}, true
	}
	return handover{
		What: fmt.Sprintf("KubeNeuron stopped after step %s on node %s: the agent did not start it because %s. This step did not change the device, and the next, more disruptive step was not run.",
			step.Name, inc.Target.Node, why),
		Check:   "Check the device and what runs on it, and whether earlier steps of this incident left the node cordoned or drained. After you handle it, run",
		Command: resolveCommand(inc.ID),
	}, true
}

// escalate switches the incident to the failure-escalation playbook, or
// quarantines it when the ladder is exhausted.
func (c *Controller) escalate(ctx context.Context, inc *types.Incident, reason failure) error {
	return c.escalateAfterStep(ctx, inc, reason, false)
}

// escalateAfterStep keeps the classified reason in the audit's detail; the result
// and the channels get only its own sentence.
func (c *Controller) escalateAfterStep(ctx context.Context, inc *types.Incident, reason failure, completed bool) error {
	next, h := c.escalation(ctx, inc, reason)
	if next == nil {
		return c.quarantineAfterStep(ctx, inc, h, completed)
	}
	return c.escalateTo(ctx, inc, reason, next, completed)
}

// escalation chooses the next playbook or the hand-over at the end of
// the ladder without changing the incident.
func (c *Controller) escalation(ctx context.Context, inc *types.Incident, reason failure) (*playbook.Playbook, handover) {
	if inc.Attempt >= maxEscalationAttempts {
		// The ladder has climbed as far as it is allowed to on its own. Fail
		// closed to a human instead of continuing to drive destructive rungs.
		// The limit includes rehearsals and restarts. Mention dry runs only
		// when the history, including the step about to be saved, shows them.
		what := "KubeNeuron stopped at the playbook attempt limit."
		if trail, err := c.decisionTrail(ctx, inc.ID); err == nil {
			steps := recordedSteps(append(trail, pendingStepEntries(ctx, inc)...))
			if steps.simulated && !steps.needsCheck() {
				what += " All recorded steps were dry runs."
			}
		}
		return nil, c.ladderEnd(ctx, inc, reason,
			handover{
				What:        what,
				Check:       "Review the steps recorded in this incident and check whether the affected node still needs repair. Then run",
				Command:     resolveCommand(inc.ID),
				auditParams: map[string]string{"cause": reason.cause()},
			})
	}
	next, ok := c.runtimeConfig(ctx).Engine.Escalation(inc.Playbook)
	if !ok {
		return nil, c.ladderEnd(ctx, inc, reason, handover{
			What:        fmt.Sprintf("KubeNeuron could not continue the repair: no next playbook is configured after playbook %s.", inc.Playbook),
			Check:       "Review the last step in the incident and check whether the affected node needs further repair. Then run",
			Command:     resolveCommand(inc.ID),
			auditParams: map[string]string{"cause": reason.cause()},
		})
	}
	return next, handover{}
}

func (c *Controller) escalateTo(ctx context.Context, inc *types.Incident, reason failure, next *playbook.Playbook, completed bool) error {
	previous := inc.Playbook
	inc.Playbook = next.Name
	inc.StepIndex = 0
	nctx, notice := withNotice(ctx, inc, types.StateEvaluating, notify.NotifyEvent{
		Kind: notify.EventActionTaken, Incident: inc,
		Message: fmt.Sprintf("escalated to playbook %s: %s", next.Name, reason.withDetails(inc.ID)),
	})
	if err := c.beginAttempt(nctx, inc, escalateAction, fmt.Sprintf("%s%s%s -> %s", reason.said, escalatingText, previous, next.Name),
		withDetail(nil, reason.auditDetail), completed); err != nil {
		return err
	}
	// Counted once written: a refused write, as when the incident changed
	// after this pass read it, escalated nothing.
	metrics.EscalationsTotal.Inc()
	return c.sendNotice(ctx, notice)
}

// escalateAction, quiesceAgainAction and startAgainAction are the actions of the
// rows that begin an attempt: the next playbook of the ladder, the return to the
// quiesce step, and the return to the first step after a simulation.
const (
	escalateAction     = auditrows.EscalateAction
	escalatingText     = auditrows.EscalatingText
	quiesceAgainAction = auditrows.QuiesceAgainAction
	quiesceAgainResult = auditrows.QuiesceAgainResult
	startAgainAction   = auditrows.StartAgainAction
	startAgainResult   = auditrows.StartAgainResult
)

// beginAttempt raises the attempt number of inc and stores inc and the row that
// begins the attempt in one transaction. Nothing else raises that number, so
// the trail has a row between the steps of two attempts, and firstStepStart
// stops there. An escalation goes to EVALUATING, and so does a return to the first
// step from VERIFYING; any other return keeps the state.
func (c *Controller) beginAttempt(ctx context.Context, inc *types.Incident, action, result string, params map[string]string, completed bool) error {
	inc.Attempt++
	result += attemptSuffix(inc.Attempt)
	if action == escalateAction || inc.State == types.StateVerifying {
		return c.transitionWithRepairStep(ctx, inc, types.StateEvaluating, "system", action, result, params, "", completed)
	}
	return c.store.WithTx(ctx, func(tx store.Tx) error {
		if err := tx.UpdateIncident(ctx, inc); err != nil {
			return err
		}
		return tx.AppendAudit(ctx, &types.AuditEntry{
			IncidentID: inc.ID, Time: inc.StateChangedAt, FromState: inc.State, ToState: inc.State,
			Actor: "system", Action: action, Params: params, Result: result, DryRun: inc.DryRun,
		})
	})
}

// beginsAttempt reports whether e is a row of beginAttempt.
func beginsAttempt(e *types.AuditEntry) bool {
	return auditRow(e).Escalates() || auditRow(e).ReturnsToQuiesce() || auditRow(e).StartsAgain()
}

// beginsAttemptNumber reports whether e is the row that began the given attempt.
// Releases up to v1.0.0-rc.2 ended the row of an escalation in the same way.
func beginsAttemptNumber(e *types.AuditEntry, attempt int) bool {
	return beginsAttempt(e) && strings.HasSuffix(e.Result, attemptSuffix(attempt))
}

// attemptSuffix ends the text of the row that begins the given attempt.
func attemptSuffix(attempt int) string {
	return fmt.Sprintf(" (attempt %d)", attempt)
}

// ladderEnd is h, the handover where the ladder ends, unless the cloud
// refused the failed step's successor and no action of the incident ran:
// then it is the handover that says no step of the incident acted on the
// node, with h's audit.
// While a removal of the node's machine is past its plan and not settled,
// it gives the settlement command: a plain resolve would leave the removal
// open and the node's repair claimed.
func (c *Controller) ladderEnd(ctx context.Context, inc *types.Incident, reason failure, h handover) handover {
	if reason.signalRecurred {
		h.What = "The signal came back during the quiet window. " + h.What
	}
	if reason.mutationOutcome != "" {
		h.What += " " + reason.mutationOutcome + "."
	}
	if reason.cloudDiagnosticLogged {
		h.Check = "See the controller log for the full provider message. " + h.Check
	}
	if rec := inc.RemoveFirst; rec.Open() && rec.Phase != cloud.RemoveFirstPlanned {
		h.Check = fmt.Sprintf("KubeNeuron has not confirmed that the removal of node %s from pool %s completed: check the original machine and the size of the pool before you act on the node. ", inc.Target.Node, rec.Pool) + h.Check
		h.Command = settlementCommand(inc.ID)
	}
	if reason.denied == nil {
		return h
	}
	trail, err := c.decisionTrail(ctx, inc.ID)
	if err != nil {
		c.log.Warn("reading the audit trail for the handover failed", "incident", inc.ID, "step", c.stepForLog(ctx, inc, "platform.replace_node"), "err", stepLogError(err))
		return h
	}
	// The outcome of the step that failed is not written yet: the handover's
	// transition writes it.
	trail = append(trail, pendingStepEntries(ctx, inc)...)
	if repairRan(trail) {
		return h
	}
	denied := deniedSuccessorHandover(inc, *reason.denied)
	denied.auditParams = h.auditParams
	return denied
}

// withdrawQueuedActions cancels, in the transaction of a transition that
// leaves the step, the incident's actions no agent holds: never taken, or
// taken by an agent whose lease ended without an answer. A superseded ladder
// rung can then never be run later by a slow agent. An action an agent still
// holds is left to finish or expire; the claim gives none of the incident's
// actions while it is out of EXECUTING, and once the incident runs another
// step, the claim withdraws such an action after its lease ended instead of
// giving it again. Each withdrawn action gets its own audit entry.
func withdrawQueuedActions(ctx context.Context, tx store.Tx, fresh *types.Incident, to types.IncidentState, now time.Time) error {
	cancelled, err := tx.CancelUnclaimedActionsForIncident(ctx, fresh.ID)
	if err != nil || len(cancelled) == 0 {
		return err
	}
	step := ""
	if fresh.State == types.StateExecuting {
		trail, err := tx.AuditTrail(ctx, fresh.ID)
		if err != nil {
			return err
		}
		step = startedStepName(trail)
	}
	current := actionID(fresh)
	for _, a := range cancelled {
		params := map[string]string{"action_id": a.ID, "action": string(a.Type)}
		of := "of an earlier step"
		if a.ID == current && step != "" {
			of, params["step"] = "of step "+step, step
		}
		result := store.WithdrawnActionResult(a.ID, a.Type, of, a.Taken)
		if err := tx.AppendAudit(ctx, &types.AuditEntry{
			IncidentID: fresh.ID, Time: now,
			FromState: to, ToState: to,
			Actor: "system", Action: "withdraw-action",
			Params: params,
			Result: result, DryRun: fresh.DryRun,
		}); err != nil {
			return err
		}
	}
	return nil
}

// startedStepName is the name of the step the trail last started.
func startedStepName(trail []*types.AuditEntry) string {
	for i := len(trail) - 1; i >= 0; i-- {
		if e := trail[i]; e.ToState == types.StateExecuting && e.FromState != types.StateExecuting {
			return e.Action
		}
	}
	return ""
}

// quarantine fails the incident closed to NEEDS_HUMAN.
func (c *Controller) quarantine(ctx context.Context, inc *types.Incident, reason handover) error {
	return c.quarantineAfterStep(ctx, inc, reason, false)
}

func (c *Controller) quarantineAfterStep(ctx context.Context, inc *types.Incident, reason handover, completed bool) error {
	_, err := c.tryQuarantine(ctx, inc, reason, completed)
	return err
}

// tryQuarantine reports whether the hand-over was written. A publication
// hold is not an error, but callers must leave dependent records open.
func (c *Controller) tryQuarantine(ctx context.Context, inc *types.Incident, reason handover, completed bool) (written bool, err error) {
	reason = c.withRemovingSignals(ctx, inc, reason)
	nctx, notice := withNotice(ctx, inc, types.StateNeedsHuman, notify.NotifyEvent{
		Kind: notify.EventNeedsHuman, Incident: inc,
		Message: reason.message(),
	})
	// Publication can change while preparing the handover, including
	// during the audit lookup. A step already running must still
	// record its outcome if the publication changes.
	step, _ := ctx.Value(stepHandoverKey{}).(*playbook.Step)
	if step != nil && (inc.State == types.StateEvaluating || inc.State == types.StateAwaitingApproval) {
		nctx = c.withDecisionNodeContext(c.changeNodeContext(nctx, inc, inc.State, "quarantine"), inc.Target.Node)
		if c.holdForConfig(nctx, inc, step, nil) {
			return false, nil
		}
	}
	if err := c.handOver(nctx, inc, "system", "quarantine", reason, completed); err != nil {
		return false, err
	}
	return true, c.sendNotice(ctx, notice)
}

// holdOnPausedNode moves a step held on a paused node to EVALUATING, where it
// is evaluated again once the pause is lifted; the transition withdraws its
// action.
func (c *Controller) holdOnPausedNode(ctx context.Context, inc *types.Incident, step *playbook.Step, err error) {
	if holdErr := c.transition(ctx, inc, types.StateEvaluating, "system", step.Name, errNodePaused.Error(), withDetail(step.Params, stepFailureDetail(err))); holdErr != nil {
		c.log.Error("node pause hold transition failed", "incident", inc.ID, "err", stepLogError(holdErr))
	}
}

// actionID is deterministic per (incident, step, attempt) so replays after a
// controller restart are idempotent (executors cache completed IDs).
func actionID(inc *types.Incident) string {
	return store.IncidentActionID(inc.ID, inc.StepIndex, inc.Attempt)
}

func okResult(inc *types.Incident, output string) *types.ActionResult {
	now := time.Now()
	return &types.ActionResult{
		ActionID:   actionID(inc),
		OK:         true,
		Output:     output,
		StartedAt:  now,
		FinishedAt: now,
	}
}

func repairStepScope(wire string) (device, guarded bool) {
	def, ok := action.ByWire(wire)
	if !ok {
		return false, false
	}
	if def.Scope == action.ScopeGPU {
		return true, def.Destructive || def.AgentDestructive
	}
	switch wire {
	case "platform.drain", "platform.replace_node", "platform.recycle_node", "agent.reboot":
		return false, true
	}
	return false, false
}

// withDetail copies params and sets types.AuditDetailParam even when
// detail is empty. The key tells ordinary readers they can show the result.
func withDetail(params map[string]string, detail string) map[string]string {
	out := make(map[string]string, len(params)+1)
	for k, v := range params {
		out[k] = v
	}
	out[types.AuditDetailParam] = detail
	return out
}

// failedStepResult is what the audit's result says of a step's error:
// KubeNeuron's own sentence for it, with no dependency text in the detail.
func failedStepResult(err error) string {
	var stopped *platform.DrainStopped
	if errors.As(err, &stopped) {
		return errorKind(err) + ": " + stopped.Result
	}
	if why := errorKind(err); why != "" {
		return why
	}
	return "the step returned an error"
}
