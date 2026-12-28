// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"slices"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/action"
	"github.com/kubeneuron/kubeneuron/internal/auditrows"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// attemptRuns says how the steps of the present attempt in trail ran.
func attemptRuns(trail []*types.AuditEntry) auditrows.Runs {
	rows := make([]auditrows.Row, 0, len(trail))
	for _, e := range trail {
		rows = append(rows, auditRow(e))
	}
	return auditrows.AttemptRuns(rows)
}

// earlierSimulated returns the steps before the current one that the present
// attempt of inc only simulated. A step that the playbook runs again from here
// on does not count. A step that the loaded playbook no longer has does.
func (c *Controller) earlierSimulated(ctx context.Context, inc *types.Incident) ([]string, error) {
	if inc.StepIndex <= 0 {
		return nil, nil
	}
	facts, err := c.trailFactsOf(ctx, inc)
	if err != nil {
		return nil, err
	}
	var ahead []playbook.Step
	if rc := c.runtimeConfig(ctx); rc != nil && rc.Engine != nil {
		if book, ok := rc.Engine.Playbook(inc.Playbook); ok && inc.StepIndex < len(book.Steps) {
			ahead = book.Steps[inc.StepIndex:]
		}
	}
	var earlier []string
	for _, name := range facts.runs.Simulated {
		if !slices.ContainsFunc(ahead, func(s playbook.Step) bool { return s.Name == name }) {
			earlier = append(earlier, name)
		}
	}
	return earlier, nil
}

// restoresQuiescedStack reports whether step gives back what an earlier step
// of inc took for real. It runs whatever was simulated before it.
func (c *Controller) restoresQuiescedStack(ctx context.Context, inc *types.Incident, step *playbook.Step) bool {
	def, ok := action.ByWire(step.Action)
	return ok && def.Compensating && c.hasRecordedAcceleratorStackQuiesce(ctx, inc)
}

// followsSimulation reports whether step must not run for real because an
// earlier step of the attempt was only simulated, or because the trail that
// says so cannot be read.
func (c *Controller) followsSimulation(ctx context.Context, inc *types.Incident, step *playbook.Step) bool {
	earlier, err := c.earlierSimulated(ctx, inc)
	return (err != nil || len(earlier) > 0) && !c.restoresQuiescedStack(ctx, inc, step)
}

// startAgainAfterSimulation keeps a step from running for real on a node that
// the earlier steps did not prepare: while dry run was on, they were recorded
// as done and changed nothing. The incident goes back to the first step of its
// playbook as another attempt, so every step gets an action ID of its own and
// an approval of an earlier round does not count for it. After the last attempt
// it goes to an operator instead. A trail that cannot be read holds the step. It
// reports whether the step must not start.
func (c *Controller) startAgainAfterSimulation(ctx context.Context, inc *types.Incident, step *playbook.Step) (bool, error) {
	if inc.StepIndex <= 0 || c.simulating(ctx, inc) {
		return false, nil
	}
	earlier, err := c.earlierSimulated(ctx, inc)
	if err == nil && len(earlier) == 0 || c.restoresQuiescedStack(ctx, inc, step) {
		return false, nil
	}
	if err != nil {
		c.log.Warn("cannot read whether the earlier steps ran for real; holding the step",
			"incident", inc.ID, "step", step.Name, "err", stepLogError(err))
		c.deferStep(inc, step, metrics.DeferRecoveryUnavailable)
		c.noteUnreadPreflight(inc, step, "the audit trail cannot be read, and it says whether the earlier steps ran for real")
		return true, nil
	}
	if _, ok := savedSuccessorHandover(inc); ok {
		// Its next pass sends it to an operator and runs no step. As another
		// attempt it would no longer have that handover.
		return true, nil
	}
	if inc.Attempt >= maxEscalationAttempts {
		_, h := c.escalation(ctx, inc, ownFailure("at least one earlier step of the playbook was a dry run"))
		return true, c.quarantine(ctx, inc, h)
	}
	from := inc.StepIndex
	// The new time is the write fence, as for the return to the quiesce step.
	inc.StateChangedAt = time.Now()
	inc.StepIndex = 0
	if err := c.beginAttempt(ctx, inc, startAgainAction, startAgainResult, nil, false); err != nil {
		return true, err
	}
	c.log.Info("at least one earlier step was a dry run; the playbook starts again from its first step",
		"incident", inc.ID, "playbook", inc.Playbook, "from_step", from, "simulated", earlier)
	return true, nil
}

