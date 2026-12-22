// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/action"
	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A RunDiag step whose DCGM diagnostic cannot start says nothing about the
// GPU. Counted as a failed repair, it moved the incident on to the next
// playbook, whose steps are by construction more disruptive. Such a step
// hands the incident to a person instead, whichever way it is known:
//
//   - before the step is sent, a fresh NVIDIA report from the node says DCGM
//     does not answer the agent, or that the agent's DCGM client did not
//     start (dcgmDiagnosticUnavailable);
//   - after it was sent, the agent refused it because it has no DCGM client
//     (diagnosticNeverStarted).
//
// Both can only stop the incident. Without either, the step is sent and its
// failure escalates as before: a missing or stale report is not evidence, and
// an agent older than the refusal code sends none.

// runsDCGMDiagnostic reports whether the step runs the agent's DCGM
// diagnostic.
func runsDCGMDiagnostic(step *playbook.Step) bool {
	if step == nil {
		return false
	}
	def, ok := action.ByWire(step.Action)
	return ok && def.Kind == action.KindAgent && def.Op == string(types.ActionRunDiag)
}

// dcgmDiagnosticUnavailable reports whether a fresh NVIDIA report from the
// incident's node says DCGM does not answer the agent, so a RunDiag step sent
// there could not start, and whether it says the agent's DCGM client did not
// start. Earlier agents give only the generic reason.
func (c *Controller) dcgmDiagnosticUnavailable(ctx context.Context, inc *types.Incident, step *playbook.Step) (unavailable, clientNotStarted bool) {
	if !runsDCGMDiagnostic(step) || c.simulating(ctx, inc) {
		return false, false
	}
	reports, ok := c.store.(store.AcceleratorReportStore)
	if !ok {
		return false, false
	}
	report, err := reports.GetAcceleratorReport(ctx, inc.Target.Node, types.AcceleratorVendorNVIDIA)
	if err != nil || report == nil || time.Since(report.ObservedAt) > verifyEvidenceMaxAge {
		return false, false
	}
	for _, reason := range report.ReadinessReasons {
		if types.DCGMNotAvailable(reason) {
			unavailable = true
			clientNotStarted = clientNotStarted || types.DCGMClientNotStarted(reason)
		}
	}
	return unavailable, clientNotStarted
}

// diagnosticNeverStarted reports whether a failed RunDiag step was refused by
// an agent that has no DCGM client. Only the refusal code says so; the
// error's prose is never read.
func diagnosticNeverStarted(step *playbook.Step, result *types.ActionResult) bool {
	return runsDCGMDiagnostic(step) && result != nil && result.Refusal == types.RefusalNoDCGMClient
}

// bundleScriptMissing reports whether a CollectBundle step was refused by an
// agent that found no nvidia-bug-report.sh to run. Only the refusal code says
// so: a script that is found and fails, or an agent too old to send the code,
// fails the step as before.
func bundleScriptMissing(step *playbook.Step, result *types.ActionResult) bool {
	return step.Action == "agent.collect_bundle" && result != nil && result.Refusal == types.RefusalNoBundleScript
}

// dcgmDiagnosticHandover hands over an incident whose DCGM diagnostic cannot
// start. what says what happened; cause goes to the audit record.
func dcgmDiagnosticHandover(inc *types.Incident, what, cause string) handover {
	return handover{
		What: what,
		Check: "Check that DCGM is installed on the node with its dcgmi client directly in binDir and that its host engine is running, " +
			"and whether earlier steps of this incident left the node cordoned or drained. " +
			"Then set spec.agent.hostTooling.dcgmiPath to that client " +
			"(and spec.agent.hostTooling.dcgmEndpoint, if the agent reaches the engine through a Service) and run",
		Command:     resolveCommand(inc.ID),
		auditParams: map[string]string{"cause": cause},
	}
}

// dcgmClientHandover hands over an incident whose DCGM diagnostic cannot
// start because the agent's DCGM client did not start. The client's error
// stays in the agent log.
func dcgmClientHandover(inc *types.Incident, what, cause string) handover {
	return handover{
		What: what,
		Check: decision.DCGMClientCheck + " Check also whether earlier steps of this incident left the node cordoned or drained. " +
			"After you fix it, run",
		Command:     resolveCommand(inc.ID),
		auditParams: map[string]string{"cause": cause},
	}
}
