// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/owntext"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// recycleNodeStep stops and starts (recycle) or terminates (replace) the cloud
// instance behind the incident's node.
//
// This is the cloud-native stand-in for a GPU reset. Where the guest has no PCI
// reset for the device, no hardware reset can run, so the remediation
// reinitializes the instance instead: stop/start re-establishes
// the GPU passthrough on the same node, and terminate hands the node to the
// autoscaler. Both restart the whole VM, so the compiler already forces
// approval on the playbook step.
//
// It fails closed when the platform cannot recycle: a platform with no cloud
// provider, or one that is not a cloud platform at all, must not silently
// succeed on a node whose GPU was never actually cleared.
func (c *Controller) recycleNodeStep(ctx context.Context, inc *types.Incident, replace bool) (*types.ActionResult, error) {
	recycler, ok := c.platform.(platform.NodeRecycler)
	if !ok || !recycler.CloudRecyclingConfigured() {
		verb := "recycle"
		if replace {
			verb = "replace"
		}
		return nil, fmt.Errorf("platform.%s_node: no cloud provider is configured for %q; a virtualized GPU node needs one to stand in for a hardware reset",
			verb, c.platform.Name())
	}
	guard, ok := c.platform.(platform.GuardedNodeRecycler)
	if !ok {
		return nil, fmt.Errorf("cloud recovery unavailable: platform has no guarded mutation contract")
	}
	if inc.CloudIdentity == nil {
		return nil, fmt.Errorf("cloud recovery unavailable: %s", c.missingCloudIdentityReason(inc.ID))
	}
	pin := *inc.CloudIdentity
	if err := pin.Validate(); err != nil {
		return nil, fmt.Errorf("cloud recovery unavailable: %w", err)
	}
	if pin.Node != inc.Target.Node {
		return nil, fmt.Errorf("cloud recovery unavailable: incident target differs from pinned node")
	}
	node := inc.Target.Node
	if replace {
		if err := c.recordReplacedNodeDevices(ctx, inc, pin); err != nil {
			return nil, fmt.Errorf("platform.replace_node: recording the node's devices: %w", err)
		}
	}
	if replace && (successorReady(inc) || c.runtimeConfig(ctx).Engine != nil &&
		c.incidentPolicy(ctx, inc).ReplacementStrategy.Effective() == recoverymode.AddFirst) {
		return c.replaceWithSuccessor(ctx, inc, pin)
	}
	if replace {
		if err := c.recordReplacementPool(ctx, inc, pin); err != nil {
			return nil, fmt.Errorf("platform.replace_node: recording the pool: %w", err)
		}
		if rec := inc.RemoveFirst; rec != nil && rec.Version != 0 && (rec.Open() || rec.Operation == successorOperation(inc)) {
			if rec.Version == 1 && rec.Outcome == types.RemoveFirstDeleteConfirmed {
				return okResult(inc, "confirmed removal of the original machine"), nil
			}
			return nil, owntext.Errorf("platform.replace_node: check the recorded outcome of remove-first operation %s before another delete", rec.Operation)
		}
		if planned, ok := c.platform.(platform.PlannedRemoveFirstRecycler); ok {
			if res, handled, err := c.replaceRemoveFirst(ctx, inc, planned, pin); handled {
				var hold *cloud.RecoveryHold
				if errors.As(err, &hold) && hold.Cause != nil {
					err = c.cloudMutationFailure(inc.ID, "platform.replace_node", err)
				}
				return res, err
			}
		}
		var named string
		var err error
		// gone is a machine the cloud already had removed: KubeNeuron sent
		// no delete, or one the cloud refused for that reason.
		var gone bool
		// ending is a machine the cloud answered was already being deleted,
		// or deleted, when KubeNeuron's delete reached it.
		var ending bool
		if target, ok := guard.(interface {
			SupportsDeleteIntent() bool
			ReplacePinnedNodeWithIntent(context.Context, cloud.NodeIdentity, func(string, string, string) error) (string, error)
		}); ok && target.SupportsDeleteIntent() {
			var resumed removefirst.Grow
			replace := func(record func(string, string, string) error) (string, error) {
				if grows, ok := guard.(interface {
					ReplacePinnedNodeWithIntents(context.Context, cloud.NodeIdentity, removefirst.Intents) (string, error)
				}); ok {
					return grows.ReplacePinnedNodeWithIntents(ctx, pin, removefirst.Intents{
						Grow:            func(g removefirst.Grow) error { return c.claimGrowIntent(ctx, inc, pin, g) },
						DeferSettlement: true,
						Resume:          func(g removefirst.Grow) { resumed = g },
						Delete:          record,
						Gone:            func() { gone = true },
						Ending:          func() { ending = true },
					})
				}
				return target.ReplacePinnedNodeWithIntent(ctx, pin, record)
			}
			named, err = replace(func(pool, machine, successor string) error {
				if pool == "" {
					rows, err := c.store.AuditTrail(ctx, inc.ID)
					if err != nil {
						return err
					}
					for i := len(rows) - 1; i >= 0; i-- {
						if auditRow(rows[i]).Control(replacementPoolAction) && rows[i].Params["node_uid"] == pin.NodeUID {
							pool = rows[i].Params["pool"]
							break
						}
					}
				}
				if resumed.Marker == "" && resumed.Snapshot == "" {
					return c.claimDeleteIntent(ctx, inc, pin, pool, machine, successor)
				}
				return c.recordDeleteIntent(ctx, inc, pin, pool, machine, successor, resumed)
			})
			if errors.Is(err, removefirst.ErrTargetChanged) && inc.RemoveFirst.Open() {
				err = errors.Join(err, c.parkRemoveFirst(ctx, inc, aksTargetChanged))
			} else if errors.Is(err, removefirst.ErrRefused) && inc.RemoveFirst.Open() && inc.RemoveFirst.Phase == removefirst.PhaseGrowing {
				err = errors.Join(err, c.settleRefusedGrow(ctx, inc))
			} else if errors.Is(err, cloud.ErrReplacementCapacity) && inc.RemoveFirst.Open() && inc.RemoveFirst.Phase == removefirst.PhaseGrowing {
				err = errors.Join(err, c.settleCapacityGrow(ctx, inc, err))
			} else if errors.Is(err, removefirst.ErrRefused) && inc.RemoveFirst.Open() {
				err = errors.Join(err, c.settleRefusedDelete(ctx, inc, err))
			} else if err == nil && inc.RemoveFirst.Open() {
				// Sent is not done: the step waits until the cloud reports the
				// machine deleted.
				if err := c.awaitDeletedTarget(ctx, inc); err != nil {
					return nil, err
				}
			}
		} else {
			// A provider that records no intent of its own: the request is
			// written before the cloud is asked, as for a recycle, and the
			// step's outcome names the same attempt.
			if err := c.recordCloudRequest(ctx, inc, replaceRequest, pin); err != nil {
				return nil, fmt.Errorf("platform.replace_node: recording the replacement before asking the cloud: %w", err)
			}
			if namer, ok := guard.(platform.NamedNodeReplacer); ok {
				named, err = namer.ReplacePinnedNodeNamed(ctx, pin)
			} else {
				err = guard.ReplacePinnedNode(ctx, pin)
			}
			c.closeRefusedRequest(ctx, inc, replaceRequest, pin, err)
		}
		if err != nil {
			if errors.Is(err, cloud.ErrReplacementCapacity) {
				reason := c.capacityFailureReason(inc.ID, c.stepForLog(ctx, inc, "platform.replace_node"), err)
				return nil, fmt.Errorf("platform.replace_node: replacement capacity unavailable: %w: %s", cloud.ErrReplacementCapacity, reason.Guidance())
			}
			return nil, c.cloudMutationFailure(inc.ID, "platform.replace_node", err)
		}
		if named != "" {
			// Not written, the replacement is still found by its pool.
			if err := c.recordReplacementInstance(ctx, inc, pin, named); err != nil {
				c.log.Warn("recording the replacement's instance failed; the replacement is looked for in its pool", "incident", inc.ID, "err", stepLogError(err))
			}
		}
		// A version that recorded no delete may have sent one before this call.
		if (gone || ending) && c.replaceStartedUnrecorded(ctx, inc) {
			if gone {
				return okResult(inc, "the instance behind "+node+" is already gone, and KubeNeuron has no confirmation that its own delete removed it; KubeNeuron now waits for the replacement node and checks it"), nil
			}
			return okResult(inc, "EC2 answered that the instance behind "+node+" was already shutting down or terminated before this terminate call, and KubeNeuron has no confirmation that an earlier call of its own ended it; KubeNeuron now waits for the replacement node and checks it"), nil
		}
		// Termination is not proof of replacement or accelerator recovery.
		if gone {
			return okResult(inc, "the instance behind "+node+" is already gone and KubeNeuron did not delete it; KubeNeuron now waits for the replacement node and checks it"), nil
		}
		if ending {
			return okResult(inc, "EC2 answered that the instance behind "+node+" was already shutting down or terminated before KubeNeuron's terminate call; KubeNeuron now waits for the replacement node and checks it"), nil
		}
		return okResult(inc, "terminated the instance behind "+node+"; KubeNeuron now waits for the replacement node and checks it"), nil
	}

	verified, ok := c.platform.(platform.VerifiedNodeRecycler)
	if !ok {
		return nil, fmt.Errorf("cloud recovery unavailable: platform has no verified recycle result contract")
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultRecycleWaitTimeout)
		defer cancel()
	}
	// The intent is written before the cloud is asked: a recovery that finds
	// it without the pin update cannot tell whether the machine was
	// recycled, and hands the step to a person instead of asking again.
	if err := c.recordCloudRequest(ctx, inc, recycleRequest, pin); err != nil {
		return nil, fmt.Errorf("platform.recycle_node: recording the recycle before asking the cloud: %w", err)
	}
	result, err := verified.RecyclePinnedNodeVerified(ctx, pin)
	c.closeRefusedRequest(ctx, inc, recycleRequest, pin, err)
	if err != nil {
		return nil, c.cloudMutationFailure(inc.ID, "platform.recycle_node", err)
	}
	if err := c.repinAfterRecycle(ctx, inc, result); err != nil {
		return nil, fmt.Errorf("persisting verified recycle identity: %w", err)
	}
	return okResult(inc, "recycled the pinned instance behind "+node+"; new Ready boot verified; accelerator recovery remains unverified"), nil

}

