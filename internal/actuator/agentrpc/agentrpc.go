// SPDX-License-Identifier: Apache-2.0

// Package agentrpc is the primary actuator: it dispatches actions to the
// kubeneuron-agent on the target node through the durable store-backed work
// queue. The agent polls for work over its existing authenticated mTLS
// channel and posts results back — no per-node server, listener, or
// certificate is required, and the trust model stays exactly the proven
// agent->controller one. The gRPC push contract in
// api/proto/agent/v1/agent.proto remains a possible future low-latency
// transport.
package agentrpc

import (
	"context"
	"fmt"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/actuator"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const (
	// resultPollInterval is how often Execute checks for a posted result.
	resultPollInterval = 500 * time.Millisecond
	// defaultStaleAfter mirrors the agent registration staleness window.
	defaultStaleAfter = 90 * time.Second
)

// Actuator dispatches actions to kubeneuron-agent instances via the queue.
type Actuator struct {
	store      store.Store
	staleAfter time.Duration
	now        func() time.Time
}

var _ actuator.Actuator = (*Actuator)(nil)

// New builds an agent actuator on the given store. staleAfter bounds how old
// the node's last heartbeat may be for Healthy; zero uses the default 90s.
func New(st store.Store, staleAfter time.Duration) *Actuator {
	if staleAfter <= 0 {
		staleAfter = defaultStaleAfter
	}
	return &Actuator{store: st, staleAfter: staleAfter, now: time.Now}
}

// Name implements actuator.Actuator.
func (a *Actuator) Name() string { return "agent" }

// Capabilities implements actuator.Actuator. The agent can do everything
// except out-of-band power control.
func (a *Actuator) Capabilities() []types.ActionType {
	return []types.ActionType{
		types.ActionIdleCheck,
		types.ActionWaitIdle,
		types.ActionGPUReset,
		types.ActionRunDiag,
		types.ActionCollectBundle,
		types.ActionReboot,
		types.ActionDriverReload,
		types.ActionDriverReinstall,
		types.ActionRunScript,
		types.ActionQuiesceAcceleratorHost,
		types.ActionRestoreAcceleratorHost,
	}
}

// rebootedSince reports whether the node of a reboot that an agent took has
// registered since with another boot ID, and which.
func (a *Actuator) rebootedSince(ctx context.Context, node types.Node, act types.Action, queued *types.QueuedAction) (string, bool) {
	if act.Type != types.ActionReboot || queued.ExecutorBootID == "" {
		return "", false
	}
	current, err := a.store.GetNode(ctx, node.Name)
	if err != nil || current.BootID == "" || current.BootID == queued.ExecutorBootID {
		return "", false
	}
	return current.BootID, true
}

