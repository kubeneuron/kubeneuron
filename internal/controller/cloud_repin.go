// SPDX-License-Identifier: Apache-2.0
package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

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

// recycleRequestedAction is the audit action written before a recycle asks
// the cloud.
const recycleRequestedAction = "cloud-recycle-requested"

// recycleNotAskedAction closes a request the guard refused before it called
// the cloud: a recovery that finds it takes the ladder's ordinary path.
const recycleNotAskedAction = "cloud-recycle-not-asked"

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
	for i, e := range trail {
		if e.Params["action_id"] != id {
			continue
		}
		switch e.Action {
		case recycleRequestedAction:
			requested = e
		case recycleNotAskedAction:
			// Refused before the provider was called: the request is closed.
			requested = nil
		case "cloud-pin-updated":
			pinned = e
			for _, later := range trail[i+1:] {
				if strings.HasPrefix(later.Result, auditStepOutcomePrefix) {
					outcome = true
				}
			}
		}
	}
	return pinned, requested, outcome, nil
}

// recycleUnknownHandover hands over a recycle the cloud was asked for whose
// result was not recorded: it may have run, so it is not asked again.
func recycleUnknownHandover(inc *types.Incident, step *playbook.Step, requested *types.AuditEntry) handover {
	return handover{
		What: fmt.Sprintf("KubeNeuron asked the cloud to recycle instance %s behind node %s in step %s, but the result was not recorded. The recycle may have run, so KubeNeuron does not ask for it again.",
			requested.Params["instance_id"], inc.Target.Node, step.Name),
		Check:       "Check in the cloud provider whether the machine was recreated and whether the node is Ready. After you handle it, run",
		Command:     "kubeneuronctl resolve " + inc.ID,
		auditParams: map[string]string{"cause": "recycle requested without a recorded result", "action_id": requested.Params["action_id"]},
	}
}
