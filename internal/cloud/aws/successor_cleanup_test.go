// SPDX-License-Identifier: Apache-2.0

package aws

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	sdk "github.com/aws/aws-sdk-go-v2/aws"
	at "github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
	ct "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	et "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/aws/smithy-go"
	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// Detach with a decrement returns the exact original membership without
// necessarily stopping the new instance. Reconcile from the saved record.
func TestReleaseDetachedSuccessor(t *testing.T) {
	for _, tc := range []struct {
		name    string
		unsaved bool
		state   ct.InstanceStateName
		readErr error
		want    error
	}{
		{"no saved ID", true, ct.InstanceStateNameRunning, nil, addfirst.ErrSuccessorUnidentified},
		{"failed update", true, ct.InstanceStateNameRunning, nil, addfirst.ErrSuccessorUnidentified},
		{"running", false, ct.InstanceStateNameRunning, nil, addfirst.ErrSuccessorRemains},
		{"stopped", false, ct.InstanceStateNameStopped, nil, addfirst.ErrSuccessorRemains},
		{"unreadable", false, "", errors.New("provider detail"), addfirst.ErrSuccessorRemains},
		{"terminated", false, ct.InstanceStateNameTerminated, nil, nil},
		{"shutting down", false, ct.InstanceStateNameShuttingDown, nil, nil},
		{"not found", false, "", &smithy.GenericAPIError{Code: "InvalidInstanceID.NotFound"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider, sim := newSuccessorLab(t)
			f := sim.(*successorLab)
			s := createdOnLab(t, provider)
			if tc.unsaved {
				s.Phase = cloud.SuccessorRequested
				s.ProviderID = ""
			}
			if tc.name == "failed update" {
				f.scalingUpdateFixture.out.Update.Status = et.UpdateStatusFailed
			}
			saved, err := json.Marshal(s)
			if err != nil {
				t.Fatal(err)
			}
			g := &f.membershipFixture.group.AutoScalingGroups[0]
			if len(g.Instances) != 2 || sdk.ToString(g.Instances[1].InstanceId) != "i-new" {
				t.Fatal("expected a launch")
			}
			g.Instances = g.Instances[:1]
			g.DesiredCapacity = sdk.Int32(1)
			for range 2 {
				var record cloud.Successor
				if err := json.Unmarshal(saved, &record); err != nil {
					t.Fatal(err)
				}
				ec := &fakeEC2{instanceID: "i-new", states: []ct.InstanceStateName{tc.state}, describeErr: tc.readErr}
				p := &managedProvider{Recycler: NewWithAPI(ec), repairReader: &repairReader{cluster: "training", eks: f, scaling: f}, updater: f, terminator: f}
				err := p.ReleaseSuccessor(t.Context(), record)
				reads := 1
				if tc.unsaved {
					reads = 0
				}
				if !errors.Is(err, tc.want) || (tc.want != nil && !errors.Is(err, cloud.ErrNeedsOperator)) || f.calls != 0 || ec.terminateCalls != 0 || ec.describeCalls != reads {
					t.Fatalf("release=%v reads=%d ASG calls=%d EC2 writes=%d", err, ec.describeCalls, f.calls, ec.terminateCalls)
				}
			}
		})
	}
}

type terminationHistory struct {
	*successorLab
	status        et.UpdateStatus
	listErr       error
	invalidTime   bool
	reads, failAt int
}

func (w *terminationHistory) DescribeNodegroup(ctx context.Context, in *eks.DescribeNodegroupInput, opts ...func(*eks.Options)) (*eks.DescribeNodegroupOutput, error) {
	w.reads++
	if w.failAt == w.reads {
		return nil, errors.New("provider detail")
	}
	return w.successorLab.DescribeNodegroup(ctx, in, opts...)
}

func (w *terminationHistory) ListUpdates(context.Context, *eks.ListUpdatesInput, ...func(*eks.Options)) (*eks.ListUpdatesOutput, error) {
	return &eks.ListUpdatesOutput{UpdateIds: []string{"update-1", "update-2"}}, w.listErr
}

func (w *terminationHistory) DescribeUpdate(ctx context.Context, in *eks.DescribeUpdateInput, opts ...func(*eks.Options)) (*eks.DescribeUpdateOutput, error) {
	if sdk.ToString(in.UpdateId) == "update-2" {
		at := sdk.Time(time.Now().Add(-time.Minute))
		if w.invalidTime {
			at = nil
		}
		return &eks.DescribeUpdateOutput{Update: &et.Update{Id: in.UpdateId, CreatedAt: at, Type: et.UpdateTypeConfigUpdate, Status: w.status}}, nil
	}
	return w.scalingUpdateFixture.DescribeUpdate(ctx, in, opts...)
}

