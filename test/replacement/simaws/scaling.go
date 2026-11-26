// SPDX-License-Identifier: Apache-2.0

package simaws

import (
	"context"
	"errors"
	"log"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling"
	at "github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
)

// Scaling records membership and launch activities for a single backing group.
// Terminations take effect over time; see Timing.
type Scaling struct {
	traceMutations bool
	mu             sync.Mutex
	group          at.AutoScalingGroup
	activities     []at.Activity
	timing         Timing
	timeline       timeline
	now            func() time.Time
	ec             *Instances
}

func (s *Scaling) DescribeAutoScalingInstances(_ context.Context, in *autoscaling.DescribeAutoScalingInstancesInput, _ ...func(*autoscaling.Options)) (*autoscaling.DescribeAutoScalingInstancesOutput, error) {
	defer s.sync()()
	out := &autoscaling.DescribeAutoScalingInstancesOutput{}
	for _, instance := range s.group.Instances {
		if slices.Contains(in.InstanceIds, aws.ToString(instance.InstanceId)) {
			out.AutoScalingInstances = append(out.AutoScalingInstances, at.AutoScalingInstanceDetails{
				InstanceId: instance.InstanceId, AutoScalingGroupName: s.group.AutoScalingGroupName, AvailabilityZone: instance.AvailabilityZone, HealthStatus: instance.HealthStatus, LifecycleState: aws.String(string(instance.LifecycleState)),
			})
		}
	}
	return out, nil
}

func (s *Scaling) DescribeAutoScalingGroups(_ context.Context, in *autoscaling.DescribeAutoScalingGroupsInput, _ ...func(*autoscaling.Options)) (*autoscaling.DescribeAutoScalingGroupsOutput, error) {
	defer s.sync()()
	out := &autoscaling.DescribeAutoScalingGroupsOutput{}
	if slices.Contains(in.AutoScalingGroupNames, aws.ToString(s.group.AutoScalingGroupName)) {
		group := s.group
		group.Instances = slices.Clone(group.Instances)
		out.AutoScalingGroups = []at.AutoScalingGroup{group}
	}
	return out, nil
}

func (s *Scaling) DescribeScalingActivities(_ context.Context, in *autoscaling.DescribeScalingActivitiesInput, _ ...func(*autoscaling.Options)) (*autoscaling.DescribeScalingActivitiesOutput, error) {
	defer s.sync()()
	if aws.ToString(in.AutoScalingGroupName) != aws.ToString(s.group.AutoScalingGroupName) {
		return nil, errors.New("unknown simulated Auto Scaling group")
	}
	return &autoscaling.DescribeScalingActivitiesOutput{Activities: slices.Clone(s.activities)}, nil
}

// With REHEARSAL_LOSE=terminate and a restart snapshot, the first
// termination is applied and its answer lost, and every call is counted.
func (s *Scaling) TerminateInstanceInAutoScalingGroup(ctx context.Context, in *autoscaling.TerminateInstanceInAutoScalingGroupInput, _ ...func(*autoscaling.Options)) (*autoscaling.TerminateInstanceInAutoScalingGroupOutput, error) {
	if s.traceMutations {
		log.Print("zone rehearsal: delete call")
	}
	defer s.sync()()
	out, err := s.terminate(in)
	if s.ec.snapshotPath != "" && os.Getenv("REHEARSAL_LOSE") == "terminate" {
		if err := s.ec.record(ctx, err == nil); err != nil {
			return nil, err
		}
	}
	return out, err
}

// terminate applies a termination. The caller holds the scaling and EC2 locks.
func (s *Scaling) terminate(in *autoscaling.TerminateInstanceInAutoScalingGroupInput) (*autoscaling.TerminateInstanceInAutoScalingGroupOutput, error) {
	if !aws.ToBool(in.ShouldDecrementDesiredCapacity) || aws.ToInt32(s.group.DesiredCapacity) < 2 {
		return nil, errors.New("expected a decrement after the successor joined")
	}
	id := aws.ToString(in.InstanceId)
	index := s.member(id)
	if index < 0 || s.group.Instances[index].LifecycleState != at.LifecycleStateInService {
		return nil, errors.New("instance is not an InService simulated group member")
	}
	// As in Auto Scaling, the desired capacity drops at once and the member
	// leaves later; the activity is in progress until it has.
	now := s.now()
	activity := at.Activity{ActivityId: aws.String("terminate-" + id), AutoScalingGroupName: s.group.AutoScalingGroupName, AutoScalingGroupARN: s.group.AutoScalingGroupARN, StartTime: &now, StatusCode: at.ScalingActivityStatusCodeInProgress}
	s.group.DesiredCapacity = aws.Int32(*s.group.DesiredCapacity - 1)
	s.activities = append([]at.Activity{activity}, s.activities...)
	s.leave(id, now)
	return &autoscaling.TerminateInstanceInAutoScalingGroupOutput{Activity: &activity}, nil
}

// SetTiming sets how long the group takes to act on a termination.
func (s *Scaling) SetTiming(t Timing) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.timing = t
}
