// SPDX-License-Identifier: Apache-2.0

package aws

import (
	"context"
	"errors"
	"fmt"
	at "github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
	"slices"
	"strconv"
	"strings"
	"time"

	sdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling"
	et "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/aws/smithy-go"
	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/mutation"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

type instanceTerminator interface {
	TerminateInstanceInAutoScalingGroup(context.Context, *autoscaling.TerminateInstanceInAutoScalingGroupInput, ...func(*autoscaling.Options)) (*autoscaling.TerminateInstanceInAutoScalingGroupOutput, error)
}

// terminatePinned sends a single decrement for an instance already verified by
// the caller. The API has no client token to replay an ambiguous response.
func terminatePinned(ctx context.Context, client instanceTerminator, instance string) error {
	if instance == "" {
		return fmt.Errorf("%w: missing pinned EC2 instance", cloud.ErrNeedsOperator)
	}
	out, err := client.TerminateInstanceInAutoScalingGroup(ctx, &autoscaling.TerminateInstanceInAutoScalingGroupInput{InstanceId: &instance, ShouldDecrementDesiredCapacity: sdk.Bool(true)}, func(o *autoscaling.Options) { o.Retryer = sdk.NopRetryer{} })
	if err != nil {
		if accessDenied(err) {
			return &mutation.Failure{Reason: "autoscaling:TerminateInstanceInAutoScalingGroup denied; group may retain one extra instance", Cause: errors.Join(cloud.ErrNeedsOperator, err)}
		}
		return &mutation.Failure{Reason: "termination of the pinned instance has an unconfirmed outcome", Cause: errors.Join(cloud.ErrNeedsOperator, err)}
	}
	if out == nil || out.Activity == nil || sdk.ToString(out.Activity.ActivityId) == "" {
		return fmt.Errorf("%w: missing activity ID for termination of %s", cloud.ErrNeedsOperator, instance)
	}
	return nil
}

// accessDenied reports whether the Auto Scaling API answered with access
// denied.
func accessDenied(err error) bool {
	var api smithy.APIError
	return errors.As(err, &api) && (api.ErrorCode() == "AccessDenied" || api.ErrorCode() == "AccessDeniedException")
}

// ReplaceWithSuccessor revalidates the persisted successor before removing the
// old instance. The caller has completed its workload handoff before this call.
func (p *managedProvider) ReplaceWithSuccessor(ctx context.Context, s cloud.Successor) error {
	return p.ReplaceWithSuccessorIntents(ctx, s, addfirst.Intents{})
}

// ReplaceWithSuccessorIntents is ReplaceWithSuccessor that tells
// intents.Found GroupUnlisted when the group already lists the successor in
// place of the pinned instance and no terminate is sent: an instance can
// leave its group and still run, so that is not taken as gone (see
// PinnedInstanceState). A terminate answered with access denied is told
// TerminateDenied, with the error returned as before.
func (p *managedProvider) ReplaceWithSuccessorIntents(ctx context.Context, s cloud.Successor, intents addfirst.Intents) error {
	if s.Phase == cloud.SuccessorCreated {
		group, err := p.successorGroup(ctx, s)
		if err != nil {
			return err
		}
		if replacementSettled(s, group) {
			if intents.Found != nil {
				intents.Found(addfirst.GroupUnlisted)
			}
			return nil
		}
	}
	if err := p.confirmCreatedSuccessor(ctx, s); err != nil {
		return err
	}
	if err := p.checkTerminationUpdates(ctx, s); err != nil {
		return errors.Join(cloud.ErrNeedsOperator, addfirst.ErrDeleteUnsent, err)
	}
	err := terminatePinned(ctx, p.terminator, s.Instance)
	intents.TellSent(err)
	if accessDenied(err) && intents.Found != nil {
		// The caller reads from the group whether the replacement is done
		// all the same: a denied terminate is told so it is not called removed.
		intents.Found(addfirst.TerminateDenied)
	}
	return err
}

// ReleaseSuccessor reconciles an abandoned replacement from its persisted phase.
func (p *managedProvider) ReleaseSuccessor(ctx context.Context, s cloud.Successor) error {
	if s.UnrequestedPlan() {
		return nil
	}
	switch s.Phase {
	case cloud.SuccessorRequested:
		return p.releaseRequestedSuccessor(ctx, s)
	case cloud.SuccessorCreated:
		return p.releaseCreatedSuccessor(ctx, s)
	case cloud.SuccessorPlanned:
		return fmt.Errorf("%w: a scale-up may have reached EKS before its update ID was saved; inspect the nodegroup and ASG", cloud.ErrNeedsOperator)
	default:
		return fmt.Errorf("%w: unknown EKS successor phase %q", cloud.ErrNeedsOperator, s.Phase)
	}
}

// releaseCreatedSuccessor removes the extra instance when the handoff is abandoned.
func (p *managedProvider) releaseCreatedSuccessor(ctx context.Context, s cloud.Successor) error {
	if s.Phase == cloud.SuccessorCreated {
		group, err := p.successorGroup(ctx, s)
		if err != nil {
			return err
		}
		if settledMembership(s, group, strings.Split(s.State["members"], ",")) {
			// Detaching a machine with a decrement restores the planned group
			// without stopping the machine. Read the saved successor itself.
			id, err := p.InstanceID(s.ProviderID)
			if err != nil || slices.Contains(strings.Split(s.State["members"], ","), id) {
				return fmt.Errorf("%w: invalid identity for the missing successor", cloud.ErrNeedsOperator)
			}
			state, err := p.PinnedInstanceState(ctx, cloud.Successor{Instance: id})
			if err != nil {
				return &mutation.Failure{Reason: "aws: could not confirm deletion of the successor", Cause: errors.Join(cloud.ErrNeedsOperator, addfirst.ErrSuccessorRemains, err)}
			}
			if state != addfirst.Terminated {
				return fmt.Errorf("%w: %w", cloud.ErrNeedsOperator, addfirst.ErrSuccessorRemains)
			}
			return nil
		}
		switch replacementObservation(s, group) {
		case addfirst.Settled:
			return fmt.Errorf("%w: %w: the group no longer lists pinned instance %s, and successor %s serves in its place", cloud.ErrNeedsOperator, addfirst.ErrOldInstanceGone, s.Instance, s.ProviderID)
		case addfirst.Deleting:
			return fmt.Errorf("%w: pinned instance %s is listed as terminating or terminated, or is listed in service with the desired capacity back at the size before the successor was added. KubeNeuron sent no termination request for successor %s in this call", cloud.ErrNeedsOperator, s.Instance, s.ProviderID)
		}
	}
	if err := p.confirmCreatedSuccessor(ctx, s); err != nil {
		return err
	}
	id, err := p.InstanceID(s.ProviderID)
	if err != nil || id == s.Instance {
		return fmt.Errorf("%w: invalid successor identity for release", cloud.ErrNeedsOperator)
	}
	if err := p.checkTerminationUpdates(ctx, s); err != nil {
		return err
	}
	return terminatePinned(ctx, p.terminator, id)
}

// An EKS update can precede any visible ASG activity. Check both the
// nodegroup and its update history before either decrement. A completed
// change within the repair observation window is not a running update.
func (p *managedProvider) checkTerminationUpdates(ctx context.Context, s cloud.Successor) error {
	ng, err := p.successorNodegroup(ctx, s)
	if err != nil {
		return &mutation.Failure{Reason: "aws: reading the EKS nodegroup before termination failed", Cause: err}
	}
	if ng.Status != et.NodegroupStatusActive && ng.Status != et.NodegroupStatusUpdating {
		return fmt.Errorf("%w: EKS nodegroup is not active", cloud.ErrNeedsOperator)
	}
	_, err = checkUpdateHistory(ctx, p.eks, p.updates, p.cluster, s.State["nodegroup"], time.Now())
	var hold *cloud.RecoveryHold
	var read *readError
	held := errors.As(err, &hold)
	switch {
	case err == nil || (held && hold.Code == cloud.HoldRecentChange):
		if ng.Status == et.NodegroupStatusActive {
			return nil
		}
		return errors.New("aws: the EKS nodegroup is updating")
	case errors.As(err, &read), held && hold.Code == cloud.HoldUpdateRunning:
		// Cleanup retries these. Replacement marks every refusal as unsent.
	default:
		err = errors.Join(cloud.ErrNeedsOperator, err)
	}
	return &mutation.Failure{Reason: "aws: could not confirm that no EKS update is running", Cause: err}
}

func (p *managedProvider) confirmCreatedSuccessor(ctx context.Context, s cloud.Successor) error {
	if s.Phase != cloud.SuccessorCreated || s.Instance == "" || s.ProviderID == "" {
		return fmt.Errorf("%w: replacement requires a pinned instance and a created successor", cloud.ErrNeedsOperator)
	}
	requested := s
	requested.Phase = cloud.SuccessorRequested
	requested.ProviderID = ""
	current, err := p.observeSuccessor(ctx, requested)
	if err != nil {
		return err
	}
	if current.Phase != cloud.SuccessorCreated || current.ProviderID != s.ProviderID {
		return fmt.Errorf("%w: current ASG launch does not confirm the persisted successor", cloud.ErrNeedsOperator)
	}
	return nil
}

// replacementSettled recognizes the exact post-decrement membership after restart.
func replacementSettled(s cloud.Successor, g at.AutoScalingGroup) bool {
	newID := successorMember(s, g)
	if newID == "" || newID == s.Instance {
		return false
	}
	expected := strings.Split(s.State["members"], ",")
	old := slices.Index(expected, s.Instance)
	if old < 0 || slices.Contains(expected, newID) {
		return false
	}
	expected[old] = newID
	return settledMembership(s, g, expected)
}

// successorMember is the group's instance that the successor's providerID
// names, or "".
func successorMember(s cloud.Successor, g at.AutoScalingGroup) string {
	for _, member := range g.Instances {
		id := sdk.ToString(member.InstanceId)
		if s.ProviderID == "aws:///"+sdk.ToString(member.AvailabilityZone)+"/"+id {
			return id
		}
	}
	return ""
}

func settledMembership(s cloud.Successor, g at.AutoScalingGroup, expected []string) bool {
	return membershipAt(s, g, expected, s.State["before"])
}

// membershipAt is the planned group at the desired capacity, with exactly
// the expected members, each in service in a zone of the plan.
func membershipAt(s cloud.Successor, g at.AutoScalingGroup, expected []string, desired string) bool {
	zones := plannedZones(s)
	if !samePoolZones(zones, g.AvailabilityZones) || sdk.ToString(g.AutoScalingGroupName) != s.Pool || s.State["asg_arn"] == "" || sdk.ToString(g.AutoScalingGroupARN) != s.State["asg_arn"] || g.DesiredCapacity == nil || strconv.Itoa(int(*g.DesiredCapacity)) != desired {
		return false
	}
	if len(expected) != int(*g.DesiredCapacity) || !slices.Contains(strings.Split(s.State["members"], ","), s.Instance) || s.Instance == "" {
		return false
	}
	actual := make([]string, 0, len(g.Instances))
	for _, member := range g.Instances {
		if member.LifecycleState != at.LifecycleStateInService || !slices.Contains(zones, sdk.ToString(member.AvailabilityZone)) {
			return false
		}
		actual = append(actual, sdk.ToString(member.InstanceId))
	}
	slices.Sort(actual)
	slices.Sort(expected)
	return slices.Equal(actual, expected)
}

// releaseRequestedSuccessor reconciles a recorded scale-up before cleanup.
// Until the update has finished, unchanged membership cannot settle the request.
func (p *managedProvider) releaseRequestedSuccessor(ctx context.Context, s cloud.Successor) error {
	update, err := p.recordedScalingUpdate(ctx, s)
	if err != nil {
		return err
	}
	switch update.Status {
	case et.UpdateStatusInProgress:
		return fmt.Errorf("EKS scaling update %s is still in progress", s.State["update"])
	case et.UpdateStatusSuccessful, et.UpdateStatusFailed:
	default:
		return fmt.Errorf("%w: cannot release after EKS update status %q", cloud.ErrNeedsOperator, update.Status)
	}
	group, err := p.successorGroup(ctx, s)
	if err != nil {
		return err
	}
	if settledMembership(s, group, strings.Split(s.State["members"], ",")) {
		// No saved identity lets us exclude a launch followed by a detach.
		return fmt.Errorf("%w: %w", cloud.ErrNeedsOperator, addfirst.ErrSuccessorUnidentified)
	}
	if update.Status == et.UpdateStatusSuccessful {
		created, err := p.observeSuccessor(ctx, s)
		if errors.Is(err, cloud.ErrReplacementCapacity) {
			return fmt.Errorf("%w: ASG %s still has increased desired capacity after a failed launch; inspect pending launches before restoring desired to %s", cloud.ErrNeedsOperator, s.Pool, s.State["before"])
		}
		if err != nil {
			return err
		}
		if created.Phase == cloud.SuccessorRequested {
			return fmt.Errorf("waiting for the in-progress ASG launch in %s before cleanup", s.Pool)
		}
		if created.Phase == cloud.SuccessorCreated {
			// The controller could not check workloads without a persisted provider ID.
			return fmt.Errorf("%w: successor %s appeared before its identity was saved; check its workloads before removing it", cloud.ErrNeedsOperator, created.ProviderID)
		}
	}
	return fmt.Errorf("%w: scaling update ended without a confirmed successor or restored group", cloud.ErrNeedsOperator)
}
