// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// releaseNodeRepairAction is the audit action on a closed incident whose
// claim on the repair of its node the janitors released.
const releaseNodeRepairAction = "release-node-repair"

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
	if from == types.StateVerifying && to == types.StateResolved && action == "resolve" {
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
// close would have released, and whether the incidents waiting for it go
// with it. A cloud operation that ended after the close was open when the
// incident closed, and kept the claim then; such a claim is kept, as is one
// whose close the trail does not show. trail is read only when no cloud
// operation keeps the claim.
func releasedAfterClose(inc *types.Incident, trail func() ([]*types.AuditEntry, error)) (claim, followers bool, err error) {
	if !inc.State.Terminal() {
		return false, false, nil
	}
	for _, ended := range cloudOperationEnds(inc) {
		if ended == nil || ended.After(inc.StateChangedAt) {
			return false, false, nil
		}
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

// cloudOperationEnds lists when each of the incident's cloud operations
// ended, nil for one that has not.
func cloudOperationEnds(inc *types.Incident) []*time.Time {
	var ends []*time.Time
	if inc.Successor != nil {
		ends = append(ends, inc.Successor.EndedAt)
	}
	if inc.RemoveFirst != nil {
		ends = append(ends, inc.RemoveFirst.EndedAt)
	}
	return ends
}

// releaseRepairsOfClosedIncidents releases the repair of a node that a
// closed incident still holds although its close would have released it, as
// when a pass took the claim for an incident it had read before an operator
// resolved it. Until then every later incident on the node waits for the
// closed one. The incidents that waited take the repair on their next pass.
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
		err := c.store.WithTx(ctx, func(tx store.Tx) error {
			owner, err := tx.NodeRemediationOwner(ctx, claim.Node, claim.NodeUID)
			if err != nil || owner != claim.IncidentID {
				return err
			}
			inc, err := tx.GetIncident(ctx, owner)
			if err != nil {
				return err
			}
			release, followers, err := releasedAfterClose(inc, func() ([]*types.AuditEntry, error) {
				return tx.AuditTrail(ctx, owner)
			})
			if err != nil || !release {
				return err
			}
			now := time.Now()
			if followers {
				if err := tx.ReleaseRepairFollowers(ctx, owner, now, "it was closed and still held the repair"); err != nil {
					return err
				}
			}
			if err := tx.ReleaseNodeRemediation(ctx, owner); err != nil {
				return err
			}
			released = true
			return tx.AppendAudit(ctx, &types.AuditEntry{
				IncidentID: owner, Time: now, FromState: inc.State, ToState: inc.State,
				Actor: "system", Action: releaseNodeRepairAction, Params: map[string]string{"node": claim.Node},
				Result: fmt.Sprintf("Released the repair of node %s, which this incident still held after it closed.", claim.Node),
			})
		})
		if err != nil {
			c.log.Warn("could not release the repair of a node that a closed incident holds", "incident", claim.IncidentID, "node", claim.Node, "err", err)
			continue
		}
		if released {
			c.log.Info("released the repair of a node that a closed incident still held", "incident", claim.IncidentID, "node", claim.Node)
		}
	}
}
