// SPDX-License-Identifier: Apache-2.0

package gcp

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/capacityreason"
	"github.com/kubeneuron/kubeneuron/internal/cloud/mutation"
	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// State keys of a GCP successor operation. The plan records the pool's group,
// size and members, the size GKE had on record, and the resize operations it
// already had; the request adds the name of the GKE operation that grew it; a
// release adds the name of a new member it found leaving, and that of the
// operation if the request's answer was lost. Nothing is written into Google
// Cloud to mark the operation.
const (
	stateGroup              = "group"
	stateSize               = removefirst.StateSize
	stateMembers            = "members"
	stateSeen               = "seen"
	stateOperation          = "operation"
	stateRecorded           = "recorded"
	stateResizeAcknowledged = "resize_acknowledged"
	stateLeaving            = "leaving"
)

var (
	_ cloud.SuccessorProvider  = (*Provider)(nil)
	_ addfirst.IntentsReplacer = (*Provider)(nil)
)

// CheckAddFirst allows a fixed-size node pool in one zone of GKE Standard: a
// size set through GKE applies to every zone, and an autoscaled pool's size
// is the autoscaler's.
func (p *Provider) CheckAddFirst(ctx context.Context, instanceID string) error {
	return p.CheckAddFirstInZone(ctx, instanceID, recoverymode.SameZone, nil)
}

func (p *Provider) CheckAddFirstInZone(ctx context.Context, instanceID string, zone recoverymode.SuccessorZone, _ *[]string) error {
	t, c, err := p.resolve(ctx, instanceID)
	if err != nil {
		return err
	}
	return addFirstRefusal(t.pool, c, zone)
}

func addFirstRefusal(pl nodePool, c cluster, zone recoverymode.SuccessorZone) error {
	switch {
	case c.Autopilot:
		return &cloud.PoolRefusal{Code: cloud.PoolAutopilot, Reason: "GKE Autopilot manages its nodes; KubeNeuron only observes them"}
	case pl.Autoscaling:
		return &cloud.PoolRefusal{Code: cloud.PoolAutoscaled, Reason: fmt.Sprintf("node pool %s is under the cluster autoscaler, which owns its size", pl.Name)}
	case len(pl.Groups) != 1:
		reason := "add-first would add a node in every zone of this pool"
		if zone == recoverymode.AnyPoolZone {
			reason += "; replacement.successorZone: AnyPoolZone does not change this on GKE"
		}
		return &cloud.PoolRefusal{Code: cloud.PoolMultiZone, Reason: reason, Action: "use a single-zone node pool, or set RemoveFirst in the remediation policy that applies to these nodes"}
	}
	return nil
}

// PrepareSuccessor moves an add-first operation on by one phase; see
// cloud.SuccessorProvider.
func (p *Provider) PrepareSuccessor(ctx context.Context, s cloud.Successor) (cloud.Successor, error) {
	if s.UnrequestedPlan() {
		return s, fmt.Errorf("%w: planned successor has no RequestedAt", cloud.ErrNeedsOperator)
	}
	switch s.Phase {
	case "":
		return p.planSuccessor(ctx, s)
	case cloud.SuccessorPlanned:
		return p.requestSuccessor(ctx, s)
	case cloud.SuccessorRequested:
		return p.settleSuccessor(ctx, s)
	case cloud.SuccessorCreated:
		return s, nil
	}
	return s, fmt.Errorf("gcp: unknown successor phase %q", s.Phase)
}

