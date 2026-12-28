// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/kubeneuron/kubeneuron/internal/inventory"
	"github.com/kubeneuron/kubeneuron/internal/shell"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

type handover struct {
	What, Check, Command string
	auditParams          map[string]string
	// removingSignalsNamed says withRemovingSignals has already run on it.
	removingSignalsNamed bool
}

func groupIdentityHandover(id string) handover {
	return handover{
		What:    "KubeNeuron could not match the saved plan or the member list to the GKE instance group. It does not send a delete on that mismatch. An earlier request of this replacement may have reached Google Cloud.",
		Check:   "Check the machines and the size of the node pool, then run",
		Command: settlementCommand(id),
	}
}

// changedPoolHandover does not say which machines are left: the pool changed,
// and the group may be taking either of them out.
func changedPoolHandover(id string) handover {
	return handover{
		What:    "Right before the delete of the old machine, the node pool was not as KubeNeuron planned this replacement. KubeNeuron sent no delete, for the old machine or the new one.",
		Check:   "The controller log says what did not fit. Check the machines and the size of the node pool: each machine that is still there can be billed. Then run",
		Command: settlementCommand(id),
	}
}

// unconfirmedPoolHandover is changedPoolHandover for a pool that is not known
// to have changed.
func unconfirmedPoolHandover(id string) handover {
	return handover{
		What:    "Right before the delete of the old machine, KubeNeuron could not confirm that the node pool was ready for it. KubeNeuron sent no delete, for the old machine or the new one.",
		Check:   "The controller log says why. Check the machines and the size of the node pool: each machine that is still there can be billed. Then run",
		Command: settlementCommand(id),
	}
}

func (h handover) message() string {
	return strings.Join([]string{h.What, h.Check, h.Command}, " ")
}

func (h handover) validate(id string) error {
	if strings.TrimSpace(h.What) == "" || strings.TrimSpace(h.Check) == "" {
		return errors.New("handover requires a reason and an operator check")
	}
	if id == "" || (h.Command != resolveCommand(id) && h.Command != settlementCommand(id)) {
		return errors.New("handover requires a complete resolve command for this incident")
	}
	return nil
}

// resolveCommand is the command a hand-over gives for resolving incident id,
// with the ID quoted for a shell when it needs it.
func resolveCommand(id string) string {
	return "kubeneuronctl resolve " + shell.Quote(id)
}

func (c *Controller) handOver(ctx context.Context, inc *types.Incident, actor, action string, h handover, completed bool) error {
	h = c.withRemovingSignals(ctx, inc, h)
	if err := h.validate(inc.ID); err != nil {
		return err
	}
	return c.transitionWithRepairStep(ctx, inc, types.StateNeedsHuman, actor, action, h.message(), h.auditParams, "", completed)
}

// withRemovingSignals adds to h the classes of the signals inc recorded from
// its node while it was removing the node's machine, when the cloud has not
// confirmed that removal and the machine may still be in service. Skip
// signals with their own interruption response. An unreadable trail leaves h as
// it is. h is returned marked, and a second call leaves it as it is.
func (c *Controller) withRemovingSignals(ctx context.Context, inc *types.Incident, h handover) handover {
	if h.removingSignalsNamed {
		return h
	}
	return h.withSignalNote(c.removingSignalNote(ctx, inc))
}

func (h handover) withSignalNote(note string) handover {
	h.removingSignalsNamed = true
	if note != "" {
		h.What = strings.TrimSpace(h.What) + note
	}
	return h
}

func (c *Controller) removingSignalNote(ctx context.Context, inc *types.Incident) string {
	if inc.RemoveFirst == nil || removedMachine(inc) != nil {
		return ""
	}
	trail, err := c.decisionTrail(ctx, inc.ID)
	if err != nil {
		c.log.Warn("reading the signals recorded during the removal failed; the hand-over does not name them", "incident", inc.ID, "err", stepLogError(err))
		return ""
	}
	var classes []string
	for _, entry := range trail {
		if !auditRow(entry).Control(replacedNodeSignalAction) || entry.Params[removalParam] != removalUnconfirmed {
			continue
		}
		class := entry.Params["signal_class"]
		if class == string(types.ClassCloudInterruption) && entry.Params[interruptionIncidentParam] != "" {
			continue
		}
		if !slices.Contains(classes, class) {
			classes = append(classes, class)
		}
	}
	if len(classes) == 0 {
		return ""
	}
	return fmt.Sprintf(" Before the cloud confirmed the deletion of the machine, these signals from %s were recorded on this incident and opened no incident of their own: %s. If the machine is still in service, check them too.",
		inc.Target.Node, strings.Join(classes, ", "))
}

// recurringHandover is what KubeNeuron tells a person when it hands over an
// incident because the same problem keeps coming back on its target.
// noRepair says that KubeNeuron would not have repaired this incident
// anyway: its class is only observed, or its playbook only observes or is
// missing. The hand-over then does not speak of stopping a repair that never
// runs. An agent-down incident whose agent does not start for refusal (see
// agentDownRefusal) also says why, and what to check.
func recurringHandover(inc *types.Incident, noRepair bool, refusal string) handover {
	target := inc.Target.Node
	if id := firstNonBlank(inc.Target.GPUUUID, inc.Target.PCIAddr); id != "" {
		target += " (" + id + ")"
	}
	what := fmt.Sprintf("The same problem (%s) keeps coming back on %s, so KubeNeuron stopped automatic repair for it.", inc.Class, target)
	if noRepair {
		what = fmt.Sprintf("The same problem (%s) keeps coming back on %s, so KubeNeuron handed it to a person.", inc.Class, target)
	}
	check := "Review the earlier incidents for this target and check that the problem has been corrected. Then run"
	if cause := inventory.StartRefusalCause(refusal); cause != "" {
		what += " The agent on this node does not start: " + cause + "."
		check = inventory.StartRefusalIncidentAdvice(refusal) + ". " + check
	}
	return handover{
		What:    what,
		Check:   check,
		Command: resolveCommand(inc.ID),
	}
}

// verifyDeadlineHandover is the handover for an incident whose recovery its
// verification could not confirm before the deadline, for reason. Where the
// agent on the node does not start for refusal (see nodeAgentRefusal), it
// says so as why, and what to check first.
func verifyDeadlineHandover(inc *types.Incident, reason, refusal string) handover {
	h := handover{
		What:        "KubeNeuron could not confirm recovery before the verification deadline.",
		Check:       "Check the affected node's health yourself, and that the KubeNeuron agent on that node is running. Then run",
		Command:     resolveCommand(inc.ID),
		auditParams: map[string]string{"cause": reason},
	}
	if cause := inventory.StartRefusalCause(refusal); cause != "" {
		h.What = fmt.Sprintf("KubeNeuron could not confirm recovery before the verification deadline: the agent on node %s does not start because %s.", inc.Target.Node, cause)
		h.Check = inventory.StartRefusalIncidentAdvice(refusal) + ". Check the affected node's health yourself. Then run"
	}
	return h
}
