// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/action"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// pendingStepAuditKey carries a running step's outcome entries from runStep
// to the transition that takes the incident out of EXECUTING, which writes
// them first in its own transaction: the outcome is kept with the state that
// follows it, or neither is, and the step runs again.
type pendingStepAuditKey struct{}

type pendingStepAudit struct {
	incidentID string
	entries    []*types.AuditEntry
	// tried: a transition took the entries. When it did not commit, they
	// are not written apart from it: the step runs again and writes them.
	tried bool
}

// outcomeWrittenAlone reports whether a step's outcome is written on its
// own, before the state change: a cloud step, which must not run again,
// since that would act on the cloud a second time, and whose outcome is
// what recovery and the node's followers read.
func outcomeWrittenAlone(wire string) bool {
	def, ok := action.ByWire(wire)
	return ok && def.CloudPrimitive != ""
}

// takePendingStepAudit returns the entries a transition from from must write
// before its own, and marks them taken.
func takePendingStepAudit(ctx context.Context, inc *types.Incident, from types.IncidentState) *pendingStepAudit {
	p, ok := ctx.Value(pendingStepAuditKey{}).(*pendingStepAudit)
	if !ok || p.tried || len(p.entries) == 0 || from != types.StateExecuting || p.incidentID != inc.ID {
		return nil
	}
	p.tried = true
	return p
}

// pendingStepEntries returns the entries of inc's running step that no
// transition has taken yet, for a reader of the trail before that transition.
func pendingStepEntries(ctx context.Context, inc *types.Incident) []*types.AuditEntry {
	p, ok := ctx.Value(pendingStepAuditKey{}).(*pendingStepAudit)
	if !ok || p.tried || p.incidentID != inc.ID {
		return nil
	}
	return p.entries
}

// flushPendingStepAudit writes, on their own, the entries of a step that
// ended without a transition taking them.
func (c *Controller) flushPendingStepAudit(ctx context.Context, inc *types.Incident, step *playbook.Step, p *pendingStepAudit) {
	if p.tried {
		return
	}
	for _, entry := range p.entries {
		entry.Time = time.Now()
		if err := c.store.AppendAudit(ctx, entry); err != nil {
			c.log.Error("step outcome audit append failed", "incident", inc.ID, "step", step.Name, "err", stepLogError(err))
			return
		}
	}
}

// outcomeNotRecordedHandover hands over a cloud step whose outcome could not
// be written, instead of going on to the next step.
func outcomeNotRecordedHandover(inc *types.Incident, step *playbook.Step, outcome string, err error) handover {
	what := "KubeNeuron could not write the outcome of step %s (%s) on node %s to the incident history."
	check := "Check in the cloud provider whether the node's machine was replaced or recreated, and whether the node is Ready. After you handle it, run"
	switch outcome {
	case auditStepOutcomeResult(step.Action, false, true):
		what = "KubeNeuron ran step %s (%s) on node %s but could not write its outcome to the incident history."
	case auditStepOutcomeResult(step.Action, true, true):
		what = "KubeNeuron handled step %s (%s) on node %s as a dry run but could not write its outcome to the incident history."
		check = "Read the incident history and check the node before you return it to service. After you handle it, run"
	}
	return handover{
		What:        fmt.Sprintf(what, step.Name, step.Action, inc.Target.Node) + " KubeNeuron does not go on to the next step.",
		Check:       check,
		Command:     resolveCommand(inc.ID),
		auditParams: map[string]string{"cause": "step outcome not recorded: " + failedStepResult(err)},
	}
}
