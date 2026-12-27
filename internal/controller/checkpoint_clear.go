// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kubeneuron/kubeneuron/internal/checkpoint"
	"github.com/kubeneuron/kubeneuron/internal/inventory"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A checkpoint request is an annotation on a workload, so it outlives the
// step that wrote it. This file removes it once the incident it names is
// closed or belongs to a person: a workload that starts to look for a request
// later must not save, and perhaps exit, for a repair that is over.
//
// An advisory (advisory.go) outlives its approval round the same way. The end
// of the round withdraws it at once, with one attempt; what that attempt
// missed, and a notice whose round was approved but whose workload is still
// there when the incident ends, is withdrawn here. Such a notice is marked,
// never removed. A stamp is either of the two, and to clear a stamp is to
// remove the request or to withdraw the notice.
//
// The workloads themselves are the record of what is left to remove. They
// are read in full once per process and then every checkpointListEvery, so a
// stamp survives neither a restart nor a change of leader; in between, only
// the stamps this process wrote are looked at.

const (
	// checkpointListEvery is the time between two reads of every workload in
	// the cluster for stamps this process does not know of.
	checkpointListEvery = time.Hour
	// checkpointClearBudget bounds one pass, and checkpointClearTimeout one
	// write in it. What a pass does not reach, the next one does.
	checkpointClearBudget  = 30 * time.Second
	checkpointClearTimeout = 5 * time.Second
)

var (
	// errCheckpointSwitchedOff refuses a request whose step started before
	// checkpoint coordination was switched off.
	errCheckpointSwitchedOff = errors.New("checkpoint coordination is switched off")
	// errAdvisoriesSwitchedOff refuses a notice whose round started before
	// advisories were switched off.
	errAdvisoriesSwitchedOff = errors.New("checkpoint advisories are switched off")
	// errCheckpointClearBusy means a stamp is being written right now.
	errCheckpointClearBusy = errors.New("a checkpoint request or notice is being written")
)

// What janitorGaps calls the reads behind the checkpoint clean-up.
const (
	gapWorkloads       = "checkpoint requests and notices on the workloads"
	gapStampIncidents  = "incidents of checkpoint requests and notices"
	gapPublishedConfig = "published configuration"
)

// checkpointUnread is the error of a read without which nobody knows whether a
// stamp is over.
type checkpointUnread struct{ error }

func (e checkpointUnread) Unwrap() error { return e.error }

// checkpointStamps is what this process knows of the stamps in the
// cluster. The zero value is ready to use.
type checkpointStamps struct {
	// stamping is held for reading by every step or round that writes to a
	// workload and for writing by the clearing of a stamp. That decides on the
	// incident as it is stored; under the lock no stamp of that incident can
	// be on its way.
	stamping sync.RWMutex

	mu sync.Mutex
	// known holds every stamp that may be on a workload.
	known map[platform.StampedWorkload]stampNote
	// awaited counts the steps that wait on another incident's request.
	awaited  map[platform.StampedWorkload]int
	listedAt time.Time
	// listedFor is the switch-off, as the operator named it, for which the
	// workloads were last read.
	listedFor string
}

// stampNote is what is known of one stamp.
type stampNote struct {
	// ours is true once the stamp was found with this installation's mark, or
	// its incident was read closed or with a person: from then on the stamp is
	// cleared even if the store does not know the incident, because retention
	// removed it or because the store was replaced.
	ours bool
	// deadline is the one a request gave its workload. It is zero for a
	// notice, and for a request that was not read back.
	deadline time.Time
}

// open says whether the workload still has time to answer. A deadline further
// ahead than any that KubeNeuron writes is not one of ours.
func (n stampNote) open(now time.Time) bool {
	return now.Before(n.deadline) && !n.deadline.After(now.Add(checkpoint.MaxWaitCeiling))
}

func (r *checkpointStamps) note(stamped ...platform.ListedStamp) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.known == nil {
		r.known = map[platform.StampedWorkload]stampNote{}
	}
	for _, s := range stamped {
		n := r.known[s.StampedWorkload]
		n.ours = n.ours || s.Own
		if !s.Request.DeadlineAt.IsZero() {
			n.deadline = s.Request.DeadlineAt
		}
		r.known[s.StampedWorkload] = n
	}
}

func (r *checkpointStamps) forget(s platform.StampedWorkload) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.known, s)
}

