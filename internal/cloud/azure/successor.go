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

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/mutation"
	"github.com/kubeneuron/kubeneuron/internal/cloud/poolmarker"
	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// successorTag marks a fixed-size pool grown by one for an add-first
// operation: "<operation token>:<count before>". The token is the
// operation's poolmarker.SuccessorToken: the operation names the incident and
// so the node, and the tag is visible to anyone who can read the pool. It is
// written in the same request as the new size, so the pool shows whether the
// request reached AKS, and a retry after a lost answer finds it instead of
// growing the pool again.
const successorTag = "kubeneuron-successor"

// State keys of an Azure successor operation, recorded at the plan.
const (
	stateMachine          = "machine"
	stateSuccessorMachine = "successor_machine"
	stateCount            = "count"
	stateMembers          = "members"
)

var (
	_ cloud.SuccessorProvider  = (*Provider)(nil)
	_ addfirst.IntentsReplacer = (*Provider)(nil)
)

// CheckAddFirst refuses a pool under the cluster autoscaler: its size is the
// autoscaler's, so a successor cannot be added and later taken back.
func (p *Provider) CheckAddFirst(ctx context.Context, instanceID string) error {
	return p.CheckAddFirstInZone(ctx, instanceID, recoverymode.SameZone, nil)
}

// CheckAddFirstInZone applies the selected placement policy before any pool write.
func (p *Provider) CheckAddFirstInZone(ctx context.Context, instanceID string, zone recoverymode.SuccessorZone, zones *[]string) error {
	t, _, pl, err := p.successorPool(ctx, instanceID)
	if err != nil {
		return err
	}
	if zones != nil {
		*zones = slices.Clone(pl.Zones)
		slices.Sort(*zones)
	}
	if t.machine == "" && !pl.deallocates() {
		return &cloud.PoolRefusal{Code: cloud.PoolInstanceMissing, Reason: fmt.Sprintf("instance %s is not a machine of agent pool %s", instanceID, t.pool)}
	}
	return addFirstRefusal(t.pool, pl, zone)
}

func addFirstRefusal(name string, pl pool, zone recoverymode.SuccessorZone) error {
	if pl.deallocates() {
		return &cloud.PoolRefusal{Code: cloud.HoldUnconfirmed, Reason: deallocateRefusal}
	}
	if pl.Autoscaling {
		return &cloud.PoolRefusal{Code: cloud.PoolAutoscaled, Reason: fmt.Sprintf("agent pool %s is under the cluster autoscaler, which owns its size", name)}
	}
	if len(pl.Zones) > 1 && zone != recoverymode.AnyPoolZone {
		return &cloud.PoolRefusal{Code: cloud.PoolMultiZone, Reason: "AKS chooses the zone of a new node in this pool", Action: "use a single-zone node pool, set RemoveFirst in the remediation policy that applies to these nodes, or set replacement.successorZone: AnyPoolZone if workloads on these nodes do not need the original zone"}
	}
	return nil
}

func (p *Provider) successorPool(ctx context.Context, instanceID string) (target, []machine, pool, error) {
	t, machines, err := p.resolve(ctx, instanceID)
	if err != nil {
		return t, nil, pool{}, err
	}
	pl, err := p.api.Pool(ctx, t.pool)
	if err != nil {
		return t, nil, pool{}, &mutation.Failure{Reason: fmt.Sprintf("azure: reading agent pool %s failed", t.pool), Cause: err}
	}
	return t, machines, pl, nil
}

