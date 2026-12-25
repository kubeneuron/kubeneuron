// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"slices"
	"strings"

	"github.com/kubeneuron/kubeneuron/internal/checkpoint"
	"github.com/kubeneuron/kubeneuron/internal/inventory"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A request promises its workload time until a deadline. Coordination can be
// switched off, and the controller restarted, before that time is up. The
// request then stays on the workload (checkpointRequestStands), and a step that
// starts under the new configuration waits for it here, as the step that wrote
// it would have done.

// checkpointLookFailed is the audit text of a step that could not look for the
// requests from before the switch-off.
const checkpointLookFailed = "checkpoint: coordination is switched off, and looking for the requests made before that failed; proceeding without them"

// resumeCheckpoint is the pre-phase of a step while coordination is off. It
// waits for the requests that still stand on the workloads the step disrupts,
// and for those of the group peers this incident asked, each until the deadline
// it already carries. It writes nothing to a workload.
func (c *Controller) resumeCheckpoint(ctx context.Context, inc *types.Incident, step *playbook.Step, op string, evictSet []platform.Workload, summary *checkpointSummary) {
	checkpointer, ok := c.platform.(platform.WorkloadCheckpointer)
	budget := checkpointBudget(ctx, step)
	if !ok || budget <= 0 {
		return
	}
	if pol, ok := c.automaticPolicyFor(ctx, inc); ok && pol.Automatic.CheckpointWait > 0 {
		budget = min(budget, pol.Automatic.CheckpointWait)
	}
	requestedAt := c.checkpointNowFunc()()
	coordCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	if !c.checkpointRequestsMayStand(coordCtx, inc) {
		return
	}
	w := checkpointWait{
		checkpointer: checkpointer, policy: checkpoint.Policy{Enabled: true},
		requestedAt: requestedAt, budgetEnd: requestedAt.Add(budget),
		nextAction: checkpointNextAction(op), resumed: true,
	}
	var err error
	if w.tracked, err = c.standingCheckpoints(coordCtx, inc, step, op, evictSet, w); err != nil {
		c.log.Warn("checkpoint: looking for the requests made before coordination was switched off failed; proceeding without them",
			"incident", inc.ID, "node", inc.Target.Node, "err", stepLogError(err))
		c.auditCheckpoint(coordCtx, inc, step, checkpointLookFailed)
		return
	}
	// The adapter reads a workload only in a namespace the policy lists, and
	// the policy that listed them is gone.
	for _, tr := range w.tracked {
		w.policy.Namespaces = append(w.policy.Namespaces, tr.workload.Namespace)
	}
	c.awaitCheckpoints(ctx, coordCtx, inc, step, w, summary)
}

// checkpointRequestsMayStand says whether a request from before the switch-off
// can still be there, so that no workload is read in an installation that never
// used the feature. This process may know of a request, the audit of the
// incident may, and the operator asks for the clean-up while any can be left. An
// earlier look that failed shows nothing: what called for it is checked again.
func (c *Controller) checkpointRequestsMayStand(ctx context.Context, inc *types.Incident) bool {
	for s := range c.checkpointStamps.snapshot() {
		if s.Round == 0 {
			return true
		}
	}
	trail, err := c.store.AuditTrail(ctx, inc.ID)
	if err != nil {
		return true
	}
	for _, e := range trail {
		if auditRow(e).StepRecord() && strings.HasPrefix(e.Result, "checkpoint: ") && e.Result != checkpointLookFailed {
			return true
		}
	}
	if c.firstAlert.maps == nil {
		return false
	}
	cm, err := c.firstAlert.summary(ctx)
	if err != nil {
		return true
	}
	switchOff := cm.Annotations[inventory.CheckpointCleanupRequested]
	return switchOff != "" && cm.Data[inventory.CheckpointCleanupDone] != switchOff
}

// standingCheckpoints reads the requests that resumeCheckpoint waits for.
func (c *Controller) standingCheckpoints(ctx context.Context, inc *types.Incident, step *playbook.Step, op string, evictSet []platform.Workload, w checkpointWait) ([]*checkpointTracked, error) {
	// Under the lock no pass can remove what this reads. Afterwards the request
	// of an open incident stays, and another incident's is awaited.
	r := &c.checkpointStamps
	r.stamping.RLock()
	defer r.stamping.RUnlock()

	stamped, err := w.checkpointer.ListCheckpointStamps(ctx)
	if err != nil {
		return nil, err
	}
	var open []platform.ListedStamp
	var stamps []platform.StampedWorkload
	for _, s := range stamped {
		if (stampNote{deadline: s.Request.DeadlineAt}).open(w.requestedAt) {
			open, stamps = append(open, s), append(stamps, s.StampedWorkload)
		}
	}
	if len(open) == 0 {
		return nil, nil
	}
	incidents, err := c.checkpointIncidents(ctx, stamps)
	if err != nil {
		return nil, err
	}
	disrupted := map[string]bool{}
	if op == "evict_gpu_workload" {
		for _, d := range evictSet {
			disrupted[d.UID] = true
		}
	} else {
		workloads, err := c.platform.NodeWorkloads(ctx, inc.Target.Node)
		if err != nil {
			return nil, err
		}
		for _, d := range workloads {
			disrupted[d.UID] = d.DrainEligible(drainForce(step))
		}
	}

	var tracked []*checkpointTracked
	for _, s := range open {
		own := s.IncidentID == inc.ID
		peer := own && s.Node != inc.Target.Node
		if !peer && !disrupted[s.UID] {
			continue
		}
		if !own {
			// Where the device is gone no running job is left to wait for: by
			// default, coordination that is on asks nobody either.
			asker := incidents[s.IncidentID]
			if asker == nil || asker.DryRun || slices.Contains(checkpoint.DefaultSkipClasses(), inc.Class) {
				continue
			}
			stands, err := c.checkpointRequestStands(ctx, s.StampedWorkload, asker, stampNote{deadline: s.Request.DeadlineAt})
			if err != nil {
				return nil, err
			}
			if !stands {
				continue
			}
			r.await(ctx, s.StampedWorkload)
		}
		tracked = append(tracked, &checkpointTracked{
			workload:    platform.Workload{Namespace: s.Namespace, Name: s.Name, UID: s.UID, Node: s.Node},
			node:        s.Node,
			peer:        peer,
			incidentID:  s.IncidentID,
			foreign:     !own,
			requestedAt: checkpoint.RequestStart(s.Request.RequestedAt, w.requestedAt),
			deadline:    checkpointCapDeadline(s.Request.DeadlineAt, w.budgetEnd),
		})
	}
	return tracked, nil
}
