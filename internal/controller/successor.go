// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/capacityreason"
	"github.com/kubeneuron/kubeneuron/internal/cloud/poolmarker"
	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/impact"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/owntext"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/shell"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/topology"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// Add-first replacement. Before the first step of a rung that disrupts the
// node (cordon, drain, GPU-workload eviction) and that ends in a replacement,
// the controller has the cloud provider bring up a successor in the node's
// pool and waits until it is Ready, schedulable and reporting its
// accelerators. Only then is the node cordoned, drained and removed. A
// successor that does not get there in time is removed again, if nothing else
// runs on it, and the node is left untouched.
//
// The operation is the incident's: it is recorded in the incident before the
// cloud is asked for anything, after every phase, and when it ends, so a
// restarted controller continues it and never asks twice.

// defaultSuccessorPoll is how often a waiting successor is looked at again.
const defaultSuccessorPoll = 15 * time.Second

// successorSweepTimeout bounds the cloud and cluster calls that release one
// abandoned successor from the reconcile pass.
const successorSweepTimeout = 2 * time.Minute

// The audit actions of a plan and of the request that follows it: both wait
// for the pool's recorded size (refusePoolSizeOpen).
const (
	successorPlannedAction    = "successor-planned"
	successorRequestingAction = "successor-requesting"
)

// addFirstCheckTTL bounds how long one provider answer about add-first is
// reused across reconcile passes.
const addFirstCheckTTL = time.Minute

const successorReleaseOwnerPrefix = "successor-release/"

// successorReleaseOwner is the cordon owner releaseSuccessor holds the
// successor of incident id under while it removes it.
func successorReleaseOwner(id string) string { return successorReleaseOwnerPrefix + id }

// addFirstChecks caches CheckAddFirst answers per incident attempt.
type addFirstChecks struct {
	mu      sync.Mutex
	entries map[string]addFirstCheck
}

type addFirstCheck struct {
	at  time.Time
	err error
}

func (c *Controller) successorPollInterval() time.Duration {
	if c.successorPoll > 0 {
		return c.successorPoll
	}
	return defaultSuccessorPoll
}

func successorOperation(inc *types.Incident) string {
	return fmt.Sprintf("%s-a%d", inc.ID, inc.Attempt)
}

// successorReady reports whether this attempt has a successor that was
// accepted and is still open.
func successorReady(inc *types.Incident) bool {
	s := inc.Successor
	return s.Open() && s.Operation == successorOperation(inc) && s.ReadyAt != nil
}

func disruptiveNodeStep(action string) bool {
	switch action {
	case "platform.cordon", "platform.drain", "platform.evict_gpu_workload":
		return true
	}
	return false
}

// successorStep reports whether step is where this incident's add-first
// successor has to be prepared: the policy adds first, the step disrupts the
// node, the same rung replaces the node after it without a cloud restart
// first, and no successor has been accepted yet.
func (c *Controller) successorStep(ctx context.Context, inc *types.Incident, step *playbook.Step) bool {
	if !disruptiveNodeStep(step.Action) || successorReady(inc) {
		return false
	}
	pol := c.incidentPolicy(ctx, inc)
	if pol.ReplacementStrategy.Effective() != recoverymode.AddFirst {
		return false
	}
	return c.rungAddsFirst(ctx, inc, pol)
}

// rungAddsFirst reports whether the incident's current rung replaces the node
// after its current step, with no enabled cloud restart on the way.
func (c *Controller) rungAddsFirst(ctx context.Context, inc *types.Incident, pol playbook.Policy) bool {
	engine := c.runtimeConfig(ctx).Engine
	if engine == nil {
		return false
	}
	book, ok := engine.Playbook(inc.Playbook)
	if !ok || inc.StepIndex >= len(book.Steps) || !replaceAfter(book, inc.StepIndex) {
		return false
	}
	if pol.RecycleEnabled {
		for _, s := range book.Steps[inc.StepIndex:] {
			if s.Action == "platform.recycle_node" {
				return false
			}
		}
	}
	return true
}

// addFirstHold is why the step must wait under an add-first policy, or "",
// and the notification for the operator when they can make the pool ready,
// or "". The hold is kept in the audit; the notification carries no error
// text of the cloud.
func (c *Controller) addFirstHold(ctx context.Context, inc *types.Incident, step *playbook.Step) (string, string) {
	if successorReady(inc) {
		return "", ""
	}
	if step.Action == "platform.replace_node" {
		// A simulation prepares no successor; it replaces wherever the
		// live run could have prepared one.
		if c.simulating(ctx, inc) && c.addFirstAvailable(ctx, inc) == nil {
			return "", ""
		}
		return "recovery unavailable: no prepared replacement is ready for this node, and the policy does not name remove-first", ""
	}
	ending := heldStepEnding(step)
	if !c.successorStep(ctx, inc, step) {
		return "recovery unavailable: " + addFirstUnavailable + ending, ""
	}
	left, err := c.leftMarkerOf(ctx, inc)
	if err != nil {
		return c.poolTagsUnread(inc, err, ending), ""
	}
	if left != nil {
		hold := "recovery unavailable: " + left.reason() + ending
		return hold, holdNotificationMessage(hold, left.holdAction(nil))
	}
	if err := c.addFirstAvailable(ctx, inc); err != nil {
		var refusal *cloud.PoolRefusal
		switch {
		case errors.As(err, &refusal):
			return poolRefusalHold(refusal, ending)
		case errors.Is(err, cloud.ErrAddFirstUnavailable):
			said := "recovery unavailable: " + errorKind(err) + ending
			return poolHoldMessage(c.addFirstReason(inc.ID, err), ending),
				holdNotificationMessage(said, "Make this pool eligible for add-first, or set RemoveFirst in the remediation policy that applies to these nodes.") + " " + detailsHint(inc.ID)
		}
		return poolHoldMessage(c.addFirstReason(inc.ID, err), ending), ""
	}
	return "", ""
}

func poolRefusalHold(refusal *cloud.PoolRefusal, suffix string) (string, string) {
	hold := "recovery unavailable: " + refusal.Reason + suffix
	if strings.HasSuffix(refusal.Reason, ".") {
		hold = holdNotificationMessage("recovery unavailable: "+refusal.Reason, strings.TrimPrefix(suffix, "; "))
	}
	return hold, holdNotificationMessage(hold, poolRefusalAction(refusal))
}

func poolHoldMessage(reason, consequence string) string {
	reason, logged := strings.CutSuffix(reason, cloudLogHint)
	message := "recovery unavailable: " + reason + consequence
	if logged {
		message += cloudLogHint
	}
	return message
}

func (c *Controller) addFirstReason(incident string, err error) string {
	text := c.ownReason(incident, err)
	if errors.Is(err, cloud.ErrAddFirstUnavailable) || errors.Is(err, errPoolSizeOpen) {
		return text
	}
	return "whether the node's pool can add a replacement first could not be read: " + text
}

// ownReason is err's text for a record or a channel when KubeNeuron wrote it
// (owntext.Is). Otherwise it is the sentence for err's kind, or none, and
// that the log has the error; err goes to the log, once per incident and
// error.
func (c *Controller) ownReason(incident string, err error) string {
	return c.ownReasonAtStep(incident, "", err)
}

func (c *Controller) ownReasonAtStep(incident, step string, err error) string {
	if owntext.Is(err) {
		return err.Error()
	}
	if c.log != nil && c.logOnce.first("reason-in-log/"+incident+"/"+step+"/"+err.Error()) {
		log := c.log
		if step != "" {
			log = log.With("step", step)
		}
		log.Warn("recovery held", "incident", incident, "err", stepLogError(err))
	}
	if why := errorKind(err); why != "" {
		return why + "; the controller log has the error"
	}
	return "the controller log has the error"
}

// addFirstAvailable asks the provider, at most once a minute per attempt,
// whether the pinned node's pool can prepare a successor.
func (c *Controller) addFirstAvailable(ctx context.Context, inc *types.Incident) error {
	plat, ok := c.platform.(platform.SuccessorNodeRecycler)
	if !ok {
		return owntext.Errorf("%w: the platform cannot prepare a successor", cloud.ErrAddFirstUnavailable)
	}
	if inc.CloudIdentity == nil {
		return owntext.Errorf("%w: %s", cloud.ErrAddFirstUnavailable, c.missingCloudIdentityReason(inc.ID))
	}
	if s := inc.Successor; s.Open() && s.Operation == successorOperation(inc) && s.Phase != "" {
		return nil // already under way; the provider settles it from here
	}
	if _, _, err := c.expectedAccelerators(ctx, inc); err != nil {
		return err
	}
	zone := c.incidentPolicy(ctx, inc).SuccessorZone
	key := successorOperation(inc)
	if zone == recoverymode.AnyPoolZone {
		key += "/" + string(zone)
	}
	c.addFirst.mu.Lock()
	entry, cached := c.addFirst.entries[key]
	c.addFirst.mu.Unlock()
	if cached && time.Since(entry.at) < addFirstCheckTTL {
		return entry.err
	}
	err := answerErrInTime(ctx, func(ctx context.Context) error {
		if aware, ok := plat.(interface {
			AddFirstAvailableInZone(context.Context, cloud.NodeIdentity, recoverymode.SuccessorZone, *[]string) error
		}); ok {
			return aware.AddFirstAvailableInZone(ctx, *inc.CloudIdentity, zone, nil)
		}
		return plat.AddFirstAvailable(ctx, *inc.CloudIdentity)
	})
	var refusal *cloud.PoolRefusal
	if errors.As(err, &refusal) {
		err = refusal
	} else if err != nil && !errors.Is(err, errProviderNoAnswer) {
		err = c.cloudMutationFailure(inc.ID, "checking add-first availability", err)
	}
	if err == nil || refusal != nil {
		c.cloudCheckWarning(inc.ID, "checking add-first availability", "", nil)
	}
	c.addFirst.mu.Lock()
	if c.addFirst.entries == nil {
		c.addFirst.entries = map[string]addFirstCheck{}
	}
	for k, e := range c.addFirst.entries {
		if time.Since(e.at) >= addFirstCheckTTL {
			delete(c.addFirst.entries, k)
		}
	}
	c.addFirst.entries[key] = addFirstCheck{at: time.Now(), err: err}
	c.addFirst.mu.Unlock()
	return err
}