func TestEKSSuccessorChecksUpdatesBeforeTermination(t *testing.T) {
	for _, tc := range []struct {
		name         string
		group        et.NodegroupStatus
		update       et.UpdateStatus
		listErr      error
		allow, retry bool
	}{
		{"running", et.NodegroupStatusActive, et.UpdateStatusInProgress, nil, false, true},
		{"updating", et.NodegroupStatusUpdating, et.UpdateStatusSuccessful, nil, false, true},
		{"unknown", et.NodegroupStatusActive, "", nil, false, false},
		{"unknown while updating", et.NodegroupStatusUpdating, "", nil, false, false},
		{"invalid time", et.NodegroupStatusActive, et.UpdateStatusInProgress, nil, false, false},
		{"final read", et.NodegroupStatusActive, et.UpdateStatusSuccessful, nil, false, true},
		{"unreadable", et.NodegroupStatusActive, et.UpdateStatusSuccessful, errors.New("provider detail"), false, true},
		{"degraded", et.NodegroupStatusDegraded, et.UpdateStatusSuccessful, nil, false, false},
		{"deleting", et.NodegroupStatusDeleting, et.UpdateStatusSuccessful, nil, false, false},
		{"complete", et.NodegroupStatusActive, et.UpdateStatusSuccessful, nil, true, false},
	} {
		for _, path := range []string{"replace", "release"} {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				provider, sim := newSuccessorLab(t)
				f := sim.(*successorLab)
				p := provider.(*managedProvider)
				s := createdOnLab(t, p)
				f.groupHistory.group.Status = tc.group
				w := &terminationHistory{successorLab: f, status: tc.update, listErr: tc.listErr, invalidTime: tc.name == "invalid time"}
				if tc.name == "final read" {
					w.failAt = 3
				}
				p.eks = w
				p.updater = w
				var err error
				if path == "replace" {
					err = p.ReplaceWithSuccessor(t.Context(), s)
				} else {
					f.expectedID = "i-new"
					err = p.ReleaseSuccessor(t.Context(), s)
				}
				if errors.Is(err, addfirst.ErrPoolNotAsPlanned) {
					t.Fatalf("operation check reported a changed pool: %v", err)
				}
				if tc.allow {
					if err != nil || f.calls != 1 {
						t.Fatalf("terminate: %v, calls=%d", err, f.calls)
					}
				} else if err == nil || strings.Contains(err.Error(), "provider detail") || f.calls != 0 || errors.Is(err, cloud.ErrNeedsOperator) != (path == "replace" || !tc.retry) || errors.Is(err, addfirst.ErrDeleteUnsent) != (path == "replace") {
					t.Fatalf("refusal: %v, calls=%d", err, f.calls)
				}
				// Both paths say so, and not that an update is running.
				if known := tc.group == et.NodegroupStatusActive || tc.group == et.NodegroupStatusUpdating; !known && !strings.Contains(err.Error(), "EKS nodegroup is not active") {
					t.Fatalf("refusal of a %s nodegroup: %v", tc.group, err)
				}
			})
		}
	}
}

// A matching EC2 answer about an original member says nothing about the
// missing successor. Refuse the saved identity before asking EC2.
func TestReleaseDetachedSuccessorWithOriginalID(t *testing.T) {
	provider, sim := newSuccessorLab(t)
	f := sim.(*successorLab)
	p := provider.(*managedProvider)
	s := createdOnLab(t, p)
	s.ProviderID = "aws:///az/i-pinned"
	g := &f.membershipFixture.group.AutoScalingGroups[0]
	g.Instances = g.Instances[:1]
	g.DesiredCapacity = sdk.Int32(1)
	ec := &fakeEC2{instanceID: "i-pinned", states: []ct.InstanceStateName{ct.InstanceStateNameTerminated}}
	p.Recycler = NewWithAPI(ec)
	err := p.ReleaseSuccessor(t.Context(), s)
	if !errors.Is(err, cloud.ErrNeedsOperator) || errors.Is(err, addfirst.ErrSuccessorRemains) || ec.describeCalls != 0 || ec.terminateCalls != 0 || f.calls != 0 {
		t.Fatalf("release = %v, reads=%d EC2 writes=%d ASG writes=%d", err, ec.describeCalls, ec.terminateCalls, f.calls)
	}
}

func TestReleaseSuccessorAfterLostTerminateResponse(t *testing.T) {
	provider, sim := newSuccessorLab(t)
	f := sim.(*successorLab)
	p := provider.(*managedProvider)
	s := createdOnLab(t, p)
	g := &f.membershipFixture.group.AutoScalingGroups[0]
	g.Instances[1].LifecycleState = at.LifecycleStateTerminating
	g.DesiredCapacity = sdk.Int32(1)
	ec := &fakeEC2{instanceID: "i-new", states: []ct.InstanceStateName{ct.InstanceStateNameShuttingDown}}
	p.Recycler = NewWithAPI(ec)
	err := p.ReleaseSuccessor(t.Context(), s)
	if !errors.Is(err, cloud.ErrNeedsOperator) || f.calls != 0 {
		t.Fatalf("release while terminating: %v, calls %d", err, f.calls)
	}
	g.Instances = g.Instances[:1]
	if err := p.ReleaseSuccessor(t.Context(), s); err != nil || f.calls != 0 || ec.describeCalls != 1 {
		t.Fatalf("after it left: %v calls=%d reads=%d", err, f.calls, ec.describeCalls)
	}
}
