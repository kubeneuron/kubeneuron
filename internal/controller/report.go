// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/action"
	"github.com/kubeneuron/kubeneuron/internal/auditrows"
	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/detect"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// This file implements httpapi.RecoveryReportBackend: the capacity-owner view
// of a window — degraded GPU-hours, the share that came back, the share that
// came back without a human, cost by class, and what is still open.
//
// It is computed from the incident store rather than from the Prometheus
// series that carry the same three outcomes, for four reasons: the store is
// the ground truth those series are derived from (so the numbers are exact,
// not bucket-interpolated); a fresh install has a store on day one and may
// have no metrics backend at all; the report must survive a counter reset,
// which a range query over a restarted process cannot; and the GPU-hour
// arithmetic needs node inventory to expand a node-scoped incident, which
// only the controller can join. The Prometheus series remain the right tool
// for dashboards, where the question is a shape over time.
//
// The aggregation is deliberately a pure function of (incidents, inventory,
// window) so the definitions below are testable without a database, and so a
// reviewer can check the arithmetic against a table instead of a query plan.

// maxReportWindow bounds the requested window. Retention prunes terminal
// incidents long before this, so a longer window cannot return more truth —
// it can only claim a completeness the store does not have.
const maxReportWindow = 366 * 24 * time.Hour

// maxReportIncidents bounds how many incident rows one report will hold in
// memory. Sized for a large fleet's normal year — roughly 270 incidents a day
// across the whole installation — so reaching it means either an unusually
// wide window or a fault storm worth looking at directly.
const maxReportIncidents = 100_000

