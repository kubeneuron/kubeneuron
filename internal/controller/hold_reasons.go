// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// holdRowInterval bounds the hold rows of one incident: while it waits at the
// same step, a changed hold is written at most this often, so two holds that
// alternate (a full cap and a cooldown, a pause read that fails and recovers)
// cannot write a row per tick. The hold in force when the interval has passed
// is the one written.
const holdRowInterval = time.Minute

// heldNote is a hold met by one pass of the walk, written when the pass ends.
type heldNote struct {
	step   string // "" for a hold met before the next step is known
	action string
	label  string
	cause  holdCause
}

// holdCause is what a deferral knows beyond its metric label.
type holdCause struct {
	pauseUnreadable bool
	window          string
	denial          *safety.Denial
	health          *healthRefusal
}

// heldRow is the last hold row written for an incident.
type heldRow struct {
	key  string
	text string
	at   time.Time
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
// caps and the node's accelerator health at step admission. Every other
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
	default:
		return
	}
	n := heldNote{label: label, cause: cause}
	if step != nil {
		n.step, n.action = step.Name, step.Action
	}
	c.holds.note(inc.ID, n)
}

// recordHold writes the hold the pass met as a recovery-held row, when the
// incident is still in the state the pass read and that hold is not already
// the incident's last recorded one.
func (c *Controller) recordHold(ctx context.Context, inc *types.Incident, state types.IncidentState) {
	n, ok := c.holds.take(inc.ID)
	if !ok || inc.State != state {
		return
	}
	text := c.holdText(ctx, inc, n)
	if text == "" {
		return
	}
	key := fmt.Sprintf("%s|%d|%s|%d|%d", inc.State, inc.ApprovalEpoch, inc.Playbook, inc.StepIndex, inc.Attempt)
	now := time.Now()
	row, ok := c.holds.last(inc.ID)
	if !ok {
		// After a restart or a change of leader the trail says which hold
		// was written last and when: the same hold is not written again,
		// and another waits out the interval from that row.
		if trail, err := c.store.AuditTrail(ctx, inc.ID); err == nil {
			if cur := types.CurrentHold(trail); cur != nil {
				row, ok = heldRow{key: key, text: cur.Result, at: cur.Time}, true
				c.holds.remember(inc.ID, row)
			}
		}
	}
	if ok && row.key == key && (row.text == text || now.Sub(row.at) < holdRowInterval) {
		return
	}
	if err := c.appendAudit(ctx, inc, "system", "recovery-held", text); err != nil {
		c.log.Error("recovery-held audit append failed", "incident", inc.ID, "err", err)
		return
	}
	c.holds.remember(inc.ID, heldRow{key: key, text: text, at: now})
}

// holdText says what holds the step and what ends that hold, in names and
// numbers from the configuration only.
func (c *Controller) holdText(ctx context.Context, inc *types.Incident, n heldNote) string {
	subject := n.step
	if subject == "" {
		subject = "playbook " + inc.Playbook
		if inc.Playbook == "" {
			subject = "the repair"
		}
	}
	held := subject + " held: "
	switch n.label {
	case metrics.DeferNodePaused:
		if n.cause.pauseUnreadable {
			return held + "the node's pause setting could not be read, so the step is held as if the node were paused. The setting is read again on every pass."
		}
		return held + "the node is paused, because a GPUNodeConfig for it sets paused to true. This hold ends when that is set to false or the GPUNodeConfig is deleted."
	case metrics.DeferMaintenanceWindow:
		window := n.cause.window
		if window == "" {
			window, _ = c.activeMaintenanceWindow(ctx, inc.Target.Node)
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
	}
	return ""
}
