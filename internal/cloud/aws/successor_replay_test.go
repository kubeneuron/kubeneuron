// SPDX-License-Identifier: Apache-2.0

package aws

import (
	"testing"
	"time"

	sdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling"
	at "github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	et "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// A replacement replayed after a restart, while the old instance is still a
// member of its group on its way out, sends no second terminate: the
// decrement already brought the group back to its size, and the successor
// is confirmed only against the raised group. Nor is it taken as settled
// before the old instance has left.
func TestReplaceWithSuccessorReplayWhileTheOldInstanceTerminates(t *testing.T) {
	s := cloud.Successor{Phase: cloud.SuccessorCreated, Instance: "i-old", ProviderID: "aws:///az/i-abcd", Pool: "workers", RequestedAt: time.Now(), State: map[string]string{"cluster": "training", "nodegroup": "gpu", "update": "update-1", "before": "1", "members": "i-old", "zone": "az", "asg_arn": "arn", "nodegroup_arn": "ng"}}
	update := &et.Update{Id: sdk.String("update-1"), Status: et.UpdateStatusSuccessful}
	eksReader := &scalingUpdateFixture{out: &eks.DescribeUpdateOutput{Update: update}, groupHistory: groupHistory{group: et.Nodegroup{NodegroupArn: sdk.String("ng"), Resources: &et.NodegroupResources{AutoScalingGroups: []et.AutoScalingGroup{{Name: &s.Pool}}}}}}
	for _, state := range []at.LifecycleState{at.LifecycleStateTerminating, at.LifecycleStateTerminatingWait, at.LifecycleStateTerminatingProceed} {
		t.Run(string(state), func(t *testing.T) {
			g := at.AutoScalingGroup{AutoScalingGroupName: &s.Pool, AutoScalingGroupARN: sdk.String("arn"), DesiredCapacity: sdk.Int32(1), AvailabilityZones: []string{"az"}, Instances: []at.Instance{
				{InstanceId: sdk.String("i-old"), AvailabilityZone: sdk.String("az"), LifecycleState: state},
				{InstanceId: sdk.String("i-abcd"), AvailabilityZone: sdk.String("az"), LifecycleState: at.LifecycleStateInService},
			}}
			terminator := &terminateFixture{t: t, expectedID: "i-old", out: &autoscaling.TerminateInstanceInAutoScalingGroupOutput{Activity: &at.Activity{ActivityId: sdk.String("terminate-old")}}}
			p := managedProvider{repairReader: &repairReader{cluster: "training", eks: eksReader}, terminator: terminator}
			p.scaling = observedASG{membershipFixture{t, &autoscaling.DescribeAutoScalingGroupsOutput{AutoScalingGroups: []at.AutoScalingGroup{g}}}, launchActivityPages{"": {}}}
			if err := p.ReplaceWithSuccessor(t.Context(), s); err == nil || terminator.calls != 0 {
				t.Fatalf("err=%v terminate calls=%d, want no second terminate and the replacement not settled yet", err, terminator.calls)
			}
		})
	}
}
