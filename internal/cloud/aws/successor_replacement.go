// SPDX-License-Identifier: Apache-2.0

package aws

import (
	"context"
	"errors"
	"strconv"
	"strings"

	sdk "github.com/aws/aws-sdk-go-v2/aws"
	at "github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// The provider with an interruption queue reads the pool as the one without.
var (
	_ addfirst.Observer        = (*managedProvider)(nil)
	_ addfirst.Observer        = (*queueProvider)(nil)
	_ addfirst.IntentsReplacer = (*managedProvider)(nil)
	_ addfirst.IntentsReplacer = (*queueProvider)(nil)
	_ addfirst.InstanceReader  = (*managedProvider)(nil)
	_ addfirst.InstanceReader  = (*queueProvider)(nil)
)

// PinnedInstanceState reads the pinned instance from EC2: one that was
// detached from its Auto Scaling group still runs. EC2 shows a terminated
// instance for a while and then no longer knows its ID; only that answer
// counts as terminated, an answer without the instance does not.
func (p *managedProvider) PinnedInstanceState(ctx context.Context, s cloud.Successor) (addfirst.InstanceState, error) {
	if s.Instance == "" || p.Recycler == nil {
		return addfirst.NotRead, errors.New("aws: no pinned instance or EC2 client to read it with")
	}
	state, found, err := p.instanceState(ctx, s.Instance)
	var api smithy.APIError
	switch {
	case errors.As(err, &api) && api.ErrorCode() == "InvalidInstanceID.NotFound":
		return addfirst.Terminated, nil
	case err != nil:
		return addfirst.NotRead, err
	case !found:
		return addfirst.NotRead, errors.New("aws: EC2 answered without the pinned instance")
	}
	switch state {
	case ec2types.InstanceStateNameShuttingDown, ec2types.InstanceStateNameTerminated:
		return addfirst.Terminated, nil
	case ec2types.InstanceStateNamePending:
		return addfirst.Pending, nil
	case ec2types.InstanceStateNameRunning:
		return addfirst.Running, nil
	case ec2types.InstanceStateNameStopping:
		return addfirst.Stopping, nil
	case ec2types.InstanceStateNameStopped:
		return addfirst.Stopped, nil
	}
	return addfirst.OtherState, nil
}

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
