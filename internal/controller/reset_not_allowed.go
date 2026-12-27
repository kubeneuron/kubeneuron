// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
	"github.com/kubeneuron/kubeneuron/internal/action"
	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// resetNotAllowedError is refuseInfeasibleReset's answer for a node whose
// runtime profile does not allow the GPU reset a playbook runs. The reset gate
// refuses that step whatever the agent reports (checkNVIDIAResetEvidence), and
// it held the step after the cordon and drain before it until the evidence
// deadline. Whether to allow the reset is a person's decision, so the
// incident goes to a person before the first step: unlike a reset the node
// cannot perform, the ladder does not move on to a reboot or a replacement.
// profile is "" when no runtime profile selects the node.
type resetNotAllowedError struct {
	playbook, node, profile string
}

func (e resetNotAllowedError) Error() string { return e.sentence() }

// sentence is the refusal in our own words, for the audit: it names the
// playbook, the node and the profile, all from the configuration.
func (e resetNotAllowedError) sentence() string {
	if e.profile == "" {
		return fmt.Sprintf("playbook %s has a GPU reset step, and no AcceleratorRuntimeProfile selects node %s", e.playbook, e.node)
	}
	return fmt.Sprintf("playbook %s has a GPU reset step, and runtime profile %s does not allow a GPU reset on node %s", e.playbook, e.profile, e.node)
}

// resetNotAllowed returns the name of the runtime profile that selects the
// incident's node when it does not allow a reset of a whole GPU (reset-device
// in spec.allowedActions, whose only scope is physical-device), and "" when
// no profile selects the node. Either way the reset gate refuses the step, so
// holding it would only wait for the evidence deadline. ok is false when the
// profile allows the reset, or when that cannot be told now (the
// configuration not applied yet, a node that is not listed or has no UID or no
// labels, profiles that overlap or are invalid): the gate then decides as
// before. err is a failed read of the node: before the first step the incident
// waits for it, and at the reset step itself the gate reads the node again. The
// node and the profiles are read live, as the gate reads them
// (liveResetAuthority). Not for a dry-run incident, for which the gate is
// waived (allowAcceleratorStep).
func (c *Controller) resetNotAllowed(ctx context.Context, inc *types.Incident) (profile string, ok bool, err error) {
	if c.simulating(ctx, inc) || !c.runtimeConfig(ctx).profilesApplied {
		return "", false, nil
	}
	var unread unreadNodeError
	resolved, _, err := c.liveResetAuthority(ctx, inc.Target)
	switch {
	case errors.Is(err, config.ErrNoAcceleratorRuntimeProfile):
		return "", true, nil
	case errors.As(err, &unread):
		return "", false, unread.cause
	case err != nil:
		return "", false, nil
	case !resolved.Allows(types.AcceleratorActionResetDevice, types.AcceleratorScopePhysicalDevice):
		return resolved.Name, true, nil
	}
	return "", false, nil
}

// refuseNotAllowedReset hands over the incident whose reset step the node's
// runtime profile does not allow: the profile can change after the
// playbook's first steps ran.
func (c *Controller) refuseNotAllowedReset(ctx context.Context, inc *types.Incident, step *playbook.Step) (bool, error) {
	if !resetGated(step) {
		return false, nil
	}
	profile, refused, _ := c.resetNotAllowed(ctx, inc)
	if !refused {
		return false, nil
	}
	c.log.Info("reset step refused: the node's runtime profile does not allow a GPU reset",
		"incident", inc.ID, "playbook", inc.Playbook, "step", step.Name, "profile", profile)
	return true, c.handOverNotAllowedReset(ctx, inc, resetNotAllowedError{playbook: inc.Playbook, node: inc.Target.Node, profile: profile}, step)
}

// handOverNotAllowedReset hands the incident to a person, also where a next
// playbook is configured. step is the reset step the incident reached, or nil
// when the playbook is refused before its first step.
func (c *Controller) handOverNotAllowedReset(ctx context.Context, inc *types.Incident, refusal resetNotAllowedError, step *playbook.Step) error {
	return c.quarantine(ctx, inc, notAllowedResetHandover(inc, refusal, step, c.incidentHold(ctx, inc)))
}

// notAllowedResetHandover says what a person gets where the node's runtime
// profile does not allow the reset: the profile and its setting are the
// reason, the incident's own steps say what became of the node, and the two
// ways on are to allow the reset or to bind a playbook without one.
func notAllowedResetHandover(inc *types.Incident, refusal resetNotAllowedError, step *playbook.Step, hold nodeHold) handover {
	because := fmt.Sprintf("runtime profile %s does not allow a GPU reset (reset-device is not in its spec.allowedActions)", refusal.profile)
	allow := fmt.Sprintf("To let KubeNeuron reset GPUs on this node, add an entry with action reset-device to spec.allowedActions of runtime profile %s; %s.", refusal.profile, allowActionsDoc)
	if refusal.profile == "" {
		because = "no AcceleratorRuntimeProfile selects this node, and a GPU reset needs one that allows it"
		allow = "To let KubeNeuron reset GPUs on this node, create an AcceleratorRuntimeProfile that selects the node and has an entry with action reset-device in spec.allowedActions; " + allowActionsDoc + "."
	}
	what := fmt.Sprintf("KubeNeuron did not start playbook %s on node %s: %s.", inc.Playbook, inc.Target.Node, because)
	if step != nil {
		what = fmt.Sprintf("KubeNeuron did not run step %s of playbook %s on node %s: %s.", step.Name, inc.Playbook, inc.Target.Node, because)
	}
	check := allow + " If you do not want a GPU reset here, bind this fault class to a playbook without a GPU reset step."
	what, check = withNodeHold(inc, step, hold, what, check)
	return handover{
		What:        what,
		Check:       check + " After you handle the node, run",
		Command:     resolveCommand(inc.ID),
		auditParams: map[string]string{"cause": refusal.sentence()},
	}
}