func (r *checkpointStamps) snapshot() map[platform.StampedWorkload]stampNote {
	r.mu.Lock()
	defer r.mu.Unlock()
	return maps.Clone(r.known)
}

// settled records that incidents were read closed or with a person. That holds
// for every stamp of theirs, whichever of them the read was for.
func (r *checkpointStamps) settled(incidents ...*types.Incident) {
	ids := map[string]bool{}
	for _, inc := range incidents {
		if inc.State.Halted() && !inc.DryRun {
			ids[inc.ID] = true
		}
	}
	if len(ids) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for s, n := range r.known {
		if ids[s.IncidentID] {
			n.ours = true
			r.known[s] = n
		}
	}
}

// await keeps s on its workload until ctx ends.
func (r *checkpointStamps) await(ctx context.Context, s platform.StampedWorkload) {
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

func (r *checkpointStamps) isAwaited(s platform.StampedWorkload) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.awaited[s] > 0
}

func (r *checkpointStamps) listDue(now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.listedAt.IsZero() || !now.Before(r.listedAt.Add(checkpointListEvery))
}

func (r *checkpointStamps) wasListedFor(switchOff string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.listedFor == switchOff
}

func (r *checkpointStamps) setListedFor(switchOff string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.listedFor = switchOff
}

// noneLeft says whether no stamp is known and none is being written. A
// write that read the switch before it was turned off holds the lock.
func (r *checkpointStamps) noneLeft() bool {
	if !r.stamping.TryLock() {
		return false
	}
	defer r.stamping.Unlock()
	return len(r.snapshot()) == 0
}

func (r *checkpointStamps) listed(at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.listedAt = at
}

// stampCheckpoint is the one place a request is written from. The request is
// noted before the write, so one that the API server applied although the
// answer was lost is removed too.
//
// The switch is read live, not from the configuration the step is pinned to:
// once coordination is off, nothing is written. A request that is already on
// the workload stays in force until its deadline.
func (c *Controller) stampCheckpoint(ctx context.Context, checkpointer platform.WorkloadCheckpointer, policy checkpoint.Policy, node string, w platform.Workload, req checkpoint.Request, earlierStart time.Time) (platform.CheckpointInForce, error) {
	r := &c.checkpointStamps
	r.stamping.RLock()
	defer r.stamping.RUnlock()
	if err := ctx.Err(); err != nil {
		return platform.CheckpointInForce{}, err
	}
	s := platform.StampedWorkload{Namespace: w.Namespace, Name: w.Name, UID: w.UID, IncidentID: req.IncidentID}
	if c.checkpointsOff() {
		live, _ := checkpoint.ParseRequest(w.Annotations)
		if !(stampNote{deadline: live.DeadlineAt}).open(c.checkpointNowFunc()()) {
			return platform.CheckpointInForce{}, errCheckpointSwitchedOff
		}
		if live.IncidentID == req.IncidentID {
			return platform.CheckpointInForce{Request: live}, nil
		}
		s.IncidentID = live.IncidentID
		r.await(ctx, s)
		return platform.CheckpointInForce{Request: live}, platform.ErrCheckpointForeignRequest
	}
	r.note(platform.ListedStamp{StampedWorkload: s})
	inForce, err := checkpointer.RequestCheckpoint(ctx, policy, node, w, req, earlierStart)
	if err == nil {
		r.note(platform.ListedStamp{StampedWorkload: s, Request: inForce.Request})
	}
	if errors.Is(err, platform.ErrCheckpointForeignRequest) && inForce.IncidentID != "" {
		// The step may go on to wait on that request. Its own incident may
		// close meanwhile; the request then stays until this step is done.
		s.IncidentID = inForce.IncidentID
		r.await(ctx, s)
	}
	return inForce, err
}

// stampAdvisory is the one place a notice is written from, and does for a
// notice what stampCheckpoint does for a request.
func (c *Controller) stampAdvisory(ctx context.Context, checkpointer platform.WorkloadCheckpointer, policy checkpoint.Policy, node string, w platform.Workload, adv checkpoint.Advisory) error {
	r := &c.checkpointStamps
	r.stamping.RLock()
	defer r.stamping.RUnlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.advisoriesOff() {
		return errAdvisoriesSwitchedOff
	}
	r.note(platform.ListedStamp{StampedWorkload: platform.StampedWorkload{Namespace: w.Namespace, Name: w.Name, UID: w.UID, IncidentID: adv.IncidentID, Round: adv.Round}})
	return checkpointer.AdviseCheckpoint(ctx, policy, node, w, adv)
}

