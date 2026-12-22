// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/capacityreason"
	"github.com/kubeneuron/kubeneuron/internal/cloud/mutation"
	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/resizediff"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// replacingTag marks a fixed-size pool this provider has grown by one to
// replace a machine: "<machine>:<count before>". It is the replacement's
// identity, so a retry neither grows the pool twice nor shrinks it; it is a
// user tag of the agent pool, never a system label or annotation.
const replacingTag = "kubeneuron-replacing"

// capacityCodes are the ARM error codes AKS reports, outer or inner, when the
// new machine cannot be had.
var capacityCodes = []string{
	"QuotaExceeded", "InsufficientVCPUQuota", "ResourceGroupQuotaExceeded",
	"AllocationFailed", "ZonalAllocationFailed", "SkuNotAvailable",
	"OverconstrainedAllocationRequest", "OverconstrainedZonalAllocationRequest",
	"AKSCapacityError", "AksCapacityHeavyUsage", "SubnetIsFull", "InsufficientSubnetSize",
	"PublicIPCountLimitReached",
}

func capacityFailure(err error) *capacityreason.Failure {
	for _, code := range errorCodes(err) {
		if slices.ContainsFunc(capacityCodes, func(c string) bool { return strings.EqualFold(c, code) }) {
			return &capacityreason.Failure{Reason: CapacityReason(code), Cause: err}
		}
	}
	return nil
}

// replacement is one machine's replacement as the pool shows it now.
type replacement struct {
	target
	machines []machine
	state    pool
	started  bool  // the pool carries this machine's replacing tag
	before   int32 // the pool's size before it was grown
}

// Replace deletes the node's machine from its AKS agent pool. The controller
// has already cordoned and drained the node: AKS does neither.
//
// Two steps. The first makes sure a successor exists: a fixed-size pool is
// grown by one and the new machine must be listed before the old one goes, so
// no quota or capacity fails after a delete. A pool under the cluster
// autoscaler keeps its size, and the autoscaler decides whether another
// machine comes. The second deletes the machine and, on a grown pool, checks
// it came back to its size.
//
// It is idempotent: a machine already gone is a finished replacement, and the
// pool tag carries a started one across retries.
func (p *Provider) Replace(ctx context.Context, instanceID string) error {
	_, err := p.ReplaceNamed(ctx, instanceID)
	return err
}

var _ resizediff.Replacer = (*Provider)(nil)

// ReplaceNamed is Replace, and returns the providerID of the machine that
// joined a fixed-size pool for the replacement: the machines are listed
// before the pool is grown and again once it lists its new size, and exactly
// one is new. It returns "" when this call did not grow the pool (a retry, or
// an autoscaled pool), when the pool has more than resizediff.MaxMembers
// machines, or when not exactly one machine is new.
func (p *Provider) ReplaceNamed(ctx context.Context, instanceID string) (string, error) {
	return p.ReplaceNamedWithIntent(ctx, instanceID, nil)
}

// ReplaceNamedWithIntent lets the controller persist the target and the
// observed resize diff after capacity is ready and before sending the delete.
func (p *Provider) ReplaceNamedWithIntent(ctx context.Context, instanceID string, record func(pool, machine, successor string) error) (string, error) {
	return p.ReplaceWithIntents(ctx, instanceID, removefirst.Intents{Delete: record})
}