// RecoveryReport aggregates the incident store over the trailing window. The
// window is anchored to the controller's clock, which is the clock that
// stamped the incident rows: a caller passing a duration therefore gets a
// self-consistent answer even if its own clock has drifted, and the resolved
// [From, To] bounds are returned so the numbers can be reproduced.
func (c *Controller) RecoveryReport(ctx context.Context, window time.Duration) (*types.RecoveryReport, error) {
	if window <= 0 {
		return nil, fmt.Errorf("recovery report window must be positive")
	}
	if window > maxReportWindow {
		return nil, fmt.Errorf("recovery report window %s exceeds the %s retention horizon", window, maxReportWindow)
	}
	to := time.Now()
	from := to.Add(-window)
	// Bounded read, deliberately fail-loud. This query has no natural size: a
	// 500-node fleet over the 366-day horizon can hold far more incidents than
	// belong in one process's memory at once. The tempting fix — a plain LIMIT
	// — is the one thing that must not happen here, because a truncated set
	// still aggregates cleanly and hands back a capacity number that looks
	// authoritative and is simply wrong. Ask for one row more than the cap so
	// hitting it is detectable, and say so instead of answering.
	incidents, err := c.store.ListIncidents(ctx, store.IncidentFilter{
		ActiveSince: from,
		Limit:       maxReportIncidents + 1,
	})
	if err != nil {
		return nil, err
	}
	if len(incidents) > maxReportIncidents {
		return nil, fmt.Errorf(
			"the window %s covers more than %d incidents, which is more than this report will total in one pass; "+
				"narrow the window (a truncated total would be wrong rather than merely incomplete)",
			window, maxReportIncidents)
	}
	nodes, err := c.store.ListRetainedNodes(ctx)
	if err != nil {
		return nil, err
	}
	// One inventory read for the whole report: expanding a node-scoped
	// incident per incident would issue a query per row and still answer the
	// same question.
	gpusPerNode := make(map[string]int, len(nodes))
	inventory := make(map[string]*types.Node, len(nodes))
	for _, n := range nodes {
		gpusPerNode[n.Name] = len(n.GPUs)
		inventory[n.Name] = n
	}
	// And one audit read for the whole report, asked only about the incidents
	// whose answer can change a number: RESOLVED is the only state that counts
	// toward recovery, so nothing else needs its trail read.
	resolved := make([]string, 0, len(incidents))
	for _, inc := range incidents {
		if inc != nil && inc.State == types.StateResolved {
			resolved = append(resolved, inc.ID)
		}
	}
	executed, err := c.store.VerifiedStepResults(ctx, resolved)
	if err != nil {
		// Fail loud. Without the audit there is no way to tell a repair from an
		// incident that merely aged out quietly, and the difference is the whole
		// meaning of the headline number — answering anyway would hand back a
		// figure that looks authoritative and may be entirely observation.
		return nil, fmt.Errorf("reading remediation evidence from the audit trail: %w", err)
	}
	remediated := make(map[string]bool, len(executed))
	for _, inc := range incidents {
		if inc != nil && inc.State == types.StateResolved {
			remediated[inc.ID] = remediationOutcome(executed[inc.ID], inc.DryRun)
		}
	}
	rc := c.runtimeConfig(ctx)
	report := aggregateRecoveryOf(incidents, reportInventory{gpusPerNode: gpusPerNode, nodes: inventory, rates: rc.CostRates},
		remediated, from, to, rc.ManualRecoveryBaseline)
	opened := make(map[string]time.Time, len(incidents))
	for _, inc := range incidents {
		if inc != nil {
			opened[inc.ID] = inc.OpenedAt
		}
	}
	for i := range report.IncidentDetails {
		row := &report.IncidentDetails[i]
		workers, err := c.IncidentTrainingWorkers(ctx, row.ID)
		if err != nil {
			return nil, err
		}
		if len(workers) == 0 {
			continue
		}
		trail, err := c.store.AuditTrail(ctx, row.ID)
		if err != nil {
			return nil, err
		}
		drainAt := lastLiveDrainStart(trail)
		var receipts map[string]time.Time
		if reader, ok := c.store.(interface {
			TrainingCheckpointsAt(context.Context, string, time.Time) (map[string]time.Time, error)
		}); ok && !drainAt.IsZero() {
			receipts, err = reader.TrainingCheckpointsAt(ctx, row.ID, drainAt)
			if err != nil {
				return nil, err
			}
		}
		ready := types.VerifiedInfrastructureTime(trail)
		var confirmed map[string]time.Time
		if ready != nil {
			confirmed, err = c.TrainingConfirmations(ctx, row.ID, *ready)
			if err != nil {
				return nil, err
			}
		}
		for _, job := range types.GroupAffectedJobs(workers) {
			if job.Owner == nil {
				continue
			}
			entry := types.JobRecoveryTiming{Namespace: job.Namespace, Owner: *job.Owner}
			if received, ok := receipts[job.Owner.UID]; ok {
				age := drainAt.Sub(received).Seconds()
				entry.CheckpointAgeAtDrainSeconds = &age
			}
			if ready != nil && !ready.Before(opened[row.ID]) {
				elapsed := ready.Sub(opened[row.ID]).Seconds()
				entry.InfrastructureReadySeconds = &elapsed
				if at := confirmed[job.Owner.UID]; at.After(*ready) {
					elapsed := at.Sub(opened[row.ID]).Seconds()
					entry.ProgressConfirmedSeconds = &elapsed
				}
			}
			row.Jobs = append(row.Jobs, entry)
		}
	}
	return report, nil
}

// lastLiveDrainStart dates the drain by its start, but waits for evidence
// of execution. Older controllers recorded the mode on the start itself.
func lastLiveDrainStart(trail []*types.AuditEntry) time.Time {
	const wire = "platform.drain"
	var last time.Time
	var start *types.AuditEntry
	finish := func() {
		if start != nil && start.Result == auditExecutingResult(wire) && !start.DryRun {
			last = start.Time
		}
		start = nil
	}
	for _, e := range trail {
		if e == nil {
			continue
		}
		row := auditRow(e)
		switch {
		case e.ToState == types.StateOpen && e.FromState != e.ToState:
			last, start = time.Time{}, nil
		case row.StartsStep():
			finish()
			if e.Result == auditStepStartResult(wire) || e.Result == auditExecutingResult(wire) {
				start = e
			}
		case row.LeavesStep():
			finish()
		case start != nil && e.Action == start.Action && row.StepRecord() && strings.HasPrefix(e.Result, auditStepOutcomePrefix):
			if row.RunMode() == auditrows.RunLive && e.Result == auditStepOutcomeResult(wire, false, true) {
				last = start.Time
			}
			start = nil
		}
	}
	finish()
	return last
}