func (p *Provider) planSuccessor(ctx context.Context, s cloud.Successor) (cloud.Successor, error) {
	t, c, err := p.resolve(ctx, s.Instance)
	if err != nil {
		return s, err
	}
	if err := addFirstRefusal(t.pool, c, recoverymode.SameZone); err != nil {
		return s, err
	}
	ops, err := p.api.Operations(ctx)
	if err != nil {
		return s, &mutation.Failure{Reason: "gcp: listing GKE operations failed", Cause: err}
	}
	if op, ok := p.running(ops, t.pool.Name); ok {
		return s, fmt.Errorf("gcp: node pool %s has GKE operation %s running (%s); waiting", t.pool.Name, op.Name, op.Type)
	}
	g, err := p.api.Group(ctx, t.group)
	if err != nil {
		return s, fmt.Errorf("gcp: reading instance group %s: %w", t.group.name, err)
	}
	if !g.Stable {
		return s, fmt.Errorf("gcp: instance group %s of node pool %s is still changing; waiting", t.group.name, t.pool.Name)
	}
	// The plan's members are what a release later tells the new one from.
	if len(t.members) != int(g.TargetSize) {
		return s, fmt.Errorf("gcp: instance group %s of node pool %s lists %d members at size %d; waiting", t.group.name, t.pool.Name, len(t.members), g.TargetSize)
	}
	s.Pool, s.Phase = t.pool.Name, cloud.SuccessorPlanned
	s.State = map[string]string{
		stateGroup:    t.group.url(),
		stateSize:     strconv.Itoa(int(g.TargetSize)),
		stateMembers:  strings.Join(memberNames(t.members), ","),
		stateSeen:     strings.Join(p.resizes(ops, t.pool.Name), ","),
		stateRecorded: strconv.Itoa(int(t.pool.InitialNodeCount)),
	}
	return s, nil
}

// requestSuccessor grows the pool by one through GKE, if it is still as
// planned. A retry after a lost answer finds the resize that request started
// — one the plan had not seen — and does not send another.
func (p *Provider) requestSuccessor(ctx context.Context, s cloud.Successor) (cloud.Successor, error) {
	pl, g, members, err := p.successorPool(ctx, s)
	if err != nil {
		return s, err
	}
	ops, err := p.api.Operations(ctx)
	if err != nil {
		return s, &mutation.Failure{Reason: "gcp: listing GKE operations failed", Cause: err}
	}
	gr, err := p.api.Group(ctx, g)
	if err != nil {
		return s, fmt.Errorf("gcp: reading instance group %s: %w", g.name, err)
	}
	before, planned, err := plannedPool(s)
	if err != nil {
		return s, err
	}
	mine, err := p.ownResize(s, ops)
	if err != nil {
		return s, err
	}
	if mine != "" {
		if gr.TargetSize != before+1 {
			return s, resizedSincePlan(s, mine)
		}
		s.Phase, s.State = cloud.SuccessorRequested, withState(s.State, stateOperation, mine)
		return s, nil
	}
	if op, ok := p.running(ops, pl.Name); ok {
		return s, fmt.Errorf("gcp: node pool %s has GKE operation %s running (%s); waiting", pl.Name, op.Name, op.Type)
	}
	c, err := p.api.Cluster(ctx)
	if err != nil {
		return s, fmt.Errorf("gcp: reading GKE cluster %s: %w", p.cluster, err)
	}
	if err := addFirstRefusal(pl, c, recoverymode.SameZone); err != nil {
		return s, err
	}
	if gr.TargetSize != before || !slices.Equal(memberNames(members), planned) {
		return s, &cloud.PoolRefusal{Code: cloud.HoldUnconfirmed, Reason: fmt.Sprintf("node pool %s changed since the successor was planned (%d members at size %d, planned %d at %d)",
			pl.Name, len(members), gr.TargetSize, len(planned), before)}
	}
	name, err := p.api.SetPoolSize(ctx, pl.Name, before+1)
	if err != nil {
		err = &mutation.Failure{Reason: fmt.Sprintf("gcp: growing node pool %s for a successor failed", pl.Name), Cause: err}
		if failure := capacityFailure(err); failure != nil {
			return s, failure
		}
		return s, err
	}
	s.Phase, s.State = cloud.SuccessorRequested, withState(s.State, stateOperation, name)
	// A retry can also save an operation by matching its time. Only a
	// direct answer identifies the running resize we can safely cancel.
	if name != "" {
		s.State[stateResizeAcknowledged] = "true"
	}
	return s, nil
}

