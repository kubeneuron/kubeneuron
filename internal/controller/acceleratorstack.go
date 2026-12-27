// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
	"github.com/kubeneuron/kubeneuron/internal/action"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// pinnedAcceleratorEvidence is an in-memory claim that an incident owns an
// accelerator-stack quiesce. For a GPU reset, it also carries the runtime
// attestation captured at the moment the vendor stack was switched off.
//
// The capability gate normally reads the node's latest accelerator report. That
// breaks down for exactly one step: quiescing stops the DCGM host engine, the
// agent's very next report therefore carries no attested runtime version, and
// the gate would deny the reset the quiesce was performed for. The attestation
// was real when it was taken, so the controller keeps it for the short life of
// the playbook and validates against it instead.
//
// The pin lives in memory only, and deliberately so. Persisting it would make a
// snapshot taken before a crash durable, and evidence that outlives the process
// which validated it is exactly what a fail-closed gate must not accept. During
// a running process it also prevents the recovery janitor from restoring a
// node-scoped marker underneath its active owner. After a restart the platform
// still records which nodes are quiesced, so the controller restores them and
// sends any incident still running there back to its quiesce step, which
// re-attests from scratch.
//
// GPU-reset pins carry the REPORT and nothing else that a gate reasons from;
// node-only quiesces use an empty report and retain ownership only. The profile
// and node UID used to be pinned here too, and both are things the controller
// can read live at admission time; keeping them turned a snapshot of evidence
// into a snapshot of the controller's own authority, so a revoked profile went
// on granting resets. Fields removed rather than left unread, because an unused
// field on this struct is an invitation to consult it again.
type pinnedAcceleratorEvidence struct {
	node     string
	report   types.AgentAcceleratorReport
	pinnedAt time.Time
}

// pinAcceleratorEvidence records the evidence for an incident.
func (c *Controller) pinAcceleratorEvidence(incidentID string, pin pinnedAcceleratorEvidence) {
	c.pinnedEvidenceMu.Lock()
	defer c.pinnedEvidenceMu.Unlock()
	if c.pinnedEvidence == nil {
		c.pinnedEvidence = map[string]pinnedAcceleratorEvidence{}
	}
	c.pinnedEvidence[incidentID] = pin
}

// takePinnedAcceleratorEvidence returns the pin for an incident if it is still
// within the evidence age bound. An expired pin is dropped rather than reused:
// evidence does not become truer by being held onto.
func (c *Controller) takePinnedAcceleratorEvidence(incidentID string, now time.Time) (pinnedAcceleratorEvidence, bool) {
	c.pinnedEvidenceMu.Lock()
	defer c.pinnedEvidenceMu.Unlock()
	pin, ok := c.pinnedEvidence[incidentID]
	if !ok {
		return pinnedAcceleratorEvidence{}, false
	}
	if now.Sub(pin.report.ObservedAt) > verifyEvidenceMaxAge {
		delete(c.pinnedEvidence, incidentID)
		return pinnedAcceleratorEvidence{}, false
	}
	return pin, true
}

func (c *Controller) forgetPinnedAcceleratorEvidence(incidentID string) {
	c.pinnedEvidenceMu.Lock()
	defer c.pinnedEvidenceMu.Unlock()
	delete(c.pinnedEvidence, incidentID)
}

// pinnedAcceleratorIncidentIDsByNode maps each pinned node to every incident
// that pinned it. Multiple GPU incidents can legitimately share a node; a
// single map value chosen during map iteration could be terminal while a
// sibling was still resetting, letting the janitor restore the shared stack
// underneath that sibling. The IDs are sorted so recovery provenance and any
// re-attached agent action remain deterministic.
func (c *Controller) pinnedAcceleratorIncidentIDsByNode() map[string][]string {
	c.pinnedEvidenceMu.Lock()
	defer c.pinnedEvidenceMu.Unlock()
	out := make(map[string][]string, len(c.pinnedEvidence))
	for incidentID, pin := range c.pinnedEvidence {
		out[pin.node] = append(out[pin.node], incidentID)
	}
	for node := range out {
		sort.Strings(out[node])
	}
	return out
}

