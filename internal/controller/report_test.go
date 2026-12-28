// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/kubeneuron/kubeneuron/internal/checkpoint"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// The report is the number a budget conversation quotes, so every definition
// it commits to gets a case here: window membership and clipping, what counts
// as recovered, what counts as unattended, GPU scope expansion, and the
// incidents that must NOT be silently closed (NEEDS_HUMAN).

func at(base time.Time, hours float64) time.Time {
	return base.Add(time.Duration(hours * float64(time.Hour)))
}

// allRemediated is the "a step ran for every one of these" evidence map. The
// cases below are about window arithmetic and GPU scope, not about coverage,
// so they assert against a fleet whose ladders all executed; the observed-only
// half has its own tests further down.
func allRemediated(incidents []*types.Incident) map[string]bool {
	out := make(map[string]bool, len(incidents))
	for _, inc := range incidents {
		if inc != nil {
			out[inc.ID] = true
		}
	}
	return out
}

func incident(id string, class types.ProblemClass, node, gpu string, state types.IncidentState, opened, changed time.Time) *types.Incident {
	inc := &types.Incident{
		ID:             id,
		Class:          class,
		Target:         types.Target{Node: node, GPUUUID: gpu},
		State:          state,
		OpenedAt:       opened,
		UpdatedAt:      changed,
		StateChangedAt: changed,
	}
	if state == types.StateResolved {
		resolved := changed
		inc.ResolvedAt = &resolved
	}
	return inc
}

func TestAggregateRecovery(t *testing.T) {
	// A fixed window makes every expectation arithmetic a reviewer can redo:
	// from = T-24h, to = T.
	to := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	from := to.Add(-24 * time.Hour)
	inventory := map[string]int{"node-8gpu": 8, "node-1gpu": 1}

	tests := []struct {
		name      string
		incidents []*types.Incident
		want      types.RecoveryReport
	}{
		{
			name: "gpu-scoped resolve, unattended: one GPU for two hours",
			incidents: []*types.Incident{
				incident("i1", "ecc-dbe", "node-8gpu", "GPU-1", types.StateResolved, at(to, -6), at(to, -4)),
			},
			want: types.RecoveryReport{
				Incidents: 1, Recovered: 1, RecoveredUnattended: 1,
				DegradedGPUHours: 2, RecoveredGPUHours: 2,
			},
		},
		{
			name: "node-scoped resolve charges the node's whole inventory",
			incidents: []*types.Incident{
				incident("i1", "fell-off-bus", "node-8gpu", "", types.StateResolved, at(to, -3), at(to, -2)),
			},
			want: types.RecoveryReport{
				Incidents: 1, Recovered: 1, RecoveredUnattended: 1,
				DegradedGPUHours: 8, RecoveredGPUHours: 8,
			},
		},
		{
			name: "node-scoped incident on an unknown node counts one GPU and says so",
			incidents: []*types.Incident{
				incident("i1", "fell-off-bus", "node-unregistered", "", types.StateResolved, at(to, -3), at(to, -2)),
			},
			want: types.RecoveryReport{
				Incidents: 1, Recovered: 1, RecoveredUnattended: 1,
				DegradedGPUHours: 1, RecoveredGPUHours: 1, AssumedSingleGPU: 1,
			},
		},
		{
			name: "an approval round makes the recovery attended",
			incidents: []*types.Incident{
				func() *types.Incident {
					inc := incident("i1", "ecc-dbe", "node-8gpu", "GPU-1", types.StateResolved, at(to, -2), at(to, -1))
					inc.ApprovalEpoch = 2
					return inc
				}(),
			},
			want: types.RecoveryReport{
				Incidents: 1, Recovered: 1, RecoveredUnattended: 0,
				DegradedGPUHours: 1, RecoveredGPUHours: 1,
			},
		},
		{
			name: "NEEDS_HUMAN is neither recovered nor finished: it keeps accruing to now",
			incidents: []*types.Incident{
				incident("i1", "thermal", "node-8gpu", "GPU-1", types.StateNeedsHuman, at(to, -5), at(to, -4)),
			},
			want: types.RecoveryReport{
				Incidents: 1, DegradedGPUHours: 5,
			},
		},
		{
			name: "EXPIRED stops the clock but returns nothing",
			incidents: []*types.Incident{
				incident("i1", "thermal", "node-8gpu", "GPU-1", types.StateExpired, at(to, -5), at(to, -4)),
			},
			want: types.RecoveryReport{
				Incidents: 1, DegradedGPUHours: 1,
			},
		},
		{
			name: "an incident that ended before the window is out of it",
			incidents: []*types.Incident{
				incident("i1", "ecc-dbe", "node-8gpu", "GPU-1", types.StateResolved, at(to, -40), at(to, -30)),
			},
			want: types.RecoveryReport{},
		},
		{
			name: "an incident straddling the window boundary is clipped to it",
			incidents: []*types.Incident{
				// Open 30h, of which 6h fall inside the 24h window.
				incident("i1", "ecc-dbe", "node-8gpu", "GPU-1", types.StateResolved, at(to, -30), at(to, -18)),
			},
			want: types.RecoveryReport{
				Incidents: 1, Recovered: 1, RecoveredUnattended: 1,
				DegradedGPUHours: 6, RecoveredGPUHours: 6,
				// The recovery completed in the window, so MTTR sees its FULL
				// 12h duration, not the clipped 6h.
				MTTR: types.RecoveryLatency{Samples: 1, MeanSeconds: 43200, P50Seconds: 43200, P90Seconds: 43200},
			},
		},
		{
			name: "a still-open incident is charged up to now",
			incidents: []*types.Incident{
				incident("i1", "ecc-dbe", "node-8gpu", "GPU-1", types.StateExecuting, at(to, -3), at(to, -3)),
			},
			want: types.RecoveryReport{
				Incidents: 1, DegradedGPUHours: 3,
			},
		},
		{
			name: "an incident with no open time cannot be measured and is skipped",
			incidents: []*types.Incident{
				{ID: "i1", Class: "ecc-dbe", State: types.StateResolved},
			},
			want: types.RecoveryReport{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := aggregateRecovery(tc.incidents, inventory, allRemediated(tc.incidents), from, to, 0)
			if got.Incidents != tc.want.Incidents {
				t.Errorf("incidents = %d, want %d", got.Incidents, tc.want.Incidents)
			}
			if got.Recovered != tc.want.Recovered {
				t.Errorf("recovered = %d, want %d", got.Recovered, tc.want.Recovered)
			}
			if got.RecoveredUnattended != tc.want.RecoveredUnattended {
				t.Errorf("recovered unattended = %d, want %d", got.RecoveredUnattended, tc.want.RecoveredUnattended)
			}
			if got.DegradedGPUHours != tc.want.DegradedGPUHours {
				t.Errorf("degraded GPU-hours = %v, want %v", got.DegradedGPUHours, tc.want.DegradedGPUHours)
			}
			if got.RecoveredGPUHours != tc.want.RecoveredGPUHours {
				t.Errorf("recovered GPU-hours = %v, want %v", got.RecoveredGPUHours, tc.want.RecoveredGPUHours)
			}
			if got.AssumedSingleGPU != tc.want.AssumedSingleGPU {
				t.Errorf("assumed-single-GPU incidents = %d, want %d", got.AssumedSingleGPU, tc.want.AssumedSingleGPU)
			}
			if tc.want.MTTR.Samples > 0 && got.MTTR != tc.want.MTTR {
				t.Errorf("MTTR = %+v, want %+v", got.MTTR, tc.want.MTTR)
			}
			if got.From != from || got.To != to {
				t.Errorf("window = %s..%s, want %s..%s", got.From, got.To, from, to)
			}
		})
	}
}

