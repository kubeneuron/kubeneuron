// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/auditrows"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// releaseNodeRepairAction is the audit action on a closed incident whose
// claim on the repair of its node the janitors released.
const releaseNodeRepairAction = "release-node-repair"

// releaseRepairStepAction is the audit action on a closed incident whose
// claim on a node-wide repair step the janitors released after its claim on
// the repair of the node had gone.
const releaseRepairStepAction = "release-repair-step"

// releasedByClose says what an incident's move from one state to the other
// releases of the repair of its node: its claim, when the move ends the
// incident and none of its cloud operations is unsettled, and with it the
// incidents waiting for the claim, unless the incident's own step replaced the
// node and they are to check the replacement. The closing transition and the
// janitors decide by it alike. trail is read only when the move may keep the
// waiting incidents.
func releasedByClose(inc *types.Incident, from, to types.IncidentState, action string, params map[string]string,
	trail func() ([]*types.AuditEntry, error)) (claim, followers bool, err error) {
	if !to.Terminal() || cloudOperationUnsettled(inc) {
		return false, false, nil
	}
	if from == types.StateVerifying && to == types.StateResolved && action == auditrows.ResolveAction {
		switch params["infrastructure_evidence"] {
		case "verified_replacement_node", "verified_recycle_inventory":
			entries, err := trail()
			if err != nil {
				return false, false, err
			}
			for _, entry := range entries {
				if replacedByStep(inc, entry) {
					return true, false, nil
				}
			}
		}
	}
	return true, true, nil
}

// releasedAfterClose says whether a closed incident holds a claim that its
// close would have released with its cloud operations as they are now, and
// whether the incidents waiting for it go with it. A cloud operation still
// open, or left for an operator, keeps the claim. One that ended after the
// close kept the claim at the close, and nothing else releases it once it
// has ended: the settlement command accepts only an operation not yet ended.
// Its claim is released as if the operation had ended before the close. A
// claim whose close the trail does not show is kept. trail is read only when
// no cloud operation keeps the claim.
func releasedAfterClose(inc *types.Incident, trail func() ([]*types.AuditEntry, error)) (claim, followers bool, err error) {
	if !inc.State.Terminal() || cloudOperationUnsettled(inc) {
		return false, false, nil
	}
	entries, err := trail()
	if err != nil {
		return false, false, err
	}
	for i := len(entries) - 1; i >= 0; i-- {
		if e := entries[i]; e.ToState == inc.State && e.FromState != e.ToState {
			return releasedByClose(inc, e.FromState, e.ToState, e.Action, e.Params, func() ([]*types.AuditEntry, error) {
				return entries, nil
			})
		}
	}
	return false, false, nil
}

