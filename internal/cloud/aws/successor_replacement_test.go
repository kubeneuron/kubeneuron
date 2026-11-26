// SPDX-License-Identifier: Apache-2.0

package aws

import (
	"testing"
	"time"

	sdk "github.com/aws/aws-sdk-go-v2/aws"
	at "github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// The observation follows the ASG from the grown group to the replaced one,
// without the pinned instance's Node and without a write.
func TestObserveSuccessorReplacementFollowsTheTermination(t *testing.T) {
	for _, tc := range []struct {
		name  string
		shape func(g *at.AutoScalingGroup)
		want  addfirst.Observation
	}{
		{"grown, both in service", func(*at.AutoScalingGroup) {}, addfirst.Untouched},
		{"pinned instance terminating", func(g *at.AutoScalingGroup) {
			g.Instances[0].LifecycleState = at.LifecycleStateTerminating
			g.DesiredCapacity = sdk.Int32(1)
		}, addfirst.Deleting},
		{"termination accepted, state not shown yet", func(g *at.AutoScalingGroup) { g.DesiredCapacity = sdk.Int32(1) }, addfirst.Deleting},
		{"replaced", func(g *at.AutoScalingGroup) {
			g.Instances = g.Instances[1:]
			g.DesiredCapacity = sdk.Int32(1)
		}, addfirst.Settled},
		{"pinned instance gone, size not back", func(g *at.AutoScalingGroup) { g.Instances = g.Instances[1:] }, addfirst.Unknown},
		{"successor not in service", func(g *at.AutoScalingGroup) { g.Instances[1].LifecycleState = at.LifecycleStateStandby }, addfirst.Unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider, simulated := newSuccessorLab(t)
			f := simulated.(*successorLab)
			s := createdOnLab(t, provider)
			tc.shape(&f.membershipFixture.group.AutoScalingGroups[0])
			observer := provider.(addfirst.Observer)
			got, err := observer.ObserveSuccessorReplacement(t.Context(), s)
			if err != nil || got != tc.want {
				t.Fatalf("observation = %q, %v; want %q", got, err, tc.want)
			}
			if f.calls != 0 || f.Requests() != 1 {
				t.Fatalf("observing wrote: terminations=%d requests=%d", f.calls, f.Requests())
			}
		})
	}
}

// createdOnLab brings the lab's operation to a created successor.
func createdOnLab(t *testing.T, provider cloud.SuccessorProvider) cloud.Successor {
	t.Helper()
	s, err := provider.PrepareSuccessor(t.Context(), cloud.Successor{Instance: "i-pinned", Operation: "observed"})
	if err != nil {
		t.Fatal(err)
	}
	s.RequestedAt = time.Now().UTC()
	for range 3 {
		if s, err = provider.PrepareSuccessor(t.Context(), s); err != nil || s.Phase == cloud.SuccessorCreated {
			break
		}
	}
	if err != nil || s.Phase != cloud.SuccessorCreated {
		t.Fatalf("prepare = %+v, %v", s, err)
	}
	return s
}