// rewindIncidentsToQuiesce sends any incident still running on this node back to
// its quiesce step.
//
// A controller that restarted has no pinned evidence, so the node was restored
// above and its attestation is valid again — but the incident may have advanced
// past the quiesce and would otherwise run its reset against a node whose stack
// is back up. Re-running the quiesce re-attests, re-pins, and stands the vendor
// components down again, which is the only sequence that can work.
// It reports whether every needed rewind committed: a false return means at
// least one rewind failed or was skipped, and the caller must NOT restore the
// vendor stack yet — restoring would delete the durable quiesce marker that
// makes this retryable, leaving an un-rewound incident to run its reset
// against a restored stack.
func (c *Controller) rewindIncidentsToQuiesce(ctx context.Context, node string) bool {
	incidents, err := c.store.ListIncidents(ctx, store.IncidentFilter{
		States: []types.IncidentState{
			types.StateEvaluating, types.StateExecuting, types.StateAwaitingApproval,
		},
	})
	if err != nil {
		c.log.Warn("listing incidents for quiesce rewind failed", "node", node, "err", err)
		return false
	}
	complete := true
	for _, inc := range incidents {
		if inc.Target.Node != node {
			continue
		}
		if c.isInFlight(inc.ID) {
			// A step goroutine still owns this incident. Rewinding its StepIndex
			// here would be silently clobbered by that goroutine's post-step
			// transition: transition takes the fresh row's Version and writes back
			// this snapshot's StepIndex/Attempt, un-rewinding the incident. Skip
			// it, exactly as resolveIncidentsOnVanishedNodes does; the next
			// janitor pass rewinds it if it is still past the quiesce step — and
			// the marker survives because we report incomplete below.
			complete = false
			continue
		}
		if _, ok := savedSuccessorHandover(inc); ok {
			// Its next pass sends it to an operator and runs no step. As
			// another attempt it would no longer have that handover.
			continue
		}
		book, ok := c.runtimeConfig(ctx).Engine.Playbook(inc.Playbook)
		if !ok {
			continue
		}
		index, found := quiesceStepIndex(book)
		if !found || inc.StepIndex <= index {
			continue
		}
		c.log.Info("rewinding incident to its quiesce step after recovering the node",
			"incident", inc.ID, "node", node, "from_step", inc.StepIndex, "to_step", index)
		// Bumping StateChangedAt here is the WRITE-FENCE that makes this
		// field-only rewrite safe against the concurrently-running walk:
		// transition() and parkForApproval() conflict when the fresh row's
		// StateChangedAt differs from their caller's snapshot, so a walk
		// advance that listed this incident BEFORE the rewind cannot silently
		// write its stale StepIndex back over it. The bump also keeps the
		// approval-TTL anchor honest, and requestMismatch re-parks any
		// pending decision against the rewound step.
		inc.StateChangedAt = time.Now()
		inc.StepIndex = index
		// Bump Attempt rather than zeroing it. Action IDs are hash(incident,
		// stepIndex, attempt); a rewound quiesce that reused attempt 0 would
		// recompute the *same* ID as the original, already-'done' action, so the
		// executor would replay the old success without actually standing the
		// vendor stack down again — and the reset would then run against a node
		// whose stack the janitor just brought back up. A monotonic bump gives
		// the rewound step a fresh identity so it truly re-executes, while a
		// genuine same-attempt retry after failover (StepIndex still at or before
		// the quiesce step, handled elsewhere) keeps its ID and still dedupes.
		if err := c.beginAttempt(ctx, inc, quiesceAgainAction, quiesceAgainResult, nil, false); err != nil {
			c.log.Warn("rewinding incident failed", "incident", inc.ID, "err", err)
			complete = false
		}
	}
	return complete
}

// quiesceStepIndex finds the step that stands the vendor stack down. The wire
// spelling comes from the registry record, not a literal, so a renamed or
// second quiesce-class action cannot silently miss the rewind.
func quiesceStepIndex(book *playbook.Playbook) (int, bool) {
	def, ok := action.ByPlaybookAction(kubeneuronv1alpha1.ActionQuiesceAcceleratorStack)
	if !ok {
		return 0, false
	}
	for i, step := range book.Steps {
		if step.Action == def.Wire {
			return i, true
		}
	}
	return 0, false
}

