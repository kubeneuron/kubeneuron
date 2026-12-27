// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/action"
	"github.com/kubeneuron/kubeneuron/internal/inventory"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// agentStartHeldAction is the audit action of a step or playbook held while
// the node's agent does not start for missing host tooling.
const agentStartHeldAction = "agent-start-held"

// agentStep reports whether step runs through the node's agent.
func agentStep(step *playbook.Step) bool {
	def, ok := action.ByWire(step.Action)
	return ok && def.Kind == action.KindAgent
}

// playbookHasAgentStep reports whether any step of book runs through the
// node's agent.
func playbookHasAgentStep(book *playbook.Playbook) bool {
	for i := range book.Steps {
		if agentStep(&book.Steps[i]) {
			return true
		}
	}
	return false
}

// borrowedTooling marks an evaluation that used another incident's read.
// A nil step means the check was for the whole playbook.
type borrowedTooling struct{}

// holdForHostTooling decides a playbook (step nil, before its first step) or
// an agent step against the node's agent when that agent refuses to start
// because it cannot find nvidia-smi (SMIMissing). The agent cannot run the
// step, and a replacement node from the same image would have the same host
// tooling, so the ladder does not move on: for less than
// hostToolingRefusalHold the step waits, visibly; after it, the incident
// goes to a person. It reports no decision here for a
// dry-run incident, the fleet-wide pause, and an agent that is not refused or
// cannot be read. A node's pause and a maintenance window are decided before
// it by the callers.
func (c *Controller) holdForHostTooling(ctx context.Context, inc *types.Incident, step *playbook.Step) (context.Context, bool, error) {
	if c.simulating(ctx, inc) || c.gate != nil && c.gate.Paused() {
		return ctx, false, nil
	}
	a, reused := c.checkHostTooling(ctx, inc.Target.Node, time.Now(), c.facts.current())
	if reused && a.verdict == hostToolingNone {
		// Keep evaluating. Only a start or park needs another read.
		return context.WithValue(ctx, borrowedTooling{}, step), false, nil
	}
	handled, err := c.applyHostTooling(ctx, inc, step, a)
	return ctx, handled, err
}

// recheckHostTooling reads the node itself before acting on a shared answer.
// A failed read still gives no verdict.
func (c *Controller) recheckHostTooling(ctx context.Context, inc *types.Incident) (bool, error) {
	step, borrowed := ctx.Value(borrowedTooling{}).(*playbook.Step)
	if !borrowed {
		return false, nil
	}
	var a agentAssessment
	a.refusal, a.verdict = c.nodeHostToolingRefusal(ctx, inc.Target.Node, time.Now())
	return c.applyHostTooling(ctx, inc, step, a)
}

func (c *Controller) applyHostTooling(ctx context.Context, inc *types.Incident, step *playbook.Step, a agentAssessment) (bool, error) {
	var hold nodeHold
	var note string
	if a.verdict == hostToolingHandOver {
		// The agent can recover while we read the node and the trail for
		// the handover. Only the final reading decides what to do.
		ctx = c.withDecisionNodeContext(c.changeNodeContext(ctx, inc, inc.State, "host-tooling"), inc.Target.Node)
		hold = c.incidentHold(ctx, inc)
		note = c.removingSignalNote(ctx, inc)
		a.refusal, a.verdict = c.nodeHostToolingRefusal(ctx, inc.Target.Node, time.Now())
	}
	refusal := a.refusal
	switch a.verdict {
	case hostToolingWait:
		c.holdHostTooling(ctx, inc, step, refusal)
		return true, nil
	case hostToolingHandOver:
		h := hostToolingHandover(inc, step, refusal, hold)
		written, err := c.tryQuarantine(ctx, inc, h.withSignalNote(note), false)
		if written {
			c.log.Info("handing over: the node's agent does not start for missing host tooling",
				"incident", inc.ID, "node", inc.Target.Node, "playbook", inc.Playbook, "restarts", refusal.Restarts)
		}
		return true, err
	}
	return false, nil
}

