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

// DeleteListedMachine rechecks membership immediately before sending the
// name-based delete. Its caller must first check the live Node identity.
func (p *Provider) DeleteListedMachine(ctx context.Context, instanceID, poolName, machineName, expected string) error {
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
	marked, before, err := parseMarker(pl.Tags)
	if err != nil || pl.Tags[replacingTag] != expected || pl.deallocates() || pl.Tags[successorTag] != "" || !strings.EqualFold(pl.ProvisioningState, "Succeeded") ||
		(pl.Autoscaling && marked != "") || (!pl.Autoscaling && (expected == "" || !strings.EqualFold(marked, machineName) || pl.Count != before+1 || int32(len(members)) != pl.Count)) {
		return errors.Join(cloud.ErrNeedsOperator, removefirst.ErrTargetChanged)
	}
	return p.api.DeleteMachines(ctx, poolName, []string{machineName})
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
	if g.Marker == "" && g.Before == 0 && g.Target == 0 {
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
		obs.State = removefirst.GrowApplied
	case tagged && tag != g.Marker:
		obs.State, obs.Detail = removefirst.GrowChanged, "it is marked for another replacement"
	default:
		obs.State, obs.Detail = removefirst.GrowChanged, fmt.Sprintf("it has %d nodes", pl.Count)
	}
	return obs, nil
}

// SettleGrownPool finishes a fixed-size pool grown for machine once the
// machine is gone: the replacing tag is dropped when the pool is back to the
// size the tag recorded. An absent tag needs no write. A different tag requires an operator. A
// pool still one node larger is never shrunk here, and is reported.
func (p *Provider) SettleGrownPool(ctx context.Context, poolName, machineName, instanceID, expected string) (removefirst.SettleResult, error) {
	pl, err := p.api.Pool(ctx, poolName)
	if err != nil {
		return removefirst.SettleResult{}, err
	}
	marked, before, err := parseMarker(pl.Tags)
	if err != nil || (pl.Autoscaling && expected != "") || (marked != "" && (!strings.EqualFold(marked, machineName) || pl.Tags[replacingTag] != expected || pl.Tags[successorTag] != "")) {
		return removefirst.SettleResult{}, errors.Join(cloud.ErrNeedsOperator, removefirst.ErrTargetChanged)
	}
	if marked == "" {
		return removefirst.SettleResult{}, nil
	}
	if !strings.EqualFold(pl.ProvisioningState, "Succeeded") {
		return removefirst.SettleResult{}, fmt.Errorf("azure: agent pool %s is busy (state %q); retry", poolName, pl.ProvisioningState)
	}
	res := removefirst.SettleResult{Size: pl.Count, Before: before, Extra: !pl.Autoscaling && pl.Count == before+1}
	if pl.Count != before {
		return res, fmt.Errorf("%w: machine %s is deleted but agent pool %s has %d nodes, not %d", cloud.ErrNeedsOperator, machineName, poolName, pl.Count, before)
	}
	if err := p.finish(ctx, poolName, pl, machineName, instanceID, before); err != nil {
		return res, err
	}
	res.Untagged = true
	return res, nil
}
