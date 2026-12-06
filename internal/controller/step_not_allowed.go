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
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// profileActions names the runtime-profile action a repair step needs on a
// node a profile selects, at scope node. A step not named here needs none:
// diagnostics, verification, waiting for idle GPUs, notices, the uncordon and
// the restore of the accelerator stack, which undo what a step did. The GPU
// reset is not here either: its own gate checks reset-device at scope
// physical-device (resetNotAllowed).
var profileActions = map[kubeneuronv1alpha1.PlaybookAction]types.AcceleratorAction{
	kubeneuronv1alpha1.ActionCordon:                  types.AcceleratorActionQuarantineNode,
	kubeneuronv1alpha1.ActionDrain:                   types.AcceleratorActionEvacuateWorkloads,
	kubeneuronv1alpha1.ActionEvictGPUWorkload:        types.AcceleratorActionEvacuateWorkloads,
	kubeneuronv1alpha1.ActionQuiesceAcceleratorStack: types.AcceleratorActionRestartRuntime,
	kubeneuronv1alpha1.ActionReboot:                  types.AcceleratorActionRebootNode,
	kubeneuronv1alpha1.ActionRecycleNode:             types.AcceleratorActionReplaceNode,
	kubeneuronv1alpha1.ActionReplaceNode:             types.AcceleratorActionReplaceNode,
}

// wireProfileActions is profileActions for the actions a playbook file can
// name that have no CRD spelling. A driver reload restarts the runtime; a
// driver reinstall reboots the node, and the safety gate counts it as a
// reboot. No profile action describes a script, so a script step needs the
// strictest node action there is, reboot-node.
var wireProfileActions = map[string]types.AcceleratorAction{
	"agent.driver_reload":    types.AcceleratorActionRestartRuntime,
	"agent.driver_reinstall": types.AcceleratorActionRebootNode,
	"agent.run_script":       types.AcceleratorActionRebootNode,
}

// profileAction is the runtime-profile action step needs, ok false for a
// step that needs none.
func profileAction(step *playbook.Step) (types.AcceleratorAction, bool) {
	if a, ok := wireProfileActions[step.Action]; ok {
		return a, true
	}
	def, ok := action.ByWire(step.Action)
	if !ok {
		return "", false
	}
	a, ok := profileActions[def.PlaybookAction]
	return a, ok
}

// stepVerdict is what the node's runtime profile says about a step.
type stepVerdict int

const (
	stepAllowed    stepVerdict = iota // no profile selects the node, it allows the action, or the step needs none
	stepRefused                       // a profile that selects the node does not allow the action
	stepUnresolved                    // it cannot be told now; the step is held
)

// stepNotAllowedError is the refusal of a step whose action the runtime
// profile that selects the node does not allow.
type stepNotAllowedError struct {
	playbook, node, profile, step string
	action                        types.AcceleratorAction
}

func (e stepNotAllowedError) Error() string { return e.sentence() }

// sentence is the refusal in our own words, for the audit: it names the
// playbook, the step, the node, the profile and the action, all from the
// configuration.
func (e stepNotAllowedError) sentence() string {
	return fmt.Sprintf("step %s of playbook %s needs action %s, and runtime profile %s does not allow it on node %s", e.step, e.playbook, e.action, e.profile, e.node)
}

// stepNotAllowed reads the runtime profiles that select the incident's node
// live, from the same inventory the reset gate reads (acceleratorNode), and
// says whether each of them, whatever its vendor, allows the action step
// needs at scope node; the refusal names the first that does not. A node no
// profile selects is unchanged: the list applies only to the nodes a profile
// selects, so with no profile configured, or a node the inventory no longer
// lists, the step is allowed. It cannot be told while the configuration is
// not applied, the inventory or the node's labels are not read, or the
// profiles of one vendor that select the node overlap; reason then says why. Not for a
// dry-run incident, which acts on nothing.
func (c *Controller) stepNotAllowed(ctx context.Context, inc *types.Incident, step *playbook.Step) (profile string, verdict stepVerdict, reason string) {
	want, needs := profileAction(step)
	if !needs || c.simulating(ctx, inc) {
		return "", stepAllowed, ""
	}
	rc := c.runtimeConfig(ctx)
	if len(rc.AcceleratorProfiles) == 0 {
		return "", stepAllowed, ""
	}
	if !rc.profilesApplied {
		return "", stepUnresolved, "the runtime profiles are not applied yet"
	}
	labels, found, err := c.profileNodeLabels(ctx, inc.Target.Node)
	switch {
	case err != nil:
		return "", stepUnresolved, err.Error()
	case !found:
		return "", stepAllowed, ""
	}
	// A node step is not vendor-specific: the profile of each vendor that
	// selects the node must allow it, taken in configured order.
	profiles := config.Config{AcceleratorProfiles: rc.AcceleratorProfiles}
	seen := map[types.AcceleratorVendor]bool{}
	for _, p := range rc.AcceleratorProfiles {
		if seen[p.Vendor] {
			continue
		}
		seen[p.Vendor] = true
		resolved, err := profiles.ResolveAcceleratorRuntimeProfile(labels, p.Vendor)
		switch {
		case errors.Is(err, config.ErrNoAcceleratorRuntimeProfile):
			continue
		case err != nil:
			return "", stepUnresolved, err.Error()
		case !resolved.Allows(want, types.AcceleratorScopeNode):
			return resolved.Name, stepRefused, ""
		}
	}
	return "", stepAllowed, ""
}

