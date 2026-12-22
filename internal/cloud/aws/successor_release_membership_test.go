// SPDX-License-Identifier: Apache-2.0

package aws

import (
	"errors"
	"strings"
	"testing"
	"time"

	sdk "github.com/aws/aws-sdk-go-v2/aws"
	at "github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// A cancelled replacement ends the added instance only while the same group
// read lists every instance the plan saved, in service, and the added one.
func TestReleaseKeepsTheAddedInstanceWhenAnOriginalIsMissing(t *testing.T) {
	in := at.LifecycleStateInService
	for _, tc := range []struct {
		name    string
		phase   cloud.SuccessorPhase
		desired int32
		members map[string]at.LifecycleState
		ends    int
	}{
		{"control: all originals", cloud.SuccessorCreated, 4, map[string]at.LifecycleState{"i-pinned": in, "i-b": in, "i-c": in, "i-new": in}, 1},
		{"created, another original gone", cloud.SuccessorCreated, 4, map[string]at.LifecycleState{"i-pinned": in, "i-c": in, "i-new": in}, 0},
		{"created, another original gone with a decrement", cloud.SuccessorCreated, 3, map[string]at.LifecycleState{"i-pinned": in, "i-c": in, "i-new": in}, 0},
		{"created, another original terminating", cloud.SuccessorCreated, 4, map[string]at.LifecycleState{"i-pinned": in, "i-b": at.LifecycleStateTerminating, "i-c": in, "i-new": in}, 0},
		{"created, another original replaced by the group", cloud.SuccessorCreated, 4, map[string]at.LifecycleState{"i-pinned": in, "i-c": in, "i-d": in, "i-new": in}, 0},
		{"created, pinned terminating", cloud.SuccessorCreated, 3, map[string]at.LifecycleState{"i-pinned": at.LifecycleStateTerminating, "i-b": in, "i-c": in, "i-new": in}, 0},
		{"created, pinned terminated, size still raised", cloud.SuccessorCreated, 4, map[string]at.LifecycleState{"i-pinned": at.LifecycleStateTerminated, "i-b": in, "i-c": in, "i-new": in}, 0},
		{"created, size back, added one terminating", cloud.SuccessorCreated, 3, map[string]at.LifecycleState{"i-pinned": in, "i-b": in, "i-c": in, "i-new": at.LifecycleStateTerminating}, 0},
		{"created, size back, added one terminated", cloud.SuccessorCreated, 3, map[string]at.LifecycleState{"i-pinned": in, "i-b": in, "i-c": in, "i-new": at.LifecycleStateTerminated}, 0},
		{"created, pinned gone", cloud.SuccessorCreated, 4, map[string]at.LifecycleState{"i-b": in, "i-c": in, "i-new": in}, 0},
		{"created, pinned gone with a decrement", cloud.SuccessorCreated, 3, map[string]at.LifecycleState{"i-b": in, "i-c": in, "i-new": in}, 0},
		{"created, pinned and another gone", cloud.SuccessorCreated, 4, map[string]at.LifecycleState{"i-c": in, "i-new": in}, 0},
		{"requested, all originals", cloud.SuccessorRequested, 4, map[string]at.LifecycleState{"i-pinned": in, "i-b": in, "i-c": in, "i-new": in}, 0},
		{"requested, another original gone", cloud.SuccessorRequested, 4, map[string]at.LifecycleState{"i-pinned": in, "i-c": in, "i-new": in}, 0},
		{"requested, another original gone, new one pending", cloud.SuccessorRequested, 4, map[string]at.LifecycleState{"i-pinned": in, "i-c": in, "i-new": at.LifecycleStatePending}, 0},
		{"requested, pinned gone", cloud.SuccessorRequested, 4, map[string]at.LifecycleState{"i-b": in, "i-c": in, "i-new": in}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider, simulated := newSuccessorLab(t)
			f := simulated.(*successorLab)
			f.expectedID = "i-new"
			s, err := provider.PrepareSuccessor(t.Context(), cloud.Successor{Instance: "i-pinned", Operation: "cancelled"})
			if err != nil {
				t.Fatal(err)
			}
			s.RequestedAt = time.Now().UTC()
			if s, err = provider.PrepareSuccessor(t.Context(), s); err != nil || s.Phase != cloud.SuccessorRequested {
				t.Fatalf("request = %+v, %v", s, err)
			}
			// The lab's group has one instance; make the plan one of three.
			s.State["members"], s.State["before"] = "i-b,i-c,i-pinned", "3"
			f.scalingUpdateFixture.out.Update.Params[0].Value = sdk.String("4")
			f.launchActivityPages[""].Activities[0].Cause = sdk.String("changing the desired capacity from 3 to 4")
			if tc.phase == cloud.SuccessorCreated {
				s.Phase, s.ProviderID = cloud.SuccessorCreated, "aws:///az/i-new"
			}
			g := &f.membershipFixture.group.AutoScalingGroups[0]
			g.DesiredCapacity, g.MaxSize, g.Instances = sdk.Int32(tc.desired), sdk.Int32(4), nil
			for id, state := range tc.members {
				g.Instances = append(g.Instances, at.Instance{InstanceId: sdk.String(id), AvailabilityZone: sdk.String("az"), LifecycleState: state})
			}
			err = provider.ReleaseSuccessor(t.Context(), s)
			if f.calls != tc.ends || (tc.ends == 1) != (err == nil) || (tc.ends == 0 && !errors.Is(err, cloud.ErrNeedsOperator)) {
				t.Fatalf("release = %v; terminations = %d, want %d and needs-operator when nothing is ended", err, f.calls, tc.ends)
			}
			// The check groups these states together, so the text names them all.
			switch tc.name {
			case "created, pinned terminating", "created, another original gone with a decrement",
				"created, pinned terminated, size still raised", "created, size back, added one terminating", "created, size back, added one terminated":
				const want = "pinned instance i-pinned is listed as terminating or terminated, or is listed in service with the desired capacity back at the size before the successor was added. KubeNeuron sent no termination request for successor aws:///az/i-new in this call"
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("release = %v, want %q", err, want)
				}
			}
		})
	}
}
