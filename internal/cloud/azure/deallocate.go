// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"context"
	"errors"
	"strings"

	"github.com/kubeneuron/kubeneuron/internal/cloud/mutation"
	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

const identityRefusal = "KubeNeuron could not match the original machine to a single machine in the AKS pool."

const deallocateRefusal = "This AKS pool has scale-down mode Deallocate. A removal can leave the old machine in the pool, and a later scale-up can start it again."

func (p pool) deallocates() bool {
	props := p.raw.Properties
	return props != nil && props.ScaleDownMode != nil && strings.EqualFold(string(*props.ScaleDownMode), "Deallocate")
}

// CheckRemoveFirst refuses before cordon. The actual mutation rechecks
// because an operator can change the mode after this check.
func (p *Provider) CheckRemoveFirst(ctx context.Context, instanceID string) error {
	t, members, pl, err := p.successorPool(ctx, instanceID)
	if err != nil {
		return err
	}
	if pl.deallocates() {
		return &removefirst.PoolRestriction{Reason: deallocateRefusal, Notify: true}
	}
	if t.machine == "" || machineObservation(members, t.machine, instanceID) != removefirst.Listed {
		return &removefirst.PoolRestriction{Reason: identityRefusal, Notify: true}
	}
	return nil
}

// The count can fall even when the VM is merely stopped. Keep the tag until
// neither the name nor the ARM path is listed, even if the earlier pool read
// showed Delete mode.
func (p *Provider) checkGone(ctx context.Context, name string, old machine, expected int32) error {
	members, err := p.api.Machines(ctx, name)
	if err != nil {
		return &mutation.Failure{Reason: "AKS could not confirm that the machine left the pool", Cause: err}
	}
	if expected > 0 && int32(len(members)) != expected {
		return cloud.ErrNeedsOperator
	}
	for _, m := range members {
		if strings.EqualFold(m.Name, old.Name) || strings.EqualFold(m.ResourceID, old.ResourceID) {
			return errors.New("AKS still lists the machine in the pool")
		}
	}
	return nil
}
