// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// ObserveRemoveFirstDelete uses the pool and machine saved before deletion.
// A listed ARM path can be reused. The platform must independently check the
// original Kubernetes Node UID and providerID before permitting another delete.
func (p *Provider) ObserveRemoveFirstDelete(ctx context.Context, instanceID, poolName, machineName string) (removefirst.Observation, error) {
	if poolName == "" || machineName == "" {
		return removefirst.Unknown, nil
	}
	target, members, err := p.resolve(ctx, instanceID)
	if err != nil {
		return removefirst.Unknown, err
	}
	if !strings.EqualFold(target.pool, poolName) {
		return removefirst.IdentityChanged, nil
	}
	result := machineObservation(members, machineName, instanceID)
	if result == removefirst.Listed {
		pl, err := p.api.Pool(ctx, poolName)
		if err != nil {
			return removefirst.Unknown, err
		}
		if pl.deallocates() {
			return removefirst.ListedDeallocate, nil
		}
	}
	return result, nil
}

// AKS deletes by name. A partial or ambiguous match must never authorize it.
func machineObservation(members []machine, machineName, instanceID string) removefirst.Observation {
	result := removefirst.Deleted
	for _, member := range members {
		name := strings.EqualFold(member.Name, machineName)
		path := strings.EqualFold(member.ResourceID, instanceID)
		if name != path || (name && result == removefirst.Listed) {
			return removefirst.IdentityChanged
		}
		if name {
			result = removefirst.Listed
		}
	}
	return result
}

// DeleteListedMachine rechecks membership before recording and sending the
// name-based delete. Its caller must first check the live Node identity.
func (p *Provider) DeleteListedMachine(ctx context.Context, instanceID, poolName, machineName string, g removefirst.Grow, record func() error) error {
	t, members, err := p.resolve(ctx, instanceID)
	if err != nil {
		return err
	}
	if !strings.EqualFold(t.pool, poolName) || machineObservation(members, machineName, instanceID) != removefirst.Listed {
		return errors.Join(cloud.ErrIdentityChanged, removefirst.ErrTargetChanged)
	}
	pl, err := p.api.Pool(ctx, poolName)
	if err != nil {
		return err
	}
	if g.Pool != poolName || g.Machine != machineName {
		return targetError(cloud.ErrNeedsOperator)
	}
	if err := removePlan(g, instanceID).checkWrite(deleteOriginal, pl, members); err != nil {
		return targetError(err)
	}
	if err := record(); err != nil {
		return err
	}
	if err := p.api.DeleteMachines(ctx, poolName, []string{machineName}); err != nil {
		return err
	}
	if _, err := p.api.Pool(ctx, poolName); err != nil {
		return errors.Join(cloud.ErrNeedsOperator, err)
	}
	return nil
}

// ObserveRemoveFirstGrow reads a fixed-size pool whose grow by one was
// recorded before it was sent. It never writes. The marker tag is written in
// the same request as the new size, so the tag, the absolute target and as
// many listed machines together are the grow; no tag at the size before is a
// grow that has not reached the pool, or not yet. Anything else is a change
// this provider did not make and must not repeat.
func (p *Provider) ObserveRemoveFirstGrow(ctx context.Context, g removefirst.Grow) (removefirst.GrowObservation, error) {
	pl, err := p.api.Pool(ctx, g.Pool)
	if err != nil {
		return removefirst.GrowObservation{}, err
	}
	if !strings.EqualFold(pl.ProvisioningState, "Succeeded") {
		if strings.EqualFold(pl.ProvisioningState, "Failed") {
			return removefirst.GrowObservation{State: removefirst.GrowChanged,
				Detail: "its last update failed"}, nil
		}
		return removefirst.GrowObservation{}, nil
	}
	tag, tagged := pl.Tags[replacingTag]
	obs := removefirst.GrowObservation{Size: pl.Count}
	if g.Marker == "" && g.Target == 0 {
		// A resumed delete can lack a grow intent. Only an untagged
		// autoscaled pool can retry without evidence of a fixed-pool grow.
		if pl.Autoscaling && !tagged {
			obs.State = removefirst.GrowNotApplied
			return obs, nil
		}
		machine, before, err := parseMarker(pl.Tags)
		if err != nil || before < 1 || !strings.EqualFold(machine, g.Machine) {
			obs.State = removefirst.GrowChanged
			return obs, nil
		}
		g.Before, g.Target, g.Marker = before, before+1, tag
		obs.Marker = tag
	}
	switch {
	case pl.Autoscaling:
		obs.State, obs.Detail = removefirst.GrowChanged, "it is now autoscaled"
	case !tagged && pl.Count == g.Before:
		obs.State = removefirst.GrowNotApplied
	case tagged && tag == g.Marker && pl.Count == g.Target:
		machines, err := p.api.Machines(ctx, g.Pool)
		if err != nil {
			return removefirst.GrowObservation{}, err
		}
		if int32(len(machines)) != g.Target {
			// The size is set; the new machine is not listed yet.
			return obs, nil
		}
		if g.Snapshot != "" {
			m := membershipOf(g.Snapshot).withAddition(machines)
			obs.Snapshot = m.encode()
		}
		obs.State = removefirst.GrowApplied
	case tagged && tag != g.Marker:
		obs.State, obs.Detail = removefirst.GrowChanged, "it is marked for another replacement"
	default:
		obs.State, obs.Detail = removefirst.GrowChanged, fmt.Sprintf("it has %d nodes", pl.Count)
	}
	return obs, nil
}

// SettleGrownPool checks an autoscaled pool without writing to it.
// For a fixed-size pool grown for machine it finishes once the
// machine is gone: the replacing tag is dropped when the pool is back to the
// size the tag recorded. A missing tag can follow a lost clear response.
// Verify the complete saved membership before accepting that outcome.
func (p *Provider) SettleGrownPool(ctx context.Context, poolName, machineName, instanceID string, g removefirst.Grow) (removefirst.SettleResult, error) {
	pl, err := p.api.Pool(ctx, poolName)
	if err != nil {
		return removefirst.SettleResult{}, err
	}
	res := removefirst.SettleResult{Size: pl.Count, Before: g.Before, Extra: pl.Count == g.Before+1}
	if g.Pool != poolName || g.Machine != machineName {
		return res, targetError(cloud.ErrNeedsOperator)
	}
	plan := removePlan(g, instanceID)
	if _, present := pl.Tags[replacingTag]; !present {
		members, err := p.api.Machines(ctx, poolName)
		if err != nil {
			return res, targetError(errors.Join(cloud.ErrNeedsOperator, err))
		}
		if err := plan.checkWrite(observedReplacement, pl, members); err != nil {
			return removefirst.SettleResult{}, targetError(err)
		}
		res.Confirmed = true
		return res, nil
	}
	if err := p.finish(ctx, poolName, pl, plan); err != nil {
		if errors.Is(err, removefirst.ErrTagClearUnconfirmed) {
			return res, err
		}
		if pl.Tags[replacingTag] != g.Marker {
			return removefirst.SettleResult{}, targetError(err)
		}
		return res, targetError(err)
	}
	res.Confirmed, res.Untagged = true, true
	return res, nil
}