// quiesceAcceleratorStack captures the runtime attestation, switches off the
// vendor components that hold the GPU device nodes, and waits for them to go.
//
// Capturing first is the whole point of the ordering: once DCGM is down there
// is no attestation left to capture, and a reset with no attestation must not
// happen. If the evidence is not good enough for a reset right now, nothing is
// switched off at all.
func (c *Controller) quiesceAcceleratorStack(ctx context.Context, inc *types.Incident, step *playbook.Step) (*types.ActionResult, error) {
	controller, ok := c.platform.(platform.AcceleratorStackController)
	if !ok {
		return nil, fmt.Errorf("platform.quiesce_accelerator_stack: platform %q cannot control the accelerator stack", c.platform.Name())
	}
	node := inc.Target.Node
	// Every quiesce needs an ownership pin, not only a per-GPU reset. The
	// marker is node-scoped and the janitor runs concurrently, so a node-target
	// quiesce without one could be mistaken for an abandoned marker between the
	// platform half and the host-side settle. A GPU-target pin also carries
	// reset-grade evidence; a node-target pin carries ownership only.
	if inc.Target.GPUUUID != "" {
		if err := c.pinAcceleratorEvidenceForReset(ctx, inc); err != nil {
			return nil, fmt.Errorf("platform.quiesce_accelerator_stack: refusing to stop monitoring without reset-grade evidence: %w", err)
		}
	} else {
		c.pinAcceleratorEvidence(inc.ID, pinnedAcceleratorEvidence{node: node, pinnedAt: time.Now()})
	}
	quiesced, err := controller.QuiesceAcceleratorStack(ctx, node)
	if err != nil {
		return nil, err
	}
	// The node decides when the device is actually free. Inferring it from pod
	// labels was wrong on a real cluster: a device plugin that came from the
	// machine image rather than the GPU Operator carried different labels, so
	// the controller reported a settled stack while the plugin still held
	// /dev/nvidia0 — and the reset that followed was doomed before it started.
	// This step also releases the node-side holders no label can reach, chiefly
	// the persistence daemon.
	settle, err := c.executeAgentStep(ctx, inc, string(types.ActionQuiesceAcceleratorHost), step)
	if err != nil {
		return nil, fmt.Errorf("platform.quiesce_accelerator_stack: %w", err)
	}
	detail := strings.Join(quiesced, ", ")
	if detail == "" {
		detail = "nothing"
	}
	return okResult(inc, fmt.Sprintf("stopped %s on %s; %s", detail, node, settle.Output)), nil
}

// pinAcceleratorEvidenceForReset validates the live evidence exactly as the
// reset gate would, and pins it.
func (c *Controller) pinAcceleratorEvidenceForReset(ctx context.Context, inc *types.Incident) error {
	report, _, _, err := c.acceleratorEvidenceForReset(ctx, inc.Target)
	if err != nil {
		return err
	}
	c.pinAcceleratorEvidence(inc.ID, pinnedAcceleratorEvidence{
		node:     inc.Target.Node,
		report:   *report,
		pinnedAt: time.Now(),
	})
	return nil
}

// restoreAcceleratorStackStep puts both halves back: the node's own holders
// through the agent, and the vendor components through the platform.
func (c *Controller) restoreAcceleratorStackStep(ctx context.Context, inc *types.Incident, step *playbook.Step) (*types.ActionResult, error) {
	node := inc.Target.Node
	hostResult, err := c.executeAgentStep(ctx, inc, string(types.ActionRestoreAcceleratorHost), step)
	if err != nil {
		return nil, fmt.Errorf("platform.restore_accelerator_stack: %w", err)
	}
	// Keep the platform's durable quiesce marker until the node's own state is
	// restored. If this action fails or the controller dies, recovery still finds
	// the marker and retries instead of silently leaving the host changed.
	restored, err := c.restoreAcceleratorStack(ctx, node)
	if err != nil {
		return nil, err
	}
	c.forgetPinnedAcceleratorEvidence(inc.ID)
	detail := strings.Join(restored, ", ")
	if detail == "" {
		detail = "nothing"
	}
	return okResult(inc, fmt.Sprintf("restored %s on %s; %s", detail, node, hostResult.Output)), nil
}

