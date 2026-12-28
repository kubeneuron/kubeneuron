// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/resizediff"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const growthHoldAction = "remove-first-growth-held"
const stateHeldDeletion = "held_deletion_confirmed"

// Once the machine is known gone, only successful pool settlement or an
// operator can release the hold. Save that fact before touching the tag.
// The incident version guards against a concurrent manual settlement.
func (c *Controller) confirmHeldDeletion(ctx context.Context, inc *types.Incident) error {
	next := inc.Clone()
	if next.RemoveFirst.State == nil {
		next.RemoveFirst.State = make(map[string]string)
	}
	next.RemoveFirst.State[stateHeldDeletion] = "true"
	next.UpdatedAt = time.Now().UTC()
	if err := c.store.UpdateIncident(ctx, next); err != nil {
		return err
	}
	inc.RemoveFirst, inc.Version, inc.UpdatedAt = next.RemoveFirst, next.Version, next.UpdatedAt
	return nil
}

// The pool grew before the refusal. Reducing the size could remove a
// different machine. Keep the pool reserved until a read settles the hold.
func (c *Controller) holdRefusedGrowth(ctx context.Context, inc *types.Incident, grown, current int32) error {
	rec := inc.RemoveFirst.Clone()
	reason := fmt.Sprintf("Pool %s grew by one node. For incident %s, the cloud provider then refused to delete the old machine.", rec.Pool, inc.ID)
	if current == grown && grown > 1 {
		reason += " After the refusal the pool had one more node than before the replacement. The extra node may still be running and billed."
		if name := c.addedNodeName(ctx, rec); name != "" {
			reason += fmt.Sprintf(" The added node was %s.", name)
		} else {
			reason += " KubeNeuron could not identify the added node."
		}
	} else {
		reason += " KubeNeuron could not confirm the current pool size. An extra node may still be running and billed."
	}
	rec.Phase = types.RemoveFirstGrowthHeld
	rec.Reason = reason + " Check the pool and its machines before you change the size: a smaller size can remove a different machine."
	// A replacement resumed from the provider's tag may have no grow intent.
	if rec.State == nil {
		rec.State = make(map[string]string)
	}
	if rec.State[stateCountBefore] == "" && grown > 1 {
		rec.State[stateCountBefore] = strconv.Itoa(int(grown) - 1)
	}
	return c.saveRemoveFirst(ctx, inc, rec, growthHoldAction, rec.Reason)
}

func (c *Controller) addedNodeName(ctx context.Context, rec *types.RemoveFirstRecord) string {
	p, ok := c.platform.(interface {
		SuccessorNode(context.Context, string) (platform.SuccessorNode, error)
		MatchCloudNodeUID(context.Context, string, string) (cloud.NodeIdentity, error)
	})
	id := resizediff.PendingInstance(rec.RemoveFirstPlan)
	if !ok || id == "" || rec.DeleteTarget == nil || strings.EqualFold(id, rec.DeleteTarget.ProviderID) {
		return ""
	}
	readCtx, cancel := context.WithTimeout(ctx, successorSweepTimeout)
	defer cancel()
	n, err := p.SuccessorNode(readCtx, id)
	if err != nil || !n.Found || n.Name == "" || n.UID == "" || n.Name == rec.DeleteTarget.Node ||
		n.UID == rec.DeleteTarget.NodeUID || n.CreatedAt.Before(rec.PlannedAt.Truncate(time.Second)) {
		return ""
	}
	live, err := p.MatchCloudNodeUID(readCtx, n.Name, n.UID)
	if err != nil || live.Node != n.Name || live.NodeUID != n.UID || !strings.EqualFold(live.ProviderID, id) {
		return ""
	}
	return n.Name
}

func (c *Controller) checkRefusedPool(ctx context.Context, inc *types.Incident) error {
	rec := inc.RemoveFirst
	before, err := strconv.ParseInt(rec.State[stateCountBefore], 10, 32)
	if err != nil || before <= 0 {
		return c.waitForGrowthEvidence(ctx, inc, true, fmt.Errorf("missing original size of pool %s", rec.Pool))
	}
	g := removefirst.Grow{Pool: rec.Pool, Machine: rec.MachineName, Marker: rec.State[stateMarker], Before: int32(before), Target: int32(before) + 1}
	obs, err := c.observeGrow(ctx, g)
	if err != nil || obs.Size <= 0 {
		return c.waitForGrowthEvidence(ctx, inc, true, err)
	}
	if obs.Size != g.Before {
		return nil
	}
	return c.endRemoveFirst(ctx, inc, types.RemoveFirstNotStarted,
		fmt.Sprintf("Pool %s is back to %d nodes after the refused deletion.", rec.Pool, before))
}

// A failed read keeps the hold until the first inconclusive check after
// the deadline. A confirmed deletion follows settlement instead.
func (c *Controller) waitForGrowthEvidence(ctx context.Context, inc *types.Incident, listed bool, err error) error {
	if time.Since(inc.RemoveFirst.PlannedAt) <= removeFirstDeadline {
		return err
	}
	c.logRemoveFirstHandover(ctx, inc, err)
	reason := aksUnconfirmed
	if listed {
		reason = "More than an hour has passed since the replacement was planned. AKS still listed the old machine at the last check, and KubeNeuron could not compare the size of the pool with its size before the growth. The machine may still exist and be billed."
	}
	return c.parkRemoveFirst(ctx, inc, reason)
}

// The audit survives delivery of the pending row. Match the held operation:
// another attempt on this incident can leave a different extra node.
func (c *Controller) queueGrowthNotice(ctx context.Context, tx store.Tx, inc *types.Incident) (*storedNotice, error) {
	rows, err := tx.AuditEntries(ctx, inc.ID, growthHoldAction)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if auditRow(row).Control(growthHoldAction) && row.Params["operation"] == inc.RemoveFirst.Operation {
			return nil, nil
		}
	}
	n := &storedNotice{ev: notify.NotifyEvent{Kind: notify.EventNeedsHuman, Incident: inc, Message: inc.RemoveFirst.Reason}, incidentID: inc.ID, to: inc.State}
	row := n.row(inc)
	row.DedupKey = inc.RemoveFirst.Operation + "/growth-held"
	n.id, err = c.addNotice(ctx, tx, row)
	if _, durable := c.store.(store.PendingNoticeStore); durable && n.id <= 0 {
		return nil, err
	}
	return n, err
}