func TestAggregateRecoveryRanksClassesAndListsOpenIncidents(t *testing.T) {
	to := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	from := to.Add(-24 * time.Hour)
	inventory := map[string]int{"node-8gpu": 8}

	attended := incident("attended", "ecc-dbe", "node-8gpu", "GPU-2", types.StateResolved, at(to, -8), at(to, -6))
	attended.ApprovalEpoch = 1

	incidents := []*types.Incident{
		// 8 GPUs x 4h = 32 GPU-hours, recovered without a human.
		incident("bus", "fell-off-bus", "node-8gpu", "", types.StateResolved, at(to, -10), at(to, -6)),
		// 1 GPU x 2h = 2 GPU-hours, recovered after an approval.
		attended,
		// 1 GPU x 1h = 1 GPU-hour, still executing.
		incident("running", "ecc-dbe", "node-8gpu", "GPU-3", types.StateExecuting, at(to, -1), at(to, -1)),
		// 1 GPU x 12h = 12 GPU-hours, parked for a human since hour 11.
		incident("parked", "ecc-dbe", "node-8gpu", "GPU-4", types.StateNeedsHuman, at(to, -12), at(to, -11)),
	}
	report := aggregateRecovery(incidents, inventory, allRemediated(incidents), from, to, 0)

	if report.DegradedGPUHours != 47 || report.RecoveredGPUHours != 32 {
		t.Fatalf("degraded/recovered = %v/%v GPU-hours, want 47/32", report.DegradedGPUHours, report.RecoveredGPUHours)
	}
	if report.Recovered != 2 || report.RecoveredUnattended != 1 {
		t.Fatalf("recovered/unattended = %d/%d, want 2/1", report.Recovered, report.RecoveredUnattended)
	}
	// MTTR over the two resolutions: 4h and 2h. Nearest-rank p50 of [7200,
	// 14400] is the lower sample; p90 the upper.
	want := types.RecoveryLatency{Samples: 2, MeanSeconds: 10800, P50Seconds: 7200, P90Seconds: 14400}
	if report.MTTR != want {
		t.Fatalf("MTTR = %+v, want %+v", report.MTTR, want)
	}

	if len(report.Classes) != 2 {
		t.Fatalf("classes = %d, want 2", len(report.Classes))
	}
	if report.Classes[0].Class != "fell-off-bus" || report.Classes[0].DegradedGPUHours != 32 {
		t.Fatalf("top class = %+v, want fell-off-bus at 32 GPU-hours", report.Classes[0])
	}
	ecc := report.Classes[1]
	if ecc.Incidents != 3 || ecc.DegradedGPUHours != 15 || ecc.Recovered != 1 || ecc.RecoveredUnattended != 0 {
		t.Fatalf("ecc-dbe row = %+v, want 3 incidents / 15 GPU-hours / 1 recovered / 0 unattended", ecc)
	}

	// Open means "capacity not returned", which includes the parked incident;
	// oldest first, because that is the one bleeding the most.
	if len(report.Open) != 2 || report.Open[0].ID != "parked" || report.Open[1].ID != "running" {
		t.Fatalf("open incidents = %+v, want [parked running]", report.Open)
	}
	if report.Open[0].DegradedGPUHours != 12 || report.Open[0].State != types.StateNeedsHuman {
		t.Fatalf("parked incident = %+v, want 12 GPU-hours in NEEDS_HUMAN", report.Open[0])
	}
}