// restoreAcceleratorStack puts the vendor components back and drops the pin.
func (c *Controller) restoreAcceleratorStack(ctx context.Context, node string) ([]string, error) {
	controller, ok := c.platform.(platform.AcceleratorStackController)
	if !ok {
		return nil, fmt.Errorf("platform %q cannot control the accelerator stack", c.platform.Name())
	}
	return controller.RestoreAcceleratorStack(ctx, node)
}

// restoreAbandonedAcceleratorStacks puts monitoring back on any node whose
// incident is no longer running.
//
// A playbook that quiesces and then fails — a refused reset, a lost approval, a
// controller restart mid-run — must not leave the cluster's GPU monitoring
// switched off. This runs on the reconcile tick, so recovery does not depend on
// the failing playbook reaching a cleanup step.
func (c *Controller) restoreAbandonedAcceleratorStacks(ctx context.Context) {
	controller, ok := c.platform.(platform.AcceleratorStackController)
	if !ok {
		return
	}
	// Ask the platform which nodes are quiesced rather than trusting this
	// process's memory.
	//
	// Persisting the pinned evidence instead was the obvious alternative, and
	// it is the wrong one: it would make a snapshot taken before a crash
	// durable, and evidence that survived the process which validated it is
	// exactly what a fail-closed gate should not accept. Recovering the node
	// and re-running the quiesce re-attests from scratch, which is both safer
	// and simpler.
	missing := c.outstandingAlerts("stack-restore")
	nodes, err := controller.QuiescedNodes(ctx)
	if err != nil {
		c.log.Warn("listing quiesced nodes failed, will retry", "err", err)
		passMissed(ctx)
		return
	}
	if len(missing) > 0 {
		for _, node := range nodes {
			delete(missing, alertKey("stack-restore/"+node, ""))
		}
		c.retireMissingAlerts(missing)
	}
	// ONE bounded wait for the whole pass, not one after another per node: the
	// janitor runs on its own goroutine (round 8), but K quiesced nodes with
	// dead agents must still cost one wait, not K of them — an unbounded pass
	// starves the OTHER janitors sharing this goroutine. The nodes wait side
	// by side, so one whose agent does not answer takes nothing from the
	// others. A node whose wait ran out retries next pass, where its
	// already-enqueued action re-attaches.
	// The end of the host wait can itself be the reason for the alert.
	alertCtx := ctx
	ctx, cancel := context.WithTimeout(ctx, acceleratorHostRestoreWait)
	defer cancel()
	type hostRestore struct {
		node        string
		incidentIDs []string
		err         error
	}
	answers := make(chan hostRestore, len(nodes))
	waiting := 0
	owners := c.pinnedAcceleratorIncidentIDsByNode()
	for _, node := range nodes {
		due := retryDue(ctx, retryKey{node, retryStackRestore})
		incidentIDs, held := owners[node]
		incidentID := strings.Join(incidentIDs, ",")
		if held {
			owned := false
			for _, id := range incidentIDs {
				inc, err := c.store.GetIncident(ctx, id)
				if err != nil && !errors.Is(err, store.ErrNotFound) {
					// The durable marker says the shared stack is down, but a
					// transient store failure leaves us unable to prove that no
					// owner is still resetting. Hold and retry rather than restore
					// underneath a possibly live sibling.
					c.log.Warn("cannot inspect accelerator-stack owner; holding restore", "node", node, "incident", id, "err", err)
					owned = true
					break
				}
				if err == nil && inc != nil && isActiveIncidentState(inc.State) {
					owned = true
					break
				}
			}
			if owned {
				continue // a running or unreadable playbook owns this quiesce
			}
		}
		if !held {
			// Quiesced with no pin behind it: this controller did not perform
			// it, or it restarted since. Either way nothing is driving it, and
			// any incident still on this node must start its quiesce again
			// rather than reset a node whose attestation is gone. Restoring is
			// only safe once every rewind has COMMITTED: the restore deletes
			// the durable marker, so a failed rewind must keep it and retry
			// next pass instead of leaving an un-rewound incident to reset a
			// restored stack.
			if !c.rewindIncidentsToQuiesce(ctx, node) {
				c.log.Warn("holding accelerator stack restore until every incident is rewound", "node", node)
				continue
			}
		}
		if !due {
			// The agent did its half, and the call after it failed less than
			// checkTurnAge ago. Another agent action now would change nothing.
			continue
		}
		// The node's own state is the other half. Restoring only the
		// Kubernetes side would leave the persistence daemon stopped and
		// persistence mode off — a node quietly left in a state nobody chose,
		// with nothing left running to notice.
		waiting++
		go func() {
			answers <- hostRestore{node, incidentIDs, c.restoreAcceleratorHost(ctx, incidentID, node)}
		}()
	}
	// Everything after the wait stays on this goroutine, in the order in which
	// the nodes answer.
	for range waiting {
		answer := <-answers
		node, incidentID := answer.node, strings.Join(answer.incidentIDs, ",")
		if err := answer.err; err != nil {
			metrics.StackRestoreFailures.Inc()
			c.log.Warn("restoring node accelerator state failed, will retry",
				"node", node, "incident", incidentID, "err", err)
			c.reportStuckRestore(alertCtx, node)
			continue
		}
		try, done := retryIn(ctx, retryKey{node, retryStackRestore})
		if !try {
			continue
		}
		restored, err := c.restoreAcceleratorStack(ctx, node)
		done(err)
		if err != nil {
			metrics.StackRestoreFailures.Inc()
			c.log.Warn("restoring accelerator stack failed, will retry",
				"node", node, "incident", incidentID, "err", err)
			c.reportStuckRestore(alertCtx, node)
			continue
		}
		c.forgetStuckRestore(node)
		for _, id := range answer.incidentIDs {
			c.forgetPinnedAcceleratorEvidence(id)
		}
		if len(restored) != 0 {
			c.log.Info("restored accelerator stack on a node no playbook is driving",
				"node", node, "incident", incidentID, "components", strings.Join(restored, ","))
		}
	}
}

