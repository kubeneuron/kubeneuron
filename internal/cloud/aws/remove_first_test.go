// SPDX-License-Identifier: Apache-2.0

package aws

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
)

func TestObserveRemoveFirstDelete(t *testing.T) {
	f := &fakeEC2{instanceID: "i-old", states: []ec2types.InstanceStateName{"running", "shutting-down", "terminated"}}
	r := NewWithAPI(f)
	for _, want := range []removefirst.Observation{removefirst.SameMachine, removefirst.Deleting, removefirst.Deleted} {
		if got, err := r.ObserveRemoveFirstDelete(t.Context(), "i-old"); got != want || err != nil {
			t.Fatalf("observation %q, %v; want %q", got, err, want)
		}
	}
	f.instanceID = "i-other"
	if got, err := r.ObserveRemoveFirstDelete(t.Context(), "i-old"); got != removefirst.Unknown || err != nil {
		t.Fatalf("unmatched response: %q, %v", got, err)
	}
	if f.terminateCalls != 0 {
		t.Fatalf("observation terminated %d instances", f.terminateCalls)
	}
}

// previousStateEC2 answers a terminate with the state EC2 says the instance
// was in before the call.
type previousStateEC2 struct {
	*fakeEC2
	answer       *ec2.TerminateInstancesOutput
	terminateErr error
}

func (f *previousStateEC2) TerminateInstances(context.Context, *ec2.TerminateInstancesInput, ...func(*ec2.Options)) (*ec2.TerminateInstancesOutput, error) {
	f.terminateCalls++
	return f.answer, f.terminateErr
}

func terminating(id string, previous ec2types.InstanceStateName) *ec2.TerminateInstancesOutput {
	return &ec2.TerminateInstancesOutput{TerminatingInstances: []ec2types.InstanceStateChange{{
		InstanceId:    aws.String(id),
		PreviousState: &ec2types.InstanceState{Name: previous},
		CurrentState:  &ec2types.InstanceState{Name: ec2types.InstanceStateNameShuttingDown},
	}}}
}

// A remove-first terminate tells the caller when EC2 answers that the
// instance was already shutting down or terminated before the call, and only
// then: a running or stopped instance, an answer that does not name the
// instance, and a failed call read as a terminate as before.
func TestReplaceWithIntentsReportsAnInstanceAlreadyEnding(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer *ec2.TerminateInstancesOutput
		err    error
		ending bool
	}{
		{"running", terminating("i-old", ec2types.InstanceStateNameRunning), nil, false},
		{"stopped", terminating("i-old", ec2types.InstanceStateNameStopped), nil, false},
		{"shutting down", terminating("i-old", ec2types.InstanceStateNameShuttingDown), nil, true},
		{"terminated", terminating("i-old", ec2types.InstanceStateNameTerminated), nil, true},
		{"empty answer", &ec2.TerminateInstancesOutput{}, nil, false},
		{"another instance", terminating("i-other", ec2types.InstanceStateNameTerminated), nil, false},
		{"refused", nil, errors.New("UnauthorizedOperation"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &previousStateEC2{fakeEC2: &fakeEC2{instanceID: "i-old"}, answer: tc.answer, terminateErr: tc.err}
			var recorded []string
			ending := false
			_, err := NewWithAPI(f).ReplaceWithIntents(t.Context(), "i-old", removefirst.Intents{
				Delete: func(pool, machine, successor string) error {
					recorded = append(recorded, pool+"/"+machine+"/"+successor)
					return nil
				},
				Ending: func() { ending = true },
			})
			if (err != nil) != (tc.err != nil) {
				t.Fatalf("err %v, want error %v", err, tc.err != nil)
			}
			if ending != tc.ending {
				t.Fatalf("ending %v, want %v", ending, tc.ending)
			}
			if len(recorded) != 1 || recorded[0] != "/i-old/" || f.terminateCalls != 1 {
				t.Fatalf("recorded %q, terminate calls %d; want the instance recorded once before one terminate", recorded, f.terminateCalls)
			}
		})
	}
}

// A delete that could not be recorded is never sent, and a caller without
// Ending is not reached by an instance already terminated.
func TestReplaceWithIntentsRecordsBeforeTheTerminate(t *testing.T) {
	f := &previousStateEC2{fakeEC2: &fakeEC2{instanceID: "i-old"}, answer: terminating("i-old", ec2types.InstanceStateNameTerminated)}
	r := NewWithAPI(f)
	refused := errors.New("store down")
	if _, err := r.ReplaceWithIntents(t.Context(), "i-old", removefirst.Intents{Delete: func(string, string, string) error { return refused }}); !errors.Is(err, refused) || f.terminateCalls != 0 {
		t.Fatalf("err %v, terminate calls %d; want the record error and no terminate", err, f.terminateCalls)
	}
	if _, err := r.ReplaceNamedWithIntent(t.Context(), "i-old", func(string, string, string) error { return nil }); err != nil || f.terminateCalls != 1 {
		t.Fatalf("err %v, terminate calls %d; want one terminate", err, f.terminateCalls)
	}
}

// The platform hands its intents to a provider with this method; every AWS
// provider the registry builds has it.
var (
	_ interface {
		ReplaceWithIntents(context.Context, string, removefirst.Intents) (string, error)
	} = (*managedProvider)(nil)
	_ interface {
		ReplaceWithIntents(context.Context, string, removefirst.Intents) (string, error)
	} = (*queueProvider)(nil)
)