// auditExecutingResult is the historical result format written by releases
// before outcome auditing. The current format records a step-start transition
// and a post-dispatch outcome separately. The wire action must live in Result,
// rather than Action, because the latter is a playbook author's arbitrary step
// name ("record", "notify", "reset"). This preserves report compatibility
// without a schema migration.
const (
	auditExecutingPrefix = auditrows.ExecutingPrefix
	// auditSimulatingPrefix marks a step the controller entered EXECUTING for
	// and then simulated, because the LIVE gate said dry-run.
	//
	// The distinction has to be durable and per-step. Execution follows the
	// live gate while the incident's own dry-run flag is stamped once, at open
	// — so an incident opened Enabled and switched to DryRun mid-ladder
	// executes nothing at all and still carries DryRun=false. Every accounting
	// read keyed on that flag then folds it into the REAL report: the fleet is
	// told it got its GPU-hours back from ladders that touched nothing. That is
	// precisely the number the observed-only bucket exists to protect, reached
	// one layer down.
	auditSimulatingPrefix = auditrows.SimulatingPrefix
	// auditStepStartPrefix says a step durably entered EXECUTING. It deliberately
	// does not claim that its side effect ran: a DryRun reload can land after
	// admission but before executeStep's final safety check. The corresponding
	// step-outcome record below is the evidence the recovery report consumes.
	auditStepStartPrefix = "step-start: "
	// auditStepOutcomePrefix namespaces the durable post-dispatch outcome. It
	// is kept separate from the historical executing/simulating prefixes so the
	// store can fall back to records written before outcome auditing existed.
	auditStepOutcomePrefix = auditrows.StepOutcomePrefix
	auditStepUnknownPrefix = auditStepOutcomePrefix + auditrows.UnknownPrefix
	// auditStepNotStartedPrefix is the outcome of a step that failed before
	// its own action ran: an add-first step whose replacement never came.
	// Every reader counts it as the unknown outcome it stands for, except
	// the handover where the ladder ends after a refused successor
	// (repairRan): there, it changed nothing.
	auditStepNotStartedPrefix = auditStepOutcomePrefix + auditNotStarted
	auditNotStarted           = "not started "
)

func auditExecutingResult(wireAction string) string { return auditExecutingPrefix + wireAction }

func auditStepResult(wireAction string, simulated bool) string {
	if simulated {
		return auditSimulatingPrefix + wireAction
	}
	return auditExecutingResult(wireAction)
}

func auditStepStartResult(wireAction string) string { return auditStepStartPrefix + wireAction }

func auditStepOutcomeResult(wireAction string, simulated, known bool) string {
	if !known {
		return auditStepUnknownPrefix + wireAction
	}
	return auditStepOutcomePrefix + auditStepResult(wireAction, simulated)
}

func auditStepNotStartedResult(wireAction string) string {
	return auditStepNotStartedPrefix + wireAction
}

// unknownOutcome reports whether an outcome, without its prefix, records no
// known result of the step's action.
func unknownOutcome(result string) bool {
	return strings.HasPrefix(result, "unknown ") || strings.HasPrefix(result, auditNotStarted)
}

