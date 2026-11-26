// SPDX-License-Identifier: Apache-2.0

package gcp

import (
	"context"
	"fmt"
	"slices"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

var _ addfirst.Observer = (*Provider)(nil)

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