// PrepareSuccessor moves an add-first operation on by one phase; see
// cloud.SuccessorProvider.
func (p *Provider) PrepareSuccessor(ctx context.Context, s cloud.Successor) (cloud.Successor, error) {
	if s.UnrequestedPlan() {
		return s, fmt.Errorf("%w: planned successor has no RequestedAt", cloud.ErrNeedsOperator)
	}
	t, machines, pl, err := p.successorPool(ctx, s.Instance)
	if err != nil {
		return s, err
	}
	op, before, err := parseSuccessorTag(pl.Tags)
	if err != nil {
		return s, fmt.Errorf("azure: agent pool %s: %w: %w", t.pool, cloud.ErrNeedsOperator, err)
	}
	switch s.Phase {
	case "":
		return p.planSuccessor(s, t, machines, pl)
	case cloud.SuccessorPlanned:
		if op == poolmarker.SuccessorToken(s.Operation) {
			// The request reached AKS; its answer was lost.
			s.Phase = cloud.SuccessorRequested
			return s, nil
		}
		return p.requestSuccessor(ctx, s, t, machines, pl)
	case cloud.SuccessorRequested:
		if op != poolmarker.SuccessorToken(s.Operation) {
			return s, fmt.Errorf("azure: agent pool %s no longer carries the %s tag of operation %s: %w", t.pool, successorTag, s.Operation, cloud.ErrNeedsOperator)
		}
		return settleSuccessor(s, t, machines, pl, before)
	case cloud.SuccessorCreated:
		return s, nil
	}
	return s, fmt.Errorf("azure: unknown successor phase %q", s.Phase)
}

func (p *Provider) planSuccessor(s cloud.Successor, t target, machines []machine, pl pool) (cloud.Successor, error) {
	if t.machine == "" {
		return s, fmt.Errorf("%w: instance %s is not a machine of agent pool %s", cloud.ErrAddFirstUnavailable, s.Instance, t.pool)
	}
	if err := addFirstRefusal(t.pool, pl, recoverymode.SuccessorZone(s.State["successor_zone"])); err != nil {
		return s, err
	}
	if !strings.EqualFold(pl.ProvisioningState, "Succeeded") {
		return s, fmt.Errorf("azure: agent pool %s is busy (state %q); retry", t.pool, pl.ProvisioningState)
	}
	names := machineNames(machines)
	s.Pool, s.Phase = t.pool, cloud.SuccessorPlanned
	zone := s.State["successor_zone"]
	s.State = map[string]string{
		stateMachine: t.machine,
		stateCount:   strconv.Itoa(int(pl.Count)),
		stateMembers: strings.Join(names, ","),
	}
	if zone == string(recoverymode.AnyPoolZone) {
		s.State["successor_zone"] = zone
		zones := slices.Clone(pl.Zones)
		slices.Sort(zones)
		s.State["pool_zones"] = strings.Join(zones, ",")
	}
	return s, nil
}

// requestSuccessor grows the pool by one, with the operation's tag, if it is
// still as planned. One replacement runs per pool at a time.
func (p *Provider) requestSuccessor(ctx context.Context, s cloud.Successor, t target, machines []machine, pl pool) (cloud.Successor, error) {
	if t.machine == "" || successorTargetChanged(s, t, machines) {
		return s, cloud.ErrNeedsOperator
	}
	if _, _, err := parseMarker(pl.Tags); err != nil {
		return s, cloud.ErrNeedsOperator
	}
	if refusal := markedPool(t.pool, pl.Tags, ""); refusal != nil {
		return s, refusal
	}
	if err := addFirstRefusal(t.pool, pl, recoverymode.SuccessorZone(s.State["successor_zone"])); err != nil {
		return s, err
	}
	if !strings.EqualFold(pl.ProvisioningState, "Succeeded") {
		return s, fmt.Errorf("azure: agent pool %s is busy (state %q); retry", t.pool, pl.ProvisioningState)
	}
	before, members, err := plannedPool(s)
	if err != nil {
		return s, err
	}
	if pl.Count != before || !sameMembers(machineNames(machines), members) {
		return s, &cloud.PoolRefusal{Code: cloud.HoldUnconfirmed, Reason: fmt.Sprintf("agent pool %s changed since the successor was planned (%d machines at size %d, planned %d at %d)",
			t.pool, len(machines), pl.Count, len(members), before)}
	}
	tags := maps.Clone(pl.Tags)
	if tags == nil {
		tags = map[string]string{}
	}
	tags[successorTag] = poolmarker.SuccessorToken(s.Operation) + ":" + strconv.Itoa(int(before))
	if err := p.api.WritePool(ctx, t.pool, pl, before+1, tags); err != nil {
		err = &mutation.Failure{Reason: fmt.Sprintf("azure: growing agent pool %s for a successor of %s failed", t.pool, t.machine), Cause: err}
		if failure := capacityFailure(err); failure != nil {
			return s, failure
		}
		return s, err
	}
	s.Phase = cloud.SuccessorRequested
	return s, nil
}