// removeFirstHold is why a remove-first replacement must wait before the
// node is disrupted, or "", and what the operator is asked to do about it.
// The provider's answer is reused for a minute per attempt, as for add-first.
func (c *Controller) removeFirstHold(ctx context.Context, inc *types.Incident, step *playbook.Step, pass *passReads) (string, string) {
	plat, ok := c.platform.(platform.RemoveFirstChecker)
	if !ok || inc.CloudIdentity == nil {
		return "", ""
	}
	// Normally this answers before the cordon; a pool that changed since is
	// refused at a later step, or at the replacement, which removes nothing.
	suffix := heldStepEnding(step)
	// A replacement in the pool left for an operator holds the pool until
	// its outcome is recorded, with the tag or without it.
	pool, err := c.nodePool(ctx, inc, pass)
	if err != nil {
		return c.removeFirstReadFailure(inc, err, suffix), ""
	}
	held, err := c.poolHeldForOperator(ctx, inc, pool)
	if err != nil {
		return c.unreadPoolHold(inc, step, err), ""
	}
	left, unread := c.leftMarkerOf(ctx, inc)
	if left != nil {
		hold := "recovery unavailable: " + left.reason() + suffix
		return hold, holdNotificationMessage(hold, left.holdAction(held))
	}
	if held != nil {
		hold := "recovery unavailable: " + poolWaitsForOperator(pool, held) + suffix
		return hold, holdNotificationMessage(hold, "This replacement continues once that outcome is recorded; KubeNeuron checks again in about a minute, or later when checks for other incidents come first.")
	}
	if unread != nil {
		return c.poolTagsUnread(inc, unread, suffix), ""
	}
	if c.poolSizeRecorder() != nil {
		// Until the size is recorded the provider would take the pool for a
		// short one; its answer would also be reused for a minute after.
		other, err := openPoolSize(ctx, c.store, providerOf(inc), pool)
		if err != nil {
			return c.unreadPoolHold(inc, step, err), ""
		}
		if other != nil {
			return poolHoldMessage(poolSizeWaits(pool, other), suffix), ""
		}
	}
	key := successorOperation(inc)
	c.removeFirst.mu.Lock()
	entry, cached := c.removeFirst.entries[key]
	c.removeFirst.mu.Unlock()
	err = entry.err
	if !cached || time.Since(entry.at) >= addFirstCheckTTL {
		err = answerErrInTime(ctx, func(ctx context.Context) error {
			return plat.RemoveFirstAvailable(ctx, *inc.CloudIdentity)
		})
		var refusal *removefirst.PoolRestriction
		if errors.As(err, &refusal) {
			err = refusal
		} else if err != nil && !errors.Is(err, errProviderNoAnswer) {
			err = c.cloudMutationFailure(inc.ID, "checking remove-first availability", err)
		}
		if err == nil || refusal != nil {
			c.cloudCheckWarning(inc.ID, "checking remove-first availability", "", nil)
		}
		c.removeFirst.mu.Lock()
		if c.removeFirst.entries == nil {
			c.removeFirst.entries = map[string]addFirstCheck{}
		}
		for k, e := range c.removeFirst.entries {
			if time.Since(e.at) >= addFirstCheckTTL {
				delete(c.removeFirst.entries, k)
			}
		}
		c.removeFirst.entries[key] = addFirstCheck{at: time.Now(), err: err}
		c.removeFirst.mu.Unlock()
	}
	if err == nil {
		return "", ""
	}
	var restriction *removefirst.PoolRestriction
	if errors.As(err, &restriction) && restriction.Notify {
		return poolRefusalHold(&cloud.PoolRefusal{Reason: restriction.Reason}, suffix)
	}
	if errors.Is(err, cloud.ErrRemoveFirstUnavailable) {
		return poolHoldMessage(c.ownReason(inc.ID, err), suffix), ""
	}
	return c.removeFirstReadFailure(inc, err, suffix), ""
}

func (c *Controller) unreadPoolHold(inc *types.Incident, step *playbook.Step, err error) string {
	reason := c.removeFirstReadFailure(inc, err, heldStepEnding(step))
	c.noteUnreadPreflight(inc, step, reason)
	return reason
}

func (c *Controller) removeFirstReadFailure(inc *types.Incident, err error, suffix string) string {
	return poolHoldMessage("whether the node can be replaced by removing it first could not be read: "+c.ownReason(inc.ID, err), suffix)
}

// stepNeedsApproval is step.NeedsApproval, and also true for the step that
// prepares a successor: the successor is a billed instance, so it is started
// only under a person's approval or an automatic policy, within the policy's
// limits.
func (c *Controller) stepNeedsApproval(ctx context.Context, inc *types.Incident, step *playbook.Step) bool {
	if step.NeedsApproval() {
		return true
	}
	return !c.simulating(ctx, inc) && c.successorStep(ctx, inc, step)
}

// successorApprovalNote is what the approval round, and a simulated step,
// says about the successor.
func successorApprovalNote(inc *types.Incident) string {
	pool := "the node's pool"
	if s := inc.Successor; s != nil && s.Pool != "" {
		pool = "pool " + s.Pool
	}
	return fmt.Sprintf("This step creates one temporary additional node in %s. The cloud provider bills it until the old node is deleted.", pool)
}

// planningReplacement is the action of a failed add-first plan.
const planningReplacement = "planning the replacement"

// planSuccessor records this attempt's operation and the provider's plan for
// it. Planning reads the pool and changes nothing in the cloud.
func (c *Controller) planSuccessor(ctx context.Context, inc *types.Incident) error {
	if s := inc.Successor; s != nil && s.Operation == successorOperation(inc) {
		return nil
	}
	if s := inc.Successor; s != nil && s.Outcome == types.SuccessorHandedOver {
		h := unconfirmedSuccessorHandover(inc.Target.Node, s.Pool, inc.ID)
		// Recover the operator check for a previously retained busy successor.
		check := busySuccessorCheck
		if what, ok := strings.CutSuffix(s.Reason, " "+check+" "+h.Command); ok && strings.HasPrefix(what, "Replacement node ") {
			h.What, h.Check = what, check
		}
		if !inc.State.Halted() {
			if written, err := c.tryQuarantine(ctx, inc, h, false); err != nil {
				return err
			} else if !written {
				return errHandoverUnsaved
			}
		}
		return errors.New(h.message())
	}
	if s := inc.Successor; s.Open() {
		return fmt.Errorf("the successor operation %s of an earlier attempt is still open", s.Operation)
	}
	plat, ok := c.platform.(platform.SuccessorNodeRecycler)
	if !ok || inc.CloudIdentity == nil {
		return owntext.Errorf("%w: the platform cannot prepare a successor", cloud.ErrAddFirstUnavailable)
	}
	expected, gpus, err := c.expectedAccelerators(ctx, inc)
	if err != nil {
		return err
	}
	pin := *inc.CloudIdentity
	request := cloud.Successor{Operation: successorOperation(inc), Instance: pin.InstanceID}
	if c.incidentPolicy(ctx, inc).SuccessorZone == recoverymode.AnyPoolZone {
		request.State = map[string]string{"successor_zone": string(recoverymode.AnyPoolZone)}
	}
	planned, err := answerInTime(ctx, func(ctx context.Context) (cloud.Successor, error) {
		return plat.PrepareSuccessor(ctx, pin, request)
	})
	if errors.Is(err, errProviderNoAnswer) {
		return err
	}
	if err != nil {
		return c.cloudMutationFailure(inc.ID, planningReplacement, err)
	}
	if planned.Phase != cloud.SuccessorPlanned || planned.Operation != successorOperation(inc) || planned.Instance != pin.InstanceID {
		return fmt.Errorf("the provider returned phase %q for operation %q when asked to plan", planned.Phase, planned.Operation)
	}
	rec := &types.SuccessorRecord{Successor: planned, Expected: expected, ExpectedGPUs: gpus}
	if request.State["successor_zone"] == string(recoverymode.AnyPoolZone) {
		old, err := answerInTime(ctx, func(ctx context.Context) (platform.SuccessorNode, error) {
			return plat.SuccessorNode(ctx, pin.ProviderID)
		})
		if err != nil {
			return err
		}
		if old.Found && old.UID == pin.NodeUID {
			rec.OriginalZone = old.Zone
			reader, supported := c.platform.(interface {
				NodeZoneConstraints(context.Context, string, string) (int, int, error)
			})
			if supported && old.Zone != "" && strings.Contains(planned.State["pool_zones"], ",") {
				budgetCtx, cancel := context.WithTimeout(ctx, impact.DefaultBudget)
				pods, volumes, readErr := reader.NodeZoneConstraints(budgetCtx, pin.Node, old.Zone)
				cancel()
				if readErr == nil {
					rec.ZoneConstrainedPods, rec.ZoneConstrainedVolumes = pods, volumes
				} else {
					rec.ZoneConstraintsUnreadable = true
					c.log.Warn("zone constraints unavailable", "incident", inc.ID)
				}
			}
		}
	}
	return c.saveSuccessor(ctx, inc, rec, successorPlannedAction,
		fmt.Sprintf("operation %s: a successor of %s is planned in pool %s", planned.Operation, inc.Target.Node, planned.Pool))
}

// expectedAccelerators is what a successor of the incident's node must offer:
// each accelerator resource of the node at the larger of its capacity and
// allocatable count, and the number of accelerators its agent last reported.
// A node with a single accelerator resource takes the agent's count for it
// when that is larger, as after a device fell off the bus and the device
// plugin stopped counting it. With nothing to compare against, add-first is
// unavailable: no successor could be accepted.
func (c *Controller) expectedAccelerators(ctx context.Context, inc *types.Incident) (map[string]int64, int, error) {
	node := inc.Target.Node
	observer, ok := c.platform.(platform.NodeResourceObserver)
	if !ok {
		return nil, 0, owntext.Errorf("%w: the platform cannot read node resources", cloud.ErrAddFirstUnavailable)
	}
	found := false
	res, err := answerInTime(ctx, func(ctx context.Context) (res topology.Resources, err error) {
		res, found, err = observer.NodeResources(ctx, node)
		return res, err
	})
	if err != nil {
		return nil, 0, fmt.Errorf("reading the resources of %s: %w", node, err)
	}
	if !found {
		return nil, 0, owntext.Errorf("%w: node %s is not in the cluster", cloud.ErrAddFirstUnavailable, node)
	}
	gpus := 0
	if registered, err := c.store.GetNode(ctx, node); err == nil && registered != nil {
		gpus = len(registered.GPUs)
	}
	seen := map[string]int64{}
	for _, counts := range []map[string]int64{res.Capacity, res.Allocatable} {
		for name, n := range counts {
			seen[name] = max(seen[name], n)
		}
	}
	if len(seen) == 1 {
		for name := range seen {
			seen[name] = max(seen[name], int64(gpus))
		}
	}
	expected := map[string]int64{}
	for name, n := range seen {
		if n > 0 {
			expected[name] = n
		}
	}
	if len(expected) == 0 && gpus == 0 {
		return nil, 0, owntext.Errorf("%w: %s advertises no accelerator resources and its agent reported none, so no replacement could be checked against it",
			cloud.ErrAddFirstUnavailable, node)
	}
	return expected, gpus, nil
}

