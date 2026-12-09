// SPDX-License-Identifier: Apache-2.0

package aws

import (
	"context"
	"strconv"
	"strings"

	sdk "github.com/aws/aws-sdk-go-v2/aws"
	at "github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// The provider with an interruption queue reads the pool as the one without.
var (
	_ addfirst.Observer        = (*managedProvider)(nil)
	_ addfirst.Observer        = (*queueProvider)(nil)
	_ addfirst.IntentsReplacer = (*managedProvider)(nil)
	_ addfirst.IntentsReplacer = (*queueProvider)(nil)
)

// ObserveSuccessorReplacement reads from the ASG how far the termination of
// the pinned instance has got; see addfirst.Observer.
func (p *managedProvider) ObserveSuccessorReplacement(ctx context.Context, s cloud.Successor) (addfirst.Observation, error) {
	if s.Phase != cloud.SuccessorCreated || s.Instance == "" || s.ProviderID == "" {
		return addfirst.Unknown, nil
	}
	group, err := p.successorGroup(ctx, s)
	if err != nil {
		return addfirst.Unknown, err
	}
	return replacementObservation(s, group), nil
}

// replacementObservation places the group between the grown pool and the
// replaced one. The pinned instance is terminated with a decrement, so the
// group back at its size before, with the pinned instance still listed, is
// that termination under way. A group someone else scaled in to that size
// reads the same: the controller sends no second termination, and the
// replacement goes to an operator once its deadline passes.
func replacementObservation(s cloud.Successor, g at.AutoScalingGroup) addfirst.Observation {
	if replacementSettled(s, g) {
		return addfirst.Settled
	}
	newID := successorMember(s, g)
	before, err := strconv.Atoi(s.State["before"])
	if newID == "" || newID == s.Instance || err != nil || strconv.Itoa(before) != s.State["before"] || g.DesiredCapacity == nil {
		return addfirst.Unknown
	}
	for _, member := range g.Instances {
		if sdk.ToString(member.InstanceId) != s.Instance {
			continue
		}
		switch member.LifecycleState {
		case at.LifecycleStateTerminating, at.LifecycleStateTerminatingWait, at.LifecycleStateTerminatingProceed, at.LifecycleStateTerminated:
			return addfirst.Deleting
		case at.LifecycleStateInService:
			if int(*g.DesiredCapacity) == before {
				return addfirst.Deleting
			}
			if membershipAt(s, g, append(strings.Split(s.State["members"], ","), newID), strconv.Itoa(before+1)) {
				return addfirst.Untouched
			}
		}
		return addfirst.Unknown
	}
	return addfirst.Unknown
}
