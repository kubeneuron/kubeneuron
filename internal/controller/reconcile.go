// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/action"
	"github.com/kubeneuron/kubeneuron/internal/approval"
	"github.com/kubeneuron/kubeneuron/internal/auditrows"
	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/resizediff"
	"github.com/kubeneuron/kubeneuron/internal/detect"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/spoken"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// This file is the state walk: the reconcile tick, the per-state advance
// functions, the approval request/decision protocol, verification, and the
// transactional transition every state change goes through. Its seams live
// beside it: gate admission and confinement in admission.go, step execution
// in execution.go, node resolution in noderesolution.go.

// Default timings; SetTimings overrides them from configs/policies.yaml.
const (
	defaultVerifyQuietWindow = 10 * time.Minute
	defaultApprovalTTL       = 12 * time.Hour
	defaultObserveWindow     = 24 * time.Hour
	defaultReconcileInterval = 10 * time.Second
	// agentResultGrace is how much longer the controller waits than the agent's
	// own action budget, so a failing action's reason survives the deadline.
	// The store sizes the action lease with the same value — see
	// types.AgentResultGrace — because a controller willing to hear an answer
	// the store will refuse to accept is worse than not waiting at all.
	agentResultGrace = types.AgentResultGrace
	// defaultStepTimeout bounds a step whose playbook declares no timeout. It is
	// generous — a drain or a reboot can legitimately take many minutes — because
	// its job is not pacing but leak prevention: without any bound, a step whose
	// agent never answers holds its goroutine, inFlight mark, and gate slot until
	// the controller restarts.
	defaultStepTimeout = 30 * time.Minute
	// maxEscalationAttempts caps how many times one incident may climb its
	// escalation ladder before it fails closed to NEEDS_HUMAN. inc.Attempt is
	// bumped once per escalation, so this bounds a persistent fault that keeps
	// re-failing each rung: past the cap a human decides, rather than the
	// destructive ladder repeating at reconcile speed. Cyclic ladders are
	// already rejected at compile/load; this is the runtime backstop for a long
	// (but acyclic) ladder and for an engine assembled without that validation.
	maxEscalationAttempts = 8
)

// SetTimings configures the verification quiet window and the approval TTL.
// Zero values keep the current setting.
func (c *Controller) SetTimings(verifyQuiet, approvalTTL time.Duration) {
	c.mutateRuntimeConfig(func(rc *RuntimeConfig) {
		if verifyQuiet > 0 {
			rc.VerifyQuiet = verifyQuiet
		}
		if approvalTTL > 0 {
			rc.ApprovalTTL = approvalTTL
		}
	})
}

// reconcile advances every non-terminal incident one step. Long-running
// steps execute in per-incident goroutines guarded by the inFlight set, so
// a 30-minute drain never blocks the other incidents.
func (c *Controller) reconcile(ctx context.Context) {
	defer func(start time.Time) {
		metrics.ReconcileSeconds.Observe(time.Since(start).Seconds())
	}(time.Now())
	c.facts.beginWithTurns(&c.turns)
	defer c.facts.end()
	c.turns.begin()
	defer c.turns.end()
	c.recountGate(ctx)
	c.sweepSuccessors(ctx)
	c.sweepPoolSizes(ctx)
	c.sweepNotices(ctx)
	plans, finish := c.collectRemoveFirst(ctx)
	incidents, err := c.store.ListIncidents(ctx, store.IncidentFilter{
		States: []types.IncidentState{
			types.StateOpen, types.StateObserving, types.StateEvaluating,
			types.StateAwaitingApproval, types.StateExecuting, types.StateVerifying,
		},
	})
	if err != nil {
		c.log.Error("reconcile: listing incidents failed", "err", err)
		c.checkDue(ctx, nil, plans)
		finish()
		return
	}
	c.facts.current().keep(incidents)
	held := map[string]bool{}
	for _, inc := range incidents {
		if inc.State == types.StateEvaluating || inc.State == types.StateAwaitingApproval {
			held[inc.ID] = true
		}
	}
	c.holds.keep(held)
	c.turns.keep(held)
	through := c.checkDue(ctx, incidents, plans)
	finish()
	c.turns.chooseStarter()
	for _, inc := range incidents {
		if !through[inc.ID] && !c.isInFlight(inc.ID) {
			c.advanceOne(ctx, inc)
		}
	}
	c.turns.walkedAll()
	// Health-check completion is a read of the existing durable action queue;
	// it never dispatches a new action.  Keeping it in the controller tick
	// means agent loss, safety-stop cancellation and timeout survive process
	// restart just like incident reconciliation does.
	if c.operations != nil {
		if err := c.operations.ReconcileHealthChecks(ctx); err != nil {
			c.log.Error("reconcile: health checks", "err", err)
		}
		if err := c.operations.ReconcileAutonomy(ctx); err != nil {
			c.log.Error("reconcile: autonomy plans", "err", err)
		}
	}
}

// advanceOne advances one incident of a pass.
func (c *Controller) advanceOne(ctx context.Context, inc *types.Incident) {
	// The state this pass read: a refused transition has already moved
	// inc.State in memory. The step this starts owns inc.
	id, state := inc.ID, inc.State
	err := c.advance(withPassTurns(context.WithValue(ctx, passWalkKey{}, true), &c.turns), inc)
	if err == nil {
		c.turns.settle(id)
		return
	}
	if errors.Is(err, errRetryLater) {
		return // the try that failed was logged
	}
	if errors.Is(err, store.ErrConflict) {
		// Another writer changed the incident after the pass listed it: the
		// janitors, which run beside this walk on the same tick (closing the
		// incident of a node that is not in the cluster), or an operator
		// through the API. Each write re-reads the row and refuses a stale
		// one, so the change was not written; the next pass works from the
		// incident as it is now.
		c.log.Info("reconcile: the incident changed after this pass read it; the change was not written, and the next pass reads the incident again",
			"incident", id, "state", state)
		return
	}
	c.log.Error("reconcile: advancing incident failed",
		"incident", id, "state", state, "err", stepLogError(err))
}

func (c *Controller) advance(ctx context.Context, inc *types.Incident) error {
	// Pin ONE configuration snapshot for this whole advance — and for the
	// step goroutine it may spawn, which captures the same ctx. Every read
	// below (engine, selectors, windows, timings, catalog, profiles) observes
	// the same generation; the next advance re-pins fresh, so a hot reload is
	// visible within one tick without ever mixing generations mid-decision.
	ctx = c.pinRuntimeConfig(ctx)
	// Pin execution mode alongside the runtime configuration.  Admission gates
	// (evidence, arming, approvals) and the eventual dispatcher must agree that
	// this pass is dry-run; otherwise an emergency stop can still strand a node
	// behind a live-only precondition.
	ctx, _ = c.pinSimulate(ctx, inc)
	// A hold this pass meets is recorded once the pass is over, when the
	// incident is still where the pass found it.
	c.holds.take(inc.ID)
	if err := c.retryUnsavedHandover(ctx, inc); err != nil {
		return err
	}
	if h, ok := savedSuccessorHandover(inc); ok {
		return c.quarantine(ctx, inc, h)
	}
	if inc.State == types.StateAwaitingApproval {
		// Record a hold with the decision this pass reads.
		return c.advanceAwaitingApproval(ctx, inc)
	}
	defer c.recordHold(ctx, inc, inc.State)
	switch inc.State {
	case types.StateOpen:
		return c.advanceOpen(ctx, inc)
	case types.StateObserving:
		return c.advanceObserving(ctx, inc)
	case types.StateEvaluating:
		return c.advanceEvaluating(ctx, inc)
	case types.StateExecuting:
		return c.recoverOrphanedExecution(ctx, inc)
	case types.StateVerifying:
		return c.advanceVerifying(ctx, inc)
	default:
		return nil
	}
}

// advanceOpen routes a fresh incident to OBSERVING (observe-first classes)
// or EVALUATING, quarantining flapping targets first.
func (c *Controller) advanceOpen(ctx context.Context, inc *types.Incident) (err error) {
	if err = c.captureTrainingWorkers(ctx, inc); err != nil {
		return err
	}
	// Before the reopen is counted: an incident that waits here is not a new
	// reopen at each pass. A paused node and a maintenance window hold the
	// incident in EVALUATING, where the same check runs after they end.
	if !c.onlyObserved(ctx, inc) && !c.nodeHeldByOperator(ctx, inc) {
		if handled, err := c.checkAlertedGPU(ctx, inc); handled || err != nil {
			return err
		}
	}
	flapping := false
	if c.flap != nil && c.gate != nil && c.gate.Uncounted() {
		// The flap history is read back from the store with the count: until
		// then, an incident that may be flapping waits here.
		return nil
	}
	if c.flap != nil {
		var undoReopen func()
		flapping, undoReopen = c.flap.Reopen(inc.Target, inc.Class)
		// When the incident changed after this pass read it, the write below
		// is refused and commits nothing, so the reopen counted for it did not
		// happen either. The detector is then left as if that change had been
		// made before this pass read the incident.
		defer func() {
			if errors.Is(err, store.ErrConflict) {
				undoReopen()
			}
		}()
	}
	if flapping {
		return c.quarantine(ctx, inc, recurringHandover(inc, c.onlyObserved(ctx, inc), c.agentDownRefusal(ctx, inc)))
	}
	if reason, params, ok := c.observeOnlyReason(ctx, inc); ok {
		return c.transition(ctx, inc, types.StateObserving, "system", "observe-only", reason, params)
	}
	book, hasBook := c.runtimeConfig(ctx).Engine.Playbook(inc.Playbook)
	if !hasBook || isObservePlaybook(book) {
		// The note of an observe playbook says why it only observes, as the
		// one the operator puts in place of a playbook whose node-level
		// actions are not allowed does: the incident records it, and its
		// notification says it once.
		var note string
		if hasBook {
			note = strings.TrimSpace(book.Steps[0].Params["note"])
		}
		if note == "" {
			return c.transition(ctx, inc, types.StateObserving, "system", "observe", note, nil)
		}
		nctx, notice := withNotice(ctx, inc, types.StateObserving, notify.NotifyEvent{Kind: notify.EventActionTaken, Incident: inc, Message: note})
		if err := c.transition(nctx, inc, types.StateObserving, "system", "observe", note, nil); err != nil {
			return err
		}
		return c.sendNotice(ctx, notice)
	}
	return c.transition(ctx, inc, types.StateEvaluating, "system", "evaluate", "", nil)
}

// nodeHeldByOperator reports whether the node is paused or in a maintenance
// window, as advanceEvaluating holds for them.
func (c *Controller) nodeHeldByOperator(ctx context.Context, inc *types.Incident) bool {
	reason, _ := c.operatorHold(ctx, inc)
	return reason != ""
}

// holdForOperator is nodeHeldByOperator for a pass that goes no further while
// the hold lasts, so the incident's record gets it.
func (c *Controller) holdForOperator(ctx context.Context, inc *types.Incident) bool {
	reason, cause := c.operatorHold(ctx, inc)
	if reason == "" {
		return false
	}
	c.deferPlaybookFor(ctx, inc, reason, cause)
	return true
}

// operatorHold returns the hold that a person put on the incident's node: its
// pause, or an active maintenance window. The reason is empty without one.
func (c *Controller) operatorHold(ctx context.Context, inc *types.Incident) (reason string, cause holdCause) {
	if held, unreadable := c.pauseHold(ctx, inc); held {
		return metrics.DeferNodePaused, holdCause{pauseUnreadable: unreadable}
	}
	if window, active, unread := c.maintenanceWindow(ctx, inc.Target.Node); active {
		return metrics.DeferMaintenanceWindow, holdCause{window: window, windowUnread: unread != nil}
	}
	return "", holdCause{}
}

// onlyObserved reports whether advanceOpen sends inc to OBSERVING rather
// than towards a repair: its class is only observed, or the playbook bound
// to it only observes or is missing.
func (c *Controller) onlyObserved(ctx context.Context, inc *types.Incident) bool {
	if _, ok := detect.ObserveOnly(inc.Class); ok {
		return true
	}
	book, ok := c.runtimeConfig(ctx).Engine.Playbook(inc.Playbook)
	return !ok || isObservePlaybook(book)
}

// advanceObserving escalates once the policy threshold is crossed and
// resolves incidents that stay quiet for the whole observation window.
func (c *Controller) advanceObserving(ctx context.Context, inc *types.Incident) error {
	// Late-bind, narrowly: an incident that opened before its policy existed
	// carries no playbook (binding is open-time), and without one it can only
	// quiet-resolve — a fault that raced a configuration rollout would get
	// neither remediation nor a page. Bind here IF a policy now matches:
	// only never-bound incidents, only in OBSERVING (no approval round, no
	// gate slot, no step state exists yet), from this pass's pinned
	// snapshot. Bound incidents are never re-bound — selection changes must
	// not move a mid-ladder incident between playbooks.
	if inc.Playbook == "" {
		// SelectFor, not a reconstructed Signal: building one from the class
		// alone dropped the incident's vendor, so an incident that raced a
		// vendor-scoped policy rollout could never late-bind to it and would
		// quietly resolve with no ladder at all.
		if book, ok := c.runtimeConfig(ctx).Engine.SelectFor(inc.Class, inc.Vendor); ok && book != nil {
			// Field-only rewrite: bump StateChangedAt — the WRITE-FENCE —
			// so a concurrent transition off a stale snapshot conflicts
			// instead of silently overwriting the bind.
			// The bind and its audit entry are one transaction.
			now := time.Now()
			inc.StateChangedAt = now
			inc.Playbook = book.Name
			if err := c.store.WithTx(ctx, func(tx store.Tx) error {
				if err := tx.UpdateIncident(ctx, inc); err != nil {
					return err
				}
				return tx.AppendAudit(ctx, &types.AuditEntry{
					IncidentID: inc.ID, Time: now, FromState: inc.State, ToState: inc.State,
					Actor: "system", Action: "bind-playbook", DryRun: inc.DryRun,
					Result: fmt.Sprintf("policy for class %s appeared after open; bound playbook %q", inc.Class, book.Name),
				})
			}); err != nil {
				return err // conflict: the next pass re-reads and retries
			}
			c.log.Info("late-bound playbook to incident opened before its policy existed",
				"incident", inc.ID, "class", inc.Class, "playbook", book.Name)
		}
	}
	threshold, window := c.observePolicy(ctx, inc.Class, inc.Vendor)
	_, observeOnly := detect.ObserveOnly(inc.Class)
	if threshold > 0 && inc.SignalSeen >= threshold && !observeOnly {
		// Only escalate to EVALUATING when a playbook is actually bound to act on.
		// A threshold-crossed class with no bound playbook (a CRD-compiled policy
		// set that omits the class) would otherwise livelock: advanceEvaluating
		// sends an unbound incident straight back to OBSERVING, and every
		// transition rewrites UpdatedAt — the quiet-window anchor — so it can never
		// quiet-resolve and appends ~8,640 audit rows/day. With no playbook bound,
		// hold in OBSERVING and let the quiet window resolve it instead.
		if _, bound := c.runtimeConfig(ctx).Engine.Playbook(inc.Playbook); bound {
			return c.transition(ctx, inc, types.StateEvaluating, "system", "observe-threshold",
				fmt.Sprintf("%d signals >= threshold %d", inc.SignalSeen, threshold), nil)
		}
	}
	if time.Since(inc.UpdatedAt) >= window {
		nctx, notice := withNotice(ctx, inc, types.StateResolved, notify.NotifyEvent{
			Kind: notify.EventResolved, Incident: inc,
			Message: "observed incident resolved: quiet for " + spoken.Duration(window),
		})
		if err := c.transition(withPremise(nctx, quietFor(window)), inc, types.StateResolved, "system", "observe-quiet",
			fmt.Sprintf("no recurrence within %s", window), nil); err != nil {
			return err
		}
		if c.flap != nil {
			c.flap.RecordResolved(inc.Target, inc.Class)
		}
		return c.sendNotice(ctx, notice)
	}
	return nil
}