// ReplaceWithIntents is ReplaceNamed with a callback before each change: the
// grow of a fixed-size pool and the delete. Gone runs for a machine already
// gone from a pool that is not grown for it.
func (p *Provider) ReplaceWithIntents(ctx context.Context, instanceID string, intents removefirst.Intents) (string, error) {
	record := intents.Delete
	r, err := p.replacement(ctx, instanceID)
	if errors.Is(err, errAlreadyGone) {
		if intents.Gone != nil {
			intents.Gone()
		}
		return "", nil
	}
	if err != nil || r == nil {
		return "", err
	}
	before, grows := r.machines, !r.started && !r.state.Autoscaling
	if r.started && intents.Resume != nil {
		intents.Resume(removefirst.Grow{Pool: r.pool, Machine: r.machine, Before: r.before, Target: r.before + 1, Marker: r.state.Tags[replacingTag]})
	}
	if grows && intents.Grow != nil {
		count := r.state.Count
		if err := intents.Grow(removefirst.Grow{Pool: r.pool, Machine: r.machine, Before: count, Target: count + 1,
			Marker: marker(r.machine, count)}); err != nil {
			return "", err
		}
	}
	// A tagged pool may already have stopped the target. Record the
	// operation so the controller can hand it over without another delete.
	if !r.started || !r.state.deallocates() {
		if err := p.ensureSuccessor(ctx, r); err != nil {
			return "", err
		}
	}
	var named string
	if grows && len(before) <= resizediff.MaxMembers {
		added := resizediff.Added(names(before), names(r.machines), r.machine)
		for _, m := range r.machines {
			if added != "" && m.Name == added && m.ResourceID != "" {
				named = m.providerID()
			}
		}
	}
	if record != nil {
		if err := record(r.pool, r.machine, named); err != nil {
			return "", err
		}
	}
	if err := p.deleteMachine(ctx, r); err != nil {
		return "", err
	}
	return named, nil
}

// names lists the machines' names.
func names(machines []machine) []string {
	out := make([]string, 0, len(machines))
	for _, m := range machines {
		out = append(out, m.Name)
	}
	return out
}

// errAlreadyGone is a target machine its pool no longer lists, in a pool not
// grown for it: a finished replacement in which nothing was deleted.
var errAlreadyGone = errors.New("azure: the machine is already gone")

// replacement reads the target, its pool and any replacement under way.
// A missing target in an unmarked pool returns errAlreadyGone.
func (p *Provider) replacement(ctx context.Context, instanceID string) (*replacement, error) {
	t, machines, err := p.resolve(ctx, instanceID)
	if err != nil {
		return nil, err
	}
	pl, err := p.api.Pool(ctx, t.pool)
	if err != nil {
		return nil, &mutation.Failure{Reason: fmt.Sprintf("azure: reading agent pool %s failed", t.pool), Cause: err}
	}
	r := &replacement{target: t, machines: machines, state: pl}
	marked, before, err := parseMarker(pl.Tags)
	if err != nil {
		return nil, fmt.Errorf("azure: agent pool %s: %w", t.pool, err)
	}
	if !strings.EqualFold(pl.ProvisioningState, "Succeeded") {
		if marked != "" && strings.EqualFold(pl.ProvisioningState, "Failed") {
			return nil, fmt.Errorf("azure: agent pool %s failed while grown for the replacement of %s (state Failed); the pool needs an operator", t.pool, marked)
		}
		return nil, fmt.Errorf("azure: agent pool %s is busy (state %q); retry", t.pool, pl.ProvisioningState)
	}
	if t.machine == "" {
		// A pool marker names a machine, not an ARM path. Only the
		// saved intent can connect the two once the machine has gone.
		if marked != "" {
			return nil, cloud.ErrNeedsOperator
		}
		return nil, errAlreadyGone
	}
	if machineObservation(machines, t.machine, instanceID) != removefirst.Listed {
		return nil, cloud.ErrNeedsOperator
	}
	if refusal := markedPool(t.pool, pl.Tags, t.machine); refusal != nil {
		return nil, refusal
	}
	r.started, r.before = marked != "", before
	if !r.started && pl.deallocates() {
		return nil, &removefirst.PoolRestriction{Reason: deallocateRefusal}
	}
	if pl.Autoscaling && r.started {
		return nil, fmt.Errorf("azure: agent pool %s was grown for a replacement and is now autoscaled; it needs an operator", t.pool)
	}
	return r, nil
}