// clearCheckpointStamps clears the stamps of the incidents that are closed or
// with a person, and the notices that no longer stand for another reason. It
// reports false when it could not see every stamp or read every incident, so
// store retention does not take that pass as having seen them.
//
// The live DryRun gate is not consulted: what was written outside DryRun is
// cleared inside it. An incident that is itself DryRun wrote nothing, and
// nothing is cleared for it.
func (c *Controller) clearCheckpointStamps(ctx context.Context) bool {
	checkpointer, ok := c.platform.(platform.WorkloadCheckpointer)
	if !ok || !c.runtimeConfig(ctx).Checkpoint.Enabled {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, checkpointClearBudget)
	defer cancel()
	r := &c.checkpointStamps
	if now := c.checkpointNowFunc()(); r.listDue(now) {
		stamped, err := checkpointer.ListCheckpointStamps(ctx)
		if err != nil {
			c.log.Warn("listing the workloads that carry a checkpoint request or notice failed, will retry", "err", stepLogError(err))
			c.janitorGaps.missed(gapWorkloads, stepLogError(err))
			return false
		}
		r.note(stamped...)
		r.listed(now)
	}
	known := r.snapshot()
	incidents, err := c.checkpointIncidents(ctx, slices.Collect(maps.Keys(known)))
	if err != nil {
		c.log.Warn("reading the incidents of checkpoint requests and notices failed, keeping them", "err", err)
		c.janitorGaps.missed(gapStampIncidents, stepLogError(err))
		return false
	}
	r.settled(slices.Collect(maps.Values(incidents))...)
	noticesOff, err := c.noticesSwitchedOff(ctx, known)
	if err != nil {
		c.log.Warn("reading whether checkpoint notices are switched off failed, keeping them", "err", stepLogError(err))
		c.janitorGaps.missed(gapPublishedConfig, stepLogError(err))
	}
	seen := err == nil
	over := func(ctx context.Context, s platform.StampedWorkload, inc *types.Incident) (bool, error) {
		if s.Round > 0 && noticesOff && c.advisoriesOff() {
			return true, nil
		}
		return c.checkpointStampOver(ctx, s, inc)
	}
	var withdrawn withdrawnNotices
	for s, n := range known {
		inc := incidents[s.IncidentID]
		switch {
		case inc == nil && !n.ours, inc != nil && inc.DryRun:
			// Another installation may have written the stamp, or anyone who
			// may write the workload. Without our mark, a stamp of an
			// incident this store does not know is not ours to clear.
			r.forget(s)
			continue
		case inc == nil || inc.State.Halted():
			// Nobody follows it up.
		case s.Round == 0 || !noticesOff && !c.advisoryOutlived(ctx, s, inc):
			continue
		}
		cleared, read := c.tryClearCheckpointStamp(ctx, checkpointer, s, over)
		seen = seen && read
		withdrawn.add(s, inc, cleared)
	}
	c.auditWithdrawnNotices(ctx, withdrawn)
	return seen
}

// noticesSwitchedOff says whether every notice in known has to be withdrawn
// because advisories are switched off while coordination stays on. An older
// configuration can have them off too, with one that has them on still to be
// loaded.
func (c *Controller) noticesSwitchedOff(ctx context.Context, known map[platform.StampedWorkload]stampNote) (bool, error) {
	if !c.advisoriesOff() || !hasNotice(known) {
		return false, nil
	}
	notLoaded, err := c.publishedConfigNotLoaded(ctx)
	return err == nil && !notLoaded, err
}

func hasNotice(known map[platform.StampedWorkload]stampNote) bool {
	for s := range known {
		if s.Round > 0 {
			return true
		}
	}
	return false
}

// advisoryOutlived says whether the notice s of an earlier approval round is
// still there although inc waits in a later one with no disruption ahead. A
// later round with a disruption ahead writes its own notice over it.
func (c *Controller) advisoryOutlived(ctx context.Context, s platform.StampedWorkload, inc *types.Incident) bool {
	if s.Round == 0 || inc.State != types.StateAwaitingApproval || s.Round >= inc.ApprovalEpoch {
		return false
	}
	_, _, ahead := c.downstreamDisruption(ctx, inc)
	return !ahead
}

