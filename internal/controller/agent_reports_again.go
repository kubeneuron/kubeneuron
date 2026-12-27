// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// agentReportsAgainMessage says why KubeNeuron closed an agent-down
// incident whose node's agent reports to the controller again, in its
// audit entry and in its notification.
const agentReportsAgainMessage = "KubeNeuron closed this incident: the agent on this node reports again"

// agentReportedSince returns when the node's agent last registered with the
// controller, and whether that was after since and is fresh: no older than
// verifyEvidenceMaxAge, the bound the verifier trusts a heartbeat for. A
// node without a row, a row that cannot be read and a node whose agent
// never registered have no fresh heartbeat.
func (c *Controller) agentReportedSince(ctx context.Context, node string, since time.Time) (time.Time, bool) {
	if node == "" {
		return time.Time{}, false
	}
	n, err := c.store.GetNode(ctx, node)
	if err != nil || n == nil {
		return time.Time{}, false
	}
	seen := n.AgentLastSeen
	if seen.IsZero() || time.Since(seen) > verifyEvidenceMaxAge || !seen.After(since) {
		return time.Time{}, false
	}
	return seen, true
}

// agentReporting reports whether an agent-down signal names a node whose
// agent registered with the controller after the alert started, and
// recently. The alert reads the agent's metrics, which reach the metrics
// store after the agent itself is back: when spec.agent.nodeSelector
// selects a node again within the alert's hour, the alert still fires for a
// while for an agent that reports. That is not a lost agent, so the signal
// opens no incident and adds to none. An agent that stopped last registered
// before its metrics stopped, so before its alert started: its signal, as
// well as a stale heartbeat, a node whose agent never registered, a signal
// that does not say when its alert started and a failed read, opens the
// incident as before. It is logged once per node, not at every repeat of
// the alert.
func (c *Controller) agentReporting(ctx context.Context, sig types.Signal) bool {
	if sig.Class != types.ClassAgentDown || sig.ObservedAt.IsZero() {
		return false
	}
	seen, ok := c.agentReportedSince(ctx, sig.Target.Node, sig.ObservedAt)
	if !ok {
		return false
	}
	if c.logOnce.first("agent-reporting/" + sig.Target.Node) {
		c.log.Info("ignoring an agent-down signal: the node's agent reports to the controller",
			"node", sig.Target.Node, "agent_last_seen", seen.UTC().Format(time.RFC3339))
	}
	return true
}

// resolveAgentDownOnReportingNodes closes the open and observed agent-down
// incidents whose node's agent registered with the controller again after
// the incident opened. Nothing else closes them soon: a resolved alert
// sends no signal, and an observed incident waits a whole quiet window.
// An incident that ever ran a step is left alone, and so is one whose
// audit trail cannot be read and one that waits for a person.
func (c *Controller) resolveAgentDownOnReportingNodes(ctx context.Context) {
	incidents, err := c.store.ListIncidents(ctx, store.IncidentFilter{
		States: []types.IncidentState{types.StateOpen, types.StateObserving},
	})
	if err != nil {
		if c.logOnce.first("agent-reports-again-list/" + err.Error()) {
			c.log.Warn("could not list agent-down incidents to close those whose agent reports again", "err", err)
		}
		passMissed(ctx)
		return
	}
	for _, inc := range incidents {
		if inc.Class != types.ClassAgentDown || c.isInFlight(inc.ID) {
			continue
		}
		seen, ok := c.agentReportedSince(ctx, inc.Target.Node, inc.OpenedAt)
		if !ok {
			continue
		}
		if ran, err := c.ranAStep(ctx, inc.ID); err != nil || ran {
			if err != nil {
				passMissed(ctx)
			}
			continue
		}
		// A close that was not saved is made again a minute later, with its
		// read of the node for the audit entry.
		try, done := retryIn(ctx, retryKey{inc.ID, retryAgentDownEnd})
		if !try {
			continue
		}
		c.log.Info("closing an agent-down incident: the node's agent reports again",
			"incident", inc.ID, "node", inc.Target.Node, "agent_last_seen", seen.UTC().Format(time.RFC3339))
		nctx, notice := withNotice(ctx, inc, types.StateResolved, notify.NotifyEvent{Kind: notify.EventResolved, Incident: inc, Message: agentReportsAgainMessage})
		err := c.transition(nctx, inc, types.StateResolved, "system", "agent-reports-again", agentReportsAgainMessage, nil)
		done(err)
		if err != nil {
			if !errors.Is(err, store.ErrConflict) {
				c.log.Warn("closing an agent-down incident whose agent reports again failed", "incident", inc.ID, "err", err)
			}
			// On a conflict the walk wrote first; the next pass closes the
			// incident from where the walk left it.
			continue
		}
		// The agent came back, as after a quiet window: an agent that keeps
		// going and coming back is handed to a person by the flap detector.
		if c.flap != nil {
			c.flap.RecordResolved(inc.Target, inc.Class)
		}
		_ = c.sendNotice(ctx, notice)
	}
}

// ranAStep reports whether the incident's audit trail shows a step of it
// executing. An agent-down incident runs none; one that opened under a
// binding of an older build may have.
func (c *Controller) ranAStep(ctx context.Context, id string) (bool, error) {
	trail, err := c.store.AuditMatches(ctx, id, store.AuditFilter{Transitions: true, ExecutionWitness: true})
	if err != nil {
		return false, err
	}
	for _, e := range trail {
		if e.ToState == types.StateExecuting || e.FromState == types.StateExecuting {
			return true, nil
		}
	}
	return false, nil
}
