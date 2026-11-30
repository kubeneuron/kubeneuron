// SPDX-License-Identifier: Apache-2.0

package aws

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	sdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling"
	at "github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	et "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

const fixedSizeTag = "kubeneuron.io/fixed-size"

// planSuccessor records the baseline from an already verified EKS backing group.
func planSuccessor(s cloud.Successor, group at.AutoScalingGroup) (cloud.Successor, error) {
	anyZone := s.State["successor_zone"] == string(recoverymode.AnyPoolZone)
	if len(group.AvailabilityZones) > 1 && !anyZone {
		return s, &cloud.PoolRefusal{Code: cloud.PoolMultiZone, Reason: "EKS chooses the zone of a new node in this pool", Action: "use a single-zone node pool, set RemoveFirst in the remediation policy that applies to these nodes, or set replacement.successorZone: AnyPoolZone if workloads on these nodes do not need the original zone"}
	}
	if len(group.AvailabilityZones) == 0 || slices.Contains(group.AvailabilityZones, "") {
		return s, &cloud.PoolRefusal{Code: cloud.HoldUnconfirmed, Reason: "add-first requires a known availability zone"}
	}
	if group.DesiredCapacity == nil || group.MaxSize == nil || *group.DesiredCapacity < 1 {
		return s, &cloud.PoolRefusal{Code: cloud.HoldUnconfirmed, Reason: "group scaling limits are incomplete or desired capacity is below one"}
	}
	if *group.DesiredCapacity >= *group.MaxSize {
		return s, &cloud.PoolRefusal{Code: cloud.PoolAtMaximum, Reason: "no room below maxSize", Action: "provide room for one more node, or set RemoveFirst in the remediation policy that applies to these nodes"}
	}
	var originalZone string
	ids := make([]string, 0, len(group.Instances))
	for _, instance := range group.Instances {
		id := sdk.ToString(instance.InstanceId)
		if id == "" || instance.LifecycleState != at.LifecycleStateInService || !slices.Contains(group.AvailabilityZones, sdk.ToString(instance.AvailabilityZone)) {
			return s, &cloud.PoolRefusal{Code: cloud.HoldUnconfirmed, Reason: "group membership is incomplete or changing"}
		}
		if id == s.Instance {
			originalZone = sdk.ToString(instance.AvailabilityZone)
		}
		ids = append(ids, id)
	}
	slices.Sort(ids)
	if len(slices.Compact(ids)) != int(*group.DesiredCapacity) || len(ids) != int(*group.DesiredCapacity) || !slices.Contains(ids, s.Instance) || sdk.ToString(group.AutoScalingGroupName) == "" || s.Operation == "" {
		return s, &cloud.PoolRefusal{Code: cloud.HoldUnconfirmed, Reason: "group baseline does not confirm the pinned instance and desired membership"}
	}
	s.Pool = sdk.ToString(group.AutoScalingGroupName)
	s.State = map[string]string{"before": strconv.Itoa(len(ids)), "members": strings.Join(ids, ","), "zone": originalZone}
	if anyZone {
		zones := slices.Clone(group.AvailabilityZones)
		slices.Sort(zones)
		s.State["pool_zones"] = strings.Join(zones, ",")
		s.State["successor_zone"] = string(recoverymode.AnyPoolZone)
	}
	s.Phase = cloud.SuccessorPlanned
	return s, nil
}

// CheckAddFirst checks the same read-only baseline used when preparing a plan.
func (p *managedProvider) CheckAddFirst(ctx context.Context, instanceID string) error {
	return p.CheckAddFirstInZone(ctx, instanceID, recoverymode.SameZone, nil)
}

func (p *managedProvider) CheckAddFirstInZone(ctx context.Context, instanceID string, zone recoverymode.SuccessorZone, zones *[]string) error {
	_, err := p.readSuccessorPlanWithZones(ctx, cloud.Successor{Instance: instanceID, Operation: "preflight", State: map[string]string{"successor_zone": string(zone)}}, zones)
	return err
}

func (p *managedProvider) readSuccessorPlan(ctx context.Context, s cloud.Successor) (cloud.Successor, error) {
	return p.readSuccessorPlanWithZones(ctx, s, nil)
}

