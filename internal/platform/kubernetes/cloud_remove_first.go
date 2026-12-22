// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"errors"
	"fmt"

	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

var _ platform.PlannedRemoveFirstRecycler = (*Platform)(nil)

func (p *Platform) plannedRemoveFirst() (cloud.PlannedRemoveFirstProvider, error) {
	provider, ok := p.recycler.(cloud.PlannedRemoveFirstProvider)
	if !ok {
		return nil, fmt.Errorf("%w: the cloud provider replaces by removing only", cloud.ErrRemoveFirstUnplanned)
	}
	return provider, nil
}

// replaceEligible is nil while the pinned node may be replaced. Its refusal
// says that the cloud was not asked.
func (p *Platform) replaceEligible(ctx context.Context, pin cloud.NodeIdentity) error {
	v, err := p.RecoveryEligibility(ctx, pin)
	if err != nil {
		return platform.CloudNotAsked(err)
	}
	if !v.ReplaceAllowed {
		return platform.CloudNotAsked(fmt.Errorf("cloud replacement unavailable: %s", v.Reason))
	}
	return nil
}

func (p *Platform) PlanRemoveFirst(ctx context.Context, pin cloud.NodeIdentity, operation string) (cloud.RemoveFirstPlan, error) {
	provider, err := p.plannedRemoveFirst()
	if err != nil {
		return cloud.RemoveFirstPlan{}, err
	}
	if err := pin.Validate(); err != nil {
		return cloud.RemoveFirstPlan{}, err
	}
	if err := p.replaceEligible(ctx, pin); err != nil {
		return cloud.RemoveFirstPlan{}, err
	}
	return provider.PlanRemoveFirst(ctx, pin.InstanceID, operation)
}

func (p *Platform) ContinueRemoveFirst(ctx context.Context, pin cloud.NodeIdentity, plan cloud.RemoveFirstPlan) (cloud.RemoveFirstPlan, error) {
	provider, err := p.plannedRemoveFirst()
	if err != nil {
		return plan, err
	}
	if plan.Instance != pin.InstanceID {
		return plan, fmt.Errorf("remove-first operation %s replaces %s, not the pinned %s", plan.Operation, plan.Instance, pin.InstanceID)
	}
	if plan.Phase == cloud.RemoveFirstPlanned {
		// The step to deleting commits to the delete: the node must still
		// be the pinned one and eligible. Later steps act on a node that may
		// be gone.
		if err := p.replaceEligible(ctx, pin); err != nil {
			return plan, err
		}
	}
	return provider.ContinueRemoveFirst(ctx, plan)
}

// RetryListedMachineDelete checks the live Node before repeating a
// name-addressed AKS delete. A matching UID alone does not pin its VM.
// record is called once the delete is to be sent, and nothing is sent if it
// fails.
func (p *Platform) RetryListedMachineDelete(ctx context.Context, pin cloud.NodeIdentity, pool, machine string, proof removefirst.Grow, record func() error) error {
	provider, ok := p.recycler.(interface {
		DeleteListedMachine(context.Context, string, string, string, removefirst.Grow) error
	})
	if !ok {
		return cloud.ErrRemoveFirstUnplanned
	}
	live, err := p.MatchCloudNodeUID(ctx, pin.Node, pin.NodeUID)
	if err != nil {
		return err
	}
	if err := pin.Match(live); err != nil {
		return err
	}
	if err := record(); err != nil {
		return err
	}
	return provider.DeleteListedMachine(ctx, pin.InstanceID, pool, machine, proof)
}

func (p *Platform) SupportsDeleteIntent() bool {
	_, ok := p.recycler.(interface {
		ReplaceNamedWithIntent(context.Context, string, func(string, string, string) error) (string, error)
	})
	return ok
}

