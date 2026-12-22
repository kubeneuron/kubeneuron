// SPDX-License-Identifier: Apache-2.0

package gcp

import (
	"context"
	"fmt"
	"slices"
	"strconv"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/mutation"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// GKE keeps the node count per zone it last set. Growing a pool for a
// successor raises it, and deleting an instance through the instance group
// does not lower it, so after an add-first operation it counts one node more
// than the pool has.

var _ addfirst.SizeRecorder = (*Provider)(nil)

// ObserveRecordedSize compares GKE's record of the pool's size with its
// instance group; see addfirst.SizeRecorder.
func (p *Provider) ObserveRecordedSize(ctx context.Context, s cloud.Successor) (addfirst.RecordedSize, error) {
	before, _, err := plannedPool(s)
	if err != nil {
		return addfirst.RecordedSize{}, err
	}
	out := addfirst.RecordedSize{Size: perZone(before), Command: p.recordCommand(s.Pool, before)}
	planned, err := parseGroup(s.State[stateGroup])
	if err != nil {
		return out, fmt.Errorf("gcp: successor operation %s has no recorded plan: %w", s.Operation, err)
	}
	// The operations are listed before the pool is read: a change that ended
	// before the list shows in the pool, one that runs shows in the list.
	ops, err := p.api.Operations(ctx)
	if err != nil {
		return out, &mutation.Failure{Reason: "gcp: listing GKE operations failed", Cause: err}
	}
	c, err := p.api.Cluster(ctx)
	if err != nil {
		return out, fmt.Errorf("gcp: reading GKE cluster %s: %w", p.cluster, err)
	}
	pl, ok := c.pool(s.Pool)
	if !ok {
		out.State, out.Command = addfirst.SizeGone, ""
		return out, nil
	}
	if c.Autopilot || pl.Autoscaling {
		out.State = addfirst.SizeAutoscaled
		return out, nil
	}
	if _, running := p.running(ops, pl.Name); running {
		out.State = addfirst.SizeWaiting
		return out, nil
	}
	if !slices.Equal(pl.Groups, []groupRef{planned}) {
		out.State, out.Command = addfirst.SizeUnclear, ""
		out.Why = fmt.Sprintf("the zones of node pool %s changed since the replacement was planned", pl.Name)
		return out, nil
	}
	g, err := p.api.Group(ctx, planned)
	if err != nil {
		return out, fmt.Errorf("gcp: reading instance group %s: %w", planned.name, err)
	}
	if !g.Stable {
		out.State = addfirst.SizeWaiting
		return out, nil
	}
	out.Now = perZone(g.TargetSize)
	recorded := pl.InitialNodeCount
	if recorded > 0 {
		out.Recorded = perZone(recorded)
	}
	was, err := strconv.ParseInt(s.State[stateRecorded], 10, 32)
	known := err == nil && was > 0
	switch {
	case recorded > 0 && recorded == g.TargetSize:
		out.State = addfirst.SizeRecorded
	case recorded > 0 && recorded < g.TargetSize:
		out.State = addfirst.SizeSmaller
	case g.TargetSize != before:
		out.State, out.Command = addfirst.SizeUnclear, p.recordCommand(pl.Name, g.TargetSize)
		out.Why = fmt.Sprintf("node pool %s has %s now, not the %d it had before the replacement", pl.Name, perZone(g.TargetSize), before)
	case !known:
		out.State = addfirst.SizeUnclear
		out.Why = fmt.Sprintf("the node count GKE had on record for node pool %s before the replacement is not known", pl.Name)
	case int64(before) < was:
		out.State, out.Command = addfirst.SizeUnclear, p.sizeCommands(pl.Name, before, int32(was))
		out.Why = fmt.Sprintf("node pool %s had %s before the replacement, fewer than the %d GKE had on record", pl.Name, perZone(before), was)
	default:
		out.State = addfirst.SizeStale
	}
	return out, nil
}

// SetRecordedSize has GKE set the pool to the size it already has, which
// changes only GKE's record; see addfirst.SizeRecorder. GKE takes no
// precondition with a size, so the pool is read again right before the write,
// and the operations once more after it. A change of the pool after that read
// is not seen, and is overwritten, unless an operation of it still runs at the
// last list.
func (p *Provider) SetRecordedSize(ctx context.Context, s cloud.Successor) (addfirst.RecordedSize, error) {
	out, err := p.ObserveRecordedSize(ctx, s)
	if err != nil || out.State != addfirst.SizeStale {
		return out, err
	}
	before, _, err := plannedPool(s)
	if err != nil {
		return out, err
	}
	ops, err := p.api.Operations(ctx)
	if err != nil {
		out.State = addfirst.SizeUnknown
		return out, &mutation.Failure{Reason: "gcp: listing GKE operations failed", Cause: err}
	}
	if _, running := p.running(ops, s.Pool); running {
		out.State = addfirst.SizeWaiting
		return out, nil
	}
	if _, err := p.api.SetPoolSize(ctx, s.Pool, before); err != nil {
		fail := &mutation.Failure{Reason: fmt.Sprintf("gcp: recording the size of node pool %s failed", s.Pool), Cause: err}
		if notAccepted(err) {
			return out, sizeRefusal{fail}
		}
		return out, fail
	}
	return out, nil
}

// sizeRefusal is a write that GKE did not accept. It reads as the failure,
// and is addfirst.ErrSizeRefused as well.
type sizeRefusal struct{ err error }

func (r sizeRefusal) Error() string   { return r.err.Error() }
func (r sizeRefusal) Unwrap() []error { return []error{addfirst.ErrSizeRefused, r.err} }

// recordCommand is how a person has GKE record the size a pool has.
func (p *Provider) recordCommand(pool string, size int32) string {
	return fmt.Sprintf("%s to record the size it has now, %s", p.restoreCommand(pool, size), perZone(size))
}
