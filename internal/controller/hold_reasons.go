// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// holdRowInterval bounds the hold rows of one incident: while it waits at the
// same step, a changed hold is written at most this often, so two holds that
// alternate (a full cap and a cooldown, a pause read that fails and recovers)
// cannot write a row per tick. The hold in force when the interval has passed
// is the one written. A repeat can replace its reason once sooner (see
// repeatChangeDue). A wait before an impact preview is shown at once.
const holdRowInterval = time.Minute

const unreadablePauseReason = "the node's pause setting could not be read, so the step is held as if the node were paused."

// heldNote is a hold met by one pass of the walk, written when the pass ends.
type heldNote struct {
	step   string // "" for a hold met before the next step is known
	action string
	label  string
	cause  holdCause
	// text and params are a hold worded by its own writer: a policy's limit
	// or a configuration not loaded yet. holdText words every other one.
	text   string
	params map[string]string
	// ifNone: the note is for an incident that shows no hold yet, and gives
	// way to any other.
	ifNone bool
}

// holdCause is what a deferral knows beyond its metric label.
type holdCause struct {
	pauseUnreadable bool
	window          string
	// windowUnread marks a window that is only taken to cover the node,
	// because the node's labels could not be read.
	windowUnread bool
	denial       *safety.Denial
	health       *healthRefusal
	// undecided marks a check that cannot answer yet, where the same label
	// also counts the check's refusal: the step waits for an answer.
	undecided bool
	// interruption is a cloud-interruption step that waits; it has no
	// deferral label.
	interruption *interruptionHold
}

// interruptionHoldKind is why a cloud-interruption step waits.
type interruptionHoldKind int

const (
	interruptionRebalanceOnly interruptionHoldKind = iota + 1
	interruptionLeadNotReached
	interruptionCordonLeft
	interruptionWarningOnly
)

// interruptionHold is what holds a cloud-interruption step.
type interruptionHold struct {
	kind interruptionHoldKind
	// due is the interruption's deadline, assumed when the notice gave none,
	// and start is when the step may start.
	due, start time.Time
	assumed    bool
	// other identifies the cordon owner or the replacement at opening.
	other string
}

func (h *interruptionHold) text() string {
	switch h.kind {
	case interruptionRebalanceOnly:
		return "KubeNeuron has read only a rebalance hint for this node and no interruption notice; no job is asked and KubeNeuron does not cordon the node. The node's notices are read again on every pass."
	case interruptionLeadNotReached:
		deadline := "the interruption deadline " + h.due.UTC().Format(time.RFC3339)
		if h.assumed {
			deadline = "the interruption deadline assumed for this notice, " + h.due.UTC().Format(time.RFC3339) + ","
		}
		return deadline + " is further away than the lead this installation sets (spec.interruption.lead). The step is not started before " + h.start.UTC().Format(time.RFC3339) + " while this deadline and lead stand."
	case interruptionWarningOnly:
		return "This response opened alongside replacement incident " + h.other + ". Only the checkpoint warning can run here."
	case interruptionCordonLeft:
		return "incident " + h.other + " of this node is open, and the cordon is left to it. This step does not start while that incident is open."
	}
	return ""
}

// heldRow is the last hold row written for an incident.
type heldRow struct {
	key  string
	text string
	// since is when the files failed, for a hold on a configuration not
	// loaded: a later failure is a new hold with its own time.
	since string
	at    time.Time
}

// holdTrail turns the holds the walk meets into recovery-held audit rows, one
// per hold and not one per tick. pending lives for one advance; written lives
// while the incident stays in EVALUATING or AWAITING_APPROVAL, and is pruned
// on every walk (keep) and when this controller takes the lead (reset).
type holdTrail struct {
	mu      sync.Mutex
	pending map[string]heldNote
	written map[string]heldRow
}

func (h *holdTrail) note(id string, n heldNote) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.pending == nil {
		h.pending = map[string]heldNote{}
	}
	h.pending[id] = n
}

func (h *holdTrail) take(id string) (heldNote, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	n, ok := h.pending[id]
	delete(h.pending, id)
	return n, ok
}

// met is the note the running advance has left for id, or nil.
func (h *holdTrail) met(id string) *heldNote {
	h.mu.Lock()
	defer h.mu.Unlock()
	if n, ok := h.pending[id]; ok {
		return &n
	}
	return nil
}

func (h *holdTrail) last(id string) (heldRow, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	row, ok := h.written[id]
	return row, ok
}

func (h *holdTrail) remember(id string, row heldRow) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.written == nil {
		h.written = map[string]heldRow{}
	}
	h.written[id] = row
}