// saveSuccessor persists rec on the incident with one audit row, and keeps
// inc in step with what was written.
func (c *Controller) saveSuccessor(ctx context.Context, inc *types.Incident, rec *types.SuccessorRecord, action, result string) error {
	return c.saveSuccessorDetail(ctx, inc, rec, action, result, nil)
}

// saveSuccessorDetail is saveSuccessor for a record of a kind that keeps
// the text behind its result in types.AuditDetailParam: detail, when not
// nil, is that text, "" when there is none.
func (c *Controller) saveSuccessorDetail(ctx context.Context, inc *types.Incident, rec *types.SuccessorRecord, action, result string, detail *string) error {
	return c.saveSuccessorWithFallback(ctx, inc, rec, action, result, detail, nil)
}

// A cleanup can outlive the incident or its current step. Choose the
// separate notice from the same read that commits the outcome.
func (c *Controller) saveSuccessorWithFallback(ctx context.Context, inc *types.Incident, rec *types.SuccessorRecord, action, result string, detail *string, fallback *handover) error {
	growing := action == successorPlannedAction || action == successorRequestingAction
	if growing {
		// A write of the pool's recorded size checks for this record under
		// the same lock (sendPoolSize).
		c.removeFirstPools.Lock()
		defer c.removeFirstPools.Unlock()
	}
	now := time.Now()
	var saved *types.Incident
	err := c.store.WithTx(ctx, func(tx store.Tx) error {
		fresh, err := tx.GetIncident(ctx, inc.ID)
		if err != nil {
			return err
		}
		if growing {
			if err := refusePoolSizeOpen(ctx, tx, inc, rec.Pool); err != nil {
				return err
			}
		}
		if fresh.Successor != nil && fresh.Successor.Operation != rec.Operation && (fresh.Successor.Open() || fresh.Successor.Outcome == types.SuccessorHandedOver) {
			return store.ErrConflict
		}
		if action == successorDeleteIntentAction && (!fresh.Successor.Open() || fresh.Successor.Operation != rec.Operation || fresh.State.Halted()) {
			// Ended meanwhile, the successor may be gone: no delete.
			return store.ErrConflict
		}
		if ended := fresh.Successor; ended != nil && ended.Operation == rec.Operation && !ended.Open() && !capacityDeniedAfter(ended, rec, action) {
			// Ended meanwhile, as by an operator's settlement: a pass that
			// read the record before must not write over its outcome.
			return store.ErrConflict
		}
		var size *types.PoolSizeRecord
		if fresh.Successor != nil && fresh.Successor.Operation == rec.Operation {
			size = fresh.Successor.PoolSize
		}
		earlier := earlierNotices(fresh.Successor, rec.Operation)
		fresh.Successor = rec.Clone()
		if fallback != nil && (fresh.State.Halted() || rec.Operation != successorOperation(fresh)) {
			fresh.Successor.Notice, fresh.Successor.NoticeState = keptSuccessorNotice(fresh, *fallback), types.SuccessorNoticePending
		}
		fresh.Successor.EarlierNotices = earlier
		if size != nil {
			// Only savePoolSize moves a follow-up on.
			fresh.Successor.PoolSize = size
		}
		fresh.UpdatedAt = now
		if err := tx.UpdateIncident(ctx, fresh); err != nil {
			return err
		}
		saved = fresh
		params := map[string]string{"operation": rec.Operation, "phase": string(rec.Phase), "outcome": rec.Outcome}
		if detail != nil {
			params[types.AuditDetailParam] = *detail
		}
		return tx.AppendAudit(ctx, &types.AuditEntry{
			IncidentID: inc.ID, Time: now, FromState: fresh.State, ToState: fresh.State,
			Actor: "system", Action: action, Result: result, DryRun: fresh.DryRun,
			Params: params,
		})
	})
	if err != nil {
		return err
	}
	inc.Successor = saved.Successor.Clone()
	inc.Version = saved.Version
	inc.UpdatedAt = saved.UpdatedAt
	return nil
}

// capacityDeniedAfter reports whether rec only names the cause of an
// operation that ended not-created or released because the pool had no
// capacity: the one write over an ended record of the same operation.
func capacityDeniedAfter(ended, rec *types.SuccessorRecord, action string) bool {
	return action == "successor-capacity-denied" && rec.Outcome == types.SuccessorCapacityDenied &&
		(ended.Outcome == types.SuccessorNotCreated || ended.Outcome == types.SuccessorReleased)
}

// awaitSuccessor runs the operation until its successor is accepted. It
// returns an error, and leaves the node alone, when there is no capacity, when
// the provider cannot tie a new instance to the operation, or when the
// successor is not ready within the policy's timeout; a successor created by
// then is removed if nothing runs on it, unless the node it was to replace is
// gone.
func (c *Controller) awaitSuccessor(ctx context.Context, inc *types.Incident, step string) error {
	plat, ok := c.platform.(platform.SuccessorNodeRecycler)
	if !ok || inc.CloudIdentity == nil {
		return owntext.Errorf("%w: the platform cannot prepare a successor", cloud.ErrAddFirstUnavailable)
	}
	var planWaited error
	for {
		err := c.planSuccessor(ctx, inc)
		if err == nil {
			break
		}
		if !errors.Is(err, errPoolSizeOpen) || !c.pause(ctx) {
			return fmt.Errorf("add-first replacement: %w", endedWait(ctx, err, planWaited))
		}
		planWaited = err
		c.advanceOwnPoolSize(ctx, inc)
	}
	var waited error // before the request
	pin := *inc.CloudIdentity
	timeout := recoverymode.EffectiveSuccessorTimeout(c.incidentPolicy(ctx, inc).SuccessorTimeout)
	for {
		rec := inc.Successor.Clone()
		if !rec.Open() {
			return fmt.Errorf("add-first replacement: the successor operation %s ended (%s): %s", rec.Operation, rec.Outcome, rec.Reason)
		}
		if rec.ReadyAt != nil {
			return nil
		}
		if !rec.RequestedAt.IsZero() && time.Since(rec.RequestedAt) > timeout {
			why := noReplacementWithin + timeout.String()
			gone, err := c.keepSuccessorOfGoneNode(ctx, inc, why)
			switch {
			case gone && err != nil:
				return fmt.Errorf("add-first replacement: %s and the node it was to replace is gone; recording that the successor is kept failed and is retried: %w", why, err)
			case gone:
				return keptSuccessorError{handover: lateSuccessorKeptHandover(inc, timeout), err: fmt.Errorf("add-first replacement: %s", inc.Successor.Reason)}
			case err == nil:
				if err := c.releaseSuccessor(ctx, inc, why); err != nil {
					return fmt.Errorf("add-first replacement: %s; removing the successor failed and is retried: %w", why, err)
				}
			default:
				// Without a live read of the original node, removing the
				// successor could leave the pool short.
				if err = c.successorCleanupFailed(ctx, inc, "", err); err != nil {
					c.log.Warn("add-first replacement: reading whether the node to replace exists failed; retrying",
						"incident", inc.ID, "step", step, "operation", rec.Operation, "err", stepLogError(err))
					if !c.pause(ctx) {
						return fmt.Errorf("add-first replacement: waiting for the successor: %w", ctx.Err())
					}
					continue
				}
			}
			return fmt.Errorf("add-first replacement: %s; "+stepLeftNode+" (%s)", why, inc.Target.Node, inc.Successor.Reason)
		}
		if err := c.advanceSuccessor(ctx, inc, plat, pin, rec, step); err != nil {
			if !inc.Successor.UnrequestedPlan() {
				waited = nil // the wait ended before the request
			}
			if successorStops(ctx, err) {
				return endedWait(ctx, err, waited)
			}
			if errors.Is(err, errPoolSizeOpen) {
				// Nothing was requested yet; the reconcile pass records the
				// size.
				waited = fmt.Errorf("add-first replacement: %w", err)
				if !c.pause(ctx) {
					return waited
				}
				continue
			}
			// Refused for another replacement's marker: waited for while
			// that one runs, held for an operator once it has ended.
			var refused *poolmarker.Refused
			if errors.As(err, &refused) && inc.Successor.Open() && inc.Successor.Phase == cloud.SuccessorPlanned {
				if marking, merr := c.markingOf(ctx, pin, []poolmarker.Marker{refused.Marker}); merr == nil && marking.left != nil {
					return c.holdSuccessorRequest(ctx, inc, marking.left)
				}
			}
			// A failed cloud or cluster read is retried until the timeout:
			// the request may already have been accepted.
			c.log.Warn("add-first replacement: a step of the successor operation failed; retrying",
				"incident", inc.ID, "step", step, "operation", rec.Operation, "err", stepLogError(err))
			// The error is the cloud's or the cluster's text: the record and
			// its result say only that a step is retried, and the audit's
			// detail keeps each change of error class.
			if detail := stepFailureDetail(err); inc.Successor.Open() && (inc.Successor.Reason != successorRetryReason || c.lastSuccessorRetry(ctx, inc.ID) != detail) {
				retry := inc.Successor.Clone()
				retry.Reason = successorRetryReason
				reason := successorRetryReason
				if serr := c.saveSuccessorDetail(ctx, inc, retry, "successor-retrying", fmt.Sprintf("operation %s: %s", rec.Operation, reason), &detail); serr != nil {
					c.log.Warn("recording a successor retry failed", "incident", inc.ID, "step", step, "err", stepLogError(serr))
				} else {
					c.rememberSuccessorRetry(inc.ID, detail)
				}
			}
		}
		if successorReady(inc) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("add-first replacement: waiting for the successor: %w", ctx.Err())
		case <-time.After(c.successorPollInterval()):
		}
	}
}

// successorStops reports whether err ends the wait for a successor rather
// than being retried on the next poll.
func successorStops(ctx context.Context, err error) bool {
	return ctx.Err() != nil ||
		errors.Is(err, errHandoverUnsaved) ||
		errors.Is(err, cloud.ErrReplacementCapacity) ||
		errors.Is(err, cloud.ErrNeedsOperator) ||
		errors.Is(err, cloud.ErrAddFirstUnavailable)
}