// remediationExecuted reports whether an incident's durable step outcomes
// prove that something was actually DONE to the fleet. It also accepts the
// former transition-into-EXECUTING records as a compatibility fallback.
//
// The test is the action registry's Kind, which already divides the actions
// that change the fleet from the two that do not. A notify step records and
// tells somebody; a verify step reads health back. Neither is a repair, and a
// ladder made only of those — the shipped observe-first ones, and the
// two-step Observe+VerifyGPUHealth example in config/samples — reaches
// RESOLVED having changed nothing at all. Counting that as returned capacity
// is the same claim as counting a class with no playbook, made one layer down.
//
// Anything this build cannot classify is counted as remediation: a row written
// by an older controller, or one naming an action this binary no longer has.
// "A step ran, we cannot say which" honestly reads as a step having run, and
// guessing the other way would retroactively rewrite an existing
// installation's whole history into observation. The headline defect — a class
// with no playbook at all — produces no EXECUTING row whatsoever, so it is
// caught regardless.
// A failed or rejected action without a successful executor result is unknown
// rather than remediation. Its separate failure audit preserves the diagnosis;
// reporting capacity as recovered without a success acknowledgement would be
// an unsupported claim. Simulated outcomes do not count either, however the
// incident was stamped when it opened.
func remediationOutcome(results []string, simulated bool) bool {
	for _, result := range results {
		if outcome, ok := strings.CutPrefix(result, auditStepOutcomePrefix); ok {
			result = outcome
		}
		if unknownOutcome(result) {
			continue
		}
		if simulated != strings.HasPrefix(result, auditSimulatingPrefix) {
			continue
		}
		prefix := auditExecutingPrefix
		if simulated {
			prefix = auditSimulatingPrefix
		}
		wire, formatted := strings.CutPrefix(result, prefix)
		if !formatted {
			return true
		}
		def, known := action.ByWire(wire)
		if known && (def.Kind == action.KindNotify || def.Kind == action.KindVerify) {
			continue
		}
		return true
	}
	return false
}

// aggregateRecovery turns raw incidents into the window's capacity numbers.
//
// The definitions it commits to, each of which the CLI and docs must repeat
// verbatim so no reader has to guess what a number counts:
//
//   - An incident is IN the window when its degraded interval overlaps
//     [from, to]. Membership by "opened in the window" would drop the very
//     incidents a capacity owner cares most about — the long ones.
//   - Degraded GPU-hours are clipped to the window, so the number can never
//     exceed the GPU-time the window actually contained.
//   - RECOVERED means the incident reached RESOLVED **and** its audit trail
//     records a remediation step actually executing. NEEDS_HUMAN and EXPIRED
//     do not count, and a NEEDS_HUMAN incident keeps accruing degraded time:
//     automation stopped, the capacity did not come back. This is stricter
//     than kubeneuron_incidents_recovered_total's sibling histogram, which
//     stops the clock at the park; the strict reading is the one that cannot
//     overclaim.
//   - OBSERVED ONLY is the rest of RESOLVED: an incident that closed without
//     anything being done to the fleet. A problem class with no policy bound
//     to it opens an incident, observes, and quiet-resolves — and used to be
//     counted as recovered capacity, so an incomplete policy set inflated the
//     one number this report exists to be trusted on. It is reported as its
//     own bucket rather than dropped, because those incidents did degrade the
//     fleet and the hours are real; only the recovery is absent.
//   - UNATTENDED means the incident never minted an approval round
//     (ApprovalEpoch == 0), the same test recordRecoveryOutcome applies. It is
//     a subset of RECOVERED, so an observed-only close can no longer arrive in
//     it by never having asked anybody.
//   - MTTR uses the FULL open-to-resolved duration of incidents that RECOVERED
//     inside the window. A clipped duration is not a recovery time, and
//     neither is the age of an incident nothing repaired.
//   - An announced interruption is counted apart, with no GPU-hours. An
//     incident of a lifetime error count (detect.LifetimeCount) is left out
//     of every number: the GPU kept serving.
//
// remediated answers "did a remediation step run" per incident ID; an ID
// absent from it did not.
func aggregateRecovery(incidents []*types.Incident, gpusPerNode map[string]int, remediated map[string]bool, from, to time.Time, baseline time.Duration) *types.RecoveryReport {
	return aggregateRecoveryOf(incidents, reportInventory{gpusPerNode: gpusPerNode}, remediated, from, to, baseline)
}

// reportInventory is what the report reads of the inventory: the agent GPUs
// of each node, the node rows, and the operator's cost rates.
type reportInventory struct {
	gpusPerNode map[string]int
	nodes       map[string]*types.Node
	rates       *config.CostRates
}