func (h *holdTrail) forget(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.written, id)
}

// keep forgets every incident not in held.
func (h *holdTrail) keep(held map[string]bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id := range h.written {
		if !held[id] {
			delete(h.written, id)
		}
	}
	for id := range h.pending {
		if !held[id] {
			delete(h.pending, id)
		}
	}
}

func (h *holdTrail) reset() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pending, h.written = nil, nil
}

// noteHold remembers a hold that says why an incident waits: the node
// pause, a maintenance window, a cooldown, the global pause, the concurrency
// caps, the node's accelerator health at step admission, and the checks that
// cannot answer yet whether the step may run on the node. Every other
// deferral label, and a refusal by the cloud provider, is left to its own
// record.
func (c *Controller) noteHold(inc *types.Incident, step *playbook.Step, label string, cause holdCause) {
	switch label {
	case metrics.DeferNodePaused, metrics.DeferMaintenanceWindow, metrics.DeferPlaybookCooldown,
		metrics.DeferGlobalPause, metrics.DeferConcurrencyCap:
	case metrics.DeferRecoveryUnavailable:
		if cause.health == nil {
			return
		}
	case metrics.DeferAcceleratorEvidence, metrics.DeferConfinement, metrics.DeferProfileAction,
		metrics.DeferUnarmedAgent, metrics.DeferRecycleNotViable:
		if !cause.undecided {
			return
		}
	default:
		return
	}
	n := heldNote{label: label, cause: cause}
	if step != nil {
		n.step, n.action = step.Name, step.Action
	}
	c.holds.note(inc.ID, n)
}

// repeatChangeDue permits one early change to a shown repeat hold. If the
// last row was itself written early, wait a whole interval from that row.
// Read both times from the trail so a restart cannot replenish the allowance.
func repeatChangeDue(trail []*types.AuditEntry, current *types.AuditEntry) bool {
	for i := len(trail) - 1; i >= 0; i-- {
		e := trail[i]
		if e != nil && e != current && auditRow(e).Control("recovery-held") {
			return current.Time.Sub(e.Time) >= holdRowInterval
		}
	}
	return true
}

// recordHold writes the hold the pass met as a recovery-held row, when the
// incident is still in the state the pass read and its readers do not
// already show that hold (types.CurrentHold).
func (c *Controller) recordHold(ctx context.Context, inc *types.Incident, state types.IncidentState) {
	if mark := checkingFirst(ctx); mark != nil && mark.passed {
		return // the walk still advances the incident and records what holds it
	}
	n, ok := c.holds.take(inc.ID)
	if !ok {
		// A pass without a hold may have written a row that ends the last
		// one, as a wait for another repair does: the next hold reads the
		// trail again rather than taking itself as written. The incident is
		// not read here: a step this pass started may be changing it.
		c.holds.forget(inc.ID)
		return
	}
	if inc.State != state {
		return
	}
	c.writeHold(ctx, inc, n)
}