// ensureSuccessor grows a fixed-size pool by one, once, and requires the new
// machine to be listed. Nothing is deleted here, so any failure leaves the old
// machine in place.
func (p *Provider) ensureSuccessor(ctx context.Context, r *replacement) error {
	if r.state.Autoscaling {
		return nil
	}
	if !r.started {
		r.before = r.state.Count
		tags := maps.Clone(r.state.Tags)
		if tags == nil {
			tags = map[string]string{}
		}
		tags[replacingTag] = marker(r.machine, r.before)
		if err := p.api.WritePool(ctx, r.pool, r.state, r.before+1, tags); err != nil {
			err = &mutation.Failure{Reason: fmt.Sprintf("azure: growing agent pool %s to replace %s failed; nothing was deleted", r.pool, r.machine), Cause: err}
			if failure := capacityFailure(err); failure != nil {
				return failure
			}
			return err
		}
		r.started = true
		if err := p.reread(ctx, r); err != nil {
			return err
		}
	}
	want := r.before + 1
	if err := p.awaitNewMachine(ctx, r, want); err != nil {
		return err
	}
	if !strings.EqualFold(r.state.ProvisioningState, "Succeeded") || r.state.Count != want || int32(len(r.machines)) != want {
		return fmt.Errorf("azure: agent pool %s lists %d machines at size %d (state %q), not the %d it was grown to: %w",
			r.pool, len(r.machines), r.state.Count, r.state.ProvisioningState, want, cloud.ErrReplacementCapacity)
	}
	return nil
}

// reread reads the replacement's pool and its machines again.
func (p *Provider) reread(ctx context.Context, r *replacement) error {
	var err error
	if r.state, err = p.api.Pool(ctx, r.pool); err != nil {
		return &mutation.Failure{Reason: fmt.Sprintf("azure: reading agent pool %s failed", r.pool), Cause: err}
	}
	if r.machines, err = p.api.Machines(ctx, r.pool); err != nil {
		return &mutation.Failure{Reason: fmt.Sprintf("azure: listing machines of agent pool %s failed", r.pool), Cause: err}
	}
	return nil
}

// awaitNewMachine reads the pool again while it has settled at the grown
// size without listing the new machine yet, until the step's deadline, in
// case the resize is reported done before the machine is listed. A pool that
// still lists too few machines then is left grown and tagged, with the old
// machine, for an operator; it is not a capacity shortage. A wait cut short
// by a stopping controller is no such verdict: the pool stays grown and
// tagged, and the next attempt finds it so and waits again. Without a
// deadline it is read once.
func (p *Provider) awaitNewMachine(ctx context.Context, r *replacement, want int32) error {
	lagging := func() bool {
		return strings.EqualFold(r.state.ProvisioningState, "Succeeded") && r.state.Count == want && int32(len(r.machines)) < want
	}
	_, bounded := ctx.Deadline()
	for bounded && lagging() {
		timer := time.NewTimer(p.machineListEvery())
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
		if ctx.Err() != nil {
			break
		}
		if err := p.reread(ctx, r); err != nil {
			if ctx.Err() != nil {
				break
			}
			return err
		}
	}
	if !lagging() {
		return nil
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return &mutation.Failure{Reason: fmt.Sprintf("azure: stopped waiting for agent pool %s to list its new machine; machine %s was not deleted", r.pool, r.machine), Cause: ctx.Err()}
	}
	return &mutation.Failure{Reason: fmt.Sprintf("azure: agent pool %s is one node larger than before (%d nodes, was %d) and carries the %s tag, but AKS did not list its new machine in time; machine %s was not deleted. "+
		"List the pool's machines with az aks machine list, set the pool to the size you want and remove the tag (docs/cloud-azure.md, When a pool needs an operator)",
		r.pool, r.state.Count, r.before, replacingTag, r.machine), Cause: ctx.Err()}
}

// machineListEvery is how often awaitNewMachine reads the pool: as often as
// the SDK polls an AKS operation.
func (p *Provider) machineListEvery() time.Duration {
	if p.machineListInterval > 0 {
		return p.machineListInterval
	}
	return 15 * time.Second
}