// advanceSuccessor takes one step of the operation and records it.
func (c *Controller) advanceSuccessor(ctx context.Context, inc *types.Incident, plat platform.SuccessorNodeRecycler, pin cloud.NodeIdentity, rec *types.SuccessorRecord, step string) error {
	if rec.Phase == cloud.SuccessorCreated {
		return c.acceptSuccessor(ctx, inc, plat, pin, rec)
	}
	if rec.UnrequestedPlan() {
		// Record the request time before the request, so the timeout runs
		// from the first attempt even across a restart.
		rec.RequestedAt = time.Now().UTC()
		if err := c.saveSuccessor(ctx, inc, rec, successorRequestingAction,
			fmt.Sprintf("operation %s: requesting a successor of %s in pool %s", rec.Operation, inc.Target.Node, rec.Pool)); err != nil {
			return err
		}
	}
	next, err := plat.PrepareSuccessor(ctx, pin, rec.Successor)
	switch {
	case errors.Is(err, cloud.ErrReplacementCapacity):
		cause := c.capacityFailureReason(inc.ID, step, err) // logs what the provider said
		why := capacityreason.GuidanceOf(err)
		if rerr := c.releaseSuccessor(ctx, inc, why); rerr != nil {
			c.log.Warn("releasing successor after capacity failure", "incident", inc.ID, "step", step, "err", stepLogError(rerr))
			if errors.Is(rerr, errHandoverUnsaved) {
				return fmt.Errorf("add-first replacement: %w", rerr)
			}
			return fmt.Errorf("add-first replacement: replacement capacity unavailable: %w: %s Removing what was requested failed and is retried", cloud.ErrReplacementCapacity, why)
		}
		if inc.Successor.Outcome == types.SuccessorNotCreated || inc.Successor.Outcome == types.SuccessorReleased {
			inc.Successor.Outcome, inc.Successor.CapacityReason = types.SuccessorCapacityDenied, string(cause)
			// why is KubeNeuron's own guidance; the empty detail says so.
			none := ""
			if serr := c.saveSuccessorDetail(ctx, inc, inc.Successor.Clone(), "successor-capacity-denied", why, &none); serr != nil {
				return serr
			}
			c.refusals.reread()
		}
		stepErr := fmt.Errorf("add-first replacement: replacement capacity unavailable: %w: %s This step did not cordon or drain node %s", cloud.ErrReplacementCapacity, why, inc.Target.Node)
		if inc.Successor.Outcome != types.SuccessorCapacityDenied {
			return stepErr
		}
		return deniedSuccessor{
			pool: inc.Successor.Pool, why: why, quota: capacityreason.QuotaOf(err), err: stepErr,
			// releaseSuccessor ends the operation as released in this phase only.
			released:   inc.Successor.Phase == cloud.SuccessorCreated,
			sizeRecord: inc.Successor.PoolSize != nil,
		}
	case errors.Is(err, cloud.ErrNeedsOperator):
		if serr := c.handOverSuccessor(ctx, inc, err); serr != nil {
			return serr
		}
		return cloudMutationError{message: fmt.Sprintf("add-first replacement: %s; "+stepLeftNode+"%s", cloud.ErrNeedsOperator, inc.Target.Node, cloudLogHint), cause: err, logged: true}
	case err != nil:
		var refused *poolmarker.Refused
		if errors.As(err, &refused) {
			return cloudMutationError{message: "another replacement holds the pool marker", cause: err}
		}
		return c.cloudMutationFailure(inc.ID, "add-first replacement", err)
	}
	if next.Operation != rec.Operation || next.Instance != rec.Instance {
		return fmt.Errorf("add-first replacement: the provider answered for operation %q, not %q", next.Operation, rec.Operation)
	}
	if next.Phase == rec.Phase && next.ProviderID == rec.ProviderID {
		return nil
	}
	rec.Successor = next
	if rec.RequestedAt.IsZero() {
		rec.RequestedAt = time.Now().UTC()
	}
	result := fmt.Sprintf("operation %s: successor %s", rec.Operation, next.Phase)
	if next.ProviderID != "" {
		result += " as " + next.ProviderID
	}
	return c.saveSuccessor(ctx, inc, rec, "successor-"+string(next.Phase), result)
}

// acceptSuccessor accepts a created successor once its node is Ready and
// schedulable, joined after the request, can run at least every extended
// resource the replaced node advertised, and its agent has registered after
// the request with its accelerators. Inventory without allocatable resources,
// or a node in the pool that this operation did not create, never counts.
func (c *Controller) acceptSuccessor(ctx context.Context, inc *types.Incident, plat platform.SuccessorNodeRecycler, pin cloud.NodeIdentity, rec *types.SuccessorRecord) error {
	node, err := plat.SuccessorNode(ctx, rec.ProviderID)
	if err != nil || !node.Found {
		return err
	}
	if rec.Node != node.Name || rec.NodeUID != node.UID {
		rec.Node, rec.NodeUID = node.Name, node.UID
		if err := c.saveSuccessor(ctx, inc, rec, "successor-registered",
			fmt.Sprintf("operation %s: successor is node %s", rec.Operation, node.Name)); err != nil {
			return err
		}
	}
	if reason := c.successorNotReady(ctx, inc, pin, rec, node); reason != "" {
		if rec.Reason != reason {
			rec.Reason = reason
			return c.saveSuccessor(ctx, inc, rec, "successor-waiting", fmt.Sprintf("operation %s: %s", rec.Operation, reason))
		}
		return nil
	}
	now := time.Now().UTC()
	rec.ReadyAt, rec.Reason = &now, ""
	rec.SuccessorZone = node.Zone
	// Without the old node's device inventory, no device of the successor's was checked either.
	ready := "is Ready with its accelerators;"
	if rec.ExpectedGPUs == 0 {
		ready = "is Ready and advertises the same accelerator capacity. Device health on it was not checked;"
	}
	placement := successorPlacement(rec, inc.Target.Node)
	if placement != "" {
		placement = "." + placement
	}
	return c.saveSuccessor(ctx, inc, rec, "successor-ready",
		fmt.Sprintf("operation %s: successor %s %s two nodes run until %s is removed", rec.Operation, node.Name, ready, inc.Target.Node)+placement)
}

// successorPlacement uses the node labels captured before the original node was removed.
func successorPlacement(rec *types.SuccessorRecord, original string) string {
	if rec.SuccessorZone == "" || rec.OriginalZone == "" {
		return ""
	}
	if rec.SuccessorZone == rec.OriginalZone {
		return fmt.Sprintf(" Successor %s is in zone %s, the same as %s.", rec.Node, rec.SuccessorZone, original)
	}
	return fmt.Sprintf(" Successor %s is in zone %s; %s was in zone %s (policy allows any zone of the pool).", rec.Node, rec.SuccessorZone, original, rec.OriginalZone)
}

func (c *Controller) successorNotReady(ctx context.Context, inc *types.Incident, pin cloud.NodeIdentity, rec *types.SuccessorRecord, node platform.SuccessorNode) string {
	switch {
	case node.Name == pin.Node:
		return "the provider named the node being replaced as its successor"
	case !node.CreatedAt.After(rec.RequestedAt):
		return fmt.Sprintf("node %s existed before the request", node.Name)
	case !node.Ready:
		return fmt.Sprintf("node %s is not Ready", node.Name)
	case node.Unschedulable:
		return fmt.Sprintf("node %s is not schedulable", node.Name)
	}
	if len(rec.Expected) == 0 && rec.ExpectedGPUs == 0 {
		return fmt.Sprintf("no accelerators of %s were recorded to compare against", pin.Node)
	}
	for name, count := range rec.Expected {
		if node.Allocatable[name] < count {
			return fmt.Sprintf("node %s has %d allocatable %s, fewer than the %d of %s", node.Name, node.Allocatable[name], name, count, pin.Node)
		}
	}
	if len(rec.Expected) == 0 {
		// Only the agent's count is on record: the successor must still make
		// that many devices allocatable, under whatever resource name.
		var allocatable int64
		for _, n := range node.Allocatable {
			allocatable += max(n, 0)
		}
		if allocatable < int64(rec.ExpectedGPUs) {
			return fmt.Sprintf("node %s has %d allocatable accelerator resources, fewer than the %d accelerators the agent of %s reported", node.Name, allocatable, rec.ExpectedGPUs, pin.Node)
		}
	}
	registered, err := c.store.GetNode(ctx, node.Name)
	if err != nil || registered == nil {
		return fmt.Sprintf("no agent has registered node %s yet", node.Name)
	}
	if registered.UID != node.UID || !registered.AgentLastSeen.After(rec.RequestedAt) {
		return fmt.Sprintf("the agent on %s has not registered since the request", node.Name)
	}
	// An agent that saw no device on the old node (no inventory for this
	// vendor) is not asked for one on the successor: allocatable and a fresh
	// registration are the whole check then.
	if rec.ExpectedGPUs > 0 && len(registered.GPUs) == 0 {
		return fmt.Sprintf("the agent on %s has not reported its accelerators since the request", node.Name)
	}
	if len(registered.GPUs) < rec.ExpectedGPUs {
		return fmt.Sprintf("the agent on %s reports %d accelerators, fewer than the %d of %s", node.Name, len(registered.GPUs), rec.ExpectedGPUs, pin.Node)
	}
	return ""
}

// endSuccessor closes the operation with an outcome and records how long two
// nodes ran.
func (c *Controller) endSuccessor(ctx context.Context, inc *types.Incident, outcome, reason string) error {
	return c.endSuccessorFor(ctx, inc, outcome, ownFailure(reason))
}

// warnSuccessor keeps the cause of a failed cleanup or handover in the
// same filtered log as the step, even when the step has already ended.
func (c *Controller) warnSuccessor(ctx context.Context, inc *types.Incident, msg string, err error) {
	if c.log != nil && err != nil {
		c.log.Warn(msg, "incident", inc.ID, "step", c.stepForLog(ctx, inc, "platform.replace_node"),
			"operation", inc.Successor.Operation, "err", stepLogError(err))
	}
}

// replacementHandedOver starts the reason that handOverSuccessor records.
const replacementHandedOver = "the replacement was handed to an operator"

// handOverSuccessor ends the operation for an operator because of err. The
// record keeps KubeNeuron's sentence, which the webhook sends with the
// incident. The provider diagnostic stays in the controller log.
func (c *Controller) handOverSuccessor(ctx context.Context, inc *types.Incident, err error) error {
	if c.log != nil {
		c.log.Warn("replacement handed to operator", "incident", inc.ID, "step", c.stepForLog(ctx, inc, "platform.replace_node"), "err", stepLogError(err))
	}
	reason := errorFailure(replacementHandedOver, err, "")
	reason.said += cloudLogHint
	reason.auditDetail = ""
	return c.endSuccessorFor(ctx, inc, types.SuccessorHandedOver, reason)
}

func (c *Controller) endSuccessorFor(ctx context.Context, inc *types.Incident, outcome string, reason failure) error {
	return c.endSuccessorNoticed(ctx, inc, outcome, reason, "")
}

// endSuccessorNoticed ends the operation as endSuccessorFor does and, unless
// notice is "", records with it the notice that sweepSuccessorNotices sends.
func (c *Controller) endSuccessorNoticed(ctx context.Context, inc *types.Incident, outcome string, reason failure, notice string) error {
	return c.endSuccessorWithFallback(ctx, inc, outcome, reason, notice, nil)
}