// releaseRepairsOfClosedIncidents releases the repair of a node that a
// closed incident still holds although its close would have released it, as
// when a pass took the claim for an incident it had read before an operator
// resolved it, or as when a cloud operation that kept the claim at the close
// ended after it. Its claim on a node-wide step goes with it, as at the
// close. Until then every later incident on the node, and every repair step
// on it, waits for the closed one. It also lets go the incidents that still
// wait for a closed incident whose claim went with its vanished node. The
// incidents that waited take the repair on their next pass.
func (c *Controller) releaseRepairsOfClosedIncidents(ctx context.Context) {
	claims, err := c.store.ListRepairClaims(ctx)
	if err != nil {
		c.log.Warn("could not list node repair claims", "err", err)
		return
	}
	for _, claim := range claims {
		if !claim.State.Terminal() {
			continue
		}
		var released bool
		node := claim.Node
		err := c.store.WithTx(ctx, func(tx store.Tx) error {
			owner := claim.IncidentID
			if claim.NodeUID != "" {
				var err error
				if owner, err = tx.NodeRemediationOwner(ctx, claim.Node, claim.NodeUID); err != nil || owner != claim.IncidentID {
					return err
				}
			}
			inc, err := tx.GetIncident(ctx, owner)
			if err != nil {
				return err
			}
			release, followers, err := releasedAfterClose(inc, func() ([]*types.AuditEntry, error) {
				return tx.AuditMatches(ctx, owner, replacementEvidence(inc.State))
			})
			if err != nil || !release {
				return err
			}
			// A claim listed without a node went with its vanished node,
			// while the incidents that waited for it still wait.
			gone := claim.NodeUID == ""
			if gone && !followers {
				return nil
			}
			now := time.Now()
			if followers {
				n, err := tx.ReleaseRepairFollowers(ctx, owner, now, "it was closed and still held the repair")
				if err != nil || (gone && n == 0) {
					return err
				}
			}
			result := fmt.Sprintf("Released the repair of node %s, which this incident still held after it closed.", node)
			if gone {
				node = inc.Target.Node
				result = fmt.Sprintf("Released the incidents that waited for this incident's repair of node %s after it closed.", node)
			} else {
				if err := tx.ReleaseNodeRemediation(ctx, owner); err != nil {
					return err
				}
				// The claim on its node-wide step goes too, as at the close.
				if err := tx.ReleaseHeldRepairStep(ctx, owner); err != nil {
					return err
				}
			}
			released = true
			return tx.AppendAudit(ctx, &types.AuditEntry{
				IncidentID: owner, Time: now, FromState: inc.State, ToState: inc.State,
				Actor: "system", Action: releaseNodeRepairAction, Params: map[string]string{"node": node},
				Result: result,
			})
		})
		if err != nil {
			c.log.Warn("could not release the repair of a node that a closed incident holds", "incident", claim.IncidentID, "node", claim.Node, "err", err)
			continue
		}
		if released {
			c.log.Info("released the repair of a node that a closed incident still held", "incident", claim.IncidentID, "node", node)
		}
	}
	c.releaseRepairStepsOfClosedIncidents(ctx)
}

// releaseRepairStepsOfClosedIncidents releases a closed incident's claim on a
// node-wide repair step that outlived its claim on the repair of the node, as
// an earlier version left it when a cloud operation ended after the close:
// it released only the claim on the node. Every repair step on the node
// waits for the claim. It goes when the close would have released it with
// the incident's cloud operations as they are now; an operation still open,
// or left for an operator, keeps it.
func (c *Controller) releaseRepairStepsOfClosedIncidents(ctx context.Context) {
	claims, err := c.store.ListHeldRepairSteps(ctx)
	if err != nil {
		c.log.Warn("could not list repair step claims", "err", err)
		return
	}
	for _, claim := range claims {
		if !claim.State.Terminal() {
			continue
		}
		var released bool
		err := c.store.WithTx(ctx, func(tx store.Tx) error {
			inc, err := tx.GetIncident(ctx, claim.IncidentID)
			if err != nil {
				return err
			}
			release, _, err := releasedAfterClose(inc, func() ([]*types.AuditEntry, error) {
				return tx.AuditMatches(ctx, inc.ID, replacementEvidence(inc.State))
			})
			if err != nil || !release {
				return err
			}
			if err := tx.ReleaseHeldRepairStep(ctx, inc.ID); err != nil {
				return err
			}
			released = true
			return tx.AppendAudit(ctx, &types.AuditEntry{
				IncidentID: inc.ID, Time: time.Now(), FromState: inc.State, ToState: inc.State,
				Actor: "system", Action: releaseRepairStepAction, Params: map[string]string{"node": claim.Node},
				Result: fmt.Sprintf("Released the repair step on node %s, which this incident still held after it closed.", claim.Node),
			})
		})
		if err != nil {
			c.log.Warn("could not release a repair step that a closed incident holds", "incident", claim.IncidentID, "node", claim.Node, "err", err)
			continue
		}
		if released {
			c.log.Info("released a repair step that a closed incident still held", "incident", claim.IncidentID, "node", claim.Node)
		}
	}
}