// startAgainUntried starts the playbook of inc again when its signal came back
// and its steps run for real now, but the present attempt did not try the
// repair: the next playbook is for a repair that did not hold. While steps are
// simulated, the rehearsal goes on to the next playbook as before, and after the
// last attempt the incident goes to an operator as before. An error means the
// trail could not be read, and the incident stays as it is. It reports whether
// the playbook started again.
func (c *Controller) startAgainUntried(ctx context.Context, inc *types.Incident, reason failure) (bool, error) {
	if c.simulating(ctx, inc) || inc.Attempt >= maxEscalationAttempts {
		return false, nil
	}
	facts, err := c.trailFactsOf(ctx, inc)
	if err != nil {
		return false, err
	}
	if !c.untried(ctx, inc, facts.runs) {
		return false, nil
	}
	inc.StepIndex = 0
	if err := c.beginAttempt(ctx, inc, startAgainAction, startAgainResult, map[string]string{"cause": reason.cause()}, false); err != nil {
		return false, err
	}
	c.log.Info("a step of the repair was a dry run, or no step ran for real; the playbook starts again from its first step",
		"incident", inc.ID, "playbook", inc.Playbook, "simulated", facts.runs.Simulated)
	return true, nil
}

// untried reports whether runs are no try of the playbook of inc: a step of the
// repair was only simulated, or steps were simulated and none ran for real. A
// step that the loaded playbook no longer has, or an action that is not
// registered, may be part of the repair.
func (c *Controller) untried(ctx context.Context, inc *types.Incident, runs auditrows.Runs) bool {
	if len(runs.Simulated) > 0 && len(runs.Real) == 0 {
		return true
	}
	var steps []playbook.Step
	if rc := c.runtimeConfig(ctx); rc != nil && rc.Engine != nil {
		if book, ok := rc.Engine.Playbook(inc.Playbook); ok {
			steps = book.Steps
		}
	}
	return slices.ContainsFunc(runs.Simulated, func(name string) bool {
		if slices.Contains(runs.Real, name) {
			return false
		}
		at := slices.IndexFunc(steps, func(s playbook.Step) bool { return s.Name == name })
		if at < 0 {
			return true
		}
		def, ok := action.ByWire(steps[at].Action)
		return !ok || def.Repairs()
	})
}

// startedAgainUnasked reports whether the incident of trail went back to its
// first step and no approval was asked for since.
func startedAgainUnasked(trail []*types.AuditEntry) bool {
	for _, e := range slices.Backward(trail) {
		switch row := auditRow(e); {
		case row.AsksForApproval():
			return false
		case beginsAttempt(e):
			return row.StartsAgain()
		}
	}
	return false
}

// askForFirstStep replaces the round of an incident that started again while it
// waited for an approval: that round asks about a later step. A round that
// cannot be opened in this pass is opened in a later one. It reports whether
// this pass goes no further.
func (c *Controller) askForFirstStep(ctx context.Context, inc *types.Incident) (bool, error) {
	if inc.StepIndex != 0 || inc.Attempt == 0 {
		return false, nil
	}
	step, done, err := c.runtimeConfig(ctx).Engine.NextStep(inc)
	if err != nil || done {
		return false, err
	}
	facts, err := c.trailFactsOf(ctx, inc)
	if err != nil {
		c.log.Warn("cannot read which step the approval was asked for; holding the step",
			"incident", inc.ID, "step", step.Name, "err", stepLogError(err))
		c.deferStep(inc, step, metrics.DeferRecoveryUnavailable)
		c.noteUnreadPreflight(inc, step, "the audit trail cannot be read, and it says whether approval was asked for this step")
		return true, nil
	}
	if !facts.unasked {
		return false, nil
	}
	return true, c.parkForApproval(ctx, inc, step, "re-parking: the playbook starts again from its first step; a fresh approval is required")
}