func TestAggregateRecoveryClampsBackwardsAndFutureStamps(t *testing.T) {
	to := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	from := to.Add(-24 * time.Hour)

	// A resolved_at before opened_at (clock step, hand-edited row) must never
	// subtract capacity loss from the fleet total.
	backwards := incident("backwards", "ecc-dbe", "n1", "GPU-1", types.StateResolved, at(to, -2), at(to, -3))
	report := aggregateRecovery([]*types.Incident{backwards}, nil, allRemediated([]*types.Incident{backwards}), from, to, 0)
	if report.Incidents != 0 || report.DegradedGPUHours != 0 {
		t.Fatalf("backwards incident produced %+v, want an empty report", report)
	}

	// An incident opened after the window end contributes nothing rather than
	// a negative overlap.
	future := incident("future", "ecc-dbe", "n1", "GPU-1", types.StateExecuting, at(to, 1), at(to, 1))
	report = aggregateRecovery([]*types.Incident{future}, nil, allRemediated([]*types.Incident{future}), from, to, 0)
	if report.Incidents != 0 {
		t.Fatalf("future incident produced %+v, want an empty report", report)
	}
}

// TestDryRunFleetGetsSimulatedNumbers is the pilot's whole first month. The
// checklist tells operators to stay in dry-run until they have watched the
// system decide, and for that entire period every real number is zero by
// construction — so the question that decides whether to enable enforcement
// had a blank table for an answer.
func TestDryRunFleetGetsSimulatedNumbers(t *testing.T) {
	now := time.Now()
	from, to := now.Add(-24*time.Hour), now
	opened := now.Add(-3 * time.Hour)
	resolved := now.Add(-2 * time.Hour)

	inc := func(id string, dryRun bool, epoch int) *types.Incident {
		r := resolved
		return &types.Incident{
			ID: id, Target: types.Target{Node: "n1", GPUUUID: "GPU-" + id},
			Class: types.ClassECCDBE, State: types.StateResolved, DryRun: dryRun,
			ApprovalEpoch: epoch,
			OpenedAt:      opened, UpdatedAt: r, StateChangedAt: r, ResolvedAt: &r,
		}
	}
	incidents := []*types.Incident{
		inc("a", true, 0), // dry-run, unattended
		inc("b", true, 1), // dry-run, needed an approval
	}
	report := aggregateRecovery(incidents, map[string]int{"n1": 1}, allRemediated(incidents), from, to, 0)

	// The headline stays honest: nothing was executed, so nothing recovered.
	if report.Incidents != 0 || report.RecoveredGPUHours != 0 {
		t.Fatalf("headline = %d incidents / %.2f recovered GPU-hours, want zero: "+
			"dry-run executed nothing", report.Incidents, report.RecoveredGPUHours)
	}
	if report.DryRunExcluded != 2 {
		t.Fatalf("DryRunExcluded = %d, want 2", report.DryRunExcluded)
	}

	sim := report.Simulated
	if sim == nil {
		t.Fatal("a dry-run fleet got no simulated numbers; the pilot's whole evaluation " +
			"period reports a blank table")
		return
	}
	if sim.Incidents != 2 || sim.WouldRecover != 2 {
		t.Fatalf("simulated = %+v, want 2 incidents both reaching RESOLVED", sim)
	}
	if sim.WouldRecoverUnattended != 1 {
		t.Fatalf("WouldRecoverUnattended = %d, want 1 (the other minted an approval round)",
			sim.WouldRecoverUnattended)
	}
	// One hour degraded per incident, one GPU each.
	if sim.DegradedGPUHours < 1.9 || sim.DegradedGPUHours > 2.1 {
		t.Fatalf("simulated DegradedGPUHours = %.2f, want ~2", sim.DegradedGPUHours)
	}
}

// A fleet with no dry-run incidents must not grow a simulated section: an
// empty one would invite the reader to look for meaning in zeros.
func TestRealFleetHasNoSimulatedSection(t *testing.T) {
	now := time.Now()
	r := now.Add(-1 * time.Hour)
	report := aggregateRecovery([]*types.Incident{{
		ID: "real", Target: types.Target{Node: "n1", GPUUUID: "GPU-1"},
		Class: types.ClassECCDBE, State: types.StateResolved,
		OpenedAt: now.Add(-2 * time.Hour), UpdatedAt: r, StateChangedAt: r, ResolvedAt: &r,
	}}, map[string]int{"n1": 1}, map[string]bool{"real": true}, now.Add(-24*time.Hour), now, 0)

	if report.Simulated != nil {
		t.Fatalf("a fleet with no dry-run incidents got a simulated section: %+v", report.Simulated)
	}
	if report.Recovered != 1 {
		t.Fatalf("Recovered = %d, want 1", report.Recovered)
	}
}

