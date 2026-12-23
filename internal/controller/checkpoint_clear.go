// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/checkpoint"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A checkpoint request is an annotation on a workload, so it outlives the
// step that wrote it. This file removes it once the incident it names is
// closed or belongs to a person: a workload that starts to look for a request
// later must not save, and perhaps exit, for a repair that is over.
//
// The workloads themselves are the record of what is left to remove. They
// are read in full once per process and then every checkpointListEvery, so a
// request survives neither a restart nor a change of leader; in between, only
// the requests this process sent are looked at.

const (
	// checkpointListEvery is the time between two reads of every workload in
	// the cluster for requests this process does not know of.
	checkpointListEvery = time.Hour
	// checkpointClearBudget bounds one pass, and checkpointClearTimeout one
	// removal in it. What a pass does not reach, the next one does.
	checkpointClearBudget  = 30 * time.Second
	checkpointClearTimeout = 5 * time.Second
)

var (
	// errCheckpointSwitchedOff refuses a request whose step started before
	// checkpoint coordination was switched off.
	errCheckpointSwitchedOff = errors.New("checkpoint coordination is switched off")
	// errCheckpointClearBusy means a request is being written right now.
	errCheckpointClearBusy = errors.New("a checkpoint request is being written")
)

// checkpointRequests is what this process knows of the requests in the
// cluster. The zero value is ready to use.
type checkpointRequests struct {
	// stamping is held for reading by every write of a request and for
	// writing by every removal. A removal decides on the incident as it is
	// stored; under the lock no request of that incident can be on its way.
	stamping sync.RWMutex

	mu sync.Mutex
	// known holds every request that may be on a workload. The value is true
	// once its incident was read closed, or with a person: from then on the
	// request goes even if retention removes the incident first.
	known map[platform.StampedWorkload]bool
	// awaited counts the steps that wait on another incident's request.
	awaited  map[platform.StampedWorkload]int
	listedAt time.Time
}

func (r *checkpointRequests) note(stamped ...platform.StampedWorkload) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.known == nil {
		r.known = map[platform.StampedWorkload]bool{}
	}
	for _, s := range stamped {
		if _, ok := r.known[s]; !ok {
			r.known[s] = false
		}
	}
}

func (r *checkpointRequests) forget(s platform.StampedWorkload) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.known, s)
}

func (r *checkpointRequests) snapshot() map[platform.StampedWorkload]bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return maps.Clone(r.known)
}

// settled records that the incident of s was read closed or with a person.
func (r *checkpointRequests) settled(s platform.StampedWorkload) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.known[s]; ok {
		r.known[s] = true
	}
}

// await keeps s on its workload until ctx ends.
func (r *checkpointRequests) await(ctx context.Context, s platform.StampedWorkload) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.awaited == nil {
		r.awaited = map[platform.StampedWorkload]int{}
	}
	r.awaited[s]++
	context.AfterFunc(ctx, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.awaited[s]--; r.awaited[s] == 0 {
			delete(r.awaited, s)
		}
	})
}

func (r *checkpointRequests) isAwaited(s platform.StampedWorkload) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.awaited[s] > 0
}

func (r *checkpointRequests) listDue(now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.listedAt.IsZero() || !now.Before(r.listedAt.Add(checkpointListEvery))
}

func (r *checkpointRequests) listed(at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.listedAt = at
}

// stampCheckpoint is the one place a request is written from. The request is
// noted before the write, so one that the API server applied although the
// answer was lost is removed too.
//
// The switch is read live, not from the configuration the step is pinned to:
// once coordination is off, nothing is written that nobody will remove.
func (c *Controller) stampCheckpoint(ctx context.Context, checkpointer platform.WorkloadCheckpointer, policy checkpoint.Policy, node string, w platform.Workload, req checkpoint.Request) (checkpoint.Request, error) {
	r := &c.checkpointRequests
	r.stamping.RLock()
	defer r.stamping.RUnlock()
	if err := ctx.Err(); err != nil {
		return checkpoint.Request{}, err
	}
	if !c.runtime.Load().Checkpoint.Enabled {
		return checkpoint.Request{}, errCheckpointSwitchedOff
	}
	s := platform.StampedWorkload{Namespace: w.Namespace, Name: w.Name, UID: w.UID, IncidentID: req.IncidentID}
	r.note(s)
	inForce, err := checkpointer.RequestCheckpoint(ctx, policy, node, w, req)
	if errors.Is(err, platform.ErrCheckpointForeignRequest) && inForce.IncidentID != "" {
		// The step may go on to wait on that request. Its own incident may
		// close meanwhile; the request then stays until this step is done.
		s.IncidentID = inForce.IncidentID
		r.await(ctx, s)
	}
	return inForce, err
}

