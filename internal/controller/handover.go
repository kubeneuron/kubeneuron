// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/kubeneuron/kubeneuron/internal/shell"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

type handover struct {
	What, Check, Command string
	auditParams          map[string]string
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
	if err := h.validate(inc.ID); err != nil {
		return err
	}
	return c.transitionWithRepairStep(ctx, inc, types.StateNeedsHuman, actor, action, h.message(), h.auditParams, "", completed)
}

// recurringHandover is what KubeNeuron tells a person when it hands over an
// incident because the same problem keeps coming back on its target.
// noRepair says that KubeNeuron would not have repaired this incident
// anyway: its class is only observed, or its playbook only observes or is
// missing. The hand-over then does not speak of stopping a repair that never
// runs.
func recurringHandover(inc *types.Incident, noRepair bool) handover {
	target := inc.Target.Node
	if id := firstNonBlank(inc.Target.GPUUUID, inc.Target.PCIAddr); id != "" {
		target += " (" + id + ")"
	}
	what := fmt.Sprintf("The same problem (%s) keeps coming back on %s, so KubeNeuron stopped automatic repair for it.", inc.Class, target)
	if noRepair {
		what = fmt.Sprintf("The same problem (%s) keeps coming back on %s, so KubeNeuron handed it to a person.", inc.Class, target)
	}
	return handover{
		What:    what,
		Check:   "Review the earlier incidents for this target and check that the problem has been corrected. Then run",
		Command: resolveCommand(inc.ID),
	}
}
