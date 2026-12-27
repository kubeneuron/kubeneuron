// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"

	"k8s.io/apimachinery/pkg/labels"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// agentNotScheduledMessage says why KubeNeuron closed an agent-down
// incident whose node spec.agent.nodeSelector no longer selects, in its
// audit entry and in its notification.
const agentNotScheduledMessage = "KubeNeuron closed this incident: spec.agent.nodeSelector no longer selects this node, so no agent runs on it. To watch this node again, make the selector match its labels"

// agentNodeSelector is spec.agent.nodeSelector in the configuration pinned
// to ctx. The operator always writes it into the agent_journal block; a
// configuration without that block has none.
func (c *Controller) agentNodeSelector(ctx context.Context) map[string]string {
	if rc := c.runtimeConfig(ctx); rc != nil && rc.AgentJournal != nil {
		return rc.AgentJournal.AgentNodeSelector
	}
	return nil
}

// outsideAgentSelector reports whether the agent selector does not select
// the node, so that no agent DaemonSet of the installation runs an agent on
// it: they all carry spec.agent.nodeSelector, and their journal affinities
// only split the selected nodes among them. Only a selector that is set and
// labels the platform read for the node decide it. Anything less certain
// is false: the node is then one an agent runs on.
func (c *Controller) outsideAgentSelector(ctx context.Context, selector map[string]string, node string) bool {
	if len(selector) == 0 || node == "" {
		return false
	}
	labeler, ok := c.platform.(platform.NodeLabeler)
	if !ok {
		return false
	}
	nodeLabels, found, err := labeler.NodeLabels(ctx, node)
	if err != nil || !found {
		return false
	}
	return !labelsMatchSelector(selector, nodeLabels)
}

// agentNotScheduled reports whether an agent-down signal names a node that
// spec.agent.nodeSelector does not select. Its alert, built from "seen in
// the last hour but not now", fires for about an hour after the selector
// took the agent off the node. That is not a lost agent, so the signal
// opens no incident and adds to none. It is logged once per node and
// selector, not at every repeat of the alert.
func (c *Controller) agentNotScheduled(ctx context.Context, sig types.Signal) bool {
	if sig.Class != types.ClassAgentDown {
		return false
	}
	selector := c.agentNodeSelector(ctx)
	if !c.outsideAgentSelector(ctx, selector, sig.Target.Node) {
		return false
	}
	spelled := labels.Set(selector).String()
	if c.logOnce.first("agent-not-scheduled/" + sig.Target.Node + "/" + spelled) {
		c.log.Info("ignoring an agent-down signal: spec.agent.nodeSelector does not select the node, so no agent runs on it",
			"node", sig.Target.Node, "selector", spelled)
	}
	return true
}

// resolveAgentDownOffAgentNodes closes the open and observed agent-down
// incidents whose node spec.agent.nodeSelector no longer selects: no agent
// runs there to come back. An incident whose node the selector selects
// again before this pass stays open, and so does one whose node labels
// cannot be read. One that waits for a person is left to them.
func (c *Controller) resolveAgentDownOffAgentNodes(ctx context.Context) {
	selector := c.agentNodeSelector(ctx)
	if len(selector) == 0 {
		return
	}
	incidents, err := c.store.ListIncidents(ctx, store.IncidentFilter{
		States: []types.IncidentState{types.StateOpen, types.StateObserving},
	})
	if err != nil {
		if c.logOnce.first("agent-not-scheduled-list/" + err.Error()) {
			c.log.Warn("could not list agent-down incidents to close those on nodes the agent selector no longer selects", "err", err)
		}
		passMissed(ctx)
		return
	}
	for _, inc := range incidents {
		if inc.Class != types.ClassAgentDown || c.isInFlight(inc.ID) || !c.outsideAgentSelector(ctx, selector, inc.Target.Node) {
			continue
		}
		// A close that was not saved is made again a minute later, with its
		// read of the node for the audit entry.
		try, done := retryIn(ctx, retryKey{inc.ID, retryAgentDownEnd})
		if !try {
			continue
		}
		c.log.Info("closing an agent-down incident: spec.agent.nodeSelector no longer selects its node",
			"incident", inc.ID, "node", inc.Target.Node, "selector", labels.Set(selector).String())
		nctx, notice := withNotice(ctx, inc, types.StateResolved, notify.NotifyEvent{Kind: notify.EventResolved, Incident: inc, Message: agentNotScheduledMessage})
		err := c.transition(nctx, inc, types.StateResolved, "system", "agent-not-scheduled", agentNotScheduledMessage, nil)
		done(err)
		if err != nil {
			if !errors.Is(err, store.ErrConflict) {
				c.log.Warn("closing an agent-down incident on a node the agent selector no longer selects failed", "incident", inc.ID, "err", err)
			}
			// On a conflict the walk wrote first; the next pass closes the
			// incident from where the walk left it.
			continue
		}
		// Not a recovery, so the flap detector does not count it: an agent
		// that stops later on the node, selected again, opens an incident
		// that is not taken for this one coming back.
		_ = c.sendNotice(ctx, notice)
	}
}