// advanceEvaluating picks the next step and either parks the incident for
// approval or reserves a safety slot and starts execution.
func (c *Controller) advanceEvaluating(ctx context.Context, inc *types.Incident) error {
	if c.holdForOperator(ctx, inc) {
		return nil // hold position, retry next tick
	}
	// Whatever brought an observe-only class here (an incident that opened
	// before this build, a hand-made binding), no step runs for it.
	if reason, params, ok := c.observeOnlyReason(ctx, inc); ok {
		return c.transition(ctx, inc, types.StateObserving, "system", "observe-only", reason, params)
	}
	book, ok := c.runtimeConfig(ctx).Engine.Playbook(inc.Playbook)
	if !ok {
		return c.transition(ctx, inc, types.StateObserving, "system", "observe",
			"no playbook bound; observing", nil)
	}
	// Respect the playbook-level cooldown before the first step of any run on
	// this target — including a rung reached by escalation (Attempt > 0). Gating
	// this on Attempt == 0 let every escalated rung skip cooldown and drive its
	// first (often destructive) step at reconcile speed; keying only on
	// StepIndex == 0 keeps the loop rate bounded by the cooldown as well as by
	// the escalation cap.
	if inc.StepIndex == 0 {
		if remaining := c.gate.CooldownRemaining(inc.Target, playbookCooldownAction(inc.Playbook)); remaining > 0 {
			c.deferPlaybook(ctx, inc, metrics.DeferPlaybookCooldown)
			c.log.Debug("playbook in cooldown", "incident", inc.ID, "playbook", inc.Playbook, "remaining", remaining)
			return nil
		}
	}
	// The alert's node label alone does not say that the fault is on this
	// node: its agent must list the GPU before anything is done there. At every
	// index: v1.0.0-rc.1 and v1.0.0-rc.2 did not have this check, and a skipped
	// recycle moves an incident past the first step without running one.
	if handled, err := c.checkAlertedGPU(ctx, inc); handled || err != nil {
		return err
	}
	if inc.StepIndex == 0 {
		// A playbook that needs the node's agent waits for an agent that does
		// not start for missing host tooling, and goes to a person when it
		// still does not start: before the first step, so nothing is cordoned
		// for a step that cannot run.
		if playbookHasAgentStep(book) {
			next, handled, err := c.holdForHostTooling(ctx, inc, nil)
			if handled || err != nil {
				return err
			}
			ctx = next
		}
		// Refuse a reset the node can never perform before the first step
		// disrupts anything. Escalation is the right outcome here, not a hold:
		// this is a reported fact, not missing evidence, so the ladder should
		// move on to a rung that can actually work.
		if err := c.checkInfeasibleReset(ctx, inc, book); err != nil {
			if errors.Is(err, errRetryLater) {
				return err // not read in this pass, so nothing is known
			}
			var unread unreadResetInventory
			if errors.As(err, &unread) {
				c.deferPlaybook(ctx, inc, metrics.DeferRecoveryUnavailable)
				c.noteUnreadPreflight(inc, &book.Steps[0], fmt.Sprintf("%s cannot be read (%s)", unread.subject(), c.ownReason(inc.ID, unread.error)))
				return nil
			}
			c.log.Info("reset playbook refused before any disruptive step",
				"incident", inc.ID, "playbook", inc.Playbook, "step", c.stepForLog(ctx, inc, "agent.gpu_reset"), "reason", stepLogError(err))
			// Escalation would re-enter EVALUATING, which the state machine forbids.
			// Hand an infeasible reset to the operator here.
			var reset resetHandoverError
			if errors.As(err, &reset) {
				return c.quarantine(ctx, inc, reset.handover)
			}
			var unavailable resetUnavailableError
			if errors.As(err, &unavailable) {
				return c.escalateUnavailableReset(ctx, inc, unavailable, nil)
			}
			var notAllowed resetNotAllowedError
			if errors.As(err, &notAllowed) {
				return c.handOverNotAllowedReset(ctx, inc, notAllowed, nil)
			}
			// Only a holder refusal counts as protection: it prevents disruption to
			// processes using the device. An infeasible reset provides no such protection.
			c.deferPlaybook(ctx, inc, metrics.DeferDeviceHolders)
			return c.escalate(ctx, inc, errorFailure(fmt.Sprintf("playbook %s resets a GPU, which cannot succeed on node %s while processes use it", inc.Playbook, inc.Target.Node), err, ""))
		}
		// A step the node's runtime profile does not allow goes to a person
		// before the first step disrupts anything, as a reset it does not
		// allow does above.
		if refusal, refused := c.playbookStepNotAllowed(ctx, inc, book); refused {
			return c.handOverNotAllowedStep(ctx, inc, refusal, nil)
		}
		// Same principle for the arming boundary: if any rung of this playbook
		// is agent-destructive and the node's agent has definitively declared
		// itself unarmed, escalate before the first cordon/drain — not after
		// the node is disrupted and the reboot rung dies at the executor.
		if !c.simulating(ctx, inc) && playbookNeedsArmedAgent(book) {
			for i := range book.Steps {
				reason, verdict := c.refuseUnarmedAgent(ctx, inc, &book.Steps[i])
				if verdict == armingHold {
					c.deferStepFor(inc, &book.Steps[i], metrics.DeferUnarmedAgent, holdCause{undecided: true})
					c.log.Info("holding: destructive-execution arming is still propagating to the node's agent",
						"incident", inc.ID, "node", inc.Target.Node)
					return nil
				}
				if verdict == armingRefuse {
					c.deferStep(inc, &book.Steps[i], metrics.DeferUnarmedAgent)
					c.log.Info("playbook needs an armed agent the node does not have",
						"incident", inc.ID, "playbook", inc.Playbook, "reason", reason)
					return c.escalate(ctx, inc, ownFailure(reason))
				}
			}
		}
	}
	step, done, err := c.runtimeConfig(ctx).Engine.NextStep(inc)
	if err != nil {
		return c.quarantine(ctx, inc, handover{
			What:        fmt.Sprintf("KubeNeuron cannot continue this incident: playbook %s is not in the current configuration.", inc.Playbook),
			Check:       fmt.Sprintf("Check the playbook name in the remediation policy. After you handle node %s by hand, run", inc.Target.Node),
			Command:     resolveCommand(inc.ID),
			auditParams: map[string]string{"cause": err.Error()},
		})
	}
	if done {
		return c.transition(ctx, inc, types.StateVerifying, "system", "verify",
			"playbook steps complete; verifying quiet window", nil)
	}
	// The cloud delete can finish even if EXECUTING loses its step result.
	// Advance the exact recorded action without admitting another mutation.
	if rec := inc.RemoveFirst; step.Action == "platform.replace_node" && rec != nil &&
		rec.Version == 1 &&
		rec.Operation == successorOperation(inc) && rec.DeleteActionID == actionID(inc) &&
		rec.DeleteTarget != nil && inc.CloudIdentity != nil && *rec.DeleteTarget == *inc.CloudIdentity {
		// The sweep owns the grow and pinned delete, including retries. An
		// ordinary replacement step here would race the same operation.
		if rec.Open() && (rec.Phase == removefirst.PhaseGrowing || rec.Phase == cloud.RemoveFirstDeleting || rec.Phase == types.RemoveFirstGrowthHeld) {
			return nil
		}
		if rec.Outcome == types.RemoveFirstDeleteConfirmed {
			inc.StepIndex++
			next := types.StateEvaluating
			if _, finished, err := c.runtimeConfig(ctx).Engine.NextStep(inc); err != nil {
				return err
			} else if finished {
				next = types.StateVerifying
			}
			return c.transitionWithRepairStep(ctx, inc, next, "system", "recover-confirmed-delete",
				"original machine removal confirmed after restart", nil, "", true)
		}
	}
	// So does an add-first delete this step recorded: the sweep follows it
	// from the pool, without the pinned node. Ended replaced, the step is
	// done.
	if rec := inc.Successor; step.Action == "platform.replace_node" && rec != nil && rec.DeleteIntentAt != nil &&
		rec.Operation == successorOperation(inc) && rec.DeleteActionID == actionID(inc) &&
		inc.CloudIdentity != nil && rec.Instance == inc.CloudIdentity.InstanceID {
		if rec.Open() {
			return nil
		}
		if rec.Outcome == types.SuccessorReplaced {
			inc.StepIndex++
			next := types.StateEvaluating
			if _, finished, err := c.runtimeConfig(ctx).Engine.NextStep(inc); err != nil {
				return err
			} else if finished {
				next = types.StateVerifying
			}
			return c.transitionWithRepairStep(ctx, inc, next, "system", "recover-confirmed-replacement",
				fmt.Sprintf("removal of the original machine confirmed; successor %s took over (operation %s)", rec.Node, rec.Operation), nil, "", true)
		}
	}
	// From the recorded delete on, the sweep owns this attempt's GKE plan.
	// A new step could send the delete before the plan's next turn.
	if rec := inc.RemoveFirst; step.Action == "platform.replace_node" && rec != nil && rec.Version == 0 &&
		rec.Operation == successorOperation(inc) && inc.CloudIdentity != nil && rec.Instance == inc.CloudIdentity.InstanceID &&
		(rec.Open() && (rec.Phase == cloud.RemoveFirstDeleting || rec.Phase == cloud.RemoveFirstResizing || rec.Phase == cloud.RemoveFirstDone) || rec.Outcome == types.RemoveFirstRestored) {
		if rec.Open() {
			return nil
		}
		inc.StepIndex++
		next := types.StateEvaluating
		if _, finished, err := c.runtimeConfig(ctx).Engine.NextStep(inc); err != nil {
			return err
		} else if finished {
			next = types.StateVerifying
		}
		return c.transitionWithRepairStep(ctx, inc, next, "system", "recover-restored-plan",
			fmt.Sprintf("instance deleted and node pool %s set back to its size before the restart", rec.Pool), nil, "", true)
	}
	// So does a recycle this step attempt already did: the pin it updated is
	// the proof, and asking again would recycle the new machine. One it asked
	// the cloud for without that proof goes to a person.
	if step.Action == "platform.recycle_node" {
		pinned, requested, outcome, err := c.recycledByThisStep(ctx, inc)
		if err != nil {
			return err
		}
		if pinned == nil && requested != nil {
			return c.quarantine(ctx, inc, recycleUnknownHandover(inc, step, requested))
		}
		if pinned != nil {
			var also []*types.AuditEntry
			if !outcome {
				also = append(also, &types.AuditEntry{IncidentID: inc.ID, FromState: types.StateEvaluating, ToState: types.StateEvaluating,
					Actor: "system", Action: step.Name, Result: auditStepOutcomeResult(step.Action, false, true)})
			}
			inc.StepIndex++
			next := types.StateEvaluating
			if _, finished, err := c.runtimeConfig(ctx).Engine.NextStep(inc); err != nil {
				return err
			} else if finished {
				next = types.StateVerifying
			}
			return c.transitionWithAudit(ctx, inc, next, "system", "recover-confirmed-recycle",
				fmt.Sprintf("the recycle of step %s already ran before the restart: instance %s came back with boot %s; it is not run again", step.Name, pinned.Params["instance_id"], pinned.Params["boot_id"]), nil, "", true, also)
		}
	}
	// The same for a replacement whose path records no other intent: its
	// successful outcome of this attempt is the proof.
	if step.Action == "platform.replace_node" {
		requested, done, err := c.replacedByThisStep(ctx, inc, step)
		if err != nil {
			return err
		}
		if requested != nil && !done {
			return c.quarantine(ctx, inc, replaceUnknownHandover(inc, step, requested))
		}
		if done {
			inc.StepIndex++
			next := types.StateEvaluating
			if _, finished, err := c.runtimeConfig(ctx).Engine.NextStep(inc); err != nil {
				return err
			} else if finished {
				next = types.StateVerifying
			}
			return c.transitionWithAudit(ctx, inc, next, "system", "recover-confirmed-replace",
				fmt.Sprintf("the replacement of step %s already ran before the restart: instance %s was removed; it is not run again", step.Name, requested.Params["instance_id"]), nil, "", true, nil)
		}
	}
	// Before the checks of a step that would run now, and after the records of
	// one that ran: a finished cloud operation is still taken over.
	if handled, err := c.startAgainAfterSimulation(ctx, inc, step); handled || err != nil {
		return err
	}
	// Refuse a reset the node's report has since said cannot succeed; at
	// the first step the playbook was judged as a whole above. A reset the
	// node's runtime profile has since come not to allow goes to a person.
	if inc.StepIndex > 0 {
		if refused, err := c.refuseUnavailableReset(ctx, inc, step); refused || err != nil {
			return err
		}
		if refused, err := c.refuseNotAllowedReset(ctx, inc, step); refused || err != nil {
			return err
		}
		if refused, err := c.refuseNotAllowedStep(ctx, inc, step); refused || err != nil {
			return err
		}
		// An agent that stopped starting after earlier steps ran: the first
		// step was judged with the playbook above.
		if agentStep(step) {
			next, handled, err := c.holdForHostTooling(ctx, inc, step)
			if handled || err != nil {
				return err
			}
			ctx = next
		}
	}
	if reason, verdict := c.refuseUnarmedAgent(ctx, inc, step); verdict == armingHold {
		c.deferStepFor(inc, step, metrics.DeferUnarmedAgent, holdCause{undecided: true})
		c.log.Info("holding before approval: destructive-execution arming is still propagating to the node's agent",
			"incident", inc.ID, "node", inc.Target.Node)
		return nil
	} else if verdict == armingRefuse {
		c.deferStep(inc, step, metrics.DeferUnarmedAgent)
		return c.escalate(ctx, inc, ownFailure(reason))
	}
	return c.authorizeAndStartStep(ctx, inc, step)
}