// settleSuccessor names the successor once the pool's group lists exactly one
// member that was not there at the plan, and it runs.
func (p *Provider) settleSuccessor(ctx context.Context, s cloud.Successor) (cloud.Successor, error) {
	pl, g, members, err := p.successorPool(ctx, s)
	if err != nil {
		return s, err
	}
	op, err := p.api.Operation(ctx, s.State[stateOperation])
	if err != nil && !errors.Is(err, errNoOperation) {
		return s, fmt.Errorf("gcp: reading GKE operation %s: %w", s.State[stateOperation], err)
	}
	added, err := addedMembers(s, members)
	if err != nil {
		return s, err
	}
	if op.Status == opDone && op.Error != "" && len(added) == 0 {
		var err error = &mutation.Failure{Reason: fmt.Sprintf("gcp: growing node pool %s failed", pl.Name), Cause: errors.New(op.Error)}
		if op.ErrorCode == codes.ResourceExhausted {
			err = &capacityreason.Failure{Reason: capacityreason.Unspecified, Cause: err}
		}
		return s, err
	}
	switch len(added) {
	case 0:
		return s, nil // still growing
	case 1:
	default:
		return s, fmt.Errorf("gcp: node pool %s has %d members that were not there at the plan of operation %s, not one: %w", pl.Name, len(added), s.Operation, cloud.ErrNeedsOperator)
	}
	m := added[0]
	if name := s.State[stateLeaving]; name != "" && m.Name != name {
		return s, fmt.Errorf("gcp: node pool %s has new member %s, and operation %s had %s, which was leaving: %w", pl.Name, m.Name, s.Operation, name, cloud.ErrNeedsOperator)
	}
	if index := slices.IndexFunc(m.Errors, capacityCode); index >= 0 {
		failure := &capacityreason.Failure{Reason: CapacityReason(m.Errors[index]), Cause: fmt.Errorf("gcp: node pool %s could not create instance %s (%s)", pl.Name, m.Name, strings.Join(m.Errors, ", "))}
		if failure.Reason == capacityreason.Quota && index < len(m.Messages) {
			failure.Quota = gceQuota(m.Messages[index])
		}
		return s, failure
	}
	if m.Action != "NONE" || m.Status != "RUNNING" {
		return s, nil // still creating
	}
	s.Phase, s.ProviderID = cloud.SuccessorCreated, g.instance(m.Name).providerID()
	return s, nil
}