// settleSuccessor names the successor once the grown pool has settled with
// exactly one machine that was not there at the plan.
func settleSuccessor(s cloud.Successor, t target, machines []machine, pl pool, before int32) (cloud.Successor, error) {
	switch {
	case !strings.EqualFold(pl.ProvisioningState, "Succeeded") && !strings.EqualFold(pl.ProvisioningState, "Failed"):
		return s, nil // still scaling
	}
	added, err := addedMachines(s, machines)
	if err != nil {
		return s, err
	}
	if strings.EqualFold(pl.ProvisioningState, "Failed") {
		if len(added) == 0 {
			// No machine came: the release can put the pool back.
			return s, fmt.Errorf("azure: agent pool %s failed to add a node for operation %s: %w", t.pool, s.Operation, cloud.ErrReplacementCapacity)
		}
		return s, fmt.Errorf("azure: agent pool %s failed while grown for operation %s (state Failed): %w", t.pool, s.Operation, cloud.ErrNeedsOperator)
	}
	if pl.Count != before+1 || len(added) != 1 {
		return s, fmt.Errorf("azure: agent pool %s settled at size %d with %d new machines for operation %s, not one at %d: %w",
			t.pool, pl.Count, len(added), s.Operation, before+1, cloud.ErrNeedsOperator)
	}
	if !matchesGrowth(s, pl, machines, added, before) || successorTargetChanged(s, t, machines) || t.machine == "" || pl.Tags[replacingTag] != "" {
		return s, cloud.ErrNeedsOperator
	}
	s.Phase, s.ProviderID = cloud.SuccessorCreated, added[0].providerID()
	s.State = maps.Clone(s.State)
	s.State[stateSuccessorMachine] = added[0].Name
	return s, nil
}

// Do not grow, delete or settle if either pinned identity now refers to
// a different machine. A successor cannot be one of the planned members.
func successorTargetChanged(s cloud.Successor, t target, machines []machine) bool {
	if !strings.EqualFold(t.pool, s.Pool) || machineObservation(machines, s.State[stateMachine], s.Instance) == removefirst.IdentityChanged {
		return true
	}
	if s.Phase == cloud.SuccessorCreated {
		name := s.State[stateSuccessorMachine]
		if name == "" || s.ProviderID == "" || machineObservation(machines, name, strings.TrimPrefix(s.ProviderID, "azure://")) == removefirst.IdentityChanged {
			return true
		}
		if m, ok := machineByProviderID(machines, s.ProviderID); ok {
			return slices.Contains(strings.Split(s.State[stateMembers], ","), strings.ToLower(m.Name)) || machineObservation(machines, m.Name, m.ResourceID) != removefirst.Listed
		}
	}
	return false
}

func matchesGrowth(s cloud.Successor, pl pool, machines, added []machine, before int32) bool {
	count, originals, err := plannedPool(s)
	if err != nil || count != before || int32(len(originals)) != before || pl.Autoscaling || (pl.Count != before+1 && (len(added) != 0 || pl.Count != before)) {
		return false
	}
	return sameMembers(machineNames(machines), append(originals, machineNames(added)...))
}

