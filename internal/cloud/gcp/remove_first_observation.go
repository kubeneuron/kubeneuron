// SPDX-License-Identifier: Apache-2.0

package gcp

import (
	"context"
	"errors"

	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
)

// ObserveRemoveFirstDelete reads the instance recorded before a delete from
// a node pool under the cluster autoscaler. It is listed only while it is a
// running member of that pool's group with nothing under way on it. Anything
// else is unknown: a member being deleted or stopped, or one no longer listed,
// may be the delete running or done, and this read never says it is. The
// platform must still match the live Node's UID before it takes listed as the
// original machine.
func (p *Provider) ObserveRemoveFirstDelete(ctx context.Context, instanceID, pool, machine string) (removefirst.Observation, error) {
	if pool == "" || machine == "" {
		return removefirst.Unknown, nil
	}
	t, _, err := p.resolve(ctx, instanceID)
	if errors.Is(err, errGone) {
		return removefirst.Unknown, nil
	}
	if err != nil {
		return removefirst.Unknown, err
	}
	m, _ := memberNamed(t.members, t.name)
	if t.pool.Name != pool || t.name != machine || m.Action != "NONE" || m.Status != "RUNNING" {
		return removefirst.Unknown, nil
	}
	return removefirst.Listed, nil
}