// repairClaimUID is the Node UID whose repair the step is serialized on, or
// "" for a step that takes no part. Disruptive repair steps are serialized
// against the incarnation pinned at open; the notice-only ladder uses its own
// cordon ownership accounting.
func (c *Controller) repairClaimUID(ctx context.Context, inc *types.Incident, step *playbook.Step) string {
	def, registered := action.ByWire(step.Action)
	uid := repairNodeUID(inc)
	if registered && def.Scope == action.ScopeNode && (def.Destructive || def.AgentDestructive) &&
		uid != "" && inc.Class != types.ClassCloudInterruption && !c.simulating(ctx, inc) {
		return uid
	}
	return ""
}

// repairOwnedByAnother reports whether another incident already owns the
// repair of the node the step would disrupt.
func (c *Controller) repairOwnedByAnother(ctx context.Context, inc *types.Incident, step *playbook.Step) (bool, error) {
	uid := c.repairClaimUID(ctx, inc, step)
	if uid == "" {
		return false, nil
	}
	var owner string
	err := c.store.WithTx(ctx, func(tx store.Tx) (err error) {
		owner, err = tx.NodeRemediationOwner(ctx, inc.Target.Node, uid)
		return err
	})
	return err == nil && owner != "" && owner != inc.ID, err
}

func (c *Controller) holdForRepairOwner(ctx context.Context, inc *types.Incident, step *playbook.Step) (bool, error) {
	if uid := c.repairClaimUID(ctx, inc, step); uid != "" {
		ctx = withEvaluatingStep(ctx, inc, step)
		var owner string
		const missingText, changedText = "node no longer exists in inventory", "node identity changed since the incident opened"
		missing, changed := errors.New(missingText), errors.New(changedText)
		err := c.store.WithTx(ctx, func(tx store.Tx) error {
			// The claim commits on its own, before the write that moves the
			// incident on. An incident that changed after this pass read it
			// takes nothing: one closed meanwhile has already released what
			// it held, and would keep this claim.
			fresh, err := tx.GetIncident(ctx, inc.ID)
			if err != nil {
				return err
			}
			if fresh.State != inc.State || !fresh.StateChangedAt.Equal(inc.StateChangedAt) {
				return store.ErrConflict
			}
			owner, err = tx.ClaimNodeRemediation(ctx, inc.Target.Node, uid, inc.ID, time.Now())
			if err != nil || owner != inc.ID || inc.CloudIdentity != nil {
				return err
			}
			// A follower checks its original owner's result even after the
			// old node disappears. Only a prospective executor needs a live
			// inventory match; a failed check rolls back its claim.
			node, err := tx.GetNode(ctx, inc.Target.Node)
			if errors.Is(err, store.ErrNotFound) {
				return missing
			}
			if err == nil && node.UID != uid {
				return changed
			}
			return err
		})
		if errors.Is(err, missing) {
			return true, c.escalate(ctx, inc, ownFailure(missingText))
		}
		if errors.Is(err, changed) {
			return true, c.escalate(ctx, inc, ownFailure(changedText))
		}
		if err != nil {
			return true, err
		}
		if owner != inc.ID {
			return true, c.verifyAfterOwnersReplacement(ctx, inc, owner)
		}
	}
	return false, nil
}

func repairNodeUID(inc *types.Incident) string {
	if inc.CloudIdentity != nil {
		return inc.CloudIdentity.NodeUID
	}
	return inc.RepairNodeUID
}

func sameRepairNode(a, b *types.Incident) bool {
	if a.CloudIdentity != nil && b.CloudIdentity != nil && *a.CloudIdentity != *b.CloudIdentity {
		return false
	}
	uid := repairNodeUID(a)
	return uid != "" && uid == repairNodeUID(b) && a.Target.Node == b.Target.Node
}

// ownerFoundInstance reports whether the owner recorded providerID as the
// instance its pool's resize added: in its finished remove-first plan, or in
// the row written after a replacement made in one call.
func ownerFoundInstance(owner *types.Incident, trail []*types.AuditEntry, providerID string) bool {
	if rec := owner.RemoveFirst; rec != nil && (rec.Outcome == types.RemoveFirstRestored || rec.Version == 1 && rec.Outcome == types.RemoveFirstDeleteConfirmed && rec.Operation == successorOperation(owner)) && providerID != "" && resizediff.FromPlan(rec.RemoveFirstPlan) == providerID {
		return true
	}
	for _, e := range trail {
		if e.Action == replacementInstanceAction && !e.DryRun && e.Params["provider_id"] == providerID {
			return true
		}
	}
	return false
}

// verifyAfterOwnersReplacement lets the follower begin its own quiet window
// only after the pinned owner's live replacement passed inventory verification.
// A follower whose machine that replacement removed is superseded instead:
// nothing it opened on is left to verify.
func (c *Controller) verifyAfterOwnersReplacement(ctx context.Context, inc *types.Incident, ownerID string) error {
	owner, err := c.store.GetIncident(ctx, ownerID)
	if err != nil {
		return err
	}
	if owner.State != types.StateResolved || owner.DryRun || cloudOperationUnsettled(owner) {
		return nil
	}
	filter := replacementEvidence(owner.State)
	filter.Actions = append(filter.Actions, replacementInstanceAction)
	entries, err := c.store.AuditMatches(ctx, ownerID, filter)
	if err != nil {
		return err
	}
	entry := verifiedResolution(owner, entries)
	if entry != nil && removedThisMachine(inc, replacedMachine(owner, entries)) {
		return c.supersedeByOwner(ctx, inc, ownerID, entry.Params["replacement_node"])
	}
	if !sameRepairNode(inc, owner) {
		return c.quarantine(ctx, inc, handover{
			What:    fmt.Sprintf("Incident %s finished its repair of node %s, but KubeNeuron cannot confirm that both incidents concern the same machine.", ownerID, owner.Target.Node),
			Check:   fmt.Sprintf("Check whether node %s still has the problem. Then run", inc.Target.Node),
			Command: resolveCommand(inc.ID),
		})
	}
	if entry == nil {
		return nil
	}
	proof := map[string]string{"owner_id": ownerID}
	switch entry.Params["infrastructure_evidence"] {
	case "verified_replacement_node":
		if entry.Params["replacement_correlation"] == replacementByResizeDiff {
			id := entry.Params["replacement_provider_id"]
			if id == "" || entry.Params["replacement_node"] == "" || entry.Params["replacement_node_uid"] == "" || !ownerFoundInstance(owner, entries, id) {
				return c.quarantine(ctx, inc, handover{
					What:    fmt.Sprintf("Incident %s replaced the node and verified the replacement, but KubeNeuron cannot confirm which machine the pool's resize added.", ownerID),
					Check:   "Check that the pool has its planned number of nodes and that the new node is healthy. Then run",
					Command: resolveCommand(inc.ID),
				})
			}
			proof["replacement_node"] = entry.Params["replacement_node"]
			proof["replacement_node_uid"] = entry.Params["replacement_node_uid"]
			proof["replacement_provider_id"] = id
			proof["replacement_correlation"] = replacementByResizeDiff
			break
		}
		s := owner.Successor
		if entry.Params["replacement_correlation"] != "successor" || s == nil || s.Outcome != types.SuccessorReplaced ||
			s.ReadyAt == nil || s.Node == "" || s.NodeUID == "" || s.Node != entry.Params["replacement_node"] || s.NodeUID != entry.Params["replacement_node_uid"] {
			return c.quarantine(ctx, inc, handover{
				What:    fmt.Sprintf("Incident %s replaced a node and verified the replacement, but KubeNeuron cannot confirm that the replacement is the successor of the node in this incident.", ownerID),
				Check:   fmt.Sprintf("Check that node %s was replaced and that the new node is healthy. Then run", inc.Target.Node),
				Command: resolveCommand(inc.ID),
			})
		}
		proof["replacement_node"] = s.Node
		proof["replacement_node_uid"] = s.NodeUID
		proof["replacement_correlation"] = "successor"
	case "verified_recycle_inventory":
		// Older resolutions record the inventory evidence without successor fields.
	}
	return c.transition(ctx, inc, types.StateVerifying, "system", "verify-owner-replacement",
		"checking this incident after the owning incident verified replacement", proof)
}

// parkForApproval parks (or re-parks) the incident for a human decision as
// ONE atomic approval round: the state change, the epoch bump, the audit
// entry, and the round's "requested" record — the durable statement of
// exactly what the human is being asked — commit in a single transaction.
// A decision then binds to this round by epoch (see DecideApproval), so a
// playbook hot-swap between the notification and the click cannot substitute
// the approved action, and a re-park orphans every stale decision by
// construction rather than by timestamp comparison.
func (c *Controller) parkForApproval(ctx context.Context, inc *types.Incident, step *playbook.Step, note string) error {
	return c.parkRound(ctx, inc, step, note, nil, nil)
}

// takeUnfenced gives inc, a pass's copy of an incident, everything that other
// writers change without moving StateChangedAt. A writer that adopts the
// version of the fresh row must take these from it too: the version guard no
// longer protects them, and UpdateIncident would write the pass's older
// values back. TestEveryIncidentFieldHasAnOwner names the owner of every field.
func takeUnfenced(inc, fresh *types.Incident) {
	// Ingest: each signal, the first vendor that one names, and the device or
	// the index of the device that one identifies. UpdateIncident does not
	// write the target; the caller goes on with this copy.
	inc.SignalSeen = fresh.SignalSeen
	inc.LastSignalAt = fresh.LastSignalAt
	inc.Vendor = fresh.Vendor
	inc.Target = fresh.Target
	// Their own savers write these two, and write through.
	inc.Successor = fresh.Successor
	inc.RemoveFirst = fresh.RemoveFirst
	// A late cloud match writes the identity.
	inc.CloudIdentity = fresh.CloudIdentity
	inc.Version = fresh.Version
}

// decidedOnOlderSignals reports whether a pass gives up on an incident, or
// closes it, on something a signal has changed since the pass read it. inc is
// the copy the pass decided on and fresh is the row now. The change is then
// refused like any other that lost a race, and the next pass decides on the
// stored row:
//
//   - a hand-over or an escalation, when a signal has since named the device or
//     its vendor. Each is named once, so this refuses a change at most twice,
//     however many signals come;
//   - a change marked with withPremise, when its premise no longer holds.
//
// The outcome of a step that ran is not refused here: nothing decides it again.
// Neither is what a person asked for.
func decidedOnOlderSignals(ctx context.Context, tx store.Tx, inc, fresh *types.Incident, from, to types.IncidentState, actor, action string) (bool, error) {
	if from == types.StateExecuting || actor != "system" {
		return false, nil
	}
	if to == types.StateNeedsHuman || action == escalateAction {
		if fresh.Target.GPUUUID != inc.Target.GPUUUID || fresh.Vendor != inc.Vendor {
			return true, nil
		}
	}
	if holds, ok := ctx.Value(premiseKey{}).(premise); ok {
		held, err := holds(ctx, tx, fresh)
		return !held, err
	}
	return false, nil
}

// premise reports whether what a change rests on still holds for fresh, the
// row the change is about to replace.
type premise func(ctx context.Context, tx store.Tx, fresh *types.Incident) (bool, error)

type premiseKey struct{}

// withPremise marks the change that the pass makes with the returned context.
// A premise asks what the pass asked: when it no longer holds, the next pass
// does not make the same change, so signals that keep coming cannot have the
// change tried and refused for good.
func withPremise(ctx context.Context, holds premise) context.Context {
	return context.WithValue(ctx, premiseKey{}, holds)
}

// quietFor is the premise that nothing has changed the incident for window.
func quietFor(window time.Duration) premise {
	return func(_ context.Context, _ store.Tx, fresh *types.Incident) (bool, error) {
		return time.Since(fresh.UpdatedAt) >= window, nil
	}
}

// quietInState is the premise that no signal came since the incident entered
// its state.
func quietInState(_ context.Context, _ store.Tx, fresh *types.Incident) (bool, error) {
	return !fresh.LastSignalAt.After(fresh.StateChangedAt), nil
}