// The walk consumes its pending note before calling writeHold. A sweep
// supplies its own note directly, leaving the walk's note alone.
func (c *Controller) writeHold(ctx context.Context, inc *types.Incident, n heldNote) {
	text := n.text
	if text == "" {
		text = c.holdText(inc, n)
	}
	if text == "" {
		return
	}
	since := n.params["config_reload_failed_since"]
	// A decision clears CurrentHold without changing the state or epoch.
	// Even an unchanged hold needs a fresh row on the decided round.
	var decision types.ApprovalDecision
	if round, _ := ctx.Value(approvalRoundKey{}).(*approvalRound); round != nil && round.decision != nil {
		decision = round.decision.Decision
	}
	key := fmt.Sprintf("%s|%d|%s|%d|%d|%s", inc.State, inc.ApprovalEpoch, inc.Playbook, inc.StepIndex, inc.Attempt, decision)
	now := time.Now()
	row, ok := c.holds.last(inc.ID)
	kind := n.params[types.HeldForParam]
	repeat := kind == types.HeldForRepeatReadiness || kind == types.HeldForReplacementRepeat
	var early bool
	if !ok || repeat {
		// After a restart, a change of leader or a pass without a hold, the
		// trail says which hold was written last and when: the same hold is
		// not written again, and another waits out the interval from that
		// row.
		filter := currentHoldEvidence()
		// A new round can end a preview wait under any step name.
		filter.RepeatedRequests = inc.State == types.StateAwaitingApproval
		trail, err := c.store.AuditMatches(ctx, inc.ID, filter)
		if repeat && err != nil {
			return // Never append a repeat reason blind.
		}
		if err == nil {
			cur := types.CurrentHold(trail)
			if repeat {
				// A sweep can end the hold without going through the walk.
				// Only readiness starts one; other checks can replace it.
				ok = false
				shown := cur != nil && (cur.Params[types.HeldForParam] == types.HeldForRepeatReadiness ||
					cur.Params[types.HeldForParam] == types.HeldForReplacementRepeat)
				if !shown && kind == types.HeldForReplacementRepeat {
					return
				}
				early = shown && repeatChangeDue(trail, cur)
			}
			if cur != nil {
				row, ok = heldRow{key: key, text: cur.Result, since: cur.Params["config_reload_failed_since"], at: cur.Time}, true
				// Restore the first-check note's ifNone behaviour after
				// a restart. Its answer can replace it immediately.
				if strings.HasSuffix(row.text, waitingForFirstCheck) {
					row.at = time.Time{}
				}
			} else if ended := types.CurrentHold(withoutHoldEnds(trail)); ended != nil {
				// A wait or a step result ended the last hold, so no hold
				// is shown and any hold is written, but not within the
				// interval of the row that ended.
				row, ok = heldRow{key: key, at: ended.Time}, true
			}
			if ok {
				c.holds.remember(inc.ID, row)
			}
		}
	}
	if n.ifNone && (ok && row.key == key && row.text != "" || c.showsRecoveryHeld(ctx, inc, key)) {
		return
	}
	// Make a deferred round visible even after a recent hold. The same
	// wait is still written only once, and another ordinary hold waits its turn.
	preview := kind == types.HeldForImpactPreview
	if ok && row.key == key && (row.text == text && row.since == since || !preview && !early && now.Sub(row.at) < holdRowInterval) {
		return
	}
	if err := c.store.AppendAudit(ctx, &types.AuditEntry{
		IncidentID: inc.ID, Time: now, FromState: inc.State, ToState: inc.State,
		Actor: "system", Action: "recovery-held", Params: n.params, Result: text, DryRun: inc.DryRun,
	}); err != nil {
		c.log.Error("recovery-held audit append failed", "incident", inc.ID, "err", stepLogError(err))
		return
	}
	written := heldRow{key: key, text: text, since: since, at: now}
	if n.ifNone {
		written.at = time.Time{} // the first other hold is not kept waiting by it
	}
	c.holds.remember(inc.ID, written)
}

// showsRecoveryHeld reports whether inc's trail shows that the provider, the
// policy's recovery scope or another repair holds it, or cannot be read. The
// answer is remembered, so a queue of incidents does not read its trails on
// every pass.
func (c *Controller) showsRecoveryHeld(ctx context.Context, inc *types.Incident, key string) bool {
	trail, err := c.store.AuditMatches(ctx, inc.ID, store.AuditFilter{Transitions: true, Terminal: true, Actions: []string{
		"verify-owner-replacement", "node-repair-released", "wait-for-repair-step", "wait-for-node-repair",
		"provider-recovery-unavailable", "provider-recovery-available", "recovery-unavailable", "recovery-available", "recovery-available-again"}})
	if err != nil {
		return true
	}
	last := types.RecoveryAvailabilityFromAudit(trail)
	if last == nil || last.Status != "unavailable" {
		return false
	}
	c.holds.remember(inc.ID, heldRow{key: key, text: last.Reason})
	return true
}

// withoutHoldEnds is the trail without the rows that end a hold and change
// neither the state nor the approval round.
func withoutHoldEnds(trail []*types.AuditEntry) []*types.AuditEntry {
	ends := types.HoldSupersedingActions()
	return slices.DeleteFunc(slices.Clone(trail), func(e *types.AuditEntry) bool {
		return e != nil && e.FromState == e.ToState && auditRow(e).Control(ends...)
	})
}