// ReleaseSuccessor undoes an abandoned operation; see cloud.SuccessorProvider.
// The pool is never shrunk through GKE, which would choose the node: only
// the operation's own new member is deleted, by name. A read that fails is
// returned as it is, to be tried again. Of an operation that may have reached
// GKE, nil needs a read that shows every planned member in the pool and
// staying. Without a saved name, an apparently restored group cannot rule
// out abandonment. A member found leaving is followed by its name, whether
// or not GKE still lists the resize that brought it, and nil needs its
// machine to be gone. A new member that may have run is deleted only as a
// created successor, whose Node the caller has checked: found earlier than
// that, it is returned in an addfirst.SuccessorUnchecked.
func (p *Provider) ReleaseSuccessor(ctx context.Context, s cloud.Successor) error {
	if s.UnrequestedPlan() {
		return nil
	}
	size, _, err := plannedPool(s)
	if err == nil {
		_, err = parseGroup(s.State[stateGroup])
	}
	if err != nil {
		return fmt.Errorf("gcp: successor operation %s cannot be undone: %w: %w", s.Operation, err, cloud.ErrNeedsOperator)
	}
	pl, g, members, err := p.successorPool(ctx, s)
	if err != nil {
		return err
	}
	gr, err := p.api.Group(ctx, g)
	if err != nil {
		return fmt.Errorf("gcp: reading instance group %s: %w", g.name, err)
	}
	ops, err := p.api.Operations(ctx)
	if err != nil {
		return &mutation.Failure{Reason: "gcp: listing GKE operations failed", Cause: err}
	}
	recordedResize := s.State[stateOperation]
	savedResize := recordedResize
	// A recovered name or a record from an older controller does not
	// prove that the resize was ours.
	if s.State[stateResizeAcknowledged] != "true" || s.State[stateLeaving] != "" || s.Phase == cloud.SuccessorCreated {
		savedResize = ""
	}
	mine, err := p.ownResize(s, ops)
	// A resize with no start time blocks growth but is not evidence
	// that someone else changed the pool before the request.
	if errors.Is(err, errUndatedResize) {
		err = nil
	}
	notOurs := errors.Is(err, cloud.ErrAddFirstUnavailable)
	if err != nil && !notOurs {
		return err
	}
	name, err := successorName(s, g)
	if err != nil {
		return fmt.Errorf("gcp: operation %s: %w: %w", s.Operation, err, cloud.ErrNeedsOperator)
	}
	if s.Phase == cloud.SuccessorCreated {
		// Once the pinned instance is gone, or going, the successor is what
		// is left in its place: deleting it too would leave the pool short.
		old, err := parseInstanceID(s.Instance)
		if err != nil {
			return err
		}
		_, listed := memberNamed(members, old.name)
		switch obs := replacementObservation(s, g, gr, members); {
		case obs == addfirst.Settled:
			return fmt.Errorf("gcp: node pool %s no longer lists instance %s of operation %s, and successor %s serves in its place: %w: %w", pl.Name, old.name, s.Operation, s.ProviderID, cloud.ErrNeedsOperator, addfirst.ErrOldInstanceGone)
		case obs == addfirst.Deleting || !listed:
			return fmt.Errorf("gcp: instance %s of operation %s is gone or being deleted from node pool %s, so successor %s stays: %w", old.name, s.Operation, pl.Name, s.ProviderID, cloud.ErrNeedsOperator)
		}
	}
	if err := plannedStay(s, members); err != nil {
		return fmt.Errorf("gcp: node pool %s, operation %s: %w: %w", pl.Name, s.Operation, err, cloud.ErrNeedsOperator)
	}
	switch {
	case mine != "":
		s.State = withState(s.State, stateOperation, mine)
	case name != "":
		// GKE no longer lists the resize; its member is known.
	case notOurs:
		return nil // the request found the pool resized, and sent nothing
	case gr.TargetSize != size || len(members) != int(size):
		return fmt.Errorf("gcp: node pool %s has %d members at size %d, planned %d, and GKE lists no resize of operation %s: %w", pl.Name, len(members), gr.TargetSize, size, s.Operation, cloud.ErrNeedsOperator)
	}
	added, err := addedMembers(s, members)
	if err != nil {
		return err
	}
	switch len(added) {
	case 0:
	case 1:
		// The operation's one new member goes, whether it runs or is still
		// being created (a zone out of GPUs keeps retrying): deleting it by
		// name takes the pool back to its size.
		m := added[0]
		if name != "" && m.Name != name {
			return fmt.Errorf("gcp: node pool %s does not hold just the successor %s of operation %s: %w", pl.Name, name, s.Operation, cloud.ErrNeedsOperator)
		}
		gone := leaving(m)
		if gr.TargetSize != size+1 && (!gone || gr.TargetSize != size) {
			return fmt.Errorf("gcp: member %s of node pool %s stays, operation %s: the group is at size %d, planned %d: %w", m.Name, pl.Name, s.Operation, gr.TargetSize, size, cloud.ErrNeedsOperator)
		}
		if gone {
			s.State = withState(s.State, stateLeaving, m.Name)
			return &addfirst.SuccessorLeaving{Successor: s, Cause: fmt.Errorf("gcp: successor %s is already leaving node pool %s (%s); waiting", m.Name, pl.Name, m.Action)}
		}
		// Check before saving an inferred resize in SuccessorUnchecked.
		// A time match alone must not exempt it on the next pass.
		if !neverRan(m) {
			savedResize = ""
		}
		if err := p.checkDeleteOperations(ops, pl.Name, savedResize); err != nil {
			return err
		}
		if s.Phase != cloud.SuccessorCreated && !neverRan(m) {
			s.Phase, s.ProviderID = cloud.SuccessorCreated, g.instance(m.Name).providerID()
			return &addfirst.SuccessorUnchecked{Successor: s}
		}
		if err := p.api.DeleteInstances(ctx, g, []string{m.Name}, requestID("release", s.Operation, m.Name)); err != nil {
			return &mutation.Failure{Reason: fmt.Sprintf("gcp: deleting successor %s from node pool %s: the result is unknown", m.Name, pl.Name), Cause: errors.Join(cloud.ErrNeedsOperator, err)}
		}
		return nil
	default:
		return fmt.Errorf("gcp: node pool %s has %d members that were not there at the plan of operation %s: %w", pl.Name, len(added), s.Operation, cloud.ErrNeedsOperator)
	}
	// No new member: undone already, or the request may still bring one.
	if mine != "" {
		op, err := p.api.Operation(ctx, mine)
		switch {
		case errors.Is(err, errNoOperation):
			// The group and any saved name are all we have left.
		case err != nil:
			return fmt.Errorf("gcp: reading GKE operation %s: %w", mine, err)
		case op.Name != mine || op.Type != opSetSize || !p.onPool(op, pl.Name):
			return fmt.Errorf("gcp: could not confirm the saved resize: %w", cloud.ErrNeedsOperator)
		case op.Status != opDone && recordedResize == "":
			return fmt.Errorf("gcp: cannot confirm ownership of the running resize: %w", cloud.ErrNeedsOperator)
		case op.Status != opDone:
			return p.checkDeleteOperations([]operation{op}, pl.Name, "")
		}
	}
	if gr.TargetSize != size || int(gr.TargetSize) != len(members) {
		return fmt.Errorf("gcp: instance group %s is at size %d with %d members; a member may still come: %w", g.name, gr.TargetSize, len(members), cloud.ErrNeedsOperator)
	}
	if name == "" {
		// Neither the original size nor a missing resize proves that a
		// machine was never added and then abandoned outside the group.
		return fmt.Errorf("gcp: %w: %w", cloud.ErrNeedsOperator, addfirst.ErrSuccessorUnidentified)
	}
	// A member that was abandoned leaves the list too, and still runs.
	state, err := p.instanceState(ctx, g.instance(name))
	switch {
	case err != nil:
		return &addfirst.SuccessorLeaving{Successor: s, Cause: err}
	case state == addfirst.Terminated:
		return nil
	case state == addfirst.Ending:
		return &addfirst.SuccessorLeaving{Successor: s, Cause: fmt.Errorf("gcp: successor %s left node pool %s and is %s; waiting", name, pl.Name, state)}
	}
	return fmt.Errorf("gcp: successor %s left node pool %s and is %s: %w: %w", name, pl.Name, state, cloud.ErrNeedsOperator, addfirst.ErrSuccessorRemains)
}