// clearCheckpointRequests removes the requests of the incidents that are
// closed or with a person. It reports false when it could not see every
// request or read every incident, so store retention does not take that pass
// as having seen them.
//
// The live DryRun gate is not consulted, as for the withdrawal of an advisory:
// what was written outside DryRun is removed inside it. An incident that is
// itself DryRun wrote nothing, and nothing is removed for it.
func (c *Controller) clearCheckpointRequests(ctx context.Context) bool {
	checkpointer, ok := c.platform.(platform.WorkloadCheckpointer)
	if !ok || !c.runtimeConfig(ctx).Checkpoint.Enabled {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, checkpointClearBudget)
	defer cancel()
	r := &c.checkpointRequests
	if now := c.checkpointNowFunc()(); r.listDue(now) {
		stamped, err := checkpointer.ListCheckpointRequests(ctx)
		if err != nil {
			c.log.Warn("listing the workloads that carry a checkpoint request failed, will retry", "err", stepLogError(err))
			return false
		}
		r.note(stamped...)
		r.listed(now)
	}
	known := r.snapshot()
	incidents, err := c.checkpointIncidents(ctx, slices.Collect(maps.Keys(known)))
	if err != nil {
		c.log.Warn("reading the incidents of checkpoint requests failed, keeping the requests", "err", err)
		return false
	}
	for s, settled := range known {
		inc := incidents[s.IncidentID]
		switch {
		case inc == nil && !settled, inc != nil && inc.DryRun:
			// The value may have been written by anyone who may write the
			// workload. An incident this store does not know is not ours to
			// clean up after.
			r.forget(s)
			continue
		case inc != nil && !inc.State.Halted():
			continue
		}
		r.settled(s)
		if err := c.clearCheckpointRequest(ctx, checkpointer, s, c.checkpointRequestOver); err != nil {
			c.logCheckpointClear(s, err)
		}
	}
	return true
}

// checkpointIncidents reads the incidents that stamped names, by ID.
func (c *Controller) checkpointIncidents(ctx context.Context, stamped []platform.StampedWorkload) (map[string]*types.Incident, error) {
	ids := make([]string, 0, len(stamped))
	for _, s := range stamped {
		ids = append(ids, s.IncidentID)
	}
	slices.Sort(ids)
	incidents := map[string]*types.Incident{}
	for batch := range slices.Chunk(slices.Compact(ids), 256) {
		rows, err := c.store.ListIncidents(ctx, store.IncidentFilter{IDs: batch})
		if err != nil {
			return nil, err
		}
		for _, inc := range rows {
			incidents[inc.ID] = inc
		}
	}
	return incidents, nil
}

// checkpointRequestOver says whether nobody will act on the request s of inc
// any more; inc is nil once retention removed it. The deadline alone does not say so: a step that is tried again relies
// on the deadline it left on the workload, so that no retry waits twice.
//
// A cloud interruption that went to a person is different: the cloud still
// takes the node, so its request stands until the deadline it gave.
func (c *Controller) checkpointRequestOver(ctx context.Context, s platform.StampedWorkload, inc *types.Incident) (bool, error) {
	if c.checkpointRequests.isAwaited(s) {
		return false, nil
	}
	if inc == nil {
		return true, nil
	}
	if !inc.State.Halted() {
		return false, nil
	}
	if inc.Class != types.ClassCloudInterruption || inc.State == types.StateResolved {
		return true, nil
	}
	warning, found, _, err := c.pendingWarning(ctx, inc)
	if err != nil {
		return false, err
	}
	return !found || !c.checkpointNowFunc()().Before(warning.DeadlineAt), nil
}

// clearCheckpointRequest removes one request, if over still says so of its
// incident as it is stored now. A request that has to stay is no error. An
// error leaves it known, for the next pass.
func (c *Controller) clearCheckpointRequest(ctx context.Context, checkpointer platform.WorkloadCheckpointer, s platform.StampedWorkload, over func(context.Context, platform.StampedWorkload, *types.Incident) (bool, error)) error {
	r := &c.checkpointRequests
	// Never Lock: it would hold back every new request behind a write that
	// hangs.
	if !r.stamping.TryLock() {
		return errCheckpointClearBusy
	}
	defer r.stamping.Unlock()
	ctx, cancel := context.WithTimeout(ctx, checkpointClearTimeout)
	defer cancel()
	inc, err := c.store.GetIncident(ctx, s.IncidentID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		// The caller read it before; retention removed it since.
		inc = nil
	case err != nil:
		return err
	}
	if ok, err := over(ctx, s, inc); err != nil || !ok {
		return err
	}
	cleared, err := checkpointer.ClearCheckpointRequest(ctx, s)
	if err != nil {
		return err
	}
	r.forget(s)
	if cleared {
		c.log.Info("checkpoint: removed the request of a finished incident",
			"incident", s.IncidentID, "workload", s.Namespace+"/"+s.Name)
	}
	return nil
}

// logCheckpointClear logs the first failed removal of a request. The next
// pass tries again, and a busy lock is no failure.
func (c *Controller) logCheckpointClear(s platform.StampedWorkload, err error) {
	if errors.Is(err, errCheckpointClearBusy) || !c.logOnce.first("checkpoint-clear/"+s.IncidentID+"/"+s.UID) {
		return
	}
	c.log.Warn("checkpoint: could not remove the request of a finished incident, will retry",
		"incident", s.IncidentID, "workload", s.Namespace+"/"+s.Name, "err", stepLogError(err))
}