// reportStuckRestore tells an operator ONCE per stuck node that its GPU
// monitoring is still down because the janitor's restore keeps failing —
// symmetric with reportStuckCordon. Repeating it every tick would train
// people to ignore it; a controller restart repeats it, which is the right
// way round. forgetStuckRestore clears the mark once a restore succeeds so a
// later relapse is reported again.
func (c *Controller) reportStuckRestore(ctx context.Context, node string) {
	report := c.claimAlert("stack-restore/"+node, "")
	if report == nil {
		return
	}
	report(ctx, notify.NotifyEvent{
		Kind: notify.EventNeedsHuman,
		// A synthetic incident carrier: notifiers render Incident fields, and
		// this condition is node-scoped rather than owned by any live incident.
		Incident: &types.Incident{
			ID:     "janitor/stack-restore/" + node,
			Target: types.Target{Node: node},
			State:  types.StateNeedsHuman,
		},
		Message: fmt.Sprintf(
			"node %s has its GPU monitoring stack quiesced and the automatic restore keeps failing. "+
				"Monitoring stays DOWN on this node until the restore succeeds. Check the node's agent and the controller log.",
			node),
	})
}

func (c *Controller) forgetStuckRestore(node string) {
	c.forgetCordonReported("stack-restore/"+node, "")
}

// newRestoreActionID returns the ID of a new restore attempt. It is random: an
// attempt must be a new action to the agent too, which keeps a durable journal
// keyed on the ID and refuses one it has reported, and an ID derived from the
// queue's rows can come back once those rows are gone. Whether an attempt is
// already in flight is the queue's answer, not the ID's.
func newRestoreActionID() (string, error) {
	var id [8]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(id[:]), nil
}