// successorName is the name of the operation's new member in g, or "" when
// none was identified: the created one, or one that a release found leaving.
// It is an error when the two differ, or when the created one is not of g's
// project and zone.
func successorName(s cloud.Successor, g groupRef) (string, error) {
	left := s.State[stateLeaving]
	if s.Phase != cloud.SuccessorCreated {
		return left, nil
	}
	in, err := parseInstance(s.ProviderID)
	switch {
	case err != nil:
		return "", err
	case in != g.instance(in.name):
		return "", fmt.Errorf("successor %s is not of instance group %s in %s/%s", s.ProviderID, g.name, g.project, g.zone)
	case left != "" && left != in.name:
		return "", fmt.Errorf("successor %s is not %s, which was leaving", s.ProviderID, left)
	}
	return in.name, nil
}

// ReplaceWithSuccessor deletes the pinned instance once its successor of the
// same operation is in the pool; the delete leaves the pool at its size
// before the request. Right before it the group must list every planned
// member and the running successor at a size above that: otherwise, or when the
// group is not the pool's any more, no delete is sent, and the error wraps
// addfirst.ErrDeleteUnsent. A read that fails sends none either; it is not
// marked, and the pool is read again. A delete whose result is unknown needs an
// operator: retrying it blindly, or releasing the successor, could leave the
// pool with neither.
func (p *Provider) ReplaceWithSuccessor(ctx context.Context, s cloud.Successor) error {
	return p.ReplaceWithSuccessorIntents(ctx, s, addfirst.Intents{})
}

