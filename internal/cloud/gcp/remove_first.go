// SPDX-License-Identifier: Apache-2.0

package gcp

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/kubeneuron/kubeneuron/internal/cloud/mutation"
	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/resizediff"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// State keys of a remove-first plan, besides stateGroup, stateSize and
// stateOperation: every zonal group of the pool at the plan. stateSize is the
// node count each zone had, the same in all of them. stateMembers is the
// instance's group before the delete, and stateElsewhere are the other groups,
// in the order of stateGroups; see savedMembers.
const (
	stateGroups    = removefirst.StateGroups
	stateElsewhere = "members_elsewhere"
	noMembers      = "-" // no instance has this name, so no group matches it
)

// State keys written while the size is set back, besides the shared
// removefirst ones: the location of the recorded resize operation.
const (
	stateOperationLocation = "operation_location"
	stateEvidence          = removefirst.StateEvidence
	EvidenceOperation      = removefirst.EvidenceOperation
	EvidenceFinalState     = removefirst.EvidenceFinalState
)

var _ cloud.PlannedRemoveFirstProvider = (*Provider)(nil)

// zoneSizes are the target sizes of every zonal group of a pool, and whether
// they all have settled.
func (p *Provider) zoneSizes(ctx context.Context, pl nodePool) ([]int32, bool, error) {
	sizes := make([]int32, 0, len(pl.Groups))
	stable := true
	for _, g := range pl.Groups {
		gr, err := p.api.Group(ctx, g)
		if err != nil {
			return nil, false, fmt.Errorf("gcp: reading instance group %s: %w", g.name, err)
		}
		sizes = append(sizes, gr.TargetSize)
		stable = stable && gr.Stable
	}
	return sizes, stable, nil
}

// unequalZones refuses a fixed-size pool whose zones differ in size: GKE sets
// one node count for every zone, so restoring one zone would change another.
func unequalZones(pl nodePool, sizes []int32) error {
	if len(sizes) == 0 {
		return &removefirst.PoolRestriction{Reason: fmt.Sprintf("node pool %s lists no instance groups", pl.Name)}
	}
	for _, n := range sizes {
		if n != sizes[0] {
			return &removefirst.PoolRestriction{Reason: fmt.Sprintf("node pool %s has zones of different sizes (%s); GKE sets one node count for every zone, so its size could not be set back", pl.Name, joinSizes(sizes))}
		}
	}
	return nil
}

// fixedPoolSize refuses the fixed-size pools whose size a plan could not set
// back: zones of different sizes, or smaller than GKE's record of them.
func (p *Provider) fixedPoolSize(ctx context.Context, pl nodePool) error {
	sizes, _, err := p.zoneSizes(ctx, pl)
	if err != nil {
		return err
	}
	if err := unequalZones(pl, sizes); err != nil {
		return err
	}
	return p.belowRecorded(pl, sizes[0])
}

// closedPool refuses the fixed-size pools that neither path can serve.
// Adding first still serves a pool in one zone that is below its record.
func (p *Provider) closedPool(ctx context.Context, pl nodePool) error {
	if len(pl.Groups) != 1 {
		return p.fixedPoolSize(ctx, pl)
	}
	return nil
}

func joinSizes(sizes []int32) string {
	out := make([]string, 0, len(sizes))
	for _, n := range sizes {
		out = append(out, strconv.Itoa(int(n)))
	}
	return strings.Join(out, ", ")
}

// belowRecorded refuses a fixed-size pool, its zones at size nodes each, that
// is not at the size it is planned to have as far as GKE's record tells: a
// zone smaller than the record is short, by a delete or a resize made on its
// instance group, and set back to size after a replacement it would stay so.
// A zone larger than the record was grown on the group, and its size now is
// taken.
func (p *Provider) belowRecorded(pl nodePool, size int32) error {
	switch recorded := pl.InitialNodeCount; {
	case recorded <= 0:
		return &removefirst.PoolRestriction{Reason: fmt.Sprintf("GKE has no node count on record for node pool %s, so KubeNeuron cannot tell its planned size. Run %s to record the size it has now",
			pl.Name, p.restoreCommand(pl.Name, size))}
	case size < recorded:
		return &removefirst.PoolRestriction{Reason: fmt.Sprintf("node pool %s has %s, fewer than the %d GKE has on record, so KubeNeuron cannot tell its planned size. Set the size first: run %s",
			pl.Name, perZone(size), recorded, p.sizeCommands(pl.Name, size, recorded))}
	}
	return nil
}