// restoreAcceleratorHost puts the node's own accelerator state back: the
// persistence daemon and persistence mode that the quiesce turned off.
//
// The action ID is a new one, not a playbook step's, because this runs when no
// step is executing (and, for an unowned quiesce, with no incident either).
// While the node has an unfinished restore of an earlier pass, or of another
// controller, the queue keeps that one and this pass waits for its result.
//
// Action.IncidentID is DELIBERATELY empty. The janitor acts precisely when no
// active incident owns the quiesce — the owner is halted or gone — and the
// terminal-incident claim guard refuses to hand an agent any action stamped
// with a halted incident's ID. Stamping the halted owner (a previous round's
// "provenance" fix) therefore made the restore permanently unclaimable: the
// node's monitoring stayed down and every reconcile tick burned the full
// bounded wait polling an action no agent would ever receive. Provenance
// belongs in params, where the claim guard does not read it.
//
// The wait bound comes from the CALLER's context: every node of a janitor pass
// waits at the same time, for acceleratorHostRestoreWait at most, so a dead
// agent cannot starve the other janitors or the other nodes. The agent keeps
// executing after the janitor stops waiting, and a later pass re-attaches to
// the action while it is in flight. A result that arrives between two passes
// is not collected: the next pass sends another attempt. After a success that
// one changes nothing, because the agent has removed the state it recorded;
// after a failure it tries the recorded state again.
//
// Attempts have no end while the node stays quiesced: one at a time per node,
// at most one new one per janitor pass, and none for checkTurnAge after the
// platform's half failed. Each failed attempt counts in
// metrics.StackRestoreFailures and is logged; reportStuckRestore tells a
// person.
func (c *Controller) restoreAcceleratorHost(ctx context.Context, orphanedIncidentID, nodeName string) error {
	if c.actuator == nil {
		return nil
	}
	node, err := c.nodeFor(ctx, nodeName)
	if err != nil {
		return err
	}
	// Provenance stays in params, where the claim guard does not read it —
	// stamping it on Action.IncidentID made the restore permanently
	// unclaimable, which is why it lives here.
	//
	// It is also present on some passes and absent on others, because the
	// caller only knows the owner when the quiesce was held, and the agent's
	// durable journal rejects a second dispatch of one ID with different
	// params. That is safe only because the ID below is new for each attempt
	// and a re-attach leaves the queued row as it is, so the agent always sees
	// the params the row was created with.
	params := map[string]string{"host_state_key": nodeName}
	if orphanedIncidentID != "" {
		params["orphaned_incident"] = orphanedIncidentID
	}
	actionID, err := newRestoreActionID()
	if err != nil {
		return fmt.Errorf("choosing a restore attempt ID for %s: %w", nodeName, err)
	}

	result, err := c.actuator.Execute(ctx, node, types.Action{
		ID:      actionID,
		Type:    types.ActionRestoreAcceleratorHost,
		Params:  params,
		Timeout: acceleratorHostRestoreTimeout,
	})
	if err != nil {
		return err
	}
	if !result.OK {
		return fmt.Errorf("restore_accelerator_host: %s", firstNonBlank(result.Error, "no detail"))
	}
	return nil
}

// acceleratorHostRestoreTimeout bounds the agent-side execution of one
// automatic host restore attempt. It is retried on the next reconcile tick, so
// a short bound is safe.
const acceleratorHostRestoreTimeout = 2 * time.Minute

// acceleratorHostRestoreWait bounds how long ONE janitor pass may spend
// waiting for restore results, for every quiesced node at the same time. It is
// deliberately much shorter than the actions' execution timeout: the wait
// blocks the janitor goroutine (never the walk, since round 8), while the
// actions themselves keep running on their agents and a later pass re-attaches
// to those in flight. A var only so tests can prove the bound without waiting
// it out.
var acceleratorHostRestoreWait = 30 * time.Second

// isActiveIncidentState reports whether an incident is still being driven.
// The inverse set is defined once, at the type level (IncidentState.Halted),
// shared with the store's claim guard.
func isActiveIncidentState(state types.IncidentState) bool {
	return !state.Halted()
}