// Execute enqueues the action for the node's agent and waits for its result.
// Enqueue is idempotent on the deterministic action ID: a replay after a
// controller restart re-attaches to the same queued action, and an
// already-completed one returns its stored result immediately.
// A queued action of another type or with other params is not this
// action's: Execute fails with actuator.ErrStoredActionDiffers and leaves it
// as it is, so a changed step is never recorded with an earlier action's
// result.
//
// A host restore that no incident owns is one per node: while the node has an
// unfinished one, Execute waits for that one's result and act is not queued.
func (a *Actuator) Execute(ctx context.Context, node types.Node, act types.Action) (*types.ActionResult, error) {
	if node.Name == "" {
		return nil, fmt.Errorf("agentrpc: node name is required")
	}
	if act.Type == types.ActionRestoreAcceleratorHost && act.IncidentID == "" {
		id, err := a.store.EnqueueUnlessUnfinished(ctx, node.Name, act)
		if err != nil {
			return nil, fmt.Errorf("agentrpc: %w", err)
		}
		act.ID = id
	} else if err := a.store.EnqueueAction(ctx, node.Name, act); err != nil {
		return nil, fmt.Errorf("agentrpc: enqueue: %w", err)
	}
	tick := time.NewTicker(resultPollInterval)
	defer tick.Stop()
	// failed is a reboot's failure without a refusal code: its command may
	// have begun a shutdown, so the wait for the node's new boot goes on until
	// the deadline, and only then is the failure returned.
	var failed *types.ActionResult
	failedReboot := func() (*types.ActionResult, error) {
		return failed, fmt.Errorf("agentrpc: %s on %s failed and the node did not come back with a new boot: %s",
			act.Type, node.Name, failed.Error)
	}
	for {
		queued, err := a.store.GetAction(ctx, act.ID)
		if err != nil {
			if failed != nil && ctx.Err() != nil {
				return failedReboot()
			}
			return nil, fmt.Errorf("agentrpc: reading action state: %w", err)
		}
		if !actuator.SameIntent(queued.Action, act) {
			return nil, fmt.Errorf("agentrpc: %s on %s: %w (it holds %s)",
				act.Type, node.Name, actuator.ErrStoredActionDiffers, queued.Action.Type)
		}
		if queued.Cancelled {
			// The incident moved on (escalation or quarantine) before any
			// agent claimed this entry; fail the step without executing.
			return nil, fmt.Errorf("agentrpc: %s on %s was cancelled before delivery", act.Type, node.Name)
		}
		if queued.Dead {
			// Terminal, and no agent can ever claim it again. Round 21 gave
			// QueuedAction one Terminal() predicate so no site would enumerate
			// the states itself; this is the site that kept doing so, and it
			// is the one whose symptom that round described without fixing.
			//
			// Polling on instead of failing is not merely wasteful. The
			// controller derives an action ID from (incident, step, attempt)
			// and re-dispatches the SAME id after an interrupted execution, so
			// the enqueue conflicts away against the dead row and this loop
			// burns the whole step timeout holding a concurrency slot. runStep
			// then reads that timeout as a step failure and escalates to the
			// failure playbook — a bigger hammer, for a step that provably
			// never ran.
			return nil, fmt.Errorf("agentrpc: %s on %s exhausted its attempt budget after %d claims and was dead-lettered; no agent completed it",
				act.Type, node.Name, queued.Attempts)
		}
		if bootID, ok := a.rebootedSince(ctx, node, act, queued); ok {
			// The node came back on another boot than the one whose agent
			// took the reboot: the reboot ran. Its own answer, if any, was
			// posted on the old boot or is refused from the new one.
			now := a.now()
			return &types.ActionResult{ActionID: act.ID, OK: true, StartedAt: now, FinishedAt: now,
				Output: "node " + node.Name + " came back with boot ID " + bootID}, nil
		}
		if queued.Done && queued.Result == nil {
			// A completed action with no recorded result cannot be waited on
			// either: the loop below would poll it until the caller's deadline.
			return nil, fmt.Errorf("agentrpc: %s on %s is recorded complete with no result", act.Type, node.Name)
		}
		if queued.Done {
			if !queued.Result.OK {
				if act.Type != types.ActionReboot || types.KnownRefusal(queued.Result.Refusal) {
					return queued.Result, fmt.Errorf("agentrpc: %s on %s failed: %s",
						act.Type, node.Name, queued.Result.Error)
				}
				failed = queued.Result
			} else {
				return queued.Result, nil
			}
		}
		// An action no agent holds under an unexpired lease is not waited
		// for once the hold says it must not run now, as on a paused node.
		if hold := actuator.HoldFrom(ctx); hold != nil && failed == nil && !queued.Done &&
			!queued.LeaseExpiresAt.After(a.now()) && hold(node.Name) {
			if queued.Attempts > 0 {
				return nil, fmt.Errorf("agentrpc: %s on %s: %w: %w", act.Type, node.Name, actuator.ErrHeld, actuator.ErrLeaseEnded)
			}
			return nil, fmt.Errorf("agentrpc: %s on %s: %w", act.Type, node.Name, actuator.ErrHeld)
		}
		select {
		case <-ctx.Done():
			if failed != nil {
				return failedReboot()
			}
			// The action stays queued; a replay with the same ID re-attaches
			// and the agent-side idempotency cache prevents double execution.
			return nil, fmt.Errorf("agentrpc: waiting for %s on %s: %w", act.Type, node.Name, ctx.Err())
		case <-tick.C:
		}
	}
}

// Healthy reports whether the node's agent heartbeat is current.
func (a *Actuator) Healthy(ctx context.Context, node types.Node) error {
	n, err := a.store.GetNode(ctx, node.Name)
	if err != nil {
		return fmt.Errorf("agentrpc: node %s unknown: %w", node.Name, err)
	}
	if n.AgentLastSeen.IsZero() {
		return fmt.Errorf("agentrpc: agent on %s has never registered", node.Name)
	}
	if age := a.now().Sub(n.AgentLastSeen); age > a.staleAfter {
		return fmt.Errorf("agentrpc: agent heartbeat on %s is stale (%s old)", node.Name, age.Round(time.Second))
	}
	return nil
}