// holdHostTooling records the hold once for each step and refusal, in the
// incident's audit trail: a person sees why the incident waits and until
// when.
func (c *Controller) holdHostTooling(ctx context.Context, inc *types.Incident, step *playbook.Step, refusal hostToolingRefusal) {
	name := ""
	if step != nil {
		name = step.Name
		c.deferStep(inc, step, metrics.DeferAgentNotStarted)
	} else {
		c.deferPlaybook(ctx, inc, metrics.DeferAgentNotStarted)
	}
	key := fmt.Sprintf("agent-start-held/%s/%s/%d/%s", inc.ID, name, inc.StepIndex, refusal.Since.UTC().Format(time.RFC3339))
	if !c.logOnce.first(key) {
		return
	}
	c.log.Info("holding: the node's agent does not start for missing host tooling",
		"incident", inc.ID, "node", inc.Target.Node, "playbook", inc.Playbook, "step", name, "restarts", refusal.Restarts)
	if err := c.store.AppendAudit(ctx, &types.AuditEntry{
		IncidentID: inc.ID, Time: time.Now(), FromState: inc.State, ToState: inc.State,
		Actor: "system", Action: agentStartHeldAction, Params: hostToolingParams(refusal),
		Result: hostToolingHoldText(inc, step, refusal), DryRun: inc.DryRun,
	}); err != nil {
		c.log.Error("agent-start-held audit append failed", "incident", inc.ID, "err", stepLogError(err))
	}
}

// hostToolingParams record the refusal by its code, the time and the
// restarts: no path, no device.
func hostToolingParams(refusal hostToolingRefusal) map[string]string {
	return map[string]string{
		"agent_start_refusal": "SMIMissing",
		"since":               refusal.Since.UTC().Format(time.RFC3339),
		"restarts":            strconv.Itoa(int(refusal.Restarts)),
	}
}

// hostToolingWhat names what does not run: the playbook before its first
// step, or the step.
func hostToolingWhat(inc *types.Incident, step *playbook.Step) string {
	if step == nil {
		return "playbook " + inc.Playbook
	}
	return fmt.Sprintf("step %s of playbook %s", step.Name, inc.Playbook)
}

// hostToolingHoldText says why the incident waits and when it goes to a
// person.
func hostToolingHoldText(inc *types.Incident, step *playbook.Step, refusal hostToolingRefusal) string {
	return fmt.Sprintf("KubeNeuron waits for the agent on node %s to start before it runs %s: the agent %s. If the agent has not started by %s, KubeNeuron hands this incident to a person.",
		inc.Target.Node, hostToolingWhat(inc, step), strings.TrimPrefix(inventory.StartRefusalCause("SMIMissing"), "it "),
		refusal.Since.Add(hostToolingRefusalHold).UTC().Format(time.RFC3339))
}

// hostToolingHandover says what a person gets: the cause, since when, why
// the ladder did not move on, what the incident's own steps left on the
// node, and what to check.
func hostToolingHandover(inc *types.Incident, step *playbook.Step, refusal hostToolingRefusal, hold nodeHold) handover {
	verb := "did not start"
	if step != nil {
		verb = "did not run"
		if inc.State == types.StateAwaitingApproval {
			verb = "did not run approved"
		}
	}
	what := fmt.Sprintf("KubeNeuron %s %s on node %s: the agent there does not start, because %s, and it has not started since %s. "+
		"A replacement node from the same image would have the same host tooling, so KubeNeuron did not move on to the next playbook.",
		verb, hostToolingWhat(inc, step), inc.Target.Node, inventory.StartRefusalCause("SMIMissing"),
		refusal.Since.UTC().Format(time.RFC3339))
	check := "Check that nvidia-smi is at that place on this node. If this node's image differs from the others, keep the agent off it with spec.agent.nodeSelector; otherwise correct spec.agent.hostTooling."
	if refusal.Pod != "" {
		check += fmt.Sprintf(" To see the agent, run kubectl -n %s describe pod %s.", refusal.Namespace, refusal.Pod)
	}
	what, check = withNodeHold(inc, step, hold, what, check)
	if step == nil && hold == holdNone {
		// The one hand-over that leaves a faulty node in service: before the
		// ladder would have drained or replaced it.
		what += fmt.Sprintf(" The fault that opened this incident (%s) was not repaired, and this incident did not cordon the node, so workloads may still be scheduled on it.", inc.Class)
	}
	params := hostToolingParams(refusal)
	params["cause"] = fmt.Sprintf("SMIMissing since %s, %d restarts", params["since"], refusal.Restarts)
	return handover{
		What:        what,
		Check:       check + " Then run",
		Command:     resolveCommand(inc.ID),
		auditParams: params,
	}
}