func aggregateRecoveryOf(incidents []*types.Incident, inv reportInventory, remediated map[string]bool, from, to time.Time, baseline time.Duration) *types.RecoveryReport {
	report := aggregateRecoverySubset(incidents, inv, remediated, from, to, false, baseline)
	// The simulated view answers the question a pilot actually has. The
	// checklist tells them to stay in dry-run until they have watched the
	// system decide, and for that whole period the real report is empty by
	// construction — so at the moment somebody asks "what would this have got
	// us", the answer was a blank table. Same arithmetic, same incidents,
	// labelled as a simulation and never folded into the headline.
	if report.DryRunExcluded > 0 {
		sim := aggregateRecoverySubset(incidents, inv, remediated, from, to, true, baseline)
		report.Simulated = &types.SimulatedRecovery{
			IncidentDetails:          sim.IncidentDetails,
			IncidentDetailsTruncated: sim.IncidentDetailsTruncated,
			WouldHaveSaved:           sim.SavingsEstimate,
			Incidents:                sim.Incidents,
			WouldRecover:             sim.Recovered,
			WouldRecoverUnattended:   sim.RecoveredUnattended,
			ObservedOnly:             sim.ObservedOnly,
			DegradedGPUHours:         sim.DegradedGPUHours,
			WouldRecoverGPUHours:     sim.RecoveredGPUHours,
			MTTR:                     sim.MTTR,
			AnnouncedInterruptions:   sim.AnnouncedInterruptions,
			AcceleratorHours:         sim.AcceleratorHours,
		}
	}
	return report
}