// TestAnIncidentNothingActedOnIsNotRecoveredCapacity is the defect this
// bucket exists for, in its exact shipped shape.
//
// A problem class with no GPURemediationPolicy bound to it opens an incident,
// observes, and quiet-resolves — no playbook, no step, no node touched. That
// incident reached RESOLVED, so it was counted as recovered; it never minted
// an approval round either, because nothing ever asked anybody, so it was also
// counted as recovered WITHOUT A HUMAN. An installation that had bound one
// class out of twenty therefore reported near-total unattended recovery, and
// an operator takes that number to whoever pays for the fleet.
func TestAnIncidentNothingActedOnIsNotRecoveredCapacity(t *testing.T) {
	to := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	from := to.Add(-24 * time.Hour)

	repaired := incident("repaired", "ecc-dbe", "n1", "GPU-1", types.StateResolved, at(to, -6), at(to, -4))
	unbound := incident("unbound", "thermal", "n1", "GPU-2", types.StateResolved, at(to, -6), at(to, -4))

	report := aggregateRecovery([]*types.Incident{repaired, unbound},
		map[string]int{"n1": 8},
		// Only the first has an EXECUTING row in its audit trail.
		map[string]bool{"repaired": true},
		from, to, 0)

	if report.Recovered != 1 || report.RecoveredUnattended != 1 {
		t.Fatalf("recovered/unattended = %d/%d, want 1/1: an incident with no policy bound to "+
			"its class was counted as capacity this product returned",
			report.Recovered, report.RecoveredUnattended)
	}
	if report.ObservedOnly != 1 {
		t.Fatalf("ObservedOnly = %d, want 1", report.ObservedOnly)
	}
	// Both incidents degraded one GPU for two hours. The hours are real for
	// both; only one of them came back.
	if report.DegradedGPUHours != 4 || report.RecoveredGPUHours != 2 || report.ObservedOnlyGPUHours != 2 {
		t.Fatalf("degraded/recovered/observed-only = %v/%v/%v GPU-hours, want 4/2/2",
			report.DegradedGPUHours, report.RecoveredGPUHours, report.ObservedOnlyGPUHours)
	}
	// And it contributes no repair time: nothing was repaired.
	if report.MTTR.Samples != 1 {
		t.Fatalf("MTTR samples = %d, want 1: an observed-only close is not a recovery time",
			report.MTTR.Samples)
	}

	byClass := map[types.ProblemClass]types.RecoveryClassReport{}
	for _, row := range report.Classes {
		byClass[row.Class] = row
	}
	if row := byClass["thermal"]; row.Recovered != 0 || row.ObservedOnly != 1 {
		t.Fatalf("thermal row = %+v, want 0 recovered / 1 observed-only: the per-class column "+
			"is where an operator reads which classes have no ladder bound", row)
	}
}

// TestObserveOnlyLadderIsNotAWheelOfRecovery covers the subtler half. An
// observe-first class that crosses its threshold DOES execute — one
// notify.observe step — and then resolves. A step ran, so a naive "did
// anything execute" test would call it recovered capacity, which is a claim
// about a GPU made by a step whose entire effect was to write a line.
func TestObserveOnlyLadderIsNotAWheelOfRecovery(t *testing.T) {
	if liveRemediation([]string{auditExecutingResult("notify.observe")}) {
		t.Fatal("a ladder whose only executed step was a notification counted as a repair")
	}
	if liveRemediation([]string{auditExecutingResult("notify.ticket")}) {
		t.Fatal("opening a ticket is how a playbook asks a human to act; it is not the act")
	}
	// config/samples ships exactly this ladder — Observe then VerifyGPUHealth —
	// and it is the shape that slips past a naive "did any step run" test.
	// Reading health back is not repairing anything.
	if liveRemediation([]string{
		auditExecutingResult("notify.observe"),
		auditExecutingResult("verify.gpu_health"),
	}) {
		t.Fatal("a ladder that observed and then checked health returned no capacity to service")
	}
	if !liveRemediation([]string{
		auditExecutingResult("notify.observe"),
		auditExecutingResult("platform.cordon"),
	}) {
		t.Fatal("a ladder that notified and then cordoned did act on the fleet")
	}
	if liveRemediation(nil) {
		t.Fatal("an incident with no EXECUTING audit row at all had no step to run")
	}
	// A row an older controller wrote carries no recognisable action. Calling
	// that observation would rewrite an existing installation's whole history
	// into "nothing was ever done", which is the louder lie of the two.
	if !liveRemediation([]string{"reset complete"}) {
		t.Fatal("an unrecognised EXECUTING row must be read as 'a step ran, we cannot say which'")
	}
}

// The simulated section carries the same split. A dry-run pilot whose policy
// set covers two classes out of twenty must not read "would recover: all of
// them" — that projection is the argument for turning enforcement on.
func TestSimulatedRecoverySeparatesTheClassesWithNoLadder(t *testing.T) {
	now := time.Now()
	from, to := now.Add(-24*time.Hour), now
	opened, resolved := now.Add(-3*time.Hour), now.Add(-2*time.Hour)

	inc := func(id string, class types.ProblemClass) *types.Incident {
		r := resolved
		return &types.Incident{
			ID: id, Target: types.Target{Node: "n1", GPUUUID: "GPU-" + id},
			Class: class, State: types.StateResolved, DryRun: true,
			OpenedAt: opened, UpdatedAt: r, StateChangedAt: r, ResolvedAt: &r,
		}
	}
	report := aggregateRecovery(
		[]*types.Incident{inc("bound", types.ClassECCDBE), inc("unbound", types.ClassPower)},
		map[string]int{"n1": 1},
		map[string]bool{"bound": true},
		from, to, 0)

	sim := report.Simulated
	if sim == nil {
		t.Fatal("a dry-run fleet got no simulated numbers")
		return
	}
	if sim.WouldRecover != 1 || sim.ObservedOnly != 1 {
		t.Fatalf("simulated would-recover/observed-only = %d/%d, want 1/1: the class with no "+
			"policy bound was projected as a recovery enforcement would have delivered",
			sim.WouldRecover, sim.ObservedOnly)
	}
}

