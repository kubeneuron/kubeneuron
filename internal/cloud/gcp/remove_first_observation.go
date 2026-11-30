// SPDX-License-Identifier: Apache-2.0

package gcp

import (
	"context"
	"errors"
	"fmt"

	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
)

// ObserveRemoveFirstDelete reads the instance recorded before a delete from
// a node pool under the cluster autoscaler. It is listed only while it is a
// running member of that pool's group with nothing under way on it. It is
// deleted only when two reads in one pass both say it is gone: the group of
// the recorded pool in the instance's zone, read first, no longer lists it,
// and Compute Engine then finds no instance of that name in that zone.
// Anything else is unknown: a member being deleted or stopped may be the
// delete running, and a pool, group or zone that cannot be read says nothing
// of the instance. The platform must still match the live Node's UID before
// it takes listed as the original machine.
func (p *Provider) ObserveRemoveFirstDelete(ctx context.Context, instanceID, pool, machine string) (removefirst.Observation, error) {
	if pool == "" || machine == "" {
		return removefirst.Unknown, nil
	}
	t, _, err := p.resolve(ctx, instanceID)
	if errors.Is(err, errGone) {
		return p.observeGone(ctx, t.instance, pool, machine)
	}
	if err != nil {
		return removefirst.Unknown, err
	}
	if t.pool.Name != pool || t.name != machine || t.member.Action != "NONE" || t.member.Status != "RUNNING" {
		return removefirst.Unknown, nil
	}
	return removefirst.Listed, nil
}

// observeGone reads, for an instance Compute Engine did not find, the group
// of the recorded pool in its zone and then the instance again. All of the
// pool, the zone and the name come from the record and the recorded
// instance, never from what the pool is now.
func (p *Provider) observeGone(ctx context.Context, in instance, pool, machine string) (removefirst.Observation, error) {
	if in.project != p.project || in.name != machine {
		return removefirst.Unknown, nil
	}
	c, err := p.api.Cluster(ctx)
	if err != nil {
		return removefirst.Unknown, fmt.Errorf("gcp: reading GKE cluster %s: %w", p.cluster, err)
	}
	pl, ok := c.pool(pool)
	if !ok {
		return removefirst.Unknown, nil
	}
	var g groupRef
	for _, ref := range pl.Groups {
		if ref.project == in.project && ref.zone == in.zone {
			g = ref
		}
	}
	if g.name == "" {
		return removefirst.Unknown, nil
	}
	members, err := p.api.Members(ctx, g)
	if err != nil {
		return removefirst.Unknown, fmt.Errorf("gcp: listing instance group %s: %w", g.name, err)
	}
	if _, listed := memberNamed(members, machine); listed {
		return removefirst.Unknown, nil
	}
	_, err = p.api.Instance(ctx, in)
	switch {
	case errors.Is(err, errGone):
		return removefirst.Deleted, nil
	case err != nil:
		return removefirst.Unknown, fmt.Errorf("gcp: reading instance %s: %w", in.id(), err)
	default:
		// An instance of that name is there again, outside the group.
		return removefirst.Unknown, nil
	}
}