// ReplaceWithSuccessorIntents is ReplaceWithSuccessor that tells
// intents.Found when it deleted nothing: InstanceGroupUnlisted when the group
// no longer lists the pinned instance and no delete is sent, and
// DeleteRefused, with the error returned as before, when Compute Engine
// refused the delete.
func (p *Provider) ReplaceWithSuccessorIntents(ctx context.Context, s cloud.Successor, intents addfirst.Intents) error {
	pl, g, members, err := p.successorPool(ctx, s)
	if errors.Is(err, cloud.ErrNeedsOperator) {
		// The planned group is not the pool's any more.
		return fmt.Errorf("%w: %w: %w", err, addfirst.ErrPoolNotAsPlanned, addfirst.ErrDeleteUnsent)
	}
	if err != nil {
		return err
	}
	succ, err := parseInstance(s.ProviderID)
	if err != nil || succ.project != g.project || succ.zone != g.zone {
		return fmt.Errorf("gcp: successor %q of operation %s is not in instance group %s: %w: %w", s.ProviderID, s.Operation, g.name, cloud.ErrNeedsOperator, addfirst.ErrDeleteUnsent)
	}
	if _, ok := memberNamed(members, succ.name); !ok {
		return fmt.Errorf("gcp: successor %s of operation %s is not in node pool %s: %w: %w: %w", succ.name, s.Operation, pl.Name, cloud.ErrNeedsOperator, addfirst.ErrPoolNotAsPlanned, addfirst.ErrDeleteUnsent)
	}
	old, err := parseInstanceID(s.Instance)
	if err != nil {
		return err
	}
	if _, ok := memberNamed(members, old.name); !ok {
		// Replaced on an earlier call, or gone from the group otherwise.
		if intents.Found != nil {
			intents.Found(addfirst.InstanceGroupUnlisted)
		}
		return nil
	}
	gr, err := p.api.Group(ctx, g)
	if err != nil {
		return fmt.Errorf("gcp: reading instance group %s: %w", g.name, err)
	}
	if err := replaceable(s, gr, members, old.name, succ.name); err != nil {
		return fmt.Errorf("gcp: node pool %s, operation %s: %w: %w: %w: %w", pl.Name, s.Operation, err, cloud.ErrNeedsOperator, addfirst.ErrPoolNotAsPlanned, addfirst.ErrDeleteUnsent)
	}
	// A change may already be underway without a change in the group's
	// target or member list. Only a completed operation or one known to be
	// elsewhere is safe to ignore here.
	ops, err := p.api.Operations(ctx)
	if err != nil {
		return &mutation.Failure{Reason: "gcp: listing GKE operations failed", Cause: errors.Join(cloud.ErrNeedsOperator, addfirst.ErrDeleteUnsent, err)}
	}
	if err := p.checkDeleteOperations(ops, pl.Name, ""); err != nil {
		return errors.Join(err, cloud.ErrNeedsOperator, addfirst.ErrDeleteUnsent)
	}
	err = p.api.DeleteInstances(ctx, g, []string{old.name}, requestID("replace", s.Operation, old.name))
	intents.TellSent(err)
	if err != nil {
		// The caller reads from the group whether the replacement is done
		// all the same: a refused delete is told so it is not called removed.
		if errors.Is(err, removefirst.ErrRefused) && intents.Found != nil {
			intents.Found(addfirst.DeleteRefused)
		}
		return &mutation.Failure{Reason: fmt.Sprintf("gcp: deleting instance %s from node pool %s: the result is unknown", old.name, pl.Name), Cause: errors.Join(cloud.ErrNeedsOperator, err)}
	}
	return nil
}

// replaceable is an error unless the group has every planned member, none of
// them leaving, and the running successor, at a size above the planned one.
// The group may still be creating or verifying a successor that runs; any
// other action on it can take it down. A pinned instance that is leaving
// already is not this request's removal, and a delete could lower the size
// once more.
func replaceable(s cloud.Successor, gr group, members []member, old, succ string) error {
	size, planned, err := plannedPool(s)
	if err != nil {
		return err
	}
	if m, ok := memberNamed(members, succ); !ok || !staysUp(m) {
		return fmt.Errorf("successor %s is gone, not running or being changed (status %q, action %q)", succ, m.Status, m.Action)
	}
	if slices.Contains(planned, succ) {
		return fmt.Errorf("the plan names successor %s as a member from before it", succ)
	}
	if err := plannedStay(s, members); err != nil {
		return err
	}
	if gr.TargetSize <= size {
		return fmt.Errorf("the group is at size %d with instance %s, planned %d without it", gr.TargetSize, old, size)
	}
	return nil
}