// parkRound is parkForApproval with params on the park's audit entry, which
// also names the round when there are any.
func (c *Controller) parkRound(ctx context.Context, inc *types.Incident, step *playbook.Step, note string, params map[string]string, pool *readinessCheck) error {
	if handled, err := c.recheckHostTooling(withEvaluatingStep(ctx, inc, step), inc); handled || err != nil {
		return err
	}
	// The operator can publish another configuration during the pass.
	if pool.holds(ctx, c, inc, step) || c.holdForConfig(ctx, inc, step, nil) {
		return nil
	}
	// Take the turn before changing the round or starting its TTL. Once
	// parked, finish the preview and offer the request in the same turn.
	if c.runtimeConfig(ctx).Impact.Enabled {
		try, done := c.turns.retry(retryKey{inc.ID, retryImpactPreview})
		if !try {
			c.holds.note(inc.ID, heldNote{
				text:   step.Name + " held: waiting for its turn to prepare the impact preview; KubeNeuron has not asked for approval of this step in a new round yet",
				params: map[string]string{types.HeldForParam: types.HeldForImpactPreview, types.AuditDetailParam: ""},
			})
			return nil
		}
		defer done(nil)
	}
	from := inc.State
	if from != types.StateAwaitingApproval {
		if err := playbook.Transition(inc, types.StateAwaitingApproval); err != nil {
			return err
		}
	}
	now := time.Now()
	fence := inc.StateChangedAt // same write-fence as transition(); see there
	inc.UpdatedAt = now
	inc.StateChangedAt = now // the round's TTL anchor
	if err := c.store.WithTx(ctx, func(tx store.Tx) error {
		fresh, err := tx.GetIncident(ctx, inc.ID)
		if err != nil {
			return err
		}
		if fresh.State != from || !fresh.StateChangedAt.Equal(fence) {
			return store.ErrConflict
		}
		takeUnfenced(inc, fresh)
		inc.ApprovalEpoch = fresh.ApprovalEpoch + 1
		if err := tx.UpdateIncident(ctx, inc); err != nil {
			return err
		}
		if params != nil {
			params = maps.Clone(params)
			params[approvalRoundParam] = strconv.Itoa(inc.ApprovalEpoch)
		}
		if err := tx.AppendAudit(ctx, &types.AuditEntry{
			IncidentID: inc.ID, Time: now,
			FromState: from, ToState: types.StateAwaitingApproval,
			Actor: "system", Action: step.Name, Result: note, Params: params, DryRun: inc.DryRun,
		}); err != nil {
			return err
		}
		return tx.RecordApproval(ctx, &types.Approval{
			IncidentID:   inc.ID,
			StepName:     step.Name,
			Decision:     types.ApprovalRequested,
			Actor:        "system",
			Channel:      "system",
			At:           now,
			PlaybookName: inc.Playbook,
			StepAction:   step.Action,
			StepHash:     stepContentHash(inc.Playbook, step),
			ParkEpoch:    inc.ApprovalEpoch,
		})
	}); err != nil {
		return err
	}
	pool.written()
	if from == types.StateAwaitingApproval {
		c.log.Warn("re-parking for a fresh approval", "incident", inc.ID, "step", step.Name, "reason", note)
	}
	// The advisory runs beside the preview. The request waits for the
	// preview, including its separate audit deadline, but is handed off
	// before we wait for the advisory.
	var advised sync.WaitGroup
	advised.Add(1)
	go func() {
		defer advised.Done()
		c.adviseCheckpoint(ctx, inc)
	}()
	preview := c.previewImpact(ctx, inc, "computed at park")
	ac := approvalContext(preview)
	ac.Deadline = inc.StateChangedAt.Add(c.runtimeConfig(ctx).ApprovalTTL)
	ac.Delivered = c.approvalDelivered(inc.ID, inc.ApprovalEpoch)
	ac.QueueFull = c.approvalRetry.queueFull(inc.ID, inc.ApprovalEpoch)
	ac.Sent = c.approvalRetry.took(inc.ID, inc.ApprovalEpoch)
	c.approvalRetry.sent(inc.ID, inc.ApprovalEpoch, ac.Deadline, time.Now())
	err := notify.RequestApprovalWithContext(ctx, c.notifier, c.noticeIncident(ctx, inc), step.Name, ac)
	advised.Wait()
	return err
}

// advanceAwaitingApproval resumes on the current approval round's decision
// and expires undecided rounds. The round is identified by the incident's
// ApprovalEpoch: decisions of earlier epochs are invisible by construction,
// so no timestamp ordering against StateChangedAt is needed to ignore them.
func (c *Controller) advanceAwaitingApproval(ctx context.Context, inc *types.Incident) error {
	round, err := c.readApprovalRound(ctx, inc)
	if err != nil {
		return err
	}
	ctx = withApprovalRound(ctx, round)
	defer c.recordHold(ctx, inc, inc.State)
	step, done, err := c.runtimeConfig(ctx).Engine.NextStep(inc)
	// A rejection, or a deadline that passed with no decision, ends the
	// round whatever holds the step: a hold keeps a step from starting, not
	// a round from ending.
	if err != nil || done || round.ended(inc, c.runtimeConfig(ctx).ApprovalTTL) {
		return c.resumeApprovalRound(ctx, inc, round)
	}
	// A release without this check can have asked for the approval of a first
	// step. An approval does not say that the alert is about this node.
	if handled, err := c.checkAlertedGPU(ctx, inc); handled || err != nil {
		return err
	}
	if handled, err := c.startAgainAfterSimulation(ctx, inc, step); err != nil {
		return err
	} else if handled && inc.StepIndex > 0 {
		return nil // held
	}
	if handled, err := c.askForFirstStep(ctx, inc); handled || err != nil {
		return err
	}
	return c.authorizeAndStartStep(ctx, inc, step)
}

// approvalRound is the decision of an incident's current approval round as
// one pass read it, so every check of that pass sees the same decision.
type approvalRound struct {
	decision *types.Approval
}

type approvalRoundKey struct{}

// stepHandoverKey names the step being considered for admission. A
// parked round sets it only when honouring an approval or withdrawal.
type stepHandoverKey struct{}

// Mark the branches that can hand over an evaluated step. A decision
// that the machine is gone is independent of step authorization.
func withEvaluatingStep(ctx context.Context, inc *types.Incident, step *playbook.Step) context.Context {
	if inc.State != types.StateEvaluating {
		return ctx
	}
	return context.WithValue(ctx, stepHandoverKey{}, step)
}

func withApprovalRound(ctx context.Context, round *approvalRound) context.Context {
	return context.WithValue(ctx, approvalRoundKey{}, round)
}

// readApprovalRound reads the first decision of the incident's current
// round. A decision recorded after the request had expired (a click racing
// the walk) is not honoured: the round is read as undecided. Epoch 0 is not
// a round and reads as undecided.
func (c *Controller) readApprovalRound(ctx context.Context, inc *types.Incident) (*approvalRound, error) {
	if inc.ApprovalEpoch == 0 {
		return &approvalRound{}, nil
	}
	decision, err := approval.ReadDecision(ctx, c.store, inc.ID, inc.ApprovalEpoch)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	if decision != nil && !approval.DecidedInTime(inc, decision, c.runtimeConfig(ctx).ApprovalTTL) {
		c.log.Warn("ignoring an approval decision made after the request expired",
			"incident", inc.ID, "round", inc.ApprovalEpoch, "actor", decision.Actor, "decided_at", decision.At)
		decision = nil
	}
	return &approvalRound{decision: decision}, nil
}

// ended reports whether the round is over without a step to start: it was
// rejected, or its deadline passed with no decision.
func (r *approvalRound) ended(inc *types.Incident, ttl time.Duration) bool {
	if inc.ApprovalEpoch == 0 {
		return false
	}
	if r.decision != nil {
		return r.decision.Decision == types.ApprovalRejected
	}
	return ttl > 0 && time.Since(inc.StateChangedAt) > ttl
}

// resumeAwaitingApproval validates the durable decision before calling
// startStep. It uses the round this pass has read, if any.
func (c *Controller) resumeAwaitingApproval(ctx context.Context, inc *types.Incident) error {
	round, _ := ctx.Value(approvalRoundKey{}).(*approvalRound)
	if round == nil {
		var err error
		if round, err = c.readApprovalRound(ctx, inc); err != nil {
			return err
		}
	}
	return c.resumeApprovalRound(ctx, inc, round)
}

func (c *Controller) resumeApprovalRound(ctx context.Context, inc *types.Incident, round *approvalRound) error {
	if inc.ApprovalEpoch == 0 {
		// Epoch 0 is the pre-upgrade population, not a round: every legacy
		// row — requests AND orphaned decisions from any number of old parks
		// — carries park_epoch 0, so consulting decisions here could pair a
		// stale approval with a request from a DIFFERENT park and execute a
		// step the human never approved. Migrate the park into a verifiable
		// round first; the human re-decides that one.
		step, done, err := c.runtimeConfig(ctx).Engine.NextStep(inc)
		if err != nil || done {
			return c.quarantine(ctx, inc, handover{
				What:    "KubeNeuron could not find the step that was waiting for approval.",
				Check:   "Compare the approval request in the incident history with the current playbook and check whether the node still needs that action. Then run",
				Command: resolveCommand(inc.ID),
			})
		}
		return c.parkForApproval(ctx, inc, step,
			"re-parking: this park predates approval rounds; a fresh approval is required")
	}
	decision := round.decision
	ttl := c.runtimeConfig(ctx).ApprovalTTL
	var err error
	if decision == nil && (ttl <= 0 || time.Since(inc.StateChangedAt) <= ttl) {
		if decision, err = c.withdrawUnconfirmedRound(ctx, inc); err != nil {
			return err
		}
		if decision == nil {
			if decision, err = c.withdrawUnavailableReset(ctx, inc); err != nil {
				return err
			}
		}
		// A hold recorded on this pass belongs to the newly decided round.
		round.decision = decision
	}
	if decision != nil {
		step, done, err := c.runtimeConfig(ctx).Engine.NextStep(inc)
		// An approval, or a withdrawal, is honoured under the configuration
		// the operator published, not under one it has replaced: until that is loaded,
		// nothing below may re-park the round or quarantine the incident
		// because the loaded playbook no longer matches. A rejection does
		// not wait.
		if decision.Decision != types.ApprovalRejected {
			held := step
			if err != nil || done {
				held = &playbook.Step{Name: firstNonBlank(decision.StepName, "the approved step")}
			}
			if c.holdUnloadedConfig(ctx, inc, held) {
				return nil
			}
			// A missing step or a withdrawal can lead straight to a
			// hand-over. A match earlier in the pass cannot decide either.
			if (err != nil || done || decision.Decision == types.ApprovalWithdrawn) &&
				c.holdForConfig(ctx, inc, held, nil) {
				return nil
			}
			ctx = context.WithValue(ctx, stepHandoverKey{}, held)
		}
		if err != nil || done {
			return c.quarantine(ctx, inc, handover{
				What:    "KubeNeuron received an approval decision, but could no longer find the step it applied to.",
				Check:   "Compare the recorded decision with the current playbook and check whether the node still needs that action. Then run",
				Command: resolveCommand(inc.ID),
			})
		}
		switch decision.Decision {
		case types.ApprovalWithdrawn:
			if decision.Channel == types.ApprovalChannelResetUnavailable {
				return c.handOverWithdrawnReset(ctx, inc, step)
			}
			return c.resumeWithdrawnRound(ctx, inc, step)
		case types.ApprovalApproved:
			// The decision is honored only for the exact step this round asked
			// about. The round's request record ALWAYS exists and always carries
			// full identity — a round without one (a pre-epoch park upgraded
			// mid-flight) fails closed into a fresh round rather than being
			// waved through as "legacy".
			request, reqErr := c.store.GetApprovalRequest(ctx, inc.ID, inc.ApprovalEpoch)
			if reqErr != nil {
				return c.parkForApproval(ctx, inc, step,
					"re-parking: this park predates approval rounds and has no request record; a fresh approval is required")
			}
			if reason := requestMismatch(request, inc.Playbook, step); reason != "" {
				return c.parkForApproval(ctx, inc, step, "not executing approved step: "+reason)
			}
			if window, active, unread := c.maintenanceWindow(ctx, inc.Target.Node); active {
				c.deferStepFor(inc, step, metrics.DeferMaintenanceWindow, holdCause{window: window, windowUnread: unread != nil})
				c.log.Debug("holding approved step for a maintenance window",
					"incident", inc.ID, "node", inc.Target.Node, "window", window)
				return nil // execute once the window closes; approval stays recorded
			}
			// A denial can only hold the approval. Avoid a live read
			// per waiting incident while the gate would refuse it.
			// startStep still asks the gate for admission.
			if denied := c.gateWouldDeny(ctx, inc, step); denied != nil {
				c.deferForGateDenial(inc, step, denied)
				metrics.GateDenials.Inc()
				return nil
			}
			// Check live before startStep can hand the incident to a
			// person. A changed request went through parkRound's own check.
			if c.holdForConfig(ctx, inc, step, nil) {
				return nil
			}
			return c.startStep(ctx, inc, step, decision.Actor)
		case types.ApprovalRejected:
			// Audit and notify with the step the human actually REJECTED — the
			// decision inherits its round's request identity — not whatever
			// step is current now (a hot-swap may have changed it; the
			// rejection deliberately fails closed regardless of the swap).
			rejected := firstNonBlank(decision.StepName, step.Name)
			h := handover{
				auditParams: map[string]string{"approval_decision": string(types.ApprovalRejected)},
				What:        fmt.Sprintf("The operator rejected step %s, so KubeNeuron did not run it.", rejected),
				Check:       "Review the rejected step in the incident history and check whether the node needs another repair. Then run",
				Command:     resolveCommand(inc.ID),
			}
			trail, err := c.decisionTrail(ctx, inc.ID)
			if err != nil {
				return err
			}
			started, err := c.startedBeforeRestart(ctx, inc, rejected, trail)
			if err != nil {
				return err
			}
			if started != "" {
				h.What = fmt.Sprintf("The operator rejected step %s. KubeNeuron did not run it again, but %s.", rejected, started)
			}
			nctx, notice := withNotice(ctx, inc, types.StateNeedsHuman, notify.NotifyEvent{
				Kind: notify.EventNeedsHuman, Incident: inc,
				Message: h.message(),
			})
			if err := c.handOver(nctx, inc, decision.Actor, rejected, h, false); err != nil {
				return err
			}
			return c.sendNotice(ctx, notice)
		}
	}
	if time.Since(inc.StateChangedAt) > ttl {
		return c.expireApproval(ctx, inc)
	}
	c.redeliverApprovalRequest(ctx, inc, inc.StateChangedAt.Add(ttl))
	return nil
}

