// SPDX-License-Identifier: Apache-2.0

package simaws

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling"
	at "github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ct "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	et "github.com/aws/aws-sdk-go-v2/service/eks/types"

	provider "github.com/kubeneuron/kubeneuron/internal/cloud/aws"
	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
)

var timing = Timing{Leave: 90 * time.Second, Launch: 20 * time.Second}

func timed(t *testing.T) (*Instances, *Scaling, *EKS, *time.Duration) {
	t.Helper()
	ec, scaling, group := NewClients("training")
	scaling.SetTiming(timing)
	start := time.Date(2026, 11, 26, 0, 0, 0, 0, time.UTC)
	var elapsed time.Duration
	scaling.now = func() time.Time { return start.Add(elapsed) }
	return ec, scaling, group, &elapsed
}

func members(t *testing.T, s *Scaling) (map[string]at.LifecycleState, int32) {
	t.Helper()
	out, err := s.DescribeAutoScalingGroups(t.Context(), &autoscaling.DescribeAutoScalingGroupsInput{AutoScalingGroupNames: []string{"workers"}})
	if err != nil {
		t.Fatal(err)
	}
	g := out.AutoScalingGroups[0]
	states := map[string]at.LifecycleState{}
	for _, m := range g.Instances {
		states[aws.ToString(m.InstanceId)] = m.LifecycleState
	}
	return states, aws.ToInt32(g.DesiredCapacity)
}

func ec2State(t *testing.T, ec *Instances, id string) ct.InstanceStateName {
	t.Helper()
	out, err := ec.DescribeInstances(t.Context(), &ec2.DescribeInstancesInput{InstanceIds: []string{id}})
	if err != nil {
		t.Fatal(err)
	}
	return out.Reservations[0].Instances[0].State.Name
}

func lastActivity(t *testing.T, s *Scaling) at.Activity {
	t.Helper()
	out, err := s.DescribeScalingActivities(t.Context(), &autoscaling.DescribeScalingActivitiesInput{AutoScalingGroupName: aws.String("workers")})
	if err != nil {
		t.Fatal(err)
	}
	return out.Activities[0]
}

// Add-first: the decrement lowers the desired capacity at once, and the old
// member goes through the terminating states before it leaves.
func TestDecrementedMemberLeavesTheGroupLater(t *testing.T) {
	ec, scaling, group, elapsed := timed(t)
	if _, err := group.UpdateNodegroupConfig(t.Context(), &eks.UpdateNodegroupConfigInput{ClusterName: aws.String("training"), NodegroupName: aws.String("gpu"), ClientRequestToken: aws.String("grow"), ScalingConfig: &et.NodegroupScalingConfig{DesiredSize: aws.Int32(2)}}); err != nil {
		t.Fatal(err)
	}
	out, err := scaling.TerminateInstanceInAutoScalingGroup(t.Context(), &autoscaling.TerminateInstanceInAutoScalingGroupInput{InstanceId: aws.String("i-pinned"), ShouldDecrementDesiredCapacity: aws.Bool(true)})
	if err != nil {
		t.Fatal(err)
	}
	if out.Activity.StatusCode != at.ScalingActivityStatusCodeInProgress || out.Activity.EndTime != nil {
		t.Fatalf("termination activity = %s, want in progress", out.Activity.StatusCode)
	}
	for _, step := range []struct {
		at      time.Duration
		pinned  at.LifecycleState
		ec2     ct.InstanceStateName
		running bool
	}{
		{0, at.LifecycleStateTerminating, ct.InstanceStateNameShuttingDown, true},
		{30 * time.Second, at.LifecycleStateTerminatingWait, ct.InstanceStateNameShuttingDown, true},
		{60 * time.Second, at.LifecycleStateTerminatingProceed, ct.InstanceStateNameShuttingDown, true},
		{90 * time.Second, "", ct.InstanceStateNameTerminated, false},
	} {
		*elapsed = step.at
		states, desired := members(t, scaling)
		if desired != 1 || states["i-new"] != at.LifecycleStateInService || states["i-pinned"] != step.pinned || len(states) != map[bool]int{true: 2, false: 1}[step.running] {
			t.Fatalf("at %s: members %v desired %d", step.at, states, desired)
		}
		if got := ec2State(t, ec, "i-pinned"); got != step.ec2 {
			t.Fatalf("at %s: EC2 state %s, want %s", step.at, got, step.ec2)
		}
		if running := lastActivity(t, scaling).StatusCode == at.ScalingActivityStatusCodeInProgress; running != step.running {
			t.Fatalf("at %s: activity in progress = %v", step.at, running)
		}
	}
	if end := lastActivity(t, scaling).EndTime; end == nil || !end.Equal(scaling.now()) {
		t.Fatalf("activity end = %v", end)
	}
	if _, err := scaling.TerminateInstanceInAutoScalingGroup(t.Context(), &autoscaling.TerminateInstanceInAutoScalingGroupInput{InstanceId: aws.String("i-new"), ShouldDecrementDesiredCapacity: aws.Bool(true)}); err == nil {
		t.Fatal("a decrement below one member was accepted")
	}
}