// successorPool reads the planned group, confirmed to still be the pool's,
// and its members.
func (p *Provider) successorPool(ctx context.Context, s cloud.Successor) (nodePool, groupRef, []member, error) {
	g, err := parseGroup(s.State[stateGroup])
	if err != nil {
		return nodePool{}, g, nil, fmt.Errorf("gcp: successor operation %s has no recorded plan: %w", s.Operation, err)
	}
	old, err := parseInstanceID(s.Instance)
	if err != nil || !g.matchesOriginal(old, s.State[stateMembers]) || s.ProviderID == old.providerID() {
		return nodePool{}, g, nil, mutation.ErrGroupIdentity
	}
	c, err := p.api.Cluster(ctx)
	if err != nil {
		return nodePool{}, g, nil, fmt.Errorf("gcp: reading GKE cluster %s: %w", p.cluster, err)
	}
	pl, ok := c.pool(s.Pool)
	if !ok || !slices.Contains(pl.Groups, g) {
		return pl, g, nil, fmt.Errorf("gcp: instance group %s is no longer in node pool %s: %w", g.name, s.Pool, cloud.ErrNeedsOperator)
	}
	members, err := p.api.Members(ctx, g)
	if err != nil {
		return pl, g, nil, fmt.Errorf("gcp: listing instance group %s: %w", g.name, err)
	}
	return pl, g, members, nil
}

// resizes are the names of the pool's GKE resize operations, sorted.
func (p *Provider) resizes(ops []operation, pool string) []string {
	var names []string
	for _, op := range ops {
		if op.Type == opSetSize && p.onPool(op, pool) {
			names = append(names, op.Name)
		}
	}
	slices.Sort(names)
	return names
}

var errUndatedResize = errors.New("the resize has no start time")

// Cleanup can cancel its own saved grow while GKE is still trying to
// create the extra member. Removing the original has no such exception.
func (p *Provider) checkDeleteOperations(ops []operation, pool, savedGrow string) error {
	running := false
	for _, op := range ops {
		own := savedGrow != "" && op.Name == savedGrow
		if own && (op.Type != opSetSize || !p.onPool(op, pool)) {
			return fmt.Errorf("gcp: conflicting saved resize identity: %w", cloud.ErrNeedsOperator)
		}
		if op.Status == opDone || p.elsewhere(op, pool) {
			continue
		}
		if op.Name == "" || op.Type == "" || op.Target == "" || op.Start.IsZero() || op.Start.After(p.now().Add(clockSkew)) {
			return fmt.Errorf("gcp: incomplete or invalid GKE operation: %w", cloud.ErrNeedsOperator)
		}
		switch op.Status {
		case "RUNNING", "PENDING", "ABORTING":
			// Keep checking in case another reply requires an operator.
			running = running || !own
		default:
			return fmt.Errorf("gcp: unknown GKE operation status: %w", cloud.ErrNeedsOperator)
		}
	}
	if running {
		return errors.New("gcp: a GKE operation may still be changing the node pool")
	}
	return nil
}

