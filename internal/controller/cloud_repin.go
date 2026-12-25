// SPDX-License-Identifier: Apache-2.0
package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// repinAfterRecycle commits the new pin and its evidence in one transaction.
// A crash before commit leaves the old pin intact; we never infer our action
// from a later boot change.
func (c *Controller) repinAfterRecycle(ctx context.Context, inc *types.Incident, result cloud.RecycleResult) error {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if err = ctx.Err(); err != nil {
			return err
		}
		err = c.repinAfterRecycleOnce(ctx, inc, result)
		if err == nil || errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrNotFound) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		if attempt < 2 {
			timer := time.NewTimer(time.Duration(attempt+1) * 100 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	return err
}

func (c *Controller) repinAfterRecycleOnce(ctx context.Context, inc *types.Incident, result cloud.RecycleResult) error {
	if inc.CloudIdentity == nil {
		return store.ErrConflict
	}
	if err := result.Validate(*inc.CloudIdentity); err != nil {
		return err
	}
	var saved *types.Incident
	err := c.store.WithTx(ctx, func(tx store.Tx) error {
		fresh, err := tx.GetIncident(ctx, inc.ID)
		if err != nil {
			return err
		}
		if fresh.State != inc.State || !fresh.StateChangedAt.Equal(inc.StateChangedAt) || fresh.CloudIdentity == nil || *fresh.CloudIdentity != result.Before {
			return store.ErrConflict
		}
		next := result.After
		fresh.CloudIdentity = &next
		fresh.UpdatedAt = result.CompletedAt
		fresh.StateChangedAt = result.CompletedAt
		if err := tx.UpdateIncident(ctx, fresh); err != nil {
			return err
		}
		if err := tx.AppendAudit(ctx, &types.AuditEntry{
			IncidentID: inc.ID, Time: result.CompletedAt, FromState: fresh.State, ToState: fresh.State,
			Actor: "system", Action: "cloud-pin-updated", Result: "pin updated after verified recycle; recovery remains unverified",
			// action_id names the step attempt that recycled, so that its
			// recovery does not recycle again (recycledByThisStep).
			Params: map[string]string{"previous_boot_id": result.Before.BootID, "boot_id": result.After.BootID, "instance_id": result.After.InstanceID, "action_id": actionID(inc)},
		}); err != nil {
			return err
		}
		saved = fresh
		return nil
	})
	if err == nil {
		*inc = *saved
	}
	return err
}

// cloudRequest names the audit rows a cloud step writes around its call:
// requested before the cloud is asked, and notAsked when the guard refused
// before it called the provider. A recovery that finds a request without its
// proof hands the step to a person; one closed as not asked takes the
// ladder's ordinary path.
type cloudRequest struct{ verb, requested, notAsked string }

var (
	recycleRequest = cloudRequest{"recycle", "cloud-recycle-requested", "cloud-recycle-not-asked"}
	replaceRequest = cloudRequest{"replace", "cloud-replace-requested", "cloud-replace-not-asked"}
)

// recordCloudRequest writes r's request for this step attempt. The cloud is
// not asked unless it returns nil.
func (c *Controller) recordCloudRequest(ctx context.Context, inc *types.Incident, r cloudRequest, pin cloud.NodeIdentity) error {
	return c.store.AppendAudit(ctx, &types.AuditEntry{
		IncidentID: inc.ID, Time: time.Now(), FromState: inc.State, ToState: inc.State,
		Actor: "system", Action: r.requested, Result: "asking the cloud to " + r.verb + " instance " + pin.InstanceID,
		Params: map[string]string{"action_id": actionID(inc), "instance_id": pin.InstanceID, "boot_id": pin.BootID},
	})
}

// closeRefusedRequest closes r's request when err says the cloud was not
// asked. If the row is not written, a recovery hands the step to a person,
// which is safe.
func (c *Controller) closeRefusedRequest(ctx context.Context, inc *types.Incident, r cloudRequest, pin cloud.NodeIdentity, err error) {
	if !errors.Is(err, platform.ErrCloudNotAsked) {
		return
	}
	if aerr := c.store.AppendAudit(ctx, &types.AuditEntry{
		IncidentID: inc.ID, Time: time.Now(), FromState: inc.State, ToState: inc.State,
		Actor: "system", Action: r.notAsked, Result: "the " + r.verb + " of instance " + pin.InstanceID + " was refused before the cloud was asked",
		Params: map[string]string{"action_id": actionID(inc), "instance_id": pin.InstanceID},
	}); aerr != nil {
		c.log.Warn("recording a request refused before the cloud was asked failed", "incident", inc.ID, "action", r.verb, "err", stepLogError(aerr))
	}
}

// openRequest returns the index in trail of r's request of the step attempt
// id that no not-asked row closed, or -1.
func openRequest(trail []*types.AuditEntry, r cloudRequest, id string) int {
	open := -1
	for i, e := range trail {
		if e.Params["action_id"] != id {
			continue
		}
		row := auditRow(e)
		switch {
		case row.Control(r.requested):
			open = i
		case row.Control(r.notAsked):
			open = -1
		}
	}
	return open
}

// recycledByThisStep returns, for the current step attempt, the pin update
// of a recycle it already did, the request it made of the cloud, and whether
// the step's outcome follows the pin update. Rows written before the action
// ID was recorded, by v1.0.0-rc.2 and earlier, name none and are not taken
// as this step's.
func (c *Controller) recycledByThisStep(ctx context.Context, inc *types.Incident) (pinned, requested *types.AuditEntry, outcome bool, err error) {
	trail, err := c.store.AuditTrail(ctx, inc.ID)
	if err != nil {
		return nil, nil, false, err
	}
	id := actionID(inc)
	if i := openRequest(trail, recycleRequest, id); i >= 0 {
		requested = trail[i]
	}
	for i, e := range trail {
		if e.Params["action_id"] != id || !auditRow(e).Control("cloud-pin-updated") {
			continue
		}
		pinned = e
		for _, later := range trail[i+1:] {
			if auditRow(later).StepRecord() && strings.HasPrefix(later.Result, auditStepOutcomePrefix) {
				outcome = true
			}
		}
	}
	return pinned, requested, outcome, nil
}

// replacedByThisStep returns the request the current step attempt made of
// the cloud for a replacement whose path records no other intent, and
// whether the step's successful outcome, which names the same attempt,
// follows it. A request is nil when there is none or the guard refused it
// before it called the provider.
func (c *Controller) replacedByThisStep(ctx context.Context, inc *types.Incident, step *playbook.Step) (requested *types.AuditEntry, done bool, err error) {
	trail, err := c.store.AuditTrail(ctx, inc.ID)
	if err != nil {
		return nil, false, err
	}
	id := actionID(inc)
	i := openRequest(trail, replaceRequest, id)
	if i < 0 {
		return nil, false, nil
	}
	for _, later := range trail[i+1:] {
		if later.Params["action_id"] == id && later.Action == step.Name && later.Result == auditStepOutcomeResult(step.Action, false, true) {
			done = true
		}
	}
	return trail[i], done, nil
}

// replaceUnknownHandover hands over a replacement that was recorded
// before the cloud was asked and has no recorded result: it may have run, so it is not asked again.
func replaceUnknownHandover(inc *types.Incident, step *playbook.Step, requested *types.AuditEntry) handover {
	return handover{
		What: fmt.Sprintf("KubeNeuron was about to ask the cloud to replace instance %s behind node %s in step %s, and it has no record of a result. The replacement may have run, so KubeNeuron does not ask for it again.",
			requested.Params["instance_id"], inc.Target.Node, step.Name),
		Check:       "Check in the cloud provider whether the instance was removed and whether a new node joined the pool. After you handle it, run",
		Command:     resolveCommand(inc.ID),
		auditParams: map[string]string{"cause": "replacement recorded before the request, without a recorded result", "action_id": requested.Params["action_id"]},
	}
}

// recycleUnknownHandover hands over a recycle that was recorded before
// the cloud was asked and has no recorded result: it may have run, so it is not asked again.
func recycleUnknownHandover(inc *types.Incident, step *playbook.Step, requested *types.AuditEntry) handover {
	return handover{
		What: fmt.Sprintf("KubeNeuron was about to ask the cloud to recycle instance %s behind node %s in step %s, and it has no record of a result. The recycle may have run, so KubeNeuron does not ask for it again.",
			requested.Params["instance_id"], inc.Target.Node, step.Name),
		Check:       "Check in the cloud provider whether the machine was recreated and whether the node is Ready. After you handle it, run",
		Command:     resolveCommand(inc.ID),
		auditParams: map[string]string{"cause": "recycle recorded before the request, without a recorded result", "action_id": requested.Params["action_id"]},
	}
}