// aggregateRecoverySubset is the arithmetic, over either the real incidents or
// the dry-run ones.
func aggregateRecoverySubset(incidents []*types.Incident, inv reportInventory, remediated map[string]bool, from, to time.Time, wantDryRun bool, baseline time.Duration) *types.RecoveryReport {
	report := &types.RecoveryReport{
		From: from, To: to,
		// Both slices are initialised so an empty report marshals as [] and
		// not null: a client iterating the array should not have to special-
		// case the quiet fleet, which is the normal one.
		Classes: make([]types.RecoveryClassReport, 0),
		Open:    make([]types.RecoveryOpenIncident, 0),
	}
	if baseline > 0 {
		report.SavingsEstimate = &types.SavingsEstimate{ManualBaselineSeconds: baseline.Seconds()}
	}
	type classAccum struct {
		row       types.RecoveryClassReport
		durations []float64
		accel     *acceleratorAccum
	}
	classes := map[types.ProblemClass]*classAccum{}
	var mttrSamples []float64
	recovered := map[string][]gpuBoundary{}
	saved := map[string][]gpuBoundary{}
	accel := newAcceleratorAccum()

	for _, inc := range incidents {
		if inc != nil && detect.LifetimeCount(inc.Class) {
			// A count of errors over a GPU's life is not a fault now: the GPU
			// kept serving, so its incident degraded no capacity and
			// recovered none, as the degraded counter and gauge read it. It
			// can stay open for as long as the GPU does; a report with it
			// reads as one without it.
			continue
		}
		if inc != nil && inc.DryRun != wantDryRun {
			// Dry-run executes nothing, so nothing was recovered. Dry-run is
			// also the SHIPPED DEFAULT, and its incidents run the whole ladder
			// on synthetic successes and reach RESOLVED with no approval —
			// which would have made a fresh install report GPU-hours "returned
			// to service" and 100% unattended recovery for a system that had
			// not touched a node. The one number this report exists to be
			// trusted on cannot be the one that lies out of the box.
			//
			// So they are aggregated SEPARATELY rather than dropped: the same
			// arithmetic over the same incidents, labelled as the simulation
			// it is. See RecoveryReport.Simulated.
			if !wantDryRun {
				report.DryRunExcluded++
			}
			continue
		}
		if inc == nil || inc.OpenedAt.IsZero() {
			// Without an open time there is no interval to charge. Skipping
			// undercounts; guessing one would invent capacity loss.
			continue
		}
		start, end := degradedInterval(inc, to)
		overlapStart, overlapEnd := laterOf(start, from), earlierOf(end, to)
		if !overlapEnd.After(overlapStart) {
			continue
		}
		if inc.Class == types.ClassCloudInterruption {
			// The cloud announced it will take a healthy node: no capacity
			// was degraded and nothing is recovered.
			report.AnnouncedInterruptions++
			continue
		}
		// The GPU-hour fields count GPUs only: an incident on TPU chips or
		// AWS Neuron devices is in the incident counts and in its own unit
		// below, never in a GPU-hour.
		gpus, assumed := 0, false
		node, counts := inv.nodes[inc.Target.Node], inv.gpusPerNode
		if !matchesIncidentInventory(inc, node) {
			node, counts = nil, nil
		}
		if coversGPU(inc, node) {
			gpus, assumed = affectedGPUCount(inc, counts)
		}
		if assumed {
			report.AssumedSingleGPU++
		}
		span := overlapEnd.Sub(overlapStart).Hours()
		hours := span * float64(gpus)
		var accelRecoveredSpan, accelSavedSpan *[2]time.Time
		accelState := accelOpen

		acc := classes[inc.Class]
		if acc == nil {
			acc = &classAccum{row: types.RecoveryClassReport{Class: inc.Class}, accel: newAcceleratorAccum()}
			classes[inc.Class] = acc
		}
		report.Incidents++
		report.DegradedGPUHours += hours
		acc.row.Incidents++
		acc.row.DegradedGPUHours += hours

		detail := types.RecoveryIncident{ID: inc.ID, Node: inc.Target.Node, Vendor: inc.Vendor, State: inc.State, DegradedGPUHours: roundHours(hours),
			Accelerators: slices.Clone(inc.Accelerators)}
		switch {
		case inc.State == types.StateSuperseded:
			accelState = accelSuperseded
			report.Superseded++
			report.SupersededGPUHours += hours
			acc.row.Superseded++
			acc.row.SupersededGPUHours += hours
		case inc.State != types.StateResolved:
			// Neither recovered nor observed-only.
		case !remediated[inc.ID]:
			// RESOLVED, but nothing was ever executed against the fleet. The
			// degraded hours above are real and stay in the total; the recovery
			// is not, so it is counted here and nowhere else.
			accelState = accelObservedOnly
			report.ObservedOnly++
			report.ObservedOnlyGPUHours += hours
			acc.row.ObservedOnly++
			acc.row.ObservedOnlyGPUHours += hours
		default:
			report.Recovered++
			device := recoveryDevice(inc)
			if gpus > 0 {
				recovered[inc.Target.Node] = append(recovered[inc.Target.Node], gpuBoundary{overlapStart, device, gpus}, gpuBoundary{overlapEnd, device, -gpus})
			}
			accelState, accelRecoveredSpan = accelRecovered, &[2]time.Time{overlapStart, overlapEnd}
			acc.row.Recovered++
			acc.row.RecoveredGPUHours += hours
			if inc.ApprovalEpoch == 0 {
				report.RecoveredUnattended++
				acc.row.RecoveredUnattended++
			}
			// Only a recovery that COMPLETED inside the window contributes a
			// recovery time; one that completed later would report a duration
			// the window cannot account for.
			if !end.Before(from) && !end.After(to) {
				duration := end.Sub(start)
				if report.SavingsEstimate != nil && !assumed && gpus > 0 && baseline > duration {
					saved[inc.Target.Node] = append(saved[inc.Target.Node], gpuBoundary{end, device, gpus}, gpuBoundary{start.Add(baseline), device, -gpus})
				}
				if report.SavingsEstimate != nil && baseline > duration {
					accelSavedSpan = &[2]time.Time{end, start.Add(baseline)}
				}
				seconds := duration.Seconds()
				detail.RecoverySeconds = &seconds
				mttrSamples = append(mttrSamples, seconds)
				acc.durations = append(acc.durations, seconds)
			}
		}
		accel.add(inc, span, accelState, recoveryDevice(inc), accelRecoveredSpan, accelSavedSpan)
		acc.accel.add(inc, span, accelState, recoveryDevice(inc), accelRecoveredSpan, nil)
		report.IncidentDetails = append(report.IncidentDetails, detail)
		if !inc.State.Terminal() {
			report.Open = append(report.Open, types.RecoveryOpenIncident{
				ID:               inc.ID,
				Class:            inc.Class,
				Node:             inc.Target.Node,
				GPUUUID:          inc.Target.GPUUUID,
				State:            inc.State,
				OpenedAt:         inc.OpenedAt,
				DegradedGPUHours: roundHours(hours),
			})
		}
	}

	var baselineSeconds float64
	if report.SavingsEstimate != nil {
		baselineSeconds = baseline.Seconds()
	}
	report.AcceleratorHours = accel.result(baselineSeconds, inv.rates)
	report.DegradedGPUHours = roundHours(report.DegradedGPUHours)
	report.RecoveredGPUHours = roundHours(distinctGPUHours(recovered))
	if report.SavingsEstimate != nil {
		report.SavingsEstimate.GPUHoursSaved = roundHours(distinctGPUHours(saved))
	}
	report.ObservedOnlyGPUHours = roundHours(report.ObservedOnlyGPUHours)
	report.SupersededGPUHours = roundHours(report.SupersededGPUHours)
	report.MTTR = summarizeLatency(mttrSamples)
	report.Classes = make([]types.RecoveryClassReport, 0, len(classes))
	for _, acc := range classes {
		acc.row.DegradedGPUHours = roundHours(acc.row.DegradedGPUHours)
		acc.row.RecoveredGPUHours = roundHours(acc.row.RecoveredGPUHours)
		acc.row.ObservedOnlyGPUHours = roundHours(acc.row.ObservedOnlyGPUHours)
		acc.row.SupersededGPUHours = roundHours(acc.row.SupersededGPUHours)
		acc.row.MTTR = summarizeLatency(acc.durations)
		acc.row.AcceleratorHours = acc.accel.result(0, nil)
		report.Classes = append(report.Classes, acc.row)
	}
	// Cost ranking first, then class name: a stable order keeps two runs over
	// the same data byte-identical, which is what makes the report diffable.
	sort.Slice(report.Classes, func(i, j int) bool {
		if report.Classes[i].DegradedGPUHours != report.Classes[j].DegradedGPUHours {
			return report.Classes[i].DegradedGPUHours > report.Classes[j].DegradedGPUHours
		}
		return report.Classes[i].Class < report.Classes[j].Class
	})
	const maxDetails = 200
	if len(report.IncidentDetails) > maxDetails {
		rows := report.IncidentDetails
		sort.Slice(rows, func(i, j int) bool {
			if rows[i].DegradedGPUHours == rows[j].DegradedGPUHours {
				return rows[i].ID < rows[j].ID
			}
			return rows[i].DegradedGPUHours > rows[j].DegradedGPUHours
		})
		report.IncidentDetails = rows[:maxDetails]
		report.IncidentDetailsTruncated = true
	}
	sort.Slice(report.Open, func(i, j int) bool {
		if !report.Open[i].OpenedAt.Equal(report.Open[j].OpenedAt) {
			return report.Open[i].OpenedAt.Before(report.Open[j].OpenedAt)
		}
		return report.Open[i].ID < report.Open[j].ID
	})
	return report
}