// TestSimulatedStepsAreNotRemediation covers the ladder that executed nothing
// because the operator switched a running installation to DryRun mid-flight.
//
// Execution follows the LIVE gate; the incident's own dry-run flag is stamped
// once, when it opens. So such an incident carries DryRun=false, simulates
// every step, resolves — and every accounting read keyed on that flag folds it
// into the REAL report. A fleet whose faults simply stopped recurring would be
// told it got its GPU-hours back from ladders that touched nothing, which is
// the number the observed-only bucket exists to protect.
func TestSimulatedStepsAreNotRemediation(t *testing.T) {
	cases := []struct {
		name    string
		results []string
		want    bool
		why     string
	}{
		{
			name:    "a real cordon is remediation",
			results: []string{auditStepResult("platform.cordon", false)},
			want:    true,
		},
		{
			name:    "the same cordon simulated is not",
			results: []string{auditStepResult("platform.cordon", true)},
			want:    false,
			why:     "the step entered EXECUTING and then did nothing at all",
		},
		{
			name: "a ladder that simulated every rung is not",
			results: []string{
				auditStepResult("platform.cordon", true),
				auditStepResult("platform.drain", true),
				auditStepResult("agent.reboot", true),
			},
			want: false,
			why:  "three rungs, no disruption, and the incident still reached RESOLVED",
		},
		{
			name: "one real rung among simulated ones counts",
			results: []string{
				auditStepResult("platform.cordon", true),
				auditStepResult("platform.drain", false),
			},
			want: true,
			why:  "the drain really moved workloads, whatever happened around it",
		},
		{
			name:    "notify-only is still not remediation",
			results: []string{auditStepResult("notify.observe", false)},
			want:    false,
		},
		{
			name:    "an explicit real outcome is remediation",
			results: []string{auditStepOutcomeResult("platform.cordon", false, true)},
			want:    true,
		},
		{
			name:    "an explicit simulated outcome is not remediation",
			results: []string{auditStepOutcomeResult("platform.cordon", true, true)},
			want:    false,
		},
		{
			name:    "an unknown outcome is not remediation",
			results: []string{auditStepOutcomeResult("platform.cordon", false, false)},
			want:    false,
		},
		{
			name:    "a step that did not start is not remediation",
			results: []string{auditStepNotStartedResult("platform.cordon")},
			want:    false,
		},
		{
			name: "a legacy action remains evidence beside a new simulated outcome",
			results: []string{
				auditStepResult("platform.cordon", false),
				auditStepOutcomeResult("platform.drain", true, true),
			},
			want: true,
			why:  "the incident crossed an upgrade after the cordon really ran",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := liveRemediation(tc.results); got != tc.want {
				t.Fatalf("remediationExecuted = %v, want %v — %s", got, tc.want, tc.why)
			}
		})
	}
}

// TestAPCIOnlyIncidentIsChargedOneDevice covers a capacity number that goes in
// front of whoever pays for the fleet.
//
// Both counters asked Target.IsGPU() — "do we know the UUID" — where the real
// question is "is this about one card or the whole machine". A card knocked off
// the bus has no UUID, so a PCI-only incident was charged the node's ENTIRE
// inventory. That was merely an overstatement while such faults collapsed into
// one incident per node. Once each device got its own incident, an 8-GPU node
// losing its PCIe switch produced eight incidents each charging eight GPUs:
// 64 GPU-seconds per second on a node that has eight.
//
// A node-scoped incident — no UUID and no address — must still charge the whole
// node, which is the case this rule exists for.
func TestAPCIOnlyIncidentIsChargedOneDevice(t *testing.T) {
	perNode := map[string]int{"n1": 8}

	pciOnly := &types.Incident{Target: types.Target{Node: "n1", PCIAddr: "0000:3b:00"}}
	if got, assumed := affectedGPUCount(pciOnly, perNode); got != 1 || assumed {
		t.Errorf("a PCI-only incident was charged %d GPUs (assumed=%v), want 1: it names one "+
			"card, and with one incident per device this multiplies the fleet's degraded-"+
			"capacity bill by the number of cards on the node", got, assumed)
	}

	attributed := &types.Incident{Target: types.Target{Node: "n1", GPUUUID: "GPU-a"}}
	if got, _ := affectedGPUCount(attributed, perNode); got != 1 {
		t.Errorf("an attributed incident was charged %d GPUs, want 1", got)
	}

	nodeScoped := &types.Incident{Target: types.Target{Node: "n1"}}
	if got, assumed := affectedGPUCount(nodeScoped, perNode); got != 8 || assumed {
		t.Errorf("a node-scoped incident was charged %d GPUs (assumed=%v), want the node's 8: "+
			"understating this hides how much capacity remediation brought back", got, assumed)
	}

	unknownInventory := &types.Incident{Target: types.Target{Node: "n-unknown"}}
	if got, assumed := affectedGPUCount(unknownInventory, perNode); got != 1 || !assumed {
		t.Errorf("unknown inventory charged %d (assumed=%v), want 1 and flagged", got, assumed)
	}
}