// ReleaseSuccessor undoes an abandoned operation; see cloud.SuccessorProvider.
func (p *Provider) ReleaseSuccessor(ctx context.Context, s cloud.Successor) error {
	if s.UnrequestedPlan() {
		return nil
	}
	t, machines, pl, err := p.successorPool(ctx, s.Instance)
	if err != nil {
		return err
	}
	if successorTargetChanged(s, t, machines) {
		return cloud.ErrNeedsOperator
	}
	op, before, err := parseSuccessorTag(pl.Tags)
	if err != nil {
		return fmt.Errorf("azure: agent pool %s: %w: %w", t.pool, cloud.ErrNeedsOperator, err)
	}
	if s.Phase == cloud.SuccessorCreated {
		// Once the pinned machine may be gone, the successor serves in its
		// place: removing it could leave the pool without either.
		switch obs := replacementObservation(s, t, machines, pl); {
		case obs == addfirst.Settled:
			return fmt.Errorf("azure: machine %s of operation %s was deleted from agent pool %s, and successor %s serves in its place: %w: %w", s.State[stateMachine], s.Operation, t.pool, s.ProviderID, cloud.ErrNeedsOperator, addfirst.ErrOldInstanceGone)
		case t.machine == "":
			return fmt.Errorf("azure: machine %s of operation %s is no longer in agent pool %s, so successor %s stays: %w", s.State[stateMachine], s.Operation, t.pool, s.ProviderID, cloud.ErrNeedsOperator)
		case obs == addfirst.Deleting:
			return fmt.Errorf("azure: agent pool %s may be deleting machine %s of operation %s (state %q, %d nodes), so successor %s stays: %w", t.pool, s.State[stateMachine], s.Operation, pl.ProvisioningState, pl.Count, s.ProviderID, cloud.ErrNeedsOperator)
		}
	}
	if op == poolmarker.SuccessorToken(s.Operation) && (strconv.Itoa(int(before)) != s.State[stateCount] || pl.Tags[replacingTag] != "" || t.machine == "") {
		return cloud.ErrNeedsOperator
	}
	if op != poolmarker.SuccessorToken(s.Operation) {
		if op != "" || pl.Tags[replacingTag] != "" {
			return cloud.ErrNeedsOperator
		}
		if s.Phase == cloud.SuccessorPlanned {
			return nil // the tag goes with the new size: nothing reached AKS
		}
		if untouched, err := asPlanned(s, machines, pl); err != nil || !untouched {
			return fmt.Errorf("azure: agent pool %s no longer carries the %s tag of operation %s: %w", t.pool, successorTag, s.Operation, cloud.ErrNeedsOperator)
		}
		return nil // released before: the pool is as planned
	}
	if !strings.EqualFold(pl.ProvisioningState, "Succeeded") && !strings.EqualFold(pl.ProvisioningState, "Failed") {
		return fmt.Errorf("azure: agent pool %s is still scaling for operation %s (state %q): %w", t.pool, s.Operation, pl.ProvisioningState, cloud.ErrNeedsOperator)
	}
	added, err := addedMachines(s, machines)
	if err != nil {
		return err
	}
	// Cancellation may undo only this growth. A missing original cannot
	// be offset by a newly listed replacement or by the desired count.
	if !matchesGrowth(s, pl, machines, added, before) {
		return cloud.ErrNeedsOperator
	}
	if len(added) == 0 && pl.Count == before && strings.EqualFold(pl.ProvisioningState, "Succeeded") {
		// The successor is gone and the pool is at its size: only the tag of
		// an earlier release is left.
		return p.closeSuccessor(ctx, s, before, machine{ResourceID: strings.TrimPrefix(s.ProviderID, "azure://")}, true)
	}
	if s.Phase == cloud.SuccessorCreated {
		successor, ok := machineByProviderID(machines, s.ProviderID)
		if !ok || len(added) != 1 || added[0].Name != successor.Name {
			return fmt.Errorf("azure: agent pool %s does not hold just the successor %s of operation %s: %w", t.pool, s.ProviderID, s.Operation, cloud.ErrNeedsOperator)
		}
		if pl.deallocates() {
			return fmt.Errorf("%w: %s", cloud.ErrNeedsOperator, deallocateRefusal)
		}
		if err := p.api.DeleteMachines(ctx, t.pool, []string{successor.Name}); err != nil {
			return &mutation.Failure{Reason: fmt.Sprintf("azure: deleting successor %s from agent pool %s: the result is unknown", successor.Name, t.pool), Cause: errors.Join(cloud.ErrNeedsOperator, err)}
		}
		return p.closeSuccessor(ctx, s, before, successor, true)
	}
	if len(added) != 0 {
		return fmt.Errorf("azure: agent pool %s has %d machines that were not there at the plan of operation %s: %w", t.pool, len(added), s.Operation, cloud.ErrNeedsOperator)
	}
	// No machine came: restore the size and drop the tag in one write.
	tags := maps.Clone(pl.Tags)
	delete(tags, successorTag)
	if err := p.api.WritePool(ctx, t.pool, pl, before, tags); err != nil {
		return &mutation.Failure{Reason: fmt.Sprintf("azure: restoring agent pool %s to size %d failed", t.pool, before), Cause: err}
	}
	return nil
}