// recoveryDevice names the device of a device-scoped incident for counting
// its intervals once; empty for a node-scoped one.
func recoveryDevice(inc *types.Incident) string {
	if inc.Target.GPUUUID != "" {
		return inc.Target.GPUUUID
	}
	if inc.Target.PCIAddr != "" {
		return "pci:" + inc.Target.PCIAddr
	}
	return ""
}

// degradedInterval is the span an incident charges capacity for. Only a
// lifecycle-terminal state stops the clock: an incident parked in NEEDS_HUMAN
// is still degrading the fleet until somebody resolves it, and reporting it
// as finished at the park would credit KubeNeuron for capacity it never
// returned. EXPIRED stops at its transition because the row is closed and
// nothing further is known — an honest end, not a claim of recovery.
func degradedInterval(inc *types.Incident, now time.Time) (start, end time.Time) {
	start, end = inc.OpenedAt, now
	switch {
	case inc.State == types.StateResolved && inc.ResolvedAt != nil:
		end = *inc.ResolvedAt
	case inc.State.Terminal():
		// Pre-0002 rows carry no state_changed_at; updated_at is the closest
		// durable stamp of when the row stopped moving.
		end = firstSetTime(inc.StateChangedAt, inc.UpdatedAt, now)
	}
	if end.Before(start) {
		// Backwards clocks and hand-edited rows exist. Charging a negative
		// interval would silently subtract capacity loss from the fleet total.
		end = start
	}
	return start, end
}

