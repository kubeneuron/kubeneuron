// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"strings"

	"github.com/kubeneuron/kubeneuron/internal/auditrows"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// stepHistory covers every attempt of one incident. A legacy start is
// evidence for checking recovery, but is not an outcome to show as one.
type stepHistory struct {
	simulated, real, legacyReal, unmatched bool
}

// record takes a result selected by ExecutedStepResults or StepRecord.
func (h *stepHistory) record(result string) {
	mode := auditrows.StepRunMode(result)
	if !strings.HasPrefix(result, auditrows.StepOutcomePrefix) {
		h.legacyReal = h.legacyReal || mode.Real()
		return
	}
	h.real = h.real || mode.Real()
	h.simulated = h.simulated || mode == auditrows.RunSimulated
}

func (h stepHistory) mode() types.StepMode {
	switch {
	case h.real && h.simulated:
		return types.StepMixed
	case h.real:
		return types.StepLive
	case h.simulated:
		return types.StepDryRun
	default:
		return types.StepNotRecorded
	}
}

// A start can outlive the action it launched if the controller stops
// before saving its outcome. Later rehearsals cannot clear that uncertainty.
func (h stepHistory) needsCheck() bool {
	return h.real || h.legacyReal || h.unmatched
}

func recordedSteps(trail []*types.AuditEntry) stepHistory {
	var h stepHistory
	for i, e := range trail {
		row := auditRow(e)
		if row.StartsStep() {
			if wire, ok := strings.CutPrefix(e.Result, auditStepStartPrefix); ok {
				outcome := stepOutcomeAfterStart(trail[i:])
				if (outcome == nil && admittedLive(e)) || (outcome != nil && outcome.Result != auditStepNotStartedResult(wire) &&
					outcome.Result != auditStepOutcomeResult(wire, true, true) &&
					!auditRow(outcome).RunMode().Real()) {
					h.unmatched = true
				}
				continue
			}
		}
		if row.StepRecord() && (row.StartsStep() || strings.HasPrefix(e.Result, auditrows.StepOutcomePrefix)) {
			h.record(e.Result)
		}
	}
	return h
}

// setDisplayFields is shared by detail, list, operator replies and notices.
func (h stepHistory) setDisplayFields(inc *types.Incident, unchecked bool) {
	inc.StepMode = h.mode()
	inc.RecoveryNotChecked = inc.State == types.StateResolved && unchecked
}

// Read only the listed incidents, in the store's bounded batches. A failed
// read leaves the list available without claiming that its history was empty.
func (c *Controller) setStepModes(ctx context.Context, incidents []*types.Incident) {
	if len(incidents) == 0 {
		return
	}
	ids := make([]string, len(incidents))
	for i, inc := range incidents {
		ids[i] = inc.ID
	}
	results, unchecked, err := c.store.DisplayStepResults(ctx, ids)
	for _, inc := range incidents {
		if err != nil {
			inc.StepMode = types.StepUnreadable
			inc.RecoveryNotChecked = false
			continue
		}
		var h stepHistory
		for _, result := range results[inc.ID] {
			h.record(result)
		}
		h.setDisplayFields(inc, unchecked[inc.ID])
	}
}

// noticeIncident prepares an outgoing snapshot. Never change the opening
// flag used by the controller or persist the display fields on the incident.
func (c *Controller) noticeIncident(ctx context.Context, inc *types.Incident) *types.Incident {
	if inc == nil {
		return nil
	}
	out := inc.Clone()
	if c.store == nil || inc.ID == "" || inc.StepMode == types.StepUnreadable {
		out.StepMode = types.StepUnreadable
		out.RecoveryNotChecked = false
	} else {
		c.setStepModes(ctx, []*types.Incident{out})
	}
	switch out.StepMode {
	case types.StepNotRecorded:
		// With no outcome, preserve the opening flag.
	case types.StepUnreadable:
		out.StepMode = ""
		out.DryRun = false
	default:
		out.DryRun = out.StepMode == types.StepDryRun
	}
	return out
}

// admittedLive is the fallback for a start without its own outcome.
// An admission in DryRun cannot become live on a reload. In older
// records the flag meant the incident opened in DryRun, which also
// prevented live dispatch. A recorded outcome takes precedence.
func admittedLive(start *types.AuditEntry) bool {
	return !start.DryRun
}

// cloudStartMayHaveRun checks the start at the head of trail. An admitted
// live request stays possible until its own outcome rules it out.
// Each lookahead ends by the next start, so a whole trail takes one pass
// over starts and at most one more over the intervening rows.
func cloudStartMayHaveRun(trail []*types.AuditEntry, wire string) bool {
	start := trail[0]
	row := auditRow(start)
	if !row.StartsStep() || start.Result != auditStepStartResult(wire) && start.Result != auditExecutingResult(wire) {
		return false
	}
	outcome := stepOutcomeAfterStart(trail)
	if outcome == nil {
		return admittedLive(start)
	}
	return auditRow(outcome).RunMode() != auditrows.RunSimulated ||
		outcome.Result != auditStepOutcomeResult(wire, true, true)
}

func stepOutcomeAfterStart(trail []*types.AuditEntry) *types.AuditEntry {
	start := trail[0]
	for _, e := range trail[1:] {
		r := auditRow(e)
		if r.StartsStep() || r.LeavesStep() {
			break
		}
		if !r.StepRecord() || e.Action != start.Action || !strings.HasPrefix(e.Result, auditStepOutcomePrefix) {
			continue
		}
		if id := start.Params["action_id"]; id != "" && e.Params["action_id"] != "" && !namesAttempt(e, id) {
			return nil
		}
		return e
	}
	return nil
}

// A live or unknown outcome is sufficient even when the start is missing.
func cloudStepMayHaveRun(trail []*types.AuditEntry, wire string) bool {
	e := trail[0]
	row := auditRow(e)
	if row.StartsStep() {
		return cloudStartMayHaveRun(trail, wire)
	}
	return row.StepRecord() && row.RunMode().Real() &&
		(e.Result == auditStepOutcomeResult(wire, false, true) || e.Result == auditStepOutcomeResult(wire, false, false))
}