func (c *Controller) expireApproval(ctx context.Context, inc *types.Incident) error {
	subject := "The approval request"
	stepName := ""
	if request, err := c.store.GetApprovalRequest(ctx, inc.ID, inc.ApprovalEpoch); err == nil && request.StepName != "" {
		subject += " for step " + request.StepName
		stepName = request.StepName
	}
	trail, err := c.decisionTrail(ctx, inc.ID)
	if err != nil {
		return err
	}
	changed := approvalRepairStarted(trail)
	if !changed {
		if janitor, ok := c.platform.(platform.CordonJanitor); ok {
			// The list is the same for every incident, and so is its failure.
			try, done := c.turns.retry(retryKey{place: retryCordonedNodes})
			if !try {
				return errRetryLater
			}
			nodes, err := janitor.CordonedNodes(ctx)
			done(err)
			if err != nil {
				return err
			}
			for _, node := range nodes {
				for _, owner := range node.Holds() {
					// Only a cordon step's hold: the removal of a successor
					// changes another node than the one this incident is about.
					o, valid := cordonOwnerOf(owner)
					if valid && (o.kind == ownerIncident || o.kind == ownerLegacy) && o.incident == inc.ID {
						changed = true
					}
				}
			}
		}
	}
	started, err := c.startedBeforeRestart(ctx, inc, stepName, trail)
	if err != nil {
		return err
	}
	what := fmt.Sprintf("%s on node %s expired without a decision", subject, inc.Target.Node)
	if changed || started != "" {
		h := handover{What: what + ", so the step was not run.", Check: "Earlier steps of this incident may have changed the node. Check whether it is cordoned or drained and decide whether it still needs repair. Then run", Command: resolveCommand(inc.ID)}
		if started != "" {
			h.What = what + ". KubeNeuron did not run the step again, but " + started + "."
			h.Check = "Check what the step did on the node before the restart and decide whether the node still needs repair. Then run"
		}
		nctx, notice := withNotice(ctx, inc, types.StateNeedsHuman, notify.NotifyEvent{Kind: notify.EventNeedsHuman, Incident: inc, Message: h.message()})
		if err := c.handOver(nctx, inc, "system", "approval-expired", h, false); err != nil {
			return err
		}
		return c.sendNotice(ctx, notice)
	}
	msg := what + ". The step was not run and incident " + inc.ID + " is closed as expired. This incident did not change the node. A new signal for this node opens a new incident."
	nctx, notice := withNotice(ctx, inc, types.StateExpired, notify.NotifyEvent{Kind: notify.EventExpired, Incident: inc, Message: msg})
	if err := c.transition(nctx, inc, types.StateExpired, "system", "approval-ttl", msg, nil); err != nil {
		return err
	}
	return c.sendNotice(ctx, notice)
}

type approvalAuditKind int

const (
	approvalAuditNone approvalAuditKind = iota
	approvalAuditStart
	approvalAuditOutcome
	approvalAuditSimulation
	approvalAuditNotStarted
)

func approvalAuditStep(entry *types.AuditEntry) (kind approvalAuditKind, wire string) {
	if !auditRow(entry).StepRecord() {
		return approvalAuditNone, ""
	}
	result, outcome := strings.CutPrefix(entry.Result, auditStepOutcomePrefix)
	if !outcome && entry.ToState != types.StateExecuting {
		return approvalAuditNone, ""
	}
	switch {
	case strings.HasPrefix(result, auditStepStartPrefix):
		return approvalAuditStart, strings.TrimPrefix(result, auditStepStartPrefix)
	case strings.HasPrefix(result, auditExecutingPrefix):
		return approvalAuditOutcome, strings.TrimPrefix(result, auditExecutingPrefix)
	case strings.HasPrefix(result, "unknown "):
		return approvalAuditOutcome, strings.TrimPrefix(result, "unknown ")
	case outcome && strings.HasPrefix(result, auditNotStarted):
		return approvalAuditNotStarted, strings.TrimPrefix(result, auditNotStarted)
	case outcome && strings.HasPrefix(result, auditSimulatingPrefix):
		return approvalAuditSimulation, strings.TrimPrefix(result, auditSimulatingPrefix)
	default:
		return approvalAuditNone, ""
	}
}

// Every started action except notify, verify and idle guards counts as a change,
// including unknown actions, unless a simulated outcome accounts for its start.
// A step that did not start its action counts as well, as the unknown outcome
// it was recorded as before.
func approvalRepairStarted(trail []*types.AuditEntry) bool {
	return actionStarted(trail, true)
}

// repairRan is approvalRepairStarted, except that a step that did not start
// its action changed nothing.
func repairRan(trail []*types.AuditEntry) bool {
	return actionStarted(trail, false)
}

func actionStarted(trail []*types.AuditEntry, notStartedCounts bool) bool {
	pending := map[string]int{}
	for _, entry := range trail {
		kind, wire := approvalAuditStep(entry)
		def, known := action.ByWire(wire)
		if known && (def.Kind == action.KindNotify || def.Kind == action.KindVerify || def.IdleGuard) {
			continue
		}
		if kind == approvalAuditNotStarted && notStartedCounts {
			kind = approvalAuditOutcome
		}
		switch kind {
		case approvalAuditStart:
			pending[wire]++
		case approvalAuditOutcome:
			return true
		case approvalAuditSimulation, approvalAuditNotStarted:
			if pending[wire] > 0 {
				pending[wire]--
			}
		}
	}
	for _, count := range pending {
		if count > 0 {
			return true
		}
	}
	return false
}