func TestSupersededReportNeverCountsRecovery(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	inc := incident("changed", types.ClassECCDBE, "node", "gpu", types.StateSuperseded, start, start.Add(time.Hour))
	r := aggregateRecovery([]*types.Incident{inc}, nil, map[string]bool{"changed": true}, start, start.Add(2*time.Hour), 0)
	if r.Superseded != 1 || r.SupersededGPUHours != 1 || r.Recovered != 0 || r.ObservedOnly != 0 || r.MTTR.Samples != 0 || len(r.Open) != 0 {
		t.Fatalf("changed target counted incorrectly: %+v", r)
	}
	if len(r.Classes) != 1 || r.Classes[0].Superseded != 1 || r.Classes[0].SupersededGPUHours != 1 {
		t.Fatalf("class accounting: %+v", r.Classes)
	}
}

func liveRemediation(results []string) bool { return remediationOutcome(results, false) }

func TestSavingsEstimateUsesManualBaseline(t *testing.T) {
	from := time.Unix(1000, 0)
	to := from.Add(24 * time.Hour)
	for _, tc := range []struct {
		duration time.Duration
		want     float64
	}{{time.Hour, 6}, {2 * time.Hour, 4}, {5 * time.Hour, 0}} {
		live := incident("live", types.ClassECCDBE, "node", "", types.StateResolved, from, from.Add(tc.duration))
		dry := *live
		dry.ID, dry.DryRun = "dry", true
		incidents := []*types.Incident{live, &dry}
		run := func(baseline time.Duration) *types.RecoveryReport {
			return aggregateRecovery(incidents, map[string]int{"node": 2}, allRemediated(incidents), from, to, baseline)
		}
		r := run(4 * time.Hour)
		if r.DegradedGPUHours != 2*tc.duration.Hours() || r.SavingsEstimate.GPUHoursSaved != tc.want || r.Simulated.WouldHaveSaved.GPUHoursSaved != tc.want || r.SavingsEstimate.ManualBaselineSeconds != 14400 {
			t.Fatalf("duration %s: %+v, simulated %+v", tc.duration, r.SavingsEstimate, r.Simulated.WouldHaveSaved)
		}
		r = run(0)
		if r.SavingsEstimate != nil || r.Simulated.WouldHaveSaved != nil {
			t.Fatal("estimate without baseline")
		}
	}
}

func TestDryRunAuditFeedsOnlySimulation(t *testing.T) {
	results := []string{auditStepOutcomeResult("platform.drain", true, true)}
	if !remediationOutcome(results, true) || remediationOutcome(results, false) {
		t.Fatal("simulated drain must contribute only to simulated recoveries")
	}
}

func TestReportIncidentDetailsSeparateOutcomes(t *testing.T) {
	from := time.Unix(1000, 0)
	end := from.Add(time.Hour)
	live := incident("live", types.ClassECCDBE, "node", "gpu", types.StateResolved, from, end)
	live.Vendor = "nvidia"
	dry := *live
	dry.ID, dry.DryRun = "dry", true
	observed := *live
	observed.ID = "observed"
	report := aggregateRecovery([]*types.Incident{live, &dry, &observed}, nil, map[string]bool{"live": true, "dry": true}, from, end, 0)
	if len(report.IncidentDetails) != 2 || len(report.Simulated.IncidentDetails) != 1 {
		t.Fatal("unexpected incident counts")
	}
	row := report.IncidentDetails[0]
	if row.ID != "live" || row.Node != "node" || row.Vendor != "nvidia" || row.DegradedGPUHours != 1 || row.RecoverySeconds == nil || *row.RecoverySeconds != 3600 {
		t.Fatal(row)
	}
	if report.IncidentDetails[1].RecoverySeconds != nil || report.Simulated.IncidentDetails[0].ID != "dry" {
		t.Fatal("incorrect outcome attribution")
	}
}

func TestRecoveredHoursSeparateRecurrenceFromOverlap(t *testing.T) {
	from := time.Unix(0, 0)
	rows := []*types.Incident{
		incident("first", "ecc-dbe", "node", "GPU-1", types.StateResolved, from, at(from, 2)),
		incident("second-class", "thermal", "node", "GPU-1", types.StateResolved, at(from, 1), at(from, 3)),
		incident("recurrence", "ecc-dbe", "node", "GPU-1", types.StateResolved, at(from, 5), at(from, 6)),
	}
	got := aggregateRecovery(rows, nil, allRemediated(rows), from, at(from, 7), 0)
	if got.RecoveredGPUHours != 4 || got.Recovered != 3 {
		t.Fatalf("got %v GPU-hours across %d recovered incidents, want 4 across 3", got.RecoveredGPUHours, got.Recovered)
	}
}

func TestSavingsEstimateDeduplicatesIntervals(t *testing.T) {
	from := time.Unix(1000, 0)
	for _, tc := range []struct {
		name, secondDevice string
		want               float64
	}{
		{"same device across classes", "GPU-1", 3},
		{"node and device", "", 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := incident("first", types.ClassECCDBE, "node", "GPU-1", types.StateResolved, from, at(from, 1))
			second := incident("second", "thermal", "node", tc.secondDevice, types.StateResolved, from, at(from, 1))
			dryFirst, drySecond := *first, *second
			dryFirst.ID, dryFirst.DryRun = "dry-first", true
			drySecond.ID, drySecond.DryRun = "dry-second", true
			rows := []*types.Incident{first, second, &dryFirst, &drySecond}
			report := aggregateRecovery(rows, map[string]int{"node": 2}, allRemediated(rows), from, at(from, 8), 4*time.Hour)
			if report.SavingsEstimate.GPUHoursSaved != tc.want || report.Simulated.WouldHaveSaved.GPUHoursSaved != tc.want {
				t.Fatalf("live %v, simulated %v, want %v each", report.SavingsEstimate.GPUHoursSaved, report.Simulated.WouldHaveSaved.GPUHoursSaved, tc.want)
			}
		})
	}
}