func (p *managedProvider) readSuccessorPlanWithZones(ctx context.Context, s cloud.Successor, zones *[]string) (cloud.Successor, error) {
	if s.Instance == "" || p.cluster == "" {
		return s, &cloud.PoolRefusal{Code: cloud.HoldUnconfirmed, Reason: "missing pinned instance or configured cluster"}
	}
	membership, err := p.scaling.DescribeAutoScalingInstances(ctx, &autoscaling.DescribeAutoScalingInstancesInput{InstanceIds: []string{s.Instance}})
	if err != nil {
		return s, err
	}
	if membership == nil || sdk.ToString(membership.NextToken) != "" || len(membership.AutoScalingInstances) != 1 || sdk.ToString(membership.AutoScalingInstances[0].InstanceId) != s.Instance {
		return s, &cloud.PoolRefusal{Code: cloud.HoldUnconfirmed, Reason: "no confirmed ASG for pinned instance"}
	}
	name := sdk.ToString(membership.AutoScalingInstances[0].AutoScalingGroupName)
	if name == "" {
		return s, &cloud.PoolRefusal{Code: cloud.HoldUnconfirmed, Reason: "missing ASG name"}
	}
	groups, err := p.scaling.DescribeAutoScalingGroups(ctx, &autoscaling.DescribeAutoScalingGroupsInput{AutoScalingGroupNames: []string{name}, IncludeInstances: sdk.Bool(true)})
	if err != nil {
		return s, err
	}
	if groups == nil || len(groups.AutoScalingGroups) != 1 || sdk.ToString(groups.NextToken) != "" || sdk.ToString(groups.AutoScalingGroups[0].AutoScalingGroupName) != name {
		return s, &cloud.PoolRefusal{Code: cloud.HoldUnconfirmed, Reason: "ASG identity is unconfirmed"}
	}
	group := groups.AutoScalingGroups[0]
	var nodegroup string
	for _, tag := range group.Tags {
		if sdk.ToString(tag.Key) == "eks:nodegroup-name" {
			nodegroup = sdk.ToString(tag.Value)
		}
	}
	if nodegroup == "" {
		return s, &cloud.PoolRefusal{Code: cloud.HoldUnconfirmed, Reason: "missing EKS managed nodegroup identity"}
	}
	// The tag is a discovery hint. Only EKS can confirm the backing ASG.
	out, err := p.eks.DescribeNodegroup(ctx, &eks.DescribeNodegroupInput{ClusterName: &p.cluster, NodegroupName: &nodegroup})
	if err != nil {
		return s, err
	}
	if out == nil || out.Nodegroup == nil {
		return s, &cloud.PoolRefusal{Code: cloud.HoldUnconfirmed, Reason: "missing EKS nodegroup"}
	}
	ng := out.Nodegroup
	if sdk.ToString(ng.ClusterName) != p.cluster || sdk.ToString(ng.NodegroupName) != nodegroup || ng.Status != et.NodegroupStatusActive || ng.Resources == nil || len(ng.Resources.AutoScalingGroups) != 1 || sdk.ToString(ng.Resources.AutoScalingGroups[0].Name) != name {
		return s, &cloud.PoolRefusal{Code: cloud.HoldUnconfirmed, Reason: "EKS must confirm exactly one backing ASG for the active nodegroup"}
	}
	if zones != nil {
		*zones = slices.Clone(group.AvailabilityZones)
		slices.Sort(*zones)
	}
	if p.checkAutoscalerGroup == nil {
		return s, &cloud.PoolRefusal{Code: cloud.HoldUnconfirmed, Reason: "Cluster Autoscaler status reader unavailable"}
	}
	managed, err := p.checkAutoscalerGroup(ctx, name)
	if err != nil {
		return s, fmt.Errorf("%w: could not confirm Cluster Autoscaler status: %w", cloud.ErrAddFirstUnavailable, err)
	}
	if managed {
		return s, &cloud.PoolRefusal{Code: cloud.PoolAutoscaled, Reason: "node group is managed by Cluster Autoscaler", Action: "use a single-zone node group outside Cluster Autoscaler management, or set RemoveFirst in the remediation policy that applies to these nodes"}
	}
	if ng.Tags[fixedSizeTag] != "true" {
		return s, &cloud.PoolRefusal{Code: cloud.PoolFixedSizeUndeclared, Reason: "EKS does not say whether an autoscaler manages this node group", Action: "tag the node group kubeneuron.io/fixed-size=true if nothing else changes its size, or set RemoveFirst in the remediation policy that applies to these nodes"}
	}
	// Names can be reused after deletion. Pin both resource generations before
	// handing a plan to the controller for persistence.
	asgARN := sdk.ToString(group.AutoScalingGroupARN)
	nodegroupARN := sdk.ToString(ng.NodegroupArn)
	if asgARN == "" || nodegroupARN == "" {
		return s, &cloud.PoolRefusal{Code: cloud.HoldUnconfirmed, Reason: "EKS or ASG resource identity is missing"}
	}
	plan, err := planSuccessor(s, group)
	if err == nil {
		plan.State["nodegroup"] = nodegroup
		plan.State["cluster"] = p.cluster
		plan.State["asg_arn"] = asgARN
		plan.State["nodegroup_arn"] = nodegroupARN
	}
	return plan, err
}

// verifySuccessorBaseline checks the persisted plan before a fresh scaling request.
// A caller recovering an outstanding update must reconcile that update separately.
func (p *managedProvider) verifySuccessorBaseline(ctx context.Context, saved cloud.Successor) error {
	current, err := p.readSuccessorPlan(ctx, saved)
	if errors.Is(err, cloud.ErrAddFirstUnavailable) {
		return fmt.Errorf("%w: cannot confirm persisted EKS scaling plan: %v", cloud.ErrNeedsOperator, err)
	}
	if err != nil {
		return err
	}
	if saved.Phase != cloud.SuccessorPlanned || saved.Pool != current.Pool || !maps.Equal(saved.State, current.State) {
		return fmt.Errorf("%w: EKS nodegroup identity, zone, desired size or ASG membership changed since planning", cloud.ErrNeedsOperator)
	}
	return nil
}
