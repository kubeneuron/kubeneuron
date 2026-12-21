// SPDX-License-Identifier: Apache-2.0

package gcp

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/mutation"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

var (
	_ addfirst.Observer       = (*Provider)(nil)
	_ addfirst.InstanceReader = (*Provider)(nil)
)

// PinnedInstanceState reads the pinned instance from Compute Engine: one that
// was abandoned by its managed instance group still runs. See
// addfirst.InstanceReader.
func (p *Provider) PinnedInstanceState(ctx context.Context, s cloud.Successor) (addfirst.InstanceState, error) {
	in, err := parseInstanceID(s.Instance)
	if err != nil {
		return addfirst.NotRead, err
	}
	return p.instanceState(ctx, in)
}

// instanceState reads in itself, not its group. Only Compute Engine's "not
// found" for that instance is a deleted one: it keeps no record of a deleted
// instance, and its TERMINATED is an instance that is stopped and still
// there. STOPPING is the way to both.
func (p *Provider) instanceState(ctx context.Context, in instance) (addfirst.InstanceState, error) {
	v, err := p.api.Instance(ctx, in)
	if errors.Is(err, errGone) {
		return addfirst.Terminated, nil
	}
	if err != nil {
		return addfirst.NotRead, &mutation.Failure{Reason: fmt.Sprintf("gcp: reading instance %s failed", in.name), Cause: err}
	}
	switch v.Status {
	case "PROVISIONING", "STAGING", "PENDING":
		return addfirst.Pending, nil
	case "RUNNING":
		return addfirst.Running, nil
	case "PENDING_STOP", "STOPPING", "DEPROVISIONING":
		return addfirst.Ending, nil
	case "STOPPED", "TERMINATED":
		return addfirst.Stopped, nil
	}
	return addfirst.OtherState, nil
}

// ObserveSuccessorReplacement reads from the instance group how far the
// delete of the pinned instance has got; see addfirst.Observer.
func (p *Provider) ObserveSuccessorReplacement(ctx context.Context, s cloud.Successor) (addfirst.Observation, error) {
	if s.Phase != cloud.SuccessorCreated {
		return addfirst.Unknown, nil
	}
	_, g, members, err := p.successorPool(ctx, s)
	if err != nil {
		return addfirst.Unknown, err
	}
	gr, err := p.api.Group(ctx, g)
	if err != nil {
		return addfirst.Unknown, fmt.Errorf("gcp: reading instance group %s: %w", g.name, err)
	}
	return replacementObservation(s, g, gr, members), nil
}

// replacementObservation places the group between the grown pool and the
// replaced one. A delete through the group takes its target size down at
// once, so the pinned instance still listed at the size before is that
// delete under way.
func replacementObservation(s cloud.Successor, g groupRef, gr group, members []member) addfirst.Observation {
	before, planned, err := plannedPool(s)
	if err != nil {
		return addfirst.Unknown
	}
	succ, err := parseInstance(s.ProviderID)
	if err != nil || succ.project != g.project || succ.zone != g.zone {
		return addfirst.Unknown
	}
	old, err := parseInstanceID(s.Instance)
	if err != nil {
		return addfirst.Unknown
	}
	if m, ok := memberNamed(members, succ.name); !ok || !serving(m) {
		return addfirst.Unknown
	}
	pinned, listed := memberNamed(members, old.name)
	switch {
	case !listed:
		replaced := slices.DeleteFunc(slices.Clone(planned), func(n string) bool { return n == old.name })
		if gr.TargetSize == before && sameNames(memberNames(members), append(replaced, succ.name)) {
			return addfirst.Settled
		}
	case pinned.Action == "DELETING" || gr.TargetSize == before:
		return addfirst.Deleting
	case serving(pinned) && gr.TargetSize == before+1 && sameNames(memberNames(members), append(slices.Clone(planned), succ.name)):
		return addfirst.Untouched
	}
	return addfirst.Unknown
}

// serving is a member that is up and running, with nothing under way on it.
func serving(m member) bool { return m.Action == "NONE" && m.Status == "RUNNING" }

func sameNames(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}