func (c *Controller) endSuccessorWithFallback(ctx context.Context, inc *types.Incident, outcome string, reason failure, notice string, fallback *handover) error {
	rec := inc.Successor.Clone()
	if rec == nil || !rec.Open() {
		return nil
	}
	now := time.Now().UTC()
	rec.PoolSize = c.poolSizeAfter(rec, outcome)
	rec.Outcome, rec.Reason, rec.OwnReason, rec.EndedAt = outcome, reason.said, reason.said != "", &now
	if notice != "" {
		rec.Notice, rec.NoticeState = notice, types.SuccessorNoticePending
	}
	result := fmt.Sprintf("operation %s ended %s", rec.Operation, outcome)
	if reason.said != "" {
		result += ": " + reason.said
	}
	detail := reason.auditDetail
	if err := c.saveSuccessorWithFallback(ctx, inc, rec, "successor-"+outcome, result, &detail, fallback); err != nil {
		if outcome != types.SuccessorHandedOver {
			return err
		}
		c.unsavedHandovers.Store(inc.ID, unsavedHandover{operation: rec.Operation, reason: reason, notice: notice, fallback: fallback})
		return fmt.Errorf("%w: %w", errHandoverUnsaved, err)
	}
	c.unsavedHandovers.Delete(inc.ID)
	c.poolReplacementEnded(rec.Pool)
	if outcome == types.SuccessorReplaced {
		c.refusals.reread()
	}
	if rec.ReadyAt != nil {
		metrics.ReplacementOverlapSeconds.WithLabelValues(providerOf(inc), rec.Pool, outcome).Observe(now.Sub(*rec.ReadyAt).Seconds())
	}
	return nil
}

// errHandoverUnsaved holds the step of a replacement that goes to an operator
// when the store did not take that. An ordinary failure of the step would
// start the next playbook on a pool that an operator has to check first.
var errHandoverUnsaved = errors.New("the hand-over of the replacement to an operator is not saved yet")

// unsavedHandover is what endSuccessorWithFallback could not save.
type unsavedHandover struct {
	operation string
	reason    failure
	notice    string
	fallback  *handover
	// cordoned is the replacement's Node while releaseSuccessor's hold on it is
	// still to be released, "" otherwise.
	cordoned string
	// goneNode is the Node whose absence the hand-over rests on, "" when it
	// rests on something else.
	goneNode string
}

// restsOnGoneNode notes with inc's hand-over, when err says that the store did
// not take it, that it rests on node being gone. It returns err.
func (c *Controller) restsOnGoneNode(inc *types.Incident, node string, err error) error {
	if errors.Is(err, errHandoverUnsaved) {
		if v, ok := c.unsavedHandovers.Load(inc.ID); ok {
			unsaved := v.(unsavedHandover)
			unsaved.goneNode = node
			c.unsavedHandovers.Store(inc.ID, unsaved)
		}
	}
	return err
}

// successorHoldKeptWarning goes into a hand-over that is saved after the hold
// on node, the replacement's Node, could not be released.
func successorHoldKeptWarning(node string) string {
	return "KubeNeuron could not confirm that it released its hold on replacement node " + node + ". The node can still be cordoned. Check which holds remain before you uncordon it."
}

// retryUnsavedHandover saves the hand-over of inc's replacement that an
// earlier write did not. It asks nothing of the cloud. The hold that the
// removal took on the replacement's Node is released first, so that the text
// that is saved can say when that failed. A hand-over that rests on a Node
// being gone is saved only after another read that does not find it: found
// again, the hand-over is dropped and inc goes on as without it; a failed read
// keeps it for the next try. The hand-over is kept in memory only: a
// controller that starts finds the operation open and follows it from the
// cloud, as after any stop.
func (c *Controller) retryUnsavedHandover(ctx context.Context, inc *types.Incident) (err error) {
	v, ok := c.unsavedHandovers.Load(inc.ID)
	if !ok {
		return nil
	}
	h := v.(unsavedHandover)
	if !inc.Successor.Open() || inc.Successor.Operation != h.operation {
		c.unsavedHandovers.Delete(inc.ID)
		return nil
	}
	try, done := c.turns.retry(retryKey{inc.ID, retryUnsavedHandover})
	if !try {
		return fmt.Errorf("%w: %w", errHandoverUnsaved, errRetryLater)
	}
	defer func() { done(err) }()
	if h.fallback == nil && h.notice == "" {
		// The incident may have ended since: the notice is then the only
		// word an operator gets.
		fallback := successorHandoverFor(inc, h.reason.said)
		h.fallback = &fallback
	}
	reason, fallback := h.reason, h.fallback
	if h.cordoned != "" {
		if err := c.releaseUnsavedHold(ctx, inc, h.cordoned); err != nil {
			c.warnSuccessor(ctx, inc, "releasing the hold on a replacement handed to an operator failed", err)
			warned := *h.fallback
			warned.What += " " + successorHoldKeptWarning(h.cordoned)
			reason, fallback = ownFailure(warned.message()), &warned
		} else {
			h.cordoned = ""
		}
	}
	if h.goneNode != "" {
		exists, err := c.nodeExistsNow(ctx, h.goneNode)
		if err != nil {
			return fmt.Errorf("%w: reading whether the node it rests on is still gone: %w", errHandoverUnsaved, err)
		}
		if exists {
			c.unsavedHandovers.Delete(inc.ID)
			return nil
		}
	}
	err = c.endSuccessorWithFallback(ctx, inc, types.SuccessorHandedOver, reason, h.notice, fallback)
	if err != nil {
		// The next try does both again, from the text without the warning.
		c.unsavedHandovers.Store(inc.ID, h)
	}
	return err
}

// nodeExistsNow is a live read of whether node exists, within a time of its
// own.
func (c *Controller) nodeExistsNow(ctx context.Context, node string) (bool, error) {
	presence, ok := c.platform.(platform.NodePresence)
	if !ok {
		return false, errors.New("the platform cannot say whether a node exists")
	}
	ctx, cancel := context.WithTimeout(ctx, successorSweepTimeout)
	defer cancel()
	return presence.NodeExists(ctx, node)
}

// releaseUnsavedHold releases releaseSuccessor's hold on node, within a time
// of its own: a Kubernetes API that does not answer must not keep the
// hand-over from being saved.
func (c *Controller) releaseUnsavedHold(ctx context.Context, inc *types.Incident, node string) error {
	ctx, cancel := context.WithTimeout(ctx, successorSweepTimeout)
	defer cancel()
	_, _, err := c.platform.ReleaseCordonOwners(ctx, node, []string{successorReleaseOwner(inc.ID)})
	return err
}

// forgetEndedHandovers drops the unsaved hand-overs of operations that are not
// among open any more: an operator settled them, and their incident may have
// ended too, so that no other pass comes back to it.
func (c *Controller) forgetEndedHandovers(open []*types.Incident) {
	c.unsavedHandovers.Range(func(id, v any) bool {
		if !c.isInFlight(id.(string)) && !slices.ContainsFunc(open, func(inc *types.Incident) bool {
			return inc.ID == id && inc.Successor.Operation == v.(unsavedHandover).operation
		}) {
			c.unsavedHandovers.Delete(id)
		}
		return true
	})
}

func providerOf(inc *types.Incident) string {
	if inc.CloudIdentity == nil {
		return ""
	}
	scheme, _, ok := strings.Cut(inc.CloudIdentity.ProviderID, "://")
	if !ok {
		return ""
	}
	return scheme
}

