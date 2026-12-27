// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/auditrows"
	"github.com/kubeneuron/kubeneuron/internal/cloud/mutation"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

type cloudWarning struct {
	reason string
	at     time.Time
}

// cloudCheckWarning logs the first failure and changes in its classification.
// Provider messages can change on every request.
func (c *Controller) cloudCheckWarning(incident, action, reason string, err error) {
	if c.log == nil {
		return
	}
	key := [2]string{incident, action}
	c.cloudWarnMu.Lock()
	defer c.cloudWarnMu.Unlock()
	if err == nil {
		delete(c.cloudWarnings, key)
		return
	}
	now := time.Now()
	if now.Sub(c.cloudWarningsSwept) >= time.Minute {
		for k, w := range c.cloudWarnings {
			if now.Sub(w.at) > 10*time.Minute {
				delete(c.cloudWarnings, k)
			}
		}
		c.cloudWarningsSwept = now
	}
	if c.cloudWarnings == nil {
		c.cloudWarnings = make(map[[2]string]cloudWarning)
	}
	previous, seen := c.cloudWarnings[key]
	c.cloudWarnings[key] = cloudWarning{reason: reason, at: now}
	if !seen || previous.reason != reason {
		c.log.Warn(action, "incident", incident, "reason", reason, "err", stepLogError(err))
	}
}

func (c *Controller) missingCloudIdentityReason(incidentID string) string {
	if !c.cloudProviderConfigured() {
		return "no cloud provider is configured, so this node cannot be replaced — set spec.cloud.provider (see docs/install.md)"
	}
	return "KubeNeuron could not match this node to a cloud instance, so it cannot be replaced — the incident has no record of which instance belonged to the node when it opened; check that the node has a provider ID and that the controller can read the Kubernetes node (see " + c.cloudGuide() + "), then resolve this incident with " + resolveCommand(incidentID) + " --actor <who> so that the next fault opens a new one"
}

func (c *Controller) cloudProviderConfigured() bool {
	recycler, ok := c.platform.(interface{ CloudRecyclingConfigured() bool })
	return ok && recycler.CloudRecyclingConfigured()
}

// cloudGuide is the page that sets up the configured cloud provider.
func (c *Controller) cloudGuide() string {
	if provider, ok := c.platform.(interface{ CloudProviderName() string }); ok {
		switch name := provider.CloudProviderName(); name {
		case "aws", "azure", "gcp":
			return "docs/cloud-" + name + ".md"
		}
	}
	return "docs/install.md"
}

// cloudRecoveryEligibility is the shared pre-authorization query. A negative
// verdict is execution unavailability, not a request for human authorization.
// It does not change incident state or dispatch a side effect. Callers retain
// the reason for status, and must not turn an error into a positive verdict.
// GuardedNodeRecycler repeats these checks at the cloud mutation boundary.
func (c *Controller) cloudRecoveryEligibility(ctx context.Context, inc *types.Incident) (cloud.RecoveryEligibility, error) {
	v := cloud.RecoveryEligibility{Mode: cloud.RepairUnknown}
	if inc.CloudIdentity == nil {
		v.Reason = c.missingCloudIdentityReason(inc.ID)
		return v, nil
	}
	v.Identity = *inc.CloudIdentity
	if inc.Target.Node != v.Identity.Node {
		v.Reason = "incident target does not match pinned cloud identity"
		return v, fmt.Errorf("%s", v.Reason)
	}
	guard, ok := c.platform.(platform.GuardedNodeRecycler)
	if !ok {
		v.Reason = "platform has no guarded cloud recovery contract"
		return v, nil
	}
	answer, err := answerInTime(ctx, func(ctx context.Context) (cloud.RecoveryEligibility, error) {
		return guard.RecoveryEligibility(ctx, v.Identity)
	})
	if errors.Is(err, errProviderNoAnswer) {
		v.Reason = err.Error()
		return v, err
	}
	return answer, err
}

// A refusal at the final boundary must hold the same step, never escalate.
var errCloudRecoveryUnavailable = errors.New(auditrows.CloudRecoveryUnavailable)

var disruptiveActions = []string{"platform.cordon", "platform.drain", "platform.evict_gpu_workload", "platform.recycle_node", "platform.replace_node"}

// takesNodeOutOfService reports whether a step of the action takes the node
// out of service: it stops new work landing on the node, moves work off it,
// or restarts or removes it.
func takesNodeOutOfService(action string) bool {
	return slices.Contains(disruptiveActions, action)
}

// cloudLogHint ends a reason whose provider message stays out of the
// incident: the controller log has it.
const cloudLogHint = ". See the controller log for the full provider message."

func cloudDiagnosticCause(err error) error {
	var failed *mutation.Failure
	if errors.As(err, &failed) {
		return failed.Cause
	}
	var hold *cloud.RecoveryHold
	if errors.As(err, &hold) && hold.Cause != nil {
		return hold.Cause
	}
	return err
}

func (c *Controller) requireCloudRecovery(ctx context.Context, inc *types.Incident, step *playbook.Step) error {
	if !takesNodeOutOfService(step.Action) {
		return nil // Observation and compensating cleanup must remain possible.
	}
	if refusal := c.healthRecoveryHold(inc.Target.Node, step.Action); refusal != nil {
		return refusal
	}
	direct := step.Action == "platform.recycle_node" || step.Action == "platform.replace_node"
	if !direct && inc.CloudIdentity == nil && !c.cloudRecoveryLadder(ctx, inc.Playbook) {
		return nil
	}
	v, err := c.cloudRecoveryEligibility(ctx, inc)
	c.cloudCheckWarning(inc.ID, "cloud recovery check failed", v.Reason, err)
	if err != nil || !cloudRecoveryAllowed(v, step.Action) {
		reason := v.Reason
		if reason == "" {
			reason = "provider did not establish recovery eligibility"
		}
		return &providerRefusal{reason: reason, code: c.providerHoldCode(inc, v, err, ""), cause: err}
	}
	return nil
}

// supersedeCloudTarget closes only a positively identified changed target. It
// deliberately does not uncordon: a same-UID reboot retains the existing hold.
// A Node registered again as another object, which nothing of inc's own may
// have removed, ends inc as one KubeNeuron did not remove.
func (c *Controller) supersedeCloudTarget(ctx context.Context, inc *types.Incident, err error) error {
	if !errors.Is(err, cloud.ErrIdentityChanged) {
		return err
	}
	if ended, err := c.endIfNodeRecreated(ctx, inc); ended {
		return err
	}
	return c.transition(ctx, inc, types.StateSuperseded, "system", "cloud-target-changed",
		"target identity changed; recovery unverified; any existing cordon is retained for a same-UID node", nil)
}

// cloudRecoveryAllowed is shared by the waiting assessment and the fresh gate.
func cloudRecoveryAllowed(v cloud.RecoveryEligibility, action string) bool {
	return v.ReplaceAllowed && (v.Mode == cloud.RepairOff || v.Mode == cloud.RepairVeto || v.Mode == cloud.RepairNotReadyOnly) && (action != "platform.recycle_node" || v.RecycleAllowed)
}