// cloudMutationFailure retains the provider cause for error classification
// while giving the workflow a message suitable for the incident record.
func (c *Controller) cloudMutationFailure(incident, action string, err error) error {
	if refusal := deletePoolRefusal(err); refusal != "" {
		return cloudMutationError{message: action + ": " + refusal, cause: err}
	}
	reason := errorKind(err)
	if reason == "" {
		reason = "cloud operation failed"
	}
	var hold *cloud.RecoveryHold
	if errors.As(err, &hold) {
		reason = hold.Message()
	}
	var pool *cloud.PoolRefusal
	var restriction *removefirst.PoolRestriction
	switch {
	case errors.As(err, &pool):
		return cloudMutationError{message: action + ": " + pool.Reason, cause: err}
	case errors.As(err, &restriction):
		return cloudMutationError{message: action + ": " + restriction.Reason, cause: err}
	}
	if action == "checking add-first availability" || action == "checking remove-first availability" {
		c.cloudCheckWarning(incident, action, reason, err)
	} else if c.log != nil {
		c.log.Warn("cloud mutation failed", "incident", incident, "action", action, "err", stepLogError(err))
	}
	return cloudMutationError{message: action + ": " + reason + cloudLogHint, cause: err, logged: true}
}

type cloudMutationError struct {
	logged  bool
	message string
	cause   error
}