func TestReportCapsIncidentDetailsPerMode(t *testing.T) {
	from := time.Unix(1000, 0)
	var rows []*types.Incident
	for i := 1; i <= 201; i++ {
		id := fmt.Sprintf("device-%03d", i)
		live := incident(id, types.ClassECCDBE, "node", id, types.StateResolved, from, at(from, float64(i)))
		dry := *live
		dry.ID, dry.DryRun = "dry-"+id, true
		rows = append(rows, live, &dry)
	}
	r := aggregateRecovery(rows, nil, allRemediated(rows), from, at(from, 202), 0)
	if !r.IncidentDetailsTruncated || !r.Simulated.IncidentDetailsTruncated || r.Incidents != 201 || r.Simulated.Incidents != 201 {
		t.Fatal("expected 201 incidents and truncated details in each mode")
	}
	for _, details := range [][]types.RecoveryIncident{r.IncidentDetails, r.Simulated.IncidentDetails} {
		if len(details) != 200 || details[0].DegradedGPUHours != 201 || details[199].DegradedGPUHours != 2 {
			t.Fatal("expected the top 200 incidents by degraded GPU-hours")
		}
	}
}

func TestReportCheckpointAgeAtDrain(t *testing.T) {
	ctx := t.Context()
	c, st, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
	id := "job-report"
	opened := time.Now().UTC().Add(-time.Minute)
	inc := &types.Incident{ID: id, State: types.StateEvaluating, Class: types.ClassFellOffBus, Target: types.Target{Node: "n1"}, OpenedAt: opened, UpdatedAt: opened}
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	workers := []types.TrainingWorker{{Namespace: "ml", Owners: []types.TrainingOwner{{UID: "job"}}}}
	if err := st.SaveTrainingWorkers(ctx, id, workers); err != nil {
		t.Fatal(err)
	}
	drain := time.Now().UTC().Add(-time.Second)
	for i, ts := range []time.Time{drain.Add(-30 * time.Second), drain.Add(time.Second)} {
		r := checkpoint.TrainingReport{Kind: "checkpoint", CheckpointID: fmt.Sprintf("epoch%d", i)}
		if err := st.SaveTrainingReport(ctx, id, "job", "pod", r, ts); err != nil {
			t.Fatal(err)
		}
	}
	const wire = "platform.drain"
	start := types.AuditEntry{IncidentID: id, Time: drain.Add(-time.Second), FromState: types.StateEvaluating, ToState: types.StateExecuting, Actor: "policy:test", Action: "drain", Result: auditStepStartResult(wire)}
	outcome := types.AuditEntry{IncidentID: id, Time: drain.Add(-time.Millisecond), FromState: types.StateExecuting, ToState: types.StateExecuting, Actor: "system", Action: "drain"}
	appendRow := func(e types.AuditEntry) {
		t.Helper()
		if err := st.AppendAudit(ctx, &e); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want bool) {
		t.Helper()
		report, err := c.RecoveryReport(ctx, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if len(report.IncidentDetails) != 1 || len(report.IncidentDetails[0].Jobs) != 1 {
			t.Fatalf("missing job: %+v", report.IncidentDetails)
		}
		job := report.IncidentDetails[0].Jobs[0]
		age := job.CheckpointAgeAtDrainSeconds
		if (age != nil) != want || age != nil && *age != 30 || job.InfrastructureReadySeconds != nil || job.ProgressConfirmedSeconds != nil {
			t.Errorf("want checkpoint age present = %t, got timings %+v", want, job)
		}
	}
	appendRow(start)
	check(false)
	outcome.Result = auditStepOutcomeResult(wire, true, true)
	outcome.DryRun = true
	appendRow(outcome)
	check(false)
	start.Time = drain
	appendRow(start)
	outcome.Time = drain.Add(3 * time.Millisecond)
	outcome.Result = auditStepOutcomeResult(wire, false, true)
	outcome.DryRun = false
	appendRow(outcome)
	check(true)
}

func TestLastLiveDrainStart(t *testing.T) {
	const wire = "platform.drain"
	start := &types.AuditEntry{Action: "a", Time: time.Unix(100, 0), FromState: types.StateEvaluating, ToState: types.StateExecuting, Result: auditStepStartResult(wire)}
	older := *start
	older.Time = older.Time.Add(-time.Minute)
	older.Result = auditExecutingResult(wire)
	dry := older
	dry.DryRun = true
	done := &types.AuditEntry{Action: "a", FromState: types.StateExecuting, ToState: types.StateExecuting, Result: auditStepOutcomeResult(wire, false, true)}
	other := *done
	other.Action = "b"
	unknown := *done
	unknown.Result = auditStepOutcomeResult(wire, false, false)
	sim := *done
	sim.Result = auditStepOutcomeResult(wire, true, true)
	reopened := &types.AuditEntry{FromState: types.StateResolved, ToState: types.StateOpen}
	left := &types.AuditEntry{FromState: types.StateExecuting, ToState: types.StateEvaluating}
	for _, tc := range []struct {
		name string
		rows []*types.AuditEntry
		want time.Time
	}{
		{"legacy", []*types.AuditEntry{&older}, older.Time},
		{"legacy dry", []*types.AuditEntry{&dry}, time.Time{}},
		{"legacy with outcome", []*types.AuditEntry{&older, &sim}, time.Time{}},
		{"last live", []*types.AuditEntry{&older, left, start, done}, start.Time},
		{"later rehearsal", []*types.AuditEntry{&older, left, start, &sim}, older.Time},
		{"unknown", []*types.AuditEntry{start, &unknown}, time.Time{}},
		{"different step", []*types.AuditEntry{start, &other}, time.Time{}},
		{"after exit", []*types.AuditEntry{start, left, done}, time.Time{}},
		{"reopened", []*types.AuditEntry{start, done, reopened}, time.Time{}},
	} {
		if got := lastLiveDrainStart(tc.rows); !got.Equal(tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestRecoveryReportCountsGPUsOfDeletedAgentNode(t *testing.T) {
	c, st := newIngestTestController(t)
	ctx := t.Context()
	now := time.Now().UTC()
	node := &types.Node{Name: "retired", UID: "first", AgentLastSeen: now, GPUs: []types.GPUInfo{{UUID: "a"}, {UUID: "b"}}}
	if err := st.UpsertAgentRegistration(ctx, node); err != nil {
		t.Fatal(err)
	}
	inc := incident("historical", types.ClassFellOffBus, node.Name, "", types.StateResolved, now.Add(-2*time.Hour), now.Add(-time.Hour))
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkAgentNodeDeleted(ctx, node.Name, node.UID, now); err != nil {
		t.Fatal(err)
	}
	report, err := c.RecoveryReport(ctx, 3*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if report.DegradedGPUHours != 2 || report.AssumedSingleGPU != 0 {
		t.Fatalf("degraded GPU-hours %v, assumed-single-GPU incidents %d", report.DegradedGPUHours, report.AssumedSingleGPU)
	}
}

// A dry run has a separate projection. A skipped verification can qualify
// for that projection but must never add to live recoveries.
func TestReportAfterUncheckedResolution(t *testing.T) {
	onStores(t, func(t *testing.T, st switchedStore) {
		ctx := t.Context()
		c := historyController(t, st, st, nil)
		now := time.Now().UTC().Truncate(time.Second)
		live := incident("live", types.ClassDriverHang, "n1", "gpu1", types.StateResolved, at(now, -2), at(now, -1))
		dry := incident("dry", types.ClassDriverHang, "n2", "gpu2", types.StateResolved, at(now, -2), at(now, -1))
		dry.DryRun = true
		// An incident opened live can have only simulated steps after
		// a mode switch. It belongs in the live observed-only count.
		switched := incident("switched", types.ClassDriverHang, "n3", "gpu3", types.StateResolved, at(now, -2), at(now, -1))
		incidents := []*types.Incident{live, dry, switched}
		for _, inc := range incidents {
			if err := st.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			if err := st.AppendAudit(ctx, &types.AuditEntry{
				IncidentID: inc.ID, Time: at(now, -1.5), Actor: "system", Action: "cordon",
				FromState: types.StateExecuting, ToState: types.StateExecuting, DryRun: inc != live,
				Result: auditStepOutcomeResult("platform.cordon", inc != live, true),
			}); err != nil {
				t.Fatal(err)
			}
		}
		counter := metrics.IncidentsRecovered.WithLabelValues(string(live.Class), "true")
		for _, tc := range []struct {
			actor, action        string
			from                 types.IncidentState
			recovered, projected int
		}{
			{"system", "resolve-unchecked", types.StateVerifying, 0, 1},
			{"system", "resolve", types.StateVerifying, 1, 1},
			{"operator", "resolve-unchecked", types.StateVerifying, 0, 0},
			{"system", "resolve-unchecked", types.StateEvaluating, 0, 0},
			{"system", "resolve-unchecked", types.StateVerifying, 0, 1},
			{"operator", "resolve", types.StateVerifying, 0, 0},
		} {
			before := testutil.ToFloat64(counter)
			for _, inc := range incidents {
				if err := st.AppendAudit(ctx, &types.AuditEntry{
					IncidentID: inc.ID, Time: *inc.ResolvedAt, Actor: tc.actor, Action: tc.action,
					FromState: tc.from, ToState: types.StateResolved, DryRun: inc.DryRun,
				}); err != nil {
					t.Fatal(err)
				}
				c.recordRecoveryOutcome(ctx, inc, types.StateResolved)
			}
			if got := testutil.ToFloat64(counter) - before; got != float64(tc.recovered) {
				t.Errorf("%+v: counter advanced by %v", tc, got)
			}
			r, err := c.RecoveryReport(ctx, 3*time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			if r.Incidents != 2 || r.Recovered != tc.recovered || r.ObservedOnly != 2-tc.recovered || r.MTTR.Samples != tc.recovered {
				t.Errorf("%+v: live recovered %d, other %d", tc, r.Recovered, r.ObservedOnly)
			}
			s := r.Simulated
			if s == nil || s.Incidents != 1 || s.WouldRecover != tc.projected || s.ObservedOnly != 1-tc.projected ||
				s.WouldRecoverUnattended != tc.projected || s.WouldRecoverGPUHours != float64(tc.projected) || s.MTTR.Samples != tc.projected {
				t.Errorf("%+v: simulated %+v", tc, s)
			}
		}
	})
}