// Remove-first: EC2 terminates the member, the group launches its
// replacement while the old member is still leaving, and the provider sees
// the delete in progress until EC2 reports the instance terminated.
func TestTerminatedMemberIsReplacedBeforeItLeaves(t *testing.T) {
	ec, scaling, _, elapsed := timed(t)
	ec.States["i-new"] = ct.InstanceStateNameRunning
	scaling.group.Instances[0].InstanceId = aws.String("i-new")
	if _, err := ec.TerminateInstances(t.Context(), &ec2.TerminateInstancesInput{InstanceIds: []string{"i-new"}}); err != nil {
		t.Fatal(err)
	}
	recycler := provider.NewWithAPI(ec)
	for _, step := range []struct {
		at      time.Duration
		final   at.LifecycleState
		old     at.LifecycleState
		observe removefirst.Observation
	}{
		{0, "", at.LifecycleStateTerminating, removefirst.Deleting},
		{20 * time.Second, at.LifecycleStatePending, at.LifecycleStateTerminating, removefirst.Deleting},
		{30 * time.Second, at.LifecycleStateInService, at.LifecycleStateTerminatingWait, removefirst.Deleting},
		{89 * time.Second, at.LifecycleStateInService, at.LifecycleStateTerminatingProceed, removefirst.Deleting},
		{90 * time.Second, at.LifecycleStateInService, "", removefirst.Deleted},
	} {
		*elapsed = step.at
		states, desired := members(t, scaling)
		if desired != 1 || states["i-final"] != step.final || states["i-new"] != step.old {
			t.Fatalf("at %s: members %v desired %d", step.at, states, desired)
		}
		got, err := recycler.ObserveRemoveFirstDelete(t.Context(), "i-new")
		if err != nil || got != step.observe {
			t.Fatalf("at %s: observed %v, %v; want %v", step.at, got, err, step.observe)
		}
	}
	if _, err := ec.TerminateInstances(t.Context(), &ec2.TerminateInstancesInput{InstanceIds: []string{"i-new"}}); err != nil {
		t.Fatal(err)
	}
	if states, _ := members(t, scaling); len(states) != 1 {
		t.Fatalf("a repeated terminate changed the group: %v", states)
	}
}

// A controller started again after a lost response sees the termination
// carry on where it was.
func TestRestartedSimulatorKeepsTheTimeline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	ec, scaling, _, _ := timed(t)
	if err := ec.EnableLostResponse(path); err != nil {
		t.Fatal(err)
	}
	ec.States["i-new"] = ct.InstanceStateNameRunning
	scaling.group.Instances[0].InstanceId = aws.String("i-new")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := ec.TerminateInstances(ctx, &ec2.TerminateInstancesInput{InstanceIds: []string{"i-new"}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("response: %v", err)
	}
	restarted, group, _, later := timed(t)
	if err := restarted.EnableLostResponse(path); err != nil {
		t.Fatal(err)
	}
	*later = 40 * time.Second
	if states, _ := members(t, group); states["i-new"] != at.LifecycleStateTerminatingWait || states["i-final"] != at.LifecycleStateInService {
		t.Fatalf("after restart: %v", states)
	}
	*later = 90 * time.Second
	if states, _ := members(t, group); len(states) != 1 || ec2State(t, restarted, "i-new") != ct.InstanceStateNameTerminated {
		t.Fatalf("after the old member left: %v", states)
	}
}

func TestTimingFromEnv(t *testing.T) {
	t.Setenv("REHEARSAL_AWS_LEAVE", "3m")
	t.Setenv("REHEARSAL_AWS_LAUNCH", "0")
	got, err := TimingFromEnv()
	if err != nil || got != (Timing{Leave: 3 * time.Minute}) {
		t.Fatalf("timing = %+v, %v", got, err)
	}
	t.Setenv("REHEARSAL_AWS_LAUNCH", "-1s")
	if _, err := TimingFromEnv(); err == nil {
		t.Fatal("negative duration accepted")
	}
	t.Setenv("REHEARSAL_AWS_LEAVE", "")
	t.Setenv("REHEARSAL_AWS_LAUNCH", "")
	if got, err := TimingFromEnv(); err != nil || got != DefaultTiming {
		t.Fatalf("default = %+v, %v", got, err)
	}
}

// F2: the decrement is applied and its answer lost. After the restart the old
// member is still terminating in the group; a second call is counted and
// changes nothing.
func TestLostTerminateAnswerLeavesTheMemberTerminating(t *testing.T) {
	t.Setenv("REHEARSAL_LOSE", "terminate")
	path := filepath.Join(t.TempDir(), "state.json")
	ec, scaling, group, _ := timed(t)
	if err := ec.EnableLostResponse(path); err != nil {
		t.Fatal(err)
	}
	if _, err := group.UpdateNodegroupConfig(t.Context(), &eks.UpdateNodegroupConfigInput{ClusterName: aws.String("training"), NodegroupName: aws.String("gpu"), ClientRequestToken: aws.String("grow"), ScalingConfig: &et.NodegroupScalingConfig{DesiredSize: aws.Int32(2)}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	input := &autoscaling.TerminateInstanceInAutoScalingGroupInput{InstanceId: aws.String("i-pinned"), ShouldDecrementDesiredCapacity: aws.Bool(true)}
	if _, err := scaling.TerminateInstanceInAutoScalingGroup(ctx, input); !errors.Is(err, context.Canceled) {
		t.Fatalf("response: %v", err)
	}
	restarted, again, _, later := timed(t)
	if err := restarted.EnableLostResponse(path); err != nil {
		t.Fatal(err)
	}
	*later = 10 * time.Second
	if states, desired := members(t, again); desired != 1 || states["i-pinned"] != at.LifecycleStateTerminating || states["i-new"] != at.LifecycleStateInService {
		t.Fatalf("after restart: %v desired %d", states, desired)
	}
	if _, err := again.TerminateInstanceInAutoScalingGroup(t.Context(), input); err == nil {
		t.Fatal("a second decrement was accepted")
	}
	if restarted.snapshot.Calls != 2 || restarted.snapshot.Effects != 1 {
		t.Fatalf("calls %d effects %d", restarted.snapshot.Calls, restarted.snapshot.Effects)
	}
}