// ReplaceWithSuccessor deletes the pinned machine once its successor of the
// same operation is in the pool, and leaves the pool at its size before the
// request. A delete whose result is unknown needs an operator: retrying it
// blindly, or releasing the successor, could leave the pool with neither.
func (p *Provider) ReplaceWithSuccessor(ctx context.Context, s cloud.Successor) error {
	return p.ReplaceWithSuccessorIntents(ctx, s, addfirst.Intents{})
}

// ReplaceWithSuccessorIntents is ReplaceWithSuccessor that tells
// intents.Found NoPoolMachine when the pool, still tagged for the operation,
// lists no machine for the pinned instance, no delete is sent, and the pool
// is then closed at its size before the request; and MachineDeleteRefused,
// with the error returned as before, when Azure refused the delete.
func (p *Provider) ReplaceWithSuccessorIntents(ctx context.Context, s cloud.Successor, intents addfirst.Intents) error {
	t, machines, pl, err := p.successorPool(ctx, s.Instance)
	if err != nil {
		return err
	}
	if successorTargetChanged(s, t, machines) {
		return cloud.ErrNeedsOperator
	}
	op, before, err := parseSuccessorTag(pl.Tags)
	if err != nil {
		return fmt.Errorf("azure: agent pool %s: %w: %w", t.pool, cloud.ErrNeedsOperator, err)
	}
	if op != poolmarker.SuccessorToken(s.Operation) {
		if op == "" && pl.Tags[replacingTag] == "" && t.machine == "" {
			return nil // replaced and closed on an earlier call
		}
		return fmt.Errorf("azure: agent pool %s no longer carries the %s tag of operation %s: %w", t.pool, successorTag, s.Operation, cloud.ErrNeedsOperator)
	}
	if strconv.Itoa(int(before)) != s.State[stateCount] || pl.Tags[replacingTag] != "" {
		return cloud.ErrNeedsOperator
	}
	if _, ok := machineByProviderID(machines, s.ProviderID); !ok {
		return fmt.Errorf("azure: successor %s of operation %s is not in agent pool %s: %w", s.ProviderID, s.Operation, t.pool, cloud.ErrNeedsOperator)
	}
	if t.machine != "" {
		added, err := addedMachines(s, machines)
		if err != nil || len(added) != 1 || !matchesGrowth(s, pl, machines, added, before) {
			return cloud.ErrNeedsOperator
		}
		if pl.deallocates() {
			return errors.New(strings.TrimSuffix(deallocateRefusal, "."))
		}
		if t.machine != s.State[stateMachine] {
			return fmt.Errorf("azure: instance %s is machine %s, not the planned %s: %w", s.Instance, t.machine, s.State[stateMachine], cloud.ErrNeedsOperator)
		}
		if err := p.api.DeleteMachines(ctx, t.pool, []string{t.machine}); err != nil {
			// The caller reads from the pool whether the replacement is done
			// all the same: a refused delete is told so it is not called removed.
			if errors.Is(err, removefirst.ErrRefused) && intents.Found != nil {
				intents.Found(addfirst.MachineDeleteRefused)
			}
			return &mutation.Failure{Reason: fmt.Sprintf("azure: deleting machine %s from agent pool %s: the result is unknown", t.machine, t.pool), Cause: errors.Join(cloud.ErrNeedsOperator, err)}
		}
		return p.closeSuccessor(ctx, s, before, machine{Name: t.machine, ResourceID: s.Instance}, false)
	}
	if err := p.closeSuccessor(ctx, s, before, machine{Name: s.State[stateMachine], ResourceID: s.Instance}, false); err != nil {
		return err
	}
	if intents.Found != nil {
		intents.Found(addfirst.NoPoolMachine)
	}
	return nil
}