// releaseSuccessor removes the successor of an abandoned replacement. A
// created successor is cordoned first and removed only if no workload other
// than DaemonSet and mirror pods runs on it. If it has other work, try
// to release our hold and leave the node for an operator. Cleanup never
// evicts that work.
func (c *Controller) releaseSuccessor(ctx context.Context, inc *types.Incident, why string) error {
	rec := inc.Successor.Clone()
	if !rec.Open() {
		return nil
	}
	if rec.DeleteIntentAt != nil {
		return fmt.Errorf("the removal of %s was recorded for operation %s, so its successor is not removed", rec.Instance, rec.Operation)
	}
	if rec.Phase == "" || rec.UnrequestedPlan() {
		// Nothing was asked of the cloud: the request time is recorded
		// before the request.
		return c.endSuccessor(ctx, inc, types.SuccessorNotCreated, why)
	}
	plat, ok := c.platform.(platform.SuccessorNodeRecycler)
	if !ok {
		return fmt.Errorf("the platform cannot release a successor")
	}
	if rec.Phase == cloud.SuccessorRequested && inc.CloudIdentity != nil {
		// Poll the existing request before cleanup so a newly visible node goes
		// through the same persisted identity and workload checks as any other.
		next, err := plat.PrepareSuccessor(ctx, *inc.CloudIdentity, rec.Successor)
		if err == nil {
			if !sameSuccessor(next, rec.Successor) ||
				(next.Phase != cloud.SuccessorRequested && next.Phase != cloud.SuccessorCreated) ||
				(next.Phase == cloud.SuccessorCreated && next.ProviderID == "") {
				return c.handOverSuccessorCleanup(ctx, inc, unidentifiedSuccessorHandover(inc.Target.Node, rec.Pool, inc.ID))
			}
			if next.Phase == cloud.SuccessorCreated {
				rec.Successor = next
				if err := c.saveSuccessor(ctx, inc, rec, "successor-created", "identified successor before cleanup: "+next.ProviderID); err != nil {
					return err
				}
			}
		} else if !errors.Is(err, cloud.ErrReplacementCapacity) && !errors.Is(err, cloud.ErrNeedsOperator) {
			return c.successorCleanupFailed(ctx, inc, "", err)
		} else {
			c.warnSuccessor(ctx, inc, "checking a requested successor before cleanup failed", err)
		}
	}
	owner := successorReleaseOwner(inc.ID)
	cordoned := ""
	if rec.Phase == cloud.SuccessorCreated {
		node, err := plat.SuccessorNode(ctx, rec.ProviderID)
		if err != nil {
			return c.successorCleanupFailed(ctx, inc, "", err)
		}
		if node.Found {
			if err := c.platform.CordonForOwner(ctx, node.Name, owner, "kubeneuron: removing an unused replacement"); err != nil {
				var read *platform.CordonReadError
				if errors.As(err, &read) {
					return c.successorCleanupFailed(ctx, inc, "", err)
				}
				return successorHoldFailed(node.Name, true, err)
			}
			cordoned = node.Name
			workloads, err := c.platform.NodeWorkloads(ctx, node.Name)
			if err != nil {
				return c.successorCleanupFailed(ctx, inc, cordoned, err)
			}
			if busy := runningWork(workloads); busy != "" {
				what := fmt.Sprintf("Replacement node %s in pool %s is running %s, so KubeNeuron did not remove it. Pool %s may now have one node more than planned, and that node is billed.", node.Name, rec.Pool, busy, rec.Pool)
				return c.handOverAfterSuccessorHold(ctx, inc, cordoned, handover{What: what, Check: busySuccessorCheck, Command: settlementCommand(inc.ID)})
			}
		}
	}
	err := plat.ReleaseSuccessor(ctx, rec.Successor)
	var found *addfirst.SuccessorUnchecked
	if rec.Phase != cloud.SuccessorCreated && errors.As(err, &found) {
		// The release was the first to see the machine: it is stored like one
		// that a poll identified, and its node checked before it is removed.
		next := found.Successor
		if !sameSuccessor(next, rec.Successor) || next.Phase != cloud.SuccessorCreated || next.ProviderID == "" {
			return c.handOverSuccessorCleanup(ctx, inc, unidentifiedSuccessorHandover(inc.Target.Node, rec.Pool, inc.ID))
		}
		rec.Successor = next
		if err := c.saveSuccessor(ctx, inc, rec, "successor-created", "identified successor before cleanup: "+next.ProviderID); err != nil {
			return err
		}
		return c.releaseSuccessor(ctx, inc, why)
	}
	if errors.Is(err, cloud.ErrNeedsOperator) {
		c.warnSuccessor(ctx, inc, "removing a successor needs an operator", err)
		// Persist the handover before touching the cordon. After a restart
		// the janitor can retry the uncordon without repeating cloud cleanup.
		h := unconfirmedSuccessorHandover(inc.Target.Node, rec.Pool, inc.ID)
		var raised *addfirst.DesiredRaised
		if errors.As(err, &raised) {
			h = desiredRaisedHandover(raised, inc.ID)
		} else if errors.Is(err, addfirst.ErrOldInstanceGone) {
			h = oldMachineGoneHandover(inc)
			// Gone from its pool: an operator is told at once when the
			// machine itself is not terminated, or could not be read.
			if specific, ok := oldInstanceHandover(inc, c.checkOldInstance(ctx, inc), true); ok {
				h = specific
			}
		} else if errors.Is(err, addfirst.ErrSuccessorUnidentified) {
			h = handover{
				What:    "KubeNeuron planned to add a replacement machine but could not identify one. The pool is back at its planned size. A machine outside the pool can still be running and billed.",
				Check:   "Look with your cloud provider for a machine that was created for this pool and is not in it, and delete it if nothing needs it. Then run",
				Command: settlementCommand(inc.ID),
			}
		} else if errors.Is(err, addfirst.ErrSuccessorRemains) {
			h = remainingSuccessorHandover(inc.Target.Node, rec.Pool, inc.ID)
		}
		err := c.handOverSuccessorCleanup(ctx, inc, h)
		if errors.Is(err, errHandoverUnsaved) {
			// The pass that saves it releases the hold too.
			if v, ok := c.unsavedHandovers.Load(inc.ID); ok {
				unsaved := v.(unsavedHandover)
				unsaved.cordoned = cordoned
				c.unsavedHandovers.Store(inc.ID, unsaved)
			}
			return err
		}
		// Saved, also when the incident did not follow it to an operator yet.
		if cordoned != "" {
			c.uncordonAbandoned(ctx, platform.CordonedNode{Name: cordoned}, owner, inc, "the replacement was handed to an operator")
		}
		return err
	}
	if err != nil {
		// Any other error of ReleaseSuccessor is for a later pass to try again:
		// a read that failed, or a change still under way.
		return c.successorCleanupFailed(ctx, inc, cordoned, err)
	}
	if rec.Phase == cloud.SuccessorCreated {
		return c.endSuccessor(ctx, inc, types.SuccessorReleased, why)
	}
	return c.endSuccessor(ctx, inc, types.SuccessorNotCreated, why)
}

// sameSuccessor reports whether a and b are the same operation on the same
// instance and pool.
func sameSuccessor(a, b cloud.Successor) bool {
	return a.Operation == b.Operation && a.Instance == b.Instance && a.Pool == b.Pool
}

// successorCleanupFailed saves the first retryable failure across restarts.
// Only another failure at or after the limit hands the cleanup to an
// operator. A successful retry can finish even after the limit.
func (c *Controller) successorCleanupFailed(ctx context.Context, inc *types.Incident, cordoned string, err error) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return err
	}
	// The read that failed may have used up the pass's time.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), successorSweepTimeout)
	defer cancel()
	if !successorCleanupOverdue(inc.Successor) {
		return c.saveSuccessorRetry(ctx, inc, err)
	}
	c.warnSuccessor(ctx, inc, "removing an abandoned successor kept failing; an operator gets it", err)
	h := unconfirmedSuccessorHandover(inc.Target.Node, inc.Successor.Pool, inc.ID)
	var leaving *addfirst.SuccessorLeaving
	if errors.As(err, &leaving) {
		h = remainingSuccessorHandover(inc.Target.Node, inc.Successor.Pool, inc.ID)
	}
	return c.handOverAfterSuccessorHold(ctx, inc, cordoned, h)
}

// successorCleanupDeadline is when another failure hands the cleanup of rec to
// an operator; zero while none has failed.
func successorCleanupDeadline(rec *types.SuccessorRecord) time.Time {
	if rec.CleanupFailedAt == nil {
		return time.Time{}
	}
	return rec.CleanupFailedAt.Add(removeFirstDeadline)
}

func successorCleanupOverdue(rec *types.SuccessorRecord) bool {
	return rec.CleanupFailedAt != nil && time.Since(*rec.CleanupFailedAt) >= removeFirstDeadline
}

const successorReleaseReadWarning = "KubeNeuron could not read the replacement Node to release its hold. The Node can still be cordoned. Check which holds remain before you uncordon it."

// A read before releasing our hold can use up the same hour. Do not try
// the release again here. Once the operation ends the janitor can retry.
func (c *Controller) handOverAfterSuccessorHold(ctx context.Context, inc *types.Incident, node string, h handover) error {
	if node == "" {
		return c.handOverSuccessorCleanup(ctx, inc, h)
	}
	_, _, err := c.platform.ReleaseCordonOwners(ctx, node, []string{successorReleaseOwner(inc.ID)})
	if err == nil {
		return c.handOverSuccessorCleanup(ctx, inc, h)
	}
	var read *platform.CordonReadError
	if !errors.As(err, &read) || errors.Is(ctx.Err(), context.Canceled) {
		return successorHoldFailed(node, false, err)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), successorSweepTimeout)
	defer cancel()
	if !successorCleanupOverdue(inc.Successor) {
		return c.saveSuccessorRetry(ctx, inc, err)
	}
	c.warnSuccessor(ctx, inc, "reading the replacement node before releasing its hold failed", err)
	h.What += " " + successorReleaseReadWarning
	return c.handOverSuccessorCleanup(ctx, inc, h)
}

func (c *Controller) saveSuccessorRetry(ctx context.Context, inc *types.Incident, err error) error {
	rec := inc.Successor.Clone()
	var leaving *addfirst.SuccessorLeaving
	left := errors.As(err, &leaving)
	moved := left && !maps.Equal(rec.State, leaving.Successor.State)
	if rec.CleanupFailedAt != nil && !moved {
		return err
	}
	if rec.CleanupFailedAt == nil {
		now := time.Now().UTC()
		rec.CleanupFailedAt = &now
	}
	if moved {
		rec.State = maps.Clone(leaving.Successor.State)
	}
	rec.Reason = successorRetryReason
	detail := stepFailureDetail(err)
	if serr := c.saveSuccessorDetail(ctx, inc, rec, "successor-retrying", fmt.Sprintf("operation %s: %s", rec.Operation, rec.Reason), &detail); serr != nil {
		return serr
	}
	c.rememberSuccessorRetry(inc.ID, detail)
	return err
}

const busySuccessorCheck = "Check its workloads and the size of the pool, and remove the extra node when it is safe. Then run"

// unidentifiedSuccessorHandover is for a successor whose identity the pool
// no longer confirms during cleanup: nothing was removed.
func unidentifiedSuccessorHandover(node, pool, id string) handover {
	return handover{What: fmt.Sprintf("KubeNeuron could not confirm which machine in pool %s it added as a replacement for node %s, so it removed none. The pool may have one node more than planned, and that node is billed.", pool, node), Check: fmt.Sprintf("Check which machines remain in pool %s and its size, then run", pool), Command: settlementCommand(id)}
}

func unconfirmedSuccessorHandover(node, pool, id string) handover {
	return handover{What: fmt.Sprintf("KubeNeuron could not confirm that the replacement node for %s was removed from pool %s. The pool may not have the planned number of nodes; a node more than planned can be billed.", node, pool), Check: fmt.Sprintf("Check which machines remain in pool %s and its size, then run", pool), Command: settlementCommand(id)}
}

// desiredRaisedHandover is for an EKS successor whose one launch the cloud
// refused, while the Auto Scaling group's desired size stays raised: the
// group can still launch a machine.
func desiredRaisedHandover(raised *addfirst.DesiredRaised, id string) handover {
	return handover{
		What:    fmt.Sprintf("The cloud refused the new node, and the desired size of Auto Scaling group %s is still above %s, its size before KubeNeuron's request. KubeNeuron does not lower it. The group can still launch a machine, which can be billed.", raised.Group, raised.Before),
		Check:   fmt.Sprintf("Check the group for a machine that is being launched or was launched. If there is none, set the desired size back to %s. If there is one, decide which machine to remove before you lower the size: lowering the desired size alone lets Auto Scaling choose the machine. Then run", raised.Before),
		Command: settlementCommand(id),
	}
}

// remainingSuccessorHandover is for a successor that is leaving its pool, or
// left it, and whose machine is not shown as deleted.
func remainingSuccessorHandover(node, pool, id string) handover {
	return handover{What: fmt.Sprintf("The new machine that KubeNeuron added to pool %s as a replacement for node %s is leaving the pool or has left it, and KubeNeuron could not confirm that it is deleted. It may still be running and billed.", pool, node), Check: "Find the new machine with your cloud provider, and delete it if nothing needs it. Then run", Command: settlementCommand(id)}
}

// handOverSuccessorCleanup ends the operation for an operator. The incident
// goes to them with h while it waits for this operation; otherwise the
// operation ends with a notice of h.
func (c *Controller) handOverSuccessorCleanup(ctx context.Context, inc *types.Incident, h handover) error {
	if err := c.endSuccessorWithFallback(ctx, inc, types.SuccessorHandedOver, ownFailure(h.message()), "", &h); err != nil {
		return err
	}
	if inc.Successor.NoticeState == types.SuccessorNoticePending {
		return nil
	}
	return c.quarantineAfterStep(ctx, inc, h, false)
}