// affectedGPUCount is how many accelerators an incident covers — the same
// rule recordRecoveryOutcome applies, so the report and the Prometheus
// counter cannot disagree about what a GPU-hour is: the GPUs recorded when
// it opened; without that record, one for a GPU-scoped incident, the node's
// registered inventory for a node-scoped one. Unknown
// inventory counts as one and is reported as an assumption, because
// undercounting is the honest failure direction for a capacity number.
func affectedGPUCount(inc *types.Incident, gpusPerNode map[string]int) (gpus int, assumed bool) {
	// The same rule as affectedGPUs, asked of the same predicate, because these
	// two numbers are supposed to agree and drifted apart once already.
	if n, ok := recordedGPUs(inc); ok {
		return n, false
	}
	if inc.Target.IsDeviceScoped() {
		return 1, false
	}
	if inc.DeletedNodeGPUs != nil {
		return max(1, *inc.DeletedNodeGPUs), *inc.DeletedNodeGPUs == 0
	}
	if n := gpusPerNode[inc.Target.Node]; n > 0 {
		return n, false
	}
	return 1, true
}

// summarizeLatency computes the distribution from the raw durations. With the
// store as the source there is no reason to interpolate a histogram bucket
// when the exact percentile is available; percentiles are nearest-rank, so
// every reported value is a duration some incident actually took.
func summarizeLatency(seconds []float64) types.RecoveryLatency {
	if len(seconds) == 0 {
		return types.RecoveryLatency{}
	}
	sorted := append([]float64(nil), seconds...)
	sort.Float64s(sorted)
	sum := 0.0
	for _, s := range sorted {
		sum += s
	}
	return types.RecoveryLatency{
		Samples:     len(sorted),
		MeanSeconds: roundSeconds(sum / float64(len(sorted))),
		P50Seconds:  roundSeconds(nearestRank(sorted, 0.5)),
		P90Seconds:  roundSeconds(nearestRank(sorted, 0.9)),
	}
}

func nearestRank(sorted []float64, quantile float64) float64 {
	idx := int(math.Ceil(quantile*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

// roundHours and roundSeconds quantize the report so two runs over unchanged
// data produce byte-identical JSON: float accumulation order otherwise leaks
// into the last digits and makes a diff look like a change. 1e-4 GPU-hours is
// a third of a GPU-second — below any capacity decision.
func roundHours(v float64) float64   { return math.Round(v*1e4) / 1e4 }
func roundSeconds(v float64) float64 { return math.Round(v*10) / 10 }

func firstSetTime(candidates ...time.Time) time.Time {
	for _, t := range candidates {
		if !t.IsZero() {
			return t
		}
	}
	return time.Time{}
}

func laterOf(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func earlierOf(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// Sweep each node independently. A node-wide interval covers its device
// intervals, and concurrent faults on one device cover that device once.
type gpuBoundary struct {
	at    time.Time
	gpu   string
	delta int
}

func distinctGPUHours(nodes map[string][]gpuBoundary) float64 {
	var hours float64
	for _, events := range nodes {
		sort.Slice(events, func(i, j int) bool { return events[i].at.Before(events[j].at) })
		active := map[string]int{}
		nodeIntervals, nodeGPUs := 0, 0
		last := events[0].at
		for _, event := range events {
			count := len(active)
			if nodeIntervals > 0 {
				count = max(count, nodeGPUs)
			}
			hours += event.at.Sub(last).Hours() * float64(count)
			last = event.at
			if event.gpu == "" {
				if event.delta > 0 {
					nodeIntervals++
					nodeGPUs = event.delta
				} else {
					nodeIntervals--
				}
				continue
			}
			active[event.gpu] += event.delta
			if active[event.gpu] == 0 {
				delete(active, event.gpu)
			}
		}
	}
	return hours
}