func (p *Platform) ObservePinnedDelete(ctx context.Context, pin cloud.NodeIdentity, pool, machine string) (removefirst.Observation, error) {
	switch provider := p.recycler.(type) {
	case interface {
		ObserveRemoveFirstDelete(context.Context, string) (removefirst.Observation, error)
	}:
		return provider.ObserveRemoveFirstDelete(ctx, pin.InstanceID)
	case interface {
		ObserveRemoveFirstDelete(context.Context, string, string, string) (removefirst.Observation, error)
	}:
		state, err := provider.ObserveRemoveFirstDelete(ctx, pin.InstanceID, pool, machine)
		if err != nil || state != removefirst.Listed {
			return state, err
		}
		live, err := p.MatchCloudNodeUID(ctx, pin.Node, pin.NodeUID)
		if err == nil {
			err = pin.Match(live)
		}
		if errors.Is(err, cloud.ErrIdentityChanged) {
			return removefirst.IdentityChanged, nil
		}
		if err != nil {
			return removefirst.Unknown, err
		}
		return removefirst.Listed, nil
	default:
		return removefirst.Unknown, cloud.ErrRemoveFirstUnplanned
	}
}

// RetryPinnedDelete repeats a recorded delete of the pinned node's machine
// where its provider has a way to. record is called just before the delete
// is sent; where nothing is sent it is not called.
func (p *Platform) RetryPinnedDelete(ctx context.Context, pin cloud.NodeIdentity, pool, machine string, proof removefirst.Grow, state removefirst.Observation, record func() error) error {
	if err := p.replaceEligible(ctx, pin); err != nil {
		return err
	}
	switch state {
	case removefirst.Listed:
		return p.RetryListedMachineDelete(ctx, pin, pool, machine, proof, record)
	case removefirst.SameMachine:
		if pin.InstanceID == machine {
			current, err := p.ObservePinnedDelete(ctx, pin, pool, machine)
			if err != nil {
				return err
			}
			if current == removefirst.SameMachine {
				if err := record(); err != nil {
					return err
				}
				return p.recycler.Replace(ctx, pin.InstanceID)
			}
		}
	}
	return cloud.ErrIdentityChanged
}

// ObservePinnedGrow reads the recorded grow of the pinned node's fixed-size
// pool. It never writes.
func (p *Platform) ObservePinnedGrow(ctx context.Context, g removefirst.Grow) (removefirst.GrowObservation, error) {
	provider, ok := p.recycler.(interface {
		ObserveRemoveFirstGrow(context.Context, removefirst.Grow) (removefirst.GrowObservation, error)
	})
	if !ok {
		return removefirst.GrowObservation{}, cloud.ErrRemoveFirstUnplanned
	}
	return provider.ObserveRemoveFirstGrow(ctx, g)
}

// SettlePinnedPool finishes a pool grown for machine once the machine is
// gone. Providers that grow nothing have nothing to settle.
func (p *Platform) SettlePinnedPool(ctx context.Context, pool, machine, instanceID string, proof removefirst.Grow) (removefirst.SettleResult, error) {
	provider, ok := p.recycler.(interface {
		SettleGrownPool(context.Context, string, string, string, removefirst.Grow) (removefirst.SettleResult, error)
	})
	if !ok {
		return removefirst.SettleResult{}, nil
	}
	return provider.SettleGrownPool(ctx, pool, machine, instanceID, proof)
}

// ObservePinnedPoolSize reads the size of a plan's pool without changing it;
// a provider that cannot read it returns cloud.ErrRemoveFirstUnplanned.
func (p *Platform) ObservePinnedPoolSize(ctx context.Context, plan cloud.RemoveFirstPlan) (removefirst.PoolSize, error) {
	provider, ok := p.recycler.(interface {
		ObserveRemoveFirstSize(context.Context, cloud.RemoveFirstPlan) (removefirst.PoolSize, error)
	})
	if !ok {
		return removefirst.PoolSize{}, cloud.ErrRemoveFirstUnplanned
	}
	return provider.ObserveRemoveFirstSize(ctx, plan)
}