// holdText says what holds the step and what ends that hold, in names and
// numbers from the configuration only.
func (c *Controller) holdText(inc *types.Incident, n heldNote) string {
	subject := n.step
	if subject == "" {
		subject = "playbook " + inc.Playbook
		if inc.Playbook == "" {
			subject = "the repair"
		}
	}
	held := subject + " held: "
	if h := n.cause.interruption; h != nil {
		if text := h.text(); text != "" {
			return held + text
		}
		return ""
	}
	switch n.label {
	case metrics.DeferNodePaused:
		if n.cause.pauseUnreadable {
			return held + unreadablePauseReason + " The setting is read again when KubeNeuron next reaches this check, which a wait for the incident's turn for a check with the cloud provider or another hold on the incident can delay."
		}
		return held + "the node is paused, because a GPUNodeConfig for it sets paused to true. This hold ends when that is set to false or the GPUNodeConfig is deleted."
	case metrics.DeferMaintenanceWindow:
		window := n.cause.window
		if n.cause.windowUnread {
			covered := "an open maintenance window"
			if window != "" {
				covered = "maintenance window " + window
			}
			return held + "the node's labels could not be read, so the step is held as if " + covered + " covered this node. This hold ends when the window closes, or when the labels can be read and the window does not cover this node."
		}
		if window == "" {
			return held + "a maintenance window is open for this node. This hold ends when the window closes or no longer covers this node."
		}
		return held + "maintenance window " + window + " is open for this node. This hold ends when the window closes or no longer covers this node."
	case metrics.DeferGlobalPause:
		return held + "KubeNeuron is paused for all nodes. This hold ends when the pause is lifted, for example with kubeneuronctl resume."
	case metrics.DeferPlaybookCooldown:
		if n.cause.denial == nil {
			return held + "a repair by this playbook on this target ended less than the playbook's cooldown ago. This hold ends when the cooldown has passed."
		}
		return held + "action " + n.action + " is in its cooldown on this target. This hold ends when the cooldown has passed."
	case metrics.DeferConcurrencyCap:
		if n.cause.denial == nil {
			return ""
		}
		switch n.cause.denial.Cap {
		case safety.CapRemediations:
			return held + fmt.Sprintf("the limit on targets in repair at once is reached (spec.safety.maxConcurrentRemediations: %d). This hold ends when another repair ends or the limit is raised.", n.cause.denial.Limit)
		case safety.CapReboots:
			return held + fmt.Sprintf("the limit on reboot-class steps at once is reached (spec.safety.maxConcurrentReboots: %d). This hold ends when another such step ends or the limit is raised.", n.cause.denial.Limit)
		case safety.CapUncounted:
			return held + "the repairs already in progress are not counted yet, because this controller could not read them from the workflow store when it took the lead. They are read again on every pass."
		}
	case metrics.DeferRecoveryUnavailable:
		h := n.cause.health
		switch {
		case h == nil:
			return ""
		case h.unread != "":
			return held + "accelerator health from " + h.unread + " has not been read since this controller took the lead, so it is not known yet whether the node carries another repairer's taint. This hold ends when " + h.unread + " has been read."
		case len(h.repairers) > 0:
			return held + "the node carries the taint of another repairer (" + strings.Join(h.repairers, ", ") + "), and KubeNeuron only observes such a node. This hold ends when the node no longer carries that taint."
		}
		return held + "the node is one host of the multi-host TPU slice in node pool " + h.slice + ". KubeNeuron does not recycle or replace one host of a slice alone and has no repair for a whole slice; the step does not start. To end the repair, run kubeneuronctl resolve " + inc.ID + "."
	case metrics.DeferAcceleratorEvidence:
		return held + "the node has no fresh accelerator report yet that matches its runtime profile and shows that the GPU reset can run. KubeNeuron checks the evidence again when it next reaches this check, which another hold on the incident can delay; if the step is still held at a check made after the evidence deadline has passed, the incident goes to NEEDS_HUMAN, unless the check of the configuration that KubeNeuron makes before that hand-over holds it."
	case metrics.DeferConfinement:
		return held + "the node's labels could not be read, so it is not known whether the node is among those where this installation allows disruptive actions (spec.safety.destructiveExecution.nodeSelector). They are read again when KubeNeuron next reaches this check, which another hold on the incident can delay; if they still cannot be read at a check made after the evidence deadline has passed, the incident goes to NEEDS_HUMAN, unless the check of the configuration that KubeNeuron makes before that hand-over holds it."
	case metrics.DeferProfileAction:
		return held + "it cannot be told yet whether the runtime profiles that select the node allow this step's action. This is checked again when KubeNeuron next reaches this check, which another hold on the incident can delay; if it still cannot be told at a check made after the evidence deadline has passed, the incident goes to NEEDS_HUMAN, unless the check of the configuration that KubeNeuron makes before that hand-over holds it."
	case metrics.DeferRecycleNotViable:
		return held + "KubeNeuron could not confirm the cloud provider's refusal to restart this machine in place. KubeNeuron asks again when it next reaches this check."
	case metrics.DeferUnarmedAgent:
		return held + "the node's agent still registers as not armed for disruptive actions, although the node is among those where this installation allows them (spec.safety.destructiveExecution.nodeSelector). The agent's registration is read again when KubeNeuron next reaches this check, which another hold on the incident can delay; if it still registers as not armed at a check made after a grace period, the step is refused, and the incident moves on to the next playbook or goes to NEEDS_HUMAN."
	}
	return ""
}