func (e cloudMutationError) Error() string { return e.message }
func (e cloudMutationError) Unwrap() error { return e.cause }

// KubeNeuronText marks message as KubeNeuron's own text (owntext.Own).
func (e cloudMutationError) KubeNeuronText() {}

// replaceWithSuccessor removes the pinned node once its accepted successor
// has taken over, and closes the successor operation.
func (c *Controller) replaceWithSuccessor(ctx context.Context, inc *types.Incident, pin cloud.NodeIdentity) (*types.ActionResult, error) {
	succ, ok := c.platform.(platform.SuccessorNodeRecycler)
	if !ok || !successorReady(inc) {
		return nil, fmt.Errorf("platform.replace_node: no prepared replacement is ready for %s, and the policy does not name remove-first", pin.Node)
	}
	if recorder, ok := c.platform.(platform.SuccessorDeleteRecorder); ok {
		return c.replaceRecordingDelete(ctx, inc, recorder, pin)
	}
	rec := inc.Successor
	if err := succ.ReplacePinnedNodeWithSuccessor(ctx, pin, rec.Successor); err != nil {
		if errors.Is(err, cloud.ErrNeedsOperator) {
			// The old instance may be gone: the successor stays, and nothing
			// more is changed automatically.
			if serr := c.handOverSuccessor(ctx, inc, err); serr != nil {
				return nil, errors.Join(c.cloudMutationFailure(inc.ID, "platform.replace_node", err), serr)
			}
		}
		return nil, c.cloudMutationFailure(inc.ID, "platform.replace_node", err)
	}
	if err := c.endSuccessor(ctx, inc, types.SuccessorReplaced, ""); err != nil {
		return nil, fmt.Errorf("recording the replacement of %s: %w", pin.Node, err)
	}
	return okResult(inc, fmt.Sprintf("removed the instance behind %s; successor %s took over (operation %s)", pin.Node, rec.Node, rec.Operation)), nil
}

// defaultRecycleWaitTimeout bounds verified recycle when the step has no timeout.
var defaultRecycleWaitTimeout = 20 * time.Minute