// sizeCommands are the two ways to bring a pool and GKE's record of its size
// together: at the size it has now, or at the larger one on record.
func (p *Provider) sizeCommands(pool string, size, recorded int32) string {
	return fmt.Sprintf("%s to keep %d per zone, or %s to go back to %d per zone, which adds nodes that the cloud provider can bill",
		p.restoreCommand(pool, size), size, p.restoreCommand(pool, recorded), recorded)
}

func perZone(n int32) string {
	if n == 1 {
		return "1 node per zone"
	}
	return fmt.Sprintf("%d nodes per zone", n)
}

// restoreCommand is how a person sets the pool back to its size before.
func (p *Provider) restoreCommand(pool string, size int32) string {
	return fmt.Sprintf("gcloud container clusters resize %s --node-pool %s --num-nodes %d --location %s --project %s",
		p.cluster, pool, size, p.location, p.project)
}

// PlanRemoveFirst records the size of every zone of a fixed-size pool before
// one of its instances is deleted; see cloud.PlannedRemoveFirstProvider. A
// pool smaller than GKE's record of it is refused (belowRecorded). An
// autoscaled pool needs no plan: Replace only deletes, and the autoscaler
// owns the size.
func (p *Provider) PlanRemoveFirst(ctx context.Context, instanceID, operation string) (cloud.RemoveFirstPlan, error) {
	plan := cloud.RemoveFirstPlan{Operation: operation, Instance: instanceID, PlannedAt: p.now()}
	t, c, err := p.resolve(ctx, instanceID)
	if errors.Is(err, errGone) {
		return plan, fmt.Errorf("%w: instance %s is already gone", cloud.ErrRemoveFirstUnplanned, instanceID)
	}
	if err != nil {
		return plan, err
	}
	switch {
	case c.Autopilot:
		return plan, &removefirst.PoolRestriction{Reason: "GKE Autopilot manages its nodes; KubeNeuron only observes them"}
	case t.pool.Autoscaling:
		return plan, fmt.Errorf("%w: node pool %s is under the cluster autoscaler", cloud.ErrRemoveFirstUnplanned, t.pool.Name)
	}
	ops, err := p.api.Operations(ctx)
	if err != nil {
		return plan, &mutation.Failure{Reason: "gcp: listing GKE operations failed", Cause: err}
	}
	if op, ok := p.running(ops, t.pool.Name); ok {
		return plan, fmt.Errorf("gcp: node pool %s has GKE operation %s running (%s); waiting", t.pool.Name, op.Name, op.Type)
	}
	sizes, stable, err := p.zoneSizes(ctx, t.pool)
	if err != nil {
		return plan, err
	}
	if err := unequalZones(t.pool, sizes); err != nil {
		return plan, err
	}
	if !stable {
		return plan, fmt.Errorf("gcp: node pool %s is still changing; waiting", t.pool.Name)
	}
	if err := p.belowRecorded(t.pool, sizes[0]); err != nil {
		return plan, err
	}
	groups := make([]string, 0, len(t.pool.Groups))
	for _, g := range t.pool.Groups {
		groups = append(groups, g.url())
	}
	plan.Pool, plan.Phase = t.pool.Name, cloud.RemoveFirstPlanned
	plan.Restore = p.restoreCommand(t.pool.Name, sizes[0])
	plan.State = map[string]string{
		stateGroup:  t.group.url(),
		stateGroups: strings.Join(groups, ","),
		stateSize:   strconv.Itoa(int(sizes[0])),
	}
	return plan, nil
}