// withNodeHold adds to a handover's what and check what the incident's own
// steps left on its node. step is the step the incident reached, or nil
// when the playbook is refused before its first step.
func withNodeHold(inc *types.Incident, step *playbook.Step, hold nodeHold, what, check string) (string, string) {
	switch hold {
	case holdNone:
		if step == nil {
			what += " KubeNeuron ran no step of this playbook: the node was not cordoned or drained by this incident."
		} else {
			what += " The node was not cordoned or drained by this incident."
		}
		check += fmt.Sprintf(" To keep new pods off the node meanwhile, run kubectl cordon %s.", inc.Target.Node)
	case holdCordoned:
		what += " Earlier steps of this incident cordoned the node. It stays cordoned while this incident is open: when you resolve the incident, KubeNeuron uncordons it unless another remediation still holds it."
	case holdCordonedAndDrained:
		what += " Earlier steps of this incident cordoned and drained the node. It stays cordoned while this incident is open: when you resolve the incident, KubeNeuron uncordons it unless another remediation still holds it."
	default:
		check += " Check whether earlier steps of this incident left the node cordoned or drained."
	}
	return what, check
}

// allowActionsDoc points to the section that shows a profile's reset-device
// entry, as the readiness explanations do (decision.go, ProfileMismatch).
const allowActionsDoc = `see "Allow actions on a GPU node" in docs/accelerator-runtime-profiles.md`

// nodeHold is what the incident's own steps left on its node, as far as a
// handover may say it.
type nodeHold int

const (
	holdUnknown            nodeHold = iota // the trail is not read, or does not settle it
	holdNone                               // no step of the incident acted on the node
	holdCordoned                           // a step cordoned the node, none drained or uncordoned it
	holdCordonedAndDrained                 // a step cordoned the node and one drained it, none uncordoned it
)

// incidentHold reads nodeHold from the incident's audit trail. A trail that
// cannot be read leaves the hold unknown.
func (c *Controller) incidentHold(ctx context.Context, inc *types.Incident) nodeHold {
	trail, err := c.decisionTrail(ctx, inc.ID)
	if err != nil {
		c.log.Warn("reading the audit trail for the handover failed", "incident", inc.ID, "err", stepLogError(err))
		return holdUnknown
	}
	return trailHold(trail)
}

// trailHold counts a step as repairRan does. Steps that acted on the node
// without a cordon, and an uncordon, leave the hold unknown, so the handover
// does not say more than the trail does.
func trailHold(trail []*types.AuditEntry) nodeHold {
	if !repairRan(trail) {
		return holdNone
	}
	ran := actionsRan(trail)
	switch {
	case !ran[cordonWire] || ran[uncordonWire]:
		return holdUnknown
	case ran[drainWire]:
		return holdCordonedAndDrained
	}
	return holdCordoned
}

// The trail names a step by its wire action. The spellings come from the
// registry records, not literals, as in quiesceStepIndex.
var (
	cordonWire   = playbookActionWire(kubeneuronv1alpha1.ActionCordon)
	drainWire    = playbookActionWire(kubeneuronv1alpha1.ActionDrain)
	uncordonWire = playbookActionWire(kubeneuronv1alpha1.ActionUncordon)
)

// playbookActionWire is the wire spelling the registry gives a playbook
// action, "" for one it does not know.
func playbookActionWire(a kubeneuronv1alpha1.PlaybookAction) string {
	def, _ := action.ByPlaybookAction(a)
	return def.Wire
}

// actionsRan is repairRan by action: the wire actions the incident's steps
// ran, a step that started without a simulated or not-started outcome
// counted as one that ran.
func actionsRan(trail []*types.AuditEntry) map[string]bool {
	ran := map[string]bool{}
	pending := map[string]int{}
	for _, entry := range trail {
		switch kind, wire := approvalAuditStep(entry); kind {
		case approvalAuditStart:
			pending[wire]++
		case approvalAuditOutcome:
			ran[wire] = true
		case approvalAuditSimulation, approvalAuditNotStarted:
			if pending[wire] > 0 {
				pending[wire]--
			}
		}
	}
	for wire, count := range pending {
		if count > 0 {
			ran[wire] = true
		}
	}
	return ran
}