// stepContentHash hashes the meaningful content of a step — its playbook, name,
// action, approval requirement, and params — so an edit at the same index is
// detected even when the step's name and action are unchanged.
func stepContentHash(playbookName string, step *playbook.Step) string {
	h := sha256.New()
	write := func(s string) {
		_, _ = h.Write([]byte(s))
		_, _ = h.Write([]byte{0})
	}
	write(playbookName)
	write(step.Name)
	write(step.Action)
	write(step.Approval)
	keys := make([]string, 0, len(step.Params))
	for k := range step.Params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		write(k)
		write(step.Params[k])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// requestMismatch reports why the current step no longer matches what this
// approval round ASKED the human, or "" when they match. Unlike the retired
// decision-identity ladder, there is no legacy waiver: a request record
// always exists for a round and always carries full identity, so any
// difference fails closed into a fresh round.
func requestMismatch(request *types.Approval, playbookName string, step *playbook.Step) string {
	if request.PlaybookName != playbookName {
		return fmt.Sprintf("approval was requested under playbook %q but the incident now runs %q", request.PlaybookName, playbookName)
	}
	if request.StepName != step.Name {
		return fmt.Sprintf("approval was requested for step %q but the current step is %q", request.StepName, step.Name)
	}
	if request.StepAction != step.Action {
		return fmt.Sprintf("approval was requested for action %q but the current step runs %q", request.StepAction, step.Action)
	}
	if request.StepHash != stepContentHash(playbookName, step) {
		return "the requested step's content changed at this index"
	}
	return ""
}

// advanceVerifying resolves after a quiet window; a new signal during
// verification means the remediation did not hold and the ladder escalates.
// Any live step in any attempt requires positive runtime evidence —
// a fresh agent heartbeat and a fresh, ready accelerator report that still
// contains the target device, both from after the last step ended. Missing evidence never auto-resolves: it
// holds, and after the evidence deadline it fails closed to NEEDS_HUMAN.
func (c *Controller) advanceVerifying(ctx context.Context, inc *types.Incident) error {
	// A cloud interruption is not repaired: the incident stays open, and the
	// node cordoned, until the cloud takes the node or the notice is gone. A
	// further notice is recorded, not a failed remediation. One the cloud has
	// not acted on long after its deadline goes to a person.
	if inc.Class == types.ClassCloudInterruption {
		_, err := c.overdueInterruption(ctx, inc)
		return err
	}
	recurred := inc.LastSignalAt.After(inc.StateChangedAt)
	if !recurred && time.Since(inc.StateChangedAt) < c.runtimeConfig(ctx).VerifyQuiet {
		return nil
	}
	// Reuse the history needed to check a replacement or a recurrence. A
	// later rehearsal cannot undo a real step, even in an earlier attempt.
	entries, err := c.decisionTrail(ctx, inc.ID)
	if err != nil {
		return err
	}
	steps := recordedSteps(entries)
	verify := steps.needsCheck() || (!steps.simulated && !inc.DryRun)
	if recurred {
		// A new fault under the same name must not escalate the old incident.
		// Even a rehearsed attempt can start again live after a mode switch.
		if settled, err := c.verifyingNodeSettles(ctx, inc); settled {
			return err
		}
		for i := len(entries) - 1; i >= 0; i-- {
			entry := entries[i]
			if entry.FromState == entry.ToState || entry.ToState != types.StateVerifying {
				continue
			}
			if auditRow(entry).Control("verify-owner-replacement") {
				return c.quarantine(ctx, inc, handover{
					What:    fmt.Sprintf("The same signal came back on %s while KubeNeuron was verifying the replacement made by incident %s.", inc.Target.Node, entry.Params["owner_id"]),
					Check:   "Check for a cause outside the node, for example the workload or the driver. Then run",
					Command: resolveCommand(inc.ID),
				})
			}
			break
		}
		reason := ownFailure("the signal came back during the quiet window")
		reason.signalRecurred = true
		if again, err := c.startAgainUntried(ctx, inc, reason); again || err != nil {
			return err
		}
		return c.escalate(ctx, inc, reason)
	}
	// depth names a reduced verification, when one was accepted, so the
	// resolve audit entry says what the resolution was attested on rather than
	// presenting every RESOLVED as the same check.
	var depth string
	var evidence map[string]string
	if verify {
		ok, reason, proof := c.verifyRecordedRecovery(ctx, inc, entries)
		if !ok {
			if ended, err := c.verifyingNodeEnds(ctx, inc); ended {
				return err
			}
			return c.waitForVerification(ctx, inc, reason)
		}
		// Nor does the health of another object resolve it.
		if settled, err := c.verifyingNodeSettles(ctx, inc); settled {
			return err
		}
		depth, evidence = reason, proof
	}
	result := fmt.Sprintf("healthy: quiet for %s", c.runtimeConfig(ctx).VerifyQuiet)
	if depth != "" {
		result += "; " + depth
	}
	message := fmt.Sprintf("incident resolved after %s quiet window", c.runtimeConfig(ctx).VerifyQuiet)
	if evidence["replacement_node"] != "" {
		// The operator sees what replaced the node and what was confirmed.
		message += ". " + depth
	}
	action := auditrows.ResolveAction
	if !verify {
		action = auditrows.ResolveUncheckedAction
		message = fmt.Sprintf("No new signal arrived during the %s quiet window. Recovery was not checked.", c.runtimeConfig(ctx).VerifyQuiet)
		if steps.simulated {
			message += " All recorded steps were dry runs."
		}
		result = message
	}
	nctx, notice := withNotice(ctx, inc, types.StateResolved, notify.NotifyEvent{
		Kind: notify.EventResolved, Incident: inc,
		Message: message,
	})
	if err := c.transition(withPremise(nctx, quietInState), inc, types.StateResolved, "system", action, result, evidence); err != nil {
		return err
	}
	// Only a committed live recovery starts the playbook cooldown. A
	// simulation must not delay the next live response to this target.
	if verify {
		if book, ok := c.runtimeConfig(ctx).Engine.Playbook(inc.Playbook); ok {
			c.gate.RecordCooldown(inc.Target, playbookCooldownAction(inc.Playbook), book.Cooldown.Std())
		}
	}
	if c.flap != nil {
		c.flap.RecordResolved(inc.Target, inc.Class)
	}
	return c.sendNotice(ctx, notice)
}

// verifyingNodeSettles asks which object the Node of inc is now, before inc
// leaves VERIFYING, and reports whether that settles the pass: another object
// ended inc, or inc stays because the read did not tell, or has to wait.
func (c *Controller) verifyingNodeSettles(ctx context.Context, inc *types.Incident) (bool, error) {
	try, done := retryIn(ctx, retryKey{inc.ID, retryNodeRecreated})
	if !try {
		return true, nil
	}
	ended, unread, err := c.checkNodeRecreated(ctx, inc, verificationNodeRecreatedMessage)
	if err == nil && unread != "" {
		done(errNoEvidence)
		return true, c.waitForVerification(ctx, inc, unread)
	}
	done(err)
	return ended, err
}

// verifyingNodeEnds is verifyingNodeSettles while evidence is missing, which
// can be because the Node is another object now. Before the deadline it is
// asked once in checkTurnAge; what is missing stays the reason to wait.
func (c *Controller) verifyingNodeEnds(ctx context.Context, inc *types.Incident) (bool, error) {
	if time.Since(inc.StateChangedAt) >= c.verifyEvidenceDeadline(ctx) {
		return c.verifyingNodeSettles(ctx, inc)
	}
	try, done := retryIn(ctx, retryKey{inc.ID, retryVerifyEvidence})
	if !try {
		return false, nil
	}
	ended, _, err := c.checkNodeRecreated(ctx, inc, verificationNodeRecreatedMessage)
	if err == nil && !ended {
		done(errNoEvidence)
		return false, nil
	}
	done(err)
	return ended, err
}

func (c *Controller) waitForVerification(ctx context.Context, inc *types.Incident, reason string) error {
	if time.Since(inc.StateChangedAt) < c.verifyEvidenceDeadline(ctx) {
		c.log.Debug("verification evidence not ready, holding",
			"incident", inc.ID, "reason", reason)
		return c.noteVerifyWait(ctx, inc, reason)
	}
	h := verifyDeadlineHandover(inc, reason, c.nodeAgentRefusal(ctx, inc.Target.Node))
	nctx, notice := withNotice(ctx, inc, types.StateNeedsHuman, notify.NotifyEvent{
		Kind: notify.EventNeedsHuman, Incident: inc,
		Message: h.message(),
	})
	if err := c.handOver(nctx, inc, "system", "verify-evidence", h, false); err != nil {
		return err
	}
	return c.sendNotice(ctx, notice)
}

// verifyEvidenceMaxAge bounds how old runtime evidence may be to support a
// resolution, and the deadline multiplier bounds how long VERIFYING waits
// for evidence before failing closed to a human.
const verifyEvidenceMaxAge = 5 * time.Minute

func (c *Controller) verifyEvidenceDeadline(ctx context.Context) time.Duration {
	// Three quiet windows is enough for a healthy agent to report twice;
	// never below 10 minutes so short dev quiet windows cannot flap
	// incidents into NEEDS_HUMAN on scheduling jitter alone.
	if d := 3 * c.runtimeConfig(ctx).VerifyQuiet; d > 10*time.Minute {
		return d
	}
	return 10 * time.Minute
}

// verifyRecovery is verifyRuntimeEvidence, except after a cloud replacement:
// the target is gone then, and the node that took its place is verified
// instead. It also returns the infrastructure evidence the resolution
// records, for a cloud recovery.
func (c *Controller) verifyRecovery(ctx context.Context, inc *types.Incident) (bool, string, map[string]string) {
	entries, err := c.decisionTrail(ctx, inc.ID)
	if err != nil {
		return false, "cloud recovery history is unavailable", nil
	}
	return c.verifyRecordedRecovery(ctx, inc, entries)
}

func (c *Controller) verifyRecordedRecovery(ctx context.Context, inc *types.Incident, entries []*types.AuditEntry) (bool, string, map[string]string) {
	if replaced := cloudReplacementFromTrail(inc, entries); replaced != nil {
		return c.verifyReplacement(ctx, inc, replaced)
	}
	ok, reason := c.verifyRuntimeEvidence(ctx, inc)
	if ok && (reason == recycleDriverProbeEvidence || reason == recycleInventoryEvidence || reason == recycleObservedEvidence) {
		return true, reason, map[string]string{"infrastructure_evidence": recycleInfrastructureEvidence}
	}
	if ok && (reason == verifiedWithoutResetDepth || reason == verifiedWithoutResetDCGMDepth ||
		reason == verifiedWithoutResetNoClientDepth || reason == verifiedWithoutResetNotStartedDepth) {
		return true, reason, map[string]string{"verification_depth": reason}
	}
	return ok, reason, nil
}

// verifyRuntimeEvidence checks positive health evidence for a non-dry-run
// resolution: a fresh agent heartbeat, and — for GPU-class targets — a
// fresh, ready NVIDIA accelerator report bound to the current node that
// still lists the target device. Both must be from after the incident entered
// VERIFYING, that is after the last step ended: the heartbeat received later,
// the report stamped later by verifyDriverClockMargin. It returns ok=false with a reason that is
// safe to surface to operators. When it accepts a resolution at REDUCED
// depth — the heartbeat alone, because no report can exist for this node —
// it returns ok=true with a note naming that depth, so the caller can record
// it beside the resolution rather than presenting it as the full check.
func (c *Controller) verifyRuntimeEvidence(ctx context.Context, inc *types.Incident) (bool, string) {
	if pending, err := c.cloudRecoveryNeedsConfirmation(ctx, inc); err != nil {
		return false, "cloud recovery history is unavailable"
	} else if pending {
		return c.verifyRecycledInventory(ctx, inc)
	}
	node, err := c.store.GetNode(ctx, inc.Target.Node)
	if err != nil || node == nil {
		return false, "node is not registered"
	}
	if uid := repairNodeUID(inc); uid != "" && node.UID != uid {
		return false, verifyNodeUnconfirmed
	}
	if node.AgentLastSeen.IsZero() || time.Since(node.AgentLastSeen) > verifyEvidenceMaxAge {
		return false, "agent heartbeat is stale"
	}
	// A heartbeat from before the incident entered VERIFYING says nothing
	// about the node after the last step. The controller stamps the heartbeat
	// on its own clock, so no margin is needed.
	if !node.AgentLastSeen.After(inc.StateChangedAt) {
		return false, "no agent heartbeat since the last step ended"
	}
	if !inc.Target.IsGPU() {
		// Node-scoped incidents: the durable heartbeat is the strongest
		// node-liveness evidence available today; deeper node diagnostics
		// arrive with the hardware-qualified runtime.
		return true, ""
	}
	if vendor := inc.Vendor; vendor.Valid() && !vendorRuntimeAttested(vendor) {
		// This build has no runtime adapter for the incident's vendor, so the
		// report it would wait for cannot be produced by any agent, ever.
		//
		// Holding anyway is not caution, it is a dead end: the incident sits
		// out the evidence deadline and then parks in NEEDS_HUMAN — AFTER the
		// cordon and drain have run — with a reason that names no action a
		// human can take. Every AMD device-scoped incident on a healthy node
		// ended that way, which made the recovery report read 0% recovered for
		// a system that had recovered them.
		//
		// So verify on the same evidence a node-scoped incident uses: the
		// durable agent heartbeat, already checked above. That is a genuine
		// reduction in verification depth and it is recorded as one, in the
		// audit trail and in docs/reference-capabilities.md, rather than
		// quietly presented as the same check.
		//
		// An accelerator adapter for the vendor may still be running in the
		// agent. It has no preflight, so it cannot attest the runtime, but its
		// observation-only report names the devices it sees and their health.
		// When a current one exists, the incident is verified against it.
		if ok, reason, found := c.verifyAgainstObservationReport(ctx, inc, vendor); found {
			return ok, reason
		}
		c.logReducedVerificationOnce(inc, vendor)
		return true, fmt.Sprintf("verified on the agent heartbeat: this build has no %s runtime adapter", vendor)
	}
	reports, ok := c.store.(store.AcceleratorReportStore)
	if !ok {
		return false, "accelerator report store is not configured"
	}
	// An unknown vendor still reads NVIDIA. XIDs and neutral fault envelopes
	// both name their vendor now, so what reaches here is an incident opened
	// by a manual trigger or a metric alert — and on the fleets that have one,
	// NVIDIA is the runtime that exists. Guessing "no runtime" for those would
	// turn a degraded NVIDIA agent into a resolved incident, which is the one
	// direction this function must never fail.
	vendor := inc.Vendor
	if !vendor.Valid() {
		vendor = types.AcceleratorVendorNVIDIA
	}
	report, err := reports.GetAcceleratorReport(ctx, inc.Target.Node, vendor)
	if err != nil {
		return c.verifyWithoutCurrentReport(ctx, inc, vendor, fmt.Sprintf("no %s accelerator report for the node", vendor))
	}
	if time.Since(report.ObservedAt) > verifyEvidenceMaxAge {
		return c.verifyWithoutCurrentReport(ctx, inc, vendor, "accelerator report is stale")
	}
	if uid := repairNodeUID(inc); uid != "" && report.NodeUID != uid {
		return false, verifyNodeUnconfirmed
	}
	if !reportedAfterStep(report, inc) {
		return false, fmt.Sprintf("no %s accelerator report since the last step ended", vendor)
	}
	if report.Readiness != types.AcceleratorReadinessReady {
		if depth, ok := verifiedWithoutReset(report, inc, time.Now()); ok {
			return true, depth
		}
		return false, fmt.Sprintf("accelerator runtime is %s, not ready", report.Readiness)
	}
	for _, device := range report.Devices {
		if device.ID == inc.Target.GPUUUID &&
			device.Kind == types.AcceleratorDevicePhysical &&
			device.Family == types.AcceleratorFamilyGPU {
			return true, ""
		}
	}
	return false, fmt.Sprintf("GPU %s is missing from the current inventory", inc.Target.GPUUUID)
}

// verifyDriverClockMargin is how much later than the controller's entry into
// VERIFYING the agent must have stamped a driver probe for it to count. The
// stamp is the agent's clock and the entry the controller's; a probe the agent
// took before the last step but stamped ahead by less than this margin is not
// taken for one after it. A late stamp only waits for the next probe.
const verifyDriverClockMargin = time.Minute

// reportedAfterStep reports whether the agent stamped the report later than
// the incident's entry into VERIFYING by verifyDriverClockMargin. A report
// from before the last step ended says nothing about the GPU after it.
func reportedAfterStep(report *types.AgentAcceleratorReport, inc *types.Incident) bool {
	return report.ObservedAt.After(inc.StateChangedAt.Add(verifyDriverClockMargin))
}

// Depth notes of a resolution on a node whose GPUs cannot be reset.
const (
	verifiedWithoutResetDepth           = "driver answered after the step"
	verifiedWithoutResetDCGMDepth       = "driver answered after the step; device health not checked (DCGM does not answer the agent)"
	verifiedWithoutResetNoClientDepth   = "driver answered after the step; device health not checked (the agent has no DCGM client)"
	verifiedWithoutResetNotStartedDepth = "driver answered after the step; device health not checked (the agent's DCGM client did not start)"
)

// verifiedWithoutReset accepts a degraded NVIDIA report as evidence of
// recovery when the node offers no reset for its GPUs, as on the cloud VMs
// tested so far, and nothing else is wrong but, at most, a DCGM that does not
// answer the agent or an agent with no DCGM client: the topology is verified
// unpartitioned, the target is a physical GPU in the report, and its driver
// probe is healthy, current, and stamped after the incident entered VERIFYING
// (verifyDriverClockMargin). It returns the depth note for the resolution,
// which tells them apart, and a client that did not start from both.
func verifiedWithoutReset(report *types.AgentAcceleratorReport, inc *types.Incident, now time.Time) (string, bool) {
	if report.Readiness != types.AcceleratorReadinessDegraded ||
		report.TopologySafety != types.AcceleratorTopologyVerifiedUnpartitioned {
		return "", false
	}
	reset, dcgm, notStarted := false, false, false
	for _, reason := range report.ReadinessReasons {
		switch {
		case types.ResetUnavailable(reason):
			reset = true
		case types.DCGMNotAvailable(reason):
			dcgm = true
			notStarted = notStarted || types.DCGMClientNotStarted(reason)
		default:
			return "", false
		}
	}
	if !reset {
		return "", false
	}
	for _, device := range report.Devices {
		if device.ID != inc.Target.GPUUUID || device.Kind != types.AcceleratorDevicePhysical ||
			device.Family != types.AcceleratorFamilyGPU {
			continue
		}
		at := device.DriverHealthyAt
		if at == nil || !at.After(inc.StateChangedAt.Add(verifyDriverClockMargin)) || at.After(now) ||
			now.Sub(*at) > verifyEvidenceMaxAge {
			return "", false
		}
		switch {
		case types.NoDCGMClient(report.ReadinessReasons):
			return verifiedWithoutResetNoClientDepth, true
		case notStarted:
			return verifiedWithoutResetNotStartedDepth, true
		case dcgm:
			return verifiedWithoutResetDCGMDepth, true
		}
		return verifiedWithoutResetDepth, true
	}
	return "", false
}

// verifyAgainstObservationReport verifies a device-scoped incident of a
// vendor this build cannot attest against that vendor's observation-only
// accelerator report, posted by an accelerator adapter in the agent.
//
// found is false when there is no current report for the (node, vendor): the
// caller then keeps the heartbeat-only path. With a current report, the
// resolution needs the report not to be not-ready (an observation-only
// report is "degraded" at best, by design) and the target device to be in
// its inventory as a physical GPU. The note names the depth: an inventory and
// health observation, not an attested runtime.
func (c *Controller) verifyAgainstObservationReport(ctx context.Context, inc *types.Incident, vendor types.AcceleratorVendor) (ok bool, reason string, found bool) {
	reports, isReportStore := c.store.(store.AcceleratorReportStore)
	if !isReportStore {
		return false, "", false
	}
	report, err := reports.GetAcceleratorReport(ctx, inc.Target.Node, vendor)
	if err != nil || report == nil || time.Since(report.ObservedAt) > verifyEvidenceMaxAge {
		return false, "", false
	}
	if uid := repairNodeUID(inc); uid != "" && report.NodeUID != uid {
		return false, verifyNodeUnconfirmed, true
	}
	if !reportedAfterStep(report, inc) {
		return false, fmt.Sprintf("no %s accelerator report since the last step ended", vendor), true
	}
	if report.Readiness == types.AcceleratorReadinessNotReady {
		return false, fmt.Sprintf("%s accelerator report is not ready: %s", vendor, strings.Join(report.ReadinessReasons, "; ")), true
	}
	for _, device := range report.Devices {
		if device.ID == inc.Target.GPUUUID &&
			device.Kind == types.AcceleratorDevicePhysical &&
			device.Family == types.AcceleratorFamilyGPU {
			return true, fmt.Sprintf("verified against the %s observation-only accelerator report (readiness %s): the device is present; the runtime is not attested", vendor, report.Readiness), true
		}
	}
	return false, fmt.Sprintf("GPU %s is missing from the current %s inventory", inc.Target.GPUUUID, vendor), true
}

// verifyWithoutCurrentReport decides what a missing or stale accelerator
// report means for a GPU-scoped incident whose vendor this build CAN attest.
// absence is the operator-facing reason the report path produced.
//
// The operator-managed agent is started with --nvidia-controller-profile and
// asks the controller, every tick, which AcceleratorRuntimeProfile selects
// its node. On "none" (204) it deliberately holds observation and posts no
// report at all — the default-deny that keeps a DaemonSet from claiming
// capabilities during a rollout or a selector change. That answer is a
// property of the installation, not of the agent's health, and an ordinary
// Enabled install ships no profile: the standard samples, the Helm chart and
// deploy/install.sh create none, and a profile is documented as a contract
// that NARROWS accelerator actions, never as a prerequisite for closing an
// incident.
//
// So "no report" has two causes with opposite meanings, and the controller
// must ask the same question the agent asked to tell them apart:
//
//   - a profile selects the node, and there is still no current report: the
//     agent was told to report and has not. That is a degraded agent, and the
//     resolution fails closed exactly as before;
//   - no profile selects the node: the report cannot arrive by construction.
//     Holding for it is the AMD dead end again — the incident sits out the
//     evidence deadline and parks in NEEDS_HUMAN after the cordon and drain,
//     with a reason naming no action anybody can take, and every incident on
//     a healthy Enabled fleet ends that way. Run 12 of the hardware stand was
//     the first real-mode, device-scoped resolution ever attempted on a real
//     driver, and it ended there. Without a profile no accelerator-runtime
//     action (reset, quiesce) can have been admitted for this incident
//     either, so the ladder that ran was platform actions only — the same
//     ladder a node-scoped incident runs, verified on the same evidence: the
//     durable heartbeat already checked, plus the quiet window. The reduced
//     depth is named in the resolve audit entry and logged once per node.
//
// Anything in between — labels unavailable, overlapping profiles — cannot say
// what the agent was told, and fails closed with the cause in the reason.
func (c *Controller) verifyWithoutCurrentReport(ctx context.Context, inc *types.Incident, vendor types.AcceleratorVendor, absence string) (bool, string) {
	selected, err := c.AcceleratorObservationProfile(ctx, inc.Target.Node, repairNodeUID(inc), vendor)
	if err != nil {
		return false, absence + "; cannot tell whether a runtime profile selects the node: " + c.ownReason(inc.ID, err)
	}
	if selected != nil {
		return false, absence
	}
	c.logNoProfileVerificationOnce(inc, vendor)
	return true, fmt.Sprintf("verified on the agent heartbeat: no %s accelerator runtime profile selects the node, so its agent holds observation and no report can exist", vendor)
}

// logNoProfileVerificationOnce records, once per (node, vendor), that an
// incident was verified on the heartbeat alone because no runtime profile
// selects the node. Once per pair rather than per incident: it is a statement
// about the installation and the machine, not about any one fault.
func (c *Controller) logNoProfileVerificationOnce(inc *types.Incident, vendor types.AcceleratorVendor) {
	if !c.logOnce.first("no-profile-verify/" + inc.Target.Node + "/" + string(vendor)) {
		return
	}
	c.log.Warn("verifying a remediation on the agent heartbeat alone: no accelerator runtime profile selects this node, so its agent holds observation and never posts a report; create an AcceleratorRuntimeProfile selecting the node to verify device-scoped incidents against a runtime report",
		"node", inc.Target.Node, "vendor", vendor, "incident", inc.ID)
}

// attestedRuntimeVendors are the accelerator vendors THIS BUILD can attest at
// runtime — the vendors for which an internal/accelerator adapter exists and
// an agent can therefore produce a report.
//
// It is a property of the build, not of the fleet. A vendor absent here has no
// report to wait for, so anything that blocks on one must take a different
// path rather than waiting forever. TestAttestedVendorsMatchTheAdapters fails
// the build if an adapter package lands without being listed.
var attestedRuntimeVendors = map[types.AcceleratorVendor]bool{
	types.AcceleratorVendorNVIDIA: true,
}

func vendorRuntimeAttested(v types.AcceleratorVendor) bool {
	return attestedRuntimeVendors[v]
}

// logReducedVerificationOnce records, once per (node, vendor), that an
// incident was verified on the heartbeat alone because this build cannot
// attest its vendor's runtime. Once per pair rather than per incident: it is a
// statement about the build and the machine, not about any one fault.
func (c *Controller) logReducedVerificationOnce(inc *types.Incident, vendor types.AcceleratorVendor) {
	if !c.logOnce.first("reduced-verify/" + inc.Target.Node + "/" + string(vendor)) {
		return
	}
	c.log.Warn("verifying a remediation on the agent heartbeat alone: this build has no runtime adapter for the incident's accelerator vendor, so no report can attest the device",
		"node", inc.Target.Node, "vendor", vendor, "incident", inc.ID)
}

// recoverOrphanedExecution handles EXECUTING incidents with no running step
// goroutine — a controller restart mid-step. An agent step whose action is
// queued is resumed (resumeQueuedStep); any other step is re-evaluated and
// run again, which deterministic action IDs make idempotent.
func (c *Controller) recoverOrphanedExecution(ctx context.Context, inc *types.Incident) error {
	if resumed, err := c.resumeQueuedStep(ctx, inc); resumed || err != nil {
		return err
	}
	return c.transition(ctx, inc, types.StateEvaluating, "system", stepRecoverAction,
		stepRecoverResult, nil)
}

// markStepEnd is params with types.AuditDetailParam, empty unless set, when
// the record is the controller's move out of EXECUTING to EVALUATING or
// VERIFYING: a step's end, or one of the controller's own. Such a record
// without it was written by an earlier release, where the two cannot be
// told apart (types.WithholdDetails).
func markStepEnd(from, to types.IncidentState, actor string, params map[string]string) map[string]string {
	if !types.StepEndRecord(from, to, actor) {
		return params
	}
	if _, ok := params[types.AuditDetailParam]; ok {
		return params
	}
	return withDetail(params, "")
}

// transition applies a validated state change and persists the incident and
// its audit entry in one store transaction (the statemachine contract).
var errRepairStepBusy = errors.New("another repair step is active on the node")

func (c *Controller) transition(ctx context.Context, inc *types.Incident, to types.IncidentState, actor, action, result string, params map[string]string) error {
	if to == types.StateNeedsHuman {
		return errors.New("NEEDS_HUMAN requires a handover")
	}
	return c.transitionWithRepairStep(ctx, inc, to, actor, action, result, params, "", false)
}

func (c *Controller) transitionWithRepairStep(ctx context.Context, inc *types.Incident, to types.IncidentState, actor, action, result string, params map[string]string, wire string, completed bool) error {
	return c.transitionWithAudit(ctx, inc, to, actor, action, result, params, wire, completed, nil)
}

// transitionWithAudit is transitionWithRepairStep with also, audit entries
// appended after the transition's own in its transaction: written with the
// transition or not at all. An entry without a time gets the transition's.
func (c *Controller) transitionWithAudit(ctx context.Context, inc *types.Incident, to types.IncidentState, actor, action, result string, params map[string]string, wire string, completed bool, also []*types.AuditEntry) error {
	from := inc.State
	if err := playbook.Transition(inc, to); err != nil {
		return err
	}
	// A round that ends anywhere but in its own step's execution — rejected,
	// expired, resolved by hand, quarantined — ended without the disruption
	// the advisory announced, so the notice is withdrawn, best effort, after
	// the state change below commits.
	// Only a COMMITTED change withdraws: playbook.Transition has already
	// moved inc.State in memory, so the deferred check is on the transaction
	// below, never on the field — a transition that lost its conflict check
	// never happened, and the notice it would have ended still stands.
	withdraw := from == types.StateAwaitingApproval && to != types.StateExecuting
	round := inc.ApprovalEpoch
	committed := false
	if withdraw {
		defer func() {
			if committed {
				c.withdrawCheckpointAdvisories(ctx, inc, round)
			}
		}()
	}
	now := time.Now()
	// fence: the caller's snapshot of when the incident last changed shape.
	// StateChangedAt is the WRITE-FENCE for every non-state field rewrite:
	// ingest never touches it (only UpdatedAt/SignalSeen), while the janitor's
	// quiesce rewind — which moves StepIndex without changing State — bumps
	// it deliberately. Guarding on it below turns a rewind that landed
	// between this caller's ListIncidents snapshot and this transition into a
	// detected conflict instead of a silent un-rewind (the janitors run on
	// their own goroutine since round 8, so this interleaving is real).
	fence := inc.StateChangedAt
	inc.UpdatedAt = now
	inc.StateChangedAt = now
	if to == types.StateResolved {
		inc.ResolvedAt = &now
	}
	// A halting transition clears the durable slot bit in the SAME transaction
	// that halts the incident, and releases the in-memory gate slot only if
	// the FRESH row still held the bit — so two racing halting paths release
	// exactly once (the loser fails fresh.State != from and the version
	// guard), and a crash after commit loses nothing: the bit is durably 0
	// and the dead process's gate memory dies with it.
	release := false
	hadSlotBit := inc.RemediationSlotHeld
	if to.Halted() {
		release = hadSlotBit
		inc.RemediationSlotHeld = false
	}
	observed, observationSaved := c.transitionNodeContext(ctx, inc, from, to, action)
	params = markStepEnd(from, to, actor, c.decisionNodeContext(observed, inc.Target.Node, params))
	ending := takePendingStepAudit(ctx, inc, from)
	notice := takeNotice(ctx, inc, to)
	request := takeOperatorRequest(ctx, inc)
	var noticeID int64
	stepBusy := false
	if err := c.store.WithTx(ctx, func(tx store.Tx) error {
		if request != nil {
			if err := request.claim(ctx, tx); err != nil {
				return err
			}
		}
		// Re-read the row inside the transaction and apply the change to the
		// fresh copy rather than persisting this goroutine's snapshot. A long
		// step runs in its own goroutine off a snapshot captured at
		// ListIncidents; while it ran, a concurrent ingest may have bumped
		// SignalSeen. Writing the stale snapshot back would erase that count
		// (and, under a READ COMMITTED backend, could regress state/StepIndex).
		// The reconcile path owns state and playbook progress; what other
		// writers own comes from the fresh row (takeUnfenced), and the change
		// fails closed if the state OR the fence moved out from under us.
		fresh, err := tx.GetIncident(ctx, inc.ID)
		if err != nil {
			return err
		}
		if fresh.State != from || !fresh.StateChangedAt.Equal(fence) {
			return store.ErrConflict
		}
		if older, err := decidedOnOlderSignals(ctx, tx, inc, fresh, from, to, actor, action); err != nil {
			return err
		} else if older {
			return store.ErrConflict
		}
		if ending != nil {
			// The ending step's outcome comes first: what reads the trail
			// below, and later, sees it before the state that follows.
			for _, entry := range ending.entries {
				entry.Time = now
				if err := tx.AppendAudit(ctx, entry); err != nil {
					return err
				}
			}
		}
		if to.Halted() && !cloudOperationUnsettled(fresh) {
			release := tx.ReleaseNodeRepairStep
			if to.Terminal() {
				// Closing the incident is the operator's decision about a
				// reboot whose outcome was unknown.
				release = tx.ReleaseHeldRepairStep
			}
			if err := release(ctx, inc.ID); err != nil {
				return err
			}
		}
		if completed {
			if err := tx.ReleaseRepairStep(ctx, inc.ID); err != nil {
				return err
			}
		} else if wire != "" {
			device, guarded := repairStepScope(wire)
			if uid := repairNodeUID(fresh); guarded && uid != "" {
				var agentActionID string
				if wire == "agent.gpu_reset" || wire == "agent.reboot" {
					agentActionID = actionID(inc)
				}
				admitted, err := tx.ClaimRepairStep(ctx, fresh.Target.Node, uid, inc.ID, agentActionID, device, now)
				if err != nil {
					return err
				}
				if !admitted {
					stepBusy = true
					return nil // commit the wait audit without advancing the incident
				}
			}
		}
		if to.Halted() {
			release = release && fresh.RemediationSlotHeld
		}
		takeUnfenced(inc, fresh)
		if err := tx.UpdateIncident(ctx, inc); err != nil {
			return err
		}
		releaseRepair, releaseFollowers, err := releasedByClose(inc, from, to, action, params, func() ([]*types.AuditEntry, error) {
			return tx.AuditTrail(ctx, inc.ID)
		})
		if err != nil {
			return err
		}
		// A rejected first approval can also release the node before execution.
		if from == types.StateAwaitingApproval && to == types.StateNeedsHuman && params["approval_decision"] == string(types.ApprovalRejected) && !cloudOperationUnsettled(fresh) {
			entries, err := tx.AuditTrail(ctx, inc.ID)
			if err != nil {
				return err
			}
			// A rewound playbook can be at step zero after an earlier
			// execution. Only release when no step ever started.
			releaseRepair, releaseFollowers = true, true
			for _, entry := range entries {
				if entry.ToState == types.StateExecuting {
					releaseRepair = false
					break
				}
			}
		}
		if releaseRepair && releaseFollowers {
			if _, err := tx.ReleaseRepairFollowers(ctx, inc.ID, now, result); err != nil {
				return err
			}
		}
		if releaseRepair {
			if err := tx.ReleaseNodeRemediation(ctx, inc.ID); err != nil {
				return err
			}
		}
		entry := &types.AuditEntry{
			IncidentID: inc.ID, Time: now, FromState: from, ToState: to,
			Actor: actor, Action: action, Params: params, Result: result, DryRun: inc.DryRun,
		}
		row := auditRow(entry)
		switch {
		case row.StartsStep():
			// Only a live admission carries the wire action. The outcome
			// records a later emergency stop independently of this decision.
			entry.DryRun = wire == ""
		case row.UncheckedResolution(), row.RunMode() == auditrows.RunSimulated:
			entry.DryRun = true
		case row.VerificationResolution(), row.LeavesStep() && actor == "system" && (result == types.StepCompleteNote || result == types.PlaybookCompleteNote):
			entry.DryRun = false
		}
		if err := tx.AppendAudit(ctx, entry); err != nil {
			return err
		}
		if to != types.StateExecuting {
			if err := withdrawQueuedActions(ctx, tx, fresh, to, now); err != nil {
				return err
			}
		}
		for _, entry := range also {
			if entry.Time.IsZero() {
				entry.Time = now
			}
			if err := tx.AppendAudit(ctx, entry); err != nil {
				return err
			}
		}
		if request != nil {
			request.event.Time = now
			if err := request.audit(ctx, tx); err != nil {
				return err
			}
		}
		if notice != nil {
			// The notice of the change is stored with it.
			noticeID, err = c.addNotice(ctx, tx, notice.row(inc))
			if err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		if to.Halted() {
			// The halting write never committed; restore the caller's snapshot.
			inc.RemediationSlotHeld = hadSlotBit
		}
		observationSaved(err)
		return err
	}
	if stepBusy {
		// The incident did not change: the next pass makes the same try.
		observationSaved(errRepairStepBusy)
		inc.State = from
		inc.StateChangedAt = fence
		return errRepairStepBusy
	}
	observationSaved(nil)
	committed = true
	if notice != nil {
		notice.id = noticeID
	}
	if from == types.StateExecuting {
		// The incident just left EXECUTING. If a per-step slot was seeded for it
		// on leadership acquisition, hand it back now: recovery either re-admits
		// it through the normal admission path (next reconcile) or closes it.
		// No-op for any incident that was not seeded.
		c.releaseRecoveredSlot(inc.ID)
	}
	if release && c.gate != nil {
		// A promotion preserves PCIAddr, and the safety gate keys every target
		// with a PCI address by that immutable physical identity. A stale step
		// snapshot therefore releases the same reservation as the promoted row,
		// without a post-commit re-key race.
		c.releaseRemediationSlot(inc)
	}
	// Any committed transition ends the arming-in-flight hold epoch: if the
	// incident re-enters EVALUATING later, the propagation grace starts over
	// from its next first observation.
	c.clearArmingHold(inc.ID)
	// And what the controller knows of a provider hold: the incident no
	// longer waits where it did.
	c.forgetProviderHold(inc.ID)
	// A request for approval is about the held step: its hold goes on.
	if to != types.StateAwaitingApproval {
		c.forgetUnreadTrail(inc.ID)
	}
	// Scheduler feedback rides on the committed transition, never on the
	// attempt: a node must not be marked degraded by a transition that lost its
	// conflict check and never happened.
	c.syncDegradedTaint(ctx, inc, from, to)
	if to.Terminal() {
		c.recordRecoveryOutcome(ctx, inc, to)
	}
	return nil
}

// recordRecoveryOutcome emits the outcome metrics once per incident, on the
// committed TERMINAL transition: how long it was open, whether it came back,
// and how much accelerator capacity was degraded meanwhile. Everything else
// the controller exports is process telemetry; this is what the fleet got
// back, which is the number a capacity owner actually budgets against.
//
// Terminal, not Halted. NEEDS_HUMAN is halted but reversible — a human can
// resolve it or send it back to EVALUATING — and measuring there charged the
// SAME incident again, in full from its open time, at every park. A single
// incident cycling park/unpark three times reported four times its real
// degraded GPU-seconds, unbounded in the number of cycles, and inflated the
// stacked dashboard panel past the fleet's actual capacity. RESOLVED and
// EXPIRED are the states nothing returns from, so each incident lands here
// exactly once.
//
// Dry-run incidents are excluded for the reason the protection metrics
// exclude them: dry-run executes nothing, so nothing was recovered. Counting
// them would make a default install — dry-run is the shipped default —
// report GPU-hours "returned to service" by a system that took no action at
// all, which is the one number this feature exists to be trusted on.
//
// The LIVE gate decides that, not the flag stamped when the incident opened.
// Execution consults the live gate, so an incident opened Enabled and switched
// to DryRun mid-ladder simulates every remaining step while still carrying
// DryRun=false — and charging it here would report exactly the GPU-hours the
// paragraph above refuses to report, to an operator who had just pressed stop.
// For a live resolution the counter also checks the stored action evidence.
func (c *Controller) recordRecoveryOutcome(ctx context.Context, inc *types.Incident, to types.IncidentState) {
	if inc.OpenedAt.IsZero() || c.effectiveDryRun(ctx, inc) {
		return
	}
	duration := time.Since(inc.OpenedAt).Seconds()
	if duration < 0 {
		return
	}
	outcome := strings.ToLower(string(to))
	class := string(inc.Class)
	metrics.IncidentDuration.WithLabelValues(class, outcome).Observe(duration)
	if inc.Class == types.ClassCloudInterruption || detect.LifetimeCount(inc.Class) {
		// An announced interruption degrades nothing and recovers nothing,
		// and neither does a count of errors over a GPU's life: the GPU
		// kept serving while its incident was open.
		return
	}
	if to == types.StateResolved {
		// An incident that never minted an approval round was handled end to
		// end without a human decision — the automation's actual yield.
		unattended := "false"
		if inc.ApprovalEpoch == 0 {
			unattended = "true"
		}
		executed, err := c.store.VerifiedStepResults(ctx, []string{inc.ID})
		if err != nil {
			c.log.Warn("reading recovery counter evidence", "incident", inc.ID, "error", err)
		} else if remediationOutcome(executed[inc.ID], false) {
			metrics.IncidentsRecovered.WithLabelValues(class, unattended).Inc()
		}
	}
	metrics.DegradedGPUSeconds.WithLabelValues(class, outcome).
		Add(duration * float64(c.affectedGPUs(ctx, inc, false)))
	if len(inc.Accelerators) == 0 {
		metrics.DegradedNodeSecondsDeviceCountUnknown.WithLabelValues(class, outcome).Add(duration)
	}
	for _, a := range inc.Accelerators {
		if a.Count > 0 {
			metrics.DegradedAcceleratorSeconds.WithLabelValues(class, outcome, a.Resource).Add(duration * float64(a.Count))
		}
	}
}

// DegradedGPUs reports how many accelerators sit under a non-terminal,
// non-dry-run incident right now, keyed by problem class and by whether
// automation still owns the incident or a human does.
//
// It lives here rather than in the store because it must expand a node-scoped
// incident with exactly the rule affectedGPUs uses — the two numbers describe
// the same fleet and must not drift — and because a node's GPU inventory is a
// JSON column, so the expansion is not portable SQL.
//
// It exists because kubeneuron_degraded_gpu_seconds_total is charged once, on
// the terminal transition: an incident parked in NEEDS_HUMAN contributes
// nothing to it until somebody closes it, which is precisely the population
// whose capacity is most thoroughly lost. This is the gauge that shows it.
func (c *Controller) DegradedGPUs(ctx context.Context) (map[metrics.DegradedKey]int, error) {
	incidents, err := c.store.ListIncidents(ctx, store.IncidentFilter{States: activeIncidentStates()})
	if err != nil {
		return nil, err
	}
	parked, err := c.store.ListIncidents(ctx, store.IncidentFilter{
		States: []types.IncidentState{types.StateNeedsHuman},
	})
	if err != nil {
		return nil, err
	}
	out := map[metrics.DegradedKey]int{}
	for _, group := range [][]*types.Incident{incidents, parked} {
		for _, inc := range group {
			if inc.DryRun || inc.Class == types.ClassCloudInterruption || detect.LifetimeCount(inc.Class) {
				// Dry-run executes nothing, so it neither degrades nor
				// recovers anything — the same exclusion the counter and the
				// report both apply. An interruption the cloud announced is
				// not a degraded node either, and a count of errors over a
				// GPU's life is not a degraded GPU.
				continue
			}
			owner := "automation"
			if inc.State == types.StateNeedsHuman {
				owner = "human"
			}
			out[metrics.DegradedKey{Class: string(inc.Class), Owner: owner}] += c.affectedGPUs(ctx, inc, true)
		}
	}
	return out, nil
}

// affectedGPUs is how many GPUs the incident covered: the GPUs it recorded
// when it opened, the count its report rows use. Without that record, none
// on a node whose accelerators are TPU chips or AWS Neuron devices: one for a
// DEVICE-scoped incident (a UUID or a bus address names one card), the node's
// whole inventory for a node-scoped one.
// Unknown inventory counts as one — undercounting is the honest failure
// direction for a capacity number.
//
// The fallback is not silent. A node-scoped incident on an 8-GPU node charged
// as one device understates recovered capacity eightfold, and the number ends
// up in front of whoever pays for the fleet; if that is happening because the
// store could not be read, somebody has to be able to find out why. The
// reporting-side twin of this fallback is Report.AssumedSingleGPU, which
// counts how often it was taken. open is true for the degraded GPU gauge,
// which counts the open incidents on every scrape: it says so, once per
// incident.
func (c *Controller) affectedGPUs(ctx context.Context, inc *types.Incident, open bool) int {
	// GPUs only: an incident that recorded TPU chips or AWS Neuron devices
	// is no GPU.
	if n, ok := recordedGPUs(inc); ok {
		return n
	}
	// One device, whether or not we know its UUID. A bus address names a card
	// as precisely as a UUID does for this purpose — see IsDeviceScoped.
	if inc.Target.IsDeviceScoped() {
		return 1
	}
	var node *types.Node
	var err error
	if inc.DeletedNodeGPUs != nil {
		if *inc.DeletedNodeGPUs > 0 {
			return *inc.DeletedNodeGPUs
		}
		// A saved zero takes the same logged fallback as an empty inventory.
	} else {
		node, err = c.store.GetNode(ctx, inc.Target.Node)
		if !matchesIncidentInventory(inc, node) {
			node = nil
		}
	}
	switch {
	case err == nil && node != nil && !coversGPU(inc, node):
		return 0
	case err != nil:
		if !open {
			c.log.Warn("cannot read a node's GPU inventory; charging its incident one GPU, so recovered capacity is understated",
				"node", inc.Target.Node, "incident", inc.ID, "err", err)
		} else if c.logOnce.first("degraded-gpus-read/" + inc.ID + "/" + err.Error()) {
			c.log.Warn("cannot read a node's GPU inventory; the degraded GPU gauge counts its open incident as one GPU",
				"node", inc.Target.Node, "incident", inc.ID, "err", err)
		}
		return 1
	case node == nil || len(node.GPUs) == 0:
		if !open {
			c.log.Info("a node-scoped incident closed on a node with no registered GPU inventory; charging it one GPU",
				"node", inc.Target.Node, "incident", inc.ID)
		} else if c.logOnce.first("degraded-gpus-inventory/" + inc.ID) {
			c.log.Info("an open node-scoped incident is on a node with no registered GPU inventory; the degraded GPU gauge counts it as one GPU",
				"node", inc.Target.Node, "incident", inc.ID)
		}
		return 1
	}
	return len(node.GPUs)
}

// verifyWaitAction is the audit row that says what a VERIFYING incident
// waits for, written when the reason changes.
const verifyWaitAction = "verify-waiting"

// noteVerifyWait records why verification holds, once per reason since the
// incident entered VERIFYING, so the operator sees it before the deadline.
func (c *Controller) noteVerifyWait(ctx context.Context, inc *types.Incident, reason string) error {
	trail, err := c.decisionTrail(ctx, inc.ID)
	if err != nil {
		return err
	}
	for i := len(trail) - 1; i >= 0; i-- {
		e := trail[i]
		if e.Action == verifyWaitAction {
			if e.Result == reason {
				return nil
			}
			break
		}
		if e.FromState != e.ToState && e.ToState == types.StateVerifying {
			break
		}
	}
	return c.appendAudit(ctx, inc, "system", verifyWaitAction, reason)
}

// appendAudit records an event that does not change state (e.g. a failed
// step before escalation decides the next state).
func (c *Controller) appendAudit(ctx context.Context, inc *types.Incident, actor, action, result string) error {
	return c.store.AppendAudit(ctx, &types.AuditEntry{
		IncidentID: inc.ID, Time: time.Now(),
		FromState: inc.State, ToState: inc.State,
		Actor: actor, Action: action, Result: result, DryRun: inc.DryRun,
	})
}

// markRecoveryHeld adds an empty AuditDetailParam to the params of a
// recovery-held row: its reason is KubeNeuron's own sentence, which an
// ordinary read shows. Old rows without it are withheld.
func markRecoveryHeld(action string, params map[string]string) map[string]string {
	if !types.RecoveryHeldRecord(action) {
		return params
	}
	return withDetail(params, "")
}

// --- helpers ---

func (c *Controller) isInFlight(id string) bool {
	c.inFlightMu.Lock()
	defer c.inFlightMu.Unlock()
	return c.inFlight[id]
}

// inFlightIDs returns the incidents whose step is running now.
func (c *Controller) inFlightIDs() map[string]bool {
	c.inFlightMu.Lock()
	defer c.inFlightMu.Unlock()
	ids := make(map[string]bool, len(c.inFlight))
	for id := range c.inFlight {
		ids[id] = true
	}
	return ids
}

func (c *Controller) setInFlight(id string, v bool) {
	c.inFlightMu.Lock()
	defer c.inFlightMu.Unlock()
	if v {
		c.inFlight[id] = true
	} else {
		delete(c.inFlight, id)
	}
}

// observePolicy reads the observation threshold and window for a class.
// Explicit policy params win; otherwise the detection catalog's declared
// threshold ("XID 13 is actionable after 3 occurrences in 1h") applies, so
// the documented catalog semantics are enforced rather than advisory.
// threshold 0 means "never auto-escalate".
// The vendor is part of the lookup: an AMD incident reading an NVIDIA policy's
// threshold escalates on another vendor's timing, which is a decision nobody
// made about hardware nobody looked at.
func (c *Controller) observePolicy(ctx context.Context, class types.ProblemClass, vendor types.AcceleratorVendor) (threshold int, window time.Duration) {
	window = defaultObserveWindow
	if catThreshold, catWindow, ok := c.runtimeConfig(ctx).Catalog.ObservePolicy(class); ok {
		threshold, window = catThreshold, catWindow
	}
	pol, ok := c.runtimeConfig(ctx).Engine.PolicyFor(class, vendor)
	if !ok {
		return threshold, window
	}
	if v, err := strconv.Atoi(pol.Params["threshold"]); err == nil && v > 0 {
		threshold = v
	}
	if d, err := time.ParseDuration(pol.Params["window"]); err == nil && d > 0 {
		window = d
	}
	return threshold, window
}

// isObservePlaybook reports whether a playbook only records and notifies.
func isObservePlaybook(book *playbook.Playbook) bool {
	return len(book.Steps) == 1 && strings.HasPrefix(book.Steps[0].Action, "notify.")
}

func firstNonBlank(ss ...string) string {
	for _, s := range ss {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

// observeOnlyNodeGone reports whether an observe-only signal names a node
// that is no longer there: no Kubernetes Node of that name, or one with a
// different UID than the node the controller knows. A liveness alert built
// from "seen in the last hour but not now" fires for a node removed by a
// scale-down or a replacement; that is not a loss of visibility. When the
// platform cannot tell, the signal opens its incident: it never starts a
// step.
func (c *Controller) observeOnlyNodeGone(ctx context.Context, sig types.Signal) bool {
	if _, ok := detect.ObserveOnly(sig.Class); !ok {
		return false
	}
	identity, ok := c.platform.(platform.NodeIdentity)
	if !ok {
		return false
	}
	uid, found, err := identity.NodeUID(ctx, sig.Target.Node)
	if err != nil {
		c.log.Warn("could not read the node for an observe-only signal", "class", sig.Class, "node", sig.Target.Node, "err", err)
		return false
	}
	if !found {
		c.log.Info("ignoring an observe-only signal for a node that no longer exists", "class", sig.Class, "node", sig.Target.Node)
		return true
	}
	known, err := c.store.GetNode(ctx, sig.Target.Node)
	if err == nil && known.UID != "" && uid != "" && known.UID != uid {
		c.log.Info("ignoring an observe-only signal for a replaced node", "class", sig.Class, "node", sig.Target.Node)
		return true
	}
	return false
}