// withdrawnNotices collects the workloads whose notice one pass withdrew, by
// incident and round. The zero value is ready to use.
type withdrawnNotices map[*types.Incident]map[int][]string

func (n *withdrawnNotices) add(s platform.StampedWorkload, inc *types.Incident, cleared bool) {
	if !cleared || s.Round == 0 || inc == nil {
		return
	}
	if *n == nil {
		*n = withdrawnNotices{}
	}
	if (*n)[inc] == nil {
		(*n)[inc] = map[int][]string{}
	}
	(*n)[inc][s.Round] = append((*n)[inc][s.Round], s.Namespace+"/"+s.Name)
}

func (c *Controller) auditWithdrawnNotices(ctx context.Context, withdrawn withdrawnNotices) {
	for inc, rounds := range withdrawn {
		for round, ids := range rounds {
			c.auditAdvisory(ctx, inc, auditActionAdvisoryWithdraw, withdrawalResult(round, ids))
		}
	}
}

// withdrawalResult is the audit text of the notices one round lost.
func withdrawalResult(round int, ids []string) string {
	return fmt.Sprintf("round %d: withdrew %d advisory notice(s) %s", round, len(ids), checkpointJoin(ids))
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

// checkpointStampOver says whether nobody will act on the stamp s of inc any
// more; inc is nil for a stamp of our own whose incident the store does not
// know. The deadline of a request alone does not say so: a step that is tried
// again relies on the deadline it left on the workload, so that no retry waits
// twice.
//
// A cloud interruption that went to a person is different: the cloud still
// takes the node, so what it asked for stands until the deadline it gave. That
// is a request: a notice goes out only for a drain or eviction of our own, and
// the playbook of a cloud interruption may hold neither.
func (c *Controller) checkpointStampOver(ctx context.Context, s platform.StampedWorkload, inc *types.Incident) (bool, error) {
	if c.checkpointStamps.isAwaited(s) {
		return false, nil
	}
	if inc == nil {
		return true, nil
	}
	if !inc.State.Halted() {
		return c.advisoryOutlived(ctx, s, inc), nil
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

// clearCheckpointStamp clears one stamp, if over still says so of its
// incident as it is stored now, and reports whether that changed the workload.
// A stamp that has to stay is no error. An error leaves it known, for a later
// pass; after a failed write that is a minute later at the earliest, and
// errRetryLater until then.
func (c *Controller) clearCheckpointStamp(ctx context.Context, checkpointer platform.WorkloadCheckpointer, s platform.StampedWorkload, over func(context.Context, platform.StampedWorkload, *types.Incident) (bool, error)) (cleared bool, err error) {
	r := &c.checkpointStamps
	// Never Lock: it would hold back every new stamp behind a write that
	// hangs.
	if !r.stamping.TryLock() {
		passMissed(ctx)
		return false, errCheckpointClearBusy
	}
	defer r.stamping.Unlock()
	ctx, cancel := context.WithTimeout(ctx, checkpointClearTimeout)
	defer cancel()
	inc, err := c.store.GetIncident(ctx, s.IncidentID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		// The caller knows the stamp as our own, also without its incident.
		inc = nil
	case err != nil:
		passMissed(ctx)
		return false, checkpointUnread{err}
	default:
		// It may have closed since the pass read its incidents.
		r.settled(inc)
	}
	if ok, err := over(ctx, s, inc); err != nil {
		passMissed(ctx)
		return false, checkpointUnread{err}
	} else if !ok {
		return false, nil
	}
	try, done := retryIn(ctx, retryKey{stampKey(s), retryStampClear})
	if !try {
		return false, errRetryLater
	}
	did := "checkpoint: removed a request that nobody follows up any more"
	if s.Round > 0 {
		did = "checkpoint advisory: withdrew a notice that no longer stands"
		cleared, err = checkpointer.WithdrawStampedAdvisory(ctx, s, c.checkpointNowFunc()())
	} else {
		cleared, err = checkpointer.ClearCheckpointRequest(ctx, s)
	}
	done(err)
	if err != nil {
		return false, err
	}
	r.forget(s)
	if cleared {
		if s.Round > 0 {
			metrics.CheckpointAdvisories.WithLabelValues(string(checkpoint.AdvisoryWithdrawn)).Inc()
		}
		c.log.Info(did, stampLogArgs(s)...)
	}
	return cleared, nil
}

// tryClearCheckpointStamp is clearCheckpointStamp for a pass, which goes on
// after an error. read is false when a read failed, so that the pass did not
// learn whether the stamp is over.
func (c *Controller) tryClearCheckpointStamp(ctx context.Context, checkpointer platform.WorkloadCheckpointer, s platform.StampedWorkload, over func(context.Context, platform.StampedWorkload, *types.Incident) (bool, error)) (cleared, read bool) {
	cleared, err := c.clearCheckpointStamp(ctx, checkpointer, s, over)
	if err != nil {
		c.logCheckpointClear(s, err)
	}
	var unread checkpointUnread
	if errors.As(err, &unread) {
		c.janitorGaps.missed(gapStampIncidents, stepLogError(unread.error))
		return cleared, false
	}
	return cleared, true
}

// finishCheckpointCoordination clears every stamp of this installation once
// checkpoint coordination is switched off. A notice of an open incident goes
// at once. A request of one stays until its deadline: the workload may be
// saving for it, and the step that follows still waits for the answer. The
// operator leaves the controller the right to patch workloads until this has
// reported that none is left, or until a time limit. A pass that could not see
// everything, or left something, reports nothing, and the next one goes on.
//
// It acts only on the operator's word. An installation that never used the
// feature has no such word, and its workloads are not read.
//
// Like clearCheckpointStamps it reports false when it could not see every
// stamp or read every incident, or could not learn whether it has to.
func (c *Controller) finishCheckpointCoordination(ctx context.Context) bool {
	checkpointer, ok := c.platform.(platform.WorkloadCheckpointer)
	record := &c.firstAlert
	if !ok || record.maps == nil {
		return true
	}
	if !c.checkpointsOff() {
		// A pass that began before the feature was switched on has not read
		// the workloads.
		if !c.runtimeConfig(ctx).Checkpoint.Enabled {
			c.janitorGaps.missed(gapWorkloads, "checkpoint coordination was switched on during the pass")
			return false
		}
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, checkpointClearBudget)
	defer cancel()
	cm, err := record.summary(ctx)
	if err != nil {
		// Most installations never use the feature, and this is read in every
		// pass.
		if c.logOnce.first("checkpoint-cleanup-read") {
			c.log.Warn("reading whether checkpoint requests and notices are to be cleared failed, will retry", "err", stepLogError(err))
		}
		c.janitorGaps.missed("inventory summary", stepLogError(err))
		return false
	}
	switchOff := cm.Annotations[inventory.CheckpointCleanupRequested]
	asked := switchOff != "" && cm.Data[inventory.CheckpointCleanupDone] != switchOff
	if !asked && c.sawFirstJanitorPass() {
		return true
	}
	// An older configuration can have the feature off too, with one that has
	// it on still to be loaded.
	if notLoaded, err := c.publishedConfigNotLoaded(ctx); err != nil {
		c.janitorGaps.missed(gapPublishedConfig, stepLogError(err))
		return false
	} else if notLoaded {
		c.janitorGaps.missed(gapPublishedConfig, "the controller has not loaded it yet")
		return false
	}
	if !asked {
		return true
	}
	seen, err := c.clearEveryCheckpointStamp(ctx, checkpointer, switchOff)
	if err != nil {
		c.log.Warn("clearing the checkpoint requests and notices after coordination was switched off failed, will retry", "err", stepLogError(err))
		c.janitorGaps.missed("checkpoint requests and notices to clear", stepLogError(err))
		return false
	}
	// A stamp whose incident could not be read is still known.
	if !c.checkpointStamps.noneLeft() || !c.checkpointsOff() {
		return seen
	}
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	cm.Data[inventory.CheckpointCleanupDone] = switchOff
	// Update carries the resourceVersion of the read above, so it conflicts
	// when the operator withdrew its word since.
	if _, err := record.maps.Update(ctx, cm, metav1.UpdateOptions{}); err != nil {
		if !apierrors.IsConflict(err) {
			c.log.Warn("reporting that no checkpoint request or notice is left failed, will retry", "err", stepLogError(err))
		}
		return true
	}
	c.log.Info("checkpoint coordination is switched off, and no request or standing notice of this installation is left on a workload")
	return true
}

// checkpointsOff reads the switch live, as stampCheckpoint does.
func (c *Controller) checkpointsOff() bool { return !c.runtime.Load().Checkpoint.Enabled }

// advisoriesOff reads both switches live, as stampAdvisory does.
func (c *Controller) advisoriesOff() bool {
	policy := c.runtime.Load().Checkpoint
	return !policy.Enabled || !policy.Advisory.Enabled
}

// clearEveryCheckpointStamp clears every stamp of this installation, those of
// the incidents it knows and those that carry its mark, but for a request that
// still stands (checkpointRequestStands). The workloads are read once for each
// switch-off: no stamp is written after it. It reports false when a read failed
// that a stamp depends on.
func (c *Controller) clearEveryCheckpointStamp(ctx context.Context, checkpointer platform.WorkloadCheckpointer, switchOff string) (seen bool, err error) {
	r := &c.checkpointStamps
	if !r.wasListedFor(switchOff) {
		stamped, err := checkpointer.ListCheckpointStamps(ctx)
		if err != nil {
			return false, err
		}
		r.note(stamped...)
		r.setListedFor(switchOff)
	}
	known := r.snapshot()
	incidents, err := c.checkpointIncidents(ctx, slices.Collect(maps.Keys(known)))
	if err != nil {
		return false, err
	}
	r.settled(slices.Collect(maps.Values(incidents))...)
	seen = true
	over := func(ctx context.Context, s platform.StampedWorkload, inc *types.Incident) (bool, error) {
		if !c.checkpointsOff() {
			return false, nil
		}
		// A notice has no deadline and nobody waits on it, so it never stands.
		stands, err := c.checkpointRequestStands(ctx, s, inc, known[s])
		return !stands, err
	}
	var withdrawn withdrawnNotices
	for s, n := range known {
		inc := incidents[s.IncidentID]
		if inc == nil && !n.ours || inc != nil && inc.DryRun {
			r.forget(s)
			continue
		}
		cleared, read := c.tryClearCheckpointStamp(ctx, checkpointer, s, over)
		seen = seen && read
		withdrawn.add(s, inc, cleared)
	}
	c.auditWithdrawnNotices(ctx, withdrawn)
	return seen, nil
}

// checkpointLastLook is how long a request stays after its deadline. A step
// that waits on it reads the answer once more at the deadline, and an answer
// counts only next to the request it answers.
const checkpointLastLook = 10 * time.Second

// checkpointRequestStands says whether the request s of inc keeps its place
// after coordination was switched off: a step waits on it, or its workload has
// time left and its incident is neither closed nor with a person.
func (c *Controller) checkpointRequestStands(ctx context.Context, s platform.StampedWorkload, inc *types.Incident, n stampNote) (bool, error) {
	if c.checkpointStamps.isAwaited(s) {
		return true, nil
	}
	if now := c.checkpointNowFunc()(); !n.open(now) && !n.open(now.Add(-checkpointLastLook)) {
		return false, nil
	}
	over, err := c.checkpointStampOver(ctx, s, inc)
	return !over, err
}

// stampKey names s in a log key and among the tries that wait.
func stampKey(s platform.StampedWorkload) string {
	return fmt.Sprintf("%s/%d/%s", s.IncidentID, s.Round, s.UID)
}

// logCheckpointClear logs the first failure to clear a stamp. A later pass
// tries again; a busy lock and a try that waits are no failures.
func (c *Controller) logCheckpointClear(s platform.StampedWorkload, err error) {
	if errors.Is(err, errCheckpointClearBusy) || errors.Is(err, errRetryLater) || !c.logOnce.first("checkpoint-clear/"+stampKey(s)) {
		return
	}
	failed := "checkpoint: could not remove a request that nobody follows up any more, will retry"
	if s.Round > 0 {
		failed = "checkpoint advisory: could not withdraw a notice that no longer stands, will retry"
	}
	c.log.Warn(failed, append(stampLogArgs(s), "err", stepLogError(err))...)
}

// stampLogArgs names s in a log. The incident comes from an annotation, so one
// without the form of this release's IDs is left out, also when the store
// knows it.
func stampLogArgs(s platform.StampedWorkload) []any {
	args := []any{"workload", s.Namespace + "/" + s.Name}
	if checkpoint.IsIncidentID(s.IncidentID) {
		args = append(args, "incident", s.IncidentID)
	}
	return args
}
