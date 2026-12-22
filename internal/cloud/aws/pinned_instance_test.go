// SPDX-License-Identifier: Apache-2.0

package aws

import (
	"errors"
	"testing"

	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// Only an instance EC2 is deleting, has deleted or no longer knows is
// terminated; an answer that does not tell is an error, not a state.
func TestPinnedInstanceState(t *testing.T) {
	inState := func(s ec2types.InstanceStateName) *fakeEC2 {
		return &fakeEC2{instanceID: "i-pinned", states: []ec2types.InstanceStateName{s}}
	}
	for _, tc := range []struct {
		name   string
		api    *fakeEC2
		want   addfirst.InstanceState
		failed bool
	}{
		{"pending", inState(ec2types.InstanceStateNamePending), addfirst.Pending, false},
		{"running", inState(ec2types.InstanceStateNameRunning), addfirst.Running, false},
		{"stopping", inState(ec2types.InstanceStateNameStopping), addfirst.Stopping, false},
		{"stopped", inState(ec2types.InstanceStateNameStopped), addfirst.Stopped, false},
		{"shutting down", inState(ec2types.InstanceStateNameShuttingDown), addfirst.Terminated, false},
		{"terminated", inState(ec2types.InstanceStateNameTerminated), addfirst.Terminated, false},
		{"a state added later", inState("hibernating"), addfirst.OtherState, false},
		{"unknown ID", &fakeEC2{describeErr: &smithy.GenericAPIError{Code: "InvalidInstanceID.NotFound"}}, addfirst.Terminated, false},
		{"not in the answer", &fakeEC2{missing: true}, addfirst.NotRead, true},
		{"denied", &fakeEC2{describeErr: &smithy.GenericAPIError{Code: "UnauthorizedOperation"}}, addfirst.NotRead, true},
		{"throttled", &fakeEC2{describeErr: &smithy.GenericAPIError{Code: "RequestLimitExceeded"}}, addfirst.NotRead, true},
		{"no answer", &fakeEC2{describeErr: errors.New("connection reset")}, addfirst.NotRead, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &managedProvider{Recycler: NewWithAPI(tc.api)}
			got, err := p.PinnedInstanceState(t.Context(), cloud.Successor{Instance: "i-pinned"})
			if got != tc.want || (err != nil) != tc.failed || tc.api.describeCalls != 1 {
				t.Fatalf("state %q, %v after %d reads; want %q, failed %t", got, err, tc.api.describeCalls, tc.want, tc.failed)
			}
			if tc.api.stopCalls+tc.api.startCalls+tc.api.terminateCalls != 0 {
				t.Fatal("reading the instance changed it")
			}
		})
	}
	for name, p := range map[string]*managedProvider{"no client": {}, "no instance": {Recycler: NewWithAPI(inState(ec2types.InstanceStateNameTerminated))}} {
		s := cloud.Successor{Instance: "i-pinned"}
		if name == "no instance" {
			s.Instance = ""
		}
		if got, err := p.PinnedInstanceState(t.Context(), s); err == nil || got != addfirst.NotRead {
			t.Fatalf("%s: %q, %v; want an error", name, got, err)
		}
	}
}