// savedSuccessorHandover is the handover saved with the replacement of inc's
// current attempt when inc itself did not go to an operator, as when the
// controller stopped between the two writes. Nothing else may run for inc
// then: its next step, or the next playbook, would act on a pool that an
// operator has to check first.
func savedSuccessorHandover(inc *types.Incident) (handover, bool) {
	s := inc.Successor
	if s == nil || s.Outcome != types.SuccessorHandedOver || s.Operation != successorOperation(inc) || inc.State.Halted() {
		return handover{}, false
	}
	if !s.OwnReason || s.Reason == "" {
		// An earlier release recorded it, and its reason can be the provider's
		// own text. No form of it says otherwise: it stays in the record, for a
		// reader of the diagnostics.
		return handover{
			What:    fmt.Sprintf("KubeNeuron handed the replacement of %s in pool %s to an operator before this version was installed, and the saved reason is not shown here.", inc.Target.Node, s.Pool),
			Check:   "Check the pool's size and members against the incident's record. Then run",
			Command: settlementCommand(inc.ID),
		}, true
	}
	return successorHandoverFor(inc, s.Reason), true
}

// successorHandoverFor is the handover that reason, KubeNeuron's own text for
// inc's replacement handed to an operator, was saved for.
func successorHandoverFor(inc *types.Incident, reason string) handover {
	command := settlementCommand(inc.ID)
	// The record keeps the whole message. The sentence it is cut after does
	// not matter: the parts are joined again as they were.
	if text, ok := strings.CutSuffix(reason, " "+command); ok {
		if what, check, ok := strings.Cut(text, ". "); ok {
			return handover{What: what + ".", Check: check, Command: command}
		}
	}
	if why, ok := strings.CutSuffix(reason, goneNodeKept); ok {
		if timeout, err := time.ParseDuration(strings.TrimPrefix(why, noReplacementWithin)); err == nil {
			return lateSuccessorKeptHandover(inc, timeout)
		}
		return goneNodeSuccessorHandover(inc)
	}
	h := unconfirmedSuccessorHandover(inc.Target.Node, inc.Successor.Pool, inc.ID)
	h.What = strings.ToUpper(reason[:1]) + reason[1:]
	return h
}

// runningWork names a workload on the node that is neither infrastructure nor
// finished, or "".
func runningWork(workloads []platform.Workload) string {
	for _, w := range workloads {
		switch w.DrainExclusion {
		case platform.DrainExclusionTerminal, platform.DrainExclusionInfrastructure:
			continue
		}
		return "workload " + w.Namespace + "/" + w.Name
	}
	return ""
}

// sweepSuccessors settles open successor operations nobody is waiting on any
// more: the incident ended or moved to another attempt, or it waits outside
// a step while its successor is still not ready past the timeout. While the
// node being replaced is gone, nothing is removed: the successor may be all
// that is left of the pool's capacity. An accepted successor whose incident
// waits for its replace step is followed from the pool once someone else
// removed that node (followKeptSuccessor).
func (c *Controller) sweepSuccessors(ctx context.Context) {
	pending := c.failedReleases.pendingRefusals(successorSweepRefusals)
	open, err := c.store.ListIncidents(ctx, store.IncidentFilter{OpenSuccessor: true})
	if err != nil {
		c.log.Error("listing open successor operations failed", "err", stepLogError(err))
		return
	}
	for _, inc := range open {
		delete(pending, releaseHold{inc.ID, successorSweepRefusals})
	}
	c.failedReleases.forgetMissingRefusals(successorSweepRefusals, pending)
	c.forgetEndedHandovers(open)
	for _, inc := range open {
		if c.isInFlight(inc.ID) {
			continue
		}
		if _, unsaved := c.unsavedHandovers.Load(inc.ID); unsaved {
			if err := c.retryUnsavedHandover(ctx, inc); err != nil && !errors.Is(err, errRetryLater) {
				c.warnSuccessor(ctx, inc, "saving the hand-over of a replacement failed; retrying", err)
			}
			continue
		}
		if inc.Successor.DeleteIntentAt != nil {
			// The delete may have reached the cloud: the successor may be
			// all that is left of the old node, and is never released.
			hour := inc.Successor.DeleteIntentAt.Add(removeFirstDeadline)
			if try, done := c.turns.retryBy(retryKey{inc.ID, retryRecordedDelete}, hour); try {
				done(c.sweepSuccessorDelete(ctx, inc))
			}
			continue
		}
		if keptSuccessor(inc) {
			if try, done := c.turns.retryBy(retryKey{inc.ID, retryKept}, c.keptSuccessorDeadline(ctx, inc)); try {
				done(c.followKeptSuccessor(ctx, inc))
			}
			continue
		}
		why := c.successorAbandoned(ctx, inc)
		if why == "" {
			continue
		}
		if try, done := c.turns.retryBy(retryKey{inc.ID, retryAbandoned}, successorCleanupDeadline(inc.Successor)); try {
			done(c.sweepSuccessor(ctx, inc, why))
		}
	}
}

// sweepSuccessor releases one abandoned successor within a bounded time, so a
// cloud API that does not answer cannot stall the reconcile pass. A plan
// nothing was requested for has no successor to keep, so it ends as not
// created whether or not the node it was to replace is still there. It returns
// why the successor is not settled yet, which it has logged.
func (c *Controller) sweepSuccessor(ctx context.Context, inc *types.Incident, why string) error {
	ctx, cancel := context.WithTimeout(ctx, successorSweepTimeout)
	defer cancel()
	gone, err := c.successorNodeGone(ctx, inc)
	if gone {
		err := c.keepSweptSuccessor(ctx, inc, why)
		if err != nil {
			c.log.Error("recording a kept successor failed", "incident", inc.ID,
				"step", c.stepForLog(ctx, inc, "platform.replace_node"), "err", stepLogError(err))
		}
		return err
	}
	if err != nil {
		if err = c.successorCleanupFailed(ctx, inc, "", err); err != nil {
			c.warnSuccessor(ctx, inc, "checking the original node before successor cleanup failed", err)
			return err
		}
	} else {
		err = c.releaseSuccessor(ctx, inc, why)
	}
	if err == nil {
		c.failedReleases.reset(inc.ID, successorSweepRefusals)
		return nil
	}
	var refused successorHoldRefused
	if !errors.As(err, &refused) {
		c.warnSuccessor(ctx, inc, "removing an abandoned successor failed; retrying", err)
		return err
	}
	if c.logOnce.first("successor-sweep/" + refused.node + "/" + inc.ID) {
		c.warnSuccessor(ctx, inc, "removing an abandoned successor failed; retrying", err)
	}
	if c.failedReleases.add(inc.ID, successorSweepRefusals) >= abandonedReleaseNoticeAfter {
		c.reportSuccessorKept(ctx, inc, refused.node, refused.cordon, err)
	}
	return err
}

// successorSweepRefusals counts in failedReleases, per incident, the sweeps in
// a row that ended in a refusal of the Kubernetes API to cordon an abandoned
// successor's node or to release KubeNeuron's hold on it.
const successorSweepRefusals = "successor-sweep"

// successorHoldRefused is the error of a successor release that the Kubernetes
// API refused on the successor's Node: the cordon that comes before the
// removal (cordon), or the release of that cordon when the node is not
// removed. Its text is the API's.
type successorHoldRefused struct {
	node   string
	cordon bool
	err    error
}

func (e successorHoldRefused) Error() string { return e.err.Error() }

func (e successorHoldRefused) Unwrap() error { return e.err }

// successorHoldFailed marks err as a successorHoldRefused when the Kubernetes
// API refused the change to node; any other error is returned as it is.
func successorHoldFailed(node string, cordon bool, err error) error {
	if errors.Is(err, platform.ErrNodeChangeRefused) {
		return successorHoldRefused{node: node, cordon: cordon, err: err}
	}
	return err
}

// reportSuccessorKept reports repeated cordon or release failures once
// per controller start or change of leader. A release whose outcome is
// unknown shares the notice key with a refused release.
func (c *Controller) reportSuccessorKept(ctx context.Context, inc *types.Incident, node string, cordon bool, err error) {
	key := successorReleaseKeptAction + "/" + node
	line := "an abandoned successor stays because its node could not be changed"
	var message string
	switch {
	case cordon:
		key = successorCordonKeptAction + "/" + node
		message = successorCordonKeptMessage(node, inc.Successor.Pool, inc.ID)
	case inc.Successor.Outcome != settledByOperator && errors.Is(err, platform.ErrNodeChangeRefused):
		// After settlement the operator has already decided what to keep.
		message = successorReleaseKeptMessage(node, inc.Successor.Pool, inc.ID)
	default:
		line, message = unconfirmedReleaseLog, unconfirmedReleaseMessage(node, inc.ID)
	}
	if c.notifier == nil || !c.markCordonReported(key, inc.ID) {
		return
	}
	c.log.Warn(line,
		"node", node, "incident", inc.ID, "operation", inc.Successor.Operation,
		"step", c.stepForLog(ctx, inc, "platform.replace_node"), "err", stepLogError(err))
	if err := c.notifier.Notify(ctx, notify.NotifyEvent{
		Kind: notify.EventNodeKept, Node: node, IncidentID: inc.ID, Message: message,
	}); err != nil {
		c.log.Warn("reporting an abandoned successor that stays failed, will retry",
			"node", node, "incident", inc.ID, "step", c.stepForLog(ctx, inc, "platform.replace_node"), "err", stepLogError(err))
		c.forgetCordonReported(key, inc.ID)
	}
}

// The keys of the notices of reportSuccessorKept.
const (
	successorCordonKeptAction  = "successor-cordon-kept"
	successorReleaseKeptAction = "successor-release-kept"
)

// successorCordonKeptMessage is the notice of an unused replacement that
// could not be cordoned to be removed.
func successorCordonKeptMessage(node, pool, incidentID string) string {
	return fmt.Sprintf("KubeNeuron added node %s to pool %s as a replacement for incident %s and has abandoned the replacement. "+
		"KubeNeuron could not cordon the node, so it has not removed it: the node stays in the pool, can take new pods, and is billed. "+
		"While the replacement is abandoned, KubeNeuron tries again about once a minute, or less often when other calls that failed are waiting too. "+
		"Find out why KubeNeuron's change to the Node does not go through (the controller log has the last answer of the API server) and remove the cause. "+
		"Until then, check pool %s.", node, pool, incidentID, pool)
}

// successorReleaseKeptMessage is the notice of a replacement whose cordon
// could not be released after KubeNeuron left it in its pool.
func successorReleaseKeptMessage(node, pool, incidentID string) string {
	return fmt.Sprintf("KubeNeuron added node %s to pool %s as a replacement for incident %s and has abandoned the replacement. "+
		"KubeNeuron cordoned the node to remove it, stopped because a workload runs on it, the machine it replaces is gone, or the cloud did not confirm the removal, and could not release its cordon: the node stays cordoned and may still be billed. "+
		"KubeNeuron does not evict the pods on it. "+
		"While the replacement is abandoned, KubeNeuron tries again about once a minute, or less often when other calls that failed are waiting too. "+
		"Find out why KubeNeuron's change to the Node does not go through (the controller log has the last answer of the API server) and remove the cause. "+
		"Until then, check pool %s and decide whether this node stays.", node, pool, incidentID, pool)
}