// closeSuccessor drops the operation's tag once the pool is back to its size.
// A pool still a node larger is never shrunk here: AKS would choose which
// machine goes.
func (p *Provider) closeSuccessor(ctx context.Context, s cloud.Successor, before int32, removed machine, releasing bool) error {
	name, operation := s.Pool, s.Operation
	pl, err := p.api.Pool(ctx, name)
	if err != nil {
		err = errors.Join(cloud.ErrNeedsOperator, err)
		return &mutation.Failure{Reason: fmt.Sprintf("azure: reading agent pool %s failed", name), Cause: err}
	}
	if pl.Autoscaling {
		return cloud.ErrNeedsOperator
	}
	if pl.Count != before {
		return fmt.Errorf("azure: agent pool %s has %d nodes after operation %s, not %d; it was not shrunk: %w", name, pl.Count, operation, before, cloud.ErrNeedsOperator)
	}
	op, count, err := parseSuccessorTag(pl.Tags)
	if err != nil || op != poolmarker.SuccessorToken(operation) || count != before || pl.Tags[replacingTag] != "" {
		return cloud.ErrNeedsOperator
	}
	members, err := p.api.Machines(ctx, name)
	if err != nil {
		return errors.Join(cloud.ErrNeedsOperator, err)
	}
	if successorTargetChanged(s, target{pool: name}, members) || machineObservation(members, removed.Name, removed.ResourceID) != removefirst.Deleted {
		return cloud.ErrNeedsOperator
	}
	if releasing {
		if planned, err := asPlanned(s, members, pl); err != nil || !planned || machineObservation(members, s.State[stateMachine], s.Instance) != removefirst.Listed {
			return cloud.ErrNeedsOperator
		}
	} else if _, ok := machineByProviderID(members, s.ProviderID); !ok || int32(len(members)) != before {
		return cloud.ErrNeedsOperator
	}
	tags := maps.Clone(pl.Tags)
	delete(tags, successorTag)
	if err := p.api.WritePool(ctx, name, pl, pl.Count, tags); err != nil {
		return &mutation.Failure{Reason: fmt.Sprintf("azure: the operation is done; clearing the %s tag of agent pool %s failed", successorTag, name), Cause: err}
	}
	return nil
}

// asPlanned reports whether the pool has settled exactly as it was planned:
// its size and machines.
func asPlanned(s cloud.Successor, machines []machine, pl pool) (bool, error) {
	before, members, err := plannedPool(s)
	if err != nil {
		return false, err
	}
	return strings.EqualFold(pl.ProvisioningState, "Succeeded") && pl.Count == before && sameMembers(machineNames(machines), members), nil
}

func plannedPool(s cloud.Successor) (int32, []string, error) {
	n, err := strconv.ParseInt(s.State[stateCount], 10, 32)
	if err != nil || s.State[stateMembers] == "" {
		return 0, nil, fmt.Errorf("azure: successor operation %s has no recorded plan", s.Operation)
	}
	return int32(n), strings.Split(s.State[stateMembers], ","), nil
}

func addedMachines(s cloud.Successor, machines []machine) ([]machine, error) {
	_, members, err := plannedPool(s)
	if err != nil {
		return nil, err
	}
	var added []machine
	for _, m := range machines {
		if !slices.ContainsFunc(members, func(n string) bool { return strings.EqualFold(n, m.Name) }) {
			added = append(added, m)
		}
	}
	return added, nil
}

// machineNames lists machine names, lowercased and sorted.
func machineNames(machines []machine) []string {
	names := make([]string, 0, len(machines))
	for _, m := range machines {
		names = append(names, strings.ToLower(m.Name))
	}
	slices.Sort(names)
	return names
}

func sameMembers(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

func machineByProviderID(machines []machine, providerID string) (machine, bool) {
	id := strings.TrimPrefix(providerID, "azure://")
	for _, m := range machines {
		if strings.EqualFold(m.ResourceID, id) {
			return m, true
		}
	}
	return machine{}, false
}

// parseSuccessorTag reads the successor tag: the operation token and the pool's
// size before it was grown. No tag is no operation under way.
func parseSuccessorTag(tags map[string]string) (string, int32, error) {
	v, ok := tags[successorTag]
	if !ok {
		return "", 0, nil
	}
	i := strings.LastIndex(v, ":")
	if i <= 0 {
		return "", 0, fmt.Errorf("malformed %s tag %q", successorTag, v)
	}
	n, err := strconv.ParseInt(v[i+1:], 10, 32)
	if err != nil || n < 0 {
		return "", 0, fmt.Errorf("malformed %s tag %q", successorTag, v)
	}
	return v[:i], int32(n), nil
}
