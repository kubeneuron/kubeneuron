// SPDX-License-Identifier: Apache-2.0

package aws

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/autoscaling"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
)

// failedReads are answers of AWS that do not give what was asked for.
var failedReads = []struct {
	name string
	err  error
}{
	{"unknown ID", &smithy.GenericAPIError{Code: "InvalidInstanceID.NotFound"}},
	{"denied", &smithy.GenericAPIError{Code: "UnauthorizedOperation"}},
	{"throttled", &smithy.GenericAPIError{Code: "RequestLimitExceeded"}},
	{"internal error", &smithy.GenericAPIError{Code: "InternalError"}},
	{"deadline", context.DeadlineExceeded},
	{"transport", errors.New("connection reset")},
}

// The instance of a remove-first delete is deleted only when EC2 shows it
// terminated: a failed read, the unknown ID among them, stays an error, and
// an instance shown without its state stays unknown.
func TestOnlyATerminatedInstanceReadsAsDeleted(t *testing.T) {
	for _, tc := range failedReads {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NewWithAPI(&fakeEC2{describeErr: tc.err}).ObserveRemoveFirstDelete(t.Context(), "i-old")
			if got != removefirst.Unknown || !errors.Is(err, tc.err) {
				t.Fatalf("observation %q, %v; want unknown with the error of the read", got, err)
			}
		})
	}
	for state, want := range map[ec2types.InstanceStateName]removefirst.Observation{
		"":                                   removefirst.Unknown,
		"hibernating":                        removefirst.Unknown,
		ec2types.InstanceStateNameTerminated: removefirst.Deleted,
	} {
		f := &fakeEC2{instanceID: "i-old", states: []ec2types.InstanceStateName{state}}
		if got, err := NewWithAPI(f).ObserveRemoveFirstDelete(t.Context(), "i-old"); got != want || err != nil {
			t.Fatalf("state %q: observation %q, %v; want %q", state, got, err, want)
		}
	}
}

// unreadGroup is the lab with an Auto Scaling group that cannot be read.
type unreadGroup struct {
	*successorLab
	err error
}

func (g unreadGroup) DescribeAutoScalingGroups(context.Context, *autoscaling.DescribeAutoScalingGroupsInput, ...func(*autoscaling.Options)) (*autoscaling.DescribeAutoScalingGroupsOutput, error) {
	return nil, g.err
}

// A group that could not be read is no finished replacement.
func TestAFailedGroupReadIsNotASettledReplacement(t *testing.T) {
	for _, tc := range failedReads {
		t.Run(tc.name, func(t *testing.T) {
			provider, simulated := newSuccessorLab(t)
			s := createdOnLab(t, provider)
			p := provider.(*managedProvider)
			p.scaling = unreadGroup{simulated.(*successorLab), tc.err}
			got, err := p.ObserveSuccessorReplacement(t.Context(), s)
			if got != addfirst.Unknown || !errors.Is(err, tc.err) {
				t.Fatalf("observation %q, %v; want unknown with the error of the read", got, err)
			}
		})
	}
}