// deleteMachine deletes the machine and, on a grown pool, checks the pool is
// back to its size before dropping the tag.
func (p *Provider) deleteMachine(ctx context.Context, r *replacement) error {
	// Growth can take minutes. Bind the saved name to the pinned ARM
	// path again on the list that confirmed capacity.
	if machineObservation(r.machines, r.machine, r.id) != removefirst.Listed || r.state.Tags[successorTag] != "" ||
		(r.started && (r.state.Autoscaling || r.state.Tags[replacingTag] != marker(r.machine, r.before))) {
		return errors.Join(cloud.ErrNeedsOperator, removefirst.ErrTargetChanged)
	}
	if r.state.deallocates() {
		return errors.New(strings.TrimSuffix(deallocateRefusal, "."))
	}
	if err := p.api.DeleteMachines(ctx, r.pool, []string{r.machine}); err != nil {
		if errors.Is(err, removefirst.ErrRefused) && r.started && !r.state.Autoscaling {
			detail := &removefirst.RefusedAfterGrow{Cause: err, GrownSize: r.state.Count}
			pl, readErr := p.api.Pool(ctx, r.pool)
			if readErr == nil && !pl.Autoscaling && strings.EqualFold(pl.ProvisioningState, "Succeeded") && pl.Count == r.state.Count {
				detail.CurrentSize = pl.Count
			}
			err = detail
		}
		return &mutation.Failure{Reason: fmt.Sprintf("azure: deleting machine %s from agent pool %s failed", r.machine, r.pool), Cause: err}
	}
	if r.state.Autoscaling {
		return p.checkGone(ctx, r.pool, machine{Name: r.machine, ResourceID: r.id}, 0)
	}
	pl, err := p.api.Pool(ctx, r.pool)
	if err != nil {
		return &mutation.Failure{Reason: fmt.Sprintf("azure: reading agent pool %s failed", r.pool), Cause: err}
	}
	return p.finish(ctx, r.pool, pl, r.machine, r.id, r.before)
}

// finish drops the replacement tag once the pool is back to its size. A pool
// still a node larger is never shrunk here: that would delete a machine AKS
// chooses, so it is left for an operator.
func (p *Provider) finish(ctx context.Context, pool string, pl pool, machineName, instanceID string, before int32) error {
	if pl.Autoscaling || instanceID == "" || pl.Tags[successorTag] != "" || pl.Tags[replacingTag] != marker(machineName, before) {
		return cloud.ErrNeedsOperator
	}
	if pl.Count != before {
		return fmt.Errorf("azure: machine %s is deleted but agent pool %s has %d nodes, not %d; it was not shrunk and needs an operator", machineName, pool, pl.Count, before)
	}
	if err := p.checkGone(ctx, pool, machine{Name: machineName, ResourceID: instanceID}, before); err != nil {
		return err
	}
	tags := maps.Clone(pl.Tags)
	delete(tags, replacingTag)
	if err := p.api.WritePool(ctx, pool, pl, pl.Count, tags); err != nil {
		return &mutation.Failure{Reason: fmt.Sprintf("azure: machine %s is replaced; clearing the replacement tag of agent pool %s failed", machineName, pool), Cause: err}
	}
	return nil
}

// marker is the replacing tag's value for machine on a pool of size before.
func marker(machine string, before int32) string {
	return machine + ":" + strconv.Itoa(int(before))
}

// parseMarker reads the replacing tag: the machine being replaced and the
// pool's size before it was grown. No tag is no replacement under way.
func parseMarker(tags map[string]string) (string, int32, error) {
	marker, ok := tags[replacingTag]
	if !ok {
		return "", 0, nil
	}
	name, count, ok := strings.Cut(marker, ":")
	n, err := strconv.ParseInt(count, 10, 32)
	if !ok || name == "" || err != nil || n < 0 {
		return "", 0, fmt.Errorf("malformed %s tag %q", replacingTag, marker)
	}
	return name, int32(n), nil
}