// ContinueRemoveFirst moves a plan on by one step; see
// cloud.PlannedRemoveFirstProvider. From planned it only checks the pool and
// returns deleting, which the caller records before the delete is sent: a
// plan recorded as planned never reached Google Cloud. The instance is
// deleted by name with a
// request ID of the plan, so a resent delete is the same delete. The size is
// set back through GKE as an absolute node count, and only while the
// instance's zone is below it and every other zone is at it: a resent resize
// is the same resize, and no zone is ever lowered. Like the delete, the
// resize is returned as resizing first, which the caller records before it
// is sent; its operation and location are recorded after. A recorded
// operation is read back: one that failed is not sent again, and one that
// cannot be read leaves the plan to the pool's final state. A group that no
// longer lists the instance does not show it deleted: the plan goes on from
// the delete only once Compute Engine no longer finds the instance, and
// returns removefirst.InstanceNotDeleted, unchanged, until then.
func (p *Provider) ContinueRemoveFirst(ctx context.Context, plan cloud.RemoveFirstPlan) (cloud.RemoveFirstPlan, error) {
	if plan.Phase == cloud.RemoveFirstDone {
		return plan, nil
	}
	started := plan.Phase != cloud.RemoveFirstPlanned
	// refuse is what a pool that no longer fits the plan returns: before the
	// delete nothing was changed; after it the size may be short.
	refuse := func(format string, args ...any) error {
		if !started {
			return &removefirst.PoolRestriction{Reason: fmt.Sprintf(format, args...)}
		}
		return fmt.Errorf("gcp: %s: %w", fmt.Sprintf(format, args...), cloud.ErrNeedsOperator)
	}
	g, err := parseGroup(plan.State[stateGroup])
	if err != nil {
		return plan, fmt.Errorf("gcp: remove-first operation %s has no recorded plan: %w", plan.Operation, err)
	}
	before, err := strconv.ParseInt(plan.State[stateSize], 10, 32)
	if err != nil {
		return plan, fmt.Errorf("gcp: remove-first operation %s has no recorded size", plan.Operation)
	}
	old, err := parseInstanceID(plan.Instance)
	if err != nil || !g.matchesOriginal(old, plan.State[stateMembers]) {
		return plan, mutation.ErrGroupIdentity
	}
	c, err := p.api.Cluster(ctx)
	if err != nil {
		return plan, fmt.Errorf("gcp: reading GKE cluster %s: %w", p.cluster, err)
	}
	pl, ok := c.pool(plan.Pool)
	if !ok {
		if started {
			return plan, fmt.Errorf("%w: %w", cloud.ErrNeedsOperator, removefirst.ErrPoolGone)
		}
		return plan, refuse("node pool %s is gone", plan.Pool)
	}
	var groups []string
	for _, gr := range pl.Groups {
		groups = append(groups, gr.url())
	}
	if strings.Join(groups, ",") != plan.State[stateGroups] {
		return plan, errors.Join(removefirst.ErrChangedZones, refuse("the zones of node pool %s changed since the plan", pl.Name))
	}
	zone := slices.Index(pl.Groups, g)
	if zone < 0 {
		return plan, fmt.Errorf("instance group %s: %w", g.name, refuse("the plan's instance group is not in node pool %s", pl.Name))
	}
	if pl.Autoscaling || c.Autopilot {
		return plan, errors.Join(removefirst.ErrAutoscaled, refuse("node pool %s is no longer fixed-size", pl.Name))
	}
	ops, err := p.api.Operations(ctx)
	if err != nil {
		return plan, &mutation.Failure{Reason: "gcp: listing GKE operations failed", Cause: err}
	}
	_, running := p.running(ops, pl.Name)
	if running && plan.Phase != cloud.RemoveFirstDeleting {
		return plan, nil // another operation, or the plan's own resize, runs
	}
	members, err := p.api.Members(ctx, g)
	if err != nil {
		return plan, fmt.Errorf("gcp: listing instance group %s: %w", g.name, err)
	}
	sizes, stable, err := p.zoneSizes(ctx, pl)
	if err != nil {
		return plan, err
	}
	if len(sizes) != len(pl.Groups) {
		return plan, fmt.Errorf("gcp: node pool %s: read %d zone sizes for %d groups", pl.Name, len(sizes), len(pl.Groups))
	}
	m, present := memberNamed(members, old.name)
	switch {
	case !started:
		// Nothing was sent: only see that the pool is as planned, so the
		// caller can record that the delete is about to be.
		if !present || m.Action != "NONE" && m.Action != "" {
			return plan, fmt.Errorf("instance %s: %w", old.name, refuse("the node's instance is no longer a running member of node pool %s", pl.Name))
		}
		for _, n := range sizes {
			if n != int32(before) {
				return plan, refuse("node pool %s changed since the plan (zones at %s, planned %d each)", pl.Name, joinSizes(sizes), before)
			}
		}
		if err := p.belowRecorded(pl, int32(before)); err != nil {
			return plan, err
		}
		// The group before the delete, the first change: the one member it
		// lacks once the size is back is the instance that replaced this one.
		if names := savedMembers(members, before); names != "" {
			plan.State = withState(plan.State, stateMembers, names)
		}
		if len(pl.Groups) > 1 {
			elsewhere := make([]string, len(pl.Groups))
			for i, gr := range pl.Groups {
				if i == zone {
					continue
				}
				listed, err := p.api.Members(ctx, gr)
				if err != nil {
					return plan, fmt.Errorf("gcp: listing instance group %s: %w", gr.name, err)
				}
				elsewhere[i] = savedMembers(listed, before)
			}
			plan.State = withState(plan.State, stateElsewhere, strings.Join(elsewhere, ";"))
		}
		plan.Phase = cloud.RemoveFirstDeleting
		return plan, nil
	case present && m.Action == "DELETING":
		return plan, nil // the delete runs
	case present && plan.Phase == cloud.RemoveFirstResizing:
		return plan, refuse("instance %s is back in node pool %s", old.name, pl.Name)
	case present:
		// The zone at one below can be the plan's own delete, accepted and not
		// yet shown on the member, or a change by someone else.
		changed := func(format string, args ...any) error {
			return errors.Join(removefirst.ErrChangedBeforeDelete, refuse("node pool %s changed before the delete (%s)", pl.Name, fmt.Sprintf(format, args...)))
		}
		missing := func(in groupRef, listed int) error {
			return changed("zones at %s, planned %d each, and %s has %d members with instance %s still there", joinSizes(sizes), before, in.name, listed, old.name)
		}
		for i, n := range sizes {
			if n != int32(before) && (i != zone || n != int32(before)-1) {
				return plan, changed("zones at %s, planned %d each", joinSizes(sizes), before)
			}
		}
		// Nothing tells whose change it is, so no delete is sent into a zone
		// that is at one below: an accepted one goes on without it, and any
		// other would take a second machine. While every zone still lists its
		// members this waits for the group to show which one goes.
		atPlan := sizes[zone] == int32(before)
		// With every zone at its size no delete of the plan was accepted, and
		// the pool can have become a short one since the plan.
		if atPlan && p.belowRecorded(pl, int32(before)) != nil {
			return plan, changed("zones at %d each, %d on record with GKE", before, pl.InitialNodeCount)
		}
		// The sizes are what the zones are set to, not what they have: a zone
		// that lists fewer members is short already. One that still changes,
		// lists more, or lists another member than the plan has, is waited for:
		// the change can be the plan's own delete, or a member on its way out.
		full := stable && atPlan && !running
		for i, gr := range pl.Groups {
			listed := members
			if i != zone {
				if listed, err = p.api.Members(ctx, gr); err != nil {
					return plan, fmt.Errorf("gcp: listing instance group %s: %w", gr.name, err)
				}
			}
			if int64(len(listed)) < before {
				return plan, missing(gr, len(listed))
			}
			full = full && int64(len(listed)) == before && asPlanned(plan, i, zone, listed)
		}
		if !full {
			return removefirst.WaitForPool(plan), nil
		}
		if !removefirst.DeleteMaySend(plan, p.now()) {
			return plan, nil // the caller hands an overdue plan over
		}
		// A delete resent after a lost answer has the same request ID, so
		// Compute Engine runs it once.
		if err := p.api.DeleteInstances(ctx, g, []string{old.name}, requestID("remove-first", plan.Operation, old.name)); err != nil {
			return plan, &mutation.Failure{Reason: fmt.Sprintf("gcp: deleting instance %s from node pool %s failed", old.name, pl.Name), Cause: errors.Join(removefirst.ErrDeleteSent, err)}
		}
		return plan, nil
	}
	if running {
		return plan, nil // another operation runs
	}
	// The group no longer lists the instance, which can have left it without
	// being deleted.
	if state, err := p.instanceState(ctx, old); err != nil || state.Remains() {
		return plan, &removefirst.InstanceNotDeleted{State: state, Cause: err}
	}
	// The instance is gone: set the size back, if its zone is short.
	evidence := EvidenceFinalState
	recorded := plan.Phase == cloud.RemoveFirstResizing && plan.State[stateOperation] != ""
	if recorded {
		switch op, err := p.api.Operation(ctx, plan.State[stateOperation]); {
		case err != nil:
			// Not readable now, or no longer kept: the sizes decide, and
			// the resize is not sent again.
		case op.Status != opDone:
			return plan, nil
		case op.ErrorCode != 0:
			return plan, refuse("GKE operation %s that set node pool %s back ended with error %s", op.Name, pl.Name, op.ErrorCode)
		default:
			evidence = EvidenceOperation
		}
	}
	if sizes[zone] >= int32(before) {
		for _, n := range sizes {
			if n != sizes[zone] {
				return plan, errors.Join(removefirst.ErrUnequalZones, refuse("node pool %s has zones of different sizes (%s) after the delete", pl.Name, joinSizes(sizes)))
			}
		}
		plan.Phase = cloud.RemoveFirstDone
		plan.State = withState(plan.State, stateEvidence, evidence)
		if before := plan.State[stateMembers]; before != "" && before != noMembers {
			if added := resizediff.Added(strings.Split(before, ","), memberNames(members), old.name); added != "" {
				plan.State = resizediff.WithInstance(plan.State, g.instance(added).providerID())
			}
		}
		return plan, nil
	}
	if recorded {
		if evidence == EvidenceOperation {
			return plan, refuse("GKE operation %s finished but node pool %s has zones at %s, planned %d each", plan.State[stateOperation], pl.Name, joinSizes(sizes), before)
		}
		return plan, nil // the recorded resize is not shown yet; never sent again
	}
	for i, n := range sizes {
		if i != zone && n != int32(before) {
			return plan, refuse("node pool %s was resized since the plan (zones at %s, planned %d each)", pl.Name, joinSizes(sizes), before)
		}
	}
	if sizes[zone] != int32(before)-1 {
		return plan, refuse("node pool %s has zones at %s after the delete, planned %d each", pl.Name, joinSizes(sizes), before)
	}
	if plan.Phase != cloud.RemoveFirstResizing {
		// Recorded by the caller before the resize is sent.
		plan.Phase = cloud.RemoveFirstResizing
		return plan, nil
	}
	if !removefirst.MaySend(ctx) {
		return plan, nil // held by the caller
	}
	name, err := p.api.SetPoolSize(ctx, pl.Name, int32(before))
	if err != nil {
		return plan, &mutation.Failure{Reason: fmt.Sprintf("gcp: setting node pool %s back to %d nodes per zone failed", pl.Name, before), Cause: err}
	}
	plan.State = withState(plan.State, stateOperation, name)
	plan.State = withState(plan.State, stateOperationLocation, p.location)
	return plan, nil
}