// profileNodeLabels reads the labels of node for profile selection, found
// false when the inventory read succeeded and does not list the node: no
// profile selects a node that is gone. Like acceleratorNode, a live platform
// listing is authoritative where there is one.
func (c *Controller) profileNodeLabels(ctx context.Context, node string) (map[string]string, bool, error) {
	var n *types.Node
	if c.platform != nil {
		nodes, err := c.platform.ListNodes(ctx)
		if err != nil {
			return nil, false, fmt.Errorf("the node inventory could not be read")
		}
		for i := range nodes {
			if nodes[i].Name == node {
				n = &nodes[i]
				break
			}
		}
	} else {
		stored, err := c.store.GetNode(ctx, node)
		switch {
		case errors.Is(err, store.ErrNotFound):
		case err != nil:
			return nil, false, fmt.Errorf("the node could not be read")
		default:
			n = stored
		}
	}
	if n == nil {
		return nil, false, nil
	}
	if n.Labels == nil {
		return nil, false, fmt.Errorf("the node's labels could not be read")
	}
	return n.Labels, true, nil
}

// playbookStepNotAllowed is the first step of book, other than a GPU reset,
// that the runtime profile selecting the incident's node does not allow, so
// the incident goes to a person before the first step disrupts anything.
// Steps whose verdict cannot be told now are left to the check at their
// start.
func (c *Controller) playbookStepNotAllowed(ctx context.Context, inc *types.Incident, book *playbook.Playbook) (stepNotAllowedError, bool) {
	if book == nil {
		return stepNotAllowedError{}, false
	}
	for i := range book.Steps {
		step := &book.Steps[i]
		if profile, verdict, _ := c.stepNotAllowed(ctx, inc, step); verdict == stepRefused {
			want, _ := profileAction(step)
			return stepNotAllowedError{playbook: book.Name, node: inc.Target.Node, profile: profile, step: step.Name, action: want}, true
		}
	}
	return stepNotAllowedError{}, false
}

// refuseNotAllowedStep hands over the incident whose next step the node's
// runtime profile does not allow: the profile can change after the
// playbook's first steps ran.
func (c *Controller) refuseNotAllowedStep(ctx context.Context, inc *types.Incident, step *playbook.Step) (bool, error) {
	profile, verdict, _ := c.stepNotAllowed(ctx, inc, step)
	if verdict != stepRefused {
		return false, nil
	}
	want, _ := profileAction(step)
	return true, c.handOverNotAllowedStep(ctx, inc, stepNotAllowedError{playbook: inc.Playbook, node: inc.Target.Node, profile: profile, step: step.Name, action: want}, step)
}

// handOverNotAllowedStep hands the incident to a person, also where a next
// playbook is configured: whether to allow the action is a person's
// decision. step is the step the incident reached, or nil when the playbook
// is refused before its first step.
func (c *Controller) handOverNotAllowedStep(ctx context.Context, inc *types.Incident, refusal stepNotAllowedError, step *playbook.Step) error {
	c.log.Info("step refused: the node's runtime profile does not allow its action",
		"incident", inc.ID, "playbook", refusal.playbook, "step", refusal.step, "action", string(refusal.action), "profile", refusal.profile)
	return c.quarantine(ctx, inc, notAllowedStepHandover(inc, refusal, step, c.incidentHold(ctx, inc)))
}

// notAllowedStepHandover says what a person gets where the node's runtime
// profile does not allow a step: the profile and its setting are the reason,
// the incident's own steps say what became of the node, and the two ways on
// are to allow the action or to bind a playbook without the step.
func notAllowedStepHandover(inc *types.Incident, refusal stepNotAllowedError, step *playbook.Step, hold nodeHold) handover {
	because := fmt.Sprintf("runtime profile %s does not allow it (its spec.allowedActions has no entry with action %s and scope node)", refusal.profile, refusal.action)
	what := fmt.Sprintf("KubeNeuron did not start playbook %s on node %s: its step %s needs action %s, and %s.", refusal.playbook, inc.Target.Node, refusal.step, refusal.action, because)
	if step != nil {
		what = fmt.Sprintf("KubeNeuron did not run step %s of playbook %s on node %s: the step needs action %s, and %s.", step.Name, refusal.playbook, inc.Target.Node, refusal.action, because)
	}
	check := fmt.Sprintf("To let KubeNeuron run this step on this node, add an entry with action %s and scope node to spec.allowedActions of runtime profile %s; %s. If you do not want this step here, bind this fault class to a playbook without it.",
		refusal.action, refusal.profile, allowActionsDoc)
	what, check = withNodeHold(inc, step, hold, what, check)
	return handover{
		What:        what,
		Check:       check + " After you handle the node, run",
		Command:     resolveCommand(inc.ID),
		auditParams: map[string]string{"cause": refusal.sentence()},
	}
}
