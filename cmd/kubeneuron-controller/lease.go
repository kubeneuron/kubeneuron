// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"log/slog"
	"sync/atomic"

	"github.com/kubeneuron/kubeneuron/internal/controller"
	"github.com/kubeneuron/kubeneuron/internal/httpapi"
	"github.com/kubeneuron/kubeneuron/internal/safety"
)

// leaseHold says whether this process holds the leader Lease, and so may
// write the state the replicas share in the store: the cooldowns, the flap
// history, the pause and the action queue. Without leader election the
// process always holds it. With it, the process holds it from the first line
// of OnStartedLeading until client-go cancels the context of that
// leadership, which it does before it calls OnStoppedLeading, so an
// OnStartedLeading that runs late cannot make it true again.
type leaseHold struct {
	elected bool
	lead    atomic.Pointer[context.Context]
}

func newLeaseHold(election bool) *leaseHold { return &leaseHold{elected: election} }

// take records the leadership this process just gained.
func (h *leaseHold) take(leadCtx context.Context) { h.lead.Store(&leadCtx) }

// drop records that this process lost the Lease.
func (h *leaseHold) drop() { h.lead.Store(nil) }

// holds reports whether this process holds the Lease.
func (h *leaseHold) holds() bool {
	if !h.elected {
		return true
	}
	lead := h.lead.Load()
	return lead != nil && (*lead).Err() == nil
}

// restoreSafetyState reads back the cooldowns, flap history and pause kept in
// the store, writes them through from then on, and with --start-paused
// pauses automation: a crash-looping controller must not shed exactly the
// protections a signal storm needs. It does nothing while this process does
// not hold the Lease: a standby writes none of the shared state, and the
// replica that takes the Lease restores it then, since the previous leader
// may have written all of it after the standby started.
func restoreSafetyState(ctx context.Context, lease *leaseHold, gate *safety.Gate, flap *safety.FlapDetector, st safety.StateStore, startPaused bool, log *slog.Logger) error {
	if !lease.holds() {
		return nil
	}
	if err := gate.RestoreAndPersist(ctx, st, log); err != nil {
		return fmt.Errorf("restore gate cooldowns: %w", err)
	}
	if err := flap.RestoreAndPersist(ctx, st, log); err != nil {
		return fmt.Errorf("restore flap history: %w", err)
	}
	if startPaused {
		if err := gate.SetPausedBecause(ctx, true, "startup", "start-paused"); err != nil {
			return fmt.Errorf("persist start-paused state: %w", err)
		}
		log.Warn("starting with automated remediation PAUSED; resume via the operator API or kubeneuronctl resume")
	}
	return nil
}

// takeLead runs what a replica does once it holds the Lease, before it serves
// as the leader: the steps a single replica takes at start. With
// --start-paused every replica that takes the lead pauses, and the
// configuration it installs again cancels the queue under that pause.
func takeLead(leadCtx context.Context, lease *leaseHold, st runtimeStore, gate *safety.Gate, flap *safety.FlapDetector, startPaused bool, ctrl *controller.Controller, api *httpapi.Server, paths runtimeConfigPaths, log *slog.Logger) error {
	lease.take(leadCtx)
	normalizeTimestamps(leadCtx, st, log)
	if err := leadCtx.Err(); err != nil {
		return err
	}
	if err := restoreSafetyState(leadCtx, lease, gate, flap, st, startPaused, log); err != nil {
		return fmt.Errorf("reload safety state on leadership: %w", err)
	}
	// This is the only path by which an HA replica writes the durable
	// GPUNodeConfig pause set. A standby still reloads the rest locally, then
	// refreshes this leader-owned state before it becomes Ready or starts a
	// reconcile walk.
	if err := applyRuntimeConfigWithNodePauses(leadCtx, ctrl, api, paths, log, true); err != nil {
		return fmt.Errorf("reload runtime configuration on leadership: %w", err)
	}
	return nil
}
