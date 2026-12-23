// SPDX-License-Identifier: Apache-2.0

package aws

import (
	"errors"
	"strings"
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

type observedASG struct {
	membershipFixture
	launchActivityPages
}

func TestObserveSuccessor(t *testing.T) {
	now := time.Now()
	s := cloud.Successor{Phase: cloud.SuccessorRequested, Instance: "i-old", Pool: "workers", RequestedAt: now, State: map[string]string{"cluster": "training", "nodegroup": "gpu", "update": "update-1", "before": "1", "members": "i-old", "zone": "az", "asg_arn": "arn", "nodegroup_arn": "ng"}}
	update := &et.Update{Id: sdk.String("update-1"), Status: et.UpdateStatusInProgress}
	eksReader := &scalingUpdateFixture{out: &eks.DescribeUpdateOutput{Update: update}, groupHistory: groupHistory{group: et.Nodegroup{Status: et.NodegroupStatusActive, NodegroupArn: sdk.String("ng"), Resources: &et.NodegroupResources{AutoScalingGroups: []et.AutoScalingGroup{{Name: &s.Pool}}}}}}
	p := managedProvider{repairReader: &repairReader{cluster: "training", eks: eksReader}}
	got, err := p.PrepareSuccessor(t.Context(), s)
	if err != nil || got.Phase != cloud.SuccessorRequested {
		t.Fatalf("pending: %+v %v", got, err)
	}
	update.Status = et.UpdateStatusSuccessful
	g := at.AutoScalingGroup{AutoScalingGroupName: &s.Pool, AutoScalingGroupARN: sdk.String("arn"), DesiredCapacity: sdk.Int32(2), AvailabilityZones: []string{"az"}}
	for _, id := range []string{"i-old", "i-abcd"} {
		g.Instances = append(g.Instances, at.Instance{InstanceId: sdk.String(id), AvailabilityZone: sdk.String("az"), LifecycleState: at.LifecycleStateInService})
	}
	pages := launchActivityPages{"": {}}
	p.scaling = observedASG{membershipFixture{t, &autoscaling.DescribeAutoScalingGroupsOutput{AutoScalingGroups: []at.AutoScalingGroup{g}}}, pages}
	got, err = p.PrepareSuccessor(t.Context(), s)
	if !errors.Is(err, cloud.ErrNeedsOperator) || got.ProviderID != "" {
		t.Fatalf("missing launch: %+v %v", got, err)
	}
	pages[""].Activities = []at.Activity{{AutoScalingGroupName: &s.Pool, AutoScalingGroupARN: sdk.String("arn"), StartTime: &now, Description: sdk.String("Launching a new EC2 instance: i-abcd"), Cause: sdk.String("changing the desired capacity from 1 to 2."), StatusCode: at.ScalingActivityStatusCodeSuccessful}}
	got, err = p.PrepareSuccessor(t.Context(), s)
	if err != nil || got.Phase != cloud.SuccessorCreated || got.ProviderID != "aws:///az/i-abcd" {
		t.Fatalf("created: %+v %v", got, err)
	}

	t.Run("launch not started yet", func(t *testing.T) {
		pending := g
		pending.Instances = pending.Instances[:1]
		reader := managedProvider{repairReader: &repairReader{cluster: "training", eks: eksReader}}
		reader.scaling = observedASG{membershipFixture{t, &autoscaling.DescribeAutoScalingGroupsOutput{AutoScalingGroups: []at.AutoScalingGroup{pending}}}, launchActivityPages{"": {}}}
		result, err := reader.PrepareSuccessor(t.Context(), s)
		if err != nil || result.Phase != cloud.SuccessorRequested || result.ProviderID != "" {
			t.Fatalf("desired raised, no launch yet: %+v, %v", result, err)
		}
		late := s
		late.RequestedAt = now.Add(-successorLaunchGrace - time.Second)
		if _, err := reader.PrepareSuccessor(t.Context(), late); !errors.Is(err, cloud.ErrNeedsOperator) || !strings.Contains(err.Error(), "no matching ASG launch activity") {
			t.Fatalf("no launch after the grace: %v", err)
		}
	})

	t.Run("capacity failure before instance appears", func(t *testing.T) {
		pending := g
		pending.Instances = pending.Instances[:1]
		a := pages[""].Activities[0]
		a.StatusCode = at.ScalingActivityStatusCodeFailed
		a.Description = sdk.String("Launching a new EC2 instance")
		a.StatusMessage = sdk.String("InsufficientInstanceCapacity")
		history := launchActivityPages{"": {Activities: []at.Activity{a}}}
		reader := managedProvider{repairReader: &repairReader{cluster: "training", eks: eksReader}}
		reader.scaling = observedASG{membershipFixture{t, &autoscaling.DescribeAutoScalingGroupsOutput{AutoScalingGroups: []at.AutoScalingGroup{pending}}}, history}
		history[""].Activities[0].StatusCode = at.ScalingActivityStatusCodeInProgress
		result, err := reader.PrepareSuccessor(t.Context(), s)
		if err != nil || result.Phase != cloud.SuccessorRequested || result.ProviderID != "" {
			t.Fatalf("pending ASG launch: %+v, %v", result, err)
		}
		if err := reader.ReleaseSuccessor(t.Context(), s); err == nil || errors.Is(err, cloud.ErrNeedsOperator) {
			t.Fatalf("cleanup while ASG launching: %v", err)
		}
		history[""].Activities[0].StatusCode = at.ScalingActivityStatusCodeFailed

		for _, want := range []error{cloud.ErrReplacementCapacity, cloud.ErrNeedsOperator} {
			result, err := reader.PrepareSuccessor(t.Context(), s)
			if !errors.Is(err, want) || result.ProviderID != "" || result.Phase != cloud.SuccessorRequested {
				t.Fatalf("got %+v, %v; want %v", result, err, want)
			}
			// One refused launch is told as the group's raised size; a second
			// launch is not known to be this request's.
			err = reader.ReleaseSuccessor(t.Context(), s)
			var raised *addfirst.DesiredRaised
			if !errors.Is(err, cloud.ErrNeedsOperator) || errors.As(err, &raised) != errors.Is(want, cloud.ErrReplacementCapacity) {
				t.Fatalf("release with increased desired: %v", err)
			}
			if raised != nil && (raised.Group != s.Pool || raised.Before != s.State["before"] || raised.Before == "") {
				t.Fatalf("raised = %+v of %+v", raised, s)
			}
			history[""].Activities = append(history[""].Activities, a)
		}
	})

	terminator := &terminateFixture{t: t, expectedID: "i-old", out: &autoscaling.TerminateInstanceInAutoScalingGroupOutput{Activity: &at.Activity{ActivityId: sdk.String("terminate-old")}}}
	p.terminator = terminator
	foreign := got
	foreign.ProviderID = "aws:///az/i-other"
	if err := p.ReplaceWithSuccessor(t.Context(), foreign); !errors.Is(err, cloud.ErrNeedsOperator) || terminator.calls != 0 {
		t.Fatalf("foreign successor: err=%v calls=%d", err, terminator.calls)
	}
	unlisted, sent := false, false
	intents := addfirst.Intents{Found: func(f addfirst.Finding) {
		if f != addfirst.GroupUnlisted {
			t.Fatalf("found %d", f)
		}
		unlisted = true
	}, Sent: func() { sent = true }}
	if err := p.ReplaceWithSuccessorIntents(t.Context(), got, intents); err != nil || terminator.calls != 1 || unlisted || !sent {
		t.Fatalf("confirmed successor: err=%v calls=%d unlisted=%v sent=%v", err, terminator.calls, unlisted, sent)
	}
	// A terminate answered with access denied is told with the call's
	// error; one that fails otherwise tells nothing. None of them is told as
	// sent.
	for _, tc := range []struct {
		err   error
		found addfirst.Finding
	}{
		{&smithy.GenericAPIError{Code: "AccessDenied"}, addfirst.TerminateDenied},
		{&smithy.GenericAPIError{Code: "AccessDeniedException"}, addfirst.TerminateDenied},
		{&smithy.GenericAPIError{Code: "ValidationError"}, 0},
		{errors.New("connection closed"), 0},
	} {
		terminator.calls, terminator.err = 0, tc.err
		var found addfirst.Finding
		sent := false
		err := p.ReplaceWithSuccessorIntents(t.Context(), got, addfirst.Intents{Found: func(f addfirst.Finding) { found = f }, Sent: func() { sent = true }})
		if !errors.Is(err, cloud.ErrNeedsOperator) || terminator.calls != 1 || found != tc.found || sent {
			t.Fatalf("%v: err=%v calls=%d found=%d sent=%v, want %d and not sent", tc.err, err, terminator.calls, found, sent, tc.found)
		}
	}
	terminator.err = nil

	terminator.calls = 0
	terminator.expectedID = "i-abcd"
	if err := p.ReleaseSuccessor(t.Context(), foreign); !errors.Is(err, cloud.ErrNeedsOperator) || terminator.calls != 0 {
		t.Fatalf("foreign release: %v calls=%d", err, terminator.calls)
	}
	readErr := errors.New("node group unavailable")
	eksReader.describeEr = readErr
	if err := p.ReleaseSuccessor(t.Context(), got); !errors.Is(err, readErr) || errors.Is(err, cloud.ErrNeedsOperator) || terminator.calls != 0 {
		t.Fatalf("failed group read: err=%v calls=%d, want retry without termination", err, terminator.calls)
	}
	eksReader.describeEr = nil
	if err := p.ReleaseSuccessor(t.Context(), got); err != nil || terminator.calls != 1 {
		t.Fatalf("confirmed release: %v calls=%d", err, terminator.calls)
	}

	terminator.calls = 0
	if err := p.ReleaseSuccessor(t.Context(), s); !errors.Is(err, cloud.ErrNeedsOperator) || terminator.calls != 0 {
		t.Fatalf("release before candidate ID persisted: err=%v calls=%d", err, terminator.calls)
	}
	planned := s
	planned.Phase = cloud.SuccessorPlanned
	terminator.calls = 0
	if err := p.ReleaseSuccessor(t.Context(), planned); !errors.Is(err, cloud.ErrNeedsOperator) || terminator.calls != 0 {
		t.Fatalf("release without a persisted update ID: err=%v calls=%d", err, terminator.calls)
	}

	g.DesiredCapacity = sdk.Int32(1)
	original := g
	original.Instances = g.Instances[:1]
	p.scaling = observedASG{membershipFixture{t, &autoscaling.DescribeAutoScalingGroupsOutput{AutoScalingGroups: []at.AutoScalingGroup{original}}}, pages}
	terminator.calls = 0
	p.Recycler = NewWithAPI(&fakeEC2{describeErr: &smithy.GenericAPIError{Code: "InvalidInstanceID.NotFound"}})
	if err := p.ReleaseSuccessor(t.Context(), got); err != nil || terminator.calls != 0 {
		t.Fatalf("already released: err=%v calls=%d", err, terminator.calls)
	}
	update.Status = et.UpdateStatusInProgress
	if err := p.ReleaseSuccessor(t.Context(), s); err == nil || errors.Is(err, cloud.ErrNeedsOperator) {
		t.Fatalf("in-flight release: %v", err)
	}
	for _, status := range []et.UpdateStatus{et.UpdateStatusFailed, et.UpdateStatusSuccessful} {
		update.Status = status
		if err := p.ReleaseSuccessor(t.Context(), s); !errors.Is(err, addfirst.ErrSuccessorUnidentified) || terminator.calls != 0 {
			t.Fatalf("restored group after %s: err=%v calls=%d", status, err, terminator.calls)
		}
	}
	g.Instances = g.Instances[1:]
	p.scaling = observedASG{membershipFixture{t, &autoscaling.DescribeAutoScalingGroupsOutput{AutoScalingGroups: []at.AutoScalingGroup{g}}}, pages}
	terminator.calls = 0
	// The group lists the successor in the old instance's place: nothing is
	// terminated, and an instance that left its group may still run.
	if err := p.ReplaceWithSuccessorIntents(t.Context(), got, intents); err != nil || terminator.calls != 0 || !unlisted {
		t.Fatalf("completed replacement replay: err=%v calls=%d unlisted=%v", err, terminator.calls, unlisted)
	}
	unlisted = false
	if err := p.ReplaceWithSuccessorIntents(t.Context(), foreign, intents); !errors.Is(err, cloud.ErrNeedsOperator) || terminator.calls != 0 || unlisted {
		t.Fatalf("unexpected final membership: err=%v calls=%d unlisted=%v", err, terminator.calls, unlisted)
	}
}
