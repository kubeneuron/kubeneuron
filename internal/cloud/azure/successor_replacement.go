// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"context"
	"slices"
	"strings"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/poolmarker"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

var _ addfirst.Observer = (*Provider)(nil)

// ObserveSuccessorReplacement reads from the agent pool how far the delete
// of the pinned machine has got; see addfirst.Observer.
func (p *Provider) ObserveSuccessorReplacement(ctx context.Context, s cloud.Successor) (addfirst.Observation, error) {
	if s.Phase != cloud.SuccessorCreated || s.ProviderID == "" {
		return addfirst.Unknown, nil
	}
	t, machines, pl, err := p.successorPool(ctx, s.Instance)
	if err != nil {
		return addfirst.Unknown, err
	}
	return replacementObservation(s, t, machines, pl), nil
}

// replacementObservation places the pool between the grown pool and the
// replaced one. The delete of a machine takes the pool back to its size
// before the request, and the operation's tag stays until the replacement
// clears it. While AKS works on the tagged pool, or once it is back at that
// size with the pinned machine still listed, the delete is under way.
func replacementObservation(s cloud.Successor, t target, machines []machine, pl pool) addfirst.Observation {
	if successorTargetChanged(s, t, machines) {
		return addfirst.Unknown
	}
	if t.machine != "" && pl.deallocates() {
		return addfirst.ListedDeallocate
	}
	before, members, err := plannedPool(s)
	if err != nil {
		return addfirst.Unknown
	}
	old := strings.ToLower(s.State[stateMachine])
	successor, ok := machineByProviderID(machines, s.ProviderID)
	if !ok || old == "" || (t.machine != "" && !strings.EqualFold(t.machine, old)) {
		return addfirst.Unknown
	}
	op, _, err := parseSuccessorTag(pl.Tags)
	ours := err == nil && op == poolmarker.SuccessorToken(s.Operation)
	succeeded := strings.EqualFold(pl.ProvisioningState, "Succeeded")
	busy := !succeeded && !strings.EqualFold(pl.ProvisioningState, "Failed")
	names, grown := machineNames(machines), append(slices.Clone(members), strings.ToLower(successor.Name))
	replaced := slices.DeleteFunc(slices.Clone(grown), func(n string) bool { return n == old })
	switch {
	case t.machine == "" && succeeded && pl.Count == before && sameMembers(names, replaced):
		plan := addPlan(s)
		if plan.checkWrite(finishReplacement, pl, machines) == nil || plan.checkWrite(observedReplacement, pl, machines) == nil {
			return addfirst.Settled
		}
		return addfirst.Unknown
	case !ours:
		return addfirst.Unknown
	case busy, t.machine != "" && succeeded && pl.Count == before:
		return addfirst.Deleting
	case t.machine != "" && succeeded && pl.Count == before+1 && sameMembers(names, grown):
		if addPlan(s).checkWrite(deleteOriginal, pl, machines) == nil {
			return addfirst.Untouched
		}
	}
	return addfirst.Unknown
}
