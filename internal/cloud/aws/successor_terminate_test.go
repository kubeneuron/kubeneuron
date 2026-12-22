// SPDX-License-Identifier: Apache-2.0

package aws

import (
	"context"
	"errors"
	"testing"
	"time"

	sdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling"
	at "github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	et "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/aws/smithy-go"
	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

type terminateFixture struct {
	t          *testing.T
	calls      int
	expectedID string
	out        *autoscaling.TerminateInstanceInAutoScalingGroupOutput
	err        error
}

func (f *terminateFixture) TerminateInstanceInAutoScalingGroup(_ context.Context, in *autoscaling.TerminateInstanceInAutoScalingGroupInput, options ...func(*autoscaling.Options)) (*autoscaling.TerminateInstanceInAutoScalingGroupOutput, error) {
	f.calls++
	var cfg autoscaling.Options
	for _, apply := range options {
		apply(&cfg)
	}
	if sdk.ToString(in.InstanceId) != f.expectedID || !sdk.ToBool(in.ShouldDecrementDesiredCapacity) || cfg.Retryer == nil || cfg.Retryer.MaxAttempts() != 1 {
		f.t.Fatalf("unexpected termination request or retry policy")
	}
	return f.out, f.err
}
func TestTerminatePinned(t *testing.T) {
	for _, tc := range []struct {
		name string
		out  *autoscaling.TerminateInstanceInAutoScalingGroupOutput
		err  error
		ok   bool
	}{
		{"accepted", &autoscaling.TerminateInstanceInAutoScalingGroupOutput{Activity: &at.Activity{ActivityId: sdk.String("act")}}, nil, true},
		{"no activity", nil, nil, false}, {"lost response", nil, errors.New("connection closed"), false}, {"denied", nil, &smithy.GenericAPIError{Code: "AccessDenied"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &terminateFixture{t: t, expectedID: "i-old", out: tc.out, err: tc.err}
			err := terminatePinned(t.Context(), client, "i-old")
			if client.calls != 1 || tc.ok && err != nil || !tc.ok && !errors.Is(err, cloud.ErrNeedsOperator) {
				t.Fatalf("calls=%d err=%v", client.calls, err)
			}
		})
	}
}

// unreadASG fails the read of the group.
type unreadASG struct{ observedASG }

func (unreadASG) DescribeAutoScalingGroups(context.Context, *autoscaling.DescribeAutoScalingGroupsInput, ...func(*autoscaling.Options)) (*autoscaling.DescribeAutoScalingGroupsOutput, error) {
	return nil, errors.New("no answer")
}

// A replacement that AWS is not asked to terminate for never tells the
// terminate as accepted, whatever stopped it.
func TestReplaceWithSuccessorNeverTellsATerminateItDidNotSend(t *testing.T) {
	type state struct {
		s      cloud.Successor
		group  at.AutoScalingGroup
		launch []at.Activity
		unread bool
	}
	member := func(id string, lifecycle at.LifecycleState) at.Instance {
		return at.Instance{InstanceId: sdk.String(id), AvailabilityZone: sdk.String("az"), LifecycleState: lifecycle}
	}
	for name, tc := range map[string]struct {
		change func(*state)
		sent   bool
	}{
		"as planned":                {func(*state) {}, true},
		"group not read":            {func(st *state) { st.unread = true }, false},
		"successor not created yet": {func(st *state) { st.s.Phase = cloud.SuccessorRequested }, false},
		"another cluster":           {func(st *state) { st.s.State["cluster"] = "other" }, false},
		"another node group":        {func(st *state) { st.s.State["nodegroup_arn"] = "other" }, false},
		"another successor":         {func(st *state) { st.s.ProviderID = "aws:///az/i-other" }, false},
		"no launch on record":       {func(st *state) { st.launch = nil }, false},
		"successor gone":            {func(st *state) { st.group.Instances = st.group.Instances[:1] }, false},
		"successor leaving":         {func(st *state) { st.group.Instances[1].LifecycleState = at.LifecycleStateTerminating }, false},
		"old instance leaving":      {func(st *state) { st.group.Instances[0].LifecycleState = at.LifecycleStateTerminating }, false},
		"another member": {func(st *state) {
			st.group.Instances = append(st.group.Instances, member("i-ef01", at.LifecycleStateInService))
		}, false},
		"size lowered": {func(st *state) { st.group.DesiredCapacity = sdk.Int32(1) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			now := time.Now()
			st := state{s: cloud.Successor{Phase: cloud.SuccessorCreated, Instance: "i-old", ProviderID: "aws:///az/i-abcd", Pool: "workers", RequestedAt: now, State: map[string]string{"cluster": "training", "nodegroup": "gpu", "update": "update-1", "before": "1", "members": "i-old", "zone": "az", "asg_arn": "arn", "nodegroup_arn": "ng"}}}
			st.group = at.AutoScalingGroup{AutoScalingGroupName: sdk.String("workers"), AutoScalingGroupARN: sdk.String("arn"), DesiredCapacity: sdk.Int32(2), AvailabilityZones: []string{"az"},
				Instances: []at.Instance{member("i-old", at.LifecycleStateInService), member("i-abcd", at.LifecycleStateInService)}}
			st.launch = []at.Activity{{AutoScalingGroupName: sdk.String("workers"), AutoScalingGroupARN: sdk.String("arn"), StartTime: &now, Description: sdk.String("Launching a new EC2 instance: i-abcd"), Cause: sdk.String("changing the desired capacity from 1 to 2."), StatusCode: at.ScalingActivityStatusCodeSuccessful}}
			tc.change(&st)
			terminator := &terminateFixture{t: t, expectedID: "i-old", out: &autoscaling.TerminateInstanceInAutoScalingGroupOutput{Activity: &at.Activity{ActivityId: sdk.String("terminate-old")}}}
			update := &et.Update{Id: sdk.String("update-1"), Status: et.UpdateStatusSuccessful}
			eksReader := &scalingUpdateFixture{out: &eks.DescribeUpdateOutput{Update: update}, groupHistory: groupHistory{group: et.Nodegroup{Status: et.NodegroupStatusActive, NodegroupArn: sdk.String("ng"), Resources: &et.NodegroupResources{AutoScalingGroups: []et.AutoScalingGroup{{Name: sdk.String("workers")}}}}}}
			p := managedProvider{repairReader: &repairReader{cluster: "training", eks: eksReader}, terminator: terminator}
			reader := observedASG{membershipFixture{t, &autoscaling.DescribeAutoScalingGroupsOutput{AutoScalingGroups: []at.AutoScalingGroup{st.group}}}, launchActivityPages{"": {Activities: st.launch}}}
			p.scaling = reader
			if st.unread {
				p.scaling = unreadASG{reader}
			}
			sent := false
			err := p.ReplaceWithSuccessorIntents(t.Context(), st.s, addfirst.Intents{Sent: func() { sent = true }})
			if sent != tc.sent || (terminator.calls == 1) != tc.sent || (err == nil) != tc.sent {
				t.Fatalf("replace = %v, terminate calls %d, told as sent %t; want sent %t", err, terminator.calls, sent, tc.sent)
			}
		})
	}
}