// ownResize finds the resize this operation's request started: one the plan
// had not seen and that started after the request. More than one cannot be
// told apart. The size it set is for the caller to compare: the group's own
// size may have changed again since.
func (p *Provider) ownResize(s cloud.Successor, ops []operation) (string, error) {
	if s.State[stateOperation] != "" {
		return s.State[stateOperation], nil
	}
	seen := strings.Split(s.State[stateSeen], ",")
	var fresh []operation
	for _, op := range ops {
		if op.Type == opSetSize && p.onPool(op, s.Pool) && !slices.Contains(seen, op.Name) {
			fresh = append(fresh, op)
		}
	}
	if len(fresh) > 1 {
		return "", fmt.Errorf("gcp: node pool %s was resized %d times since the plan of operation %s: %w", s.Pool, len(fresh), s.Operation, cloud.ErrNeedsOperator)
	}
	if len(fresh) == 0 {
		return "", nil
	}
	op := fresh[0]
	// Ours only if it started after the request went out (the caller records
	// the time first; a minute for the clocks). A resize someone made while
	// the step waited for approval is not.
	if !s.RequestedAt.IsZero() {
		if op.Start.IsZero() {
			return "", fmt.Errorf("%w: %w", resizedSincePlan(s, op.Name), errUndatedResize)
		}
		if op.Start.Before(s.RequestedAt.Add(-clockSkew)) {
			return "", resizedSincePlan(s, op.Name)
		}
	}
	return op.Name, nil
}

func resizedSincePlan(s cloud.Successor, op string) error {
	return fmt.Errorf("%w: node pool %s was resized (GKE operation %s) since the successor was planned", cloud.ErrAddFirstUnavailable, s.Pool, op)
}

// errNoOperation is a GKE operation that GKE does not know, or no longer
// keeps.
var errNoOperation = errors.New("GKE does not list the operation")

// clockSkew is how far the controller's clock may be from GKE's.
const clockSkew = time.Minute

// plannedPool is the size and the members of the pool's group at the plan. A
// plan that names another number of members than its size cannot tell the
// operation's new member from one that was there before.
func plannedPool(s cloud.Successor) (int32, []string, error) {
	n, err := strconv.ParseInt(s.State[stateSize], 10, 32)
	if err != nil || s.State[stateMembers] == "" {
		return 0, nil, fmt.Errorf("gcp: successor operation %s has no recorded plan", s.Operation)
	}
	names := strings.Split(s.State[stateMembers], ",")
	if len(names) != int(n) {
		return 0, nil, fmt.Errorf("gcp: the plan of successor operation %s names %d members at size %d: %w", s.Operation, len(names), n, cloud.ErrNeedsOperator)
	}
	return int32(n), names, nil
}

func addedMembers(s cloud.Successor, members []member) ([]member, error) {
	_, planned, err := plannedPool(s)
	if err != nil {
		return nil, err
	}
	var added []member
	for _, m := range members {
		if !slices.Contains(planned, m.Name) {
			added = append(added, m)
		}
	}
	return added, nil
}

// plannedStay is an error unless every member of the plan is listed and none
// of them is leaving: a change by someone else, after which the operation's
// new member may be what the pool has left.
func plannedStay(s cloud.Successor, members []member) error {
	_, planned, err := plannedPool(s)
	if err != nil {
		return err
	}
	for _, name := range planned {
		if m, ok := memberNamed(members, name); !ok || leaving(m) {
			return fmt.Errorf("planned member %s is gone or leaving", name)
		}
	}
	return nil
}

// staysUp is a running member that its group does nothing to but create or
// verify it.
func staysUp(m member) bool {
	return m.Status == "RUNNING" && slices.Contains([]string{"NONE", "CREATING", "VERIFYING"}, m.Action)
}

// leaving is a member that its group is deleting or abandoning.
func leaving(m member) bool { return m.Action == "DELETING" || m.Action == "ABANDONING" }

// neverRan is a member whose machine is still being created and has not
// started: no kubelet can have registered a Node from it.
func neverRan(m member) bool {
	switch m.Status {
	case "", "PENDING", "PROVISIONING", "STAGING":
		return m.Action == "CREATING" || m.Action == "CREATING_WITHOUT_RETRIES"
	}
	return false
}

// memberNames lists member names, sorted.
func memberNames(members []member) []string {
	names := make([]string, 0, len(members))
	for _, m := range members {
		names = append(names, m.Name)
	}
	slices.Sort(names)
	return names
}

func withState(state map[string]string, key, value string) map[string]string {
	out := make(map[string]string, len(state)+1)
	for k, v := range state {
		out[k] = v
	}
	out[key] = value
	return out
}