// keepSuccessorOfGoneNode ends inc's requested successor operation handed
// over, with the successor kept, when a live read finds no Node of the name
// it was to replace: the successor may then be all that is left of the
// pool's capacity, and removing it would leave the pool a node short. gone
// reports that the node is gone, and err a failed read or record. Unless
// both are clear, the successor must not be removed.
func (c *Controller) keepSuccessorOfGoneNode(ctx context.Context, inc *types.Incident, why string) (gone bool, err error) {
	if gone, err := c.successorNodeGone(ctx, inc); !gone || err != nil {
		return false, err
	}
	return true, c.restsOnGoneNode(inc, inc.CloudIdentity.Node, c.endSuccessor(ctx, inc, types.SuccessorHandedOver, why+goneNodeKept))
}

// noReplacementWithin, before the policy's timeout, is why a replacement that
// did not become ready is abandoned.
const noReplacementWithin = "no replacement was ready within "

const goneNodeKept = "; the node it was to replace is gone, so the successor is kept"

// successorNodeGone reports that a live read finds no Node of the name inc's
// requested successor was to replace.
func (c *Controller) successorNodeGone(ctx context.Context, inc *types.Incident) (bool, error) {
	presence, ok := c.platform.(platform.NodePresence)
	requested := inc.Successor.Phase != "" && !inc.Successor.UnrequestedPlan()
	if !ok || !requested || inc.CloudIdentity == nil {
		return false, nil
	}
	exists, err := presence.NodeExists(ctx, inc.CloudIdentity.Node)
	return err == nil && !exists, err
}

// keepSweptSuccessor ends an abandoned operation whose node is gone, with
// the successor kept. An incident that waits outside a step for this
// operation goes to an operator, with the handover of a step that timed out
// on it. The operation ends first: a stop between the two leaves the saved
// handover, which the next pass sends the incident with
// (savedSuccessorHandover). Otherwise the operation ends with a notice.
func (c *Controller) keepSweptSuccessor(ctx context.Context, inc *types.Incident, why string) error {
	if inc.Successor.Operation == successorOperation(inc) && !inc.State.Halted() {
		timeout := recoverymode.EffectiveSuccessorTimeout(c.incidentPolicy(ctx, inc).SuccessorTimeout)
		ended := goneNodeSuccessorHandover(inc)
		if err := c.endSuccessorWithFallback(ctx, inc, types.SuccessorHandedOver, ownFailure(why+goneNodeKept), "", &ended); err != nil {
			return c.restsOnGoneNode(inc, inc.CloudIdentity.Node, err)
		}
		if inc.Successor.NoticeState == types.SuccessorNoticePending {
			return nil
		}
		return c.quarantine(ctx, inc, lateSuccessorKeptHandover(inc, timeout))
	}
	return c.restsOnGoneNode(inc, inc.CloudIdentity.Node,
		c.endSuccessorNoticed(ctx, inc, types.SuccessorHandedOver, ownFailure(why+goneNodeKept), keptSuccessorNotice(inc, goneNodeSuccessorHandover(inc))))
}

// deniedSuccessor fails an add-first step whose successor the cloud refused,
// once KubeNeuron has withdrawn its request: the step's own action did not
// run. The ladder goes on as after any failed step; where it ends, the
// handover says what the cloud refused (deniedSuccessorHandover). why is the
// operator's next action, and quota the quota the cloud named, or nil.
// released says that a machine appeared after the request and KubeNeuron asked
// the cloud to delete it; sizeRecord, that the replacement keeps a record of
// setting the size the cloud has for the pool.
type deniedSuccessor struct {
	pool, why            string
	quota                *capacityreason.NamedQuota
	released, sizeRecord bool
	err                  error
}

func (e deniedSuccessor) Error() string { return e.err.Error() }
func (e deniedSuccessor) Unwrap() error { return e.err }

// deniedSuccessorHandover hands inc over once the cloud refused its
// successor and no step of the incident acted on the node. It says nothing of
// the node's state: only what KubeNeuron did and asked for.
func deniedSuccessorHandover(inc *types.Incident, d deniedSuccessor) handover {
	what := fmt.Sprintf("No step of this incident cordoned, drained or otherwise changed node %s. KubeNeuron withdrew its request for a new node in pool %s.", inc.Target.Node, d.pool)
	if d.released {
		what += " A machine appeared in the pool after the request. KubeNeuron asked the cloud to delete it, if it was not already deleted; the cloud may have billed it."
	}
	if d.sizeRecord {
		what += fmt.Sprintf(" The refused request can leave the size GKE has on record for the node pool above the pool's size. What KubeNeuron does about it is in the pool size line of kubeneuronctl incidents show %s; the line is not shown when the check found the size already right.", shell.Quote(inc.ID))
	}
	check := "KubeNeuron does not try again for this incident. Check whether the node needs repair meanwhile"
	if d.quota != nil {
		what += " The cloud refused the new node: " + d.quota.UsedUp() + "."
		check += ", and request an increase of this quota from the cloud provider."
	} else {
		what += " " + d.why
		check += "."
	}
	return handover{
		What:    what,
		Check:   check + " After this incident is closed, a later signal for the node opens a new incident and a new attempt under its policy. An Automatic policy starts that attempt no sooner than its nodeCooldown after this one. To close this incident, run:",
		Command: resolveCommand(inc.ID),
	}
}

// keptSuccessorError sends an add-first step to a person when the
// successor was kept and another playbook cannot safely settle the pool.
type keptSuccessorError struct {
	handover
	err error
}

func (e keptSuccessorError) Error() string { return e.err.Error() }
func (e keptSuccessorError) Unwrap() error { return e.err }

// lateSuccessorKeptHandover names what is known of inc's kept successor: its
// node once registered, its machine once created, or else the request. A
// handover goes to Slack, PagerDuty and webhooks, so a machine is named by
// its short name, never by its providerID.
func lateSuccessorKeptHandover(inc *types.Incident, timeout time.Duration) handover {
	s := inc.Successor
	what := fmt.Sprintf("Node %s was deleted from the cluster, not by KubeNeuron, while KubeNeuron was adding its replacement to pool %s. ", inc.Target.Node, s.Pool)
	const kept = " KubeNeuron kept it, because removing it could leave the pool a node short; it is a running machine that your cloud bills."
	var check string
	switch machine := machineName(s.ProviderID); {
	case s.Node != "":
		what += fmt.Sprintf("The new node %s was not ready within %s.", s.Node, timeout) + kept
		check = fmt.Sprintf("Check node %s and whether pool %s needs it, and remove the node if it does not. Then run", s.Node, s.Pool)
	case machine != "":
		what += fmt.Sprintf("The new machine %s did not join the cluster as a node within %s.", machine, timeout) + kept
		check = fmt.Sprintf("Check machine %s in pool %s and whether the pool needs it, and remove the machine if it does not. Then run", machine, s.Pool)
	case s.ProviderID != "":
		what += fmt.Sprintf("A new machine in pool %s did not join the cluster as a node within %s.", s.Pool, timeout) + kept
		check = fmt.Sprintf("Check the machines of pool %s and whether the pool needs the new one, and remove the new machine if it does not. Then run", s.Pool)
	default:
		what += fmt.Sprintf("Pool %s had not created the new machine within %s. KubeNeuron did not take back its request, because that could leave the pool a node short; a machine the pool creates for it is billed by your cloud.", s.Pool, timeout)
		check = fmt.Sprintf("Check the machines and the size of pool %s, and remove the extra machine if the pool does not need it. Then run", s.Pool)
	}
	return handover{What: what, Check: check, Command: settlementCommand(inc.ID)}
}

// machineName is the short name of the machine behind a providerID, which
// can carry the cloud account (an Azure subscription, a GCP project): the
// last segment of its path, such as an EC2 instance ID or a GCE instance
// name. An Azure scale-set instance, whose last segment is only its index,
// is named <scale set>_<index>, as Azure names it. "" when there is none.
func machineName(providerID string) string {
	if _, path, ok := strings.Cut(providerID, "://"); ok {
		providerID = path
	}
	segments := strings.Split(providerID, "/")
	n := len(segments)
	if n >= 4 && strings.EqualFold(segments[n-4], "virtualMachineScaleSets") && strings.EqualFold(segments[n-2], "virtualMachines") &&
		segments[n-3] != "" && segments[n-1] != "" {
		return segments[n-3] + "_" + segments[n-1]
	}
	return segments[n-1]
}

// successorAbandoned says why the incident's open successor is no longer
// wanted, or "".
func (c *Controller) successorAbandoned(ctx context.Context, inc *types.Incident) string {
	s := inc.Successor
	switch {
	case inc.State.Halted():
		return fmt.Sprintf("the incident ended %s before the replacement finished", inc.State)
	case s.Operation != successorOperation(inc):
		return "the incident moved on to another attempt"
	case inc.State == types.StateExecuting:
		return ""
	case s.ReadyAt == nil && !s.RequestedAt.IsZero():
		timeout := recoverymode.EffectiveSuccessorTimeout(c.incidentPolicy(ctx, inc).SuccessorTimeout)
		if time.Since(s.RequestedAt) > timeout {
			return noReplacementWithin + timeout.String()
		}
	}
	return ""
}

// lastSuccessorRetry is the detail of the incident's last successor-retrying
// record, "" when there is none or the trail cannot be read. The trail is
// read once per incident; rememberSuccessorRetry keeps it current after.
func (c *Controller) lastSuccessorRetry(ctx context.Context, id string) string {
	c.successorRetriesMu.Lock()
	detail, ok := c.successorRetries[id]
	c.successorRetriesMu.Unlock()
	if ok {
		return detail
	}
	trail, err := c.decisionTrail(ctx, id)
	if err != nil {
		return ""
	}
	for i := len(trail) - 1; i >= 0; i-- {
		if auditRow(trail[i]).Control("successor-retrying") {
			detail = trail[i].Params[types.AuditDetailParam]
			break
		}
	}
	c.rememberSuccessorRetry(id, detail)
	return detail
}

// rememberSuccessorRetry records the detail of the incident's last
// successor-retrying record. The memory is bounded because incident IDs are
// not: dropping it only costs a read of the trail.
func (c *Controller) rememberSuccessorRetry(id, detail string) {
	c.successorRetriesMu.Lock()
	defer c.successorRetriesMu.Unlock()
	if c.successorRetries == nil || len(c.successorRetries) >= 4096 {
		c.successorRetries = map[string]string{}
	}
	c.successorRetries[id] = detail
}