// savedMembers is what a plan keeps of a group that lists these members and is
// set to size: their names, or "" of a group over resizediff.MaxMembers, of
// which only the count is known. A group that lists none, or that is over the
// limit with another count than its size, is noMembers: no later list can be
// told to be the planned one.
func savedMembers(listed []member, size int64) string {
	switch {
	case len(listed) == 0 || len(listed) > resizediff.MaxMembers && int64(len(listed)) != size:
		return noMembers
	case len(listed) > resizediff.MaxMembers:
		return ""
	}
	return strings.Join(memberNames(listed), ",")
}

// asPlanned reports whether the pool's group at index i lists the members it
// had at the plan; zone is the index of the instance's own group. Names saved
// while the group was changing, more or fewer than its size, never match a
// group at its size: nothing tells which members it should have. Of a group
// without saved names only the count is known.
func asPlanned(plan cloud.RemoveFirstPlan, i, zone int, listed []member) bool {
	names := plan.State[stateMembers]
	if i != zone {
		names = ""
		if elsewhere := strings.Split(plan.State[stateElsewhere], ";"); i < len(elsewhere) {
			names = elsewhere[i]
		}
	}
	return names == "" || slices.Equal(strings.Split(names, ","), memberNames(listed))
}

// ObserveRemoveFirstSize reads the node count of a plan's pool, for a resize
// that is held: the sum of its zones now, and at the plan. It changes nothing.
func (p *Provider) ObserveRemoveFirstSize(ctx context.Context, plan cloud.RemoveFirstPlan) (removefirst.PoolSize, error) {
	before, err := strconv.ParseInt(plan.State[stateSize], 10, 32)
	if err != nil {
		return removefirst.PoolSize{}, fmt.Errorf("gcp: remove-first operation %s has no recorded size", plan.Operation)
	}
	c, err := p.api.Cluster(ctx)
	if err != nil {
		return removefirst.PoolSize{}, fmt.Errorf("gcp: reading GKE cluster %s: %w", p.cluster, err)
	}
	pl, ok := c.pool(plan.Pool)
	if !ok {
		return removefirst.PoolSize{}, fmt.Errorf("gcp: node pool %s is gone", plan.Pool)
	}
	sizes, _, err := p.zoneSizes(ctx, pl)
	if err != nil {
		return removefirst.PoolSize{}, err
	}
	size := removefirst.PoolSize{Planned: int32(before) * int32(len(strings.Split(plan.State[stateGroups], ",")))}
	for _, n := range sizes {
		size.Current += n
	}
	return size, nil
}
